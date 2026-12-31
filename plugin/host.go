package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrLifecycleReentrant 表示在插件生命周期钩子或事件处理器内再次触发生命周期
// 操作（Disable/Reload/Enable/Stop 等）。此类调用若同步等待自身的 hook 或
// handler 排空会自死锁，因此 Host 直接返回该错误（#914）。
//
//pluginlint:allow: ErrLifecycleReentrant is an immutable sentinel error.
var ErrLifecycleReentrant = errors.New("plugin: reentrant lifecycle operation")

// strippedInvocationMarker 用于覆盖/移除传给插件 Hook/Context 回调的
// 内部 Bus/Dispatch invocation ctx 标记，同时保留所有用户 context 值（#914）。
type strippedInvocationMarker struct{}

func stripInvocationMarkers(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, busInvocationKey{}, strippedInvocationMarker{})
	ctx = context.WithValue(ctx, dispatchInvocationKey{}, strippedInvocationMarker{})
	return ctx
}

// currentGoroutineID 返回当前 goroutine 的运行时标识，用于在生命周期钩子
// 直接调用 Host 生命周期 API（包括传入新 context.Background()）时识别
// 同 goroutine 自等待，同时不误伤并发的外部生命周期调用（#914）。
func currentGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	const prefix = "goroutine "
	if n <= len(prefix) || string(buf[:len(prefix)]) != prefix {
		return 0
	}
	rest := buf[len(prefix):n]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	id, err := strconv.ParseUint(string(rest[:end]), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func (h *Host) hookActiveOnCurrentGoroutine() bool {
	if h == nil || h.hookDepth.Load() == 0 {
		return false
	}
	id := currentGoroutineID()
	if id == 0 {
		return false
	}
	h.hookMu.Lock()
	defer h.hookMu.Unlock()
	return h.hookOwners[id] > 0
}

// checkLifecycleContextReentrant 拒绝来自插件生命周期钩子/事件处理器的重入
// 调用（#914）。生命周期钩子内直接调用 Host 生命周期 API 时，无论传入
// pctx.Ctx 还是全新的 context.Background()，都返回 ErrLifecycleReentrant，
// 避免等待自己持有的 opMu。
func (h *Host) checkLifecycleContextReentrant(ctx context.Context) error {
	if h == nil {
		return nil
	}
	goID := currentGoroutineID()
	if h.hookActiveOnCurrentGoroutine() {
		return fmt.Errorf("%w: lifecycle call from active plugin hook", ErrLifecycleReentrant)
	}
	if h.bus != nil && h.bus.hasActiveGoroutine(goID) {
		if !h.bus.invocationMarkerCurrent(ctx, goID) {
			return fmt.Errorf("%w: lifecycle call from active Bus handler without current invocation context", ErrLifecycleReentrant)
		}
	}
	if h.currentGoroutineHasDispatchInvocation() {
		if !h.dispatchMarkerCurrent(ctx, goID) {
			return fmt.Errorf("%w: lifecycle call from active Dispatch handler without current invocation context", ErrLifecycleReentrant)
		}
	}
	return nil
}

// enterPluginHook 标记一个插件生命周期钩子正在执行；期间 Context 回调与
// 同 goroutine 直接发起的 Host 生命周期操作会以 ErrLifecycleReentrant 快速
// 失败（#914）。
func (h *Host) enterPluginHook() func() {
	id := currentGoroutineID()
	h.hookDepth.Add(1)
	if id != 0 {
		h.hookMu.Lock()
		if h.hookOwners == nil {
			h.hookOwners = make(map[uint64]int)
		}
		h.hookOwners[id]++
		h.hookMu.Unlock()
	}
	return func() {
		h.hookDepth.Add(-1)
		if id == 0 {
			return
		}
		h.hookMu.Lock()
		if n := h.hookOwners[id]; n <= 1 {
			delete(h.hookOwners, id)
		} else {
			h.hookOwners[id] = n - 1
		}
		h.hookMu.Unlock()
	}
}

func (h *Host) callSetupHook(pctx *Context, d *Descriptor) (any, error) {
	leave := h.enterPluginHook()
	defer leave()
	return d.Setup(pctx)
}

func (h *Host) callActivateHook(pctx *Context, d *Descriptor) error {
	leave := h.enterPluginHook()
	defer leave()
	return d.Activate(pctx)
}

func (h *Host) callReloadHook(prev any, pctx *Context, d *Descriptor) (any, error) {
	leave := h.enterPluginHook()
	defer leave()
	return d.Reload(prev, pctx)
}

func (h *Host) callDeactivateHook(pctx *Context, d *Descriptor) error {
	leave := h.enterPluginHook()
	defer leave()
	return d.Deactivate(pctx)
}

func (h *Host) callTeardownHook(pctx *Context, d *Descriptor) error {
	leave := h.enterPluginHook()
	defer leave()
	return d.Teardown(pctx)
}

// Context 是插件 Setup/Teardown 可见的窄上下文。
type Context struct {
	Ctx     context.Context
	Account *identity.AccountRef
	Scope   Scope
	// PluginName 是当前插件在 Manifest 中声明的名字。
	// Host 在 Setup/Activate/Deactivate/Teardown/Reload 构造的 Context 中都会填充；
	// 手工构造的 Context 可能为空字符串。供日志、错误信息与类型化辅助函数使用。
	PluginName string
	Emitter    effect.Emitter
	State      state.Store
	Engine     *engine.Engine
	// Services 是 Setup 时的依赖/共享服务快照。
	// 同 scope 依赖插件被 reload/disable/enable 后，这里的旧引用不会自动更新；
	// 需要持续访问时用 Context.ResolveDep 重新解析（#308）。
	Services map[string]any
	// FSM 是多步会话管理器（account scope）。
	FSM *fsm.Manager
	// Scheduler 是账号级定时任务（Activate 后启动）。
	Scheduler *scheduler.Scheduler
	// I18n 是账号级 locale bundle（只读）。
	I18n *i18n.Bundle
	// Logs 是进程内日志环形缓冲（只读）。账号 Host 拿到的是仅包含本账号条目的
	// 有界视图，node/cluster Host 看到进程级缓冲（#563）。
	Logs LogBuffer
	// Audit 写入结构化审计记录；未启用 auditlog 时是安全的空操作。
	Audit func(AuditRecord)
	// PluginNames 返回当前 Host 已启动插件名（排序，实时）。
	PluginNames func() []string
	// PluginManifests 返回当前 Host scope 内已注册插件的 Manifest（含已停用），
	// 按名称排序；用于 /plugin info 等只读展示。未接线时为 nil，调用方需判空。
	PluginManifests func() []Manifest
	// ReloadPlugin 重新 Setup/Activate 一个同 scope 插件（运行期）。
	ReloadPlugin func(name string) error
	// DisablePlugin 停用一个同 scope 插件并移除其 matcher。
	DisablePlugin func(name string) error
	// EnablePlugin 重新启用一个被停用的同 scope 插件。
	EnablePlugin func(name string) error
	// Config 是 plugins.<name> 经 ConfigSchema 校验、填充缺省值后的配置（已展开环境变量）。
	// 未声明 ConfigSchema 时是原始配置的透传。map 形状为 map[string]any（YAML 解码结果）。
	Config map[string]any
	// Bus 是 Host 级事件总线；HostConfig.Bus 未配置时为 nil。
	// 插件可在 Setup/Activate 中订阅内置生命周期事件（TopicPluginLoaded 等），
	// 也可以自定义主题；Teardown 后该插件的订阅会被 Host 自动退订。
	Bus *Bus
	// Logger 是插件日志器；未配置时为 slog.Default()。
	Logger *slog.Logger
	// Clock/Random/IDGenerator 是注入的时间、随机与 ID 原语（#441）；
	// 缺省使用真实实现，既有插件不受影响。
	Clock       clock.Clock
	Random      clock.Random
	IDGenerator clock.IDGenerator

	// Metrics 注册插件命名空间内的 Prometheus 指标（可选、nil-safe；#426）。
	Metrics *MetricsRegistrar
	// Health 上报当前插件实例的结构化健康状态（可选、nil-safe；#426）。
	Health *HealthRegistrar
	// DoctorChecks 注册插件 doctor 检查（可选、nil-safe；#426）。
	DoctorChecks *DoctorRegistrar
	// AdminRoutes 注册受 RBAC 保护的插件 admin 路由（可选、nil-safe；#426）。
	AdminRoutes *AdminRouteRegistrar
	// AITools 注册/注销当前插件暴露给 builtin/ai 的工具（可选、nil-safe；#435）。
	// 注册随当前生命周期会话暂存并原子提交/回滚；Disable/Teardown 自动移除并
	// 取消进行中的工具调用。
	AITools *AIToolRegistrar

	// Generation 是当前 Host incarnation；0 表示未知。
	Generation Generation
	// Generations 记录 Services 中跨 scope 依赖注入时的 generation。
	Generations map[string]Generation
	// Resolver 允许运行期重新解析跨 scope 依赖。
	Resolver Resolver

	depScopes    map[string]Scope
	declaredDeps map[string]bool
	commandState *commandRegistrationState
	// depRevisions 记录同 scope 依赖注入时的实例 revision（#308）。
	// Host generation 只在 Prepare 时变化，同 incarnation 内的 reload 不会改变它，
	// 因此同 scope 依赖是否被替换只能按实例 revision 判断。
	depRevisions map[string]uint64
	// host 是构造该 Context 的 Host；同 scope 依赖的运行期重解析需要它（#308）。
	host *Host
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
	// Logs 是进程内日志环形缓冲（只读）；账号 Host 注入按账号隔离的视图（#563）。
	Logs LogBuffer
	// Config 是 per-plugin 配置（plugins.<name>）。
	//
	// 配置层的保留键 "enabled"（用于显式停用插件）不受 ConfigSchema 的未知键
	// 校验影响，并会原样出现在 Context.Config 中。
	Config map[string]map[string]any
	// Services 是注入到所有插件 Context.Services 的共享服务（如平台适配器）。
	Services map[string]any
	// Disabled 列出显式禁用的插件名。
	Disabled map[string]bool
	// Logger 是插件日志器；默认 slog.Default()。
	Logger *slog.Logger
	// Bus 是可选的进程内事件总线；为 nil 时 Context.Bus 为 nil，Host 不发布事件。
	Bus *Bus
	// Resolver 解析更宽 scope 的依赖（如 Account 依赖 Node/Cluster）。
	Resolver Resolver
	// SetupTimeout 限制单个 Setup/Activate；<=0 表示不限制，默认 10s。
	SetupTimeout time.Duration
	// Primitives 是注入的时间/随机/ID 原语（#441）；缺省字段补齐为真实实现。
	Primitives clock.Source
	// Extensions 是共享的插件扩展注册表（#426）；nil 时 Host 自建独立注册表，
	// 可通过 Host.Extensions() 接入 control/doctor。
	Extensions *ExtensionRegistry
	// AITools 是可选的共享插件 AI 工具目录（#435）；nil 时 Host 自建，
	// 也可通过 Services[ServiceAITools] 注入同一实例。
	AITools *coreai.ToolHub
	// AIToolCatalogs 是父级 AI 工具目录（例如 node/cluster 共享目录，#631）。
	// 仅当 AITools/Services 未注入时生效：Host 自建本地目录并只读聚合这些
	// 父目录，账号本地工具因此保持隔离，同时 node/cluster 工具对账号 AI 可见。
	AIToolCatalogs []*coreai.ToolHub
}

// hostRegistrationSeq 为每个 Host 生成进程内唯一的注册分组命名空间。
// 不同 Host 共享同一 Engine 时，同名插件（例如两个账号都运行 ping）必须
// 拥有互不影响的 matcher 分组。
//
//pluginlint:allow: hostRegistrationSeq is process-local framework state for Host registration namespaces.
var hostRegistrationSeq atomic.Uint64

// Host 管理某个 scope 下的插件实例。
type Host struct {
	cfg HostConfig

	// timeoutCtx allows package tests to inject a controllable timeout context.
	timeoutCtx func(context.Context, time.Duration) (context.Context, context.CancelFunc)

	// opMu 串行化 Host 生命周期变更（Prepare/Activate/Stop/
	// Reload/Disable/Enable），防止并发调用在同一 Engine 注册组、
	// 实例表与 Bus 代次上交错而产生重复 matcher/订阅或残留实例。
	opMu sync.Mutex

	mu         sync.Mutex
	hostID     uint64
	instances  map[string]any
	descs      map[string]*Descriptor
	configs    map[string]map[string]any
	order      []string
	active     []string
	prepared   bool
	activated  bool
	generation Generation
	deps       map[string]depRecord
	disabled   map[string]bool
	// revisions 记录每个插件实例的安装代次（#308）。
	// 同 scope 依赖 reload 后 generation 不变，但 revision 递增；
	// 它只用于判断注入引用是否已经过期，不对外暴露。
	revisions map[string]uint64

	// bus 是带本 Host 前缀的总线视图；每个插件再从它派生 owner 视图，
	// Teardown 时按 owner 退订。cfg.Bus 为 nil 时 bus 也为 nil。
	bus *Bus
	// lateSetups 记录已超时但 Setup goroutine 仍在运行的插件（#281）。
	// 在它真正退出前禁止 Reload/Enable，避免旧 goroutine 注册到新代次。
	lateSetups map[string]bool
	// onLateSetupClear 是内部测试钩子：迟到 goroutine 完成清理后收到插件名。
	onLateSetupClear func(string)

	// busEpochs 记录每个插件分配过的 Bus 订阅代次（#358）。
	// 失败的原位 Reload/超时 Setup 只封闭本次新代次的订阅；teardown 时封闭
	// 该插件的全部历史代次，阻止已拆除实例的迟到 goroutine 继续订阅。
	busEpochs   map[string][]uint64
	busEpochSeq uint64

	// primitives 是 Host 级时间/随机/ID 原语（#441）。
	primitives clock.Source

	// hookDepth 记录当前正在执行的插件生命周期钩子数量；hookOwners 记录
	// 执行钩子的 goroutine 以便精确识别同 goroutine 的直接重入调用（#914）。
	hookDepth  atomic.Int32
	hookMu     sync.Mutex
	hookOwners map[uint64]int
	// dispatchActive 记录按插件名索引的在途 DispatchEvent 调用；拆除实例前
	// 必须等待其排空（#914）。dispatchQuiescing 标记正在排空/拆除的插件名。
	dispatchActive    map[string]map[*dispatchInvocation]struct{}
	dispatchQuiescing map[string]bool
	// dispatchStacks 按 goroutine 记录嵌套 DispatchEvent invocation 栈，用于
	// 校验调用方 context 标记确实属于当前在途 invocation（#914）。
	dispatchStacks map[uint64][]*dispatchInvocation

	// extensions/extSessions 保存插件扩展注册表与当前生命周期会话（#426）；
	// 会话按 opMu 串行发布/关闭，健康上报按会话锁 + 注册表锁更新。
	extensions  *ExtensionRegistry
	extSessions map[string]*extensionSession
	// aiTools 是 Host 作用域的插件 AI 工具目录（#435）。
	aiTools *coreai.ToolHub
}

type depRecord struct {
	plugin  string
	name    string
	scope   Scope
	gen     Generation
	rev     uint64
	present bool
}

type hostHooks struct {
	timeoutCtx func(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

// NewHost 创建并校验 Host。
func NewHost(cfg HostConfig) (*Host, error) {
	return newHostWithHooks(cfg, hostHooks{})
}

func newHostWithHooks(cfg HostConfig, hooks hostHooks) (*Host, error) {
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
	// #362：依赖版本只校验有效可加载闭包，HostConfig.Disabled 中被禁用的
	// 插件及指向它们的依赖边不阻止 Host 创建。
	if err := cfg.Registry.validateDeps(cfg.Disabled); err != nil {
		return nil, err
	}
	timeoutCtx := hooks.timeoutCtx
	if timeoutCtx == nil {
		timeoutCtx = context.WithTimeout
	}
	primitives := clock.Normalize(cfg.Primitives)
	extensions := cfg.Extensions
	if extensions == nil {
		extensions = NewExtensionRegistry()
	}
	aiTools := cfg.AITools
	if aiTools == nil {
		if hub, ok := cfg.Services[ServiceAITools].(*coreai.ToolHub); ok && hub != nil {
			aiTools = hub
		}
	}
	if aiTools == nil {
		aiTools = coreai.NewToolHubWithParents(cfg.AIToolCatalogs...)
	}
	h := &Host{
		cfg:               cfg,
		timeoutCtx:        timeoutCtx,
		primitives:        primitives,
		hostID:            hostRegistrationSeq.Add(1),
		instances:         make(map[string]any),
		descs:             make(map[string]*Descriptor),
		configs:           make(map[string]map[string]any),
		deps:              make(map[string]depRecord),
		disabled:          cloneBoolMap(cfg.Disabled),
		revisions:         make(map[string]uint64),
		lateSetups:        make(map[string]bool),
		busEpochs:         make(map[string][]uint64),
		dispatchActive:    make(map[string]map[*dispatchInvocation]struct{}),
		dispatchQuiescing: make(map[string]bool),
		dispatchStacks:    make(map[uint64][]*dispatchInvocation),
		extensions:        extensions,
		extSessions:       make(map[string]*extensionSession),
		aiTools:           aiTools,
	}
	if cfg.Bus != nil {
		// 每个 Host 用独立 owner 前缀派生总线视图：多个 Host 共享同一总线时，
		// 同名插件（如账号级的 ping）的订阅互不影响。generation 序列只保证唯一性，
		// 这里不复用它的世代语义。
		h.bus = cfg.Bus.withOwner("host-" + nextGeneration().String())
	}
	return h, nil
}

// Bus 返回 Host 使用的根事件总线；未配置时返回 nil。
func (h *Host) Bus() *Bus {
	if h == nil {
		return nil
	}
	return h.cfg.Bus
}

// Extensions 返回本 Host 使用的插件扩展注册表（#426）。
//
// HostConfig.Extensions 未配置时返回 Host 自建的注册表，因此直接把
// host.Extensions() 传给 control.Config/doctor.Input 也可工作。
func (h *Host) Extensions() *ExtensionRegistry {
	if h == nil {
		return nil
	}
	return h.extensions
}

// AITools 返回本 Host 的插件 AI 工具目录（#435）。
//
// HostConfig.AITools 或 Services[ServiceAITools] 未配置时返回 Host 自建实例，
// 生命周期（Setup/Reload/Disable/Teardown）提交与清理由 Host 管理。
func (h *Host) AITools() *coreai.ToolHub {
	if h == nil {
		return nil
	}
	return h.aiTools
}

// busFor 返回某个插件的总线视图（订阅时自动按插件名归属）。
func (h *Host) busFor(name string) *Bus {
	if h == nil || h.bus == nil {
		return nil
	}
	return h.bus.withOwner(name)
}

// busForEpoch 返回绑定特定订阅代次的插件总线视图（#358）。
func (h *Host) busForEpoch(name string, epoch uint64) *Bus {
	b := h.busFor(name)
	if b == nil || epoch == 0 {
		return b
	}
	return b.withEpoch(epoch)
}

// beginBusEpoch 为插件的一次生命周期尝试分配新的 Bus 订阅代次（#358）。
func (h *Host) beginBusEpoch(name string) uint64 {
	if h == nil || h.bus == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.busEpochSeq++
	if h.busEpochs == nil {
		h.busEpochs = make(map[string][]uint64)
	}
	h.busEpochs[name] = append(h.busEpochs[name], h.busEpochSeq)
	return h.busEpochSeq
}

// closeBusEpoch 封闭插件某个订阅代次并移除该代已有订阅（#358）。
func (h *Host) closeBusEpoch(name string, epoch uint64) {
	if h == nil || h.bus == nil || epoch == 0 {
		return
	}
	h.bus.closeOwnerEpoch(name, epoch)
}

// retireBusEpochsExcept 在替换实例成功后关闭旧实例遗留的 Bus 代次订阅，
// 仅保留本次原位重载尝试的 epoch（#914）。同实例幂等重载不调用，以保留订阅。
func (h *Host) retireBusEpochsExcept(name string, keep uint64) {
	if h == nil || name == "" {
		return
	}
	h.mu.Lock()
	epochs := append([]uint64(nil), h.busEpochs[name]...)
	kept := make([]uint64, 0, 1)
	for _, epoch := range epochs {
		if epoch == keep {
			kept = append(kept, epoch)
		}
	}
	if len(kept) == 0 {
		delete(h.busEpochs, name)
	} else {
		h.busEpochs[name] = kept
	}
	h.mu.Unlock()
	for _, epoch := range epochs {
		if epoch == keep {
			continue
		}
		h.closeBusEpoch(name, epoch)
	}
}

// pluginDrainError 表示拆除前的事件处理器排空失败；调用方据此中止拆除并
// 保留存活实例（#914）。Unwrap 暴露底层 context 错误。
type pluginDrainError struct {
	name  string
	stage string
	err   error
}

func (e *pluginDrainError) Error() string {
	return fmt.Sprintf("plugin: wait %s handlers for %q: %v", e.stage, e.name, e.err)
}

func (e *pluginDrainError) Unwrap() error { return e.err }

func isPluginDrainError(err error) bool {
	var target *pluginDrainError
	return errors.As(err, &target)
}

// beginPluginDrain 暂停指定插件的新 DispatchEvent/Bus 投递，为拆除或原位
// 重载替换做准备（#914）。必须与 abortPluginDrain 或 finishPluginDrain 配对。
func (h *Host) beginPluginDrain(name string) {
	if h == nil || name == "" {
		return
	}
	h.mu.Lock()
	if h.dispatchQuiescing == nil {
		h.dispatchQuiescing = make(map[string]bool)
	}
	h.dispatchQuiescing[name] = true
	h.mu.Unlock()
	if h.bus != nil {
		h.bus.beginOwnerDrain(name)
	}
}

// waitPluginDrain 等待指定插件的在途 DispatchEvent 与 Bus handler 全部退出。
func (h *Host) waitPluginDrain(ctx context.Context, name string) error {
	if err := h.waitDispatchIdle(ctx, name); err != nil {
		return &pluginDrainError{name: name, stage: "dispatch", err: err}
	}
	if h.bus != nil {
		if err := h.bus.waitOwnerIdle(ctx, name); err != nil {
			return &pluginDrainError{name: name, stage: "bus", err: err}
		}
	}
	return nil
}

// abortPluginDrain 撤销排空暂停并恢复原有订阅/分发（#914）。
func (h *Host) abortPluginDrain(name string) {
	if h == nil || name == "" {
		return
	}
	h.mu.Lock()
	delete(h.dispatchQuiescing, name)
	h.mu.Unlock()
	if h.bus != nil {
		h.bus.abortOwnerDrain(name)
	}
}

// finishPluginDrain 在排空成功后永久退订插件 Bus 归属并封闭历史代次（#914）。
func (h *Host) finishPluginDrain(name string) {
	if h == nil || name == "" {
		return
	}
	h.mu.Lock()
	epochs := append([]uint64(nil), h.busEpochs[name]...)
	h.mu.Unlock()
	if h.bus != nil {
		h.bus.finishOwnerDrain(name, epochs)
	}
}

// drainPlugin 排空并永久关闭指定插件的 Bus 投递；失败时回滚暂停并保持实例
// 可用（#914）。
func (h *Host) drainPlugin(ctx context.Context, name string) error {
	h.beginPluginDrain(name)
	if err := h.waitPluginDrain(ctx, name); err != nil {
		h.abortPluginDrain(name)
		return err
	}
	h.finishPluginDrain(name)
	return nil
}

// drainPlugins 批量排空多个插件，任一失败则整体回滚暂停（#914）。
func (h *Host) drainPlugins(ctx context.Context, names []string) error {
	unique := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		unique = append(unique, name)
	}
	for _, name := range unique {
		h.beginPluginDrain(name)
	}
	for _, name := range unique {
		if err := h.waitPluginDrain(ctx, name); err != nil {
			for _, n := range unique {
				h.abortPluginDrain(n)
			}
			return err
		}
	}
	for _, name := range unique {
		h.finishPluginDrain(name)
	}
	return nil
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
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	return h.prepare(ctx)
}

func (h *Host) prepare(ctx context.Context) error {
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
	h.deps = make(map[string]depRecord)
	h.mu.Unlock()

	names, err := h.orderNames()
	if err != nil {
		h.reset()
		return err
	}
	// #306：Prepare 也校验必选依赖闭包，口径与 Enable/Reload 一致。
	available := make(map[string]bool, len(names))
	for _, name := range names {
		available[name] = true
	}
	for _, name := range names {
		if err := h.checkRequiredClosure(name, available, nil); err != nil {
			h.reset()
			return err
		}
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
		h.bumpRevisionLocked(name)
		h.mu.Unlock()
		started = append(started, name)
	}
	h.mu.Lock()
	h.order = started
	h.mu.Unlock()
	// 整批 Setup 成功后再发布 loaded 事件：此前的失败会回滚全部实例，
	// 提前发布会让订阅者看到随后被拆除的插件。
	for _, name := range started {
		h.publishLoaded(ctx, name)
	}
	return nil
}

// Activate 按依赖顺序激活已 Prepare 的插件。
func (h *Host) Activate(ctx context.Context) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	return h.activate(ctx)
}

func (h *Host) activate(ctx context.Context) error {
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
				_ = h.teardown(context.Background(), order, false)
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

// Start 等价于 Prepare + Activate；同一 Host 上的生命周期变更整体串行化。
func (h *Host) Start(ctx context.Context) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	if err := h.prepare(ctx); err != nil {
		return err
	}
	return h.activate(ctx)
}

// checkRequiredClosure 校验 name 及其传递必选依赖在 available 中可满足。
//
// #306：必选依赖闭包必须在"已加载且已启用"的集合内闭合，Prepare、EnablePlugin
// 与 ReloadPlugin 共用这一入口，避免出现"依赖被停用后仍能启动依赖方"的窗口。
//
// available 是同 scope 可注入插件的集合：Prepare 传本次将要 Setup 的名单，
// Enable/Reload 传 Host 的实时快照。更宽 scope 的必选依赖必须能被 Resolver
// 解析。可选依赖完全不参与校验：缺失、被禁用或未启动都只表示"不会被注入"，
// 插件仍照常启动（#180）。
func (h *Host) checkRequiredClosure(name string, available map[string]bool, disabled map[string]bool) error {
	return h.walkRequiredClosure(name, name, available, disabled, map[string]bool{name: true})
}

func (h *Host) walkRequiredClosure(root, name string, available, disabled map[string]bool, seen map[string]bool) error {
	for _, dep := range h.cfg.Registry.dependencies(name).required {
		dm, ok := h.cfg.Registry.Manifest(dep.Name)
		if !ok {
			return fmt.Errorf("plugin %s: missing required dependency %q", root, dep.Name)
		}
		if dm.Scope == h.cfg.Scope {
			if !available[dep.Name] {
				if disabled[dep.Name] {
					return fmt.Errorf("plugin %s: required dependency %q is disabled; enable %q first", root, dep.Name, dep.Name)
				}
				return fmt.Errorf("plugin %s: required dependency %q is not loaded; start or enable %q first", root, dep.Name, dep.Name)
			}
			if seen[dep.Name] {
				continue
			}
			seen[dep.Name] = true
			if err := h.walkRequiredClosure(root, dep.Name, available, disabled, seen); err != nil {
				return err
			}
			continue
		}
		if h.cfg.Resolver == nil {
			return fmt.Errorf("plugin %s: required dependency %q (%s) needs a %s scope resolver", root, dep.Name, dm.Scope, dm.Scope)
		}
		if _, ok := h.cfg.Resolver.Resolve(dm.Scope, dep.Name); !ok {
			return fmt.Errorf("plugin %s: required dependency %q (%s) is not started; start it first", root, dep.Name, dm.Scope)
		}
	}
	return nil
}

// loadedLocked 返回当前"已加载且未停用"的同 scope 插件集合；调用方必须持有 h.mu。
func (h *Host) loadedLocked() map[string]bool {
	out := make(map[string]bool, len(h.descs))
	for name := range h.descs {
		if h.disabled[name] {
			continue
		}
		out[name] = true
	}
	return out
}

// bumpRevisionLocked 在安装新实例时递增插件 revision；调用方必须持有 h.mu（#308）。
func (h *Host) bumpRevisionLocked(name string) uint64 {
	h.revisions[name]++
	return h.revisions[name]
}

// revision 返回插件实例当前的安装代次；从未安装过时返回 0/false（#308）。
func (h *Host) revision(name string) (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rev, ok := h.revisions[name]
	return rev, ok
}

func (h *Host) registrationGroup(name string) string {
	return fmt.Sprintf("host-%d/%s", h.hostID, name)
}

// schedulerPrefix 返回插件在 Host 调度器中的任务命名空间前缀（#546）。
//
// 插件通过 Context.Scheduler 注册任务时使用 "<plugin>/..." 命名约定；
// 正常 teardown、失败 Setup 回滚、超时迟到清理与 reload 回滚共用该前缀，
// 避免误删同一调度器上其它插件命名空间的任务。
func (h *Host) schedulerPrefix(name string) string {
	return name + "/"
}

// removeSchedulerJobs 清理插件命名空间内的全部调度任务。
func (h *Host) removeSchedulerJobs(name string) {
	if h == nil || h.cfg.Scheduler == nil || name == "" {
		return
	}
	h.cfg.Scheduler.RemoveByPrefix(h.schedulerPrefix(name))
}

// snapshotSchedulerJobs 记录一次 Setup/Reload 尝试开始前插件命名空间内已存在
// 的活动任务；失败/超时回滚只删除本次尝试新增的任务，保留旧实例仍在工作的
// 定时任务（#546）。
func (h *Host) snapshotSchedulerJobs(name string) map[string]struct{} {
	if h == nil || h.cfg.Scheduler == nil || name == "" {
		return nil
	}
	prefix := h.schedulerPrefix(name)
	keep := make(map[string]struct{})
	for _, jobName := range h.cfg.Scheduler.Jobs() {
		if strings.HasPrefix(jobName, prefix) {
			keep[jobName] = struct{}{}
		}
	}
	return keep
}

// removeNewSchedulerJobs 删除插件命名空间中不在 keep 快照内的任务。
func (h *Host) removeNewSchedulerJobs(name string, keep map[string]struct{}) {
	if h == nil || h.cfg.Scheduler == nil || name == "" {
		return
	}
	prefix := h.schedulerPrefix(name)
	for _, jobName := range h.cfg.Scheduler.Jobs() {
		if !strings.HasPrefix(jobName, prefix) {
			continue
		}
		if _, ok := keep[jobName]; ok {
			continue
		}
		h.cfg.Scheduler.Remove(jobName)
	}
}

// scopedEngine 返回绑定到指定插件当前注册代次的 Engine 视图。
func (h *Host) scopedEngine(name string) *engine.Engine {
	if h == nil || h.cfg.Engine == nil {
		return nil
	}
	return h.cfg.Engine.ScopedRegistration(h.registrationGroup(name), name)
}

// beginRegistrationEngine 为插件开启新的注册代次并返回独立视图。
func (h *Host) beginRegistrationEngine(name string) *engine.Engine {
	if h == nil || h.cfg.Engine == nil {
		return nil
	}
	group := h.registrationGroup(name)
	return h.cfg.Engine.BeginScopedRegistration(group, name)
}

func (h *Host) setupPlugin(ctx context.Context, name string, d *Descriptor) (any, error) {
	if err := h.validatePluginConfig(name, d); err != nil {
		return nil, err
	}
	busEpoch := h.beginBusEpoch(name)
	regEngine := h.beginRegistrationEngine(name)
	session := h.newExtensionSession(name, false)
	pctx := h.contextForEngine(ctx, name, regEngine, session)
	// #546：失败/超时的 Setup 必须回滚本次尝试注册的调度任务；保存尝试开始前
	// 的活动任务快照，只删除本次新增项，避免误删同前缀的其它存活任务。
	baseJobs := h.snapshotSchedulerJobs(name)
	if h.cfg.SetupTimeout <= 0 {
		inst, err := h.callSetupHook(pctx, d)
		if err != nil {
			session.close(false)
			h.invalidateSetup(name)
			h.closeBusEpoch(name, busEpoch)
			h.removeNewSchedulerJobs(name, baseJobs)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		if err := h.commitExtensionSession(name, session); err != nil {
			session.close(false)
			h.invalidateSetup(name)
			h.removeNewSchedulerJobs(name, baseJobs)
			h.discardEpochInstance(name, busEpoch, nil, inst, false)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		return inst, nil
	}
	timeoutCtx, cancel := h.timeoutCtx(pctx.Ctx, h.cfg.SetupTimeout)
	defer cancel()
	pctx.Ctx = timeoutCtx
	type result struct {
		inst any
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		inst, err := h.callSetupHook(pctx, d)
		ch <- result{inst: inst, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			session.close(false)
			h.invalidateSetup(name)
			h.closeBusEpoch(name, busEpoch)
			h.removeNewSchedulerJobs(name, baseJobs)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, r.err)
		}
		if err := h.commitExtensionSession(name, session); err != nil {
			session.close(false)
			h.invalidateSetup(name)
			h.removeNewSchedulerJobs(name, baseJobs)
			h.discardEpochInstance(name, busEpoch, nil, r.inst, false)
			return nil, fmt.Errorf("plugin: setup %q: %w", name, err)
		}
		return r.inst, nil
	case <-timeoutCtx.Done():
		// #281/#358/#426/#546：关闭本次注册代次、清理已注册 matcher/扩展与
		// 调度任务，并封闭本代 Bus 订阅；仍在运行的 Setup goroutine 的迟到
		// 调度注册会在其退出后清理，且在清理完成前阻止重试。
		session.close(false)
		h.invalidateSetup(name)
		h.closeBusEpoch(name, busEpoch)
		h.removeNewSchedulerJobs(name, baseJobs)
		h.fenceLateSetup(name)
		go func() {
			r := <-ch
			// 迟到 Setup 可能已经在新 epoch 注册并运行 Bus handler：#914
			// 必须先排空该 epoch 再关闭半成品实例，最后才解除 late setup fence。
			h.discardEpochInstance(name, busEpoch, nil, r.inst, true)
			h.removeNewSchedulerJobs(name, baseJobs)
			h.clearLateSetup(name)
		}()
		return nil, fmt.Errorf("plugin: setup %q: %w", name, timeoutCtx.Err())
	}
}

func closeInstance(inst any) {
	if inst == nil {
		return
	}
	if closer, ok := inst.(io.Closer); ok {
		_ = closer.Close()
	}
}

// commitExtensionSession 原子发布会话注册并关闭被替换的旧会话（#426）。
func (h *Host) commitExtensionSession(name string, session *extensionSession) error {
	if session == nil {
		return nil
	}
	if h.extSessions == nil {
		h.extSessions = make(map[string]*extensionSession)
	}
	prev := h.extSessions[name]
	prevLocked := prev != nil && prev != session
	if prevLocked {
		// 持有旧会话锁跨越发布过程：旧上下文并发的 AI 工具/健康变更要么在
		// 发布前完成并被新会话合并，要么在链接后继/关闭后转交当前会话，不能
		// 用旧快照覆盖新注册（#913）。
		prev.mu.Lock()
	}
	if err := session.commit(); err != nil {
		if prevLocked {
			prev.mu.Unlock()
		}
		return err
	}
	h.extSessions[name] = session
	if prevLocked {
		newToken := session.healthToken
		if !prev.closed {
			if prev.healthToken == newToken {
				// Setup→Activate 或同实例重载：旧实例持有的 Health 句柄继续有效，
				// 通过后继会话落到当前生效注册（#426）。
				prev.successor = session
			} else {
				prev.closed = true
				prev.committed = false
			}
		}
		prev.mu.Unlock()
	}
	return nil
}

// removeExtensionSession 立即移除插件的生效扩展，防止拆除后路由/指标继续命中（#426）。
func (h *Host) removeExtensionSession(name string) {
	session := h.extSessions[name]
	if session == nil {
		return
	}
	session.close(true)
	delete(h.extSessions, name)
}

// invalidateSetup 让一次失败/超时 Setup 的注册全部失效（#281）。
//
// #531：插件显式 .Group(<name>) 只设置公开标签，所有 matcher 的注册键都
// 属于本 Host 的 registrationGroup 命名空间；这里只能关闭/移除本 Host 的
// 键，不能按公开插件名清理，否则会误删共享 Engine 上其它 Host 的 matcher。
func (h *Host) invalidateSetup(name string) {
	if h.cfg.Engine == nil {
		return
	}
	group := h.registrationGroup(name)
	h.cfg.Engine.CloseRegistrationGroup(group)
	h.cfg.Engine.RemoveGroup(group)
}

func (h *Host) fenceLateSetup(name string) {
	h.mu.Lock()
	h.lateSetups[name] = true
	h.mu.Unlock()
}

func (h *Host) clearLateSetup(name string) {
	h.mu.Lock()
	delete(h.lateSetups, name)
	hook := h.onLateSetupClear
	h.mu.Unlock()
	if hook != nil {
		hook(name)
	}
}

// validatePluginConfig 在 Setup 之前按 Descriptor.ConfigSchema 校验 plugins.<name>。
//
// 校验结果（含缺省值）写入 Host 的配置快照，之后 contextFor 会用它构造
// Context.Config，因此插件看到的一定是已校验的配置。未声明 schema 时不校验，
// 原样透传配置层数据。
func (h *Host) validatePluginConfig(name string, d *Descriptor) error {
	raw := h.cfg.Config[name]
	cfg, err := pluginConfigFor(name, d, raw)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.configs[name] = cfg
	h.mu.Unlock()
	return nil
}

// pluginConfigFor 计算插件配置的校验结果；无 schema 且无 ValidateConfig 时保持原始透传。
func pluginConfigFor(name string, d *Descriptor, raw map[string]any) (map[string]any, error) {
	hasSchema := d != nil && len(d.ConfigSchema) > 0
	validator := (func(map[string]any) error)(nil)
	if d != nil {
		validator = d.ValidateConfig
	}
	if !hasSchema && validator == nil {
		return raw, nil
	}
	var cfg map[string]any
	if hasSchema {
		// "enabled" 等配置层保留键由 ValidateConfig 统一放行；除非 schema 显式声明，
		// 否则不参与未知键校验，但会原样保留给插件读取。
		var err error
		cfg, err = ValidateConfig(d.ConfigSchema, raw)
		if err != nil {
			return nil, fmt.Errorf("plugin: config %q: %w", name, err)
		}
	} else {
		cfg = cloneRawConfig(raw)
	}
	if validator != nil {
		if err := validator(cfg); err != nil {
			return nil, fmt.Errorf("plugin: config %q: %w", name, err)
		}
	}
	return cfg, nil
}

// snapshotPluginConfig 刷新插件配置快照但不提交；调用方在生命周期操作成功后保留。
func (h *Host) snapshotPluginConfig(name string, d *Descriptor) (map[string]any, error) {
	raw := map[string]any(nil)
	h.mu.Lock()
	if h.cfg.Config != nil {
		raw = h.cfg.Config[name]
	}
	h.mu.Unlock()
	return pluginConfigFor(name, d, raw)
}

// publish 向 Host 总线同步发布事件；未配置总线时是空操作。
func (h *Host) publish(ctx context.Context, topic string, payload any) {
	if h == nil || h.cfg.Bus == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := h.cfg.Bus.Publish(ctx, topic, payload); err != nil {
		h.cfg.Logger.Warn("plugin: event delivery failed", "topic", topic, "error", err)
	}
}

func (h *Host) publishLoaded(ctx context.Context, name string) {
	if h == nil || h.cfg.Bus == nil {
		return
	}
	event := LoadedEvent{Name: name, Scope: h.cfg.Scope, Generation: h.Generation()}
	if m, ok := h.cfg.Registry.Manifest(name); ok {
		event.Version = m.Version
	}
	h.publish(ctx, TopicPluginLoaded, event)
}

func (h *Host) publishDisabled(ctx context.Context, name, reason string) {
	if h == nil || h.cfg.Bus == nil {
		return
	}
	event := DisabledEvent{Name: name, Scope: h.cfg.Scope, Generation: h.Generation(), Reason: reason}
	h.publish(ctx, TopicPluginDisabled, event)
}

func (h *Host) publishReloaded(ctx context.Context, name string, inPlace bool) {
	if h == nil || h.cfg.Bus == nil {
		return
	}
	event := ReloadedEvent{Name: name, Scope: h.cfg.Scope, Generation: h.Generation(), InPlace: inPlace}
	if m, ok := h.cfg.Registry.Manifest(name); ok {
		event.Version = m.Version
	}
	h.publish(ctx, TopicPluginReloaded, event)
}

// publishDependencyChanged 为每个仍加载的依赖方发布一条 TopicPluginDependencyChanged（#308）。
//
// 同 scope 依赖在 Setup 时一次性注入到 Context.Services；依赖插件被 reload、
// disable 或重新 enable 后，已捕获的引用不再指向当前实例。必选依赖方会在操作
// 入口被拒绝（checkDependentsLocked），可选依赖方不受阻止，因此必须显式通知：
// 依赖方按事件里的 Plugin 字段过滤自己，然后用 Context.ResolveDep 重新解析。
// present=false 表示依赖已不可用（disable / reload 失败）。即使未配置事件总线，
// 也会记录一条日志，避免依赖变化对运维完全不可见。
func (h *Host) publishDependencyChanged(ctx context.Context, name string, present bool, reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	generation := h.generation
	dependents := make([]string, 0, len(h.descs))
	for other := range h.descs {
		if other != name {
			dependents = append(dependents, other)
		}
	}
	h.mu.Unlock()

	// 注册表查询放在 Host 锁之外，避免与 Registry 锁交叉。
	var notified []string
	for _, other := range dependents {
		if !h.dependsOn(other, name) {
			continue
		}
		notified = append(notified, other)
		if h.cfg.Bus == nil {
			continue
		}
		event := DependencyChangedEvent{
			Plugin:     other,
			Name:       name,
			Scope:      h.cfg.Scope,
			Generation: generation,
			Present:    present,
			Reason:     reason,
		}
		h.publish(ctx, TopicPluginDependencyChanged, event)
	}
	if len(notified) > 0 {
		h.cfg.Logger.Info("plugin: dependency changed; dependents should refresh references",
			"dependency", name, "dependents", notified, "present", present, "reason", reason)
	}
}

// dependsOn 报告 dependent 是否声明了对 name 的依赖（必选或可选）。
func (h *Host) dependsOn(dependent, name string) bool {
	for _, dep := range h.cfg.Registry.dependencies(dependent).all() {
		if dep.Name == name {
			return true
		}
	}
	return false
}

func (h *Host) activatePlugin(ctx context.Context, name string, d *Descriptor) error {
	if d.Activate == nil {
		return nil
	}
	regEngine := h.beginRegistrationEngine(name)
	session := h.newExtensionSession(name, true)
	pctx := h.contextForEngine(ctx, name, regEngine, session)
	if h.cfg.SetupTimeout <= 0 {
		if err := h.callActivateHook(pctx, d); err != nil {
			session.close(false)
			h.removeSchedulerJobs(name)
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		if err := h.commitExtensionSession(name, session); err != nil {
			session.close(false)
			h.removeSchedulerJobs(name)
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		return nil
	}
	timeoutCtx, cancel := h.timeoutCtx(pctx.Ctx, h.cfg.SetupTimeout)
	defer cancel()
	pctx.Ctx = timeoutCtx
	ch := make(chan error, 1)
	go func() { ch <- h.callActivateHook(pctx, d) }()
	select {
	case err := <-ch:
		if err != nil {
			session.close(false)
			h.removeSchedulerJobs(name)
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		if err := h.commitExtensionSession(name, session); err != nil {
			session.close(false)
			h.removeSchedulerJobs(name)
			return fmt.Errorf("plugin: activate %q: %w", name, err)
		}
		return nil
	case <-timeoutCtx.Done():
		// 超时 Activate 的 goroutine 仍可能注册 matcher/订阅/扩展/调度任务：
		// 关闭本次会话与注册代次，并 fence 迟到副作用，直到 goroutine 真正退出。
		session.close(false)
		h.removeSchedulerJobs(name)
		h.fenceLateSetup(name)
		go func() {
			if err := <-ch; err != nil {
				h.cfg.Logger.Warn("plugin: late activate finished after timeout",
					"plugin", name, "error", err)
			}
			h.removeSchedulerJobs(name)
			h.clearLateSetup(name)
		}()
		return fmt.Errorf("plugin: activate %q: %w", name, timeoutCtx.Err())
	}
}

func (h *Host) rollbackSetup(started []string) {
	_ = h.teardown(context.Background(), started, false)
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
	for _, name := range slices.Backward(active) {
		if err := h.drainPlugin(ctx, name); err != nil && h.cfg.Logger != nil {
			h.cfg.Logger.Warn("plugin: close bus before deactivate failed", "plugin", name, "error", err)
			continue
		}
		h.mu.Lock()
		d := h.descs[name]
		h.mu.Unlock()
		if d != nil && d.Deactivate != nil {
			_ = h.callDeactivateHook(h.contextFor(ctx, name), d)
		}
	}
	h.mu.Lock()
	h.active = nil
	h.mu.Unlock()
}

func (h *Host) reset() {
	for name := range h.extSessions {
		h.removeExtensionSession(name)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.instances = make(map[string]any)
	h.descs = make(map[string]*Descriptor)
	h.configs = make(map[string]map[string]any)
	h.order = nil
	h.active = nil
	h.prepared = false
	h.activated = false
	h.generation = 0
	h.dispatchActive = make(map[string]map[*dispatchInvocation]struct{})
	h.dispatchQuiescing = make(map[string]bool)
	h.dispatchStacks = make(map[uint64][]*dispatchInvocation)
	// 保留 deps：Stop 后 DependencyStatus 仍把最近一次注入的依赖报告为
	// present=false / stale=true；下一次 Prepare 成功开始时再重置。
}

// Stop 逆序 Deactivate，再逆序 Teardown。
//
// #914：先排空全部插件的在途 DispatchEvent/Bus handler；排空超时或取消时
// 中止 Stop 并保持实例、状态与订阅完好，避免在 handler 仍运行时销毁实例。
func (h *Host) Stop(ctx context.Context) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return nil
	}
	order := append([]string(nil), h.order...)
	active := append([]string(nil), h.active...)
	names := make([]string, 0, len(order)+len(active)+len(h.instances))
	names = append(names, order...)
	names = append(names, active...)
	for name := range h.instances {
		names = append(names, name)
	}
	h.mu.Unlock()

	if err := h.drainPlugins(ctx, names); err != nil {
		return err
	}

	h.mu.Lock()
	h.prepared = false
	h.activated = false
	h.mu.Unlock()

	var errs []error
	for _, name := range slices.Backward(active) {
		h.mu.Lock()
		d := h.descs[name]
		h.mu.Unlock()
		if d == nil || d.Deactivate == nil {
			continue
		}
		if err := h.callDeactivateHook(h.contextFor(ctx, name), d); err != nil {
			errs = append(errs, fmt.Errorf("plugin: deactivate %q: %w", name, err))
		}
	}
	// 已在上方完成 Deactivate；清空 active，避免 teardown 辅助路径重复调用。
	h.mu.Lock()
	h.active = nil
	h.mu.Unlock()
	for _, name := range slices.Backward(order) {
		if err := h.teardownPluginAfterDrain(ctx, name, true); err != nil {
			errs = append(errs, err)
		}
	}
	h.reset()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// gracefulCloser 可选由插件实例实现，区分宿主优雅停止/重载（保留已持久化的
// 可恢复交互等待态）与 Disable/失败清理（取消等待态）。#559
type gracefulCloser interface {
	CloseGraceful() error
}

func closePluginInstance(inst any, graceful bool) error {
	if inst == nil {
		return nil
	}
	if graceful {
		if gc, ok := inst.(gracefulCloser); ok {
			return gc.CloseGraceful()
		}
	}
	if closer, ok := inst.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// teardownPluginAfterDrain 执行已排空插件的 Deactivate/Teardown/Close 与注册
// 清理；调用方必须已成功完成 drainPlugin/drainPlugins（#914）。
func (h *Host) teardownPluginAfterDrain(ctx context.Context, name string, graceful bool) error {
	var errs []error
	// #426：先撤销指标/健康检查/路由，再调用 Teardown，避免拆除期间继续命中。
	h.removeExtensionSession(name)
	h.mu.Lock()
	d := h.descs[name]
	inst := h.instances[name]
	active := slices.Contains(h.active, name)
	h.mu.Unlock()
	h.removeSchedulerJobs(name)
	if d != nil && active && d.Deactivate != nil {
		if err := h.callDeactivateHook(h.contextFor(ctx, name), d); err != nil {
			errs = append(errs, fmt.Errorf("plugin: deactivate %q: %w", name, err))
		}
	}
	if d != nil && d.Teardown != nil {
		if err := h.callTeardownHook(h.contextFor(ctx, name), d); err != nil {
			errs = append(errs, fmt.Errorf("plugin: teardown %q: %w", name, err))
		}
	}
	if err := closePluginInstance(inst, graceful); err != nil {
		errs = append(errs, fmt.Errorf("plugin: close %q: %w", name, err))
	}
	// #359：若被拆除实例是 engine 当前 Authorizer（如 permission 插件），
	// 解除其所有权，确保停用后授权判定 fail closed。
	h.clearPluginAuthorizer(inst)
	// #358：Stop/Activate 失败回滚也必须清理引擎注册组、调度任务与总线订阅，
	// 否则重新启动会叠加旧 handler / 定时任务或继续收到事件。
	h.invalidateSetup(name)
	h.mu.Lock()
	delete(h.instances, name)
	delete(h.descs, name)
	delete(h.configs, name)
	delete(h.dispatchQuiescing, name)
	h.order = removeString(h.order, name)
	h.active = removeString(h.active, name)
	h.mu.Unlock()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (h *Host) teardown(ctx context.Context, order []string, graceful bool) error {
	if err := h.drainPlugins(ctx, order); err != nil {
		return err
	}
	var errs []error
	for _, name := range slices.Backward(order) {
		if err := h.teardownPluginAfterDrain(ctx, name, graceful); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// clearPluginAuthorizer 解除被拆除插件实例持有的 engine.Authorizer 所有权（#359）。
//
// 契约：插件实例实现 engine.Authorizer 且在 Setup 中通过 SetAuthorizer 注册自己时，
// Host 在拆除实例时必须清空该 Authorizer，避免已销毁实例继续做授权判定。
func (h *Host) clearPluginAuthorizer(inst any) {
	if h == nil || h.cfg.Engine == nil || inst == nil {
		return
	}
	authorizer, ok := inst.(engine.Authorizer)
	if !ok {
		return
	}
	h.cfg.Engine.ClearAuthorizer(authorizer)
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
		deps := h.cfg.Registry.dependencies(name)
		for _, dep := range deps.required {
			dm, ok := h.cfg.Registry.Manifest(dep.Name)
			if !ok {
				return fmt.Errorf("plugin %s: missing dependency %q", name, dep.Name)
			}
			if dm.Scope != h.cfg.Scope {
				// 更宽 scope 由 Resolver 提供，不在本 Host 启动。
				continue
			}
			if h.disabled[dep.Name] {
				return fmt.Errorf("plugin %s: dependency %q is disabled; enable %q first", name, dep.Name, dep.Name)
			}
			if err := visit(dep.Name); err != nil {
				return err
			}
		}
		// 可选依赖只影响启动顺序：缺失、被禁用或与必选依赖成环时放弃这条软约束。
		for _, dep := range deps.optional {
			dm, ok := h.cfg.Registry.Manifest(dep.Name)
			if !ok || dm.Scope != h.cfg.Scope || h.disabled[dep.Name] {
				continue
			}
			if state[dep.Name] == 1 || h.requires(dep.Name, name) {
				continue
			}
			if err := visit(dep.Name); err != nil {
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

// requires 报告 name 是否（传递地）必选依赖 target，用于避免可选依赖引入软环。
func (h *Host) requires(name, target string) bool {
	seen := make(map[string]bool)
	var walk func(string) bool
	walk = func(current string) bool {
		if current == target {
			return true
		}
		if seen[current] {
			return false
		}
		seen[current] = true
		for _, dep := range h.cfg.Registry.dependencies(current).required {
			dm, ok := h.cfg.Registry.Manifest(dep.Name)
			if !ok || dm.Scope != h.cfg.Scope {
				continue
			}
			if walk(dep.Name) {
				return true
			}
		}
		return false
	}
	return walk(name)
}

func (h *Host) contextFor(ctx context.Context, name string) *Context {
	return h.contextForEngine(ctx, name, h.scopedEngine(name), nil)
}

func (h *Host) contextForEngine(ctx context.Context, name string, regEngine *engine.Engine, session *extensionSession) *Context {
	h.mu.Lock()
	generation := h.generation
	instances := make(map[string]any, len(h.instances))
	maps.Copy(instances, h.instances)
	revisions := make(map[string]uint64, len(h.revisions))
	maps.Copy(revisions, h.revisions)
	config, validated := h.configs[name]
	var busEpoch uint64
	if epochs := h.busEpochs[name]; len(epochs) > 0 {
		busEpoch = epochs[len(epochs)-1]
	}
	h.mu.Unlock()
	if !validated {
		config = h.cfg.Config[name]
	}

	services := make(map[string]any)
	maps.Copy(services, h.cfg.Services)
	if h.aiTools != nil {
		services[ServiceAITools] = h.aiTools
	}
	generations := make(map[string]Generation)
	scopes := make(map[string]Scope)
	declaredDeps := make(map[string]bool)
	depRevisions := make(map[string]uint64)
	if _, ok := h.cfg.Registry.Manifest(name); ok {
		deps := h.cfg.Registry.dependencies(name)
		for _, dep := range deps.all() {
			declaredDeps[dep.Name] = true
			if inst, ok := instances[dep.Name]; ok {
				services[dep.Name] = inst
				generations[dep.Name] = generation
				scopes[dep.Name] = h.cfg.Scope
				depRevisions[dep.Name] = revisions[dep.Name]
				h.recordDep(name, dep.Name, h.cfg.Scope, generation, revisions[dep.Name], true)
				continue
			}
			dm, ok := h.cfg.Registry.Manifest(dep.Name)
			if !ok {
				// 可选依赖可以完全未注册；必选依赖缺失已被依赖闭包校验拒绝（#306）。
				continue
			}
			scopes[dep.Name] = dm.Scope
			if h.cfg.Resolver == nil {
				h.recordDep(name, dep.Name, dm.Scope, 0, 0, false)
				continue
			}
			if inst, ok := resolveGeneration(h.cfg.Resolver, dm.Scope, dep.Name); ok {
				services[dep.Name] = inst.Value
				generations[dep.Name] = inst.Generation
				h.recordDep(name, dep.Name, dm.Scope, inst.Generation, 0, true)
			} else {
				h.recordDep(name, dep.Name, dm.Scope, 0, 0, false)
			}
		}
	}
	var metricsReg *MetricsRegistrar
	var healthReg *HealthRegistrar
	var doctorReg *DoctorRegistrar
	var routesReg *AdminRouteRegistrar
	var aiToolsReg *AIToolRegistrar
	if session != nil {
		metricsReg = &MetricsRegistrar{session: session}
		healthReg = &HealthRegistrar{session: session}
		doctorReg = &DoctorRegistrar{session: session}
		routesReg = &AdminRouteRegistrar{session: session}
		aiToolsReg = &AIToolRegistrar{session: session}
	}
	logs := h.cfg.Logs
	if buf, ok := logs.(*logbuf.Buffer); ok {
		if buf == nil {
			logs = nil
		} else if h.cfg.Scope == ScopeAccount {
			// 官方实现支持按账号切分视图；外部自定义 LogBuffer 保持其提供的视图。
			accountKey := ""
			if h.cfg.Account != nil {
				accountKey = h.cfg.Account.Key()
			}
			logs = buf.AccountView(accountKey)
		}
	}
	pluginSchema := []ConfigField(nil)
	if h.cfg.Registry != nil {
		pluginSchema, _ = h.cfg.Registry.ConfigSchema(name)
	}
	if len(pluginSchema) == 0 {
		h.mu.Lock()
		if desc := h.descs[name]; desc != nil {
			pluginSchema = desc.ConfigSchema
		}
		h.mu.Unlock()
	}
	pluginSecrets := configSecrets(config, pluginSchema)
	if session != nil && len(session.secrets) > 0 {
		pluginSecrets = session.secrets
	}
	logger := h.cfg.Logger.With("plugin", name, "scope", string(h.cfg.Scope))
	if h.cfg.Account != nil {
		logger = logger.With("account", h.cfg.Account.Key())
	}
	if len(pluginSecrets) > 0 {
		logger = slog.New(newRedactingHandler(logger.Handler(), pluginSecrets))
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	// 剥离调用方（可能来自 Bus/Dispatch handler）的内部 invocation 标记，
	// 避免迟到标记进入 Hook/Callback 后绕过重入校验或误跳过排空等待（#914）。
	baseCtx = stripInvocationMarkers(baseCtx)
	// 回调在生命周期钩子结束后仍可能被插件（如命令处理器）长期持有使用：
	// 保留父 context 的值，但剥离钩子超时/取消，避免 Setup 返回后回调永久
	// 被已取消的超时 context 拒绝（#914）。
	callbackCtx := context.WithoutCancel(baseCtx)
	return &Context{
		Ctx:             baseCtx,
		Account:         h.cfg.Account,
		Scope:           h.cfg.Scope,
		PluginName:      name,
		Emitter:         h.cfg.Emitter,
		State:           h.pluginStateStore(name),
		Engine:          regEngine,
		Services:        services,
		FSM:             h.cfg.FSM,
		Scheduler:       h.cfg.Scheduler,
		I18n:            h.cfg.I18n,
		Logs:            logs,
		Audit:           h.Audit,
		PluginNames:     h.pluginNames,
		PluginManifests: h.pluginManifests,
		ReloadPlugin: func(target string) error {
			return h.ReloadPlugin(callbackCtx, target)
		},
		DisablePlugin: func(target string) error {
			return h.DisablePlugin(callbackCtx, target)
		},
		EnablePlugin: func(target string) error {
			return h.EnablePlugin(callbackCtx, target)
		},
		Config:       config,
		Bus:          h.busForEpoch(name, busEpoch),
		Logger:       logger,
		Generation:   generation,
		Generations:  generations,
		Resolver:     h.cfg.Resolver,
		Clock:        h.primitives.Clock,
		Random:       h.primitives.Random,
		IDGenerator:  h.primitives.IDGenerator,
		Metrics:      metricsReg,
		Health:       healthReg,
		DoctorChecks: doctorReg,
		AdminRoutes:  routesReg,
		AITools:      aiToolsReg,
		depScopes:    scopes,
		declaredDeps: declaredDeps,
		commandState: newCommandRegistrationState(),
		depRevisions: depRevisions,
		host:         h,
	}
}

func (h *Host) recordDep(plugin, name string, scope Scope, gen Generation, rev uint64, present bool) {
	h.mu.Lock()
	h.deps[plugin+"|"+name] = depRecord{
		plugin:  plugin,
		name:    name,
		scope:   scope,
		gen:     gen,
		rev:     rev,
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

// pluginManifests 返回当前 Host scope 的已注册插件 Manifest（含未加载/停用）。
//
// 注册表在 node/cluster/account Host 之间共享，因此必须按 scope 过滤：
// 更宽 scope 的插件不在本 Host 启动，展示成 disabled 会误导管理员。
func (h *Host) pluginManifests() []Manifest {
	names := h.cfg.Registry.Names()
	out := make([]Manifest, 0, len(names))
	for _, name := range names {
		m, ok := h.cfg.Registry.Manifest(name)
		if !ok || m.Scope != h.cfg.Scope {
			continue
		}
		m.Deps = append([]string(nil), m.Deps...)
		m.OptionalDeps = append([]string(nil), m.OptionalDeps...)
		m.Capabilities = append([]Capability(nil), m.Capabilities...)
		out = append(out, m)
	}
	return out
}

// Get 返回已启动插件实例。
func (h *Host) Get(name string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	inst, ok := h.instances[name]
	return inst, ok
}

// Loaded 报告插件实例当前是否已加载（#187）。
//
// 它只反映 Host 的实时实例表：插件被 disable、reload 失败或 Host 未 Prepare 时
// 都返回 false。admin 写 API 用它生成 reload/enable/disable 后的状态快照。
func (h *Host) Loaded(name string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.instances[name]
	return ok
}

// Disabled 报告插件是否被显式停用（#187）。
func (h *Host) Disabled(name string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.disabled[name]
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
		rec.Time = h.primitives.Now().UTC()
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

// DependencyStatus 对比依赖注入时与当前实例的 generation/revision。
//
// 同 scope 依赖在 reload 后 generation 不变、但实例已被替换（#308），
// 因此这段用 revision 判定 Stale；跨 scope 依赖仍按 Resolver 的 generation 判定。
func (h *Host) DependencyStatus() []DependencyStatus {
	h.mu.Lock()
	records := make([]depRecord, 0, len(h.deps))
	for _, rec := range h.deps {
		records = append(records, rec)
	}
	generation := h.generation
	prepared := h.prepared
	instances := make(map[string]any, len(h.instances))
	maps.Copy(instances, h.instances)
	revisions := make(map[string]uint64, len(h.revisions))
	maps.Copy(revisions, h.revisions)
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
			status.Stale = !status.Present ||
				(rec.gen.Valid() && generation.Valid() && rec.gen != generation) ||
				(ok && revisions[rec.name] != rec.rev)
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

// ResolveDep 重新解析一个已声明的依赖。
//
// #308：同 scope 依赖由所属 Host 的实时实例表解析，因此依赖插件被 reload、
// disable 或重新 enable 后，依赖方可以在这里拿到当前实例（拿不到时返回 false）。
// 更宽 scope 的依赖仍走 Context.Resolver。未在 Manifest.Deps/OptionalDeps 中
// 声明的名字一律返回 false。
func (c *Context) ResolveDep(name string) (ServiceInstance, bool) {
	if c == nil {
		return ServiceInstance{}, false
	}
	scope, ok := c.depScopes[name]
	if !ok {
		return ServiceInstance{}, false
	}
	if scope == c.Scope && c.host != nil {
		if inst, ok := c.host.ResolveGeneration(scope, name); ok {
			return inst, true
		}
	}
	if c.Resolver == nil {
		return ServiceInstance{}, false
	}
	return resolveGeneration(c.Resolver, scope, name)
}

// DepStale 报告依赖是否已不是注入时的 incarnation。
//
// 同 scope 且由本地 Host 注入的依赖按实例 revision 判断：Host generation 只在
// Prepare 时变化，依赖插件单独 reload 后 generation 不变但实例已被替换（#308）。
// 其余情况（含由自定义 Resolver 提供的同 scope 依赖）沿用 generation 比较。
func (c *Context) DepStale(name string) (stale, known bool) {
	if c == nil {
		return false, false
	}
	scope, ok := c.depScopes[name]
	if !ok {
		return false, false
	}
	if scope == c.Scope {
		if injected, local := c.depRevisions[name]; local {
			if c.host == nil {
				return false, false
			}
			if _, ok := c.host.ResolveGeneration(scope, name); !ok {
				return true, true
			}
			rev, exists := c.host.revision(name)
			if !exists {
				return true, true
			}
			return injected != rev, true
		}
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
		return false, false
	}
	return injected != current.Generation, true
}

// ReloadPlugin 重新加载一个已启动的同 scope 插件。
//
// 两种路径：
//   - 描述符声明了 Reload：原地重载，调用 Reload(prev, ctx)，实例、matcher、
//     定时任务与事件订阅都保留；
//   - 未声明 Reload：Teardown + Setup（并重新 Activate）。
//
// # 状态保留语义
//
// 两条路径都保留 state.Store 中的数据（Host 从不清理状态存储）以及插件自己
// 写进外部存储/文件的持久化数据。区别在于进程内状态：
//
//   - 原地重载：实例由 Reload 返回（可以是 prev 本身），matcher、scheduler 条目
//     和 Bus 订阅都保留；Reload 必须幂等，重复注册 matcher/订阅会产生重复回调。
//   - Teardown + Setup：旧的实例、matcher、scheduler 条目（按 "name/" 前缀）
//     和 Bus 订阅全部丢弃；新实例需要在 Setup 中重新注册并自行从 state.Store 恢复。
//     Context.Services/Generations 也会按当前依赖快照重建。
//
// #207：旧实现先 teardownOne 再 prepareOne，一旦新实例 Setup 失败，插件已被
// 从 descs/instances 中移除却又没有标记停用，第二次 ReloadPlugin 只会得到
// "plugin ... is not loaded"，只能重启进程恢复。Teardown + Setup 路径现在的流程是：
//  1. 拆除旧实例（teardown 出错也继续，因为实例表已经清空）；
//  2. 准备新实例；失败时清理半成品 matcher/实例，并按注册表重新准备一次；
//  3. 重建仍然失败才标记为停用，返回可读错误，管理员可用 EnablePlugin 重试。
//
// 原地重载路径失败时保留旧实例，不会让插件进入不可用状态。
//
// #306：reload 前按当前"已加载且已启用"集合重新校验必选依赖闭包；校验失败时
// 直接返回错误，不拆除旧实例，避免把一个还能用的插件换到缺依赖的状态。
// 'reload 时依赖闭包必须仍然成立' 也是 #308 的一部分：依赖被停用后不允许
// 依赖方通过 reload 重新进入缺服务状态。
func (h *Host) ReloadPlugin(ctx context.Context, name string) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	return h.reloadPluginLocked(ctx, name)
}

// SchedulerConfigReloader 是插件实例可选实现的声明式调度配置热替换能力（#554）。
//
// builtin jobs 插件实现该接口以原子替换 scheduler.jobs；其他插件不需要实现。
type SchedulerConfigReloader interface {
	ReloadSchedulerConfig(scheduler.ServiceConfig) error
}

// ReloadSchedulerJobs 将新的 scheduler.jobs 配置交给内置 jobs 插件热替换（#554）。
//
// Host 生命周期变更（reload/disable/stop）与作业替换由 opMu 串行化；jobs 未加载
// 或被显式停用时为 no-op（不会创建隐藏作业），其他实例不支持时返回明确错误。
func (h *Host) ReloadSchedulerJobs(ctx context.Context, cfg scheduler.ServiceConfig) error {
	if h == nil {
		return nil
	}
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	h.mu.Lock()
	prepared := h.prepared
	disabled := h.disabled["jobs"]
	inst := h.instances["jobs"]
	h.mu.Unlock()
	if !prepared {
		return errors.New("plugin: host is not prepared")
	}
	if disabled || inst == nil {
		return nil
	}
	reloader, ok := inst.(SchedulerConfigReloader)
	if !ok {
		return fmt.Errorf("plugin %q does not support declarative scheduler reload", "jobs")
	}
	if err := reloader.ReloadSchedulerConfig(cfg); err != nil {
		return err
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// ReloadPluginConfig 使用一份新配置重载插件（#440）。
//
// 配置先按 ConfigSchema + ValidateConfig 无副作用校验；校验失败或重载失败时
// 恢复原配置且旧实例/旧规则继续工作。插件被显式停用时只更新待启用配置，
// EnablePlugin 会在重新 Setup 时校验并使用新配置。
func (h *Host) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	if err := validateNamedPluginConfig(h.cfg.Registry, name, raw); err != nil {
		return err
	}
	h.mu.Lock()
	if !h.prepared {
		h.mu.Unlock()
		return errors.New("plugin: host is not prepared")
	}
	oldConfig := h.cfg.Config
	nextConfig := make(map[string]map[string]any, len(oldConfig)+1)
	maps.Copy(nextConfig, oldConfig)
	if raw == nil {
		delete(nextConfig, name)
	} else {
		nextConfig[name] = raw
	}
	h.cfg.Config = nextConfig
	disabled := h.disabled[name]
	_, loaded := h.descs[name]
	h.mu.Unlock()
	if disabled {
		return nil
	}
	if !loaded {
		h.mu.Lock()
		h.cfg.Config = oldConfig
		h.mu.Unlock()
		return fmt.Errorf("plugin %q is not loaded", name)
	}
	if err := h.reloadPluginLockedWithFallback(ctx, name, oldConfig); err != nil {
		h.mu.Lock()
		h.cfg.Config = oldConfig
		h.mu.Unlock()
		return err
	}
	return nil
}

func validateNamedPluginConfig(registry *Registry, name string, raw map[string]any) error {
	if registry == nil {
		return nil
	}
	schema, hasSchema := registry.ConfigSchema(name)
	validator := registry.configValidator(name)
	if !hasSchema && validator == nil {
		return nil
	}
	var cfg map[string]any
	if hasSchema {
		validated, err := ValidateConfig(schema, raw)
		if err != nil {
			return fmt.Errorf("plugin: config %q: %w", name, err)
		}
		cfg = validated
	} else {
		cfg = cloneRawConfig(raw)
	}
	if validator != nil {
		if err := validator(cfg); err != nil {
			return fmt.Errorf("plugin: config %q: %w", name, err)
		}
	}
	return nil
}

func (h *Host) reloadPluginLocked(ctx context.Context, name string) error {
	return h.reloadPluginLockedWithFallback(ctx, name, nil)
}

// reloadPluginLockedWithFallback 执行重载；fallbackConfig 非空时在失败回滚前先恢复旧配置，
// 避免 restoreAfterFailedReload 使用导致失败的新配置重试 Setup。
func (h *Host) reloadPluginLockedWithFallback(ctx context.Context, name string, fallbackConfig map[string]map[string]any) error {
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
	d, ok := h.descs[name]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("plugin %q is not loaded", name)
	}
	if err := h.checkDependentsLocked(name); err != nil {
		h.mu.Unlock()
		return err
	}
	if err := h.checkRequiredClosure(name, h.loadedLocked(), h.disabled); err != nil {
		h.mu.Unlock()
		return err
	}
	activated := h.activated
	prev := h.instances[name]
	h.mu.Unlock()

	if d.Reload != nil {
		return h.reloadInPlace(ctx, name, d, prev)
	}

	// #914：必须在拆除旧实例前成功排空在途事件分发与 Bus handler；排空
	// 超时/取消时中止重载并保留旧实例。
	if err := h.drainPlugin(ctx, name); err != nil {
		return fmt.Errorf("plugin: reload %q: %w", name, err)
	}
	if err := h.teardownPluginAfterDrain(ctx, name, true); err != nil {
		// 排空成功后实例已移出表；这里只记录 teardown 钩子错误，继续重建，
		// 否则一次 teardown 失败又会退化成"已卸载且不可重载"（#207）。
		h.cfg.Logger.Warn("plugin: reload teardown failed", "plugin", name, "error", err)
	}
	if h.cfg.Engine != nil {
		h.cfg.Engine.RemoveGroup(h.registrationGroup(name))
	}
	if err := h.prepareOne(ctx, name, activated); err != nil {
		if fallbackConfig != nil {
			h.mu.Lock()
			h.cfg.Config = fallbackConfig
			h.mu.Unlock()
		}
		return h.restoreAfterFailedReload(ctx, name, activated, err)
	}
	h.publishReloaded(ctx, name, false)
	// #308：新实例已就位，通知仍加载的同 scope 依赖方（可选依赖不会阻止 reload）。
	h.publishDependencyChanged(ctx, name, true, "reloaded")
	return nil
}

// reloadInPlace 走 Descriptor.Reload：不拆除旧实例，失败时保留旧实例。
func (h *Host) reloadInPlace(ctx context.Context, name string, d *Descriptor, prev any) error {
	// #440：重载前按最新配置重新执行 ConfigSchema + ValidateConfig；失败时旧
	// 实例与旧配置保持不变。成功后新配置随实例一起生效，供 Reload 钩子读取。
	nextConfig, err := h.snapshotPluginConfig(name, d)
	if err != nil {
		return fmt.Errorf("plugin: reload %q: %w", name, err)
	}
	h.mu.Lock()
	prevConfig, hadConfig := h.configs[name]
	h.configs[name] = nextConfig
	h.mu.Unlock()
	restoreConfig := func() {
		h.mu.Lock()
		if hadConfig {
			h.configs[name] = prevConfig
		} else {
			delete(h.configs, name)
		}
		h.mu.Unlock()
	}
	busEpoch := h.beginBusEpoch(name)
	// 钩子里新注册的 matcher 归属该插件新代次；成功后旧实例的有效代次仍保留，
	// 失败则回滚到上一代次并拒绝本次钩子 goroutine 的迟到注册。
	regEngine := h.beginRegistrationEngine(name)
	session := h.newExtensionSession(name, true)
	// #546：原地重载失败/超时只回滚本次钩子新增的调度任务，保留旧实例仍
	// 活跃的定时任务；旧任务在失败回滚时不能被一并删除。
	baseJobs := h.snapshotSchedulerJobs(name)
	next, err := h.callReload(ctx, name, d, prev, regEngine, session, baseJobs, busEpoch)
	if err != nil {
		restoreConfig()
		// #358：失败钩子注册的 matcher/订阅属于本次新代次，必须回滚/封闭；
		// 旧实例在上一代次的 matcher 与订阅保持不变。
		session.close(false)
		if h.cfg.Engine != nil {
			h.cfg.Engine.RollbackRegistrationGroup(h.registrationGroup(name))
		}
		h.removeNewSchedulerJobs(name, baseJobs)
		// 钩子失败时它可能已经构造了半成品实例；若与旧实例不同且可关闭，
		// 必须先排空本次代次已启动的 Bus handler 再关闭（#914）。
		h.discardEpochInstance(name, busEpoch, prev, next, false)
		return fmt.Errorf("plugin: reload %q: %w", name, err)
	}
	// #914：提交前暂停新分发并排空在途 DispatchEvent/Bus handler；排空失败
	// 时回滚本次钩子副作用并保留旧实例，避免在 handler 仍运行时关闭旧实例。
	h.beginPluginDrain(name)
	if err := h.waitPluginDrain(ctx, name); err != nil {
		restoreConfig()
		session.close(false)
		if h.cfg.Engine != nil {
			h.cfg.Engine.RollbackRegistrationGroup(h.registrationGroup(name))
		}
		h.removeNewSchedulerJobs(name, baseJobs)
		h.discardEpochInstance(name, busEpoch, prev, next, false)
		h.abortPluginDrain(name)
		return fmt.Errorf("plugin: reload %q: %w", name, err)
	}
	// #426：仅当钩子成功且扩展注册可原子发布时才提交；冲突/失败时保留旧注册。
	// 新实例替换旧实例时轮换健康令牌，旧实例句柄立即失效；幂等重载保留句柄。
	if !sameInstance(prev, next) {
		session.freshHealthToken()
	}
	if err := h.commitExtensionSession(name, session); err != nil {
		restoreConfig()
		session.close(false)
		if h.cfg.Engine != nil {
			h.cfg.Engine.RollbackRegistrationGroup(h.registrationGroup(name))
		}
		h.removeNewSchedulerJobs(name, baseJobs)
		h.discardEpochInstance(name, busEpoch, prev, next, false)
		h.abortPluginDrain(name)
		return fmt.Errorf("plugin: reload %q: %w", name, err)
	}
	// #308：只有实例真的换了才递增 revision；返回 prev 的幂等重载不算依赖变化。
	changed := !sameInstance(prev, next)
	h.mu.Lock()
	h.instances[name] = next
	if changed {
		h.bumpRevisionLocked(name)
	}
	h.mu.Unlock()
	// #913/#914：新实例提交成功后按优雅关闭语义回收被替换的旧实例，并先关闭
	// 旧实例遗留的 Bus 代次订阅，避免旧 handler 在 closed 实例上继续收到事件；
	// 仅保留本次重载尝试的 epoch（新实例在 Reload hook 中注册的订阅）。
	// 返回同一实例的幂等重载不关闭实例也不回收旧订阅。
	if changed {
		h.retireBusEpochsExcept(name, busEpoch)
		if err := closePluginInstance(prev, true); err != nil && h.cfg.Logger != nil {
			h.cfg.Logger.Warn("plugin: close replaced instance failed", "plugin", name, "error", err)
		}
		h.clearPluginAuthorizer(prev)
	}
	// 实例已替换且旧实例已关闭，恢复 Bus 订阅与 DispatchEvent 投递。
	h.abortPluginDrain(name)
	h.publishReloaded(ctx, name, true)
	if changed {
		h.publishDependencyChanged(ctx, name, true, "reloaded")
	}
	return nil
}

// discardEpochInstance 封闭失败重载/Setup 尝试的 Bus 代次，并在关闭半成品
// 或替换实例前等待该代次注册的 Bus handler 退出（#914）。只等待指定 epoch，
// 不等待旧实例代次的 handler，避免旧 handler 阻塞时误伤中止响应。
//
// blocking=false 时若本次代次仍有在途 handler，则异步等待并关闭，保证重载/
// Setup 失败或取消立即返回且不会在 handler 运行期间关闭实例；blocking=true
// 用于超时迟到清理 goroutine，等待排空后再关闭再解除 late setup 标记。
func (h *Host) discardEpochInstance(name string, busEpoch uint64, prev, next any, blocking bool) {
	h.closeBusEpoch(name, busEpoch)
	if next == nil || sameInstance(prev, next) {
		return
	}
	closeNow := func() { closeInstance(next) }
	if h.bus == nil {
		closeNow()
		return
	}
	active := h.bus.hasActiveOwnerEpoch(name, busEpoch)
	if blocking || !active {
		_ = h.bus.waitOwnerEpochIdle(context.Background(), name, busEpoch)
		closeNow()
		return
	}
	go func() {
		_ = h.bus.waitOwnerEpochIdle(context.Background(), name, busEpoch)
		closeNow()
	}()
}

// callReload 在 SetupTimeout 约束下调用 Reload 钩子。
func (h *Host) callReload(ctx context.Context, name string, d *Descriptor, prev any, regEngine *engine.Engine, session *extensionSession, baseJobs map[string]struct{}, busEpoch uint64) (any, error) {
	pctx := h.contextForEngine(ctx, name, regEngine, session)
	if h.cfg.SetupTimeout <= 0 {
		next, err := h.callReloadHook(prev, pctx, d)
		if err != nil {
			session.close(false)
		}
		return next, err
	}
	timeoutCtx, cancel := h.timeoutCtx(pctx.Ctx, h.cfg.SetupTimeout)
	defer cancel()
	pctx.Ctx = timeoutCtx
	type result struct {
		inst any
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		inst, err := h.callReloadHook(prev, pctx, d)
		ch <- result{inst: inst, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			session.close(false)
		}
		return r.inst, r.err
	case <-timeoutCtx.Done():
		// #358/#426/#546：超时 Reload 的 goroutine 仍可能注册 matcher/订阅/
		// 扩展/调度任务；立即关闭本次扩展会话、回滚新增调度任务并把迟到
		// 运行中标记，注册代次由 RollbackRegistrationGroup 失效，迟到副作用
		// 会在真正退出后清理。
		session.close(false)
		h.removeNewSchedulerJobs(name, baseJobs)
		h.fenceLateSetup(name)
		go func() {
			r := <-ch
			// 迟到 Reload 可能在新 epoch 注册并运行 Bus handler：#914 必须先
			// 封闭该 epoch 并等其 handler 退出，再关闭半成品实例。
			h.discardEpochInstance(name, busEpoch, prev, r.inst, true)
			h.removeNewSchedulerJobs(name, baseJobs)
			h.clearLateSetup(name)
		}()
		return nil, timeoutCtx.Err()
	}
}

// sameInstance 比较两个实例是否指向同一对象；不可比较的动态类型一律视为不同。
func sameInstance(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Kind() != vb.Kind() || !va.Comparable() {
		return false
	}
	return a == b
}

// restoreAfterFailedReload 在重载失败后恢复插件可用性（#207）。
//
// 失败的 Setup/Activate 可能已经注册了部分 matcher 或留下半初始化实例：
// 先清理这些残留，再按注册表重新准备一次。重建成功则插件继续可用（返回 nil，
// 只记录一条 warn）；若重建也失败，则把插件标记为停用并返回带上下文的错误，
// 避免出现"未加载且无法重载"的幽灵状态。
func (h *Host) restoreAfterFailedReload(ctx context.Context, name string, activate bool, cause error) error {
	if err := h.cleanupFailedPrepare(ctx, name); err != nil {
		return fmt.Errorf("plugin: reload %q failed: %w; restore cleanup aborted: %v", name, cause, err)
	}
	h.mu.Lock()
	late := h.lateSetups[name]
	h.mu.Unlock()
	if late {
		// #281：超时 Setup 仍在运行，不能立即重新 Setup（否则旧 goroutine
		// 可能注册到新代次）。标记停用，等它退出后由 EnablePlugin 重试。
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		h.publishDisabled(ctx, name, "reload-failed")
		// #308：旧实例已拆除且重建失败，依赖方必须收到"不可用"通知。
		h.publishDependencyChanged(ctx, name, false, "reload-failed")
		return fmt.Errorf("plugin: reload %q failed: %w; setup timeout still unwinding, plugin marked disabled (use EnablePlugin to retry)", name, cause)
	}
	if err := h.prepareOne(ctx, name, activate); err != nil {
		// 两次都失败：清理第二次失败可能留下的实例/注册，再显式标记停用；
		// EnablePlugin 仍可继续重试（例如修好配置后）。
		if cleanupErr := h.cleanupFailedPrepare(ctx, name); cleanupErr != nil {
			return fmt.Errorf("plugin: reload %q failed: %w; restore failed: %v; cleanup aborted: %v", name, cause, err, cleanupErr)
		}
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		if h.cfg.Engine != nil {
			h.cfg.Engine.RemoveGroup(h.registrationGroup(name))
		}
		h.publishDisabled(ctx, name, "reload-failed")
		// #308：同上，依赖方需要知道依赖已不可用。
		h.publishDependencyChanged(ctx, name, false, "reload-failed")
		return fmt.Errorf("plugin: reload %q failed: %w; restore failed: %v; plugin marked disabled (use EnablePlugin to retry)", name, cause, err)
	}
	h.cfg.Logger.Warn("plugin: reload failed, restored plugin from registry", "plugin", name, "error", cause)
	h.publishReloaded(ctx, name, false)
	// #308：重建出的是新实例，依赖方需要刷新引用。
	h.publishDependencyChanged(ctx, name, true, "reloaded")
	return nil
}

// cleanupFailedPrepare 清理一次失败 Setup/Activate 留下的实例、matcher 与调度任务。
// 若拆除前的处理器排空失败（#914），保留存活实例并返回排空错误。
func (h *Host) cleanupFailedPrepare(ctx context.Context, name string) error {
	h.mu.Lock()
	_, hasDesc := h.descs[name]
	_, hasInstance := h.instances[name]
	h.mu.Unlock()
	if hasDesc || hasInstance {
		if err := h.teardownOne(ctx, name, false); err != nil {
			if isPluginDrainError(err) {
				return err
			}
			h.cfg.Logger.Warn("plugin: cleanup failed prepare", "plugin", name, "error", err)
		}
	}
	// #546：Setup 在保存 descriptor/instance 之前失败时不会进入 teardownOne，
	// 仍必须移除本次失败尝试注册的调度任务，避免 reload 回滚/Enable 重试前泄漏。
	h.removeSchedulerJobs(name)
	if h.cfg.Engine != nil {
		h.cfg.Engine.RemoveGroup(h.registrationGroup(name))
	}
	return nil
}

// DisablePlugin 停用一个已启动插件并移除其 matcher；有必选依赖方时拒绝。
//
// 只有必选依赖会阻止停用；可选依赖的插件在依赖被停用后继续运行，只是不再被注入
// 该服务。此时 Host 会为仍加载的依赖方发布 TopicPluginDependencyChanged，
// 依赖方可用 Context.ResolveDep 重新解析或等待 EnablePlugin 后的通知（#308）。
//
// 状态语义：state.Store 数据保留；实例、matcher、scheduler 条目与 Bus 订阅被清理，
// EnablePlugin 会重新 Setup（由插件自行从 state.Store 恢复）。
func (h *Host) DisablePlugin(ctx context.Context, name string) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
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

	// #914：先排空在途分发/Bus handler；排空失败时中止停用并保持实例、
	// 订阅与启用状态不变。
	if err := h.drainPlugin(ctx, name); err != nil {
		return err
	}
	// #281：teardownPluginAfterDrain 无论钩子是否报错都会把实例移出表。teardown
	// 报错时也必须标记停用并移除 matcher，否则插件停在“未加载且未停用”的幽灵态，
	// EnablePlugin 会误判为“已启用”而直接返回 nil。
	teardownErr := h.teardownPluginAfterDrain(ctx, name, false)
	h.invalidateSetup(name)
	h.mu.Lock()
	h.disabled[name] = true
	h.mu.Unlock()
	h.publishDisabled(ctx, name, "disabled")
	// #308：可选依赖方不受阻止，但必须收到依赖已不可用的通知。
	h.publishDependencyChanged(ctx, name, false, "disabled")
	return teardownErr
}

// EnablePlugin 重新启用一个被停用的同 scope 插件。
//
// #306：启用前重新校验必选依赖闭包；依赖被停用或未加载时保持停用状态并返回
// 可读错误（提示先启用哪个依赖），不再让插件带着缺失服务启动。
func (h *Host) EnablePlugin(ctx context.Context, name string) error {
	if err := h.checkLifecycleContextReentrant(ctx); err != nil {
		return err
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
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
	if err := h.checkRequiredClosure(name, h.loadedLocked(), h.disabled); err != nil {
		// 保持停用：调用方修好依赖后可以直接重试，不需要再停用一次。
		h.mu.Unlock()
		return err
	}
	delete(h.disabled, name)
	activated := h.activated
	h.mu.Unlock()
	if err := h.prepareOne(ctx, name, activated); err != nil {
		// #207：启用失败时清理半成品并恢复停用标记，
		// 否则插件会停在"未加载且未停用"的中间态，ReloadPlugin 也无法再碰它。
		cleanupErr := h.cleanupFailedPrepare(ctx, name)
		h.mu.Lock()
		h.disabled[name] = true
		h.mu.Unlock()
		if cleanupErr != nil {
			return errors.Join(err, cleanupErr)
		}
		return err
	}
	h.publishLoaded(ctx, name)
	// #308：依赖重新可用，通知仍在运行的可选依赖方刷新引用。
	h.publishDependencyChanged(ctx, name, true, "enabled")
	return nil
}

func (h *Host) prepareOne(ctx context.Context, name string, activate bool) error {
	// #306：Setup 之前再校验一次必选依赖闭包。Enable/Reload 已经在入口校验过，
	// 这里兜住 restoreAfterFailedReload 等内部路径，确保任何 Setup 都不会在
	// 必选依赖缺失时发生。
	h.mu.Lock()
	available := h.loadedLocked()
	disabled := cloneBoolMap(h.disabled)
	h.mu.Unlock()
	if err := h.checkRequiredClosure(name, available, disabled); err != nil {
		return err
	}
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
	h.bumpRevisionLocked(name)
	h.mu.Unlock()
	if activate && d.Activate != nil {
		if err := h.activatePlugin(ctx, name, d); err != nil {
			// #358：Activate 失败不能留下已安装实例、注册组或订阅，否则
			// Get/依赖解析仍能拿到半成品并导致重试重复 handler。
			if cleanupErr := h.cleanupFailedPrepare(ctx, name); cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
		h.mu.Lock()
		h.active = append(h.active, name)
		h.mu.Unlock()
	}
	return nil
}

func (h *Host) teardownOne(ctx context.Context, name string, graceful bool) error {
	if err := h.drainPlugin(ctx, name); err != nil {
		return err
	}
	return h.teardownPluginAfterDrain(ctx, name, graceful)
}

// checkDependentsLocked 拒绝停用/重载仍被必选依赖的插件（#308）。
//
// 可选依赖方不阻止操作：它们会在依赖变化后收到 TopicPluginDependencyChanged，
// 并可用 Context.ResolveDep 刷新引用。必选依赖方必须先自行停用，避免出现
// "reload 成功但依赖方还拿着已拆除实例"的静默状态。
func (h *Host) checkDependentsLocked(name string) error {
	for other := range h.descs {
		if other == name {
			continue
		}
		// 只有必选依赖阻止停用/重载；可选依赖视为软引用。
		for _, dep := range h.cfg.Registry.dependencies(other).required {
			if dep.Name == name {
				return fmt.Errorf("plugin %q is required by %q; disable %q first", name, other, other)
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
