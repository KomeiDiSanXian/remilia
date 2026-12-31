package plugintest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	defaultTenant   = "test"
	defaultPlatform = "test"
	defaultAccount  = "test"
	defaultChatID   = "test-chat"
	defaultSenderID = "test-user"
)

func defaultClockStart() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

// Environment 是隔离的原生插件测试环境。
//
// 它组合真实的内存 State、Engine、Registry、Host 与 Bus，并使用捕获式
// Emitter 把插件出站效果同步收集到 Outbox；不访问真实平台、网络、Redis 或
// etcd。New 会注册幂等的 t.Cleanup Close。
type Environment struct {
	account      identity.AccountRef
	scope        plugin.Scope
	engine       *engine.Engine
	registry     *plugin.Registry
	host         *plugin.Host
	bus          *plugin.Bus
	state        state.Store
	outbox       *Outbox
	primitives   clock.Source
	logger       *slog.Logger
	setupTimeout time.Duration

	configs  map[string]map[string]any
	services map[string]any

	initErr error

	opMu sync.Mutex
	mu   sync.Mutex

	closed    bool
	running   bool
	runCtx    context.Context
	runCancel context.CancelFunc
	seq       uint64

	closeOnce sync.Once
	closeErr  error
}

// New 创建一个隔离的插件测试环境。
//
// 默认值：账号 test/test/test、ScopeAccount、内存 State（使用确定性时钟）、
// 固定种子随机/ID 原语、捕获 Emitter/Outbox 与进程内 Bus。t 不为 nil 时会
// 注册 t.Cleanup(func(){ _ = env.Close() })；Close 幂等。
func New(t testing.TB, opts ...Option) *Environment {
	if t != nil {
		t.Helper()
	}
	cfg := defaultConfig()
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil && cfg.err == nil {
			cfg.err = err
		}
	}
	primitives := normalizePrimitives(cfg.primitives)
	e := &Environment{
		account:      cfg.account,
		scope:        cfg.scope,
		engine:       engine.New(),
		registry:     plugin.NewRegistry(),
		bus:          plugin.NewBus(),
		outbox:       newOutbox(t),
		primitives:   primitives,
		logger:       cfg.logger,
		setupTimeout: cfg.setupTimeout,
		configs:      cloneConfig(cfg.configs),
		services:     cloneAnyMap(cfg.services),
	}
	if e.logger == nil {
		e.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	e.engine.SetPrimitives(primitives)
	if cfg.state != nil {
		e.state = cfg.state
	} else {
		e.state = state.NewMemoryWithClock(primitives.Now)
	}
	if cfg.err != nil {
		e.initErr = cfg.err
	} else if err := e.account.Validate(); err != nil {
		e.initErr = fmt.Errorf("plugintest: invalid account: %w", err)
	} else {
		switch e.scope {
		case plugin.ScopeAccount, plugin.ScopeNode, plugin.ScopeCluster:
		default:
			e.initErr = fmt.Errorf("plugintest: invalid scope %q (want account|node|cluster)", e.scope)
		}
	}
	if e.initErr == nil {
		host, err := plugin.NewHost(e.hostConfig())
		if err != nil {
			e.initErr = fmt.Errorf("plugintest: create host: %w", err)
		} else {
			e.host = host
		}
	}
	if t != nil {
		t.Cleanup(func() { _ = e.Close() })
	}
	return e
}

func defaultPrimitives() clock.Source {
	return clock.Source{
		Clock:       clock.NewVirtual(defaultClockStart()),
		Random:      clock.NewSeededRandom(1),
		IDGenerator: clock.NewSeededIDGenerator(1),
	}
}

func normalizePrimitives(src clock.Source) clock.Source {
	defaults := defaultPrimitives()
	if src.Clock == nil {
		src.Clock = defaults.Clock
	}
	if src.Random == nil {
		src.Random = defaults.Random
	}
	if src.IDGenerator == nil {
		src.IDGenerator = defaults.IDGenerator
	}
	return src
}

