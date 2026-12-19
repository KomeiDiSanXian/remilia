package pkgmgr

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestPkgmgrRegistryManifestAPIVersionMatrix652(t *testing.T) {
	base := plugin.Manifest{
		APIVersion: plugin.APIVersion, Name: "weather", Version: "1.0.0",
		Scope: plugin.ScopeAccount, Source: plugin.SourceWASM, Isolation: plugin.IsolationSandbox,
	}
	valid, err := jsonx.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseRegistryManifest(valid, "weather", "1.0.0"); err != nil {
		t.Fatalf("valid v2 manifest rejected: %v", err)
	}
	cases := []struct {
		name string
		api  string
		want string
	}{
		{"empty", "", "api_version"},
		{"v1", "v1", "api_version"},
		{"future", "v3", "api_version"},
		{"padded", " v2", "api_version"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			m.APIVersion = tc.api
			raw, err := jsonx.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			_, err = parseRegistryManifest(raw, "weather", "1.0.0")
			if err == nil || !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseRegistryManifest(api=%q) err = %v, want ErrIntegrity %q", tc.api, err, tc.want)
			}
		})
	}
}
