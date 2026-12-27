package plugin_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func diagnoseTestDescriptor(name, version string, source plugin.SourceKind, scope plugin.Scope) *plugin.Descriptor {
	isolation := plugin.IsolationInProc
	if source == plugin.SourceWASM {
		isolation = plugin.IsolationSandbox
	}
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: plugin.APIVersion,
			Name:       name,
			Version:    version,
			Scope:      scope,
			Source:     source,
			Isolation:  isolation,
		},
	}
}

func diagnoseRegister(t *testing.T, reg *plugin.Registry, desc *plugin.Descriptor) {
	t.Helper()
	if err := reg.Register(func() *plugin.Descriptor { return desc }); err != nil {
		t.Fatalf("Register(%s): %v", desc.Manifest.Name, err)
	}
}

func findDiagnostics(diags []plugin.Diagnostic, stage string) []plugin.Diagnostic {
	var out []plugin.Diagnostic
	for _, d := range diags {
		if d.Stage == stage {
			out = append(out, d)
		}
	}
	return out
}

func diagnoseContainsStageSeverityReason(diags []plugin.Diagnostic, stage, severity, reasonSub string) bool {
	for _, d := range diags {
		if d.Stage == stage && d.Severity == severity && strings.Contains(d.Reason, reasonSub) {
			return true
		}
	}
	return false
}

func TestDiagnoseDescriptorValidAndCapabilityBoundary799(t *testing.T) {
	reg := plugin.NewRegistry()
	diagnoseRegister(t, reg, diagnoseTestDescriptor("storage", "1.2.3", plugin.SourceNative, plugin.ScopeAccount))

	native := diagnoseTestDescriptor("example", "1.0.0", plugin.SourceNative, plugin.ScopeAccount)
	native.Manifest.Deps = []string{"storage@>=1.0.0"}
	diags := plugin.DiagnoseDescriptor(native, reg)
	if plugin.HasDiagnosticError(diags) {
		t.Fatalf("valid native descriptor diagnostics contain errors: %+v", diags)
	}
	if !diagnoseContainsStageSeverityReason(diags, plugin.DiagnosticStageCapabilityEnforcement, plugin.DiagnosticWarning, "enforced only for WASM sandbox") {
		t.Fatalf("native capability boundary note missing: %+v", diags)
	}
	for _, d := range findDiagnostics(diags, plugin.DiagnosticStageCapabilityEnforcement) {
		if d.Details["enforced"] != false {
			t.Fatalf("native capability enforced = %v, want false", d.Details["enforced"])
		}
		if !strings.Contains(d.Reason, "trusted in-process") {
			t.Fatalf("native capability reason = %q", d.Reason)
		}
		if len(d.Suggestions) == 0 {
			t.Fatal("capability boundary diagnostic has no suggestion")
		}
	}
	again := plugin.DiagnoseDescriptor(native, reg)
	if !reflect.DeepEqual(diags, again) {
		t.Fatalf("diagnostics are not deterministic:\n%#v\n%#v", diags, again)
	}

	wasm := diagnoseTestDescriptor("sandboxed", "1.0.0", plugin.SourceWASM, plugin.ScopeAccount)
	wasm.Manifest.Capabilities = []plugin.Capability{plugin.CapabilityConfig}
	wasmDiags := plugin.DiagnoseDescriptor(wasm, nil)
	if plugin.HasDiagnosticError(wasmDiags) {
		t.Fatalf("valid wasm descriptor diagnostics contain errors: %+v", wasmDiags)
	}
	if !diagnoseContainsStageSeverityReason(wasmDiags, plugin.DiagnosticStageCapabilityEnforcement, plugin.DiagnosticInfo, "enforced by the WASM sandbox") {
		t.Fatalf("wasm capability enforcement note missing: %+v", wasmDiags)
	}
	if got := findDiagnostics(wasmDiags, plugin.DiagnosticStageCapabilityEnforcement)[0].Details["enforced"]; got != true {
		t.Fatalf("wasm capability enforced = %v, want true", got)
	}
}

