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

// TestCheckValidatesAIAccountQuotaAndMCPPrimitives584_585 覆盖 #584/#585：
// --check 静态校验 quota 配置与 MCP resources/prompts 字段/限制/暴露策略，
// 不访问网络、不启动 stdio 子进程，错误信息不泄漏配置密钥。
func TestCheckValidatesAIAccountQuotaAndMCPPrimitives584_585(t *testing.T) {
	const secretSentinel = "check-secret-sentinel-584-585"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	validBlock := fmt.Sprintf(`    provider: echo
    session:
      cleanup_interval: 0s
      cost_per_1k_tokens: 0.01
    quota:
      enabled: true
      window: day
      max_tokens: 100000
      max_cost: 1.5
      max_requests: 20
      max_tool_calls: 10
    mcp:
      reconnect:
        enabled: true
        max_attempts: 2
        base_delay: 5ms
        max_delay: 10ms
      servers:
        - name: docs
          url: %q
          timeout: 2s
          headers:
            Authorization: "Bearer %s"
          resources:
            allowed_schemes: [docs, https]
            allow: ["docs://docs/*"]
            deny: ["docs://docs/private/*"]
            allow_templates: ["docs://docs/{id}"]
            deny_templates: ["docs://docs/private/{id}"]
            max_content_bytes: 4096
            max_lines: 100
            expose:
              - alias: guide
                uri: "docs://docs/guide"
                description: "guide resource"
          prompts:
            allow: ["summarize", "plan-*"]
            deny: ["plan-danger"]
            max_content_bytes: 2048
            max_lines: 50
            max_arguments: 4
        - name: local
          transport: stdio
          command: "nonexistent-check-helper-584-585"
          args: ["--flag", "value with space"]
          resources:
            allowed_schemes: [docs]
            allow: ["docs://local/*"]
            expose:
              - alias: local
                uri: "docs://local/readme"
          prompts:
            allow: ["summarize"]
`, server.URL, secretSentinel)
	{
		path := writeConfig(t, cmdAIConfigYAML(validBlock))
		var stdout, stderr bytes.Buffer
		if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
			t.Fatalf("--check valid quota/MCP primitives config: %v (stderr=%s)", err, stderr.String())
		}
		if requests.Load() != 0 {
			t.Fatalf("--check performed %d network requests", requests.Load())
		}
	}

	invalid := []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "quota enabled without limits",
			block: `    provider: echo
    quota:
      enabled: true
`,
			want: "at least one limit",
		},
		{
			name: "quota invalid window",
			block: `    provider: echo
    quota:
      window: 2weeks
      max_requests: 2
`,
			want: "window",
		},
		{
			name: "quota negative tokens",
			block: `    provider: echo
    quota:
      max_tokens: -1
`,
			want: "max_tokens",
		},
		{
			name: "quota cost requires pricing",
			block: `    provider: echo
    quota:
      max_cost: 1.0
`,
			want: "cost_per_1k_tokens",
		},
		{
			name: "quota unknown key",
			block: `    provider: echo
    quota:
      nope: true
`,
			want: "unknown key",
		},
		{
			name: "mcp resources dangerous scheme",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: docs
          url: %q
          headers: {Authorization: "Bearer %s"}
          resources:
            allowed_schemes: [data]
            allow: ["docs://*"]
`, server.URL, secretSentinel),
			want: "not allowed",
		},
		{
			name: "mcp resource expose not allowed",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: docs
          url: %q
          headers: {Authorization: "Bearer %s"}
          resources:
            allowed_schemes: [docs]
            allow: ["docs://docs/public/*"]
            expose:
              - alias: secret
                uri: "docs://docs/private/x"
`, server.URL, secretSentinel),
			want: "not allowed",
		},
		{
			name: "mcp prompts max arguments zero",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: docs
          url: %q
          headers: {Authorization: "Bearer %s"}
          prompts:
            max_arguments: 0
`, server.URL, secretSentinel),
			want: "max_arguments",
		},
		{
			name: "mcp resources max bytes zero",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: docs
          url: %q
          headers: {Authorization: "Bearer %s"}
          resources:
            max_content_bytes: 0
`, server.URL, secretSentinel),
			want: "max_content_bytes",
		},
		{
			name: "mcp prompts blank allow pattern",
			block: fmt.Sprintf(`    provider: echo
    mcp:
      servers:
        - name: docs
          url: %q
          headers: {Authorization: "Bearer %s"}
          prompts:
            allow: [""]
`, server.URL, secretSentinel),
			want: "pattern",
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
			if strings.Contains(err.Error(), secretSentinel) {
				t.Fatalf("--check error leaked configured secret: %v", err)
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("--check validation performed %d network requests", requests.Load())
	}
}
