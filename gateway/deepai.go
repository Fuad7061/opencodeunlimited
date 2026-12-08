package main

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/bits"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	deepaiUpstream = "https://api.deepai.org/hacking_is_a_serious_crime"
	deepaiUA       = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/156.0.8078.47 Safari/537.36"
	deepaiImgUA    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	deepaiSalt     = "hackers_become_a_little_stinkier_every_time_they_hack"
)

// DeepAIFreeModels lists the anonymous-verified free models supported by deepai2api.
var DeepAIFreeModels = []string{
	"standard",
	"glm-5.3-flash",
	"deepseek-v4.1-flash",
	"qwen3.8-flash",
	"gpt-6-luna",
	"tencent-hy3",
	"gemma-4",
	"gpt-oss-120b",
	"llama-3.3-70b-instruct",
	"llama-3.1-8b-instant",
	"claude-haiku-5-5",
}

// DeepAIImageModels lists supported DeepAI image generator models for /v1/images/generations.
var DeepAIImageModels = []string{
	"fantasy-world-generator",
	"cyberpunk-generator",
	"text2img",
	"anime-portrait-generator",
	"3d-objects-generator",
	"cute-creature-generator",
}

func isDeepAIModel(model string) (string, bool) {
	m := strings.TrimSpace(model)
	if strings.HasPrefix(m, "deepai/") {
		m = strings.TrimPrefix(m, "deepai/")
		for _, fm := range DeepAIFreeModels {
			if fm == m {
				return fm, true
			}
		}
		return "standard", true
	}
	for _, fm := range DeepAIFreeModels {
		if fm == m {
			return fm, true
		}
	}
	return "", false
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newUUIDv4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func deepaiTryitKey(ua string) string {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000_000))
	randStr := "12345678901"
	if err == nil {
		randStr = n.String()
	}
	inner := md5Hex(ua + randStr + deepaiSalt)
	mid := md5Hex(ua + inner)
	return "tryit-" + randStr + "-" + md5Hex(ua+mid)
}

// deepaiImageHash ports DeepAI's frontend myhashfunction used by /api/text2img, style generators, and /api/image-editor.
func deepaiImageHash(input string) string {
	var a [64]int32
	for b := 0; b < 64; b++ {
		v := math.Mod(float64(b+1), math.Pi)
		a[b] = int32(int64(4294967296.0 * math.Sin(v)))
	}
	data := append([]byte(input), 0x80)
	kLen := len(data) - 1
	c := (kLen/4 + 2) | 15
	h := make([]int32, c+16)
	c--
	h[c] = int32(8 * kLen)
	for i := kLen; i >= 0; i-- {
		h[i>>2] |= int32(data[i]) << (8 * uint(i&3))
	}
	sTable := [16]int{7, 12, 17, 22, 5, 9, 14, 20, 4, 11, 16, 23, 6, 10, 15, 21}
	dInit := int32(1732584193)
	eInit := int32(-271733879)
	g := [4]int32{dInit, eInit, ^dInit, ^eInit}
	for b := 0; b < c; b += 16 {
		l := 0
		kv := g
		for l < 64 {
			d := kv[1]
			e := kv[2]
			f := kv[3]
			sec := l >> 4
			var fn, gIdx int32
			switch sec {
			case 0:
				fn = (d & e) | (^d & f)
				gIdx = int32(l)
			case 1:
				fn = (f & d) | (^f & e)
				gIdx = int32(5*l + 1)
			case 2:
				fn = d ^ e ^ f
				gIdx = int32(3*l + 5)
			default:
				fn = e ^ (d | ^f)
				gIdx = int32(7 * l)
			}
			sum := kv[0] + fn + a[l] + h[b|int(gIdx&15)]
			shift := sTable[4*sec+(l&3)]
			l++
			rot := int32(bits.RotateLeft32(uint32(sum), shift))
			kv = [4]int32{f, d + rot, d, e}
		}
		for i := 3; i >= 0; i-- {
			g[i] += kv[i]
		}
	}
	var out [32]byte
	const hexDigits = "0123456789abcdef"
	for l := 0; l < 32; l++ {
		nib := (uint32(g[l>>3]) >> (4 * uint(1^(l&7)))) & 15
		out[31-l] = hexDigits[nib]
	}
	return string(out[:])
}

