package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/index.html
var dashboardHTML []byte

const cookieName = "oc_admin"

type App struct {
	mu         sync.RWMutex
	stateDir   string
	cfg        *GatewayConfig
	pm         *ProcessManager
	registry   *ModelRegistry
	httpClient *http.Client
	engClient  *http.Client
	proxy      *httputil.ReverseProxy
}

func NewApp(stateDir string, cfg *GatewayConfig, pm *ProcessManager) (*App, error) {
	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", cfg.EnginePort))
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	engTransport := &http.Transport{
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		ResponseHeaderTimeout: 12 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = transport
	rp.FlushInterval = -1 // instant SSE streaming

	reg := NewModelRegistry()
	go func() {
		_ = reg.Sync()
	}()

	return &App{
		stateDir: stateDir,
		cfg:      cfg,
		pm:       pm,
		registry: reg,
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: transport,
		},
		engClient: &http.Client{
			Timeout:   120 * time.Second,
			Transport: engTransport,
		},
		proxy: rp,
	}, nil
}

func adminCookieToken(adminKey string) string {
	sum := sha256.Sum256([]byte("oc-unlimited-session:" + adminKey))
	return hex.EncodeToString(sum[:])
}

func (a *App) isAuthorized(r *http.Request) bool {
	a.mu.RLock()
	adminKey := a.cfg.AdminKey
	a.mu.RUnlock()

	if hdr := strings.TrimSpace(r.Header.Get("X-Admin-Key")); hdr != "" {
		return subtle.ConstantTimeCompare([]byte(hdr), []byte(adminKey)) == 1
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		return subtle.ConstantTimeCompare([]byte(tok), []byte(adminKey)) == 1
	}
	if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
		expected := adminCookieToken(adminKey)
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(expected)) == 1
	}
	return false
}

func (a *App) isValidClientKey(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	a.mu.RLock()
	keys := a.cfg.APIKeys
	a.mu.RUnlock()
	if len(keys) == 0 {
		return true
	}
	for _, k := range keys {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(k)) == 1 {
			return true
		}
	}
	return false
}

func (a *App) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.isAuthorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "unauthorized: valid admin key required",
			})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) fetchEngineHealth() map[string]any {
	a.mu.RLock()
	port := a.cfg.EnginePort
	a.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return map[string]any{"reachable": false, "error": err.Error()}
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return map[string]any{"reachable": true, "status_code": resp.StatusCode}
	}
	data["reachable"] = true
	return data
}

func (a *App) handleV1Models(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isValidClientKey(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "invalid api key"}})
		return
	}
	freeOC, _, _, _ := a.registry.GetAll(false)
	deepai := DeepAIModelInfos()

	data := make([]map[string]any, 0, len(freeOC)+len(deepai))
	now := time.Now().Unix()
	for _, m := range freeOC {
		data = append(data, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  now,
			"owned_by": "opencode",
		})
	}
	for _, m := range deepai {
		data = append(data, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  now,
			"owned_by": "deepai",
		})
	}
	for _, img := range a.registry.GetDeepAIImages() {
		data = append(data, map[string]any{
			"id":       img.ID,
			"object":   "model",
			"created":  now,
			"owned_by": "deepai-image",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (a *App) handleV1Chat(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isValidClientKey(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "invalid api key"}})
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "failed to read body"}})
		return
	}
	var reqObj struct {
		Model    string    `json:"model"`
		Messages []chatMsg `json:"messages"`
		Stream   bool      `json:"stream"`
	}
	if err := json.Unmarshal(bodyBytes, &reqObj); err == nil {
		if daModel, ok := isDeepAIModel(reqObj.Model); ok {
			a.handleDeepAIChat(w, r, daModel, reqObj.Messages, reqObj.Stream)
			return
		}
	}

	// Try opencode2api engine first; if it returns 429/403/5xx or is offline, fail over to Go 4-gate + Tor rotation
	if health := a.fetchEngineHealth(); health["reachable"] == true {
		a.mu.RLock()
		enginePort := a.cfg.EnginePort
		a.mu.RUnlock()

		engReq, err := http.NewRequestWithContext(r.Context(), r.Method, fmt.Sprintf("http://127.0.0.1:%d%s", enginePort, r.URL.RequestURI()), bytes.NewReader(bodyBytes))
		if err == nil {
			for k, vv := range r.Header {
				for _, v := range vv {
					engReq.Header.Add(k, v)
				}
			}
			if engResp, err := a.engClient.Do(engReq); err == nil {
				if engResp.StatusCode == http.StatusOK {
					defer engResp.Body.Close()
					for k, vv := range engResp.Header {
						for _, v := range vv {
							w.Header().Add(k, v)
						}
					}
					w.WriteHeader(engResp.StatusCode)
					flusher, _ := w.(http.Flusher)
					buf := make([]byte, 4096)
					for {
						n, rErr := engResp.Body.Read(buf)
						if n > 0 {
							_, _ = w.Write(buf[:n])
							if flusher != nil {
								flusher.Flush()
							}
						}
						if rErr != nil {
							break
						}
					}
					return
				}
				engResp.Body.Close()
				a.pm.logs.Add(fmt.Sprintf("[gateway] engine returned HTTP %d, failing over to Tor/native rotation", engResp.StatusCode))
			} else {
				a.pm.logs.Add(fmt.Sprintf("[gateway] engine error (%v), failing over to Tor/native rotation", err))
			}
		}
	}
	a.handleOpenCodeNative(w, r, bodyBytes)
}

