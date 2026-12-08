package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed deepai-provider.json
var deepaiProviderJSON []byte

// GatewayConfig holds all user-editable settings for the gateway and opencode2api engine.
type GatewayConfig struct {
	ConfigVersion          int      `json:"config_version,omitempty"`
	AdminKey               string   `json:"admin_key"`
	APIKeys                []string `json:"api_keys"`
	ListenPort             int      `json:"listen_port"`
	EnginePort             int      `json:"engine_port"`
	WarpEnabled            bool     `json:"warp_enabled"`
	WarpPoolSize           int      `json:"warp_pool_size"`
	WarpStack              string   `json:"warp_stack"`
	WarpSourceIPv6         string   `json:"warp_source_ipv6"`
	WarpAcceptTOS          bool     `json:"warp_accept_tos"`
	EnableTor              bool     `json:"enable_tor"`
	Proxies                []string `json:"proxies"`
	DeepAIAPIKey           string   `json:"deepai_api_key"`
	MaxAttempts            int      `json:"max_attempts"`
	TimeoutSeconds         int      `json:"timeout_seconds"`
	MaxIdleConns           int      `json:"max_idle_conns"`
	FailureCooldownSeconds int      `json:"failure_cooldown_seconds"`
}

func randomToken(prefix string, nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return prefix + "fallback-change-me"
	}
	return prefix + hex.EncodeToString(b)
}

func envBool(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// DetectGlobalIPv6Prefix inspects local network interfaces for a global unicast IPv6 /64 prefix.
func DetectGlobalIPv6Prefix() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP
			if ip == nil || ip.To4() != nil || !ip.IsGlobalUnicast() {
				continue
			}
			// Skip unique local addresses (fc00::/7)
			if ip[0]&0xfe == 0xfc {
				continue
			}
			masked := ip.Mask(net.CIDRMask(64, 128))
			return fmt.Sprintf("%s/64", masked.String())
		}
	}
	return ""
}

func defaultConfig() *GatewayConfig {
	port := envInt("PORT", envInt("LISTEN_PORT", 8080))
	enginePort := envInt("ENGINE_PORT", 18080)

	var apiKeys []string
	if raw := strings.TrimSpace(os.Getenv("API_KEY")); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			if k = strings.TrimSpace(k); k != "" {
				apiKeys = append(apiKeys, k)
			}
		}
	} else if raw := strings.TrimSpace(os.Getenv("OPENCODE2API_SERVER_KEYS")); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			if k = strings.TrimSpace(k); k != "" {
				apiKeys = append(apiKeys, k)
			}
		}
	}
	if len(apiKeys) == 0 {
		apiKeys = []string{randomToken("ocu-", 18)}
	}

	adminKey := strings.TrimSpace(os.Getenv("ADMIN_KEY"))
	if adminKey == "" {
		adminKey = randomToken("adm-", 18)
	}

	sourceV6 := strings.TrimSpace(os.Getenv("WARP_SOURCE_IPV6"))
	if sourceV6 == "" || strings.EqualFold(sourceV6, "auto") {
		sourceV6 = DetectGlobalIPv6Prefix()
	}

	stack := strings.TrimSpace(os.Getenv("WARP_STACK"))
	if stack == "" {
		if sourceV6 != "" {
			stack = "ipv6"
		} else {
			stack = "dual"
		}
	}

	var proxies []string
	if raw := strings.TrimSpace(os.Getenv("PROXIES")); raw != "" {
		for _, p := range strings.Split(raw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				proxies = append(proxies, p)
			}
		}
	}

	poolSize := envInt("WARP_POOL_SIZE", 6)
	if poolSize < 1 {
		poolSize = 1
	} else if poolSize > 32 {
		poolSize = 32
	}

	return &GatewayConfig{
		ConfigVersion:          2,
		AdminKey:               adminKey,
		APIKeys:                apiKeys,
		ListenPort:             port,
		EnginePort:             enginePort,
		WarpEnabled:            envBool("WARP_ENABLED", true),
		WarpPoolSize:           poolSize,
		WarpStack:              stack,
		WarpSourceIPv6:         sourceV6,
		WarpAcceptTOS:          envBool("WARP_ACCEPT_TOS", true),
		EnableTor:              envBool("ENABLE_TOR", true),
		Proxies:                proxies,
		DeepAIAPIKey:           strings.TrimSpace(os.Getenv("DEEPAI_API_KEY")),
		MaxAttempts:            envInt("RETRY_MAX_ATTEMPTS", 8),
		TimeoutSeconds:         envInt("RETRY_TIMEOUT_SECONDS", 180),
		MaxIdleConns:           envInt("MAX_IDLE_CONNS", 256),
		FailureCooldownSeconds: envInt("FAILURE_COOLDOWN_SECONDS", 10),
	}
}

