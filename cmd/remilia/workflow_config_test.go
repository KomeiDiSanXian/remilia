package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCheckValidatesWorkflowSchemaAndPaths(t *testing.T) {
	valid := `
version: 1
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
plugins:
  workflow:
    version: 1
    dry_run: true
    rules:
      - id: greet
        trigger: {type: event, kinds: [group_message]}
        conditions:
          - {type: platform, values: [onebot]}
        actions:
          - {type: reply, text: "hello {{ .user.id }}"}
`
	var stdout, stderr bytes.Buffer
	path := writeConfig(t, valid)
	if err := runWith(t.Context(), []string{"--config", path, "--check"}, &stdout, &stderr); err != nil {
		t.Fatalf("valid workflow config rejected by --check: %v\nstderr=%s", err, stderr.String())
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown action type with path",
			body: strings.Replace(valid, `- {type: reply, text: "hello {{ .user.id }}"}`,
				`- {type: shell, text: id}`, 1),
			want: "plugins.workflow.rules[0].actions[0].type",
		},
		{
			name: "invalid template function with path",
			body: strings.Replace(valid, `- {type: reply, text: "hello {{ .user.id }}"}`, `- {type: reply, text: '{{ env "SECRET" }}'}`, 1),
			want: "plugins.workflow.rules[0].actions[0].text",
		},
		{
			name: "unknown workflow config key",
			body: strings.Replace(valid, "    rule", "    unknow", 1) + "\n",
			want: "unknown config key",
		},
		{
			name: "unsupported trigger type with path",
			body: strings.Replace(valid, "trigger: {type: event, kinds: [group_message]}",
				"trigger: {type: webhook}", 1),
			want: "plugins.workflow.rules[0].trigger.type",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.name == "unknown workflow config key" {
				// 在 workflow 节内插入未知键（保持缩进）。
				body = strings.Replace(valid, "    version: 1\n    dry_run: true",
					"    version: 1\n    unexpectedly_unknown: true\n    dry_run: true", 1)
			}
			path := writeConfig(t, body)
			var out, errOut bytes.Buffer
			err := runWith(t.Context(), []string{"--config", path, "--check"}, &out, &errOut)
			if err == nil {
				t.Fatalf("--check accepted invalid workflow config; out=%s", out.String())
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %q, want %q", err.Error(), tc.want)
			}
		})
	}
}