func (a *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	health := a.fetchEngineHealth()
	reachable, _ := health["reachable"].(bool)
	freeOC, _, _, _ := a.registry.GetAll(false)
	torUp := false
	if conn, err := net.DialTimeout("tcp", "127.0.0.1:19050", 100*time.Millisecond); err == nil {
		_ = conn.Close()
		torUp = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"engine_ready":    reachable,
		"tor_running":     torUp,
		"uptime_seconds":  a.pm.UptimeSeconds(),
		"opencode_models": len(freeOC),
		"deepai_models":   len(DeepAIFreeModels),
		"engine":          health,
	})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		AdminKey string `json:"admin_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	a.mu.RLock()
	adminKey := a.cfg.AdminKey
	a.mu.RUnlock()

	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.AdminKey)), []byte(adminKey)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid admin key"})
		return
	}

	secure := strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    adminCookieToken(adminKey),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   86400 * 7,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleGetState(w http.ResponseWriter, r *http.Request) {
	a.mu.RLock()
	cfgCopy := *a.cfg
	a.mu.RUnlock()

	freeOC, allOC, syncedAt, syncErr := a.registry.GetAll(false)
	_, torErr := exec.LookPath("tor")

	writeJSON(w, http.StatusOK, map[string]any{
		"config":            cfgCopy,
		"detected_ipv6":     DetectGlobalIPv6Prefix(),
		"tor_available":     torErr == nil,
		"uptime_sec":        a.pm.UptimeSeconds(),
		"engine_health":     a.fetchEngineHealth(),
		"opencode_free":       freeOC,
		"opencode_all":        allOC,
		"deepai_models":       DeepAIModelInfos(),
		"deepai_image_models": a.registry.GetDeepAIImages(),
		"models_synced_at":  syncedAt.Format(time.RFC3339),
		"models_sync_error": syncErr,
		"logs":              a.pm.logs.Snapshot(),
	})
}

func (a *App) handleSyncModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	freeOC, allOC, syncedAt, syncErr := a.registry.GetAll(true)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                syncErr == "",
		"opencode_free":       freeOC,
		"opencode_all":        allOC,
		"deepai_models":       DeepAIModelInfos(),
		"deepai_image_models": a.registry.GetDeepAIImages(),
		"models_synced_at":  syncedAt.Format(time.RFC3339),
		"models_sync_error": syncErr,
	})
}

func (a *App) handleAutoFree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	a.mu.Lock()
	next := *a.cfg
	v6 := DetectGlobalIPv6Prefix()
	_, torErr := exec.LookPath("tor")
	next.WarpEnabled = true
	next.WarpAcceptTOS = true
	next.WarpPoolSize = 6
	next.WarpSourceIPv6 = v6
	if v6 != "" {
		next.WarpStack = "ipv6"
	} else {
		next.WarpStack = "dual"
	}
	next.EnableTor = torErr == nil
	next.MaxAttempts = 8
	next.TimeoutSeconds = 180
	next.MaxIdleConns = 256
	next.FailureCooldownSeconds = 10

	if err := SaveConfig(a.stateDir, &next); err != nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.cfg = &next
	a.mu.Unlock()

	_ = a.pm.Restart(&next)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"config": next,
	})
}

func canonicalSessionID() string {
	ms := uint64(time.Now().UnixMilli())
	val := ^((ms << 12) | 1)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], val)
	hexPart := hex.EncodeToString(buf[2:8]) // 6 bytes -> 12 hex
	const b62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	tail := make([]byte, 14)
	for i := range tail {
		tail[i] = b62[int(ms+uint64(i*7))%len(b62)]
	}
	return "ses_" + hexPart + string(tail)
}

func (a *App) handleGateProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash-free",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "Reply with 42"}},
		"tools": []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        "read",
				"description": "Read a file",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}},
	})
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://opencode.ai/zen/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public")
	req.Header.Set("User-Agent", "opencode/1.19.0 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.14")
	req.Header.Set("x-opencode-session", canonicalSessionID())

	start := time.Now()
	resp, err := a.httpClient.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         false,
			"latency_ms": latency,
			"status":     0,
			"message":    err.Error(),
		})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         resp.StatusCode == http.StatusOK,
		"status":     resp.StatusCode,
		"latency_ms": latency,
		"preview":    string(raw),
	})
}

func (a *App) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var next GatewayConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}

	a.mu.Lock()
	next.ListenPort = a.cfg.ListenPort
	next.EnginePort = a.cfg.EnginePort
	if strings.TrimSpace(next.AdminKey) == "" {
		next.AdminKey = a.cfg.AdminKey
	}
	cleanedKeys := make([]string, 0, len(next.APIKeys))
	for _, k := range next.APIKeys {
		if k = strings.TrimSpace(k); k != "" {
			cleanedKeys = append(cleanedKeys, k)
		}
	}
	if len(cleanedKeys) == 0 {
		a.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at least one API key is required"})
		return
	}
	next.APIKeys = cleanedKeys
	if next.WarpPoolSize < 1 {
		next.WarpPoolSize = 1
	} else if next.WarpPoolSize > 32 {
		next.WarpPoolSize = 32
	}
	if next.MaxAttempts < 1 {
		next.MaxAttempts = 1
	}
	if next.TimeoutSeconds < 10 {
		next.TimeoutSeconds = 10
	}
	if next.MaxIdleConns < 16 {
		next.MaxIdleConns = 16
	}

	if err := SaveConfig(a.stateDir, &next); err != nil {
		a.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.cfg = &next
	a.mu.Unlock()

	if err := a.pm.Restart(&next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "saved, but restart failed: " + err.Error()})
		return
	}

	secure := strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    adminCookieToken(next.AdminKey),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   86400 * 7,
	})

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": next})
}

func (a *App) handleRotate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	if err := a.pm.Restart(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleTestChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var reqBody struct {
		Model    string    `json:"model"`
		Prompt   string    `json:"prompt"`
		Messages []chatMsg `json:"messages"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&reqBody)
	if reqBody.Model == "" {
		reqBody.Model = "glm-5.3-flash"
	}
	msgs := reqBody.Messages
	if len(msgs) == 0 {
		prompt := reqBody.Prompt
		if prompt == "" {
			prompt = "Reply with only the number 42."
		}
		msgs = []chatMsg{{Role: "user", Content: prompt}}
	}

	a.mu.RLock()
	listenPort := a.cfg.ListenPort
	var apiKey string
	if len(a.cfg.APIKeys) > 0 {
		apiKey = a.cfg.APIKeys[0]
	}
	a.mu.RUnlock()

	payload, _ := json.Marshal(map[string]any{
		"model":    reqBody.Model,
		"stream":   false,
		"messages": msgs,
	})

	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", listenPort), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := a.httpClient.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "latency_ms": latency, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          resp.StatusCode == 200,
		"status_code": resp.StatusCode,
		"latency_ms":  latency,
		"body":        string(raw),
	})
}

