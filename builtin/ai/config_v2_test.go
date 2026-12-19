package ai

import (
	"errors"
	"strings"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestLoadConfigAnthropicAndProviderFeatures(t *testing.T) {
	const secret = "sk-config-secret-sentinel"
	valid, err := loadConfig(map[string]any{
		"provider": "anthropic",
		"model":    "claude-test",
		"api_key":  secret,
	})
	if err != nil {
		t.Fatalf("loadConfig anthropic defaults: %v", err)
	}
	if valid.baseURL != defaultAnthropicBaseURL || valid.apiVersion != defaultAnthropicVersion || !valid.enabled {
		t.Fatalf("anthropic defaults = %+v", valid)
	}
	if valid.contentLimits != coreai.DefaultContentLimits() {
		t.Fatalf("content limits = %+v, want defaults", valid.contentLimits)
	}
	if valid.retry.maxAttempts != defaultRetryMaxAttempts || valid.retry.baseDelay != defaultRetryBaseDelay ||
		valid.retry.maxDelay != defaultRetryMaxDelay || valid.retry.maxRetryAfter != defaultRetryMaxRetryAfter {
		t.Fatalf("retry defaults = %+v", valid.retry)
	}

	full, err := loadConfig(map[string]any{
		"provider":          "anthropic",
		"base_url":          "http://127.0.0.1:1/v1",
		"api_key":           secret,
		"api_version":       "2024-01-01",
		"model":             "claude-test",
		"max_tokens":        16384,
		"reasoning_effort":  "high",
		"stream_tool_calls": true,
		"timeout":           "45s",
		"retry":             map[string]any{"max_attempts": 4, "base_delay": "50ms", "max_delay": "2s", "max_retry_after": "20s"},
		"multimodal":        map[string]any{"max_parts_per_message": 4, "max_text_runes": 1000, "max_image_bytes": 2048, "max_audio_bytes": 4096, "max_file_bytes": 8192},
		"fallback":          map[string]any{"provider": "echo"},
		"stream":            false,
	})
	if err != nil {
		t.Fatalf("loadConfig full anthropic: %v", err)
	}
	if full.apiVersion != "2024-01-01" || full.reasoningEffort != "high" || !full.streamToolCalls || full.maxTokens != 16384 || full.timeout != 45*time.Second {
		t.Fatalf("full anthropic = %+v", full)
	}
	if full.retry != (retryConfig{maxAttempts: 4, baseDelay: 50 * time.Millisecond, maxDelay: 2 * time.Second, maxRetryAfter: 20 * time.Second}) {
		t.Fatalf("retry = %+v", full.retry)
	}
	if full.contentLimits.MaxPartsPerMessage != 4 || full.contentLimits.MaxTextRunes != 1000 ||
		full.contentLimits.MaxImageBytes != 2048 || full.contentLimits.MaxAudioBytes != 4096 || full.contentLimits.MaxFileBytes != 8192 {
		t.Fatalf("content limits = %+v", full.contentLimits)
	}
	if full.fallback == nil || full.fallback.provider != "echo" || full.fallback.model != "echo" {
		t.Fatalf("fallback = %+v", full.fallback)
	}

	fallbackOpenAI, err := loadConfig(map[string]any{
		"provider":          "openai",
		"model":             "m",
		"api_key":           secret,
		"stream_tool_calls": true,
		"reasoning_effort":  "low",
		"fallback": map[string]any{
			"provider": "openai", "base_url": "https://fallback.example.com/v1", "api_key": "fallback-key", "model": "fb-model",
		},
	})
	if err != nil {
		t.Fatalf("loadConfig openai fallback: %v", err)
	}
	if fallbackOpenAI.fallback == nil || fallbackOpenAI.fallback.provider != "openai" || fallbackOpenAI.fallback.model != "fb-model" {
		t.Fatalf("openai fallback = %+v", fallbackOpenAI.fallback)
	}

	cases := []struct {
		name string
		vals map[string]any
		want string
		is   error
	}{
		{"anthropic no model", map[string]any{"provider": "anthropic", "api_key": secret}, "model is required", nil},
		{"anthropic no key", map[string]any{"provider": "anthropic", "model": "m"}, "api_key is required", nil},
		{"anthropic insecure url", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "base_url": "http://example.com/v1"}, "base_url", nil},
		{"anthropic credentials url", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "base_url": "https://u:p@example.com/v1"}, "credentials", nil},
		{"openai insecure url", map[string]any{"provider": "openai", "model": "m", "api_key": secret, "base_url": "http://example.com/v1"}, "base_url", nil},
		{"echo stream tool calls", map[string]any{"provider": "echo", "stream_tool_calls": true}, "stream_tool_calls", coreai.ErrUnsupportedCapability},
		{"echo reasoning", map[string]any{"provider": "echo", "reasoning_effort": "high"}, "reasoning_effort", coreai.ErrUnsupportedCapability},
		{"bad reasoning effort", map[string]any{"provider": "echo", "reasoning_effort": "extreme"}, "reasoning_effort", nil},
		{"anthropic reasoning budget", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "high", "max_tokens": 512}, "max_tokens", nil},
		{"anthropic high effort 2048", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "high", "max_tokens": 2048}, "max_tokens", nil},
		{"anthropic medium effort 4096", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "medium", "max_tokens": 4096}, "max_tokens", nil},
		{"anthropic high effort 8192", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "high", "max_tokens": 8192}, "max_tokens", nil},
		{"anthropic low effort default max", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "low"}, "max_tokens", nil},
		{"anthropic high effort zero max", map[string]any{"provider": "anthropic", "model": "m", "api_key": secret, "reasoning_effort": "high", "max_tokens": 0}, "max_tokens", nil},
		{"retry type", map[string]any{"provider": "echo", "retry": "nope"}, "retry must be a map", nil},
		{"retry unknown", map[string]any{"provider": "echo", "retry": map[string]any{"nope": 1}}, "unknown key", nil},
		{"retry attempts low", map[string]any{"provider": "echo", "retry": map[string]any{"max_attempts": 0}}, "max_attempts", nil},
		{"retry attempts high", map[string]any{"provider": "echo", "retry": map[string]any{"max_attempts": 6}}, "max_attempts", nil},
		{"retry base negative", map[string]any{"provider": "echo", "retry": map[string]any{"base_delay": "-1s"}}, "base_delay", nil},
		{"retry base high", map[string]any{"provider": "echo", "retry": map[string]any{"base_delay": "11s"}}, "base_delay", nil},
		{"retry max below base", map[string]any{"provider": "echo", "retry": map[string]any{"base_delay": "2s", "max_delay": "1s"}}, "max_delay", nil},
		{"retry max high", map[string]any{"provider": "echo", "retry": map[string]any{"max_delay": "61s"}}, "max_delay", nil},
		{"retry after zero", map[string]any{"provider": "echo", "retry": map[string]any{"max_retry_after": "0s"}}, "max_retry_after", nil},
		{"retry after high", map[string]any{"provider": "echo", "retry": map[string]any{"max_retry_after": "6m"}}, "max_retry_after", nil},
		{"multimodal type", map[string]any{"provider": "echo", "multimodal": "nope"}, "multimodal must be a map", nil},
		{"multimodal unknown", map[string]any{"provider": "echo", "multimodal": map[string]any{"nope": 1}}, "unknown key", nil},
		{"multimodal parts low", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_parts_per_message": 0}}, "max_parts_per_message", nil},
		{"multimodal parts high", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_parts_per_message": 65}}, "max_parts_per_message", nil},
		{"multimodal text low", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_text_runes": 0}}, "max_text_runes", nil},
		{"multimodal text high", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_text_runes": 1000001}}, "max_text_runes", nil},
		{"multimodal image zero", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_image_bytes": 0}}, "max_image_bytes", nil},
		{"multimodal image high", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_image_bytes": 1 << 40}}, "max_image_bytes", nil},
		{"multimodal audio zero", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_audio_bytes": 0}}, "max_audio_bytes", nil},
		{"multimodal audio high", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_audio_bytes": 1 << 40}}, "max_audio_bytes", nil},
		{"multimodal file zero", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_file_bytes": 0}}, "max_file_bytes", nil},
		{"multimodal file high", map[string]any{"provider": "echo", "multimodal": map[string]any{"max_file_bytes": 1 << 40}}, "max_file_bytes", nil},
		{"fallback type", map[string]any{"provider": "echo", "fallback": "nope"}, "fallback must be a map", nil},
		{"fallback missing provider", map[string]any{"provider": "echo", "fallback": map[string]any{}}, "fallback.provider", nil},
		{"fallback unknown provider", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "bogus"}}, "fallback.provider", nil},
		{"fallback openai missing model", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "openai", "api_key": "k"}}, "fallback.model", nil},
		{"fallback openai missing key", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "openai", "model": "m"}}, "fallback.api_key", nil},
		{"fallback openai insecure url", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "openai", "model": "m", "api_key": "k", "base_url": "http://example.com/v1"}}, "base_url", nil},
		{"fallback anthropic missing model", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "anthropic", "api_key": "k"}}, "fallback.model", nil},
		{"fallback anthropic missing key", map[string]any{"provider": "echo", "fallback": map[string]any{"provider": "anthropic", "model": "m"}}, "fallback.api_key", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(tc.vals)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error = %v, want errors.Is(%v)", err, tc.is)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("config error leaked api_key: %v", err)
			}
		})
	}

	// 新顶层字段全部被 ConfigSchema 接受，未知键仍拒绝。
	schema := New().ConfigSchema
	validated, err := plugin.ValidateConfig(schema, map[string]any{
		"provider":          "anthropic",
		"base_url":          "https://api.anthropic.com/v1",
		"api_key":           secret,
		"api_version":       "2023-06-01",
		"model":             "m",
		"max_tokens":        16384,
		"stream_tool_calls": true,
		"reasoning_effort":  "high",
		"retry":             map[string]any{"max_attempts": 2},
		"multimodal":        map[string]any{"max_image_bytes": 1024},
		"fallback":          map[string]any{"provider": "echo"},
	})
	if err != nil {
		t.Fatalf("ValidateConfig new keys: %v", err)
	}
	if _, err := loadConfig(validated); err != nil {
		t.Fatalf("loadConfig validated: %v", err)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"provider": "echo", "unknown_new_key": true}); err == nil {
		t.Fatal("expected unknown top-level key rejection")
	}
	if err := validateConfigHook(map[string]any{"provider": "anthropic"}); err == nil {
		t.Fatal("ValidateConfig hook accepted incomplete anthropic config")
	}
}
