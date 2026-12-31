package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/observability"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisdedup"
	"github.com/KomeiDiSanXian/remilia/v2/state/redissent"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
	"github.com/KomeiDiSanXian/remilia/v2/transport/terminal"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
	"github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// Deps 是账号构造共享的节点级依赖。
type Deps struct {
	Registry *plugin.Registry
	Resolver plugin.Resolver
	Logger   *slog.Logger
	I18n     *i18n.Bundle
	// Logs 是进程级日志环形缓冲；账号 Runtime 会派生自己的账号视图（#563）。
	Logs *logbuf.Buffer
	// Redactor 是配置密钥脱敏注册表；写入账号日志视图前用于二次脱敏。
	Redactor *secret.Registry
	// Version 是注入给插件的运行期版本信息（plugin.ServiceVersion）。
	Version plugin.VersionInfo
	// Shutdown 请求进程优雅退出（plugin.ServiceShutdown）；nil 时插件回退到
	// 平台默认实现。生产入口注入根 context 的 cancel。
	Shutdown func()
	// Draining 查询账号/节点是否处于 drain 状态（plugin.ServiceDraining）；nil 表示不注入。
	Draining func() bool
	// Media 是节点级内容寻址媒体缓存（#238）；nil 表示未启用。
	Media *media.Cache
	// Identity 是节点级跨平台身份图服务（#234）；nil 表示未启用，插件需要
	// 按“无解析器”降级到账号 + 平台 UID。
	Identity identity.Manager
	// Egress 是可选的出站事件订阅（#237）；nil 表示未启用。
	Egress EgressPublisher
	// Admin 是节点级管理句柄注册表（#187）；nil 表示不暴露写 API 回调。
	Admin *Admin
	// Primitives 是可注入的时间/随机/ID 原语（#441）；零值使用真实实现。
	Primitives clock.Source
	// HTTPClient 按边界名称提供外部 HTTP 客户端（#441 cassette record/replay）；
	// nil 时插件使用各自默认客户端（生产行为不变）。
	HTTPClient plugin.HTTPClientProvider
	// Extensions 是节点级共享的插件扩展注册表（#426）；nil 时各 Host 使用独立
	// 注册表，插件扩展仍可工作但不跨 Host/控制面共享。
	Extensions *plugin.ExtensionRegistry
	// EventDispatcher 把账号事件分发给 node/cluster 级外部插件（#424）；nil 表示
	// 不启用节点/集群事件桥接。
	EventDispatcher plugin.EventDispatcher
	// AITools 是 node/cluster 共享插件 AI 工具目录（#631）；账号 Host 以它为
	// 父目录聚合跨 scope 工具，账号本地工具仍隔离在各自 Host 目录中。
	AITools *ai.ToolHub
}

// EgressPublisher 是可选的事件出口（#237）。
//
// 实现必须非阻塞：运行时在派发事件/效果发送成功时直接调用它，慢订阅者
// 只能反映为自身队列丢弃与 metrics，不能回压 ingress 或消息发送。
type EgressPublisher interface {
	PublishEvent(ctx context.Context, ev event.Event)
	PublishEffect(ctx context.Context, account identity.AccountRef, e effect.Effect)
}

func (d Deps) services() map[string]any {
	services := map[string]any{plugin.ServiceVersion: d.Version}
	if d.Shutdown != nil {
		services[plugin.ServiceShutdown] = d.Shutdown
	}
	if d.Draining != nil {
		services[plugin.ServiceDraining] = d.Draining
	}
	if d.Media != nil {
		services[plugin.ServiceMedia] = d.Media
	}
	if d.Identity != nil && d.Identity.Enabled() {
		// 插件只按接口取值；具体图实现与租户作用域由 identity.Manager 负责。
		services["identity"] = d.Identity
	}
	if d.HTTPClient != nil {
		services[plugin.ServiceHTTPClient] = d.HTTPClient
	}
	if d.Egress != nil {
		services[workflow.ServiceEgress] = d.Egress
	}
	return services
}

// accountServices 是账号 Host 的共享服务：平台适配器 + 版本/退出服务。
func accountServices(source any, deps Deps) map[string]any {
	services := deps.services()
	services["platform"] = source
	return services
}

// offlineServices 标记离线回放，updater 会拒绝 apply/rollback，
// messagelog/auditlog 等持久化插件改用空存储并跳过保留清理（#345）。
func offlineServices(deps Deps) map[string]any {
	services := deps.services()
	services[plugin.ServiceOffline] = true
	return services
}

// newPluginHost 创建账号 Host，并注入专属的进程内事件总线（#180）。
//
// node/cluster Host 在 cmd/remilia 中构造；账号 Host 的构造移到这里后，总线
// 必须仍然由每个 Host 独占：Host 停止时订阅随之退订，不能使用包级共享总线。
func newPluginHost(cfg plugin.HostConfig) (*plugin.Host, error) {
	if cfg.Bus == nil {
		cfg.Bus = plugin.NewBus()
	}
	return plugin.NewHost(cfg)
}

// RuntimeOptions 覆盖账号运行时的默认构造（测试/离线工具用）。
//
// 生产入口不传任何覆盖，行为与抽取前完全一致。
type RuntimeOptions struct {
	// Emitter 覆盖插件可见的 emitter；nil 时使用惰性 Runtime emitter。
	Emitter effect.Emitter
	// Outbox 覆盖效果队列；设置后不再构建 sent store/outbox，且由调用方负责关闭。
	Outbox effect.Outbox
	// State 覆盖状态存储；设置后不再按配置构建，且由调用方负责关闭。
	State state.Store
	// Managed 表示 runtime 由 AccountManager 管理：真实 lease 设置前的
	// synthetic local/0 fence 不算 scheduler 所有权，管理员句柄仅在 Active 后可操作（#736）。
	Managed bool
}

