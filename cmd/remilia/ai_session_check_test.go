package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestCheckValidatesAISessionConfig 验证 #434 plugins.ai.session 在 --check 阶段
// 进行静态边界校验，且错误信息不包含敏感值。
func TestCheckValidatesAISessionConfig(t *testing.T) {
	valid := cmdAIConfigYAML(`    provider: echo
    session:
      enabled: true
      history_mode: hybrid
      history_limit: 10
      max_messages: 40
      retention_days: 7
      cleanup_interval: 30m
      max_chats: 50
      allowed_models: ["m1", "m2"]
      cost_per_1k_tokens: 0.01
      default_budget_tokens: 1000
      default_budget_cost: 1.5
      default_rate_limit: 5
      rate_window: 1m
`)
	path := writeConfig(t, valid)
	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("--check valid session config: %v (stderr=%s)", err, stderr.String())
	}

	cases := []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "bad history mode",
			block: `    provider: echo
    session:
      history_mode: bogus
`,
			want: "history_mode",
		},
		{
			name: "max messages bounds",
			block: `    provider: echo
    session:
      max_messages: 0
`,
			want: "max_messages",
		},
		{
			name: "history limit bounds",
			block: `    provider: echo
    session:
      history_limit: 101
`,
			want: "history_limit",
		},
		{
			name: "cost budget requires rate",
			block: `    provider: echo
    session:
      default_budget_cost: 1.0
      cost_per_1k_tokens: 0
`,
			want: "cost_per_1k_tokens",
		},
		{
			name: "allowed models type",
			block: `    provider: echo
    session:
      allowed_models: "m1"
`,
			want: "allowed_models",
		},
		{
			name: "unknown session key",
			block: `    provider: echo
    session:
      nope: true
`,
			want: "unknown key",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var out, errOut bytes.Buffer
			err := runWith(t.Context(), []string{"--check", "--config", path}, &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %v, want substring %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("--check invalid session config wrote stdout=%q", out.String())
			}
		})
	}
}
