package plugin

import (
	"fmt"
	"sort"
	"strings"
)

// Diagnostic 严重级别。
const (
	DiagnosticError   = "error"
	DiagnosticWarning = "warning"
	DiagnosticInfo    = "info"
)

// Diagnostic 阶段名（稳定、可排序输出）。
const (
	DiagnosticStageManifest              = "manifest"
	DiagnosticStageIdentifier            = "identifier"
	DiagnosticStageAPIVersion            = "api_version"
	DiagnosticStageScope                 = "scope"
	DiagnosticStageSource                = "source"
	DiagnosticStageIsolation             = "isolation"
	DiagnosticStageDependency            = "dependency"
	DiagnosticStageCapability            = "capability"
	DiagnosticStageConfigSchema          = "config_schema"
	DiagnosticStageConfig                = "config"
	DiagnosticStageCapabilityEnforcement = "capability_enforcement"
)

// Diagnostic 是面向插件作者的结构化诊断结果：说明哪个插件、在哪个阶段、
// 出了什么问题、相关细节以及如何修复。JSON 字段稳定，便于 CLI --json 输出。
type Diagnostic struct {
	Plugin      string         `json:"plugin,omitempty"`
	Stage       string         `json:"stage"`
	Severity    string         `json:"severity"`
	Reason      string         `json:"reason"`
	Details     map[string]any `json:"details,omitempty"`
	Suggestions []string       `json:"suggestions,omitempty"`
}

// IsError 报告该诊断是否为阻断性错误。
func (d Diagnostic) IsError() bool { return d.Severity == DiagnosticError }

// HasError 报告诊断列表中是否包含阻断性错误。
func HasDiagnosticError(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.IsError() {
			return true
		}
	}
	return false
}

func diagnostic(pluginName, stage, severity, reason string, details map[string]any, suggestions ...string) Diagnostic {
	return Diagnostic{
		Plugin:      pluginName,
		Stage:       stage,
		Severity:    severity,
		Reason:      reason,
		Details:     details,
		Suggestions: suggestions,
	}
}