func TestDiagnoseDescriptorStagesAndSuggestions799(t *testing.T) {
	reg := plugin.NewRegistry()
	diagnoseRegister(t, reg, diagnoseTestDescriptor("acct", "1.0.0", plugin.SourceNative, plugin.ScopeAccount))
	diagnoseRegister(t, reg, diagnoseTestDescriptor("zeta", "1.0.0", plugin.SourceNative, plugin.ScopeAccount))

	cases := []struct {
		name    string
		mutate  func(*plugin.Descriptor)
		stage   string
		reason  string
		details map[string]any
	}{
		{
			name:   "missing name",
			mutate: func(d *plugin.Descriptor) { d.Manifest.Name = "" },
			stage:  plugin.DiagnosticStageIdentifier, reason: "plugin name is required",
		},
		{
			name:   "invalid identifier",
			mutate: func(d *plugin.Descriptor) { d.Manifest.Name = "bad/name" },
			stage:  plugin.DiagnosticStageIdentifier, reason: "invalid",
		},
		{
			name:   "missing api version",
			mutate: func(d *plugin.Descriptor) { d.Manifest.APIVersion = "" },
			stage:  plugin.DiagnosticStageAPIVersion, reason: "api_version is required",
		},
		{
			name:   "wrong api version",
			mutate: func(d *plugin.Descriptor) { d.Manifest.APIVersion = "v1" },
			stage:  plugin.DiagnosticStageAPIVersion, reason: `unsupported api_version "v1"`,
		},
		{
			name:   "invalid scope",
			mutate: func(d *plugin.Descriptor) { d.Manifest.Scope = "global" },
			stage:  plugin.DiagnosticStageScope, reason: `invalid scope "global"`,
		},
		{
			name:   "invalid source",
			mutate: func(d *plugin.Descriptor) { d.Manifest.Source = "unknown" },
			stage:  plugin.DiagnosticStageSource, reason: `invalid source "unknown"`,
		},
		{
			name:   "process source",
			mutate: func(d *plugin.Descriptor) { d.Manifest.Source = "process" },
			stage:  plugin.DiagnosticStageSource, reason: "process runtime not implemented",
		},
		{
			name: "wasm requires sandbox",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Source = plugin.SourceWASM
				d.Manifest.Isolation = plugin.IsolationInProc
			},
			stage: plugin.DiagnosticStageIsolation, reason: "wasm must use sandbox isolation",
		},
		{
			name: "native requires inproc",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Source = plugin.SourceNative
				d.Manifest.Isolation = plugin.IsolationSandbox
			},
			stage: plugin.DiagnosticStageIsolation, reason: "native must use inproc isolation",
		},
		{
			name: "malformed dependency",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Deps = []string{"storage@"}
			},
			stage: plugin.DiagnosticStageDependency, reason: "dependency",
		},
		{
			name: "missing required dependency",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Deps = []string{"missing@>=2.0.0"}
			},
			stage: plugin.DiagnosticStageDependency, reason: `missing required dependency "missing"`,
		},
		{
			name: "dependency version mismatch",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Deps = []string{"acct@>=2.0.0"}
			},
			stage: plugin.DiagnosticStageDependency, reason: "acct",
		},
		{
			name: "dependency scope mismatch",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Scope = plugin.ScopeCluster
				d.Manifest.Deps = []string{"acct"}
			},
			stage: plugin.DiagnosticStageDependency, reason: "cannot depend on acct (account)",
		},
		{
			name: "optional dependency version mismatch",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.OptionalDeps = []string{"acct@>=2.0.0"}
			},
			stage: plugin.DiagnosticStageDependency, reason: "acct",
		},
		{
			name: "unknown capability",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Capabilities = []plugin.Capability{"teleport"}
			},
			stage: plugin.DiagnosticStageCapability, reason: "teleport",
		},
		{
			name: "duplicate capability",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityState}
			},
			stage: plugin.DiagnosticStageCapability, reason: "duplicate",
		},
		{
			name: "invalid config schema",
			mutate: func(d *plugin.Descriptor) {
				d.ConfigSchema = []plugin.ConfigField{
					{Key: "same", Type: plugin.ConfigTypeString},
					{Key: "same", Type: plugin.ConfigTypeString},
				}
			},
			stage: plugin.DiagnosticStageConfigSchema, reason: "duplicate",
		},
		{
			name: "negative state schema version",
			mutate: func(d *plugin.Descriptor) {
				d.Manifest.StateSchemaVersion = -1
			},
			stage: plugin.DiagnosticStageManifest, reason: "state_schema_version",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desc := diagnoseTestDescriptor("example", "1.0.0", plugin.SourceNative, plugin.ScopeAccount)
			tc.mutate(desc)
			diags := plugin.DiagnoseDescriptor(desc, reg)
			found := false
			for _, d := range diags {
				if d.Stage == tc.stage && d.Severity == plugin.DiagnosticError && strings.Contains(d.Reason, tc.reason) {
					if len(d.Suggestions) == 0 {
						t.Fatalf("diagnostic %+v has no suggestion", d)
					}
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing diagnostic stage=%q reason=%q in %+v", tc.stage, tc.reason, diags)
			}
			if !plugin.HasDiagnosticError(diags) {
				t.Fatalf("HasDiagnosticError=false for %+v", diags)
			}
			if again := plugin.DiagnoseDescriptor(desc, reg); !reflect.DeepEqual(diags, again) {
				t.Fatalf("diagnostics changed across calls:\n%#v\n%#v", diags, again)
			}
		})
	}
}

