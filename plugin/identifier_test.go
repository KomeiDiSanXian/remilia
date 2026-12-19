package plugin

// 回归 #609：对应修复/增强的确定性回归测试。

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

func TestValidatePluginIdentifierMatrix609(t *testing.T) {
	valid := []string{
		"a",
		"plugin",
		"plugin-name",
		"plugin_name",
		"plugin.name",
		"A1",
		"a.b-c_d",
		strings.Repeat("a", MaxPluginNameLength),
	}
	for _, name := range valid {
		if err := ValidateIdentifier(name); err != nil {
			t.Fatalf("ValidateIdentifier(%q) = %v, want nil", name, err)
		}
		if err := ValidatePluginName(name); err != nil && name != "trust" && name != "registry" {
			t.Fatalf("ValidatePluginName(%q) = %v, want nil", name, err)
		}
	}
	invalid := []string{
		"",
		"../evil",
		"foo/bar",
		`foo\bar`,
		"foo:bar",
		"..",
		"foo..bar",
		".hidden",
		"-leading-dash",
		"_leading_underscore",
		"has space",
		"line\nbreak",
		"tab\tname",
		"bad\x00name",
		"插件",
		strings.Repeat("a", MaxPluginNameLength+1),
	}
	for _, name := range invalid {
		if err := ValidateIdentifier(name); err == nil {
			t.Fatalf("ValidateIdentifier(%q) accepted invalid identifier", name)
		}
		if err := ValidatePluginName(name); err == nil {
			t.Fatalf("ValidatePluginName(%q) accepted invalid plugin name", name)
		}
	}
	for _, reserved := range []string{"trust", "registry"} {
		if err := ValidateIdentifier(reserved); err != nil {
			t.Fatalf("ValidateIdentifier(%q) = %v, want nil", reserved, err)
		}
		if err := ValidatePluginName(reserved); err == nil {
			t.Fatalf("ValidatePluginName(%q) accepted reserved name", reserved)
		}
	}
}

func TestManifestAndRegistryRejectInvalidPluginNames609(t *testing.T) {
	invalid := []string{"../evil", "foo/bar", `foo\bar`, "foo:bar", ".hidden", "foo..bar", "trust", "registry"}
	for _, name := range invalid {
		t.Run(name, func(t *testing.T) {
			m := testManifest(name, ScopeAccount)
			if err := m.Validate(); err == nil {
				t.Fatalf("Manifest.Validate accepted %q", name)
			}
			reg := NewRegistry()
			err := reg.Register(func() *Descriptor {
				return &Descriptor{Manifest: testManifest(name, ScopeAccount)}
			})
			if err == nil {
				t.Fatalf("Registry.Register accepted %q", name)
			}
			if names := reg.Names(); len(names) != 0 {
				t.Fatalf("registry names = %v, want none", names)
			}
		})
	}
	reg := NewRegistry()
	for _, name := range []string{"foo", "foo.bar", "foo-bar", "foo_bar", "A1"} {
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{Manifest: testManifest(name, ScopeAccount)}
		}); err != nil {
			t.Fatalf("Register(%q): %v", name, err)
		}
	}
	if len(reg.Names()) != 5 {
		t.Fatalf("names = %v", reg.Names())
	}
}

// TestAcceptedPluginNamesKeepSchedulerPrefixesAndStateNamespacesDistinct609
// 验证接受的点/横线/下划线插件名不会因清理前缀互相误删（原先 foo/bar 与
// foo 共享 "foo/" 前缀；冒号会造成状态键歧义，已被共享校验拒绝）。
func TestAcceptedPluginNamesKeepSchedulerPrefixesAndStateNamespacesDistinct609(t *testing.T) {
	ctx := t.Context()
	virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
	sched := scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: virtual}))
	reg := NewRegistry()
	var runs atomic.Int32
	for _, name := range []string{"foo", "foo.bar", "foo-bar", "foo_bar"} {
		if err := reg.Register(func() *Descriptor {
			return &Descriptor{
				Manifest: testManifest(name, ScopeAccount),
				Setup: func(pctx *Context) (any, error) {
					if err := pctx.Scheduler.Every(name+"/job", time.Minute, func(context.Context) error {
						runs.Add(1)
						return nil
					}); err != nil {
						return nil, err
					}
					return name, nil
				},
			}
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{
		Scope:      ScopeAccount,
		Account:    &account,
		Registry:   reg,
		Scheduler:  sched,
		Primitives: clock.Source{Clock: virtual},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if err := h.DisablePlugin(ctx, "foo"); err != nil {
		t.Fatalf("DisablePlugin(foo): %v", err)
	}
	jobs := sched.Jobs()
	for _, suffix := range []string{"foo.bar/job", "foo-bar/job", "foo_bar/job"} {
		found := slices.Contains(jobs, suffix)
		if !found {
			t.Fatalf("job %q removed by disabling plugin foo; jobs=%v", suffix, jobs)
		}
	}
	for _, job := range jobs {
		if job == "foo/job" {
			t.Fatalf("disabled plugin job survived: %v", jobs)
		}
	}
}

func TestManifestDependencySpecsUseSharedIdentifierValidation609(t *testing.T) {
	m := testManifest("consumer", ScopeAccount)
	m.Deps = []string{"../evil"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("Validate invalid dependency name = %v, want dependency error", err)
	}
	m = testManifest("consumer", ScopeAccount)
	m.Deps = []string{"trust"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("Validate reserved dependency name = %v, want reserved error", err)
	}
}