func (e *Environment) hostConfig() plugin.HostConfig {
	cfg := plugin.HostConfig{
		Scope:        e.scope,
		Registry:     e.registry,
		Emitter:      e.outbox,
		State:        e.state,
		Config:       cloneConfig(e.configs),
		Services:     cloneAnyMap(e.services),
		Logger:       e.logger,
		Bus:          e.bus,
		SetupTimeout: e.setupTimeout,
		Primitives:   e.primitives,
	}
	// 与生产 Host 拓扑保持一致：account scope 的 Host 携带账号并通过 Engine
	// 驱动事件；node/cluster scope 的 Host 不携带账号（WASM state 前缀因此为
	// wasm/<plugin>/...）也没有 Engine，事件经 Host.DispatchEvent 交给
	// EventReceiver。
	if e.scope == plugin.ScopeAccount {
		account := e.account
		cfg.Account = &account
		cfg.Engine = e.engine
	}
	return cfg
}

func cloneConfig(src map[string]map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(src))
	for name, raw := range src {
		out[name] = cloneMap(raw)
	}
	return out
}

func cloneAnyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	maps.Copy(out, src)
	return out
}

// Account 返回假平台账号（注入事件的默认 Tenant/Platform/Account 来源）。
func (e *Environment) Account() identity.AccountRef {
	return e.account
}

// Engine 返回环境共享的真实 engine.Engine。
func (e *Environment) Engine() *engine.Engine {
	return e.engine
}

// Host 返回环境使用的真实 plugin.Host。
func (e *Environment) Host() *plugin.Host {
	return e.host
}

// Registry 返回环境使用的真实 plugin.Registry。
func (e *Environment) Registry() *plugin.Registry {
	return e.registry
}

// Bus 返回环境提供给 Host 与插件 Context.Bus 的进程内事件总线。
//
// 可直接订阅 TopicPluginDependencyChanged 等主题观察 Host 通知。
func (e *Environment) Bus() *plugin.Bus {
	return e.bus
}

// Service 返回通过 WithService 注入的共享服务。
func (e *Environment) Service(name string) (any, bool) {
	value, ok := e.services[name]
	return value, ok
}

// State 返回底层原始 state.Store（默认内存 Store，或 WithState 注入的 Store）。
func (e *Environment) State() state.Store {
	return e.state
}

// Outbox 返回环境的出站效果捕获器与断言入口。
func (e *Environment) Outbox() *Outbox {
	return e.outbox
}

// Manifest 返回已注册插件的 Manifest 副本；未注册返回 false。
func (e *Environment) Manifest(name string) (plugin.Manifest, bool) {
	var zero plugin.Manifest
	if e.registry == nil {
		return zero, false
	}
	manifest, ok := e.registry.Manifest(name)
	if !ok {
		return zero, false
	}
	return cloneManifest(manifest), true
}

// HasCapability 报告已注册插件的 Manifest 是否声明了指定能力。
//
// Native 插件能力声明仅作元数据（进程内受信，不做沙箱强制）；WASM 沙箱的
// 拒绝语义由 plugin/wasm/harness 验证。
func (e *Environment) HasCapability(name string, capability plugin.Capability) bool {
	if e.registry == nil {
		return false
	}
	manifest, ok := e.registry.Manifest(name)
	return ok && manifest.HasCapability(capability)
}

func cloneManifest(m plugin.Manifest) plugin.Manifest {
	m.Deps = append([]string(nil), m.Deps...)
	m.OptionalDeps = append([]string(nil), m.OptionalDeps...)
	m.Capabilities = append([]plugin.Capability(nil), m.Capabilities...)
	m.StateNamespaces = append([]string(nil), m.StateNamespaces...)
	m.RebuildableStateNamespaces = append([]string(nil), m.RebuildableStateNamespaces...)
	return m
}

