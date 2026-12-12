package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Context 是插件 Setup/Teardown 可见的窄上下文。
type Context struct {
	Ctx      context.Context
	Account  *identity.AccountRef
	Scope    Scope
	Emitter  effect.Emitter
	State    state.Store
	Engine   *engine.Engine
	Services map[string]any
	// FSM 是多步会话管理器（account scope）。
	FSM *fsm.Manager
	// Scheduler 是账号级定时任务（Activate 后启动）。
	Scheduler *scheduler.Scheduler
	// I18n 是账号级 locale bundle（只读）。
	I18n *i18n.Bundle
	// Logs 是进程内日志环形缓冲（只读）。
	Logs *logbuf.Buffer
	// Audit 写入结构化审计记录；未启用 auditlog 时是安全的空操作。
	Audit func(AuditRecord)
	// PluginNames 返回当前 Host 已启动插件名（排序，实时）。
	PluginNames func() []string
	// ReloadPlugin 重新 Setup/Activate 一个同 scope 插件（运行期）。
	ReloadPlugin func(name string) error
	// DisablePlugin 停用一个同 scope 插件并移除其 matcher。
	DisablePlugin func(name string) error
	// EnablePlugin 重新启用一个被停用的同 scope 插件。
	EnablePlugin func(name string) error
	// Config 是 plugins.<name> 的原始配置（已展开环境变量）。
	// Config 是 plugins.<name> 的原始配置（已展开环境变量）。
	Config map[string]any
	// Logger 是插件日志器；未配置时为 slog.Default()。
	Logger *slog.Logger

	// Generation 是当前 Host incarnation；0 表示未知。
	Generation Generation
	// Generations 记录 Services 中跨 scope 依赖注入时的 generation。
	Generations map[string]Generation
	// Resolver 允许运行期重新解析跨 scope 依赖。
	Resolver Resolver

	depScopes map[string]Scope
}

// HostConfig 是 Host 的配置。
type HostConfig struct {
	Scope    Scope
	Account  *identity.AccountRef
	Registry *Registry
	Emitter  effect.Emitter
	State    state.Store
	Engine   *engine.Engine
	// FSM 是多步会话管理器（account scope）。
	FSM *fsm.Manager
	// Scheduler 是账号级定时任务（Activate 后启动）。
	Scheduler *scheduler.Scheduler
	// I18n 是账号级 locale bundle（只读）。
	I18n *i18n.Bundle
	// Logs 是进程内日志环形缓冲（只读）。
	Logs *logbuf.Buffer
	// Config 是 per-plugin 配置（plugins.<name>）。
	Config map[string]map[string]any
	// Services 是注入到所有插件 Context.Services 的共享服务（如平台适配器）。
	Services map[string]any
	// Disabled 列出显式禁用的插件名。
	Disabled map[string]bool
	// Logger 是插件日志器；默认 slog.Default()。
	Logger *slog.Logger
	// Resolver 解析更宽 scope 的依赖（如 Account 依赖 Node/Cluster）。
	Resolver Resolver
	// SetupTimeout 限制单个 Setup/Activate；<=0 表示不限制，默认 10s。
	SetupTimeout time.Duration
}

// Host 管理某个 scope 下的插件实例。
type Host struct {
	cfg HostConfig

	mu         sync.Mutex
	instances  map[string]any
	descs      map[string]*Descriptor
	order      []string
	active     []string
	prepared   bool
	activated  bool
	generation Generation
	deps       map[string]depRecord
	disabled   map[string]bool
	// lateSetups 记录已超时但 Setup goroutine 仍在运行的插件（#281）。
	// 在它真正退出前禁止 Reload/Enable，避免旧 goroutine 注册到新代次。
	lateSetups map[string]bool
}

type depRecord struct {
	plugin  string
	name    string
	scope   Scope
	gen     Generation
	present bool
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
	if cfg.SetupTimeout == 0 {
		cfg.SetupTimeout = 10 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if err := cfg.Registry.validateDeps(); err != nil {
		return nil, err
	}
	return &Host{
		cfg:        cfg,
		instances:  make(map[string]any),
		descs:      make(map[string]*Descriptor),
		deps:       make(map[string]depRecord),
		disabled:   cloneBoolMap(cfg.Disabled),
		lateSetups: make(map[string]bool),
	}, nil
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			out[k] = true
		}
	}
	return out
}

