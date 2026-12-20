package main

import (
	"bytes"
	"strings"
	"testing"
)

// 回归 #690：--check 必须接受显式空模板的 FSM data 与 text 条件 value，
// 并继续按精确路径拒绝非字符串/超限模板值（与运行时 ParseConfig/重载校验一致）。
func TestCheckWorkflowExplicitEmptyTemplates690(t *testing.T) {
	const valid = `
version: 1
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
plugins:
  workflow:
    version: 1
    machines:
      - name: onboard
        initial: start
        states: [start, asked]
    rules:
      - id: flow
        trigger: {type: event, kinds: [group_message]}
        conditions:
          - {type: text, op: equals, pattern: "x", value: ""}
        actions:
          - {type: fsm, machine: onboard, state: asked, data: {note: ""}}
`
	var stdout, stderr bytes.Buffer
	path := writeConfig(t, valid)
	if err := runWith(t.Context(), []string{"--config", path, "--check"}, &stdout, &stderr); err != nil {
		t.Fatalf("valid explicit empty workflow rejected by --check: %v\nstderr=%s", err, stderr.String())
	}

	withLimit64 := strings.Replace(valid,
		"    version: 1\n    machines:",
		"    version: 1\n    limits:\n      max_template_bytes: 64\n    machines:", 1)
	long65 := strings.Repeat("a", 65)
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "text value non-string",
			body: strings.Replace(valid, `value: ""`, "value: 123", 1),
			want: []string{"plugins.workflow.rules[0].conditions[0].value", "value must be a template string"},
		},
		{
			name: "text value oversized",
			body: strings.Replace(withLimit64, `value: ""`, `value: "`+long65+`"`, 1),
			want: []string{"plugins.workflow.rules[0].conditions[0].value", "template size 65 exceeds limit 64"},
		},
		{
			name: "fsm data non-string",
			body: strings.Replace(valid, `data: {note: ""}`, `data: {note: 5}`, 1),
			want: []string{"plugins.workflow.rules[0].actions[0].data", `key "note": expected string`},
		},
		{
			name: "fsm data oversized",
			body: strings.Replace(withLimit64, `data: {note: ""}`, `data: {note: "`+long65+`"}`, 1),
			want: []string{"plugins.workflow.rules[0].actions[0].data.note", "template size 65 exceeds limit 64"},
		},
		{
			name: "send explicit empty chat_id rejected",
			body: strings.Replace(valid,
				`          - {type: fsm, machine: onboard, state: asked, data: {note: ""}}`,
				`          - {type: send, text: "ok", chat_id: ""}`, 1),
			want: []string{"plugins.workflow.rules[0].actions[0].chat_id", "non-empty template string"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var out, errOut bytes.Buffer
			err := runWith(t.Context(), []string{"--config", path, "--check"}, &out, &errOut)
			if err == nil {
				t.Fatalf("--check accepted invalid workflow config; out=%s", out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("--check error = %q, want substring %q", err.Error(), want)
				}
			}
		})
	}
}