// Install 将描述符包装为 Factory 注册到 Registry。
//
// desc 不能为 nil；Manifest/ConfigSchema 在 Install 阶段即校验。重复插件名或
// 非法描述符会立即返回错误。运行中的环境不能安装新插件（先 Stop）。
func (e *Environment) Install(desc *plugin.Descriptor) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkInstallable(); err != nil {
		return err
	}
	if desc == nil {
		return errors.New("plugintest: install: nil descriptor")
	}
	name := desc.Manifest.Name
	if err := e.registry.Register(func() *plugin.Descriptor {
		return cloneDescriptor(desc)
	}); err != nil {
		if name != "" {
			return fmt.Errorf("plugintest: install %q: %w", name, err)
		}
		return fmt.Errorf("plugintest: install: %w", err)
	}
	return nil
}

// Register 向 Registry 注册插件工厂。
//
// 工厂必须返回全新 Descriptor；Manifest/ConfigSchema 在注册阶段校验。
// 运行中的环境不能注册新插件（先 Stop）。
func (e *Environment) Register(factory plugin.Factory) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkInstallable(); err != nil {
		return err
	}
	if factory == nil {
		return errors.New("plugintest: register: nil factory")
	}
	if err := e.registry.Register(factory); err != nil {
		return fmt.Errorf("plugintest: register: %w", err)
	}
	return nil
}

func (e *Environment) checkInstallable() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("plugintest: environment is closed")
	}
	if e.running {
		return errors.New("plugintest: cannot install plugins while environment is running; stop first")
	}
	return nil
}

func cloneDescriptor(desc *plugin.Descriptor) *plugin.Descriptor {
	out := *desc
	out.Manifest = cloneManifest(desc.Manifest)
	out.ConfigSchema = append([]plugin.ConfigField(nil), desc.ConfigSchema...)
	return &out
}

// Start 启动（Prepare + Activate）Host 中的所有已注册插件。
//
// 启动前会按当前完整 Registry 重新校验依赖闭包/scope/版本约束；配置按
// ConfigSchema/ValidateConfig 校验并填充默认值，失败时返回包含插件与配置
// 上下文的错误且不会留下运行中的实例。环境关闭后不能再次 Start。
func (e *Environment) Start() error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("plugintest: environment is closed")
	}
	if e.initErr != nil {
		err := e.initErr
		e.mu.Unlock()
		return err
	}
	if e.running {
		e.mu.Unlock()
		return errors.New("plugintest: environment is already started")
	}
	host := e.host
	e.mu.Unlock()
	if host == nil {
		return errors.New("plugintest: environment host is not initialized")
	}
	// 用当前完整注册表执行 HostConfig 校验（NewHost 的依赖/scope/版本校验），
	// 同时保留已创建 Host 指针，避免调用方缓存的 Host()/Engine() 失效。
	if _, err := plugin.NewHost(e.hostConfig()); err != nil {
		return fmt.Errorf("plugintest: start: %w", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	if err := host.Start(runCtx); err != nil {
		cancel()
		return fmt.Errorf("plugintest: start: %w", err)
	}
	e.mu.Lock()
	e.runCtx = runCtx
	e.runCancel = cancel
	e.running = true
	e.mu.Unlock()
	return nil
}

// Stop 停止 Host（逆序 Deactivate/Teardown）、取消本轮生命周期 context 并清除
// 实例与 matcher。可重复调用；State 数据保留，之后可再次 Start。
func (e *Environment) Stop() error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return nil
	}
	return e.stopLocked()
}

func (e *Environment) stopLocked() error {
	e.mu.Lock()
	cancel := e.runCancel
	e.runCancel = nil
	e.runCtx = nil
	e.running = false
	host := e.host
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if host == nil {
		return nil
	}
	if err := host.Stop(context.Background()); err != nil {
		return fmt.Errorf("plugintest: stop: %w", err)
	}
	return nil
}

// Reload 重载已加载插件（Host.ReloadPlugin）。
func (e *Environment) Reload(name string) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkOpen(); err != nil {
		return err
	}
	if e.host == nil {
		return errors.New("plugintest: environment host is not initialized")
	}
	if err := e.host.ReloadPlugin(e.operationContext(), name); err != nil {
		return fmt.Errorf("plugintest: reload %q: %w", name, err)
	}
	return nil
}

