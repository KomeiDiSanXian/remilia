package plugin

import (
	"context"
	"strings"
	"testing"
)

func TestParseVersionAndCompare(t *testing.T) {
	valid := []struct {
		text string
		want string
	}{
		{"1.2.3", "1.2.3"},
		{"v1.2.3", "1.2.3"},
		{"1.2", "1.2.0"},
		{"3", "3.0.0"},
		{"1.2.3-rc.1", "1.2.3-rc.1"},
		{"1.2.3+build.5", "1.2.3"},
	}
	for _, tc := range valid {
		v, err := ParseVersion(tc.text)
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", tc.text, err)
		}
		if v.String() != tc.want {
			t.Fatalf("ParseVersion(%q).String() = %q, want %q", tc.text, v.String(), tc.want)
		}
	}
	for _, text := range []string{"", "abc", "1.x", "1.2.3.4", "1..2", "1.2.3-"} {
		if _, err := ParseVersion(text); err == nil {
			t.Fatalf("ParseVersion(%q) should fail", text)
		}
	}

	order := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
		"1.0.1",
		"1.1.0",
		"2.0.0",
	}
	for i := range order {
		for j := range order {
			a, err := ParseVersion(order[i])
			if err != nil {
				t.Fatalf("ParseVersion(%q): %v", order[i], err)
			}
			b, err := ParseVersion(order[j])
			if err != nil {
				t.Fatalf("ParseVersion(%q): %v", order[j], err)
			}
			got := a.Compare(b)
			want := compareInts(i, j)
			if got != want {
				t.Fatalf("Compare(%q, %q) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
}

func compareInts(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func TestParseDependency(t *testing.T) {
	valid := []struct {
		spec        string
		name        string
		constraints int
		text        string
	}{
		{spec: "permission", name: "permission", text: "permission"},
		{spec: " permission ", name: "permission", text: "permission"},
		{spec: "permission@2.1.0", name: "permission", constraints: 1},
		{spec: "permission@>=2.1.0", name: "permission", constraints: 1},
		{spec: "permission@^2.1.0", name: "permission", constraints: 2},
		{spec: "permission@~2.1", name: "permission", constraints: 2},
		{spec: "permission@>=2.0.0,<3.0.0", name: "permission", constraints: 2},
	}
	for _, tc := range valid {
		dep, err := ParseDependency(tc.spec)
		if err != nil {
			t.Fatalf("ParseDependency(%q): %v", tc.spec, err)
		}
		if dep.Name != tc.name {
			t.Fatalf("ParseDependency(%q).Name = %q, want %q", tc.spec, dep.Name, tc.name)
		}
		if got := len(dep.Constraints()); got != tc.constraints {
			t.Fatalf("ParseDependency(%q) constraints = %d, want %d", tc.spec, got, tc.constraints)
		}
		if tc.text != "" && dep.String() != tc.text {
			t.Fatalf("ParseDependency(%q).String() = %q, want %q", tc.spec, dep.String(), tc.text)
		}
	}
	for _, spec := range []string{"", "  ", "@1.0.0", "a@", "a@>", "a@>=x", "a b", "a@1.0.0,", "a@^"} {
		if _, err := ParseDependency(spec); err == nil {
			t.Fatalf("ParseDependency(%q) should fail", spec)
		}
	}
}

func TestDependencySatisfiedBy(t *testing.T) {
	tests := []struct {
		spec    string
		version string
		ok      bool
	}{
		{spec: "a", version: "0.0.1", ok: true},
		{spec: "a", version: "", ok: true},
		{spec: "a@2.1.0", version: "2.1.0", ok: true},
		{spec: "a@2.1.0", version: "2.1.1", ok: false},
		{spec: "a@>=2.1.0", version: "2.1.0", ok: true},
		{spec: "a@>=2.1.0", version: "2.0.9", ok: false},
		{spec: "a@>=2.1.0", version: "9.0.0", ok: true},
		{spec: "a@>2.0.0", version: "2.0.0", ok: false},
		{spec: "a@<=2.0.0", version: "2.0.0", ok: true},
		{spec: "a@<2.0.0", version: "2.0.0", ok: false},
		{spec: "a@!=1.5.0", version: "1.5.0", ok: false},
		{spec: "a@!=1.5.0", version: "1.5.1", ok: true},
		{spec: "a@^2.1.0", version: "2.9.9", ok: true},
		{spec: "a@^2.1.0", version: "3.0.0", ok: false},
		{spec: "a@^2.1.0", version: "2.0.9", ok: false},
		{spec: "a@^0.2.3", version: "0.2.9", ok: true},
		{spec: "a@^0.2.3", version: "0.3.0", ok: false},
		{spec: "a@^0.0.3", version: "0.0.4", ok: false},
		{spec: "a@~2.1.0", version: "2.1.9", ok: true},
		{spec: "a@~2.1.0", version: "2.2.0", ok: false},
		{spec: "a@>=2.0.0,<3.0.0", version: "2.5.0", ok: true},
		{spec: "a@>=2.0.0,<3.0.0", version: "3.0.0", ok: false},
		{spec: "a@>=2.0.0", version: "1.0.0-rc.1", ok: false},
	}
	for _, tc := range tests {
		dep, err := ParseDependency(tc.spec)
		if err != nil {
			t.Fatalf("ParseDependency(%q): %v", tc.spec, err)
		}
		err = dep.SatisfiedBy(tc.version)
		if tc.ok && err != nil {
			t.Fatalf("%q vs %q: unexpected error %v", tc.spec, tc.version, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%q vs %q: expected error", tc.spec, tc.version)
		}
	}
	dep, err := ParseDependency("a@>=1.0.0")
	if err != nil {
		t.Fatalf("ParseDependency: %v", err)
	}
	if err := dep.SatisfiedBy(""); err == nil || !strings.Contains(err.Error(), "has no version") {
		t.Fatalf("empty version err = %v", err)
	}
	if err := dep.SatisfiedBy("nope"); err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("invalid version err = %v", err)
	}
}

func TestManifestRejectsInvalidDependencySpec(t *testing.T) {
	m := testManifest("p", ScopeAccount)
	m.Deps = []string{"x@@1.0.0"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("Validate err = %v, want dependency error", err)
	}
	m = testManifest("p", ScopeAccount)
	m.Deps = []string{"x"}
	m.OptionalDeps = []string{"x@>=1.0.0"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "both required and optional") {
		t.Fatalf("Validate err = %v, want duplicate declaration error", err)
	}
	m = testManifest("p", ScopeAccount)
	m.Deps = []string{"x", "x"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate dependency") {
		t.Fatalf("Validate err = %v, want duplicate dependency error", err)
	}
}

func TestRegistryRejectsInvalidDependencySpec(t *testing.T) {
	reg := NewRegistry()
	err := reg.Register(func() *Descriptor {
		m := testManifest("bad", ScopeAccount)
		m.Deps = []string{"x@>>1"}
		return &Descriptor{Manifest: m}
	})
	if err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("Register err = %v, want dependency error", err)
	}
}

func TestRegistryEnforcesVersionConstraints(t *testing.T) {
	newRegistry := func(deps []string) *Registry {
		t.Helper()
		reg := NewRegistry()
		if err := reg.Register(func() *Descriptor {
			m := testManifest("base", ScopeAccount)
			m.Version = "1.0.0"
			return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "base", nil }}
		}); err != nil {
			t.Fatalf("Register base: %v", err)
		}
		if err := reg.Register(func() *Descriptor {
			m := testManifest("feature", ScopeAccount)
			m.Deps = deps
			return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "feature", nil }}
		}); err != nil {
			t.Fatalf("Register feature: %v", err)
		}
		return reg
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: newRegistry([]string{"base@>=1.0.0"})})
	if err != nil {
		t.Fatalf("satisfied constraint should pass: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	_, err = NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: newRegistry([]string{"base@>=2.0.0"})})
	if err == nil || !strings.Contains(err.Error(), "does not satisfy") {
		t.Fatalf("NewHost err = %v, want version constraint error", err)
	}
}

func TestRegistryEnforcesOptionalVersionConstraints(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		m := testManifest("base", ScopeAccount)
		m.Version = "1.5.0"
		return &Descriptor{Manifest: m}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base@^2.0.0"}
		return &Descriptor{Manifest: m}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()
	_, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err == nil || !strings.Contains(err.Error(), "optional dependency") {
		t.Fatalf("NewHost err = %v, want optional dependency version error", err)
	}
}

func TestRegistryAllowsUnregisteredOptionalDependency(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"missing@>=9.0.0"}
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "feature", nil }}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()
}

