package plugin

import (
	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
)

// 兼容别名：Manifest/Registry/ConfigSchema/trust 的轻量核心已拆分到
// plugin/core（#627），原有 plugin 包继续暴露同一公共 API。
type (
	Scope           = core.Scope
	SourceKind      = core.SourceKind
	Isolation       = core.Isolation
	Manifest        = core.Manifest
	Capability      = core.Capability
	ConfigCondition = core.ConfigCondition
	ConfigField     = core.ConfigField
	Version         = core.Version
	Constraint      = core.Constraint
	Dependency      = core.Dependency
)

const (
	// APIVersion 是当前 v2 插件 API 版本（#652，与 core.APIVersion 一致）。
	APIVersion = core.APIVersion

	ScopeAccount = core.ScopeAccount
	ScopeNode    = core.ScopeNode
	ScopeCluster = core.ScopeCluster

	SourceBuiltin = core.SourceBuiltin
	SourceNative  = core.SourceNative
	SourceWASM    = core.SourceWASM
	SourceProcess = core.SourceProcess

	IsolationInProc  = core.IsolationInProc
	IsolationSandbox = core.IsolationSandbox
	IsolationProcess = core.IsolationProcess

	CapabilityState     = core.CapabilityState
	CapabilityConfig    = core.CapabilityConfig
	CapabilityScheduler = core.CapabilityScheduler
	CapabilityAudit     = core.CapabilityAudit
	CapabilityHTTP      = core.CapabilityHTTP
	CapabilityMedia     = core.CapabilityMedia
	CapabilityI18N      = core.CapabilityI18N

	ConfigTypeString     = core.ConfigTypeString
	ConfigTypeInt        = core.ConfigTypeInt
	ConfigTypeFloat      = core.ConfigTypeFloat
	ConfigTypeBool       = core.ConfigTypeBool
	ConfigTypeDuration   = core.ConfigTypeDuration
	ConfigTypeStringList = core.ConfigTypeStringList
	ConfigTypeSecret     = core.ConfigTypeSecret
	ConfigTypeFilePath   = core.ConfigTypeFilePath
	ConfigTypeAny        = core.ConfigTypeAny

	MaxPluginNameLength = core.MaxPluginNameLength
)

//pluginlint:allow: ErrProcessNotImplemented is a compatibility alias for the immutable sentinel error defined in plugin/core.
var ErrProcessNotImplemented = core.ErrProcessNotImplemented

//pluginlint:allow: ErrInvalidCapability is a compatibility alias for the immutable sentinel error defined in plugin/core.
var ErrInvalidCapability = core.ErrInvalidCapability

//pluginlint:allow: ErrStateSchemaMigrationUnsupported is a compatibility alias for the immutable sentinel error defined in plugin/core.
var ErrStateSchemaMigrationUnsupported = core.ErrStateSchemaMigrationUnsupported

// Number 返回 float64 指针，用于 ConfigField 的 Min/Max 边界。
func Number(v float64) *float64 { return new(v) }

// AllCapabilities 返回全部已定义能力的稳定顺序副本。
func AllCapabilities() []Capability { return core.AllCapabilities() }

// ParseCapability 解析单个能力名。
func ParseCapability(raw string) (Capability, error) { return core.ParseCapability(raw) }

// ParseCapabilities 解析能力列表并拒绝未知/重复。
func ParseCapabilities(values []string) ([]Capability, error) {
	return core.ParseCapabilities(values)
}

// ValidateConfig 按 ConfigSchema 校验并规范化配置。
func ValidateConfig(schema []ConfigField, raw map[string]any) (map[string]any, error) {
	return core.ValidateConfig(schema, raw)
}

// ValidateConfigSchema 校验 schema 定义本身。
func ValidateConfigSchema(schema []ConfigField) error { return core.ValidateConfigSchema(schema) }

// ParseVersion 解析 semver 风格版本。
func ParseVersion(s string) (Version, error) { return core.ParseVersion(s) }

// ParseDependency 解析 "name[@constraint]" 依赖声明。
func ParseDependency(spec string) (Dependency, error) { return core.ParseDependency(spec) }

// ValidateIdentifier 校验公共插件标识。
func ValidateIdentifier(name string) error { return core.ValidateIdentifier(name) }

// ValidatePluginName 校验插件名（含保留名）。
func ValidatePluginName(name string) error { return core.ValidatePluginName(name) }

// 内部兼容包装：保持 plugin 包内 Host/Registry 的既有调用点不变。
func validateConfig(schema []ConfigField, raw map[string]any, reserved map[string]bool) (map[string]any, error) {
	return core.ValidateConfigWithReserved(schema, raw, reserved)
}

func validateConfigSchema(schema []ConfigField) error {
	return core.ValidateConfigSchema(schema)
}

// manifestDeps 是 Registry 缓存的 Manifest 依赖声明解析结果。
type manifestDeps struct {
	required []Dependency
	optional []Dependency
}

func (d manifestDeps) all() []Dependency {
	out := make([]Dependency, 0, len(d.required)+len(d.optional))
	out = append(out, d.required...)
	out = append(out, d.optional...)
	return out
}