// ReloadConfig 校验并应用新配置重载插件（Host.ReloadPluginConfig）。
//
// raw 为 nil 表示删除该插件配置。配置校验失败或重载失败时旧配置/旧实例保持
// 生效；成功时同步 Environment 的配置快照，供后续 Stop/Start 与校验使用。
func (e *Environment) ReloadConfig(name string, raw map[string]any) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkOpen(); err != nil {
		return err
	}
	if e.host == nil {
		return errors.New("plugintest: environment host is not initialized")
	}
	var copied map[string]any
	if raw != nil {
		copied = cloneMap(raw)
	}
	if err := e.host.ReloadPluginConfig(e.operationContext(), name, copied); err != nil {
		return fmt.Errorf("plugintest: reload config %q: %w", name, err)
	}
	if e.configs == nil {
		e.configs = make(map[string]map[string]any)
	}
	if raw == nil {
		delete(e.configs, name)
	} else {
		e.configs[name] = cloneMap(raw)
	}
	return nil
}

// Disable 停用已加载插件并移除实例/matcher（Host.DisablePlugin）。
func (e *Environment) Disable(name string) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkOpen(); err != nil {
		return err
	}
	if e.host == nil {
		return errors.New("plugintest: environment host is not initialized")
	}
	if err := e.host.DisablePlugin(e.operationContext(), name); err != nil {
		return fmt.Errorf("plugintest: disable %q: %w", name, err)
	}
	return nil
}

// Enable 重新启用被停用的插件（Host.EnablePlugin）。
func (e *Environment) Enable(name string) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if err := e.checkOpen(); err != nil {
		return err
	}
	if e.host == nil {
		return errors.New("plugintest: environment host is not initialized")
	}
	if err := e.host.EnablePlugin(e.operationContext(), name); err != nil {
		return fmt.Errorf("plugintest: enable %q: %w", name, err)
	}
	return nil
}

func (e *Environment) checkOpen() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("plugintest: environment is closed")
	}
	if e.initErr != nil {
		return e.initErr
	}
	return nil
}

func (e *Environment) operationContext() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runCtx != nil {
		return e.runCtx
	}
	return context.Background()
}

// Instance 返回已加载插件实例（Host.Get）。
func (e *Environment) Instance(name string) (any, bool) {
	host := e.host
	if host == nil {
		return nil, false
	}
	return host.Get(name)
}

// Generation 返回当前 Host incarnation；未启动或已 Stop 返回 0。
func (e *Environment) Generation() plugin.Generation {
	host := e.host
	if host == nil {
		return 0
	}
	return host.Generation()
}

// DependencyStatus 返回 Host 记录的依赖注入/新旧状态快照。
func (e *Environment) DependencyStatus() []plugin.DependencyStatus {
	host := e.host
	if host == nil {
		return nil
	}
	return host.DependencyStatus()
}

// Close 幂等关闭环境：取消生命周期 context 并停止 Host（Deactivate/Teardown）。
//
// 重复调用返回第一次 Close 的结果，不会重复执行 Teardown；New 注册的
// t.Cleanup 也会调用 Close。
func (e *Environment) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.opMu.Lock()
		defer e.opMu.Unlock()
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		e.closeErr = e.stopLocked()
	})
	return e.closeErr
}

// SendMessage 向默认群聊注入一条群消息（快捷方式，等价于
// SendGroupMessage("", text)）。
func (e *Environment) SendMessage(text string) error {
	return e.SendGroupMessage("", text)
}

// SendGroupMessage 向指定群聊注入一条群消息；chatID 为空时使用默认聊天 ID。
func (e *Environment) SendGroupMessage(chatID, text string) error {
	return e.Emit(event.Event{
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: chatID, IsGroup: true},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	})
}

// SendPrivateMessage 向指定私聊注入一条私聊消息；chatID 为空时使用默认聊天 ID。
func (e *Environment) SendPrivateMessage(chatID, text string) error {
	return e.Emit(event.Event{
		Kind:     event.KindPrivateMessage,
		Chat:     event.Chat{ID: chatID, IsDM: true},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	})
}

