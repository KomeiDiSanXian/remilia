package main

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzLoadTrustConfigFile(f *testing.F) {
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	for _, seed := range []string{
		"keys:\n  - id: k1\n    public_key: \"" + key + "\"\nlockfile: plugin.lock\n",
		"require_signature: true\nlockfile: plugin.lock\n",
		"revoked: [k1]\nlockfile: plugin.lock\n",
		"plugins:\n  trust:\n    keys:\n      - id: k1\n        public_key: \"" + key + "\"\n    lockfile: plugin.lock\n",
		"plugins:\n  other: {}\n",
		"",
		"not yaml: [\n",
		"plugins:\n  trust:\n    unknown: true\n",
		"null\n",
	} {
		f.Add([]byte(seed))
	}
	dir := f.TempDir()
	path := filepath.Join(dir, "config.yaml")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		for _, override := range []string{"", "plugin.lock"} {
			cfg, err := LoadTrustConfig(path, override)
			if err != nil {
				if cfg != nil {
					t.Fatalf("LoadTrustConfig(override=%q) returned config on error %v: %+v", override, err, cfg)
				}
				continue
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("LoadTrustConfig(override=%q) returned unvalidated config: %v", override, err)
			}
			if override != "" && cfg.Lockfile != override {
				t.Fatalf("lockfile override not applied: got %q want %q", cfg.Lockfile, override)
			}
			keys, err := cfg.TrustedKeys()
			if err != nil {
				t.Fatalf("TrustedKeys: %v", err)
			}
			if len(keys) != len(cfg.Keys) {
				t.Fatalf("TrustedKeys len = %d, want %d", len(keys), len(cfg.Keys))
			}
		}
	})
}