func deepaiImageTryitKey(ua string) string {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000_000))
	randStr := "12345678901"
	if err == nil {
		randStr = n.String()
	}
	inner := deepaiImageHash(ua + randStr + deepaiSalt)
	mid := deepaiImageHash(ua + inner)
	return "tryit-" + randStr + "-" + deepaiImageHash(ua+mid)
}

func randomDeviceID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type chatMsg struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

func contentToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var sb strings.Builder
		for _, item := range t {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	default:
		if v == nil {
			return ""
		}
		return fmt.Sprintf("%v", v)
	}
}

func toDeepAIChatHistory(messages []chatMsg) []map[string]string {
	var turns []map[string]string
	var sysParts []string
	for _, m := range messages {
		txt := contentToString(m.Content)
		switch m.Role {
		case "system":
			if txt != "" {
				sysParts = append(sysParts, txt)
			}
		case "user", "assistant":
			turns = append(turns, map[string]string{"role": m.Role, "content": txt})
		}
	}
	sys := strings.Join(sysParts, "\n")
	if sys != "" {
		if len(turns) > 0 && turns[0]["role"] == "user" {
			turns[0]["content"] = sys + "\n\n" + turns[0]["content"]
		} else {
			turns = append([]map[string]string{{"role": "user", "content": sys}}, turns...)
		}
	}
	if len(turns) == 0 {
		turns = append(turns, map[string]string{"role": "user", "content": "hi"})
	}
	return turns
}

