package ai

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	providerEcho   = "echo"
	providerOpenAI = "openai"

	defaultBaseURL         = "https://api.openai.com/v1"
	defaultTimeout         = 30 * time.Second
	defaultMaxTokens       = 1024
	defaultHistoryLimit    = 10
	defaultMaxToolRounds   = 3
	defaultMCPTimeout      = 10 * time.Second
	defaultKBBackend       = "state"
	maxHistoryLimit        = 100
	maxToolRoundsLimit     = 10
	maxRequestTokens       = 32768
	maxProviderTimeout     = 5 * time.Minute
	maxMCPServers          = 32
	defaultSystemPromptMax = 4000
)

// pluginConfig 是 plugins.ai 的解析结果。
type pluginConfig struct {
	enabled       bool
	provider      string
	baseURL       string
	apiKey        string
	model         string
	timeout       time.Duration
	maxTokens     int
	historyLimit  int
	historyChats  []string
	systemPrompt  string
	maxToolRounds int
	stream        bool
	tools         toolsConfig
	mcp           mcpConfig
	kb            kbConfig
}

type toolsConfig struct {
	allowed     []string
	permissions map[string]string
}

type mcpConfig struct {
	servers []mcpServerConfig
}

type mcpServerConfig struct {
	name              string
	url               string
	headers           map[string]string
	timeout           time.Duration
	allowTools        []string
	denyTools         []string
	allowInsecureHTTP bool
}

// toolAllowed 报告暴露名是否在白名单内；空白名单表示全部允许。
func (c mcpServerConfig) toolAllowed(name string) bool {
	if len(c.allowTools) > 0 && !slices.Contains(c.allowTools, name) {
		return false
	}
	return !slices.Contains(c.denyTools, name)
}

type kbConfig struct {
	backend string
	dir     string
}

