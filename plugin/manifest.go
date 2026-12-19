// Package plugin 提供 v2 的插件 Manifest、注册表与作用域生命周期。
package plugin

import (
	"errors"
	"fmt"
	"strings"
)

// APIVersion 是当前 v2 插件 API 版本；所有来源（builtin/native/WASM/pkgmgr）
// 的 Manifest 必须精确声明该版本（#652）。
const APIVersion = "v2"

// Scope 是插件实例的作用域。
type Scope string

const (
	ScopeAccount Scope = "account"
	ScopeNode    Scope = "node"
	ScopeCluster Scope = "cluster"
)

// SourceKind 是插件分发/加载方式。
type SourceKind string

const (
	SourceBuiltin SourceKind = "builtin"
	SourceNative  SourceKind = "native"
	// SourceWASM 由 plugin/wasm 沙箱运行时加载（wazero）。
	SourceWASM SourceKind = "wasm"
	// SourceProcess 仅为 v1 兼容保留的取值，v2 尚未实现进程插件加载器；
	// Manifest.Validate 会显式拒绝该来源（#186）。
	SourceProcess SourceKind = "process"
)

// ErrProcessNotImplemented 表示插件声明了尚未实现的 process 运行时。
//
// v2 目前只提供 WASM 沙箱运行时；声明 SourceProcess 的插件会在 Manifest
// 校验阶段被拒绝，而不是静默回退到 Go 工厂。
var ErrProcessNotImplemented = errors.New("process runtime not implemented (use wasm)")

// Isolation 是插件隔离级别。
type Isolation string

const (
	IsolationInProc  Isolation = "inproc"
	IsolationSandbox Isolation = "sandbox"
	IsolationProcess Isolation = "process"
)

// Manifest 是插件的静态声明。
type Manifest struct {
	APIVersion  string     `json:"api_version"`
	Name        string     `json:"name"`
	Version     string     `json:"version"`
	Description string     `json:"description,omitempty"`
	Scope       Scope      `json:"scope"`
	Source      SourceKind `json:"source"`
	Isolation   Isolation  `json:"isolation"`
	// Deps 是必选依赖，支持版本约束，如 "permission"、"permission@>=2.1.0"。
	// 必选依赖缺失、被禁用或版本不满足时 Host 拒绝启动。
	Deps []string `json:"deps,omitempty"`
	// OptionalDeps 是可选依赖，语法与 Deps 相同。
	// 可选依赖缺失或被禁用时不会阻塞 Setup，也不会注入 Context.Services；
	// 存在时与必选依赖一样先于本插件启动并被注入。
	OptionalDeps []string `json:"optional_deps,omitempty"`
	// Capabilities 是宿主显式授予该插件的能力集合（#424）。
	//
	// 默认空列表表示不授予任何能力；未知/重复能力名会让 Manifest.Validate
	// 失败。仅 WASM 沙箱运行时强制校验，builtin/native 插件保持既有行为。
	Capabilities []Capability `json:"capabilities,omitempty"`
	// StateNamespaces 显式声明该插件拥有的 state namespace（#650）。
	//
	// 用于保留既有 builtin 数据布局（如 permission/acl/ai.session），并让
	// Host 的 Context.State 只允许访问已声明 namespace。未声明的 native/builtin
	// 插件自动落在隔离的 plugin/<name>/ 前缀下。核心保留 namespace、其它插件
	// 已声明 namespace 或冲突声明会在 Manifest/Register/pluginlint 阶段拒绝。
	StateNamespaces []string `json:"state_namespaces,omitempty"`
	// RebuildableStateNamespaces 声明可重建缓存 namespace（#650）；备份默认排除，
	// 可通过 --include-cache 显式包含。
	RebuildableStateNamespaces []string `json:"rebuildable_state_namespaces,omitempty"`
	// StateSchemaVersion 是该插件持久化运行时状态的 schema 版本（#649）。
	// 0 表示旧插件/未声明；升级时新版本可写入更高版本，包管理器在状态版本下降
	// （更新降级或回滚到旧二进制）时显式拒绝，避免旧二进制读取/覆盖新格式。
	StateSchemaVersion int `json:"state_schema_version,omitempty"`
}

