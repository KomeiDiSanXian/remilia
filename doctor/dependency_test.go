package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type doctorDepSpec struct {
	name     string
	version  string
	deps     []string
	optional []string
	scope    plugin.Scope
}

func newDoctorDependencyRegistry(t *testing.T, specs ...doctorDepSpec) (*plugin.Registry, error) {
	t.Helper()
	reg := plugin.NewRegistry()
	for _, spec := range specs {
		scope := spec.scope
		if scope == "" {
			scope = plugin.ScopeAccount
		}
		version := spec.version
		if version == "" {
			version = "1.0.0"
		}
		err := reg.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: plugin.Manifest{
					APIVersion:   "v2",
					Name:         spec.name,
					Version:      version,
					Scope:        scope,
					Source:       plugin.SourceBuiltin,
					Isolation:    plugin.IsolationInProc,
					Deps:         append([]string(nil), spec.deps...),
					OptionalDeps: append([]string(nil), spec.optional...),
				},
				Setup: func(*plugin.Context) (any, error) { return spec.name, nil },
			}
		})
		if err != nil {
			return reg, err
		}
	}
	return reg, nil
}

func doctorPluginsCheck(t *testing.T, reg *plugin.Registry, disabled map[string]bool) Check {
	t.Helper()
	in := baseInput(t)
	in.Registry = reg
	plugins := make(map[string]map[string]any, len(disabled))
	for name, isDisabled := range disabled {
		plugins[name] = map[string]any{"enabled": !isDisabled}
	}
	in.Config.Plugins = plugins
	return findCheck(t, Run(context.Background(), in), "plugins")
}

func hostDependencyStartError(t *testing.T, reg *plugin.Registry, disabled map[string]bool) error {
	t.Helper()
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Disabled: disabled,
	})
	if err != nil {
		return err
	}
	if err := h.Start(context.Background()); err != nil {
		return err
	}
	return h.Stop(context.Background())
}