func (a *App) handleDeepAIChat(w http.ResponseWriter, r *http.Request, model string, messages []chatMsg, stream bool) {
	historyBytes, _ := json.Marshal(toDeepAIChatHistory(messages))

	form := url.Values{}
	form.Set("chat_style", "chat")
	form.Set("language", "en")
	form.Set("web_access_enabled", "true")
	form.Set("sandbox_enabled", "false")
	form.Set("chatHistory", string(historyBytes))
	form.Set("model", model)
	form.Set("session_uuid", newUUIDv4())
	form.Set("sensitivity_request_id", newUUIDv4())
	form.Set("tool_activity_support", "1")
	form.Set("thinking_image_tool_support", "1")
	form.Set("hacker_is_stinky", "very_stinky")
	form.Set("enabled_tools", `["image_generator","image_editor"]`)
	encodedForm := form.Encode()

	var resp *http.Response
	var lastErr string
	for _, proxyStr := range a.egressCandidates() {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, deepaiUpstream, strings.NewReader(encodedForm))
		if err != nil {
			lastErr = err.Error()
			continue
		}
		req.Header.Set("api-key", deepaiTryitKey(deepaiUA))
		req.Header.Set("User-Agent", deepaiUA)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://deepai.org")
		req.Header.Set("Referer", "https://deepai.org/chat")

		client := a.buildOpenCodeClient(proxyStr)
		rResp, err := client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if rResp.StatusCode == http.StatusTooManyRequests || rResp.StatusCode == http.StatusForbidden {
			detail, _ := io.ReadAll(io.LimitReader(rResp.Body, 512))
			rResp.Body.Close()
			if strings.Contains(proxyStr, "19050") {
				a.pm.RenewTorCircuit()
			}
			lastErr = fmt.Sprintf("deepai %d via %s: %s", rResp.StatusCode, proxyStr, string(detail))
			continue
		}
		resp = rResp
		break
	}
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": "deepai upstream failed across all routes: " + lastErr}})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": fmt.Sprintf("deepai upstream %d: %s", resp.StatusCode, string(detail))}})
		return
	}

	id := "chatcmpl-" + strings.ReplaceAll(newUUIDv4(), "-", "")[:24]
	now := time.Now().Unix()

	if !stream {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": err.Error()}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": now,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": string(raw)},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	flusher, _ := w.(http.Flusher)

	sendChunk := func(delta map[string]any, finish any) {
		payload, _ := json.Marshal(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": now,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		if flusher != nil {
			flusher.Flush()
		}
	}

	sendChunk(map[string]any{"role": "assistant"}, nil)
	reader := bufio.NewReader(resp.Body)
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunk := string(bytes.ToValidUTF8(buf[:n], []byte("")))
			sendChunk(map[string]any{"content": chunk}, nil)
		}
		if err != nil {
			break
		}
	}
	sendChunk(map[string]any{}, "stop")
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// handleDeepAIImageGen exposes OpenAI-compatible POST /v1/images/generations using DeepAI text2img.
func (a *App) handleDeepAIImageGen(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]string{"message": "method not allowed"}})
		return
	}
	if !a.isValidClientKey(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "invalid api key"}})
		return
	}

	a.mu.RLock()
	daKey := strings.TrimSpace(a.cfg.DeepAIAPIKey)
	a.mu.RUnlock()

	var reqBody struct {
		Prompt       string `json:"prompt"`
		Model        string `json:"model"`
		Size         string `json:"size"`
		Width        any    `json:"width"`
		Height       any    `json:"height"`
		Quality      string `json:"quality"`
		MagicRewrite *bool  `json:"magic_rewrite"`
		UseOldModel  *bool  `json:"use_old_model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32768)).Decode(&reqBody); err != nil || strings.TrimSpace(reqBody.Prompt) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "prompt is required"}})
		return
	}
	endpoint := strings.TrimSpace(reqBody.Model)
	if endpoint == "" || endpoint == "dall-e-3" || endpoint == "dall-e-2" {
		endpoint = "fantasy-world-generator"
	}
	endpoint = strings.TrimPrefix(endpoint, "deepai/")

	width, height := "832", "448"
	if reqBody.Size != "" {
		parts := strings.Split(strings.ToLower(strings.TrimSpace(reqBody.Size)), "x")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			width, height = parts[0], parts[1]
		}
	}
	if reqBody.Width != nil {
		width = fmt.Sprintf("%v", reqBody.Width)
	}
	if reqBody.Height != nil {
		height = fmt.Sprintf("%v", reqBody.Height)
	}
	version := "hd"
	if strings.EqualFold(reqBody.Quality, "standard") {
		version = "standard"
	}
	magicRewrite := "true"
	if reqBody.MagicRewrite != nil && !*reqBody.MagicRewrite {
		magicRewrite = "false"
	}
	useOldModel := "false"
	if reqBody.UseOldModel != nil && *reqBody.UseOldModel {
		useOldModel = "true"
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("text", reqBody.Prompt)
	_ = mw.WriteField("width", width)
	_ = mw.WriteField("height", height)
	_ = mw.WriteField("image_generator_version", version)
	_ = mw.WriteField("use_old_model", useOldModel)
	_ = mw.WriteField("magic_rewrite", magicRewrite)
	_ = mw.WriteField("generation_source", "img")
	_ = mw.Close()
	payload := buf.Bytes()
	ct := mw.FormDataContentType()

	var resp *http.Response
	var lastErr string
	for _, proxyStr := range a.egressCandidates() {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://api.deepai.org/api/"+endpoint, bytes.NewReader(payload))
		if err != nil {
			lastErr = err.Error()
			continue
		}
		keyToUse := daKey
		if keyToUse == "" {
			keyToUse = deepaiImageTryitKey(deepaiImgUA)
		}
		req.Header.Set("api-key", keyToUse)
		req.Header.Set("User-Agent", deepaiImgUA)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Cookie", "deepai_device_id="+randomDeviceID())
		req.Header.Set("sec-ch-ua", `"Chromium";v="158", "Not.A/Brand";v="24", "Google Chrome";v="158"`)
		req.Header.Set("sec-ch-ua-mobile", "?0")
		req.Header.Set("sec-ch-ua-platform", `"macOS"`)
		req.Header.Set("Origin", "https://deepai.org")

		client := a.buildOpenCodeClient(proxyStr)
		rResp, err := client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if rResp.StatusCode == http.StatusTooManyRequests || rResp.StatusCode == http.StatusForbidden || (daKey == "" && rResp.StatusCode == http.StatusUnauthorized) {
			rawErr, _ := io.ReadAll(io.LimitReader(rResp.Body, 512))
			rResp.Body.Close()
			if strings.Contains(proxyStr, "19050") {
				a.pm.RenewTorCircuit()
			}
			lastErr = fmt.Sprintf("HTTP %d: %s", rResp.StatusCode, string(rawErr))
			continue
		}
		resp = rResp
		break
	}
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": lastErr}})
		return
	}
	defer resp.Body.Close()

	var out struct {
		ID        string `json:"id"`
		OutputURL string `json:"output_url"`
		Status    string `json:"status"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32768))
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK || out.OutputURL == "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": fmt.Sprintf("deepai image error (%d): %s", resp.StatusCode, string(raw))}})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"data": []map[string]string{
			{"url": out.OutputURL},
		},
	})
}