// Validate 校验 Manifest 的合法组合。
func (m Manifest) Validate() error {
	if m.Name == "" {
		return errors.New("plugin: manifest name is required")
	}
	if err := ValidatePluginName(m.Name); err != nil {
		return fmt.Errorf("plugin: manifest name %q: %w", m.Name, err)
	}
	if strings.TrimSpace(m.APIVersion) == "" {
		return fmt.Errorf("plugin %s: api_version is required (want %q)", m.Name, APIVersion)
	}
	if m.APIVersion != APIVersion {
		return fmt.Errorf("plugin %s: unsupported api_version %q (want %q)", m.Name, m.APIVersion, APIVersion)
	}
	switch m.Scope {
	case ScopeAccount, ScopeNode, ScopeCluster:
	default:
		return fmt.Errorf("plugin: invalid scope %q", m.Scope)
	}
	switch m.Source {
	case SourceBuiltin, SourceNative:
		if m.Isolation != IsolationInProc {
			return fmt.Errorf("plugin %s: %s must use inproc isolation", m.Name, m.Source)
		}
	case SourceWASM:
		if m.Isolation != IsolationSandbox {
			return fmt.Errorf("plugin %s: wasm must use sandbox isolation", m.Name)
		}
	case SourceProcess:
		// #186：v2 只实现 WASM 沙箱运行时。process 来源即使 isolation 合法
		// 也必须拒绝，避免 Manifest 声明与真实运行时不符。
		return fmt.Errorf("plugin %s: %w", m.Name, ErrProcessNotImplemented)
	default:
		return fmt.Errorf("plugin %s: invalid source %q", m.Name, m.Source)
	}
	if _, _, err := parseDependencyList(m.Deps, m.OptionalDeps); err != nil {
		return fmt.Errorf("plugin %s: %w", m.Name, err)
	}
	if err := validateCapabilities(m.Capabilities); err != nil {
		return fmt.Errorf("plugin %s: %w", m.Name, err)
	}
	if err := ValidateStateNamespaceDeclarations(m); err != nil {
		return fmt.Errorf("plugin %s: %w", m.Name, err)
	}
	if m.StateSchemaVersion < 0 {
		return fmt.Errorf("plugin %s: state_schema_version must be >= 0", m.Name)
	}
	return nil
}

// Dependencies 返回解析后的必选与可选依赖声明。
func (m Manifest) Dependencies() (required, optional []Dependency, err error) {
	required, optional, err = parseDependencyList(m.Deps, m.OptionalDeps)
	if err != nil {
		return nil, nil, fmt.Errorf("plugin %s: %w", m.Name, err)
	}
	return required, optional, nil
}

// Descriptor 是插件工厂产出的描述符。
//
// 生命周期：Setup(Prepare) → Activate → Deactivate → Teardown。
// Setup 可在 standby 执行（只构造，不连接、不起定时器、不发消息）；
// Activate 只在拿到租约/成为 leader 后执行。
type Descriptor struct {
	Manifest Manifest
	// ConfigSchema 声明 plugins.<name> 的配置字段。非空时 Host 在 Setup 之前
	// 校验配置：未知键、类型不符、必填缺失都会让插件在激活前失败，缺省值会被填入
	// Context.Config。空表示不校验，Context.Config 原样透传。
	ConfigSchema []ConfigField
	// ValidateConfig 是可选的插件级语义校验钩子（#440）：在 ConfigSchema
	// 通用校验通过后执行，输入是填充缺省值后的配置副本。钩子必须无 IO/无副作用，
	// 供 --check 与 Host Setup 使用；返回带配置路径的错误。
	ValidateConfig func(map[string]any) error
	// MigrateState 可选钩子（#649）：当 Manifest.StateSchemaVersion > 0 且持久化
	// 记录 schema_version 低于目标版本时，在 Context.State 读取前执行迁移。
	// 必须返回带目标 schema_version 的 JSON 对象；失败时 Host 保留原记录并返回
	// ErrStateSchemaIncompatible。未提供钩子时旧版本记录会被显式拒绝。
	MigrateState StateMigrateFunc
	Setup        func(*Context) (any, error)
	Activate     func(*Context) error
	Deactivate   func(*Context) error
	Teardown     func(*Context) error
	// Reload 是可选的原地重载钩子。非 nil 时 ReloadPlugin 调用它而不是
	// Teardown + Setup：
	//   - prev 是当前实例（Setup 或上一次 Reload 的返回值）；
	//   - 返回的实例会替换 Host 中的实例，返回 nil 表示插件不再导出实例；
	//   - 返回 error 时 Host 保留旧实例，插件继续可用；
	//   - matcher、定时任务与事件总线订阅都保留，钩子必须保证重复执行不会重复注册。
	//
	// 状态保留语义见 Host.ReloadPlugin。
	Reload func(prev any, ctx *Context) (any, error)
}

// Factory 每次实例化返回一个全新的 Descriptor；不得捕获共享可变状态。
type Factory func() *Descriptor
