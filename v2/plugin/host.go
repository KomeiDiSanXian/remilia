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
}

// Host 管理某个 scope 下的插件实例。
type Host struct {
	cfg HostConfig

	mu        sync.Mutex
	instances map[string]any
	descs     map[string]*Descriptor
	order     []string
	started   bool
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

// Start 按依赖顺序 Setup 所有同 scope 插件。
func (h *Host) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		return errors.New("plugin: host already started")
	}
	h.started = true
	h.mu.Unlock()

	names, err := h.orderNames()
	if err != nil {
		return err
	}
	var started []string
	for _, name := range names {
		f, ok := h.cfg.Registry.factory(name)
		if !ok {
			return fmt.Errorf("plugin: factory %q missing", name)
		}
		d := f()
		if d == nil {
			return fmt.Errorf("plugin: factory %q returned nil", name)
		}
		pctx := h.contextFor(name)
		inst, err := d.Setup(pctx)
		if err != nil {
			_ = h.teardown(started)
			return fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		h.instances[name] = inst
		h.descs[name] = d
		started = append(started, name)
	}
	h.order = started
	return nil
}

// Stop 逆序 Teardown。
func (h *Host) Stop(ctx context.Context) error {
	h.mu.Lock()
	if !h.started {
		h.mu.Unlock()
		return nil
	}
	h.started = false
	order := append([]string(nil), h.order...)
	h.mu.Unlock()
	return h.teardown(order)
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
				return fmt.Errorf("plugin %s: dependency %q has scope %s, host is %s", name, dep, dm.Scope, h.cfg.Scope)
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