func TestHostOptionalDependencyInjectedWhenPresent(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var order []string
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("opt", ScopeAccount),
			Setup: func(*Context) (any, error) {
				order = append(order, "setup:opt")
				return "opt-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register opt: %v", err)
	}
	var seen any
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"opt"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				order = append(order, "setup:feature")
				seen = pctx.Services["opt"]
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if seen != "opt-instance" {
		t.Fatalf("optional dep service = %#v", seen)
	}
	if len(order) != 2 || order[0] != "setup:opt" {
		t.Fatalf("setup order = %v, want opt before feature", order)
	}
}

func TestHostMissingOptionalDependencyDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var setups int
	var hasService bool
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"absent"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				setups++
				_, hasService = pctx.Services["absent"]
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if setups != 1 || hasService {
		t.Fatalf("setups=%d hasService=%v, want 1/false", setups, hasService)
	}
}

func TestHostOptionalDependencyDoesNotBlockDisable(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	var optional bool
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("opt", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "opt", nil },
		}
	}); err != nil {
		t.Fatalf("Register opt: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"opt"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				_, optional = pctx.Services["opt"]
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if !optional {
		t.Fatal("optional dependency should be injected")
	}
	if err := h.DisablePlugin(ctx, "opt"); err != nil {
		t.Fatalf("DisablePlugin(opt): %v", err)
	}
	if _, ok := h.Get("feature"); !ok {
		t.Fatal("dependent of an optional dependency should keep running")
	}
}

func TestHostRequiredDependencyStillBlocksDisable(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeAccount),
			Setup:    func(*Context) (any, error) { return "base", nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.Deps = []string{"base@>=1.0.0"}
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "feature", nil }}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
	if err := h.DisablePlugin(ctx, "base"); err == nil || !strings.Contains(err.Error(), "required by") {
		t.Fatalf("DisablePlugin(base) err = %v, want required-by error", err)
	}
}

