package main

import (
	"bytes"
	"strings"
	"testing"
)

// 回归 #586：remilia --check 必须校验 workflow machines/transitions 与 fsm 动作
// 引用（精确路径、不泄漏 secrets），合法声明配置通过。
func TestCheckValidatesWorkflowFSMDeclarations586(t *testing.T) {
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
    secrets:
      token: "SECRET586CHECK"
    machines:
      - name: onboard
        initial: start
        states: [start, asked, done]
        transitions:
          - {from: start, to: asked, event: begin}
          - {from: asked, to: done}
    rules:
      - id: flow
        trigger: {type: event, kinds: [group_message]}
        actions:
          - {type: fsm, machine: onboard, state: asked}
`
	var stdout, stderr bytes.Buffer
	path := writeConfig(t, valid)
	if err := runWith(t.Context(), []string{"--config", path, "--check"}, &stdout, &stderr); err != nil {
		t.Fatalf("valid fsm workflow rejected by --check: %v\nstderr=%s", err, stderr.String())
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "undeclared machine",
			body: strings.Replace(valid, "machine: onboard, state: asked",
				"machine: ghost, state: asked", 1),
			want: "plugins.workflow.rules[0].actions[0].machine",
		},
		{
			name: "undeclared state",
			body: strings.Replace(valid, "machine: onboard, state: asked",
				"machine: onboard, state: missing", 1),
			want: "plugins.workflow.rules[0].actions[0].state",
		},
		{
			name: "unreachable transition target",
			body: func() string {
				body := strings.Replace(valid, "          - {from: asked, to: done}\n", "", 1)
				return strings.Replace(body, "machine: onboard, state: asked",
					"machine: onboard, state: done", 1)
			}(),
			want: "not reachable",
		},
		{
			name: "machine missing states",
			body: strings.Replace(valid, "        states: [start, asked, done]\n", "", 1),
			want: "plugins.workflow.machines[0].states",
		},
		{
			name: "machine missing initial",
			body: strings.Replace(valid, "        initial: start\n", "", 1),
			want: "plugins.workflow.machines[0].initial",
		},
		{
			name: "transition undeclared state",
			body: strings.Replace(valid, "{from: asked, to: done}", "{from: asked, to: ghost}", 1),
			want: "plugins.workflow.machines[0].transitions[1].to",
		},
		{
			name: "secret value redacted in error",
			body: strings.Replace(valid, "machine: onboard, state: asked",
				"machine: onboard, state: SECRET586CHECK", 1),
			want: "<redacted>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			var out, errOut bytes.Buffer
			err := runWith(t.Context(), []string{"--config", path, "--check"}, &out, &errOut)
			if err == nil {
				t.Fatalf("--check accepted invalid fsm workflow; out=%s", out.String())
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %q, want substring %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error(), "SECRET586CHECK") {
				t.Fatalf("--check error leaked workflow secret: %q", err.Error())
			}
		})
	}
}