func (a *App) handleOpenCodeConfig(w http.ResponseWriter, r *http.Request) {
	a.mu.RLock()
	var apiKey string
	if len(a.cfg.APIKeys) > 0 {
		apiKey = a.cfg.APIKeys[0]
	}
	a.mu.RUnlock()

	scheme := "http"
	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if xfHost := r.Header.Get("X-Forwarded-Host"); xfHost != "" {
		host = xfHost
	}
	baseURL := fmt.Sprintf("%s://%s/v1", scheme, host)

	freeOC, _, _, _ := a.registry.GetAll(false)
	ids := make([]string, 0, len(freeOC))
	for _, m := range freeOC {
		ids = append(ids, m.ID)
	}

	data, err := BuildOpenCodeConfig(baseURL, apiKey, ids)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="opencode.json"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", a.handleHealthz)
	mux.HandleFunc("/health", a.handleHealthz)
	mux.HandleFunc("/v1/models", a.handleV1Models)
	mux.HandleFunc("/v1/chat/completions", a.handleV1Chat)
	mux.HandleFunc("/v1/images/generations", a.handleDeepAIImageGen)
	mux.HandleFunc("/v1/images/edits", a.handleDeepAIImageEdit)
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		if !a.isValidClientKey(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "invalid api key"}})
			return
		}
		a.proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("/admin/api/login", a.handleLogin)
	mux.HandleFunc("/admin/api/logout", a.handleLogout)
	mux.HandleFunc("/admin/api/state", a.requireAdmin(a.handleGetState))
	mux.HandleFunc("/admin/api/sync-models", a.requireAdmin(a.handleSyncModels))
	mux.HandleFunc("/admin/api/auto-free", a.requireAdmin(a.handleAutoFree))
	mux.HandleFunc("/admin/api/gate-probe", a.requireAdmin(a.handleGateProbe))
	mux.HandleFunc("/admin/api/config", a.requireAdmin(a.handleUpdateConfig))
	mux.HandleFunc("/admin/api/rotate", a.requireAdmin(a.handleRotate))
	mux.HandleFunc("/admin/api/test", a.requireAdmin(a.handleTestChat))
	mux.HandleFunc("/admin/api/opencode-config", a.requireAdmin(a.handleOpenCodeConfig))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/dashboard" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(dashboardHTML)
	})
	return mux
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		port := envInt("PORT", envInt("LISTEN_PORT", 8080))
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err != nil || resp.StatusCode >= 500 {
			os.Exit(1)
		}
		os.Exit(0)
	}

	stateDir := os.Getenv("STATE_DIR")
	if stateDir == "" {
		stateDir = "/var/lib/opencode2api"
	}
	engineBin := os.Getenv("ENGINE_BIN")
	if engineBin == "" {
		engineBin = "/usr/local/bin/docker-entrypoint"
	}

	cfg, firstBoot, err := LoadOrInitConfig(stateDir)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}
	if firstBoot {
		fmt.Println("============================================================")
		fmt.Println("  OpenCode Unlimited Gateway — Initial Setup Complete")
		fmt.Printf("  Listen Port : %d\n", cfg.ListenPort)
		fmt.Printf("  API Key     : %s\n", cfg.APIKeys[0])
		fmt.Printf("  Admin Key   : %s\n", cfg.AdminKey)
		fmt.Printf("  WARP Stack  : %s (pool=%d, ipv6=%q)\n", cfg.WarpStack, cfg.WarpPoolSize, cfg.WarpSourceIPv6)
		fmt.Println("============================================================")
	}

	pm := NewProcessManager(stateDir, engineBin)
	if err := pm.Start(cfg); err != nil {
		log.Fatalf("failed to start child processes: %v", err)
	}

	app, err := NewApp(stateDir, cfg, pm)
	if err != nil {
		log.Fatalf("failed to initialize gateway: %v", err)
	}

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.ListenPort),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("OpenCode Unlimited Gateway listening on :%d", cfg.ListenPort)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Println("Shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	pm.Stop()
}