// loadConfig 解析 plugins.ai。
//
// provider 缺省/为空表示不启用：插件不注册命令、不构造 Provider、不访问
// 网络。显式 provider: echo 可用于完全离线的演练/测试。
func loadConfig(values map[string]any) (pluginConfig, error) {
	cfg := pluginConfig{
		timeout:       defaultTimeout,
		maxTokens:     defaultMaxTokens,
		historyLimit:  defaultHistoryLimit,
		maxToolRounds: defaultMaxToolRounds,
		stream:        true,
		kb:            kbConfig{backend: defaultKBBackend},
	}
	provider, ok := values["provider"].(string)
	if !ok || strings.TrimSpace(provider) == "" {
		return cfg, nil
	}
	cfg.provider = strings.ToLower(strings.TrimSpace(provider))
	cfg.enabled = true

	var err error
	if cfg.baseURL, err = optionalString(values, "base_url"); err != nil {
		return cfg, err
	}
	if cfg.apiKey, err = optionalString(values, "api_key"); err != nil {
		return cfg, err
	}
	if cfg.model, err = optionalString(values, "model"); err != nil {
		return cfg, err
	}
	if cfg.systemPrompt, err = optionalString(values, "system_prompt"); err != nil {
		return cfg, err
	}
	if cfg.timeout, err = optionalDuration(values, "timeout", defaultTimeout); err != nil {
		return cfg, err
	}
	if cfg.timeout <= 0 || cfg.timeout > maxProviderTimeout {
		return cfg, fmt.Errorf("ai: timeout must be in (0, %s]", maxProviderTimeout)
	}
	if cfg.maxTokens, err = optionalInt(values, "max_tokens", defaultMaxTokens); err != nil {
		return cfg, err
	}
	if cfg.maxTokens < 0 || cfg.maxTokens > maxRequestTokens {
		return cfg, fmt.Errorf("ai: max_tokens must be in [0, %d]", maxRequestTokens)
	}
	if cfg.historyLimit, err = optionalInt(values, "history_limit", defaultHistoryLimit); err != nil {
		return cfg, err
	}
	if cfg.historyLimit < 0 || cfg.historyLimit > maxHistoryLimit {
		return cfg, fmt.Errorf("ai: history_limit must be in [0, %d]", maxHistoryLimit)
	}
	if cfg.historyChats, err = parseHistoryChats(values["history_chats"]); err != nil {
		return cfg, err
	}
	if cfg.maxToolRounds, err = optionalInt(values, "max_tool_rounds", defaultMaxToolRounds); err != nil {
		return cfg, err
	}
	if cfg.maxToolRounds < 0 || cfg.maxToolRounds > maxToolRoundsLimit {
		return cfg, fmt.Errorf("ai: max_tool_rounds must be in [0, %d]", maxToolRoundsLimit)
	}
	if raw, exists := values["stream"]; exists && raw != nil {
		stream, ok := raw.(bool)
		if !ok {
			return cfg, fmt.Errorf("ai: stream must be a bool, got %T", raw)
		}
		cfg.stream = stream
	}
	if len([]rune(cfg.systemPrompt)) > defaultSystemPromptMax {
		return cfg, fmt.Errorf("ai: system_prompt exceeds %d characters", defaultSystemPromptMax)
	}
	switch cfg.provider {
	case providerEcho:
		if cfg.model == "" {
			cfg.model = "echo"
		}
	case providerOpenAI:
		if cfg.baseURL == "" {
			cfg.baseURL = defaultBaseURL
		}
		if strings.TrimSpace(cfg.model) == "" {
			return cfg, fmt.Errorf("ai: model is required for provider openai")
		}
		if strings.TrimSpace(cfg.apiKey) == "" {
			return cfg, fmt.Errorf("ai: api_key is required for provider openai")
		}
	default:
		return cfg, fmt.Errorf("ai: unknown provider %q (want echo|openai)", cfg.provider)
	}
	if cfg.tools, err = parseTools(values["tools"]); err != nil {
		return cfg, err
	}
	if cfg.mcp, err = parseMCP(values["mcp"]); err != nil {
		return cfg, err
	}
	if cfg.kb, err = parseKB(values["kb"]); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// parseHistoryChats 解析按会话 opt-in 的历史白名单（#386）。
//
// 缺省或空列表表示不向任何会话注入历史；每项必须是去空白后非空的会话 ID，
// 重复项去重，非法类型/空白项直接报错。
func parseHistoryChats(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var values []string
	switch list := raw.(type) {
	case []string:
		values = list
	case []any:
		values = make([]string, 0, len(list))
		for i, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("ai: history_chats[%d]: expected string, got %T", i, item)
			}
			values = append(values, value)
		}
	default:
		return nil, fmt.Errorf("ai: history_chats must be a string list, got %T", raw)
	}
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for i, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("ai: history_chats[%d]: chat id is empty", i)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out, nil
}

// toolAllowed 报告暴露给模型的工具是否在白名单内；空白名单表示全部允许。
func (c pluginConfig) toolAllowed(name string) bool {
	if len(c.tools.allowed) > 0 && !slices.Contains(c.tools.allowed, name) {
		return false
	}
	return true
}

// toolPermission 返回配置覆盖后的权限串。
func (c pluginConfig) toolPermission(name, fallback string) string {
	if permission := strings.TrimSpace(c.tools.permissions[name]); permission != "" {
		return permission
	}
	return fallback
}

func parseTools(raw any) (toolsConfig, error) {
	var out toolsConfig
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: tools must be a map, got %T", raw)
	}
	for key := range values {
		switch key {
		case "allowed", "permissions":
		default:
			return out, fmt.Errorf("ai: tools has unknown key %q (want allowed|permissions)", key)
		}
	}
	var err error
	if out.allowed, err = stringList(values["allowed"]); err != nil {
		return out, fmt.Errorf("ai: tools.allowed: %w", err)
	}
	if out.permissions, err = stringMap(values["permissions"]); err != nil {
		return out, fmt.Errorf("ai: tools.permissions: %w", err)
	}
	return out, nil
}

