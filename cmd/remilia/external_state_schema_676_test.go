package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestCheckRejectsNonZeroExternalPluginStateSchema676(t *testing.T) {
	for _, version := range []int{1, 2} {
		body := fmt.Sprintf(`version: 1
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
external_plugins:
  - name: echo
    path: ./plugin.wasm
    state_schema_version: %d
`, version)
		path := writeConfig(t, body)
		var stdout, stderr strings.Builder
		err := runWith(t.Context(), []string{"--config", path, "--check"}, &stdout, &stderr)
		if err == nil {
			t.Fatalf("--check accepted WASM state_schema_version=%d", version)
		}
		text := err.Error()
		if !strings.Contains(text, "state_schema_version") || !strings.Contains(text, "echo") ||
			!strings.Contains(text, "migration") {
			t.Fatalf("--check error = %q, want actionable state_schema_version/migration rejection", text)
		}
		if stdout.Len() != 0 {
			t.Fatalf("--check invalid config wrote stdout=%q", stdout.String())
		}
	}
}
