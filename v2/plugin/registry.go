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
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]Factory),
		manifests: make(map[string]Manifest),
	}
}

// Register 注册一个工厂；会调用一次工厂校验 Manifest（工厂必须无副作用）。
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
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[d.Manifest.Name]; exists {
		return fmt.Errorf("plugin: duplicate %q", d.Manifest.Name)
	}
	r.factories[d.Manifest.Name] = f
	r.manifests[d.Manifest.Name] = d.Manifest
	return nil
}

// Manifest 返回已注册插件的 Manifest。
func (r *Registry) Manifest(name string) (Manifest, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.manifests[name]
	return m, ok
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

func (r *Registry) validateDeps() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name, m := range r.manifests {
		for _, dep := range m.Deps {
			dm, ok := r.manifests[dep]
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep)
			}
			if !scopeAllows(m.Scope, dm.Scope) {
				return fmt.Errorf("plugin %s (%s) cannot depend on %s (%s)", name, m.Scope, dep, dm.Scope)
			}
		}
	}
	return nil
}