// handleDeepAIImageEdit exposes OpenAI-compatible POST /v1/images/edits using DeepAI image-editor.
func (a *App) handleDeepAIImageEdit(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]string{"message": "method not allowed"}})
		return
	}
	if !a.isValidClientKey(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "invalid api key"}})
		return
	}

	a.mu.RLock()
	daKey := strings.TrimSpace(a.cfg.DeepAIAPIKey)
	a.mu.RUnlock()

	var reqBody struct {
		Image        string `json:"image"`
		Prompt       string `json:"prompt"`
		Quality      string `json:"quality"`
		MagicRewrite *bool  `json:"magic_rewrite"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32768)).Decode(&reqBody); err != nil || strings.TrimSpace(reqBody.Image) == "" || strings.TrimSpace(reqBody.Prompt) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "image URL and prompt are required"}})
		return
	}

	version := "hd"
	if strings.EqualFold(reqBody.Quality, "standard") {
		version = "standard"
	}
	magicRewrite := "true"
	if reqBody.MagicRewrite != nil && !*reqBody.MagicRewrite {
		magicRewrite = "false"
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("image", strings.TrimSpace(reqBody.Image))
	_ = mw.WriteField("text", strings.TrimSpace(reqBody.Prompt))
	_ = mw.WriteField("image_generator_version", version)
	_ = mw.WriteField("magic_rewrite", magicRewrite)
	_ = mw.Close()
	payload := buf.Bytes()
	ct := mw.FormDataContentType()

	var resp *http.Response
	var lastErr string
	for _, proxyStr := range a.egressCandidates() {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://api.deepai.org/api/image-editor", bytes.NewReader(payload))
		if err != nil {
			lastErr = err.Error()
			continue
		}
		keyToUse := daKey
		if keyToUse == "" {
			keyToUse = deepaiImageTryitKey(deepaiImgUA)
		}
		req.Header.Set("api-key", keyToUse)
		req.Header.Set("User-Agent", deepaiImgUA)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Cookie", "deepai_device_id="+randomDeviceID())
		req.Header.Set("sec-ch-ua", `"Chromium";v="158", "Not.A/Brand";v="24", "Google Chrome";v="158"`)
		req.Header.Set("sec-ch-ua-mobile", "?0")
		req.Header.Set("sec-ch-ua-platform", `"macOS"`)
		req.Header.Set("Origin", "https://deepai.org")

		client := a.buildOpenCodeClient(proxyStr)
		rResp, err := client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if rResp.StatusCode == http.StatusTooManyRequests || rResp.StatusCode == http.StatusForbidden || (daKey == "" && rResp.StatusCode == http.StatusUnauthorized) {
			rawErr, _ := io.ReadAll(io.LimitReader(rResp.Body, 512))
			rResp.Body.Close()
			if strings.Contains(proxyStr, "19050") {
				a.pm.RenewTorCircuit()
			}
			lastErr = fmt.Sprintf("HTTP %d: %s", rResp.StatusCode, string(rawErr))
			continue
		}
		resp = rResp
		break
	}
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": lastErr}})
		return
	}
	defer resp.Body.Close()

	var out struct {
		ID        string `json:"id"`
		OutputURL string `json:"output_url"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32768))
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK || out.OutputURL == "" {
		hint := ""
		if daKey == "" && resp.StatusCode == http.StatusUnauthorized {
			hint = " (Tip: set DEEPAI_API_KEY in Settings & Egress)"
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": fmt.Sprintf("deepai image-editor error (%d)%s: %s", resp.StatusCode, hint, string(raw))}})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"data": []map[string]string{
			{"url": out.OutputURL},
		},
	})
}