// Prepare 按依赖顺序 Setup 所有同 scope 插件，但不 Activate。
// standby 可安全调用：插件不得在 Setup 中连接、起定时器或发消息。
func (h *Host) Prepare(ctx context.Context) error {
	h.mu.Lock()
	if h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host already prepared")
	}
	for name := range h.lateSetups {
		// #281：上一次超时 Setup 尚未退出时不能重新启动，否则迟到注册
		// 可能落进新代次。
		h.mu.Unlock()
		return fmt.Errorf("plugin %q has a timed-out setup still running", name)
	}
	h.prepared = true
	h.generation = nextGeneration()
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
		inst, err := h.setupPlugin(ctx, name, d)
		if err != nil {
			h.rollbackSetup(started)
			return err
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
			if err := h.activatePlugin(ctx, name, d); err != nil {
				h.deactivateActive(ctx)
				_ = h.teardown(context.Background(), order)
				h.reset()
				return err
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

func (h *Host) setupPlugin(ctx context.Context, name string, d *Descriptor) (any, error) {
	if h.cfg.Engine != nil {
		h.cfg.Engine.SetRegistrationGroup(name)
		defer h.cfg.Engine.SetRegistrationGroup("")
	}
	pctx := h.contextFor(ctx, name)
	if h.cfg.SetupTimeout <= 0 {
		inst, err := d.Setup(pctx)
		if err != nil {
			h.invalidateSetup(name)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		return inst, nil
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, h.cfg.SetupTimeout)
	defer cancel()
	pctx.Ctx = timeoutCtx
	type result struct {
		inst any
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		inst, err := d.Setup(pctx)
		ch <- result{inst: inst, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			h.invalidateSetup(name)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, r.err)
		}
		return r.inst, nil
	case <-timeoutCtx.Done():
		// #281：关闭本次注册代次并清掉半成品；同时给仍在运行的 Setup
		// goroutine 加 fence，它在分组复位后创建的 matcher 也不会存活。
		h.invalidateSetup(name)
		h.fenceLateSetup(name)
		go func() {
			<-ch
			h.clearLateSetup(name)
		}()
		return nil, fmt.Errorf("plugin: setup %q: %w", name, timeoutCtx.Err())
	}
}

// invalidateSetup 让一次失败/超时 Setup 的注册全部失效（#281）。
func (h *Host) invalidateSetup(name string) {
	if h.cfg.Engine == nil {
		return
	}
	h.cfg.Engine.CloseRegistrationGroup(name)
	h.cfg.Engine.RemoveGroup(name)
}

func (h *Host) fenceLateSetup(name string) {
	h.mu.Lock()
	h.lateSetups[name] = true
	h.mu.Unlock()
	if h.cfg.Engine != nil {
		h.cfg.Engine.FenceLateRegistrations(name)
	}
}

func (h *Host) clearLateSetup(name string) {
	h.mu.Lock()
	delete(h.lateSetups, name)
	h.mu.Unlock()
	if h.cfg.Engine != nil {
		h.cfg.Engine.ClearLateFence(name)
	}
}

func (h *Host) activatePlugin(ctx context.Context, name string, d *Descriptor) error {
	if d.Activate == nil {
		return nil
	}
	pctx := h.contextFor(ctx, name)
	if h.cfg.SetupTimeout <= 0 {
		if err := d.Activate(pctx); err != nil {
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		return nil
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, h.cfg.SetupTimeout)
	defer cancel()
	pctx.Ctx = timeoutCtx
	ch := make(chan error, 1)
	go func() { ch <- d.Activate(pctx) }()
	select {
	case err := <-ch:
		if err != nil {
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		return nil
	case <-timeoutCtx.Done():
		return fmt.Errorf("plugin: activate %q: %w", name, timeoutCtx.Err())
	}
}

func (h *Host) rollbackSetup(started []string) {
	_ = h.teardown(context.Background(), started)
	// #281：回滚也要移除已启动插件的 matcher，避免启动失败后残留 handler。
	if h.cfg.Engine != nil {
		for _, name := range started {
			h.invalidateSetup(name)
		}
	}
	h.reset()
}

func (h *Host) deactivateActive(ctx context.Context) {
	h.mu.Lock()
	active := append([]string(nil), h.active...)
	h.mu.Unlock()
	for i := len(active) - 1; i >= 0; i-- {
		name := active[i]
		d := h.descs[name]
		if d != nil && d.Deactivate != nil {
			_ = d.Deactivate(h.contextFor(ctx, name))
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
	h.generation = 0
	h.deps = make(map[string]depRecord)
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
		if err := d.Deactivate(h.contextFor(ctx, name)); err != nil {
			errs = append(errs, fmt.Errorf("plugin: deactivate %q: %w", name, err))
		}
	}
	if err := h.teardown(ctx, order); err != nil {
		errs = append(errs, err)
	}
	h.reset()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (h *Host) teardown(ctx context.Context, order []string) error {
	var errs []error
	for i := len(order) - 1; i >= 0; i-- {
		name := order[i]
		d := h.descs[name]
		if d != nil && d.Teardown != nil {
			if err := d.Teardown(h.contextFor(ctx, name)); err != nil {
				errs = append(errs, fmt.Errorf("plugin: teardown %q: %w", name, err))
			}
		}
		h.mu.Lock()
		inst := h.instances[name]
		h.mu.Unlock()
		if closer, ok := inst.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, fmt.Errorf("plugin: close %q: %w", name, err))
			}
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
		if h.disabled[name] {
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
			if h.disabled[dep] {
				return fmt.Errorf("plugin %s: dependency %q is disabled", name, dep)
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

func (h *Host) contextFor(ctx context.Context, name string) *Context {
	h.mu.Lock()
	generation := h.generation
	instances := make(map[string]any, len(h.instances))
	for dep, inst := range h.instances {
		instances[dep] = inst
	}
	h.mu.Unlock()

	services := make(map[string]any)
	for name, svc := range h.cfg.Services {
		services[name] = svc
	}
	generations := make(map[string]Generation)
	scopes := make(map[string]Scope)
	if m, ok := h.cfg.Registry.Manifest(name); ok {
		for _, dep := range m.Deps {
			if inst, ok := instances[dep]; ok {
				services[dep] = inst
				generations[dep] = generation
				scopes[dep] = h.cfg.Scope
				h.recordDep(name, dep, h.cfg.Scope, generation, true)
				continue
			}
			dm, ok := h.cfg.Registry.Manifest(dep)
			if !ok {
				continue
			}
			scopes[dep] = dm.Scope
			if h.cfg.Resolver == nil {
				h.recordDep(name, dep, dm.Scope, 0, false)
				continue
			}
			if inst, ok := resolveGeneration(h.cfg.Resolver, dm.Scope, dep); ok {
				services[dep] = inst.Value
				generations[dep] = inst.Generation
				h.recordDep(name, dep, dm.Scope, inst.Generation, true)
			} else {
				h.recordDep(name, dep, dm.Scope, 0, false)
			}
		}
	}
	return &Context{
		Ctx:         ctx,
		Account:     h.cfg.Account,
		Scope:       h.cfg.Scope,
		Emitter:     h.cfg.Emitter,
		State:       h.cfg.State,
		Engine:      h.cfg.Engine,
		Services:    services,
		FSM:         h.cfg.FSM,
		Scheduler:   h.cfg.Scheduler,
		I18n:        h.cfg.I18n,
		Logs:        h.cfg.Logs,
		Audit:       h.Audit,
		PluginNames: h.pluginNames,
		ReloadPlugin: func(name string) error {
			return h.ReloadPlugin(context.Background(), name)
		},
		DisablePlugin: func(name string) error {
			return h.DisablePlugin(context.Background(), name)
		},
		EnablePlugin: func(name string) error {
			return h.EnablePlugin(context.Background(), name)
		},
		Config:      h.cfg.Config[name],
		Logger:      h.cfg.Logger.With("plugin", name, "scope", string(h.cfg.Scope)),
		Generation:  generation,
		Generations: generations,
		Resolver:    h.cfg.Resolver,
		depScopes:   scopes,
	}
}

func (h *Host) recordDep(plugin, name string, scope Scope, gen Generation, present bool) {
	h.mu.Lock()
	h.deps[plugin+"|"+name] = depRecord{
		plugin:  plugin,
		name:    name,
		scope:   scope,
		gen:     gen,
		present: present,
	}
	h.mu.Unlock()
}

// Get 返回已启动插件实例。
func (h *Host) pluginNames() []string {
	h.mu.Lock()
	names := make([]string, 0, len(h.instances))
	for name := range h.instances {
		names = append(names, name)
	}
	h.mu.Unlock()
	sort.Strings(names)
	return names
}

// Get 返回已启动插件实例。
func (h *Host) Get(name string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	inst, ok := h.instances[name]
	return inst, ok
}

// Audit 把审计记录路由到当前 auditlog 实例。
//
// 不缓存实例：每次调用按名字取当前插件，因此 auditlog 重载、停用后立即失效，
// 也避免包级可变状态。auditlog 未启动、已停用或实例未实现 AuditSink 时静默
// 丢弃；写入失败只记录日志，绝不向业务路径返回错误（审计不能阻断管理操作）。
func (h *Host) Audit(rec AuditRecord) {
	if h == nil {
		return
	}
	inst, ok := h.Get("auditlog")
	if !ok {
		return
	}
	sink, ok := inst.(AuditSink)
	if !ok {
		return
	}
	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	}
	if err := sink.Audit(rec); err != nil && h.cfg.Logger != nil {
		h.cfg.Logger.Warn("plugin: audit sink rejected record",
			"plugin", "auditlog", "action", rec.Action, "error", err)
	}
}

// Generation 返回当前 host incarnation；未 Prepare 或已 Stop 返回 0。
func (h *Host) Generation() Generation {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.prepared {
		return 0
	}
	return h.generation
}

// ResolveGeneration 实现 GenerationResolver；Stop 后不再对外暴露实例。
func (h *Host) ResolveGeneration(scope Scope, name string) (ServiceInstance, bool) {
	if h == nil || scope != h.cfg.Scope {
		return ServiceInstance{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.prepared {
		return ServiceInstance{}, false
	}
	inst, ok := h.instances[name]
	if !ok {
		return ServiceInstance{}, false
	}
	return ServiceInstance{Value: inst, Scope: scope, Name: name, Generation: h.generation}, true
}

// DependencyStatus 对比跨 scope 依赖注入时与当前的 generation。
func (h *Host) DependencyStatus() []DependencyStatus {
	h.mu.Lock()
	records := make([]depRecord, 0, len(h.deps))
	for _, rec := range h.deps {
		records = append(records, rec)
	}
	generation := h.generation
	prepared := h.prepared
	instances := make(map[string]any, len(h.instances))
	for name, inst := range h.instances {
		instances[name] = inst
	}
	h.mu.Unlock()

	out := make([]DependencyStatus, 0, len(records))
	for _, rec := range records {
		status := DependencyStatus{
			Plugin:   rec.plugin,
			Name:     rec.name,
			Scope:    rec.scope,
			Injected: rec.gen,
			Present:  rec.present,
		}
		if !prepared {
			status.Present = false
			status.Stale = true
			out = append(out, status)
			continue
		}
		if rec.scope == h.cfg.Scope {
			_, ok := instances[rec.name]
			status.Current = generation
			status.Present = status.Present && ok
			status.Stale = !status.Present || (rec.gen.Valid() && generation.Valid() && rec.gen != generation)
			status.Known = rec.gen.Valid() && generation.Valid()
			out = append(out, status)
			continue
		}
		if h.cfg.Resolver != nil {
			if inst, ok := resolveGeneration(h.cfg.Resolver, rec.scope, rec.name); ok {
				status.Current = inst.Generation
				status.Present = rec.present
				status.Known = rec.gen.Valid() && inst.Generation.Valid()
				status.Stale = !rec.present || (status.Known && rec.gen != inst.Generation)
			} else {
				status.Present = false
				status.Stale = true
			}
		}
		out = append(out, status)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plugin == out[j].Plugin {
			return out[i].Name < out[j].Name
		}
		return out[i].Plugin < out[j].Plugin
	})
	return out
}

// DependencyStatus 是某个插件跨 scope 依赖的 generation 快照。
type DependencyStatus struct {
	Plugin   string     `json:"plugin"`
	Name     string     `json:"name"`
	Scope    Scope      `json:"scope"`
	Injected Generation `json:"injected_generation"`
	Current  Generation `json:"current_generation"`
	Present  bool       `json:"present"`
	Stale    bool       `json:"stale"`
	Known    bool       `json:"generation_known"`
}

// ResolveDep 重新解析一个跨 scope 依赖。
func (c *Context) ResolveDep(name string) (ServiceInstance, bool) {
	if c == nil || c.Resolver == nil {
		return ServiceInstance{}, false
	}
	scope, ok := c.depScopes[name]
	if !ok {
		return ServiceInstance{}, false
	}
	return resolveGeneration(c.Resolver, scope, name)
}

// DepStale 报告依赖是否已不是注入时的 incarnation。
func (c *Context) DepStale(name string) (stale, known bool) {
	if c == nil {
		return false, false
	}
	if _, ok := c.depScopes[name]; !ok {
		return false, false
	}
	current, ok := c.ResolveDep(name)
	if !ok {
		return true, true
	}
	injected, exists := c.Generations[name]
	if !exists {
		return true, true
	}
	if !injected.Valid() || !current.Generation.Valid() {
		return false, true
	}
	return injected != current.Generation, true
}

// ReloadPlugin 重新 Setup/Activate 一个已启动的同 scope 插件。
//
// #207：旧实现先 teardownOne 再 prepareOne，一旦新实例 Setup 失败，插件已被
// 从 descs/instances 中移除却又没有标记停用，第二次 ReloadPlugin 只会得到
// "plugin ... is not loaded"，只能重启进程恢复。现在的流程是：
//  1. 拆除旧实例（teardown 出错也继续，因为实例表已经清空）；
//  2. 准备新实例；失败时清理半成品 matcher/实例，并按注册表重新准备一次；
//  3. 重建仍然失败才标记为停用，返回可读错误，管理员可用 EnablePlugin 重试。
func (h *Host) ReloadPlugin(ctx context.Context, name string) error {
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host is not prepared")
	}
	if h.disabled[name] {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q is disabled", name)
	}
	if h.lateSetups[name] {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q has a timed-out setup still running", name)
	}
	if _, ok := h.descs[name]; !ok {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q is not loaded", name)
	}
	if err := h.checkDependentsLocked(name); err != nil {
		h.mu.Unlock()
		return err
	}
	activated := h.activated
	h.mu.Unlock()

	if err := h.teardownOne(ctx, name); err != nil {
		// teardownOne 无论如何都会把实例移出表；这里只记录错误，继续重建，
		// 否则一次 teardown 失败又会退化成"已卸载且不可重载"（#207）。
		h.cfg.Logger.Warn("plugin: reload teardown failed", "plugin", name, "error", err)
	}
	if h.cfg.Engine != nil {
		h.cfg.Engine.RemoveGroup(name)
	}
	if err := h.prepareOne(ctx, name, activated); err != nil {
		return h.restoreAfterFailedReload(ctx, name, activated, err)
	}
	return nil
}

// restoreAfterFailedReload 在重载失败后恢复插件可用性（#207）。
//
// 失败的 Setup/Activate 可能已经注册了部分 matcher 或留下半初始化实例：
// 先清理这些残留，再按注册表重新准备一次。重建成功则插件继续可用（返回 nil，
// 只记录一条 warn）；若重建也失败，则把插件标记为停用并返回带上下文的错误，
// 避免出现"未加载且无法重载"的幽灵状态。
func (h *Host) restoreAfterFailedReload(ctx context.Context, name string, activate bool, cause error) error {
	h.cleanupFailedPrepare(ctx, name)
	h.mu.Lock()
	late := h.lateSetups[name]
	h.mu.Unlock()
	if late {
		// #281：超时 Setup 仍在运行，不能立即重新 Setup（否则旧 goroutine
		// 可能注册到新代次）。标记停用，等它退出后由 EnablePlugin 重试。
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		return fmt.Errorf("plugin: reload %q failed: %w; setup timeout still unwinding, plugin marked disabled (use EnablePlugin to retry)", name, cause)
	}
	if err := h.prepareOne(ctx, name, activate); err != nil {
		// 两次都失败：显式标记停用，EnablePlugin 仍可继续重试（例如修好配置后）。
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		if h.cfg.Engine != nil {
			h.cfg.Engine.RemoveGroup(name)
		}
		return fmt.Errorf("plugin: reload %q failed: %w; restore failed: %v; plugin marked disabled (use EnablePlugin to retry)", name, cause, err)
	}
	h.cfg.Logger.Warn("plugin: reload failed, restored plugin from registry", "plugin", name, "error", cause)
	return nil
}

// cleanupFailedPrepare 清理一次失败 Setup/Activate 留下的实例与 matcher。
func (h *Host) cleanupFailedPrepare(ctx context.Context, name string) {
	h.mu.Lock()
	_, hasDesc := h.descs[name]
	_, hasInstance := h.instances[name]
	h.mu.Unlock()
	if hasDesc || hasInstance {
		if err := h.teardownOne(ctx, name); err != nil {
			h.cfg.Logger.Warn("plugin: cleanup failed prepare", "plugin", name, "error", err)
		}
	}
	if h.cfg.Engine != nil {
		h.cfg.Engine.RemoveGroup(name)
	}
}

// DisablePlugin 停用一个已启动插件并移除其 matcher；有插件依赖它时拒绝。
func (h *Host) DisablePlugin(ctx context.Context, name string) error {
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host is not prepared")
	}
	if h.disabled[name] {
		h.mu.Unlock()
		return nil
	}
	if h.lateSetups[name] {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q has a timed-out setup still running", name)
	}
	if _, ok := h.descs[name]; !ok {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q is not loaded", name)
	}
	if err := h.checkDependentsLocked(name); err != nil {
		h.mu.Unlock()
		return err
	}
	h.mu.Unlock()

	// #281：teardownOne 无论成功与否都会把实例移出表。teardown 报错时也
	// 必须标记停用并移除 matcher，否则插件停在“未加载且未停用”的幽灵态，
	// EnablePlugin 会误判为“已启用”而直接返回 nil。
	teardownErr := h.teardownOne(ctx, name)
	h.invalidateSetup(name)
	h.mu.Lock()
	h.disabled[name] = true
	h.mu.Unlock()
	return teardownErr
}

// EnablePlugin 重新启用一个被停用的同 scope 插件。
func (h *Host) EnablePlugin(ctx context.Context, name string) error {
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host is not prepared")
	}
	_, loaded := h.descs[name]
	if h.lateSetups[name] {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q has a timed-out setup still running", name)
	}
	if !h.disabled[name] {
		h.mu.Unlock()
		if loaded {
			return nil
		}
		// #281：未加载且未停用不是“已启用”，必须报错而不是伪装成功。
		return fmt.Errorf("plugin %q is not loaded", name)
	}
	delete(h.disabled, name)
	activated := h.activated
	h.mu.Unlock()
	if err := h.prepareOne(ctx, name, activated); err != nil {
		// #207：启用失败时清理半成品并恢复停用标记，
		// 否则插件会停在"未加载且未停用"的中间态，ReloadPlugin 也无法再碰它。
		h.cleanupFailedPrepare(ctx, name)
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		return err
	}
	return nil
}

func (h *Host) prepareOne(ctx context.Context, name string, activate bool) error {
	f, ok := h.cfg.Registry.factory(name)
	if !ok {
		return fmt.Errorf("plugin: factory %q missing", name)
	}
	d := f()
	if d == nil {
		return fmt.Errorf("plugin: factory %q returned nil", name)
	}
	inst, err := h.setupPlugin(ctx, name, d)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.instances[name] = inst
	h.descs[name] = d
	h.order = append(h.order, name)
	h.mu.Unlock()
	if activate && d.Activate != nil {
		if err := h.activatePlugin(ctx, name, d); err != nil {
			return err
		}
		h.mu.Lock()
		h.active = append(h.active, name)
		h.mu.Unlock()
	}
	return nil
}

func (h *Host) teardownOne(ctx context.Context, name string) error {
	h.mu.Lock()
	d := h.descs[name]
	inst := h.instances[name]
	active := false
	for _, item := range h.active {
		if item == name {
			active = true
			break
		}
	}
	h.mu.Unlock()
	if h.cfg.Scheduler != nil {
		h.cfg.Scheduler.RemoveByPrefix(name + "/")
	}
	var errs []error
	if d != nil && active && d.Deactivate != nil {
		if err := d.Deactivate(h.contextFor(ctx, name)); err != nil {
			errs = append(errs, fmt.Errorf("plugin: deactivate %q: %w", name, err))
		}
	}
	if d != nil && d.Teardown != nil {
		if err := d.Teardown(h.contextFor(ctx, name)); err != nil {
			errs = append(errs, fmt.Errorf("plugin: teardown %q: %w", name, err))
		}
	}
	if closer, ok := inst.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("plugin: close %q: %w", name, err))
		}
	}
	h.mu.Lock()
	delete(h.instances, name)
	delete(h.descs, name)
	h.order = removeString(h.order, name)
	h.active = removeString(h.active, name)
	h.mu.Unlock()
	return errors.Join(errs...)
}

func (h *Host) checkDependentsLocked(name string) error {
	for other, d := range h.descs {
		if other == name {
			continue
		}
		for _, dep := range d.Manifest.Deps {
			if dep == name {
				return fmt.Errorf("plugin %q is required by %q", name, other)
			}
		}
	}
	return nil
}

func removeString(list []string, target string) []string {
	out := list[:0]
	for _, item := range list {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}