// LoadOrInitConfig loads gateway.json from stateDir, or creates it from env vars on first boot.
func LoadOrInitConfig(stateDir string) (*GatewayConfig, bool, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, err
	}
	gwPath := filepath.Join(stateDir, "gateway.json")
	data, err := os.ReadFile(gwPath)
	if err == nil {
		var cfg GatewayConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, false, fmt.Errorf("invalid gateway.json: %w", err)
		}
		if cfg.ListenPort == 0 {
			cfg.ListenPort = 8080
		}
		if cfg.EnginePort == 0 {
			cfg.EnginePort = 18080
		}
		if len(cfg.APIKeys) == 0 {
			cfg.APIKeys = []string{randomToken("ocu-", 18)}
		}
		if cfg.AdminKey == "" {
			cfg.AdminKey = randomToken("adm-", 18)
		}
		if cfg.ConfigVersion < 2 {
			cfg.ConfigVersion = 2
			if envBool("ENABLE_TOR", false) {
				cfg.EnableTor = true
			}
			_ = SaveConfig(stateDir, &cfg)
		}
		return &cfg, false, nil
	}

	cfg := defaultConfig()
	if err := SaveConfig(stateDir, cfg); err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

// SaveConfig writes gateway.json and the rendered opencode2api config.json to stateDir.
func SaveConfig(stateDir string, cfg *GatewayConfig) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	gwBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stateDir, "gateway.json"), gwBytes, 0o600); err != nil {
		return err
	}
	engBytes, err := RenderEngineConfig(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, "config.json"), engBytes, 0o644)
}

// RenderEngineConfig builds the opencode2api config.json payload.
func RenderEngineConfig(cfg *GatewayConfig) ([]byte, error) {
	proxies := make([]string, 0, len(cfg.Proxies)+2)
	for _, p := range cfg.Proxies {
		if p = strings.TrimSpace(p); p != "" {
			proxies = append(proxies, p)
		}
	}
	if cfg.EnableTor {
		proxies = append(proxies, "socks5://127.0.0.1:19050")
	}
	if len(proxies) == 0 {
		proxies = append(proxies, "direct")
	}

	stack := cfg.WarpStack
	if stack == "" {
		stack = "dual"
	}
	maxAttempts := cfg.MaxAttempts
	if stack != "ipv6" && maxAttempts > 2 {
		maxAttempts = 2
	}

	payload := map[string]any{
		"listen":      fmt.Sprintf("127.0.0.1:%d", cfg.EnginePort),
		"server_keys": cfg.APIKeys,
		"zen_keys":    []string{},
		"go_keys":     []string{},
		"anonymous":   true,
		"warp": map[string]any{
			"enabled":     cfg.WarpEnabled && cfg.WarpAcceptTOS,
			"pool_size":   cfg.WarpPoolSize,
			"stack":       stack,
			"source_ipv6": cfg.WarpSourceIPv6,
		},
		"proxies":   proxies,
		"proxyfile": "",
		"upstream": map[string]any{
			"zen":       "https://opencode.ai/zen",
			"go":        "https://opencode.ai/zen/go",
			"anonymous": "https://opencode.ai/inference",
		},
		"retry": map[string]any{
			"max_attempts":    maxAttempts,
			"timeout_seconds": cfg.TimeoutSeconds,
		},
		"models": map[string]any{
			"refresh_seconds": 300,
			"protocols":       map[string]any{},
			"free_only":       true,
		},
		"performance": map[string]any{
			"max_idle_conns":              cfg.MaxIdleConns,
			"max_idle_conns_per_host":     64,
			"max_conns_per_host":          0,
			"idle_conn_timeout_seconds":   60,
			"connect_timeout_seconds":     8,
			"failure_cooldown_seconds":    cfg.FailureCooldownSeconds,
			"attempt_timeout_seconds":     0,
			"first_event_timeout_seconds": 0,
		},
		"logging": map[string]any{
			"level":               "info",
			"ring_size":           500,
			"dump_request_bodies": false,
		},
		"webui": map[string]any{
			"enabled": false,
		},
	}
	return json.MarshalIndent(payload, "", "  ")
}

// BuildOpenCodeConfig generates an opencode.json with OpenCode Unlimited + DeepAI free models.
func BuildOpenCodeConfig(baseURL, apiKey string, liveModels []string) ([]byte, error) {
	var deepai any
	if err := json.Unmarshal(deepaiProviderJSON, &deepai); err != nil {
		return nil, err
	}

	ocModels := make(map[string]any)
	for _, m := range liveModels {
		if m = strings.TrimSpace(m); m != "" {
			ocModels[m] = map[string]any{
				"name": m + " (Unlimited)",
			}
		}
	}
	if len(ocModels) == 0 {
		for _, m := range []string{
			"deepseek-v4.1-flash-free",
			"beam-free",
			"mimo-v2.6-flash-free",
			"muse-spark-1.2-contributor-free",
		} {
			ocModels[m] = map[string]any{"name": m + " (Unlimited)"}
		}
	}

	baseURL = strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(baseURL, "/v1") {
		baseURL += "/v1"
	}

	doc := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"opencode-unlimited": map[string]any{
				"name":    "OpenCode Unlimited",
				"package": "@ai-sdk/openai-compatible",
				"options": map[string]any{
					"baseURL": baseURL,
					"apiKey":  apiKey,
				},
				"models": ocModels,
			},
			"deepai": deepai,
		},
	}
	return json.MarshalIndent(doc, "", "  ")
}