// TestDoctorPluginDependencyConstraintsAndHostParity610 覆盖 #610：版本约束、
// 必选/可选缺失、禁用边、scope 与依赖环的 doctor 结论必须与 Host 一致。
func TestDoctorPluginDependencyConstraintsAndHostParity610(t *testing.T) {
	cases := []struct {
		name     string
		specs    []doctorDepSpec
		disabled map[string]bool
		wantPass bool
		wantMsg  string
	}{
		{
			name: "satisfied constrained required",
			specs: []doctorDepSpec{
				{name: "dep", version: "2.1.0"},
				{name: "consumer", deps: []string{"dep@>=2.0.0"}},
			},
			wantPass: true,
		},
		{
			name: "unsatisfied constrained required",
			specs: []doctorDepSpec{
				{name: "dep", version: "2.1.0"},
				{name: "consumer", deps: []string{"dep@>=3.0.0"}},
			},
			wantMsg: "does not satisfy",
		},
		{
			name: "plain required dependency",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0"},
				{name: "consumer", deps: []string{"dep"}},
			},
			wantPass: true,
		},
		{
			name: "missing required dependency",
			specs: []doctorDepSpec{
				{name: "consumer", deps: []string{"missing"}},
			},
			wantMsg: `unknown plugin "missing"`,
		},
		{
			name: "missing constrained required dependency",
			specs: []doctorDepSpec{
				{name: "consumer", deps: []string{"missing@>=1.0.0"}},
			},
			wantMsg: `unknown plugin "missing"`,
		},
		{
			name: "optional missing is allowed",
			specs: []doctorDepSpec{
				{name: "consumer", optional: []string{"missing@>=1.0.0"}},
			},
			wantPass: true,
		},
		{
			name: "optional satisfied",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.2.0"},
				{name: "consumer", optional: []string{"dep@^1.0.0"}},
			},
			wantPass: true,
		},
		{
			name: "optional unsatisfied",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0"},
				{name: "consumer", optional: []string{"dep@>=2.0.0"}},
			},
			wantMsg: "optional dependency",
		},
		{
			name: "optional disabled is allowed",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0"},
				{name: "consumer", optional: []string{"dep@>=2.0.0"}},
			},
			disabled: map[string]bool{"dep": true},
			wantPass: true,
		},
		{
			name: "required disabled fails",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0"},
				{name: "consumer", deps: []string{"dep@>=2.0.0"}},
			},
			disabled: map[string]bool{"dep": true},
			wantMsg:  "disabled",
		},
		{
			name: "disabled consumer ignores bad dependencies",
			specs: []doctorDepSpec{
				{name: "consumer", deps: []string{"missing@>=1.0.0"}},
			},
			disabled: map[string]bool{"consumer": true},
			wantPass: true,
		},
		{
			name: "required dependency cycle",
			specs: []doctorDepSpec{
				{name: "a", deps: []string{"b"}},
				{name: "b", deps: []string{"a"}},
			},
			wantMsg: "dependency cycle",
		},
		{
			name: "optional soft cycle is allowed",
			specs: []doctorDepSpec{
				{name: "a", optional: []string{"b"}},
				{name: "b", deps: []string{"a"}},
			},
			wantPass: true,
		},
		{
			name: "required scope direction invalid",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0", scope: plugin.ScopeAccount},
				{name: "consumer", scope: plugin.ScopeCluster, deps: []string{"dep"}},
			},
			wantMsg: "cannot depend",
		},
		{
			name: "optional scope direction invalid",
			specs: []doctorDepSpec{
				{name: "dep", version: "1.0.0", scope: plugin.ScopeAccount},
				{name: "consumer", scope: plugin.ScopeCluster, optional: []string{"dep"}},
			},
			wantMsg: "cannot optionally depend",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := newDoctorDependencyRegistry(t, tc.specs...)
			if err != nil {
				t.Fatalf("register: %v", err)
			}
			check := doctorPluginsCheck(t, reg, tc.disabled)
			if tc.wantPass && check.Status != StatusPass {
				t.Fatalf("doctor plugins = %s (%s), want pass", check.Status, check.Message)
			}
			if !tc.wantPass {
				if check.Status != StatusFail {
					t.Fatalf("doctor plugins = %s (%s), want fail", check.Status, check.Message)
				}
				if tc.wantMsg != "" && !strings.Contains(check.Message, tc.wantMsg) {
					t.Fatalf("doctor message = %q, want substring %q", check.Message, tc.wantMsg)
				}
				if tc.name == "unsatisfied constrained required" &&
					(!strings.Contains(check.Message, "2.1.0") || !strings.Contains(check.Message, ">=3.0.0")) {
					t.Fatalf("unsatisfied message missing expected/actual version: %q", check.Message)
				}
			}
			hostErr := hostDependencyStartError(t, reg, tc.disabled)
			if (hostErr == nil) != tc.wantPass {
				t.Fatalf("Host start err = %v, doctor pass=%v; want parity", hostErr, tc.wantPass)
			}
		})
	}
}

func TestDoctorMalformedDependencySpecReportsValidationError610(t *testing.T) {
	manifest := plugin.Manifest{
		APIVersion: "v2",
		Name:       "consumer",
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceBuiltin,
		Isolation:  plugin.IsolationInProc,
		Deps:       []string{"dep@>=bad"},
	}
	if err := manifest.Validate(); err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("Manifest.Validate malformed dependency = %v, want dependency validation error", err)
	}
	reg, err := newDoctorDependencyRegistry(t, doctorDepSpec{
		name: "consumer",
		deps: []string{"dep@>=bad"},
	})
	if err == nil {
		t.Fatal("Register accepted malformed dependency constraint")
	}
	if !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("Register error = %v, want dependency validation error", err)
	}
	in := baseInput(t)
	in.Registry = reg
	in.RegistryErr = err
	pluginCheck := findCheck(t, Run(context.Background(), in), "plugins")
	if pluginCheck.Status != StatusFail || !strings.Contains(pluginCheck.Message, "dependency") {
		t.Fatalf("doctor plugins with RegistryErr = %+v, want dependency validation failure", pluginCheck)
	}
}
