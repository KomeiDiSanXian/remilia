package plugin

import (
	"context"
	"strings"
	"testing"
)

// TestDisabledPluginDependencyVersionsAreNotValidated 覆盖 #362：被
// HostConfig.Disabled 禁用的插件不参与依赖版本校验；同一注册表下启用该插件
// 时版本约束仍严格生效。
func TestDisabledPluginDependencyVersionsAreNotValidated(t *testing.T) {
	ctx := context.Background()
	newRegistry := func() (*Registry, *int, *int) {
		baseSetups, featureSetups := new(int), new(int)
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			m := testManifest("base", ScopeAccount)
			m.Version = "1.5.0"
			return &Descriptor{
				Manifest: m,
				Setup: func(*Context) (any, error) {
					*baseSetups++
					return "base", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register base: %v", err)
		}
		if err := reg.Register(func() *Descriptor {
			m := testManifest("feature", ScopeAccount, "base@^2.0.0")
			return &Descriptor{
				Manifest: m,
				Setup: func(*Context) (any, error) {
					*featureSetups++
					return "feature", nil
				},
			}
		}); err != nil {
			t.Fatalf("Register feature: %v", err)
		}
		return reg, baseSetups, featureSetups
	}
	account := identityForTest()

	reg, baseSetups, featureSetups := newRegistry()
	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Disabled: map[string]bool{"feature": true},
	})
	if err != nil {
		t.Fatalf("NewHost with disabled incompatible plugin failed: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start with disabled incompatible plugin: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if *baseSetups != 1 || *featureSetups != 0 {
		t.Fatalf("setups base=%d feature=%d, want 1/0", *baseSetups, *featureSetups)
	}
	if _, ok := h.Get("base"); !ok {
		t.Fatal("enabled base plugin should be loaded")
	}
	if _, ok := h.Get("feature"); ok {
		t.Fatal("disabled feature plugin must not be loaded")
	}

	// 启用不兼容的 feature 时，必选依赖版本校验仍严格失败。
	enabledReg, _, _ := newRegistry()
	if _, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: enabledReg,
	}); err == nil || !strings.Contains(err.Error(), "does not satisfy") {
		t.Fatalf("NewHost with enabled incompatible plugin err = %v, want version constraint error", err)
	}
}

// TestDisabledOptionalDependencyVersionNotValidated 覆盖 #362：被禁用的可选
// 依赖边不参与版本校验；可选依赖被禁用时插件正常启动且不注入该服务。
func TestDisabledOptionalDependencyVersionNotValidated(t *testing.T) {
	ctx := context.Background()
	baseSetups, featureSetups := new(int), new(int)
	var seenBase bool
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		m := testManifest("base", ScopeAccount)
		m.Version = "1.5.0"
		return &Descriptor{
			Manifest: m,
			Setup: func(*Context) (any, error) {
				*baseSetups++
				return "base", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base@^2.0.0"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				*featureSetups++
				_, seenBase = pctx.Services["base"]
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()

	// 可选依赖启用时版本不满足，仍应按严格策略失败。
	if _, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
	}); err == nil || !strings.Contains(err.Error(), "optional dependency") {
		t.Fatalf("NewHost with enabled incompatible optional dep err = %v, want optional version error", err)
	}

	h, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Disabled: map[string]bool{"base": true},
	})
	if err != nil {
		t.Fatalf("NewHost with disabled incompatible optional dep failed: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start with disabled incompatible optional dep: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if *baseSetups != 0 || *featureSetups != 1 {
		t.Fatalf("setups base=%d feature=%d, want 0/1", *baseSetups, *featureSetups)
	}
	if seenBase {
		t.Fatal("disabled optional dependency must not be injected")
	}
	if _, ok := h.Get("feature"); !ok {
		t.Fatal("feature plugin should be loaded")
	}
	if _, ok := h.Get("base"); ok {
		t.Fatal("disabled base plugin must not be loaded")
	}
}
