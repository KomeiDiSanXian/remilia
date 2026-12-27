package plugin

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// RequireService 从 Context.Services 的 Setup 时快照中读取一个必选、类型已知的服务。
//
// 它只读取快照：同 scope 依赖插件在运行期 reload/disable/enable 后，
// 旧引用不会自动更新；需要跟随依赖代次刷新时请使用 WatchDependency。
// 缺失、类型不匹配、nil（含 typed nil）以及 nil Context 都会返回可操作的错误，
// 错误中列出插件名、服务键、期望类型与当前可用键。
func (ctx *Context) RequireService[T any](name string) (T, error) {
	var zero T
	if ctx == nil {
		return zero, fmt.Errorf("plugin: RequireService(%q): context is nil (want %s)", name, typedServiceName[T]())
	}
	available := availableServiceKeys(ctx)
	prefix := contextPluginPrefix(ctx)
	raw, ok := ctx.Services[name]
	if !ok {
		return zero, fmt.Errorf("%srequired service %q is not available (want %s; available: %s)",
			prefix, name, typedServiceName[T](), available)
	}
	if raw == nil {
		return zero, fmt.Errorf("%sservice %q is nil (want %s; available: %s)",
			prefix, name, typedServiceName[T](), available)
	}
	value, ok := raw.(T)
	if !ok {
		return zero, fmt.Errorf("%sservice %q: want %s, got %T (available: %s)",
			prefix, name, typedServiceName[T](), raw, available)
	}
	if isNilServiceValue(value) {
		return zero, fmt.Errorf("%sservice %q is nil (want %s; available: %s)",
			prefix, name, typedServiceName[T](), available)
	}
	return value, nil
}

// RequireService 是 (*Context).RequireService 的兼容包装；新代码优先使用方法形式。
func RequireService[T any](ctx *Context, name string) (T, error) {
	return ctx.RequireService[T](name)
}

// OptionalService 与 RequireService 读取同一个 Setup 时快照，但用于可选服务：
// 服务缺失、类型不匹配、nil（含 typed nil）或 nil Context 时返回 (zero, false)，
// 不会 panic 也不会产生错误。需要区分“缺失”与“类型不匹配”时使用 RequireService。
func (ctx *Context) OptionalService[T any](name string) (T, bool) {
	var zero T
	if ctx == nil || name == "" {
		return zero, false
	}
	raw, ok := ctx.Services[name]
	if !ok || raw == nil {
		return zero, false
	}
	value, ok := raw.(T)
	if !ok || isNilServiceValue(value) {
		return zero, false
	}
	return value, true
}

// OptionalService 是 (*Context).OptionalService 的兼容包装；新代码优先使用方法形式。
func OptionalService[T any](ctx *Context, name string) (T, bool) {
	return ctx.OptionalService[T](name)
}

// DependencyHandle 是声明依赖的实时视图。它不是 Setup 时快照：
// Current 每次调用都会通过 Context.ResolveDep 解析当前 generation/实例；
// Stale 直接对应 Context.DepStale，用于判断 Setup 时注入的快照是否已过期。
//
// 类型名使用 DependencyHandle 而不是 Dependency[T]，因为 plugin.Dependency
// 已是 Manifest 依赖约束的公共类型别名；两者含义不同，刻意保留区分。
type DependencyHandle[T any] struct {
	ctx  *Context
	name string
}

// WatchDependency 为 Manifest.Deps 或 Manifest.OptionalDeps 中声明的依赖创建
// 类型化的实时句柄。未声明的依赖名会立即返回错误并列出当前已声明依赖；
// 必选与可选依赖均可创建句柄。
func (ctx *Context) WatchDependency[T any](name string) (*DependencyHandle[T], error) {
	if ctx == nil {
		return nil, fmt.Errorf("plugin: WatchDependency(%q): context is nil", name)
	}
	prefix := contextPluginPrefix(ctx)
	if name == "" {
		return nil, fmt.Errorf("%sWatchDependency: dependency name is required (declared: %s)",
			prefix, declaredDependencyNames(ctx))
	}
	if !ctx.declaredDeps[name] {
		return nil, fmt.Errorf("%sWatchDependency(%q): dependency is not declared in Manifest.Deps or Manifest.OptionalDeps (declared: %s)",
			prefix, name, declaredDependencyNames(ctx))
	}
	return &DependencyHandle[T]{ctx: ctx, name: name}, nil
}

// WatchDependency 是 (*Context).WatchDependency 的兼容包装；新代码优先使用方法形式。
func WatchDependency[T any](ctx *Context, name string) (*DependencyHandle[T], error) {
	return ctx.WatchDependency[T](name)
}

// Name 返回该句柄监视的依赖名。
func (d *DependencyHandle[T]) Name() string {
	if d == nil {
		return ""
	}
	return d.name
}

// Current 返回依赖当前可用实例的带类型视图。依赖当前不存在、被停用或类型
// 不匹配时返回 (zero, false)；每次调用都会重新解析，失败不会缓存。
func (d *DependencyHandle[T]) Current() (T, bool) {
	var zero T
	if d == nil || d.ctx == nil {
		return zero, false
	}
	inst, ok := d.ctx.ResolveDep(d.name)
	if !ok {
		return zero, false
	}
	return inst.As[T]()
}

// MustCurrent 与 Current 语义相同，但显式返回依赖不可用、nil 或类型不匹配的错误。
func (d *DependencyHandle[T]) MustCurrent() (T, error) {
	var zero T
	if d == nil || d.ctx == nil {
		return zero, fmt.Errorf("plugin: dependency handle is nil (want %s)", typedServiceName[T]())
	}
	prefix := contextPluginPrefix(d.ctx)
	inst, ok := d.ctx.ResolveDep(d.name)
	if !ok {
		return zero, fmt.Errorf("%sdependency %q is not available (want %s)",
			prefix, d.name, typedServiceName[T]())
	}
	value, ok := inst.Value.(T)
	if !ok {
		return zero, fmt.Errorf("%sdependency %q: want %s, got %T",
			prefix, d.name, typedServiceName[T](), inst.Value)
	}
	if isNilServiceValue(value) {
		return zero, fmt.Errorf("%sdependency %q is nil (want %s)",
			prefix, d.name, typedServiceName[T]())
	}
	return value, nil
}

// Stale 报告 Setup 时注入的依赖快照是否已经落后于当前 generation/实例。
// 返回值与 Context.DepStale 完全一致；即使 Current 已经解析到新实例，
// Stale 仍会保持 true，因为快照本身没有被替换。
func (d *DependencyHandle[T]) Stale() (stale, known bool) {
	if d == nil || d.ctx == nil {
		return false, false
	}
	return d.ctx.DepStale(d.name)
}

func contextPluginPrefix(ctx *Context) string {
	if ctx != nil && ctx.PluginName != "" {
		return fmt.Sprintf("plugin %q: ", ctx.PluginName)
	}
	return "plugin: "
}

func typedServiceName[T any]() string {
	t := reflect.TypeFor[T]()
	if t == nil {
		return "any"
	}
	if t.Kind() == reflect.Interface && t.NumMethod() == 0 {
		return "any"
	}
	return t.String()
}

func availableServiceKeys(ctx *Context) string {
	if ctx == nil || len(ctx.Services) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(ctx.Services))
	for key := range ctx.Services {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func declaredDependencyNames(ctx *Context) string {
	if ctx == nil || len(ctx.declaredDeps) == 0 {
		return "none"
	}
	names := make([]string, 0, len(ctx.declaredDeps))
	for name := range ctx.declaredDeps {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func isNilServiceValue(value any) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