// managedSchedulerOwnership 把 synthetic local/0（standby Prepare / lease 前）
// 视为未持有；真实 SetLease(owner, epoch>0) 后透传底层 fence。
type managedSchedulerOwnership struct {
	fence *runtime.LeaseFence
}

func (o managedSchedulerOwnership) Owned() bool {
	if o.fence == nil {
		return false
	}
	if !o.fence.Owned() {
		return false
	}
	return o.fence.Owner() != "local" || o.fence.Epoch() != 0
}

func (o managedSchedulerOwnership) Owner() string {
	if o.fence == nil {
		return ""
	}
	return o.fence.Owner()
}

func (o managedSchedulerOwnership) Epoch() uint64 {
	if o.fence == nil {
		return 0
	}
	return o.fence.Epoch()
}

// BuildRuntime 按节点依赖构造单账号运行时（生产路径）。
func BuildRuntime(ctx context.Context, cfg *Config, ac AccountConfig, registry *plugin.Registry, resolver plugin.Resolver, logger *slog.Logger, bundle *i18n.Bundle, logs *logbuf.Buffer) (*runtime.Runtime, error) {
	return BuildRuntimeWithOptions(ctx, cfg, ac, Deps{
		Registry: registry,
		Resolver: resolver,
		Logger:   logger,
		I18n:     bundle,
		Logs:     logs,
	}, RuntimeOptions{})
}

