package plugin

import "sync"

// Resolver 按作用域解析更宽作用域的服务实例。
//
// 依赖方向只能是 Account → Node → Cluster；Host 只解析同 scope 的本地实例，
// 更宽 scope 由 Resolver 链提供。Resolver 返回 false 表示尚未启动或不存在。
type Resolver interface {
	Resolve(scope Scope, name string) (any, bool)
}

// ResolverFunc 把函数适配为 Resolver。
type ResolverFunc func(scope Scope, name string) (any, bool)

// Resolve 实现 Resolver。
func (f ResolverFunc) Resolve(scope Scope, name string) (any, bool) { return f(scope, name) }

// Resolvers 按顺序尝试多个 Resolver（通常 Cluster → Node）。
type Resolvers []Resolver

// Resolve 实现 Resolver。
func (r Resolvers) Resolve(scope Scope, name string) (any, bool) {
	for _, resolver := range r {
		if resolver == nil {
			continue
		}
		if inst, ok := resolver.Resolve(scope, name); ok {
			return inst, true
		}
	}
	return nil, false
}

// ResolveGeneration 实现 GenerationResolver。
func (r Resolvers) ResolveGeneration(scope Scope, name string) (ServiceInstance, bool) {
	for _, resolver := range r {
		if resolver == nil {
			continue
		}
		if inst, ok := resolveGeneration(resolver, scope, name); ok {
			return inst, true
		}
	}
	return ServiceInstance{}, false
}

// Resolve 让 Host 可以作为同 scope 的 Resolver：只暴露已启动的实例。
func (h *Host) Resolve(scope Scope, name string) (any, bool) {
	if h == nil || scope != h.cfg.Scope {
		return nil, false
	}
	return h.Get(name)
}

// DynamicResolver 允许在 leader 变更时替换底层 Resolver。
type DynamicResolver struct {
	mu sync.RWMutex
	r  Resolver
}

// Set 替换底层 Resolver；nil 表示当前没有可解析的实例。
func (d *DynamicResolver) Set(r Resolver) {
	d.mu.Lock()
	d.r = r
	d.mu.Unlock()
}

// Resolve 实现 Resolver。
func (d *DynamicResolver) Resolve(scope Scope, name string) (any, bool) {
	d.mu.RLock()
	r := d.r
	d.mu.RUnlock()
	if r == nil {
		return nil, false
	}
	return r.Resolve(scope, name)
}

// ResolveGeneration 实现 GenerationResolver。
func (d *DynamicResolver) ResolveGeneration(scope Scope, name string) (ServiceInstance, bool) {
	d.mu.RLock()
	r := d.r
	d.mu.RUnlock()
	if r == nil {
		return ServiceInstance{}, false
	}
	return resolveGeneration(r, scope, name)
}
