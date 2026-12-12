package plugin

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Registry 保存插件工厂与 Manifest。
type Registry struct {
	mu        sync.RWMutex
	factories map[string]Factory
	manifests map[string]Manifest
	deps      map[string]manifestDeps
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]Factory),
		manifests: make(map[string]Manifest),
		deps:      make(map[string]manifestDeps),
	}
}

// Register 注册一个工厂；会调用一次工厂校验 Manifest（工厂必须无副作用）。
//
// 注册阶段会快速失败：Manifest 组合非法、依赖声明语法错误（含版本约束）、
// ConfigSchema 定义非法都会直接返回错误。
func (r *Registry) Register(f Factory) error {
	if f == nil {
		return errors.New("plugin: nil factory")
	}
	d := f()
	if d == nil {
		return errors.New("plugin: factory returned nil descriptor")
	}
	if err := d.Manifest.Validate(); err != nil {
		return err
	}
	required, optional, err := d.Manifest.Dependencies()
	if err != nil {
		return err
	}
	if err := validateConfigSchema(d.ConfigSchema); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[d.Manifest.Name]; exists {
		return fmt.Errorf("plugin: duplicate %q", d.Manifest.Name)
	}
	r.factories[d.Manifest.Name] = f
	r.manifests[d.Manifest.Name] = d.Manifest
	r.deps[d.Manifest.Name] = manifestDeps{required: required, optional: optional}
	return nil
}

// Manifest 返回已注册插件的 Manifest。
func (r *Registry) Manifest(name string) (Manifest, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.manifests[name]
	return m, ok
}

// Dependencies 返回已注册插件解析后的依赖声明。
func (r *Registry) Dependencies(name string) (required, optional []Dependency, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	deps, exists := r.deps[name]
	if !exists {
		return nil, nil, false
	}
	return append([]Dependency(nil), deps.required...), append([]Dependency(nil), deps.optional...), true
}

func (r *Registry) dependencies(name string) manifestDeps {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.deps[name]
}

// Names 返回排序后的插件名。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.factories))
	for name := range r.factories {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (r *Registry) factory(name string) (Factory, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.factories[name]
	return f, ok
}

func scopeAllows(dependent, dependency Scope) bool {
	switch dependent {
	case ScopeAccount:
		return dependency == ScopeAccount || dependency == ScopeNode || dependency == ScopeCluster
	case ScopeNode:
		return dependency == ScopeNode || dependency == ScopeCluster
	case ScopeCluster:
		return dependency == ScopeCluster
	default:
		return false
	}
}

// validateDeps 校验全部依赖：必选依赖必须存在且版本满足；可选依赖存在时才校验。
func (r *Registry) validateDeps() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name, m := range r.manifests {
		deps := r.deps[name]
		for _, dep := range deps.required {
			dm, ok := r.manifests[dep.Name]
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep.Name)
			}
			if !scopeAllows(m.Scope, dm.Scope) {
				return fmt.Errorf("plugin %s (%s) cannot depend on %s (%s)", name, m.Scope, dep.Name, dm.Scope)
			}
			if err := dep.SatisfiedBy(dm.Version); err != nil {
				return fmt.Errorf("plugin %s: dependency %q: %w", name, dep, err)
			}
		}
		for _, dep := range deps.optional {
			dm, ok := r.manifests[dep.Name]
			if !ok {
				// 可选依赖可以完全不存在（可能由更宽 scope 的 Resolver 提供）。
				continue
			}
			if !scopeAllows(m.Scope, dm.Scope) {
				return fmt.Errorf("plugin %s (%s) cannot optionally depend on %s (%s)", name, m.Scope, dep.Name, dm.Scope)
			}
			if err := dep.SatisfiedBy(dm.Version); err != nil {
				return fmt.Errorf("plugin %s: optional dependency %q: %w", name, dep, err)
			}
		}
	}
	return nil
}