// BuildRuntimeWithOptions 是 BuildRuntime 的可覆盖版本。
func BuildRuntimeWithOptions(ctx context.Context, cfg *Config, ac AccountConfig, deps Deps, opts RuntimeOptions) (*runtime.Runtime, error) {
	account := ac.AccountRef()
	accountLogs, accountLogger, logf := accountLogging(deps.Logs, deps.Logger, deps.Redactor, account.Key())
	settings := cfg.QoS.Settings()
	// #241：配额是 per-account 的，每个 Runtime 持有独立令牌桶；关闭 qos 时
	// 不创建 Limiter，运行时路径与旧版本一致。
	cleanups := &cleanupStack{}
	failBuild := func(cause error) (*runtime.Runtime, error) {
		return nil, errors.Join(cause, cleanups.Unwind())
	}
	st := opts.State
	if st == nil {
		var closeState func() error
		var err error
		st, closeState, err = BuildState(ctx, cfg, ac)
		if err != nil {
			return nil, err
		}
		cleanups.Push("state", closeState)
	}
	fence := runtime.NewLeaseFence()
	// 独立构建（未经过 AccountManager）的 runtime 由本地实例持有所属权；
	// AccountManager 在 Start 前会以真实 lease owner/epoch 覆盖（#431）。
	// QoS 持久化（#630）、scheduler ownership（#431）与账号状态写入共享同一 fence（#731）。
	fence.SetLease("local", 0)
	st = state.Scoped(st, account.Key())
	// #731：插件/FSM/scheduler/connector 的账号状态写入必须经过 lease fencing；
	// 自围栏或旧 epoch 的迟到写入返回 state.ErrNotOwned。
	st = state.Fenced(st, fence)
	var quota *qos.Limiter
	if cfg.QoS.FairEnabled() && settings.QuotaEnabled() {
		var err error
		quota, err = qos.NewLimiter(settings, qos.WithState(st, fence), qos.WithStateNamespace("qos"))
		if err != nil {
			return failBuild(fmt.Errorf("qos: %w", err))
		}
	}
	sp, closeSpool, err := BuildSpool(ctx, cfg, ac)
	if err != nil {
		return failBuild(err)
	}
	cleanups.Push("spool", closeSpool)
	// #533：先按配额模式包装 spool，再把同一个 GuardedSpool 交给传输适配器与
	// runtime。直接 append 的 webhook 适配器因此在返回平台 ACK 前完成配额
	// 检查（reject 503 / wait 有界阻塞或取消 503），runtime 收到同一 receipt
	// 时只做内层去重，不会重复扣配额或把已接受事件留在 spool 中悬挂。
	if quota != nil {
		sp = qos.GuardWithMode(sp, quota, account, cfg.QoS.QuotaMode())
	}
	// #759：最外层 DrainGate 让 Drain 立即关闭直接 append 入口（适配器与 runtime 共享同一 gate）。
	if gate := spool.NewDrainGate(sp); gate != nil {
		sp = gate
	}
	source, codec, sink, err := buildTransportWithMediaAndSpool(ac, deps.Media, sp)
	if err != nil {
		return failBuild(err)
	}
	// #553：handler DLQ redrive 使用带 canonical event payload 的 spool delivery；
	// 包装 Codec 使运行期无需平台原始 payload 也能解码重投事件。
	codec = transport.WithRedrive(codec)

	dedup, closeDedup, err := BuildDedup(ctx, cfg, account)
	if err != nil {
		return failBuild(err)
	}
	cleanups.Push("dedup", closeDedup)
	// 共享后端（Redis）必须按账号隔离 namespace；文件后端多一层前缀也无害。

	// #439：账号级非平台入站连接器复用 Runtime 的 source 循环（spool append →
	// Ack → CommitCursor）与平台 Codec 包装；未配置连接器时保持原有单 Source/Codec。
	connectorSources, err := buildAccountConnectors(ac, st)
	if err != nil {
		return failBuild(fmt.Errorf("config: %w", err))
	}
	if len(connectorSources) > 0 {
		cleanups.PushTransient("connectors", func() error { return connector.CloseSources(connectorSources) })
	}

	deadLetter, closeDLQ, err := BuildDLQ(cfg, ac)
	if err != nil {
		return failBuild(err)
	}
	cleanups.Push("dlq", closeDLQ)

	schedSettings, err := cfg.Scheduler.Settings()
	if err != nil {
		return failBuild(err)
	}
	primitives := clock.Normalize(deps.Primitives)
	eng := engine.New()
	eng.SetPrimitives(primitives)
	fsmMgr := fsm.New(st)
	fsmMgr.SetClock(primitives.Now)
	var schedulerOwnership scheduler.Ownership = fence
	if opts.Managed {
		schedulerOwnership = managedSchedulerOwnership{fence: fence}
	}
	sched := scheduler.New(
		scheduler.WithPrimitives(primitives),
		scheduler.WithState(st),
		scheduler.WithNamespace("scheduler"),
		scheduler.WithOwnership(schedulerOwnership),
		scheduler.WithMissedPolicy(schedSettings.MissedPolicy),
		scheduler.WithMaxBackfill(schedSettings.MaxBackfill),
		scheduler.WithHistoryLimit(schedSettings.HistoryLimit),
		scheduler.WithHistoryRetention(schedSettings.HistoryRetention),
		scheduler.WithMaxRetainedJobs(schedSettings.MaxJobs),
		scheduler.WithClaimRetention(schedSettings.ClaimRetention),
		scheduler.WithCronDefaults(schedSettings.CronDefaults),
		scheduler.WithPersistError(func(err error) {
			logf("[scheduler %s] persist: %v", account.Key(), err)
		}),
		scheduler.WithOnError(func(name string, err error) {
			logf("[scheduler %s] %s: %v", account.Key(), name, err)
		}),
	)
	emitter := opts.Emitter
	var lazy *lazyEmitter
	if emitter == nil {
		lazy = &lazyEmitter{}
		emitter = lazy
	}
	services := accountServices(source, deps)
	services[plugin.ServiceScheduler] = schedSettings
	host, err := newPluginHost(plugin.HostConfig{
		Scope:          plugin.ScopeAccount,
		Account:        &account,
		Registry:       deps.Registry,
		Resolver:       deps.Resolver,
		Emitter:        emitter,
		Engine:         eng,
		State:          st,
		FSM:            fsmMgr,
		Scheduler:      sched,
		I18n:           deps.I18n,
		Logs:           accountLogs,
		Config:         cfg.Plugins,
		Services:       services,
		Disabled:       cfg.DisabledPlugins(),
		Logger:         accountLogger,
		Primitives:     primitives,
		Extensions:     deps.Extensions,
		AIToolCatalogs: []*ai.ToolHub{deps.AITools},
	})
	if err != nil {
		return failBuild(err)
	}
	cleanups.Push("plugin-host", func() error { return host.Stop(context.Background()) })
	if err := fsmMgr.Attach(eng); err != nil {
		return failBuild(err)
	}

	replyPolicy := effect.ReplyPolicy(ac.ReplyPolicy)
	if replyPolicy == "" {
		replyPolicy = effect.ReplyPolicyFail
	}
	outbox := opts.Outbox
	// 覆盖的 outbox 由调用方负责关闭；默认构建的交给 runtime 关闭。
	closeOutbox := opts.Outbox == nil
	if outbox == nil {
		var err error
		sentStore, closeSentFn, err := BuildSentStore(ctx, cfg, account)
		if err != nil {
			return failBuild(fmt.Errorf("sent store: %w", err))
		}
		cleanups.Push("sent-store", closeSentFn)
		send := func(ctx context.Context, e effect.Effect) error {
			ctx, span := observability.StartEffectSpan(ctx, e,
				attribute.String("account.key", account.Key()))
			defer span.End()
			// #184：不支持流式的平台只发送 Final 分片；非 Final 分片按成功丢弃。
			e, streamOK := transport.StreamFallback(transport.CapabilitiesOf(sink), e)
			if !streamOK {
				return nil
			}
			cmd, err := codec.Encode(e)
			if err != nil {
				span.RecordError(err)
				return err
			}
			_, err = sink.Send(ctx, cmd)
			if err != nil {
				span.RecordError(err)
			}
			return err
		}
		// 只在实际发送成功后发布 effect；DedupSend 在外层，重复抑制的发送
		// 不会再产生第二次 egress。
		send = publishEffectAfterSend(deps.Egress, account, send)
		send = effect.DedupSend(sentStore, send, 24*time.Hour)
		onError := func(e effect.Effect, err error) {
			logf("[outbox %s] %s: %v", account.Key(), e.DedupKey, err)
		}
		onDeadLetter := func(e effect.Effect, err error) {
			logf("[outbox %s] dead-letter %s: %v", account.Key(), e.DedupKey, err)
		}

		switch cfg.HA.Outbox.Backend {
		case "redis":
			// #536：Redis outbox 与 spool/state/dedup/sent 共用同一份共享 Redis 凭据。
			redisUser, redisPass := cfg.RedisCredentials()
			outbox, err = redisoutbox.Open(ctx, redisoutbox.Config{
				Account:      account,
				ReplyPolicy:  replyPolicy,
				Addr:         cfg.HA.Outbox.Addr,
				Username:     redisUser,
				Password:     redisPass,
				Workers:      settings.Workers,
				MaxAttempts:  3,
				RetryDelay:   time.Second,
				Fair:         cfg.QoS.FairPolicy(),
				Send:         send,
				OnError:      onError,
				OnDeadLetter: onDeadLetter,
			})
		default:
			outbox, err = fileoutbox.Open(ctx, fileoutbox.Config{
				Dir:          ac.OutboxDir,
				ReplyPolicy:  replyPolicy,
				Workers:      8,
				QueueSize:    256,
				MaxAttempts:  3,
				RetryDelay:   200 * time.Millisecond,
				Send:         send,
				OnError:      onError,
				OnDeadLetter: onDeadLetter,
			})
		}
		if err != nil {
			return failBuild(err)
		}
		if closeOutbox {
			created := outbox
			cleanups.Push("outbox", func() error { return created.Close(context.Background()) })
		}
	}

	replay := true
	// handle 在 rt.Prepare 成功后注册；OnStop 只移除自己，避免旧 runtime 抢走新句柄。
	sources := make([]transport.Source, 0, 1+len(connectorSources))
	sources = append(sources, source)
	sources = append(sources, connectorSources...)
	if len(connectorSources) > 0 {
		codec = connector.WrapPlatformCodec(codec, len(connectorSources))
	}
	var handle *AccountAdmin
	rt, err := runtime.New(runtime.Config{
		Account:           account,
		Sources:           sources,
		Codec:             codec,
		Spool:             sp,
		Outbox:            outbox,
		Handler:           eng,
		Dedup:             dedup,
		ReplyPolicy:       replyPolicy,
		Dependencies:      RuntimeDependencyStatuses(host.DependencyStatus),
		Media:             mediaStore(deps.Media),
		MediaPreparer:     mediaPreparer(deps.Media),
		PublishEvent:      publishEventFunc(deps.Egress),
		Lifecycle:         &accountLifecycle{host: host, sched: sched},
		ChatWorkers:       16,
		ChatQueueSize:     64,
		DispatchQueueSize: 1024,
		ChatBatch:         settings.DispatchBatch,
		InteractiveWeight: settings.InteractiveWeight,
		BulkWeight:        settings.BulkWeight,
		Quota:             quota,
		QuotaMode:         cfg.QoS.QuotaMode(),
		ReplayOnStart:     &replay,
		CloseOutbox:       closeOutbox,
		DeadLetter:        deadLetter,
		OnStop: func(ctx context.Context) error {
			if deps.Admin != nil && handle != nil {
				deps.Admin.Unregister(account, handle)
			}
			return cleanups.Transfer()()
		},
		Primitives:    primitives,
		EventDispatch: eventDispatchFunc(deps.EventDispatcher),
		Fence:         fence,
		OnError:       func(err error) { logf("[runtime %s] %v", account.Key(), err) },
	})
	if err != nil {
		return failBuild(err)
	}
	if err := rt.Prepare(ctx); err != nil {
		_ = rt.Stop(context.Background())
		return failBuild(err)
	}
	if deps.Admin != nil {
		handle = NewAccountAdmin(account, deps.Registry, host, fsmMgr, sched)
		handle.Engine = eng
		if opts.Managed {
			// #736：standby Prepared 但未 active/未持有 lease 的账号不暴露为可操作。
			handle.SetActivePredicate(rt.Active)
		}
		deps.Admin.Register(handle)
	}
	if lazy != nil {
		lazy.Set(rt)
	}
	return rt, nil
}