// Emit 注入一个事件并同步执行 Engine matcher 与 Host EventReceiver 分发。
//
// account scope 由真实 Engine 处理事件（WASM 插件通过 bridge 注册 matcher），
// 不再额外调用 Host.DispatchEvent，避免同一 WASM 插件被处理两次；node/cluster
// scope 的 Host 没有 Engine，事件通过 Host.DispatchEvent 分发给 EventReceiver
// （WASM 插件），因此每个插件实例只处理一次。
//
// 调用方只需提供关心的字段：缺失的 Schema/Tenant/Platform/Account/Sender/
// Chat.ID/Kind/OccurredAt/ReceivedAt/ID/NativeID/DedupKey/Seq 会用环境账号、
// 确定性时钟与单调序列补齐。未 Start 或环境已关闭时返回错误。插件产生的
// 效果在 Emit 返回前已全部进入 Outbox；handler 错误会聚合返回。
func (e *Environment) Emit(ev event.Event) error {
	normalized, ctx, err := e.prepareEvent(ev)
	if err != nil {
		return err
	}
	ctx = engine.WithEmitter(ctx, e.outbox)
	var errs []error
	if e.engine != nil {
		if err := e.engine.Process(ctx, normalized); err != nil {
			errs = append(errs, err)
		}
	}
	// account scope 的 WASM matcher 已在 Engine 中执行；再次 Host.DispatchEvent
	// 会触发 HandlePluginEvent 造成 guest/effect 双重分发（#917）。
	if e.scope != plugin.ScopeAccount && e.host != nil {
		if err := e.host.DispatchEvent(ctx, normalized, e.outbox); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Environment) prepareEvent(ev event.Event) (event.Event, context.Context, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return event.Event{}, nil, errors.New("plugintest: environment is closed")
	}
	if e.initErr != nil {
		err := e.initErr
		e.mu.Unlock()
		return event.Event{}, nil, err
	}
	if !e.running || e.runCtx == nil {
		e.mu.Unlock()
		return event.Event{}, nil, errors.New("plugintest: environment is not started")
	}
	ctx := e.runCtx
	e.seq++
	seq := e.seq
	account := e.account
	e.mu.Unlock()

	if ev.Schema == 0 {
		ev.Schema = event.SchemaVersion
	}
	if ev.Kind == "" {
		ev.Kind = event.KindGroupMessage
	}
	if ev.Tenant == "" {
		ev.Tenant = account.Tenant
	}
	if ev.Platform == "" {
		ev.Platform = account.Platform
	}
	if ev.Account == "" {
		ev.Account = account.Account
	}
	if ev.Chat.ID == "" {
		ev.Chat.ID = defaultChatID
	}
	if ev.Sender.ID == "" {
		ev.Sender.ID = defaultSenderID
	}
	now := e.primitives.Now().UTC()
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	if ev.ReceivedAt.IsZero() {
		ev.ReceivedAt = now
	}
	if ev.Seq == 0 {
		ev.Seq = seq
	}
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("evt-%d", seq)
	}
	if ev.NativeID == "" {
		ev.NativeID = fmt.Sprintf("native-%d", seq)
	}
	if ev.DedupKey == "" {
		ev.DedupKey = event.MakeDedupKey(ev.Tenant, ev.Platform, ev.Account, ev.Chat.ID, ev.NativeID)
	}
	if err := ev.Validate(); err != nil {
		return event.Event{}, nil, fmt.Errorf("plugintest: invalid event: %w", err)
	}
	return ev, ctx, nil
}

// AssertReply 断言 Outbox 中恰好有一条文本等于 text 的回复。
func (e *Environment) AssertReply(text string) {
	e.outbox.AssertReply(text)
}

// AssertReplies 断言 Outbox 中捕获的回复文本序列与 want 完全一致。
func (e *Environment) AssertReplies(want ...string) {
	e.outbox.AssertReplies(want...)
}

// AssertNoReplies 断言 Outbox 中没有捕获到任何回复/效果。
func (e *Environment) AssertNoReplies() {
	e.outbox.AssertNoReplies()
}
