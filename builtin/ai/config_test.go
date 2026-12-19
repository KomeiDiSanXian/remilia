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

func TestLoadConfigKBDefaultsAndFullMapping(t *testing.T) {
	cfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("loadConfig defaults: %v", err)
	}
	if cfg.kb.chunk != (kbChunkConfig{maxRunes: 512, overlapRunes: 64, maxChunks: 4096}) {
		t.Fatalf("default kb chunk = %+v", cfg.kb.chunk)
	}
	if cfg.kb.embedding.provider != "none" || cfg.kb.embedding.onError != "fallback" ||
		cfg.kb.embedding.batchSize != 32 || cfg.kb.embedding.timeout != 10*time.Second {
		t.Fatalf("default kb embedding = %+v", cfg.kb.embedding)
	}
	if cfg.kb.retrieval.mode != "auto" || cfg.kb.retrieval.lexicalWeight != 0.5 ||
		cfg.kb.retrieval.vectorWeight != 0.5 || cfg.kb.retrieval.maxQueryRunes != 1024 {
		t.Fatalf("default kb retrieval = %+v", cfg.kb.retrieval)
	}
	if cfg.kb.index.backend != "state" {
		t.Fatalf("default kb index = %+v", cfg.kb.index)
	}

	full, err := loadConfig(map[string]any{
		"provider": "echo",
		"kb": map[string]any{
			"backend": "file",
			"dir":     "data/kb",
			"chunk": map[string]any{
				"max_runes":     128,
				"overlap_runes": 16,
				"max_chunks":    20,
			},
			"embedding": map[string]any{
				"provider":   "fake",
				"model":      "custom-fake",
				"dimension":  32,
				"timeout":    "5s",
				"batch_size": 16,
				"on_error":   "fail",
			},
			"retrieval": map[string]any{
				"mode":            "hybrid",
				"lexical_weight":  0.7,
				"vector_weight":   0.3,
				"max_query_runes": 2048,
			},
			"index": map[string]any{"backend": "state"},
		},
	})
	if err != nil {
		t.Fatalf("loadConfig full kb: %v", err)
	}
	if full.kb.backend != "file" || full.kb.dir != "data/kb" {
		t.Fatalf("kb backend = %+v", full.kb)
	}
	if full.kb.chunk != (kbChunkConfig{maxRunes: 128, overlapRunes: 16, maxChunks: 20}) {
		t.Fatalf("kb chunk = %+v", full.kb.chunk)
	}
	if full.kb.embedding.provider != "fake" || full.kb.embedding.model != "custom-fake" ||
		full.kb.embedding.dimension != 32 || full.kb.embedding.batchSize != 16 ||
		full.kb.embedding.timeout != 5*time.Second || full.kb.embedding.onError != "fail" {
		t.Fatalf("kb embedding = %+v", full.kb.embedding)
	}
	if full.kb.retrieval.mode != "hybrid" || full.kb.retrieval.lexicalWeight != 0.7 ||
		full.kb.retrieval.vectorWeight != 0.3 || full.kb.retrieval.maxQueryRunes != 2048 {
		t.Fatalf("kb retrieval = %+v", full.kb.retrieval)
	}
	// fake 提供方默认模型/维度；none 会清空可能携带的凭据。
	fakeDefaults, err := loadConfig(map[string]any{
		"provider": "echo",
		"kb":       map[string]any{"embedding": map[string]any{"provider": "fake"}},
	})
	if err != nil || fakeDefaults.kb.embedding.model != defaultKBEmbeddingFakeModel ||
		fakeDefaults.kb.embedding.dimension != defaultKBEmbeddingFakeDim {
		t.Fatalf("fake embedding defaults = %+v, %v", fakeDefaults.kb.embedding, err)
	}
	none, err := loadConfig(map[string]any{
		"provider": "echo",
		"kb":       map[string]any{"embedding": map[string]any{"provider": "none", "api_key": "should-clear", "model": "m", "dimension": 8}},
	})
	if err != nil || none.kb.embedding.apiKey != "" || none.kb.embedding.model != "" || none.kb.embedding.dimension != 0 {
		t.Fatalf("none embedding = %+v, %v", none.kb.embedding, err)
	}
}

func TestLoadConfigKBValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		kb   any
		want string
	}{
		{"kb type", "nope", "kb must be a map"},
		{"kb unknown", map[string]any{"nope": true}, "kb has unknown key"},
		{"chunk type", map[string]any{"chunk": "nope"}, "chunk must be a map"},
		{"chunk unknown", map[string]any{"chunk": map[string]any{"nope": 1}}, "chunk has unknown key"},
		{"chunk max low", map[string]any{"chunk": map[string]any{"max_runes": 1}}, "chunk.max_runes"},
		{"chunk max high", map[string]any{"chunk": map[string]any{"max_runes": 9000}}, "chunk.max_runes"},
		{"chunk overlap", map[string]any{"chunk": map[string]any{"max_runes": 64, "overlap_runes": 64}}, "chunk.overlap_runes"},
		{"chunk overlap negative", map[string]any{"chunk": map[string]any{"overlap_runes": -1}}, "chunk.overlap_runes"},
		{"chunk max chunks", map[string]any{"chunk": map[string]any{"max_chunks": 5000}}, "chunk.max_chunks"},
		{"chunk max chunks zero", map[string]any{"chunk": map[string]any{"max_chunks": 0}}, "chunk.max_chunks"},
		{"chunk type wrong", map[string]any{"chunk": map[string]any{"max_runes": "64"}}, "max_runes"},
		{"embedding type", map[string]any{"embedding": "nope"}, "embedding must be a map"},
		{"embedding unknown", map[string]any{"embedding": map[string]any{"nope": 1}}, "embedding has unknown key"},
		{"embedding provider", map[string]any{"embedding": map[string]any{"provider": "bogus"}}, "embedding.provider"},
		{"embedding openai no model", map[string]any{"embedding": map[string]any{"provider": "openai", "api_key": "k"}}, "embedding.model"},
		{"embedding openai no key", map[string]any{"embedding": map[string]any{"provider": "openai", "model": "m"}}, "embedding.api_key"},
		{"embedding openai insecure url", map[string]any{"embedding": map[string]any{"provider": "openai", "model": "m", "api_key": "k", "base_url": "http://example.com/v1"}}, "base_url"},
		{"embedding dimension low", map[string]any{"embedding": map[string]any{"dimension": -1}}, "embedding.dimension"},
		{"embedding dimension high", map[string]any{"embedding": map[string]any{"dimension": 9000}}, "embedding.dimension"},
		{"embedding batch low", map[string]any{"embedding": map[string]any{"batch_size": 0}}, "embedding.batch_size"},
		{"embedding batch high", map[string]any{"embedding": map[string]any{"batch_size": 129}}, "embedding.batch_size"},
		{"embedding timeout zero", map[string]any{"embedding": map[string]any{"timeout": "0s"}}, "embedding.timeout"},
		{"embedding timeout high", map[string]any{"embedding": map[string]any{"timeout": "10m"}}, "embedding.timeout"},
		{"embedding on error", map[string]any{"embedding": map[string]any{"on_error": "drop"}}, "embedding.on_error"},
		{"retrieval type", map[string]any{"retrieval": "nope"}, "retrieval must be a map"},
		{"retrieval unknown", map[string]any{"retrieval": map[string]any{"nope": 1}}, "retrieval has unknown key"},
		{"retrieval mode", map[string]any{"retrieval": map[string]any{"mode": "bm25"}}, "retrieval.mode"},
		{"retrieval negative weight", map[string]any{"retrieval": map[string]any{"lexical_weight": -0.1}}, "lexical_weight"},
		{"retrieval both zero", map[string]any{"retrieval": map[string]any{"lexical_weight": 0, "vector_weight": 0}}, "cannot both be zero"},
		{"retrieval max query low", map[string]any{"retrieval": map[string]any{"max_query_runes": 8}}, "retrieval.max_query_runes"},
		{"retrieval max query high", map[string]any{"retrieval": map[string]any{"max_query_runes": 9000}}, "retrieval.max_query_runes"},
		{"index type", map[string]any{"index": "nope"}, "index must be a map"},
		{"index unknown", map[string]any{"index": map[string]any{"nope": 1}}, "index has unknown key"},
		{"index backend", map[string]any{"index": map[string]any{"backend": "redis"}}, "index.backend"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(map[string]any{"provider": "echo", "kb": tc.kb})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestKBEmbeddingConfigSecretRedaction(t *testing.T) {
	const secret = "sk-KB-EMBED-SECRET-987"
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"kb": map[string]any{
			"embedding": map[string]any{
				"provider": "openai",
				"model":    "embed-test",
				"api_key":  secret,
				"base_url": "https://embed.example.com/v1",
			},
		},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	redactor := newSecretRedactor(cfg)
	redacted := redactor.redact("failed with key " + secret)
	if strings.Contains(redacted, secret) || !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("redacted = %q", redacted)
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
