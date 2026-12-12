// Package plugin 提供 v2 的插件 Manifest、注册表与作用域生命周期。
package plugin

import (
	"errors"
	"fmt"
)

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
	SourceWASM    SourceKind = "wasm"
	SourceProcess SourceKind = "process"
)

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
}

// Validate 校验 Manifest 的合法组合。
func (m Manifest) Validate() error {
	if m.Name == "" {
		return errors.New("plugin: manifest name is required")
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
		if m.Isolation != IsolationProcess {
			return fmt.Errorf("plugin %s: process must use process isolation", m.Name)
		}
	default:
		return fmt.Errorf("plugin %s: invalid source %q", m.Name, m.Source)
	}
	if _, _, err := parseDependencyList(m.Deps, m.OptionalDeps); err != nil {
		return fmt.Errorf("plugin %s: %w", m.Name, err)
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
