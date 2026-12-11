package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Context 是插件 Setup/Teardown 可见的窄上下文。
type Context struct {
	Account  *identity.AccountRef
	Scope    Scope
	Emitter  effect.Emitter
	State    state.Store
	Engine   *engine.Engine
	Services map[string]any
}

// HostConfig 是 Host 的配置。
type HostConfig struct {
	Scope    Scope
	Account  *identity.AccountRef
	Registry *Registry
	Emitter  effect.Emitter
	State    state.Store
	Engine   *engine.Engine
	// Resolver 解析更宽 scope 的依赖（如 Account 依赖 Node/Cluster）。
	Resolver Resolver
}

// Host 管理某个 scope 下的插件实例。
type Host struct {
	cfg HostConfig

	mu        sync.Mutex
	instances map[string]any
	descs     map[string]*Descriptor
	order     []string
	active    []string
	prepared  bool
	activated bool
}

// NewHost 创建并校验 Host。
func NewHost(cfg HostConfig) (*Host, error) {
	if cfg.Registry == nil {
		return nil, errors.New("plugin: registry is required")
	}
	switch cfg.Scope {
	case ScopeAccount, ScopeNode, ScopeCluster:
	default:
		return nil, fmt.Errorf("plugin: invalid host scope %q", cfg.Scope)
	}
	if cfg.Scope == ScopeAccount && cfg.Account == nil {
		return nil, errors.New("plugin: account host requires account")
	}
	if err := cfg.Registry.validateDeps(); err != nil {
		return nil, err
	}
	return &Host{
		cfg:       cfg,
		instances: make(map[string]any),
		descs:     make(map[string]*Descriptor),
	}, nil
}

// Prepare 按依赖顺序 Setup 所有同 scope 插件，但不 Activate。
// standby 可安全调用：插件不得在 Setup 中连接、起定时器或发消息。
func (h *Host) Prepare(ctx context.Context) error {
	h.mu.Lock()
	if h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host already prepared")
	}
	h.prepared = true
	h.mu.Unlock()

	names, err := h.orderNames()
	if err != nil {
		h.reset()
		return err
	}
	if err := h.checkExternal(names); err != nil {
		h.reset()
		return err
	}
	var started []string
	for _, name := range names {
		f, ok := h.cfg.Registry.factory(name)
		if !ok {
			h.rollbackSetup(started)
			return fmt.Errorf("plugin: factory %q missing", name)
		}
		d := f()
		if d == nil {
			h.rollbackSetup(started)
			return fmt.Errorf("plugin: factory %q returned nil", name)
		}
		inst, err := d.Setup(h.contextFor(name))
		if err != nil {
			h.rollbackSetup(started)
			return fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		h.mu.Lock()
		h.instances[name] = inst
		h.descs[name] = d
		h.mu.Unlock()
		started = append(started, name)
	}
	h.mu.Lock()
	h.order = started
	h.mu.Unlock()
	return nil
}

// Activate 按依赖顺序激活已 Prepare 的插件。
func (h *Host) Activate(ctx context.Context) error {
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host is not prepared")
	}
	if h.activated {
		h.mu.Unlock()
		return errors.New("plugin: host already activated")
	}
	h.activated = true
	order := append([]string(nil), h.order...)
	h.mu.Unlock()

	for _, name := range order {
		d := h.descs[name]
		if d != nil && d.Activate != nil {
			if err := d.Activate(h.contextFor(name)); err != nil {
				h.deactivateActive()
				_ = h.teardown(order)
				h.reset()
				return fmt.Errorf("plugin: activate %q: %w", name, err)
			}
		}
		h.mu.Lock()
		h.active = append(h.active, name)
		h.mu.Unlock()
	}
	return nil
}

// Start 等价于 Prepare + Activate。
func (h *Host) Start(ctx context.Context) error {
	if err := h.Prepare(ctx); err != nil {
		return err
	}
	return h.Activate(ctx)
}

