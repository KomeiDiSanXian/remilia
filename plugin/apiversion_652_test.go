package plugin

import (
	"strings"
	"testing"
)

// 回归 #652：所有来源插件必须精确 api_version == "v2"，旧/当前/未来版本矩阵显式拒绝。
func TestManifestAPIVersionMatrixAllSources652(t *testing.T) {
	for _, source := range []SourceKind{SourceBuiltin, SourceNative, SourceWASM} {
		isolation := IsolationInProc
		if source == SourceWASM {
			isolation = IsolationSandbox
		}
		valid := Manifest{APIVersion: APIVersion, Name: "sample", Version: "1.0.0", Scope: ScopeAccount, Source: source, Isolation: isolation}
		if err := valid.Validate(); err != nil {
			t.Fatalf("%s valid manifest rejected: %v", source, err)
		}
		cases := []struct {
			name   string
			api    string
			reason string
		}{
			{"empty", "", "api_version is required"},
			{"v1", "v1", "unsupported api_version"},
			{"future", "v3", "unsupported api_version"},
			{"semver", "2.0.0", "unsupported api_version"},
			{"leading-space", " v2", "unsupported api_version"},
			{"trailing-space", "v2 ", "unsupported api_version"},
			{"case", "V2", "unsupported api_version"},
			{"numeric", "2", "unsupported api_version"},
		}
		for _, tc := range cases {
			t.Run(string(source)+"/"+tc.name, func(t *testing.T) {
				m := valid
				m.APIVersion = tc.api
				err := m.Validate()
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("Manifest.Validate(api=%q) = %v, want %q", tc.api, err, tc.reason)
				}
				// Registry 复用同一 Manifest 校验，不因 source 不同而放行。
				reg := NewRegistry()
				err = reg.Register(func() *Descriptor { return &Descriptor{Manifest: m} })
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("%s Registry.Register(api=%q) = %v, want %q", source, tc.api, err, tc.reason)
				}
				if names := reg.Names(); len(names) != 0 {
					t.Fatalf("rejected registration left plugins: %v", names)
				}
			})
		}
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor { return &Descriptor{Manifest: valid} }); err != nil {
			t.Fatalf("%s Registry.Register(valid v2): %v", source, err)
		}
		if _, ok := reg.Manifest("sample"); !ok {
			t.Fatalf("%s valid plugin missing after register", source)
		}
	}
}
