package all

import "testing"

// TestFactoriesAreUniqueAndIncludeUpdater 保证分发版工厂清单可注册，并包含 #242
// 新增的 updater（cmd/remilia 与 remilia-replay 共用该清单）。
func TestFactoriesAreUniqueAndIncludeUpdater(t *testing.T) {
	seen := make(map[string]bool)
	for _, factory := range Factories() {
		if factory == nil {
			t.Fatal("nil factory in all.Factories()")
		}
		descriptor := factory()
		if descriptor == nil {
			t.Fatal("factory returned nil descriptor")
		}
		name := descriptor.Manifest.Name
		if name == "" {
			t.Fatalf("factory %T returned empty manifest name", factory)
		}
		if seen[name] {
			t.Fatalf("duplicate plugin factory %q", name)
		}
		seen[name] = true
	}
	if !seen["updater"] {
		t.Fatal("updater factory missing from all.Factories()")
	}
}
