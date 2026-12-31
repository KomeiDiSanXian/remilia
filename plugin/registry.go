package plugin

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// Registry 保存插件工厂与 Manifest。
type Registry struct {
	mu         sync.RWMutex
	factories  map[string]Factory
	manifests  map[string]Manifest
	deps       map[string]manifestDeps
	schemas    map[string][]ConfigField
	validators map[string]func(map[string]any) error
	reloadable map[string]bool
	// migrations 保存 #649 注册的插件状态迁移钩子。
	migrations map[string]StateMigrateFunc
	// stateOwners 记录已注册插件声明的 state namespace 归属（#650）。
	stateOwners map[string]string
	// trust 为 nil 时不启用供应链校验（builtin/native 注册不受影响）。
	trust *trust.Policy
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories:   make(map[string]Factory),
		manifests:   make(map[string]Manifest),
		deps:        make(map[string]manifestDeps),
		schemas:     make(map[string][]ConfigField),
		validators:  make(map[string]func(map[string]any) error),
		reloadable:  make(map[string]bool),
		migrations:  make(map[string]StateMigrateFunc),
		stateOwners: make(map[string]string),
	}
}

// SetTrustPolicy 设置插件供应链信任策略（#239）。
//
// policy 为 nil 表示关闭校验。builtin/native 由构建过程信任，注册时始终
// 绕过验签；wasm 在策略存在时必须在 lockfile 中有匹配条目（process 来源
// 在 Manifest 校验阶段即被拒绝）。
func (r *Registry) SetTrustPolicy(policy *trust.Policy) {
	r.mu.Lock()
	r.trust = policy
	r.mu.Unlock()
}

// TrustPolicy 返回当前信任策略；未配置时为 nil。
func (r *Registry) TrustPolicy() *trust.Policy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.trust
}

// Verify 在加载外部插件代码（当前只有 wasm）之前校验 manifest、artifact 与
// lockfile 签名。builtin/native 直接返回 nil。
//
// 这是 #186 的加载门禁：校验失败时调用方不得实例化或执行外部代码。
func (r *Registry) Verify(desc *Descriptor, artifact []byte) error {
	if desc == nil {
		return errors.New("plugin: nil descriptor")
	}
	if err := desc.Manifest.Validate(); err != nil {
		return err
	}
	switch desc.Manifest.Source {
	case SourceBuiltin, SourceNative:
		return nil
	case SourceWASM:
		policy := r.TrustPolicy()
		if policy == nil {
			return fmt.Errorf("plugin %s: %w", desc.Manifest.Name, trust.ErrNoPolicy)
		}
		if err := policy.VerifyDescriptor(trustDescriptor(desc.Manifest), desc.Manifest, artifact); err != nil {
			return fmt.Errorf("plugin %s: %w", desc.Manifest.Name, err)
		}
		return nil
	default:
		return fmt.Errorf("plugin %s: invalid source %q", desc.Manifest.Name, desc.Manifest.Source)
	}
}

