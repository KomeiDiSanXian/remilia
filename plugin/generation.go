package plugin

import (
	"strconv"
	"sync/atomic"
)

// Generation 标识一次 Host incarnation（Prepare 构造的一批实例到 Stop 撤下）。
//
// 语义：
//   - 进程内单调分配，从 1 开始，永不复用；0 表示未知，不参与陈旧比较；
//   - 同一次 Prepare 启动的插件实例共享同一个 Generation；
//   - Activate/Deactivate 不改变 Generation；
//   - Stop 后该 Generation 不再有效；
//   - 只在单进程内可比，跨节点比较无意义。
type Generation uint64

// Valid 报告 generation 是否已知。
func (g Generation) Valid() bool { return g != 0 }

// String 便于日志与指标输出。
func (g Generation) String() string { return strconv.FormatUint(uint64(g), 10) }

// ServiceInstance 是一次带 generation 的跨 scope 解析结果。
type ServiceInstance struct {
	Value      any        `json:"-"`
	Scope      Scope      `json:"scope"`
	Name       string     `json:"name"`
	Generation Generation `json:"generation"`
}

// As 安全地按请求类型提取服务实例值；缺失、类型不匹配或 typed nil 返回 (zero, false)。
func (s ServiceInstance) As[T any]() (T, bool) {
	var zero T
	if s.Value == nil {
		return zero, false
	}
	value, ok := s.Value.(T)
	if !ok || isNilServiceValue(value) {
		return zero, false
	}
	return value, true
}

// GenerationResolver 是 Resolver 的可选扩展：解析时一并返回 generation。
type GenerationResolver interface {
	Resolver
	ResolveGeneration(scope Scope, name string) (ServiceInstance, bool)
}

// GenerationResolverFunc 把函数适配为 GenerationResolver。
type GenerationResolverFunc func(scope Scope, name string) (ServiceInstance, bool)

// Resolve 实现 Resolver。
func (f GenerationResolverFunc) Resolve(scope Scope, name string) (any, bool) {
	inst, ok := f(scope, name)
	if !ok {
		return nil, false
	}
	return inst.Value, true
}

// ResolveGeneration 实现 GenerationResolver。
func (f GenerationResolverFunc) ResolveGeneration(scope Scope, name string) (ServiceInstance, bool) {
	return f(scope, name)
}

//pluginlint:allow: process-local generation allocator is framework state
var generationSeq atomic.Uint64

func nextGeneration() Generation {
	for {
		if g := generationSeq.Add(1); g != 0 {
			return Generation(g)
		}
	}
}

func resolveGeneration(r Resolver, scope Scope, name string) (ServiceInstance, bool) {
	if gr, ok := r.(GenerationResolver); ok {
		return gr.ResolveGeneration(scope, name)
	}
	v, ok := r.Resolve(scope, name)
	if !ok {
		return ServiceInstance{}, false
	}
	return ServiceInstance{Value: v, Scope: scope, Name: name}, true
}
