package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ModelInfo describes a model returned from OpenCode or DeepAI.
type ModelInfo struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Provider    string  `json:"provider"` // "opencode" or "deepai"
	Free        bool    `json:"free"`
	Price       float64 `json:"price"`
	Context     int     `json:"context"`
	OutputLimit int     `json:"output_limit"`
	Description string  `json:"description,omitempty"`
	Reasoning   bool    `json:"reasoning"`
	Tools       bool    `json:"tools"`
}

// ModelRegistry caches live models from opencode.ai/zen/v1/models and deepai.org/styles.
type ModelRegistry struct {
	mu           sync.RWMutex
	opencodeAll  []ModelInfo
	opencodeFree []ModelInfo
	deepaiImages []ModelInfo
	lastSync     time.Time
	lastError    string
	client       *http.Client
}

func NewModelRegistry() *ModelRegistry {
	return &ModelRegistry{
		client: &http.Client{Timeout: 8 * time.Second},
	}
}

func (mr *ModelRegistry) GetAll(force bool) (freeModels []ModelInfo, allOpenCode []ModelInfo, lastSync time.Time, lastErr string) {
	mr.mu.RLock()
	fresh := !force && !mr.lastSync.IsZero() && time.Since(mr.lastSync) < 5*time.Minute
	if fresh {
		free := append([]ModelInfo(nil), mr.opencodeFree...)
		all := append([]ModelInfo(nil), mr.opencodeAll...)
		ts := mr.lastSync
		errStr := mr.lastError
		mr.mu.RUnlock()
		return free, all, ts, errStr
	}
	mr.mu.RUnlock()

	_ = mr.Sync()

	mr.mu.RLock()
	defer mr.mu.RUnlock()
	return append([]ModelInfo(nil), mr.opencodeFree...),
		append([]ModelInfo(nil), mr.opencodeAll...),
		mr.lastSync,
		mr.lastError
}

// Sync fetches live models from https://opencode.ai/zen/v1/models.
func (mr *ModelRegistry) Sync() error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://opencode.ai/zen/v1/models", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "opencode/1.19.0")

	resp, err := mr.client.Do(req)
	if err != nil {
		mr.mu.Lock()
		mr.lastError = err.Error()
		mr.mu.Unlock()
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("opencode models endpoint returned HTTP %d", resp.StatusCode)
		mr.mu.Lock()
		mr.lastError = err.Error()
		mr.mu.Unlock()
		return err
	}

	var raw struct {
		Data []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Limit       struct {
				Context int `json:"context"`
				Output  int `json:"output"`
			} `json:"limit"`
			Capabilities struct {
				Tools struct {
					Supported bool `json:"supported"`
				} `json:"tools"`
				Reasoning struct {
					Supported bool `json:"supported"`
				} `json:"reasoning"`
			} `json:"capabilities"`
			Cost struct {
				Text struct {
					Input struct {
						Price *float64 `json:"price"`
					} `json:"input"`
				} `json:"text"`
			} `json:"cost"`
		} `json:"data"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		mr.mu.Lock()
		mr.lastError = err.Error()
		mr.mu.Unlock()
		return err
	}

	all := make([]ModelInfo, 0, len(raw.Data))
	free := make([]ModelInfo, 0, 16)
	for _, m := range raw.Data {
		price := -1.0
		isFree := false
		if m.Cost.Text.Input.Price != nil {
			price = *m.Cost.Text.Input.Price
			isFree = price == 0
		}
		name := m.Name
		if name == "" {
			name = m.ID
		}
		info := ModelInfo{
			ID:          m.ID,
			Name:        name,
			Provider:    "opencode",
			Free:        isFree,
			Price:       price,
			Context:     m.Limit.Context,
			OutputLimit: m.Limit.Output,
			Description: m.Description,
			Reasoning:   m.Capabilities.Reasoning.Supported,
			Tools:       m.Capabilities.Tools.Supported,
		}
		all = append(all, info)
		if isFree {
			free = append(free, info)
		}
	}

	mr.mu.Lock()
	mr.opencodeAll = all
	mr.opencodeFree = free
	mr.lastSync = time.Now()
	mr.lastError = ""
	mr.mu.Unlock()

	if imgs := mr.syncDeepAIStyles(); len(imgs) > 0 {
		mr.mu.Lock()
		mr.deepaiImages = imgs
		mr.mu.Unlock()
	}
	return nil
}

var (
	stylesSelectRe = regexp.MustCompile(`(?s)id="styles-dropdown-styles"[^>]*>(.*?)</select>`)
	stylesOptRe    = regexp.MustCompile(`<option\s+value="([^"]+)"[^>]*>([^<]+)</option>`)
)

func (mr *ModelRegistry) syncDeepAIStyles() []ModelInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://deepai.org/styles", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", deepaiImgUA)
	resp, err := mr.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil
	}
	m := stylesSelectRe.FindSubmatch(raw)
	if len(m) < 2 {
		return nil
	}
	opts := stylesOptRe.FindAllSubmatch(m[1], -1)
	out := []ModelInfo{{
		ID:       "text2img",
		Name:     "AI Image Generator (Default)",
		Provider: "deepai-image",
		Free:     true,
	}}
	seen := map[string]bool{"text2img": true}
	for _, o := range opts {
		id := strings.TrimSpace(string(o[1]))
		label := strings.TrimSpace(html.UnescapeString(string(o[2])))
		if id == "" || id == "0" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, ModelInfo{
			ID:       id,
			Name:     label,
			Provider: "deepai-image",
			Free:     true,
		})
	}
	return out
}

// GetDeepAIImages returns the live-synced DeepAI image styles (or built-in fallback).
func (mr *ModelRegistry) GetDeepAIImages() []ModelInfo {
	mr.mu.RLock()
	imgs := append([]ModelInfo(nil), mr.deepaiImages...)
	mr.mu.RUnlock()
	if len(imgs) > 0 {
		return imgs
	}
	out := make([]ModelInfo, 0, len(DeepAIImageModels))
	for _, id := range DeepAIImageModels {
		out = append(out, ModelInfo{
			ID:       id,
			Name:     id,
			Provider: "deepai-image",
			Free:     true,
		})
	}
	return out
}

func DeepAIModelInfos() []ModelInfo {
	out := make([]ModelInfo, 0, len(DeepAIFreeModels))
	for _, id := range DeepAIFreeModels {
		out = append(out, ModelInfo{
			ID:       id,
			Name:     id,
			Provider: "deepai",
			Free:     true,
			Price:    0,
			Context:  128000,
			Tools:    true,
		})
	}
	return out
}
