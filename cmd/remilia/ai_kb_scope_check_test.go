package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestCheckValidatesAIKBScopeConfig556 覆盖 #556：--check 静态校验
// kb.scope.default_visibility 取值/类型/未知键，合法配置无网络副作用通过。
func TestCheckValidatesAIKBScopeConfig556(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block string
	}{
		{
			name: "public explicit",
			block: `    provider: echo
    kb:
      scope:
        default_visibility: public
`,
		},
		{
			name: "restricted",
			block: `    provider: echo
    kb:
      scope:
        default_visibility: restricted
`,
		},
		{
			name: "scope empty defaults public",
			block: `    provider: echo
    kb:
      scope: {}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, cmdAIConfigYAML(tc.block))
			var stdout, stderr bytes.Buffer
			if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
				t.Fatalf("--check valid kb.scope config: %v (stderr=%s)", err, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check valid config wrote stdout=%q", stdout.String())
			}
		})
	}

	for _, tc := range []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "invalid visibility",
			block: `    provider: echo
    kb:
      scope:
        default_visibility: secret
`,
			want: "default_visibility",
		},
		{
			name: "invalid visibility type",
			block: `    provider: echo
    kb:
      scope:
        default_visibility: 1
`,
			want: "default_visibility",
		},
		{
			name: "unknown scope key",
			block: `    provider: echo
    kb:
      scope:
        enforce: true
`,
			want: "unknown key",
		},
	} {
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
}