func TestHostOptionalWiderScopeDependency(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: testManifest("base", ScopeNode),
			Setup:    func(*Context) (any, error) { return "base-node", nil },
		}
	}); err != nil {
		t.Fatalf("Register base: %v", err)
	}
	var seen any
	var seenSet bool
	if err := reg.Register(func() *Descriptor {
		m := testManifest("feature", ScopeAccount)
		m.OptionalDeps = []string{"base"}
		return &Descriptor{
			Manifest: m,
			Setup: func(pctx *Context) (any, error) {
				seen, seenSet = pctx.Services["base"]
				return "feature", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register feature: %v", err)
	}
	account := identityForTest()

	// 没有 Resolver 时可选依赖视为不存在，Setup 照常执行。
	withoutResolver, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost without resolver: %v", err)
	}
	if err := withoutResolver.Start(ctx); err != nil {
		t.Fatalf("Start without resolver: %v", err)
	}
	if seenSet {
		t.Fatalf("optional wider-scope dep injected without resolver: %#v", seen)
	}
	_ = withoutResolver.Stop(ctx)

	node, err := NewHost(HostConfig{Scope: ScopeNode, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost node: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node Start: %v", err)
	}
	defer func() { _ = node.Stop(ctx) }()

	withResolver, err := NewHost(HostConfig{
		Scope:    ScopeAccount,
		Account:  &account,
		Registry: reg,
		Resolver: node,
	})
	if err != nil {
		t.Fatalf("NewHost with resolver: %v", err)
	}
	if err := withResolver.Start(ctx); err != nil {
		t.Fatalf("account Start: %v", err)
	}
	defer func() { _ = withResolver.Stop(ctx) }()
	if !seenSet || seen != "base-node" {
		t.Fatalf("optional wider-scope dep = %#v/%v, want base-node/true", seen, seenSet)
	}
}

func TestHostOptionalDependencyScopeDirection(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		return &Descriptor{Manifest: testManifest("account-plugin", ScopeAccount)}
	}); err != nil {
		t.Fatalf("Register account: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("node-plugin", ScopeNode)
		m.OptionalDeps = []string{"account-plugin"}
		return &Descriptor{Manifest: m}
	}); err != nil {
		t.Fatalf("Register node: %v", err)
	}
	account := identityForTest()
	_, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err == nil || !strings.Contains(err.Error(), "cannot optionally depend on") {
		t.Fatalf("NewHost err = %v, want scope error", err)
	}
}

func TestHostOptionalDependencyCycleDoesNotFail(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry()
	if err := reg.Register(func() *Descriptor {
		m := testManifest("a", ScopeAccount)
		m.OptionalDeps = []string{"b"}
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "a", nil }}
	}); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	if err := reg.Register(func() *Descriptor {
		m := testManifest("b", ScopeAccount)
		m.Deps = []string{"a"}
		return &Descriptor{Manifest: m, Setup: func(*Context) (any, error) { return "b", nil }}
	}); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	account := identityForTest()
	h, err := NewHost(HostConfig{Scope: ScopeAccount, Account: &account, Registry: reg})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("soft cycle should not block start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()
}