// RuntimeDependencyStatuses 把 plugin.DependencyStatus 投影为 runtime 自有
// 的窄类型，避免 runtime 反向依赖 plugin 包（#626/#627）。
func RuntimeDependencyStatuses(fn func() []plugin.DependencyStatus) func() []runtime.DependencyStatus {
	if fn == nil {
		return nil
	}
	return func() []runtime.DependencyStatus {
		src := fn()
		if len(src) == 0 {
			return nil
		}
		out := make([]runtime.DependencyStatus, 0, len(src))
		for _, st := range src {
			out = append(out, runtime.DependencyStatus{
				Plugin:   st.Plugin,
				Name:     st.Name,
				Scope:    string(st.Scope),
				Injected: uint64(st.Injected),
				Current:  uint64(st.Current),
				Present:  st.Present,
				Stale:    st.Stale,
				Known:    st.Known,
			})
		}
		return out
	}
}

// BuildEgress 按配置构造节点级出口 dispatcher（#237）；未启用时返回 (nil, nil)。
//
// dispatcher 由进程持有：账号运行时只通过 Deps.Egress 调用非阻塞的
// PublishEvent/PublishEffect，不负责关闭。
func BuildEgress(cfg *Config, logger *slog.Logger) (*egress.Dispatcher, error) {
	settings, err := cfg.EgressSettings()
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return nil, nil
	}
	return egress.New(settings, egress.WithLogger(logger))
}

// eventDispatchFunc 把 Dp. 事件分发器适配成 runtime.Config.EventDispatch。
func eventDispatchFunc(dispatcher plugin.EventDispatcher) func(context.Context, event.Event, effect.Emitter) error {
	if dispatcher == nil {
		return nil
	}
	return func(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
		return dispatcher.DispatchEvent(ctx, ev, emitter)
	}
}

// publishEventFunc 把 Deps.Egress 适配成 runtime.Config.PublishEvent。
func publishEventFunc(pub EgressPublisher) func(context.Context, event.Event) {
	if pub == nil {
		return nil
	}
	return func(ctx context.Context, ev event.Event) {
		pub.PublishEvent(ctx, ev)
	}
}

// publishEffectAfterSend 在发送成功后发布 effect；发送失败不发布。
//
// 它必须位于 effect.DedupSend 内层：被去重抑制的重复发送不会再产生 egress。
func publishEffectAfterSend(pub EgressPublisher, account identity.AccountRef, next effect.SendFunc) effect.SendFunc {
	if pub == nil {
		return next
	}
	return func(ctx context.Context, e effect.Effect) error {
		if err := next(ctx, e); err != nil {
			return err
		}
		pub.PublishEffect(ctx, account, e)
		return nil
	}
}

