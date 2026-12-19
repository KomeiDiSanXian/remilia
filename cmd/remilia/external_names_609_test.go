package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestCheckRejectsInvalidExternalPluginNamesBeforeLoad609(t *testing.T) {
	invalid := []string{"../evil", "foo/bar", "foo:bar", "foo..bar", ".hidden", "trust", "registry"}
	for _, name := range invalid {
		t.Run(name, func(t *testing.T) {
			body := fmt.Sprintf(`version: 1
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
external_plugins:
  - name: %q
    path: ./plugin.wasm
`, name)
			path := writeConfig(t, body)
			var stdout, stderr strings.Builder
			err := runWith(t.Context(), []string{"--config", path, "--check"}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("--check accepted invalid external plugin name %q", name)
			}
			if !strings.Contains(err.Error(), "external_plugins") || !strings.Contains(err.Error(), name) {
				t.Fatalf("--check error = %v, want external_plugins and plugin name %q", err, name)
			}
		})
	}
}
