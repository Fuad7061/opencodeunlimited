package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const opencodeUpstream = "https://opencode.ai/zen/v1/chat/completions"

// egressCandidates returns the ordered list of proxy URLs (and "direct") to try.
func (a *App) egressCandidates() []string {
	a.mu.RLock()
	configured := append([]string(nil), a.cfg.Proxies...)
	enableTor := a.cfg.EnableTor
	warpEnabled := a.cfg.WarpEnabled
	a.mu.RUnlock()

	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	for _, p := range configured {
		add(p)
	}
	if enableTor {
		add("socks5://127.0.0.1:19050")
	}
	if warpEnabled {
		if conn, err := net.DialTimeout("tcp", "127.0.0.1:40000", 150*time.Millisecond); err == nil {
			_ = conn.Close()
			add("socks5://127.0.0.1:40000")
		}
	}
	add("direct")
	return out
}

func hasReadTool(tools []any) bool {
	for _, t := range tools {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := m["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name == "read" {
				return true
			}
		}
		if name, _ := m["name"].(string); name == "read" {
			return true
		}
	}
	return false
}

func (a *App) buildOpenCodeClient(proxyStr string) *http.Client {
	tr := &http.Transport{
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	if proxyStr != "" && proxyStr != "direct" {
		if u, err := url.Parse(proxyStr); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: 60 * time.Second, Transport: tr}
}

// handleOpenCodeNative serves OpenCode free-tier models directly from Go using all 4 gates
// when the opencode2api child process is not running (e.g., local macOS without Docker).
func (a *App) handleOpenCodeNative(w http.ResponseWriter, r *http.Request, bodyBytes []byte) {
	var reqMap map[string]any
	if err := json.Unmarshal(bodyBytes, &reqMap); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "invalid json"}})
		return
	}

	callerStream, _ := reqMap["stream"].(bool)
	// Gate 4: upstream requires stream: true
	reqMap["stream"] = true

	// Gate 3: ensure a tool named literally `read` is present
	var tools []any
	if existing, ok := reqMap["tools"].([]any); ok {
		tools = existing
	}
	if !hasReadTool(tools) {
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "read",
				"description": "Read a file",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		})
	}
	reqMap["tools"] = tools

	upstreamPayload, _ := json.Marshal(reqMap)
	proxies := a.egressCandidates()

	// Build attempt list: custom proxies + up to 5 Tor circuits (with NEWNYM rotation) + direct
	type attempt struct {
		proxy string
		renew bool
	}
	var attempts []attempt
	for _, p := range proxies {
		if strings.Contains(p, "19050") {
			attempts = append(attempts,
				attempt{proxy: p, renew: false},
				attempt{proxy: p, renew: true},
				attempt{proxy: p, renew: true},
				attempt{proxy: p, renew: true},
				attempt{proxy: p, renew: true},
			)
		} else {
			attempts = append(attempts, attempt{proxy: p, renew: false})
		}
	}

	tryRequest := func(att attempt) (*http.Response, string) {
		if att.renew {
			a.pm.RenewTorCircuit()
			select {
			case <-r.Context().Done():
				return nil, "request cancelled"
			case <-time.After(1500 * time.Millisecond):
			}
		}
		client := a.buildOpenCodeClient(att.proxy)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, opencodeUpstream, bytes.NewReader(upstreamPayload))
		if err != nil {
			return nil, err.Error()
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer public")
		// Gate 1: User-Agent >= 1.18.0
		req.Header.Set("User-Agent", "opencode/1.19.0 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.14")
		// Gate 2: Canonical descending session ID
		req.Header.Set("x-opencode-session", canonicalSessionID())

		rResp, err := client.Do(req)
		if err != nil {
			return nil, err.Error()
		}
		if rResp.StatusCode == http.StatusTooManyRequests || rResp.StatusCode == http.StatusForbidden {
			raw, _ := io.ReadAll(io.LimitReader(rResp.Body, 512))
			rResp.Body.Close()
			return nil, fmt.Sprintf("HTTP %d via %s: %s", rResp.StatusCode, att.proxy, string(raw))
		}
		return rResp, ""
	}

	var resp *http.Response
	var lastErr string
	for _, att := range attempts {
		rResp, errMsg := tryRequest(att)
		if rResp != nil {
			resp = rResp
			break
		}
		lastErr = errMsg
	}

	// Lazy last-resort fallback: fetch public HTTP proxies if all configured routes (WARP/Tor/direct) failed
	if resp == nil && r.Context().Err() == nil {
		for _, fp := range fetchFreeHTTPProxies(r.Context(), 8) {
			rResp, errMsg := tryRequest(attempt{proxy: fp, renew: false})
			if rResp != nil {
				resp = rResp
				break
			}
			lastErr = errMsg
		}
	}

	if resp == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]string{
				"message": "OpenCode upstream refused all configured egress routes: " + lastErr,
			},
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	if callerStream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		flusher, _ := w.(http.Flusher)
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				_, _ = w.Write(line)
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
		}
		return
	}

	// Reassemble SSE stream into standard non-streaming JSON completion
	var contentBuf strings.Builder
	var modelName string
	var completionID string
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		if raw == "[DONE]" {
			break
		}
		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(raw), &chunk) == nil {
			if chunk.ID != "" {
				completionID = chunk.ID
			}
			if chunk.Model != "" {
				modelName = chunk.Model
			}
			if len(chunk.Choices) > 0 {
				contentBuf.WriteString(chunk.Choices[0].Delta.Content)
			}
		}
	}
	if completionID == "" {
		completionID = "chatcmpl-" + strings.ReplaceAll(newUUIDv4(), "-", "")[:24]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      completionID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelName,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": contentBuf.String()},
			"finish_reason": "stop",
		}},
		"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}

// fetchFreeHTTPProxies fetches a small batch of public HTTP proxies only when all primary routes fail.
func fetchFreeHTTPProxies(ctx context.Context, limit int) []string {
	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, "https://api.proxyscrape.com/v4/free-proxy-list/get?request=display_proxies&protocol=http&proxy_format=protocolipport&format=text&timeout=3000", nil)
	if err != nil {
		return nil
	}
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil
	}
	defer resp.Body.Close()
	var out []string
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 32*1024))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			out = append(out, line)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