// BuildMedia 按配置构建节点级媒体缓存（#238）；未配置媒体缓存时返回 nil。
// backend=object 时构造共享 S3 兼容对象存储内容/上传缓存（#432）。
func BuildMedia(cfg *Config) (*media.Cache, error) {
	if cfg == nil || !cfg.Media.Enabled() {
		return nil, nil
	}
	key, err := cfg.MediaKey()
	if err != nil {
		return nil, err
	}
	ring, err := cfg.MediaKeyring()
	if err != nil {
		return nil, err
	}
	switch cfg.Media.BackendKind() {
	case "object":
		settings, err := cfg.MediaObjectStoreSettings()
		if err != nil {
			return nil, err
		}
		return media.NewCache(media.Config{
			Backend:           "object",
			Dir:               cfg.Media.Dir,
			MaxBytes:          cfg.Media.MaxBytes,
			MaxEntries:        cfg.Media.MaxEntries,
			TTL:               Duration(cfg.Media.TTL),
			UploadTTL:         Duration(cfg.Media.UploadTTL),
			EncryptKey:        key,
			Keyring:           ring,
			ObjectStoreConfig: &settings,
		})
	case "", "local":
		return media.NewCache(media.Config{
			Dir:        cfg.Media.Dir,
			MaxBytes:   cfg.Media.MaxBytes,
			MaxEntries: cfg.Media.MaxEntries,
			TTL:        Duration(cfg.Media.TTL),
			UploadTTL:  Duration(cfg.Media.UploadTTL),
			EncryptKey: key,
			Keyring:    ring,
		})
	default:
		return nil, fmt.Errorf("unsupported media backend %q", cfg.Media.Backend)
	}
}

func mediaStore(cache *media.Cache) media.Store {
	if cache == nil {
		return nil
	}
	return cache.Store
}

func mediaPreparer(cache *media.Cache) runtime.MediaPreparer {
	if cache == nil || cache.Store == nil {
		return nil
	}
	store := cache.Store
	return runtime.MediaPreparerFunc(func(ctx context.Context, e effect.Effect) (effect.Effect, error) {
		return media.PrepareEffect(ctx, store, e)
	})
}

// BuildIdentity 按配置构建节点级跨平台身份图（#234）。
//
// identity.enabled=false 时返回 (nil, no-op closer, nil)：插件 Host 不注入
// identity 服务，权限/警告继续按账号 + 平台 UID 存储，行为与旧版本一致。
// 启用后所有账号共享同一个 Hub；Hub 内部按租户给 namespace 加前缀，因此
// 同一租户可跨账号解析，不同租户互相不可见。
func BuildIdentity(ctx context.Context, cfg *Config) (identity.Manager, func() error, error) {
	noop := func() error { return nil }
	if cfg == nil || !cfg.Identity.Enabled {
		return nil, noop, nil
	}
	switch cfg.Identity.Backend {
	case "file":
		dir := strings.TrimSpace(cfg.Identity.Dir)
		if dir == "" {
			dir = filepath.Join("data", "identity")
		}
		s, err := filestore.Open(filestore.Config{Dir: dir, MaxEntries: cfg.Identity.MaxEntries})
		if err != nil {
			return nil, noop, fmt.Errorf("identity store: %w", err)
		}
		return identity.NewHub(s), noop, nil
	case "redis":
		addr := cfg.Identity.Addr
		if addr == "" {
			addr = cfg.State.Addr
		}
		if addr == "" {
			addr = cfg.HA.Spool.Addr
		}
		if addr == "" {
			addr = cfg.HA.Lease.Addr
		}
		redisUser, redisPass := cfg.RedisCredentials()
		s, err := redisstore.Open(ctx, redisstore.Config{
			Addr:     addr,
			Username: redisUser,
			Password: redisPass,
			Prefix:   "identity:",
		})
		if err != nil {
			return nil, noop, fmt.Errorf("identity store: %w", err)
		}
		return identity.NewHub(s), s.Close, nil
	case "", "memory":
		return identity.NewHub(state.NewMemory()), noop, nil
	default:
		return nil, noop, fmt.Errorf("unsupported identity backend %q", cfg.Identity.Backend)
	}
}

// BuildState 按配置构建账号状态存储。
//
// 启用 secrets.encryption（且 encrypt_state 未关闭）时用账号作用域信封加密包装
// 返回的存储；历史未加密记录按 allow_legacy_plaintext 策略兼容读取。
func BuildState(ctx context.Context, cfg *Config, ac AccountConfig) (state.Store, func() error, error) {
	return OpenStateStore(ctx, cfg, ac, StateBackendSpec{})
}

// dedupPrefix 返回按账号隔离的 Redis dedup 前缀（#632）。
//
// 旧版本使用全局 "dedup:" 前缀，多账号共享同一 Redis 时相同 receipt
// （如 Telegram update_id / Satori SN）会互相抑制；升级后旧键不会被复用，
// 可在维护窗口删除旧的全局 dedup:* 键或等待 Claim TTL 自然过期。
func dedupPrefix(account identity.AccountRef) string {
	return "dedup:" + account.Key() + ":"
}

// sentPrefix 返回按账号隔离的 Redis sent 前缀（#632）。
//
// 旧版本使用全局 "sent:" 前缀；升级后可删除旧的 sent:* 键或等待 TTL。
func sentPrefix(account identity.AccountRef) string {
	return "sent:" + account.Key() + ":"
}

// BuildDedup 按配置构建 worker-side claim 存储。
//
// account 用于隔离共享 Redis 的 dedup keyspace（#632）；若省略则保持
// 兼容调用方的全局前缀，生产路径（BuildRuntimeWithOptions）始终传入账号。
func BuildDedup(ctx context.Context, cfg *Config, account ...identity.AccountRef) (state.DedupStore, func() error, error) {
	if cfg.HA.Lease.Backend != "redis" && cfg.HA.Spool.Backend != "redis" {
		return state.NewMemoryDedup(), func() error { return nil }, nil
	}
	prefix := "dedup:"
	if len(account) > 0 {
		if err := account[0].Validate(); err != nil {
			return nil, nil, fmt.Errorf("dedup scope: %w", err)
		}
		prefix = dedupPrefix(account[0])
	}
	addr := cfg.HA.Spool.Addr
	if addr == "" {
		addr = cfg.HA.Lease.Addr
	}
	redisUser, redisPass := cfg.RedisCredentials()
	s, err := redisdedup.Open(ctx, redisdedup.Config{
		Addr:     addr,
		Username: redisUser,
		Password: redisPass,
		Prefix:   prefix,
	})
	if err != nil {
		return nil, nil, err
	}
	return s, s.Close, nil
}

