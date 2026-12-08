package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestLoadOrInitConfigAndRender(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("ADMIN_KEY", "test-admin-key")
	t.Setenv("WARP_POOL_SIZE", "8")
	t.Setenv("ENABLE_TOR", "1")

	cfg, firstBoot, err := LoadOrInitConfig(dir)
	if err != nil {
		t.Fatalf("LoadOrInitConfig failed: %v", err)
	}
	if !firstBoot {
		t.Fatalf("expected firstBoot=true")
	}
	if cfg.AdminKey != "test-admin-key" || len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != "test-api-key" {
		t.Fatalf("unexpected keys: %+v", cfg)
	}

	raw, err := RenderEngineConfig(cfg)
	if err != nil {
		t.Fatalf("RenderEngineConfig failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid rendered json: %v", err)
	}
	proxies, _ := parsed["proxies"].([]any)
	foundTor := false
	for _, p := range proxies {
		if p == "socks5://127.0.0.1:19050" {
			foundTor = true
		}
	}
	if !foundTor {
		t.Fatalf("expected Tor proxy in rendered config, got %v", proxies)
	}
}

func TestBuildOpenCodeConfigIncludesDeepAI(t *testing.T) {
	data, err := BuildOpenCodeConfig("https://example.com", "ocu-123", []string{"beam-free"})
	if err != nil {
		t.Fatalf("BuildOpenCodeConfig failed: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	providers := doc["provider"].(map[string]any)
	if _, ok := providers["opencode-unlimited"]; !ok {
		t.Fatalf("missing opencode-unlimited provider")
	}
	deepai, ok := providers["deepai"].(map[string]any)
	if !ok {
		t.Fatalf("missing deepai provider")
	}
	models := deepai["models"].(map[string]any)
	if len(models) != 27 {
		t.Fatalf("expected 27 deepai models, got %d", len(models))
	}
}

func TestAdminAuthProtection(t *testing.T) {
	dir := t.TempDir()
	cfg := &GatewayConfig{
		AdminKey:   "secret-admin-key",
		APIKeys:    []string{"ocu-key"},
		ListenPort: 8080,
		EnginePort: 18080,
	}
	pm := NewProcessManager(dir, "/nonexistent")
	app, err := NewApp(dir, cfg, pm)
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	handler := app.routes()

	// Unauthenticated request to /admin/api/state must be 401
	req := httptest.NewRequest(http.MethodGet, "/admin/api/state", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin key, got %d", rec.Code)
	}

	// Wrong key must be 401
	req2 := httptest.NewRequest(http.MethodGet, "/admin/api/state", nil)
	req2.Header.Set("X-Admin-Key", "wrong")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong admin key, got %d", rec2.Code)
	}

	// Valid X-Admin-Key must be 200
	req3 := httptest.NewRequest(http.MethodGet, "/admin/api/state", nil)
	req3.Header.Set("X-Admin-Key", "secret-admin-key")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid admin key, got %d (%s)", rec3.Code, rec3.Body.String())
	}

	// Login endpoint sets HttpOnly cookie
	loginReq := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"admin_key":"secret-admin-key"}`))
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on login, got %d", loginRec.Code)
	}
	if len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("expected session cookie on login")
	}
}

func TestDeepAIImageTryitHash(t *testing.T) {
	if got := deepaiImageHash("abc"); got != "27f71e82d7f3696d0bf42dc389051009" {
		t.Fatalf("abc mismatch: got %s, want 27f71e82d7f3696d0bf42dc389051009", got)
	}
	inner := deepaiImageHash(deepaiImgUA + "70904659534" + deepaiSalt)
	mid := deepaiImageHash(deepaiImgUA + inner)
	got := deepaiImageHash(deepaiImgUA + mid)
	want := "2d46b5bd3046f8c72fa510909ad34ac2"
	if got != want {
		t.Fatalf("deepaiImageHash mismatch: got %s, want %s", got, want)
	}
}

func TestEngine429TriggersFailover(t *testing.T) {
	// Mock opencode2api returning /healthz=200 and /v1/chat/completions=429
	mockEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","warp":{"status":"ready"}}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Free usage limit reached"}}`))
	}))
	defer mockEngine.Close()

	u, _ := url.Parse(mockEngine.URL)
	port, _ := strconv.Atoi(u.Port())

	// Mock fallback proxy returning 200 SSE
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"model\":\"big-pickle\",\"choices\":[{\"delta\":{\"content\":\"ok-failover\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockProxy.Close()

	dir := t.TempDir()
	cfg := &GatewayConfig{
		AdminKey:   "adm-test",
		APIKeys:    []string{"ocu-test"},
		ListenPort: 8080,
		EnginePort: port,
		Proxies:    []string{mockProxy.URL},
	}
	pm := NewProcessManager(dir, "/nonexistent")
	app, err := NewApp(dir, cfg, pm)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"big-pickle","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ocu-test")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)

	// Verify it did NOT blindly return mockEngine's 429; it failed over to handleOpenCodeNative
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("expected failover away from 429, got 429")
	}
}
