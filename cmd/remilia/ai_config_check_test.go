package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func cmdAIConfigYAML(aiPluginBlock string) string {
	return fmt.Sprintf(`version: 1
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
plugins:
  ai:
%s`, aiPluginBlock)
}

// TestCheckValidatesAIConfigAndHasNoNetworkSideEffects 覆盖 #436：
// --check 通过 ValidateConfig 钩子做 base_url/TLS/loopback、provider 必填字段、
// timeout/retry/multimodal 边界与不支持特性校验，且不访问任何网络端点。
func TestCheckValidatesAIConfigAndHasNoNetworkSideEffects(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	validCases := []struct {
		name  string
		block string
	}{
		{
			name: "openai loopback with retry and multimodal",
			block: fmt.Sprintf(`    provider: openai
    base_url: %q
    api_key: "check-api-key-sentinel"
    model: "m"
    timeout: 10s
    max_tokens: 512
    stream_tool_calls: true
    reasoning_effort: high
    retry:
      max_attempts: 2
      base_delay: 50ms
      max_delay: 1s
      max_retry_after: 5s
    multimodal:
      max_parts_per_message: 4
      max_text_runes: 1000
      max_image_bytes: 2048
      max_audio_bytes: 4096
      max_file_bytes: 8192
`, server.URL+"/v1"),
		},
		{
			name: "anthropic loopback",
			block: fmt.Sprintf(`    provider: anthropic
    base_url: %q
    api_key: "check-ant-key-sentinel"
    api_version: "2024-01-01"
    model: "claude-test"
    max_tokens: 16384
    reasoning_effort: high
`, server.URL+"/v1"),
		},
		{
			name: "openai fallback echo",
			block: `    provider: openai
    api_key: "check-fallback-key"
    model: "m"
    fallback:
      provider: echo
`,
		},
		{
			name: "echo offline",
			block: `    provider: echo
    stream: false
`,
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var stdout, stderr bytes.Buffer
			if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
				t.Fatalf("--check valid ai config: %v (stderr=%s)", err, stderr.String())
			}
			if requests.Load() != 0 {
				t.Fatalf("--check performed %d network requests", requests.Load())
			}
		})
	}

	invalidCases := []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "anthropic missing model",
			block: fmt.Sprintf(`    provider: anthropic
    base_url: %q
    api_key: "secret-anthropic-key"
`, server.URL+"/v1"),
			want: "model is required for provider anthropic",
		},
		{
			name: "anthropic missing api key",
			block: fmt.Sprintf(`    provider: anthropic
    base_url: %q
    model: "claude-test"
`, server.URL+"/v1"),
			want: "api_key is required for provider anthropic",
		},
		{
			name: "openai insecure remote http",
			block: `    provider: openai
    base_url: "http://api.example.com/v1"
    api_key: "check-api-key-sentinel"
    model: "m"
`,
			want: "base_url",
		},
		{
			name: "anthropic insecure remote http",
			block: `    provider: anthropic
    base_url: "http://api.example.com/v1"
    api_key: "check-ant-key-sentinel"
    model: "m"
`,
			want: "base_url",
		},
		{
			name: "echo unsupported stream tool calls",
			block: `    provider: echo
    stream_tool_calls: true
`,
			want: "stream_tool_calls",
		},
		{
			name: "timeout bounds",
			block: fmt.Sprintf(`    provider: openai
    base_url: %q
    api_key: "check-api-key-sentinel"
    model: "m"
    timeout: 0s
`, server.URL+"/v1"),
			want: "timeout",
		},
		{
			name: "retry max attempts bounds",
			block: fmt.Sprintf(`    provider: openai
    base_url: %q
    api_key: "check-api-key-sentinel"
    model: "m"
    retry:
      max_attempts: 9
`, server.URL+"/v1"),
			want: "max_attempts",
		},
		{
			name: "multimodal bounds",
			block: fmt.Sprintf(`    provider: openai
    base_url: %q
    api_key: "check-api-key-sentinel"
    model: "m"
    multimodal:
      max_image_bytes: 0
`, server.URL+"/v1"),
			want: "max_image_bytes",
		},
		{
			name: "anthropic reasoning budget exceeds max tokens",
			block: fmt.Sprintf(`    provider: anthropic
    base_url: %q
    api_key: "check-ant-budget-sentinel"
    model: "claude-test"
    max_tokens: 2048
    reasoning_effort: high
`, server.URL+"/v1"),
			want: "max_tokens",
		},
		{
			name: "fallback required fields",
			block: `    provider: echo
    fallback:
      provider: openai
      model: "m"
`,
			want: "fallback.api_key",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var stdout, stderr bytes.Buffer
			err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %v, want substring %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check invalid config wrote stdout=%q", stdout.String())
			}
			if strings.Contains(err.Error(), "secret-anthropic-key") || strings.Contains(err.Error(), "check-api-key-sentinel") || strings.Contains(err.Error(), "check-ant-key-sentinel") || strings.Contains(err.Error(), "check-ant-budget-sentinel") {
				t.Fatalf("--check error leaked API key: %v", err)
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("--check validation performed %d network requests", requests.Load())
	}
}

// TestCheckValidatesMCPConfigStaticallyAndNoChildOrNetwork 覆盖 #437：
// --check 静态校验 MCP 传输/URL/stdio 字段/重连边界，不联网、不启动子进程。
func TestCheckValidatesMCPConfigStaticallyAndNoChildOrNetwork(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	valid := []struct {
		name  string
		block string
	}{
		{
			name: "streamable http and sse loopback",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      reconnect:
        enabled: true
        max_attempts: 2
        base_delay: 10ms
        max_delay: 20ms
      servers:
        - name: docs
          transport: streamable_http
          url: %q
          timeout: 2s
          allow_tools: [echo]
          deny_tools: [danger]
        - name: legacy
          transport: sse
          url: %q
          timeout: 2s
`, server.URL+"/mcp", server.URL+"/sse"),
		},
		{
			name: "stdio config without spawning",
			block: `    provider: echo
    mcp:
      servers:
        - name: local
          transport: stdio
          command: "nonexistent-mcp-helper-437"
          args: ["--flag", "value with space"]
          env: {API_TOKEN: "secret-env-value"}
          env_allowlist: ["PATH"]
          cwd: "."
          timeout: 2s
`,
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var stdout, stderr bytes.Buffer
			if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
				t.Fatalf("--check valid MCP config: %v (stderr=%s)", err, stderr.String())
			}
			if requests.Load() != 0 {
				t.Fatalf("--check performed %d network requests", requests.Load())
			}
		})
	}

	invalid := []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "stdio missing command",
			block: `    provider: echo
    mcp:
      servers:
        - name: local
          transport: stdio
`,
			want: "command is required",
		},
		{
			name: "stdio url conflict",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: local
          transport: stdio
          command: "helper"
          url: %q
`, server.URL),
			want: "http fields",
		},
		{
			name: "non-loopback http rejected",
			block: `    provider: echo
    mcp:
      servers:
        - name: remote
          url: "http://example.com/mcp"
`,
			want: "loopback",
		},
		{
			name: "reconnect bounds",
			block: `    provider: echo
    mcp:
      reconnect:
        base_delay: 2s
        max_delay: 1s
`,
			want: "max_delay",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var stdout, stderr bytes.Buffer
			err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %v, want substring %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check invalid config wrote stdout=%q", stdout.String())
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("--check MCP validation performed %d requests", requests.Load())
	}
}
