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
	Deps        []string   `json:"deps,omitempty"`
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
	return nil
}

// Descriptor 是插件工厂产出的描述符。
//
// 生命周期：Setup(Prepare) → Activate → Deactivate → Teardown。
// Setup 可在 standby 执行（只构造，不连接、不起定时器、不发消息）；
// Activate 只在拿到租约/成为 leader 后执行。
type Descriptor struct {
	Manifest   Manifest
	Setup      func(*Context) (any, error)
	Activate   func(*Context) error
	Deactivate func(*Context) error
	Teardown   func(*Context) error
}

// Factory 每次实例化返回一个全新的 Descriptor；不得捕获共享可变状态。
type Factory func() *Descriptor