func TestDiagnoseDescriptorDetailsAndOrdering799(t *testing.T) {
	reg := plugin.NewRegistry()
	diagnoseRegister(t, reg, diagnoseTestDescriptor("zeta", "1.0.0", plugin.SourceNative, plugin.ScopeAccount))
	diagnoseRegister(t, reg, diagnoseTestDescriptor("alpha", "1.0.0", plugin.SourceNative, plugin.ScopeAccount))

	desc := diagnoseTestDescriptor("example", "1.0.0", plugin.SourceNative, plugin.ScopeAccount)
	desc.Manifest.Deps = []string{"missing"}
	desc.Manifest.OptionalDeps = []string{"optional-missing"}
	diags := plugin.DiagnoseDescriptor(desc, reg)
	required := findDiagnostics(diags, plugin.DiagnosticStageDependency)
	if len(required) != 2 {
		t.Fatalf("dependency diagnostics = %+v, want required+optional", required)
	}
	// 依赖按名称排序：missing 在 optional-missing 之前。
	if required[0].Details["dependency"] != "missing" || required[0].Severity != plugin.DiagnosticError {
		t.Fatalf("first dependency diagnostic = %+v", required[0])
	}
	if required[1].Details["dependency"] != "optional-missing" || required[1].Severity != plugin.DiagnosticWarning {
		t.Fatalf("second dependency diagnostic = %+v", required[1])
	}
	available, ok := required[0].Details["available"].([]string)
	if !ok || !reflect.DeepEqual(available, []string{"alpha", "zeta"}) {
		t.Fatalf("available = %#v, want sorted [alpha zeta]", required[0].Details["available"])
	}
	if plugin.HasDiagnosticError([]plugin.Diagnostic{required[1]}) {
		t.Fatal("optional missing dependency must not be an error")
	}
	for _, d := range required {
		if len(d.Suggestions) == 0 {
			t.Fatalf("dependency diagnostic has no suggestion: %+v", d)
		}
	}

	// 多个阶段同时出错时输出顺序稳定。
	bad := &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v1",
			Name:       "bad/name",
			Version:    "1.0.0",
			Scope:      "bad",
			Source:     "nope",
			Isolation:  plugin.IsolationInProc,
			Deps:       []string{"storage@"},
			Capabilities: []plugin.Capability{
				"teleport",
			},
		},
		ConfigSchema: []plugin.ConfigField{
			{Key: "same", Type: plugin.ConfigTypeString},
			{Key: "same", Type: plugin.ConfigTypeString},
		},
	}
	diags = plugin.DiagnoseDescriptor(bad, reg)
	wantStages := []string{
		plugin.DiagnosticStageIdentifier,
		plugin.DiagnosticStageAPIVersion,
		plugin.DiagnosticStageScope,
		plugin.DiagnosticStageSource,
		plugin.DiagnosticStageDependency,
		plugin.DiagnosticStageCapability,
		plugin.DiagnosticStageConfigSchema,
		plugin.DiagnosticStageCapabilityEnforcement,
	}
	var gotStages []string
	for _, d := range diags {
		gotStages = append(gotStages, d.Stage)
	}
	if !reflect.DeepEqual(gotStages, wantStages) {
		t.Fatalf("diagnostic stage order = %v, want %v", gotStages, wantStages)
	}
	if again := plugin.DiagnoseDescriptor(bad, reg); !reflect.DeepEqual(diags, again) {
		t.Fatal("multi-stage diagnostics are not deterministic")
	}
	if nilDiags := plugin.DiagnoseDescriptor(nil, reg); len(nilDiags) != 1 || nilDiags[0].Severity != plugin.DiagnosticError ||
		!strings.Contains(nilDiags[0].Reason, "descriptor is nil") {
		t.Fatalf("nil descriptor diagnostics = %+v", nilDiags)
	}
}