// DiagnoseDescriptor 对插件 Descriptor 做离线诊断：Manifest（标识/API 版本/
// scope/source/isolation/依赖/能力）、ConfigSchema 以及与 Registry 中已注册
// 插件的依赖可用性/scope/版本匹配。输出顺序稳定；dependency 相关诊断按依赖名
// 排序。诊断从不包含配置值，适用于交付前检查与测试。
//
// 始终附带一条 capability_enforcement 诊断：Native/Builtin 是进程内可信代码，
// Manifest.Capabilities 仅作元数据；只有 WASM 沙箱强制执行默认拒绝的能力约束。
func DiagnoseDescriptor(desc *Descriptor, registry *Registry) []Diagnostic {
	var diags []Diagnostic
	if desc == nil {
		return append(diags, diagnostic("", DiagnosticStageManifest, DiagnosticError, "descriptor is nil", nil,
			"Provide a non-nil plugin.Descriptor"))
	}
	m := desc.Manifest
	name := m.Name
	add := func(stage, severity, reason string, details map[string]any, suggestions ...string) {
		diags = append(diags, diagnostic(name, stage, severity, reason, details, suggestions...))
	}

	if strings.TrimSpace(m.Name) == "" {
		add(DiagnosticStageIdentifier, DiagnosticError, "plugin name is required",
			map[string]any{"field": "name"}, "Set Manifest.Name to a valid plugin identifier")
	} else if err := ValidatePluginName(m.Name); err != nil {
		add(DiagnosticStageIdentifier, DiagnosticError, err.Error(),
			map[string]any{"field": "name", "value": m.Name},
			"Use 1-100 ASCII chars starting with a letter/digit and containing only letters, digits, _ . -; avoid .. and reserved names")
	}
	if strings.TrimSpace(m.APIVersion) == "" {
		add(DiagnosticStageAPIVersion, DiagnosticError, "api_version is required",
			map[string]any{"expected": APIVersion, "actual": m.APIVersion},
			fmt.Sprintf("Set Manifest.APIVersion to %q", APIVersion))
	} else if m.APIVersion != APIVersion {
		add(DiagnosticStageAPIVersion, DiagnosticError,
			fmt.Sprintf("unsupported api_version %q (want %q)", m.APIVersion, APIVersion),
			map[string]any{"expected": APIVersion, "actual": m.APIVersion},
			fmt.Sprintf("Set Manifest.APIVersion to %q", APIVersion))
	}
	switch m.Scope {
	case ScopeAccount, ScopeNode, ScopeCluster:
	default:
		add(DiagnosticStageScope, DiagnosticError, fmt.Sprintf("invalid scope %q", m.Scope),
			map[string]any{"actual": string(m.Scope), "allowed": []string{string(ScopeAccount), string(ScopeNode), string(ScopeCluster)}},
			"Use plugin.ScopeAccount, plugin.ScopeNode or plugin.ScopeCluster")
	}
	switch m.Source {
	case SourceBuiltin, SourceNative:
		if m.Isolation != IsolationInProc {
			add(DiagnosticStageIsolation, DiagnosticError,
				fmt.Sprintf("%s must use inproc isolation", m.Source),
				map[string]any{"source": string(m.Source), "isolation": string(m.Isolation), "expected": string(IsolationInProc)},
				fmt.Sprintf("Use plugin.IsolationInProc for %s plugins", m.Source))
		}
	case SourceWASM:
		if m.Isolation != IsolationSandbox {
			add(DiagnosticStageIsolation, DiagnosticError,
				"wasm must use sandbox isolation",
				map[string]any{"source": string(m.Source), "isolation": string(m.Isolation), "expected": string(IsolationSandbox)},
				"Use plugin.IsolationSandbox for wasm plugins")
		}
	case "process":
		add(DiagnosticStageSource, DiagnosticError, "process runtime not implemented (use wasm)",
			map[string]any{"source": string(m.Source)},
			"Use wasm sandbox for external runtime plugins or native for compile-time Go plugins")
	default:
		add(DiagnosticStageSource, DiagnosticError, fmt.Sprintf("invalid source %q", m.Source),
			map[string]any{"actual": string(m.Source), "allowed": []string{string(SourceBuiltin), string(SourceNative), string(SourceWASM)}},
			"Use plugin.SourceBuiltin, plugin.SourceNative or plugin.SourceWASM")
	}

	// 其余 Manifest 规则（state namespace、state schema version 等）交给
	// Manifest.Validate；只有在前面尚未定位到字段级问题时补充通用 manifest 诊断。
	if len(diags) == 0 {
		if err := m.Validate(); err != nil {
			add(DiagnosticStageManifest, DiagnosticError, err.Error(), nil,
				"Fix Manifest metadata according to docs/v2/plugin-api.md")
		}
	}

	required, optional, depErr := m.Dependencies()
	if depErr != nil {
		add(DiagnosticStageDependency, DiagnosticError, depErr.Error(),
			map[string]any{"declared": stringList(m.Deps, m.OptionalDeps)},
			"Use dependency syntax \"name\" or \"name@constraint\" (e.g. storage@^1.2.0)")
	} else if registry != nil {
		available := registry.Names()
		checkDeps := func(deps []Dependency, requiredDep bool) {
			sorted := append([]Dependency(nil), deps...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
			for _, dep := range sorted {
				dm, ok := registry.Manifest(dep.Name)
				if !ok {
					details := map[string]any{
						"dependency": dep.Name,
						"required":   requiredDep,
						"constraint": dep.String(),
						"available":  available,
					}
					if requiredDep {
						add(DiagnosticStageDependency, DiagnosticError,
							fmt.Sprintf("missing required dependency %q", dep.Name), details,
							fmt.Sprintf("Register or install dependency %q before this plugin, or remove it from Manifest.Deps", dep.Name))
					} else {
						add(DiagnosticStageDependency, DiagnosticWarning,
							fmt.Sprintf("optional dependency %q is not registered in this scope", dep.Name), details,
							fmt.Sprintf("Declare or register %q if it should be injected in this distribution", dep.Name))
					}
					continue
				}
				if !scopeAllows(m.Scope, dm.Scope) {
					add(DiagnosticStageDependency, DiagnosticError,
						fmt.Sprintf("plugin %s (%s) cannot depend on %s (%s)", m.Name, m.Scope, dep.Name, dm.Scope),
						map[string]any{"dependency": dep.Name, "required": requiredDep, "plugin_scope": string(m.Scope), "dependency_scope": string(dm.Scope)},
						"Change the plugin or dependency scope so it follows Account -> Node -> Cluster")
					continue
				}
				if err := dep.SatisfiedBy(dm.Version); err != nil {
					add(DiagnosticStageDependency, DiagnosticError, err.Error(),
						map[string]any{
							"dependency":        dep.Name,
							"required":          requiredDep,
							"constraint":        dep.String(),
							"available_version": dm.Version,
						},
						fmt.Sprintf("Install a version of %q matching %s or update Manifest.Deps/OptionalDeps", dep.Name, dep.String()))
				}
			}
		}
		checkDeps(required, true)
		checkDeps(optional, false)
	}

	caps := make([]string, 0, len(m.Capabilities))
	for _, capability := range m.Capabilities {
		caps = append(caps, string(capability))
	}
	if len(caps) > 0 {
		if _, err := ParseCapabilities(caps); err != nil {
			add(DiagnosticStageCapability, DiagnosticError, err.Error(),
				map[string]any{"declared": caps, "available": capabilityStrings()},
				"Use only unique capabilities returned by plugin.AllCapabilities()")
		}
	}

	if err := ValidateConfigSchema(desc.ConfigSchema); err != nil {
		add(DiagnosticStageConfigSchema, DiagnosticError, err.Error(),
			map[string]any{"fields": len(desc.ConfigSchema)},
			"Fix ConfigSchema keys/types/defaults/constraints; see plugin.ValidateConfigSchema")
	}

	enforced := m.Source == SourceWASM && m.Isolation == IsolationSandbox
	if enforced {
		add(DiagnosticStageCapabilityEnforcement, DiagnosticInfo,
			"manifest capabilities are enforced by the WASM sandbox (default deny)",
			map[string]any{"source": string(m.Source), "isolation": string(m.Isolation), "enforced": true},
			"Declare only capabilities the plugin actually needs; undeclared host calls are denied")
	} else {
		add(DiagnosticStageCapabilityEnforcement, DiagnosticWarning,
			"capabilities are enforced only for WASM sandbox plugins; native/builtin plugins are trusted in-process code",
			map[string]any{"source": string(m.Source), "isolation": string(m.Isolation), "enforced": false},
			"Treat Manifest.Capabilities as declaration metadata for native/builtin plugins; use WASM sandbox for capability isolation or enforce permissions in plugin code")
	}
	return diags
}

// DiagnoseConfig 校验 desc.ConfigSchema 与 raw 配置（plugins.<name> 的扁平 map），
// 并运行可选 Descriptor.ValidateConfig 钩子。返回的 reason 已按声明 secret 字段
// 与启发式敏感键脱敏，诊断不携带原始配置值。
func DiagnoseConfig(desc *Descriptor, raw map[string]any) []Diagnostic {
	if desc == nil {
		return []Diagnostic{diagnostic("", DiagnosticStageConfig, DiagnosticError, "descriptor is nil", nil,
			"Provide a non-nil plugin.Descriptor")}
	}
	name := desc.Manifest.Name
	if err := ValidateConfigSchema(desc.ConfigSchema); err != nil {
		return []Diagnostic{diagnostic(name, DiagnosticStageConfigSchema, DiagnosticError, err.Error(),
			map[string]any{"fields": len(desc.ConfigSchema)},
			"Fix ConfigSchema before validating plugin config")}
	}
	redact := func(text string) string {
		for _, secret := range configSecrets(raw, desc.ConfigSchema) {
			if secret != "" {
				text = strings.ReplaceAll(text, secret, "[REDACTED]")
			}
		}
		return text
	}
	validated, err := ValidateConfig(desc.ConfigSchema, raw)
	if err != nil {
		return []Diagnostic{diagnostic(name, DiagnosticStageConfig, DiagnosticError, redact(err.Error()),
			map[string]any{"config_key": "plugins." + name},
			"Fix the reported config key under plugins."+name+" or update ConfigSchema")}
	}
	if desc.ValidateConfig != nil {
		if err := desc.ValidateConfig(validated); err != nil {
			return []Diagnostic{diagnostic(name, DiagnosticStageConfig, DiagnosticError, redact(err.Error()),
				map[string]any{"config_key": "plugins." + name},
				"Fix the semantic validation error reported by the plugin")}
		}
	}
	return nil
}

func capabilityStrings() []string {
	caps := AllCapabilities()
	out := make([]string, len(caps))
	for i, capability := range caps {
		out[i] = string(capability)
	}
	return out
}

func stringList(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		out = append(out, list...)
	}
	return out
}