func parseMCP(raw any) (mcpConfig, error) {
	var out mcpConfig
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: mcp must be a map, got %T", raw)
	}
	for key := range values {
		if key != "servers" {
			return out, fmt.Errorf("ai: mcp has unknown key %q (want servers)", key)
		}
	}
	serversRaw, ok := values["servers"]
	if !ok || serversRaw == nil {
		return out, nil
	}
	items, ok := serversRaw.([]any)
	if !ok {
		return out, fmt.Errorf("ai: mcp.servers must be a list, got %T", serversRaw)
	}
	if len(items) > maxMCPServers {
		return out, fmt.Errorf("ai: mcp.servers exceeds %d entries", maxMCPServers)
	}
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		values, ok := item.(map[string]any)
		if !ok {
			return out, fmt.Errorf("ai: mcp.servers[%d] must be a map, got %T", i, item)
		}
		server := mcpServerConfig{timeout: defaultMCPTimeout}
		for key, value := range values {
			switch key {
			case "name", "url", "headers", "timeout", "allow_tools", "deny_tools", "allow_insecure_http":
			default:
				return out, fmt.Errorf("ai: mcp.servers[%d] has unknown key %q", i, key)
			}
			var err error
			switch key {
			case "name":
				server.name, err = stringValue(value)
			case "url":
				server.url, err = stringValue(value)
			case "timeout":
				server.timeout, err = durationValue(value)
			case "allow_tools":
				server.allowTools, err = stringList(value)
			case "deny_tools":
				server.denyTools, err = stringList(value)
			case "allow_insecure_http":
				var flag bool
				flag, ok = value.(bool)
				if !ok {
					err = fmt.Errorf("expected bool, got %T", value)
				}
				server.allowInsecureHTTP = flag
			case "headers":
				server.headers, err = stringMap(value)
			}
			if err != nil {
				return out, fmt.Errorf("ai: mcp.servers[%d].%s: %w", i, key, err)
			}
		}
		server.name = strings.TrimSpace(server.name)
		server.url = strings.TrimSpace(server.url)
		if server.name == "" {
			return out, fmt.Errorf("ai: mcp.servers[%d].name is required", i)
		}
		if server.url == "" {
			return out, fmt.Errorf("ai: mcp server %s: url is required", server.name)
		}
		if seen[server.name] {
			return out, fmt.Errorf("ai: duplicate mcp server name %q", server.name)
		}
		if server.timeout <= 0 || server.timeout > maxProviderTimeout {
			return out, fmt.Errorf("ai: mcp server %s: timeout must be in (0, %s]", server.name, maxProviderTimeout)
		}
		seen[server.name] = true
		out.servers = append(out.servers, server)
	}
	return out, nil
}

func parseKB(raw any) (kbConfig, error) {
	out := kbConfig{backend: defaultKBBackend}
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: kb must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "backend":
			out.backend, err = stringValue(value)
		case "dir":
			out.dir, err = stringValue(value)
		default:
			return out, fmt.Errorf("ai: kb has unknown key %q (want backend|dir)", key)
		}
		if err != nil {
			return out, fmt.Errorf("ai: kb.%s: %w", key, err)
		}
	}
	out.backend = strings.ToLower(strings.TrimSpace(out.backend))
	if out.backend == "" {
		out.backend = defaultKBBackend
	}
	switch out.backend {
	case "state", "file":
	default:
		return out, fmt.Errorf("ai: kb.backend must be state|file, got %q", out.backend)
	}
	out.dir = strings.TrimSpace(out.dir)
	return out, nil
}

func optionalString(values map[string]any, key string) (string, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return "", nil
	}
	return stringValue(raw)
}

func optionalInt(values map[string]any, key string, fallback int) (int, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return fallback, nil
	}
	switch value := raw.(type) {
	case int:
		return value, nil
	case int64:
		return int(value), nil
	case float64:
		if value != float64(int(value)) {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return int(value), nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", key, raw)
	}
}

func optionalDuration(values map[string]any, key string, fallback time.Duration) (time.Duration, error) {
	raw, ok := values[key]
	if !ok || raw == nil {
		return fallback, nil
	}
	return durationValue(raw)
}

func durationValue(raw any) (time.Duration, error) {
	switch value := raw.(type) {
	case time.Duration:
		return value, nil
	case string:
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("expected duration, got %T", raw)
	}
}

func stringValue(raw any) (string, error) {
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("expected string, got %T", raw)
	}
	return strings.TrimSpace(value), nil
}

func stringList(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...), nil
	case []any:
		out := make([]string, 0, len(values))
		for i, item := range values {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			if value = strings.TrimSpace(value); value != "" {
				out = append(out, value)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

func stringMap(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map, got %T", raw)
	}
	out := make(map[string]string, len(values))
	for key, item := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		value, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("key %q: expected string, got %T", key, item)
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