func TestDiagnoseConfigValidationRedactionAndHook799(t *testing.T) {
	schema := []plugin.ConfigField{
		{Key: "mode", Type: plugin.ConfigTypeString, Required: true, Enum: []string{"fast", "safe"}},
		{Key: "retries", Type: plugin.ConfigTypeInt, Default: 3, Min: plugin.Number(1), Max: plugin.Number(5)},
		{Key: "api_token", Type: plugin.ConfigTypeSecret, Secret: true, Pattern: `^tok-`},
	}
	desc := diagnoseTestDescriptor("example", "1.0.0", plugin.SourceNative, plugin.ScopeAccount)
	desc.ConfigSchema = schema

	if diags := plugin.DiagnoseConfig(desc, map[string]any{"mode": "fast", "api_token": "tok-123"}); len(diags) != 0 {
		t.Fatalf("valid config diagnostics = %+v, want none", diags)
	}
	if diags := plugin.DiagnoseConfig(desc, nil); len(diags) != 1 ||
		diags[0].Stage != plugin.DiagnosticStageConfig ||
		!strings.Contains(diags[0].Reason, `required config key "mode" is missing`) ||
		len(diags[0].Suggestions) == 0 {
		t.Fatalf("missing required config diagnostics = %+v", diags)
	}
	if diags := plugin.DiagnoseConfig(desc, map[string]any{"mode": "fast", "unknown": 1}); len(diags) != 1 ||
		diags[0].Stage != plugin.DiagnosticStageConfig ||
		!strings.Contains(diags[0].Reason, "unknown config key") {
		t.Fatalf("unknown config key diagnostics = %+v", diags)
	}

	const secretValue = "plain-secret-value-799"
	diags := plugin.DiagnoseConfig(desc, map[string]any{"mode": "fast", "api_token": secretValue})
	if len(diags) != 1 || diags[0].Severity != plugin.DiagnosticError ||
		diags[0].Stage != plugin.DiagnosticStageConfig ||
		!strings.Contains(diags[0].Reason, "[REDACTED]") {
		t.Fatalf("secret pattern diagnostics = %+v", diags)
	}
	data, err := jsonx.Marshal(diags)
	if err != nil {
		t.Fatalf("marshal diagnostics: %v", err)
	}
	if strings.Contains(string(data), secretValue) || strings.Contains(diags[0].Reason, secretValue) {
		t.Fatalf("secret value leaked in diagnostics: %s", data)
	}

	const hookSecret = "tok-s3cr3t-value-799"
	hookDesc := *desc
	hookDesc.ValidateConfig = func(map[string]any) error {
		return errors.New("semantic failure for secret " + hookSecret)
	}
	diags = plugin.DiagnoseConfig(&hookDesc, map[string]any{"mode": "fast", "api_token": hookSecret})
	if len(diags) != 1 || !strings.Contains(diags[0].Reason, "semantic failure") ||
		!strings.Contains(diags[0].Reason, "[REDACTED]") || strings.Contains(diags[0].Reason, hookSecret) {
		t.Fatalf("ValidateConfig hook diagnostics = %+v", diags)
	}

	badSchemaDesc := diagnoseTestDescriptor("example", "1.0.0", plugin.SourceNative, plugin.ScopeAccount)
	badSchemaDesc.ConfigSchema = []plugin.ConfigField{
		{Key: "same", Type: plugin.ConfigTypeString},
		{Key: "same", Type: plugin.ConfigTypeString},
	}
	if diags := plugin.DiagnoseConfig(badSchemaDesc, map[string]any{}); len(diags) != 1 ||
		diags[0].Stage != plugin.DiagnosticStageConfigSchema {
		t.Fatalf("invalid schema DiagnoseConfig = %+v", diags)
	}
	if diags := plugin.DiagnoseConfig(nil, map[string]any{}); len(diags) != 1 ||
		diags[0].Severity != plugin.DiagnosticError || !strings.Contains(diags[0].Reason, "descriptor is nil") {
		t.Fatalf("nil descriptor DiagnoseConfig = %+v", diags)
	}
}