// BuildSentStore 按配置构建出站去重存储。
//
// account 用于隔离共享 Redis 的 sent keyspace（#632）；若省略则保持
// 兼容调用方的全局前缀，生产路径始终传入账号。
func BuildSentStore(ctx context.Context, cfg *Config, account ...identity.AccountRef) (effect.SentStore, func() error, error) {
	if cfg.HA.Lease.Backend != "redis" && cfg.HA.Spool.Backend != "redis" && cfg.HA.Outbox.Backend != "redis" {
		return state.NewMemorySent(), func() error { return nil }, nil
	}
	prefix := "sent:"
	if len(account) > 0 {
		if err := account[0].Validate(); err != nil {
			return nil, nil, fmt.Errorf("sent scope: %w", err)
		}
		prefix = sentPrefix(account[0])
	}
	// #270：file outbox 的 addr 不参与后端选择，不能让残留的 localhost 地址
	// 在 node 模式里把 sent 去重状态带到本地 Redis。
	addr := ""
	if cfg.HA.Outbox.Backend == "redis" {
		addr = cfg.HA.Outbox.Addr
	}
	if addr == "" {
		addr = cfg.HA.Spool.Addr
	}
	if addr == "" {
		addr = cfg.HA.Lease.Addr
	}
	redisUser, redisPass := cfg.RedisCredentials()
	s, err := redissent.Open(ctx, redissent.Config{
		Addr:     addr,
		Username: redisUser,
		Password: redisPass,
		Prefix:   prefix,
	})
	if err != nil {
		return nil, nil, err
	}
	return s, s.Close, nil
}

// BuildSpool 按配置构建入口 spool。
func BuildSpool(ctx context.Context, cfg *Config, ac AccountConfig) (spool.Spool, func() error, error) {
	switch cfg.HA.Spool.Backend {
	case "wal":
		if err := os.MkdirAll(filepath.Dir(ac.SpoolDir), 0o755); err != nil {
			return nil, nil, err
		}
		s, err := wal.OpenConfig(wal.Config{
			Dir:              ac.SpoolDir,
			HistoryRetention: Duration(cfg.HA.Spool.HistoryRetention),
		})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	case "redis":
		// #305/#536：spool 与 state/outbox/dedup/sent/identity 共用 Redis 凭据；
		// 显式 ha.spool.username/password 优先，etcd/k8s 租约凭据绝不发送给 Redis。
		username, password := cfg.RedisCredentials()
		s, err := redisstream.Open(ctx, redisstream.Config{
			Account:  ac.AccountRef(),
			Addr:     cfg.HA.Spool.Addr,
			Username: username,
			Password: password,
		})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	default:
		return nil, nil, fmt.Errorf("unsupported spool backend %q", cfg.HA.Spool.Backend)
	}
}

// BuildTransport 按平台构建账号的 Source/Codec/Sink。
//
// 构造过程不连接平台，也不发起任何网络请求。媒体缓存为 nil；需要让
// Satori/WeChat 的上传路径复用缓存时使用 BuildTransportWithMedia。
func BuildTransport(ac AccountConfig) (transport.Source, transport.Codec, transport.Sink, error) {
	return BuildTransportWithMedia(ac, nil)
}

// BuildTransportWithMedia 是 BuildTransport 的显式媒体缓存版本（#238）。
func BuildTransportWithMedia(ac AccountConfig, mediaCache *media.Cache) (transport.Source, transport.Codec, transport.Sink, error) {
	return buildTransportWithMediaAndSpool(ac, mediaCache, nil)
}

