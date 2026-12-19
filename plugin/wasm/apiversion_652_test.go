package wasm

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestWasmValidateManifestAPIVersionMatrix652(t *testing.T) {
	if APIVersion != plugin.APIVersion {
		t.Fatalf("wasm.APIVersion = %q, want plugin.APIVersion %q", APIVersion, plugin.APIVersion)
	}
	base := plugin.Manifest{
		APIVersion: plugin.APIVersion, Name: "weather", Version: "1.0.0",
		Scope: plugin.ScopeAccount, Source: plugin.SourceWASM, Isolation: plugin.IsolationSandbox,
	}
	if err := validateManifest(base); err != nil {
		t.Fatalf("valid wasm manifest rejected: %v", err)
	}
	cases := []struct {
		name string
		api  string
	}{
		{"empty", ""},
		{"v1", "v1"},
		{"future", "v3"},
		{"padded", " v2"},
		{"case", "V2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			m.APIVersion = tc.api
			err := validateManifest(m)
			if err == nil || !errors.Is(err, ErrInvalidManifest) || !strings.Contains(err.Error(), "api_version") {
				t.Fatalf("validateManifest(api=%q) err = %v, want ErrInvalidManifest/api_version", tc.api, err)
			}
			// Factory 也必须在读取模块前拒绝非法 APIVersion。
			if _, err := Factory("missing.wasm", m, Options{}); err == nil || !strings.Contains(err.Error(), "api_version") {
				t.Fatalf("Factory(api=%q) err = %v, want api_version rejection", tc.api, err)
			}
		})
	}
}