// Register 注册一个工厂；会调用一次工厂校验 Manifest（工厂必须无副作用）。
//
// 注册阶段会快速失败：Manifest 组合非法、依赖声明语法错误（含版本约束）、
// ConfigSchema 定义非法都会直接返回错误。配置了信任策略时，wasm
// 还会按 lockfile 校验 manifest 签名；artifact 字节的校验在 Registry.Verify
// 或加载器执行前完成（注册阶段拿不到制品）。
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
	if d.Manifest.Source == SourceWASM {
		if policy := r.TrustPolicy(); policy != nil {
			if err := policy.VerifyDescriptor(trustDescriptor(d.Manifest), d.Manifest, nil); err != nil {
				return fmt.Errorf("plugin %s: %w", d.Manifest.Name, err)
			}
		}
	}
	required, optional, err := d.Manifest.Dependencies()
	if err != nil {
		return err
	}
	if err := validateConfigSchema(d.ConfigSchema); err != nil {
		return err
	}
	if d.MigrateState != nil && d.Manifest.StateSchemaVersion <= 0 {
		return fmt.Errorf("plugin %s: migrate_state hook requires manifest state_schema_version > 0", d.Manifest.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[d.Manifest.Name]; exists {
		return fmt.Errorf("plugin: duplicate %q", d.Manifest.Name)
	}
	declared := declaredStateNamespaces(d.Manifest)
	namespaces := make([]string, 0, len(declared))
	for namespace := range declared {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	for _, namespace := range namespaces {
		if owner, exists := r.stateOwners[namespace]; exists && owner != d.Manifest.Name {
			return fmt.Errorf("plugin %s: state namespace %q is already owned by plugin %q", d.Manifest.Name, namespace, owner)
		}
	}
	if r.stateOwners == nil {
		r.stateOwners = make(map[string]string)
	}
	for _, namespace := range namespaces {
		r.stateOwners[namespace] = d.Manifest.Name
	}
	r.factories[d.Manifest.Name] = f
	r.manifests[d.Manifest.Name] = d.Manifest
	r.deps[d.Manifest.Name] = manifestDeps{required: required, optional: optional}
	r.schemas[d.Manifest.Name] = append([]ConfigField(nil), d.ConfigSchema...)
	r.validators[d.Manifest.Name] = d.ValidateConfig
	r.reloadable[d.Manifest.Name] = d.Reload != nil
	r.migrations[d.Manifest.Name] = d.MigrateState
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

// ConfigSchema 返回已注册插件声明的配置 Schema 副本；未声明时返回 nil, false。
func (r *Registry) ConfigSchema(name string) ([]ConfigField, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	schema, ok := r.schemas[name]
	if !ok || len(schema) == 0 {
		return nil, false
	}
	return append([]ConfigField(nil), schema...), true
}

// SupportsInPlaceReload 报告已注册插件描述符是否声明了 Reload 钩子（#554）。
//
// 该能力在 Register 时从工厂返回的描述符记录；未注册插件返回 false。
func (r *Registry) SupportsInPlaceReload(name string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.reloadable[name]
}

// ValidatePluginConfigs 校验已注册插件与 plugins.* 配置的并集。
//
// 与 Host.validatePluginConfig 使用同一 ValidateConfig 语义（默认值、类型、
// 未知键、Host 保留键 "enabled"）和相同错误格式，但不实例化插件、不执行
// Setup 或任何 IO，供 remilia --check 做启动前预检（#361）。未声明 schema
// 且没有 ValidateConfig 钩子的插件跳过；已注册插件缺少 plugins.<name> 条目时
// 仍会按空配置校验（必填缺失会被拒绝、默认值会生效），与 Host/Start 一致。
func (r *Registry) ValidatePluginConfigs(configs map[string]map[string]any) error {
	names := make([]string, 0, len(configs))
	seen := make(map[string]bool, len(configs))
	for name := range configs {
		names = append(names, name)
		seen[name] = true
	}
	for _, name := range r.Names() {
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	sort.Strings(names)
	for _, name := range names {
		schema, hasSchema := r.ConfigSchema(name)
		validator := r.configValidator(name)
		if !hasSchema && validator == nil {
			continue
		}
		raw := configs[name]
		var validated map[string]any
		if hasSchema {
			cfg, err := ValidateConfig(schema, raw)
			if err != nil {
				return fmt.Errorf("plugin: config %q: %w", name, err)
			}
			validated = cfg
		} else {
			validated = cloneRawConfig(raw)
		}
		if validator != nil {
			if err := validator(validated); err != nil {
				return fmt.Errorf("plugin: config %q: %w", name, err)
			}
		}
	}
	return nil
}

func (r *Registry) configValidator(name string) func(map[string]any) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.validators[name]
}

func cloneRawConfig(raw map[string]any) map[string]any {
	out := make(map[string]any, len(raw))
	maps.Copy(out, raw)
	return out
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

// trustDescriptor 把 Manifest 投影为 trust 包需要的标识（避免 trust 导入 plugin）。
func trustDescriptor(m Manifest) trust.Descriptor {
	return trust.Descriptor{Name: m.Name, Version: m.Version, Source: string(m.Source)}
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

// validateDeps 校验依赖版本与 scope；disabled 中的插件及指向 disabled 插件的
// 依赖边不参与版本校验（#362）。
//
// 依赖声明的语法与必选/可选重复检查已在 Register 阶段完成；这里只校验本次
// Host 实际可加载的闭包：被禁用插件本身跳过，被禁用的依赖边跳过版本约束；
// 启用插件之间的必选/可选依赖版本仍严格校验。
func (r *Registry) validateDeps(disabled map[string]bool) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.manifests))
	for name := range r.manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if disabled[name] {
			continue
		}
		m := r.manifests[name]
		deps := r.deps[name]
		for _, dep := range deps.required {
			dm, ok := r.manifests[dep.Name]
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep.Name)
			}
			if !scopeAllows(m.Scope, dm.Scope) {
				return fmt.Errorf("plugin %s (%s) cannot depend on %s (%s)", name, m.Scope, dep.Name, dm.Scope)
			}
			if disabled[dep.Name] {
				continue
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
			if disabled[dep.Name] {
				continue
			}
			if err := dep.SatisfiedBy(dm.Version); err != nil {
				return fmt.Errorf("plugin %s: optional dependency %q: %w", name, dep, err)
			}
		}
	}
	return nil
}