// buildTransportWithMediaAndSpool 构造账号传输适配器，并把 spool 注入自包含
// webhook/interactions 适配器，使它们在返回平台 ACK 前完成 durable append（#349）。
//
// sp 必须是 BuildRuntimeWithOptions 按配额模式包装后的 GuardedSpool（#533）；
// 直接调用该函数的测试/离线路径可传任意 spool，不强制要求已包装。
func buildTransportWithMediaAndSpool(ac AccountConfig, mediaCache *media.Cache, sp spool.Spool) (transport.Source, transport.Codec, transport.Sink, error) {
	account := ac.AccountRef()
	switch ac.Platform {
	case "onebot":
		a, err := onebot.New(onebot.Config{
			Account:           account,
			Mode:              ac.OneBot.Mode,
			ListenAddr:        ac.OneBot.Listen,
			WSURL:             ac.OneBot.WSURL,
			APIURL:            ac.OneBot.APIURL,
			Secret:            ac.OneBot.Secret,
			Path:              ac.OneBot.Path,
			AccessToken:       ac.OneBot.Token,
			AllowedOrigins:    ac.OneBot.AllowedOrigins,
			ReadHeaderTimeout: Duration(ac.OneBot.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.OneBot.ReadTimeout),
			IdleTimeout:       Duration(ac.OneBot.IdleTimeout),
			APITimeout:        Duration(ac.OneBot.APITimeout),
			EnrichQuote:       ac.OneBot.EnrichQuote,
			Spool:             sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "telegram":
		a, err := telegram.New(telegram.Config{
			Account:           account,
			Token:             ac.Telegram.Token,
			BaseURL:           ac.Telegram.BaseURL,
			Mode:              ac.Telegram.Mode,
			ListenAddr:        ac.Telegram.Listen,
			Path:              ac.Telegram.Path,
			WebhookSecret:     ac.Telegram.WebhookSecret,
			PollTimeout:       Duration(ac.Telegram.PollTimeout),
			ReadHeaderTimeout: Duration(ac.Telegram.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.Telegram.ReadTimeout),
			IdleTimeout:       Duration(ac.Telegram.IdleTimeout),
			Spool:             sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "milky":
		a, err := milky.New(milky.Config{
			Account:     account,
			BaseURL:     ac.Milky.BaseURL,
			AccessToken: ac.Milky.AccessToken,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "satori":
		a, err := satori.New(satori.Config{
			Account:    account,
			ServerURL:  ac.Satori.ServerURL,
			Token:      ac.Satori.Token,
			Version:    ac.Satori.Version,
			Mode:       ac.Satori.Mode,
			ListenAddr: ac.Satori.Listen,
			Path:       ac.Satori.Path,
			// #185：原生 internal 调用的 Satori-Platform/Satori-User-ID。
			Platform:          ac.Satori.Platform,
			UserID:            ac.Satori.UserID,
			ReadHeaderTimeout: Duration(ac.Satori.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.Satori.ReadTimeout),
			IdleTimeout:       Duration(ac.Satori.IdleTimeout),
			MediaCache:        mediaCache,
			// #537：webhook 返回 2xx 前先 durable append。
			Spool: sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "discord":
		a, err := discord.New(discord.Config{
			Account:           account,
			Token:             ac.Discord.Token,
			Mode:              ac.Discord.Mode,
			ListenAddr:        ac.Discord.Listen,
			Path:              ac.Discord.Path,
			PublicKey:         ac.Discord.PublicKey,
			ReplayWindow:      Duration(ac.Discord.ReplayWindow),
			ReadHeaderTimeout: Duration(ac.Discord.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.Discord.ReadTimeout),
			IdleTimeout:       Duration(ac.Discord.IdleTimeout),
			Spool:             sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "qq":
		a, err := qq.New(qq.Config{
			Account:           account,
			AppID:             ac.QQ.AppID,
			AppSecret:         ac.QQ.AppSecret,
			Mode:              ac.QQ.Mode,
			BaseURL:           ac.QQ.BaseURL,
			TokenURL:          ac.QQ.TokenURL,
			ListenAddr:        ac.QQ.Listen,
			Path:              ac.QQ.Path,
			Intents:           ac.QQ.Intents,
			ShardID:           ac.QQ.ShardID,
			ShardCount:        ac.QQ.ShardCount,
			ReplayWindow:      Duration(ac.QQ.ReplayWindow),
			TrustedMediaHosts: ac.QQ.TrustedMediaHosts,
			ReadHeaderTimeout: Duration(ac.QQ.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.QQ.ReadTimeout),
			IdleTimeout:       Duration(ac.QQ.IdleTimeout),
			Spool:             sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "wechat":
		a, err := wechat.New(wechat.Config{
			Account:           account,
			BotID:             ac.WeChat.BotID,
			Mode:              ac.WeChat.Mode,
			Secret:            ac.WeChat.Secret,
			Token:             ac.WeChat.Token,
			EncodingAESKey:    ac.WeChat.EncodingAESKey,
			Endpoint:          ac.WeChat.Endpoint,
			ListenAddr:        ac.WeChat.Listen,
			Path:              ac.WeChat.Path,
			ReconnectDelay:    Duration(ac.WeChat.ReconnectDelay),
			MaxReconnect:      ac.WeChat.MaxReconnect,
			DialTimeout:       Duration(ac.WeChat.DialTimeout),
			ReplayWindow:      Duration(ac.WeChat.ReplayWindow),
			ReadHeaderTimeout: Duration(ac.WeChat.ReadHeaderTimeout),
			ReadTimeout:       Duration(ac.WeChat.ReadTimeout),
			IdleTimeout:       Duration(ac.WeChat.IdleTimeout),
			MediaCache:        mediaCache,
			Spool:             sp,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "terminal":
		a, err := terminal.New(terminal.Config{
			Account: account,
			ChatID:  ac.Terminal.ChatID,
			Prompt:  ac.Terminal.Prompt,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	default:
		return nil, nil, nil, fmt.Errorf("unsupported platform %q", ac.Platform)
	}
}

// BuildCodec 只构造账号的 Codec；不连接、不发送。
func BuildCodec(ac AccountConfig) (transport.Codec, error) {
	_, codec, _, err := BuildTransport(ac)
	return codec, err
}

// BuildDLQ 构建 handler 死信追加器；未启用时返回 no-op closer。
func BuildDLQ(cfg *Config, ac AccountConfig) (func(context.Context, event.Event, error) error, func() error, error) {
	dir := cfg.AccountDLQDir(ac)
	if dir == "" {
		return nil, func() error { return nil }, nil
	}
	policy, err := cfg.DLQ.Retention.Policy()
	if err != nil {
		return nil, func() error { return nil }, fmt.Errorf("dlq.retention: %w", err)
	}
	f, err := dlq.OpenWithOptions(filepath.Join(dir, "handler.jsonl"), dlq.Options{Retention: policy})
	if err != nil {
		// #208：失败时也要返回可调用的 closer。buildRuntime 的错误清理路径会直接
		// 调用 closeDLQ()；返回 nil 会让 nil 函数调用 panic，掩盖真正的配置错误。
		return nil, func() error { return nil }, err
	}
	return f.Append, f.Close, nil
}

// OfflineOptions 是离线（回放）账号构造选项。
type OfflineOptions struct {
	// Emitter 是记录型 emitter（必填）；所有 effect 都会进入它而不是平台。
	Emitter effect.Emitter
	// State 覆盖状态存储；nil 时使用进程内 memory store（不读生产状态）。
	State state.Store
	// Codec 覆盖编解码器；nil 时按账号平台构造。
	Codec transport.Codec
	// Clock 是 engine TTL/one-shot 判定时钟；nil 时使用 time.Now。
	// 兼容旧调用；若同时设置 Primitives.Clock 则 Clock 优先。
	Clock func() time.Time
	// Primitives 是注入的时间/随机/ID 原语（#441）；零值字段补齐真实实现。
	Primitives clock.Source
}

// OfflineAccount 是仅供离线回放使用的账号构造结果。
//
// 它只 Prepare 插件（注册 matcher），不 Activate：scheduler 不启动、插件
// 定时器不运行、没有 source/sink/outbox，也不会注入平台 service。
type OfflineAccount struct {
	Account   identity.AccountRef
	Engine    *engine.Engine
	Host      *plugin.Host
	FSM       *fsm.Manager
	Scheduler *scheduler.Scheduler
	Codec     transport.Codec
}

// BuildOffline 构造离线回放账号（#231）。
func BuildOffline(ctx context.Context, cfg *Config, ac AccountConfig, deps Deps, opts OfflineOptions) (*OfflineAccount, error) {
	if opts.Emitter == nil {
		return nil, errors.New("app: offline emitter is required")
	}
	account := ac.AccountRef()
	st := opts.State
	if st == nil {
		st = state.NewMemory()
	}
	// 与生产 BuildState 保持一致：启用状态加密时，即使调用方传入裸 store
	// 也在这里套上账号作用域信封包装，保证插件 Get/List 永远看到明文（#535）。
	var err error
	st, err = WrapStateEncryption(cfg, ac, st)
	if err != nil {
		return nil, fmt.Errorf("state encryption: %w", err)
	}
	st = state.Scoped(st, account.Key())
	codec := opts.Codec
	if codec == nil {
		var err error
		codec, err = BuildCodec(ac)
		if err != nil {
			return nil, err
		}
	}
	codec = transport.WithRedrive(codec)
	primitives := opts.Primitives
	if opts.Clock != nil {
		primitives.Clock = clock.Func(opts.Clock)
	}
	primitives = clock.Normalize(primitives)
	eng := engine.New()
	eng.SetPrimitives(primitives)
	fsmMgr := fsm.New(st)
	fsmMgr.SetClock(primitives.Now)
	schedOpts := []scheduler.Option{scheduler.WithPrimitives(primitives)}
	if schedSettings, err := cfg.Scheduler.Settings(); err == nil {
		schedOpts = append(schedOpts, scheduler.WithCronDefaults(schedSettings.CronDefaults))
	}
	sched := scheduler.New(schedOpts...)
	accountLogs, accountLogger, _ := accountLogging(deps.Logs, deps.Logger, deps.Redactor, account.Key())
	host, err := newPluginHost(plugin.HostConfig{
		Scope:          plugin.ScopeAccount,
		Account:        &account,
		Registry:       deps.Registry,
		Resolver:       deps.Resolver,
		Emitter:        opts.Emitter,
		Engine:         eng,
		State:          st,
		FSM:            fsmMgr,
		Scheduler:      sched,
		I18n:           deps.I18n,
		Logs:           accountLogs,
		Config:         cfg.Plugins,
		Services:       offlineServices(deps),
		Disabled:       cfg.DisabledPlugins(),
		Logger:         accountLogger,
		Primitives:     primitives,
		Extensions:     deps.Extensions,
		AIToolCatalogs: []*ai.ToolHub{deps.AITools},
	})
	if err != nil {
		return nil, err
	}
	if err := fsmMgr.Attach(eng); err != nil {
		_ = host.Stop(context.Background())
		return nil, err
	}
	if err := host.Prepare(ctx); err != nil {
		_ = host.Stop(context.Background())
		return nil, fmt.Errorf("plugin prepare: %w", err)
	}
	return &OfflineAccount{
		Account:   account,
		Engine:    eng,
		Host:      host,
		FSM:       fsmMgr,
		Scheduler: sched,
		Codec:     codec,
	}, nil
}

// Close 逆序拆除离线账号；不触碰 spool/outbox/生产状态。
func (a *OfflineAccount) Close(ctx context.Context) error {
	if a == nil || a.Host == nil {
		return nil
	}
	return a.Host.Stop(ctx)
}

// accountLifecycle 把插件 Host 与账号级 scheduler 绑定到租约生命周期：
// Prepare 只构造；Activate（拿到租约后）才启动定时任务。
type accountLifecycle struct {
	host  *plugin.Host
	sched *scheduler.Scheduler
}

func (l *accountLifecycle) Prepare(ctx context.Context) error {
	return l.host.Prepare(ctx)
}

func (l *accountLifecycle) Activate(ctx context.Context) error {
	if err := l.host.Activate(ctx); err != nil {
		return err
	}
	if err := l.sched.Start(); err != nil {
		_ = l.host.Stop(ctx)
		return err
	}
	return nil
}

func (l *accountLifecycle) Stop(ctx context.Context) error {
	schedErr := l.sched.Stop(ctx)
	hostErr := l.host.Stop(ctx)
	return errors.Join(schedErr, hostErr)
}

// ReloadPluginConfig 把运行期新插件配置交给 Host 原子校验/替换（#440）。
func (l *accountLifecycle) ReloadPluginConfig(ctx context.Context, name string, raw map[string]any) error {
	if l == nil || l.host == nil {
		return nil
	}
	return l.host.ReloadPluginConfig(ctx, name, raw)
}

// ReloadSchedulerJobs 把新的 scheduler.jobs 配置交给 Host 的 jobs 插件热替换（#554）。
func (l *accountLifecycle) ReloadSchedulerJobs(ctx context.Context, cfg scheduler.ServiceConfig) error {
	if l == nil || l.host == nil {
		return nil
	}
	return l.host.ReloadSchedulerJobs(ctx, cfg)
}

// lazyEmitter 允许插件在 Runtime 创建前拿到 Emitter，Runtime 就绪后再绑定。
type lazyEmitter struct {
	mu     sync.RWMutex
	target effect.Emitter
}

func (l *lazyEmitter) Set(e effect.Emitter) {
	l.mu.Lock()
	l.target = e
	l.mu.Unlock()
}

func (l *lazyEmitter) Emit(ctx context.Context, e effect.Effect) error {
	l.mu.RLock()
	target := l.target
	l.mu.RUnlock()
	if target == nil {
		return runtime.ErrNotActive
	}
	return target.Emit(ctx, e)
}