// checkExternal 确保所有更宽 scope 的依赖在启动前可解析。
func (h *Host) checkExternal(names []string) error {
	for _, name := range names {
		m, ok := h.cfg.Registry.Manifest(name)
		if !ok {
			return fmt.Errorf("plugin: manifest %q missing", name)
		}
		for _, dep := range m.Deps {
			dm, ok := h.cfg.Registry.Manifest(dep)
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep)
			}
			if dm.Scope == h.cfg.Scope {
				continue
			}
			if h.cfg.Resolver == nil {
				return fmt.Errorf("plugin %s: dependency %q requires %s scope resolver", name, dep, dm.Scope)
			}
			if _, ok := h.cfg.Resolver.Resolve(dm.Scope, dep); !ok {
				return fmt.Errorf("plugin %s: dependency %q (%s) is not started", name, dep, dm.Scope)
			}
		}
	}
	return nil
}

func (h *Host) rollbackSetup(started []string) {
	_ = h.teardown(started)
	h.reset()
}

func (h *Host) deactivateActive() {
	h.mu.Lock()
	active := append([]string(nil), h.active...)
	h.mu.Unlock()
	for i := len(active) - 1; i >= 0; i-- {
		name := active[i]
		d := h.descs[name]
		if d != nil && d.Deactivate != nil {
			_ = d.Deactivate(h.contextFor(name))
		}
	}
	h.mu.Lock()
	h.active = nil
	h.mu.Unlock()
}

func (h *Host) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.instances = make(map[string]any)
	h.descs = make(map[string]*Descriptor)
	h.order = nil
	h.active = nil
	h.prepared = false
	h.activated = false
}

// Stop 逆序 Deactivate，再逆序 Teardown。
func (h *Host) Stop(ctx context.Context) error {
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return nil
	}
	order := append([]string(nil), h.order...)
	active := append([]string(nil), h.active...)
	h.prepared = false
	h.activated = false
	h.mu.Unlock()

	var errs []error
	for i := len(active) - 1; i >= 0; i-- {
		name := active[i]
		d := h.descs[name]
		if d == nil || d.Deactivate == nil {
			continue
		}
		if err := d.Deactivate(h.contextFor(name)); err != nil {
			errs = append(errs, fmt.Errorf("plugin: deactivate %q: %w", name, err))
		}
	}
	if err := h.teardown(order); err != nil {
		errs = append(errs, err)
	}
	h.reset()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (h *Host) teardown(order []string) error {
	var errs []error
	for i := len(order) - 1; i >= 0; i-- {
		name := order[i]
		d := h.descs[name]
		if d == nil || d.Teardown == nil {
			continue
		}
		if err := d.Teardown(h.contextFor(name)); err != nil {
			errs = append(errs, fmt.Errorf("plugin: teardown %q: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (h *Host) orderNames() ([]string, error) {
	names := h.cfg.Registry.Names()
	var out []string
	state := make(map[string]int) // 0 unvisited, 1 visiting, 2 done
	var visit func(string) error
	visit = func(name string) error {
		switch state[name] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("plugin: dependency cycle at %q", name)
		}
		m, ok := h.cfg.Registry.Manifest(name)
		if !ok {
			return fmt.Errorf("plugin: manifest %q missing", name)
		}
		if m.Scope != h.cfg.Scope {
			return nil
		}
		state[name] = 1
		for _, dep := range m.Deps {
			dm, ok := h.cfg.Registry.Manifest(dep)
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep)
			}
			if dm.Scope != h.cfg.Scope {
				// 更宽 scope 由 Resolver 提供，不在本 Host 启动。
				continue
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[name] = 2
		out = append(out, name)
		return nil
	}
	for _, name := range names {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (h *Host) contextFor(name string) *Context {
	services := make(map[string]any)
	if m, ok := h.cfg.Registry.Manifest(name); ok {
		for _, dep := range m.Deps {
			if inst, ok := h.instances[dep]; ok {
				services[dep] = inst
				continue
			}
			dm, ok := h.cfg.Registry.Manifest(dep)
			if !ok || h.cfg.Resolver == nil {
				continue
			}
			if inst, ok := h.cfg.Resolver.Resolve(dm.Scope, dep); ok {
				services[dep] = inst
			}
		}
	}
	return &Context{
		Account:  h.cfg.Account,
		Scope:    h.cfg.Scope,
		Emitter:  h.cfg.Emitter,
		State:    h.cfg.State,
		Engine:   h.cfg.Engine,
		Services: services,
	}
}

// Get 返回已启动插件实例。
func (h *Host) Get(name string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	inst, ok := h.instances[name]
	return inst, ok
}
