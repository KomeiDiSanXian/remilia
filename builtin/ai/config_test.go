package ai

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestLoadConfigDisabledByDefault(t *testing.T) {
	cfg, err := loadConfig(map[string]any{})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.enabled || cfg.provider != "" {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.kb.backend != "state" {
		t.Fatalf("kb backend = %q", cfg.kb.backend)
	}
}

func TestLoadConfigEchoDefaults(t *testing.T) {
	cfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.enabled || cfg.model != "echo" {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.timeout != 30*time.Second || cfg.maxTokens != 1024 || cfg.historyLimit != 10 ||
		cfg.maxToolRounds != 3 || !cfg.stream {
		t.Fatalf("defaults = %+v", cfg)
	}
	if len(cfg.historyChats) != 0 {
		t.Fatalf("history must be opt-in by default, chats = %+v", cfg.historyChats)
	}
	if cfg.kb.backend != "state" {
		t.Fatalf("kb = %+v", cfg.kb)
	}
}

func TestLoadConfigOpenAIRequiresModelAndKey(t *testing.T) {
	cfg, err := loadConfig(map[string]any{
		"provider": "openai",
		"api_key":  "k",
		"model":    "m",
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.baseURL != defaultBaseURL {
		t.Fatalf("base_url = %q", cfg.baseURL)
	}
	if _, err := loadConfig(map[string]any{"provider": "openai", "api_key": "k"}); err == nil {
		t.Fatal("expected missing model to fail")
	}
	if _, err := loadConfig(map[string]any{"provider": "openai", "model": "m"}); err == nil {
		t.Fatal("expected missing api_key to fail")
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]any
		want   string
	}{
		{"provider", map[string]any{"provider": "anthropic"}, "unknown provider"},
		{"timeout", map[string]any{"provider": "echo", "timeout": "0s"}, "timeout"},
		{"max_tokens", map[string]any{"provider": "echo", "max_tokens": 99999}, "max_tokens"},
		{"history", map[string]any{"provider": "echo", "history_limit": 101}, "history_limit"},
		{"history chats type", map[string]any{"provider": "echo", "history_chats": "g"}, "history_chats"},
		{"history chats blank", map[string]any{"provider": "echo", "history_chats": []any{" "}}, "history_chats"},
		{"history chats element", map[string]any{"provider": "echo", "history_chats": []any{1}}, "history_chats"},
		{"rounds", map[string]any{"provider": "echo", "max_tool_rounds": 11}, "max_tool_rounds"},
		{"kb backend", map[string]any{"provider": "echo", "kb": map[string]any{"backend": "redis"}}, "kb.backend"},
		{"tools unknown", map[string]any{"provider": "echo", "tools": map[string]any{"nope": true}}, "unknown key"},
		{"mcp unknown", map[string]any{"provider": "echo", "mcp": map[string]any{"nope": true}}, "unknown key"},
		{"mcp missing name", map[string]any{"provider": "echo", "mcp": map[string]any{
			"servers": []any{map[string]any{"url": "https://example.com/mcp"}},
		}}, "name is required"},
		{"mcp missing url", map[string]any{"provider": "echo", "mcp": map[string]any{
			"servers": []any{map[string]any{"name": "srv"}},
		}}, "url is required"},
		{"mcp duplicate", map[string]any{"provider": "echo", "mcp": map[string]any{
			"servers": []any{
				map[string]any{"name": "srv", "url": "https://example.com/a"},
				map[string]any{"name": "srv", "url": "https://example.com/b"},
			},
		}}, "duplicate"},
	}
	for _, tc := range cases {
		if _, err := loadConfig(tc.values); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v (want %q)", tc.name, err, tc.want)
		}
	}
}

func TestLoadConfigToolsAndMCP(t *testing.T) {
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"tools": map[string]any{
			"allowed": []any{"kb_search", "srv_echo"},
			"permissions": map[string]any{
				"kb_search": "ai.tool.kb.custom",
			},
		},
		"mcp": map[string]any{
			"servers": []any{
				map[string]any{
					"name":                "srv",
					"url":                 "http://127.0.0.1:8080/mcp",
					"timeout":             "5s",
					"allow_tools":         []any{"echo"},
					"deny_tools":          []any{"danger"},
					"allow_insecure_http": true,
					"headers":             map[string]any{"Authorization": "Bearer x"},
				},
			},
		},
		"kb": map[string]any{"backend": "file", "dir": "data/ai-kb"},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.toolAllowed("kb_search") || cfg.toolAllowed("other") {
		t.Fatalf("allowed = %+v", cfg.tools.allowed)
	}
	if got := cfg.toolPermission("kb_search", "fallback"); got != "ai.tool.kb.custom" {
		t.Fatalf("permission = %q", got)
	}
	if got := cfg.toolPermission("other", "fallback"); got != "fallback" {
		t.Fatalf("fallback permission = %q", got)
	}
	if len(cfg.mcp.servers) != 1 {
		t.Fatalf("servers = %+v", cfg.mcp.servers)
	}
	server := cfg.mcp.servers[0]
	if server.name != "srv" || server.timeout != 5*time.Second || !server.allowInsecureHTTP {
		t.Fatalf("server = %+v", server)
	}
	if server.headers["Authorization"] != "Bearer x" || !server.toolAllowed("echo") || server.toolAllowed("danger") {
		t.Fatalf("server filters = %+v", server)
	}
	if cfg.kb.backend != "file" || cfg.kb.dir != "data/ai-kb" {
		t.Fatalf("kb = %+v", cfg.kb)
	}
}

func TestConfigSchemaValidatesTopLevel(t *testing.T) {
	schema := New().ConfigSchema
	cfg, err := plugin.ValidateConfig(schema, map[string]any{
		"provider":      "echo",
		"history_limit": 5,
		"history_chats": []any{"g1", "g2", "g1"},
		"stream":        false,
	})
	if err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}
	parsed, err := loadConfig(cfg)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if parsed.historyLimit != 5 || parsed.stream || len(parsed.historyChats) != 2 ||
		parsed.historyChats[0] != "g1" || parsed.historyChats[1] != "g2" {
		t.Fatalf("parsed = %+v", parsed)
	}
	empty, err := loadConfig(map[string]any{"provider": "echo", "history_chats": []any{}})
	if err != nil || len(empty.historyChats) != 0 {
		t.Fatalf("empty history_chats = (%+v, %v)", empty.historyChats, err)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"unknown": true}); err == nil {
		t.Fatal("expected unknown top-level key to fail")
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"provider": 1}); err == nil {
		t.Fatal("expected provider type error")
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"history_chats": "g"}); err == nil {
		t.Fatal("expected history_chats type error")
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"history_chats": []any{1}}); err == nil {
		t.Fatal("expected history_chats element type error")
	}
}
