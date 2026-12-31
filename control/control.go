// Package control 提供 v2 的 admin HTTP API 与 Prometheus metrics。
//
// 读路径暴露账号/租约/积压/健康状态；写路径（#187）只覆盖可安全回滚的运维动作：
// drain、插件 reload/enable/disable、FSM 会话取消、任务 run/cancel、配置重载与
// 持久化配置写入（#452）。
// 所有写请求都要通过角色鉴权、可选幂等键与审计落盘，避免 admin 面成为无记录的
// 第二个副作用源。
package control

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// Config 是 admin server 配置。
type Config struct {
	// AuditStore 可选；非 nil 时持久化审计并启用 GET /api/v1/logs。
	AuditStore AuditStore
	// Idempotency 可选；为空时使用进程内 24h 存储。
	Idempotency IdempotencyStore
	// Engine 可选；非 nil 时提供账号级 engine 查询、matcher 分组启停与全局 Block 控制端点（#713）。
	Engine EngineControl
	// LogSource 可选；为 SSE 日志流提供日志尾读与订阅（#430）。
	LogSource LogSource
	// Accounts 返回当前 owner 账号；默认返回空。
	Accounts func() []runtime.AccountStatus
	// Drains 可选；返回 drain/handover 累计快照（#236）。
	Drains func() runtime.DrainMetrics
	// Drain 可选；非 nil 时提供 POST /api/v1/accounts/{tenant}/{platform}/{account}/drain。
	Drain func(context.Context, identity.AccountRef) (runtime.DrainResult, error)
	// DrainAll 可选；非 nil 时提供 POST /api/v1/accounts/drain-all（#430）。
	DrainAll func(context.Context) ([]runtime.DrainResult, error)
	// Resume 可选；非 nil 时提供 POST /api/v1/accounts/{tenant}/{platform}/{account}/resume（#430）。
	Resume func(context.Context, identity.AccountRef) (runtime.ResumeResult, error)
	// Audit 可选；写操作审计回调，用于把记录转发到外部 sink。
	Audit func(AuditEvent)
	// Plugins 可选；非 nil 时提供插件 reload/enable/disable 写端点。
	Plugins func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error)
	// FSMCancel 可选；非 nil 时提供 FSM 会话取消端点。
	FSMCancel func(context.Context, FSMRef) error
	// JobAction 可选；非 nil 时提供任务 run/cancel 端点。
	JobAction func(context.Context, JobRef, JobAction) (JobState, error)
	// JobList/JobStatus/JobHistory 可选；非 nil 时提供只读任务/历史查询端点（#431）。
	JobList    func(context.Context, identity.AccountRef) ([]JobState, error)
	JobStatus  func(context.Context, JobRef) (JobState, error)
	JobHistory func(context.Context, JobRef, int) ([]JobRecord, error)
	// JobMetrics 可选；返回 scheduler/job 累计指标快照（#431）。
	JobMetrics func() []JobMetric
	// JobListAll 可选；返回跨账号作业列表（GET /api/v1/jobs，#430）。
	JobListAll func(context.Context) ([]JobListEntry, error)
	// FSMList 可选；返回跨账号活动 FSM 会话（GET /api/v1/fsm，#430）。
	FSMList func(context.Context) ([]FSMSessionEntry, error)
	// PluginInventory 可选；返回插件清单，用于 GET /api/v1/plugins 与健康合并（#430）。
	PluginInventory func() []PluginInventoryEntry
	// DLQList 可选；返回 egress 死信摘要记录（不暴露原始 body，#430）。
	DLQList func(context.Context, string) ([]egress.DLQRecord, error)
	// MediaEntries 可选；返回媒体缓存条目元数据快照（#430）。
	MediaEntries func() []media.Entry
	// IdentityEnabled/IdentityList 可选；暴露跨平台身份图只读视图（#430）。
	IdentityEnabled func() bool
	IdentityList    func(context.Context, string) ([]identity.User, error)
	// PlacementReport 可选；返回 placement 策略/watch 状态（#430）。
	PlacementReport func() runtime.PlacementReport
	// PlacementRebalance 可选；执行或 dry-run 一次 placement 再平衡（#430）。
	PlacementRebalance func(context.Context, bool) (runtime.PlacementRebalanceResult, error)
	// PlacementReload 可选；从最新已接受配置重新加载 placement 策略（owner，#430）。
	PlacementReload func(context.Context) (runtime.PlacementPolicy, error)
	// Now 可选时钟注入（测试确定性用）；默认 time.Now。
	Now func() time.Time
	// ConfigReload 可选；非 nil 时提供 owner-only 的 POST /api/v1/config/reload。
	ConfigReload func(context.Context) (ConfigReloadResult, error)
	// ConfigWrite 可选；非 nil 时提供 owner-only 的 PUT /api/v1/config。
	// raw 是请求体中的完整 YAML 配置；回调负责校验、原子持久化、备份/回滚与
	// 热加载，返回脱敏后的结果。校验拒绝用 *OpError{Kind: OpConflict}，持久化
	// 失败用 OpInternal，取消/超时返回包装后的 context 错误。
	ConfigWrite func(context.Context, []byte) (ConfigWriteResult, error)
	// ConfigWriteConditional 可选；提供带 If-Match 乐观并发令牌的 PUT /api/v1/config。
	// 与 ConfigWrite 语义一致，但必须先校验 expectedRevision 与当前配置摘要匹配
	// （不匹配返回 ErrRevisionConflict），再执行写入。
	ConfigWriteConditional func(context.Context, []byte, string) (ConfigWriteResult, error)
	// ConfigRead 可选；非 nil 时提供 owner-only 的 GET /api/v1/config。
	// 返回脱敏配置快照、revision、secret-ref 元数据与最近重载状态。
	ConfigRead func(context.Context) (ConfigReadResult, error)
	// ConfigValidate 可选；非 nil 时提供 owner-only 的 POST /api/v1/config/validate。
	// 只校验与 diff，不持久化、不触达运行期状态；错误应为脱敏后的 *OpError。
	ConfigValidate func(context.Context, []byte, string) (ConfigValidateResult, error)
	// ConfigRollback 可选；非 nil 时提供 owner-only 的 POST /api/v1/config/rollback。
	// 原子恢复 <config>.bak 并校验/应用；expectedRevision 非空时先校验当前修订。
	ConfigRollback func(context.Context, string) (ConfigRollbackResult, error)
	// Ready 可选；返回非 nil 时 /readyz 为 503，错误文本写入响应 error 字段。
	// #267 生产接线会把未就绪账号的 runtime Health reason/last_error 带入错误。
	Ready func(context.Context) error
	// Doctor 可选；非 nil 时提供 GET /api/v1/doctor（安全子集，离线检查）。
	Doctor func(context.Context) doctor.Report
	// Reload 可选；非 nil 时把配置热加载状态写入 /healthz 的 config_reload 字段。
	// 该状态不影响 /readyz：一次失败的重载不会让节点退出就绪。
	Reload func() ReloadStatus
	// MediaStats 可选；非 nil 时暴露 media cache 容量/命中指标（#238）。
	MediaStats func() media.Stats
	// MediaHealth 可选；非 nil 时 /healthz 与 /api/v1/media 暴露媒体后端健康状态（#432）。
	MediaHealth func(context.Context) error
	// MediaKeyStatus 可选；非 nil 时暴露媒体 at-rest 旧 key 对象数量指标（#583）。
	MediaKeyStatus func(context.Context) (media.KeyReport, error)
	// EgressStats 可选；非 nil 时暴露出口订阅投递/失败/丢弃/队列/DLQ 指标（#237）。
	EgressStats func() []egress.SubscriptionStats
	// ConnectorStats 可选；非 nil 时暴露账号连接器状态指标与 GET /api/v1/connectors（#439）。
	ConnectorStats func() []connector.Stats
	// Registry 可选；默认新建独立 registry。
	Registry *prometheus.Registry
	// Extensions 可选；插件扩展注册表（#426）。非 nil 时暴露插件命名空间
	// 指标（并入 GET /metrics）、GET /api/v1/plugins/health 与插件 admin 路由。
	Extensions *plugin.ExtensionRegistry
	// SecretValues 可选动态敏感值源（配置热加载后可更新）；与 Secrets 合并。
	SecretValues func() []string
	// Node 是节点标识，写入响应与 metrics label。
	Node string
	// Version 是 distribution 版本的兼容字段，可为空。
	Version string
	// DistributionVersion 是 distribution 版本；空时回落到 Version。
	DistributionVersion string
	// FrameworkVersion 是 framework 版本（v2.x.y），可为空。
	FrameworkVersion string
	// Commit 是构建提交，可为空。
	Commit string
	// Addr 是监听地址，如 127.0.0.1:8090。
	Addr string
	// Tokens 是命名 token 规则（#187）；非空时所有非健康检查端点都要求
	// Bearer 鉴权。
	Tokens []TokenRule
	// Secrets 是静态敏感值列表（#429）；额外用于脱敏响应、审计与错误。
	Secrets []string
	// DrainTimeout 是单个 drain 请求的上限，默认 30s。
	DrainTimeout time.Duration
	// WriteTimeout 是单个写请求的上限，默认 30s。
	WriteTimeout time.Duration
	// SSEMaxSubscribers/SSESubscriberBuffer/SSEHeartbeat 控制 SSE 有界订阅（#430）。
	SSEMaxSubscribers   int
	SSESubscriberBuffer int
	SSEHeartbeat        time.Duration
	// PluginMetricTimeout 是单个插件指标采集回调的超时；<=0 使用默认 2s。
	PluginMetricTimeout time.Duration
	// PProf 为 true 时在 admin mux 上挂载 /debug/pprof/。
	// 端点复用 admin 的 token/回环校验；默认关闭。
	PProf bool
	// PluginHealthAffectsReady 为 true 时，任一插件上报 unhealthy 会让 /readyz
	// 返回 503；默认 false（插件健康只用于观测，不静默影响运行时就绪）。
	PluginHealthAffectsReady bool
}

// Server 是 admin HTTP server。
type Server struct {
	cfg      Config
	registry *prometheus.Registry
	started  time.Time
	tokens   []TokenRule
	now      func() time.Time

	events   *sseBroker
	stopCh   chan struct{}
	stopOnce sync.Once

	// stopStarted/stopDone/stopErr 由 mu 保护；并发 Stop 等待同一关闭流程并
	// 观察一致结果（#565/#571）。
	stopStarted bool
	stopDone    chan struct{}
	stopErr     error

	keyMu    sync.Mutex
	keyLocks map[string]*keyLock

	mu   sync.Mutex
	http *http.Server
	ln   net.Listener
}

// New 创建 admin server，但不监听端口。
func New(cfg Config) (*Server, error) {
	if cfg.Addr == "" {
		return nil, errors.New("control: addr is required")
	}
	if cfg.Node == "" {
		return nil, errors.New("control: node is required")
	}
	if cfg.Accounts == nil {
		cfg.Accounts = func() []runtime.AccountStatus { return nil }
	}
	if cfg.Drains == nil {
		cfg.Drains = func() runtime.DrainMetrics { return runtime.DrainMetrics{} }
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = 30 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	if cfg.PluginMetricTimeout <= 0 {
		cfg.PluginMetricTimeout = 2 * time.Second
	}
	if cfg.PluginMetricTimeout > 30*time.Second {
		cfg.PluginMetricTimeout = 30 * time.Second
	}
	if cfg.SSEMaxSubscribers <= 0 {
		cfg.SSEMaxSubscribers = defaultSSEMaxSubscribers
	}
	if cfg.SSEMaxSubscribers > maxSSEMaxSubscribers {
		cfg.SSEMaxSubscribers = maxSSEMaxSubscribers
	}
	if cfg.SSESubscriberBuffer <= 0 {
		cfg.SSESubscriberBuffer = defaultSSESubscriberBuf
	}
	if cfg.SSESubscriberBuffer > maxSSESubscriberBuf {
		cfg.SSESubscriberBuffer = maxSSESubscriberBuf
	}
	if cfg.SSEHeartbeat <= 0 {
		cfg.SSEHeartbeat = defaultSSEHeartbeat
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	tokens, err := normalizeTokenRules(cfg.Tokens)
	if err != nil {
		return nil, err
	}
	if cfg.Idempotency == nil {
		cfg.Idempotency = NewMemoryIdempotencyStore(DefaultIdempotencyTTL)
	}
	// Version 是旧字段；调用方只传其中任意一个时保持一致。
	if cfg.Version == "" {
		cfg.Version = cfg.DistributionVersion
	}
	if cfg.DistributionVersion == "" {
		cfg.DistributionVersion = cfg.Version
	}
	// 未配置 token 时只允许绑定回环地址，避免 admin/metrics 意外暴露到公网。
	// 需要对外提供服务时必须显式配置 token。
	if len(tokens) == 0 && !IsLoopbackListen(cfg.Addr) {
		return nil, fmt.Errorf("control: admin token is required when listening on non-loopback address %q", cfg.Addr)
	}
	registry := cfg.Registry
	if registry == nil {
		registry = prometheus.NewRegistry()
	}
	for _, c := range []prometheus.Collector{
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		if err := registry.Register(c); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register runtime metrics: %w", err)
			}
		}
	}
	s := &Server{
		cfg: cfg, registry: registry, started: cfg.Now().UTC(), tokens: tokens, now: cfg.Now,
		events: newSSEBroker(cfg.SSEMaxSubscribers, cfg.SSESubscriberBuffer),
		stopCh: make(chan struct{}), keyLocks: make(map[string]*keyLock),
	}
	collector := newAccountCollector(cfg.Node, cfg.Version, cfg.DistributionVersion, cfg.FrameworkVersion, cfg.Commit, cfg.Accounts, cfg.Drains)
	if err := registry.Register(collector); err != nil {
		if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
			return nil, fmt.Errorf("control: register metrics: %w", err)
		}
	}
	if cfg.MediaStats != nil {
		if err := registry.Register(newMediaCollector(cfg.Node, cfg.MediaStats, cfg.MediaKeyStatus)); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register media metrics: %w", err)
			}
		}
	}
	if cfg.EgressStats != nil {
		if err := registry.Register(newEgressCollector(cfg.Node, cfg.EgressStats)); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register egress metrics: %w", err)
			}
		}
	}
	if cfg.ConnectorStats != nil {
		if err := registry.Register(newConnectorCollector(cfg.Node, cfg.ConnectorStats)); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register connector metrics: %w", err)
			}
		}
	}
	if cfg.Extensions != nil {
		pluginMetrics := newPluginMetricsCollector(cfg.Node, cfg.Extensions, tokenSecretValues(tokens), cfg.PluginMetricTimeout)
		if err := registry.Register(pluginMetrics); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register plugin metrics: %w", err)
			}
		}
	}
	if err := registerOpsMetrics(registry, newOpsMetricsCollector(cfg.Node, s.events, cfg.PlacementReport)); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /api/v1/accounts", s.handleAccounts)
	mux.HandleFunc("GET /api/v1/leases", s.handleLeases)
	mux.HandleFunc("GET /api/v1/shards", s.handleShards)
	mux.HandleFunc("GET /api/v1/media", s.handleMedia)
	// #430：统一分页只读端点；现有端点保持不变。
	mux.HandleFunc("GET /api/v1/plugins", s.handlePluginList)
	mux.HandleFunc("GET /api/v1/jobs", s.handleJobList)
	mux.HandleFunc("GET /api/v1/fsm", s.handleFSMList)
	mux.HandleFunc("GET /api/v1/spool", s.handleSpoolList)
	mux.HandleFunc("GET /api/v1/dlq", s.handleDLQList)
	mux.HandleFunc("GET /api/v1/egress", s.handleEgressList)
	mux.HandleFunc("GET /api/v1/media/entries", s.handleMediaEntries)
	mux.HandleFunc("GET /api/v1/identity", s.handleIdentityList)
	mux.HandleFunc("GET /api/v1/placement", s.handlePlacementList)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	mux.HandleFunc("POST /api/v1/placement/rebalance", s.handlePlacementRebalance)
	mux.HandleFunc("POST /api/v1/placement/reload", s.handlePlacementReload)
	if cfg.ConnectorStats != nil {
		mux.HandleFunc("GET /api/v1/connectors", s.handleConnectors)
	}
	// 账号 key 是 tenant/platform/account 三段；用三个 path value 避免 URL
	// 转义 '/' 在某些代理上被重新解码的问题（#236）。
	if cfg.Drain != nil {
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/drain", s.handleDrain)
	}
	if cfg.DrainAll != nil {
		mux.HandleFunc("POST /api/v1/accounts/drain-all", s.handleDrainAll)
	}
	if cfg.Resume != nil {
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/resume", s.handleResume)
	}
	if cfg.Plugins != nil {
		mux.HandleFunc("POST /api/v1/plugins/{name}/reload", s.pluginHandler(PluginReload))
		mux.HandleFunc("POST /api/v1/plugins/{name}/enable", s.pluginHandler(PluginEnable))
		mux.HandleFunc("POST /api/v1/plugins/{name}/disable", s.pluginHandler(PluginDisable))
	}
	if cfg.Engine != nil {
		// #713：engine 控制/introspection 端点按账号定位，避免多账号节点上
		// "the engine" 指代含糊；读取需要 viewer+，写操作走 operator+ 审计/幂等路径。
		mux.HandleFunc("GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/commands", s.handleEngineCommands)
		mux.HandleFunc("GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers", s.handleEngineMatchers)
		mux.HandleFunc("GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups", s.handleEngineGroups)
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups/{name}/enable", s.engineGroupHandler(true))
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups/{name}/disable", s.engineGroupHandler(false))
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/global/enable", s.engineGlobalHandler(true))
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/global/disable", s.engineGlobalHandler(false))
	}
	if cfg.FSMCancel != nil {
		// 账号 key 用三个 path value，避免代理重新解码 %2F（与 drain 一致）。
		mux.HandleFunc("POST /api/v1/fsm/{tenant}/{platform}/{account}/{machine}/{chat}/{user}/cancel", s.fsmCancelHandler)
	}
	if cfg.JobAction != nil {
		// 任务名可能包含 '/'（插件常用 "<plugin>/<job>" 前缀）；用尾部通配捕获后
		// 在 handler 内按规范三段账号形态解析。
		mux.HandleFunc("POST /api/v1/jobs/{rest...}", s.jobHandler)
	}
	if cfg.JobList != nil || cfg.JobStatus != nil || cfg.JobHistory != nil {
		mux.HandleFunc("GET /api/v1/jobs/{rest...}", s.jobReadHandler)
	}
	if cfg.JobMetrics != nil {
		if err := registry.Register(newJobMetricsCollector(cfg.Node, cfg.JobMetrics)); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				return nil, fmt.Errorf("control: register job metrics: %w", err)
			}
		}
	}
	if cfg.ConfigReload != nil {
		mux.HandleFunc("POST /api/v1/config/reload", s.configReloadHandler)
	}
	if cfg.ConfigRead != nil {
		mux.HandleFunc("GET /api/v1/config", s.configReadHandler)
	}
	if cfg.ConfigValidate != nil {
		mux.HandleFunc("POST /api/v1/config/validate", s.configValidateHandler)
	}
	if cfg.ConfigRollback != nil {
		mux.HandleFunc("POST /api/v1/config/rollback", s.configRollbackHandler)
	}
	if cfg.ConfigWrite != nil {
		mux.HandleFunc("PUT /api/v1/config", s.configWriteHandler)
	}
	if cfg.AuditStore != nil {
		mux.HandleFunc("GET /api/v1/logs", s.logsHandler)
	}
	if cfg.Doctor != nil {
		mux.HandleFunc("GET /api/v1/doctor", s.handleDoctor)
	}
	if cfg.Extensions != nil {
		mux.HandleFunc("GET /api/v1/plugins/health", s.handlePluginHealth)
		// 插件自定义 admin 路由统一挂在 /api/v1/plugins/<plugin>/<relative...>；
		// 固定端点的更具体 pattern 优先级更高，动态路由按请求时注册表快照分派。
		mux.HandleFunc("/api/v1/plugins/", s.handlePluginAdminRoute)
	}
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
	}))
	if cfg.PProf {
		// pprof 与 admin API 共用同一个受保护 mux：token 非空时要求 Bearer，
		// 空 token 只能绑定回环地址（New 已校验）。
		registerPProf(mux)
	}
	s.http = &http.Server{
		Handler:           s.auth(s.redactMiddleware(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	return s, nil
}

// redactionSecrets 汇总 admin token、配置密钥值与扩展密钥（去重排序）。
func (s *Server) redactionSecrets() []string {
	set := make(map[string]struct{})
	add := func(values []string) {
		for _, v := range values {
			if v != "" {
				set[v] = struct{}{}
			}
		}
	}
	for _, rule := range s.tokens {
		add([]string{rule.Token})
	}
	if s.cfg.Secrets != nil {
		add(s.cfg.Secrets)
	}
	if s.cfg.SecretValues != nil {
		add(s.cfg.SecretValues())
	}
	if s.cfg.Extensions != nil {
		add(s.cfg.Extensions.Secrets())
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// redactMiddleware 对 API/指标响应正文做纵深脱敏（pprof 二进制输出除外）。
func (s *Server) redactMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/debug/pprof") {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&redactResponseWriter{ResponseWriter: w, s: s}, r)
	})
}

type redactResponseWriter struct {
	http.ResponseWriter
	s *Server
}

func (w *redactResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// 默认以纯文本 + nosniff 输出，防止未显式设置 Content-Type 的响应被浏览器嗅探为 HTML。
	if w.Header().Get("X-Content-Type-Options") == "" {
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	out := []byte(w.s.scrubTokens(string(p)))
	if _, err := w.ResponseWriter.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *redactResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush 透传 http.Flusher，使 SSE 流式响应可在脱敏包装下正常刷新（#430）。
func (w *redactResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// FlushError 让 http.NewResponseController 在底层不支持 Flush 时返回 ErrNotSupported。
func (w *redactResponseWriter) FlushError() error {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
		return nil
	}
	return http.ErrNotSupported
}

// Start 监听端口并在后台服务。
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return errors.New("control: already started")
	}
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("control: listen: %w", err)
	}
	s.ln = ln
	go func() {
		_ = s.http.Serve(ln)
	}()
	return nil
}

// Addr 返回实际监听地址（支持 :0）。
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Stop 优雅关闭。
//
// #565：Shutdown 采用调用方给定的宽限 ctx；ctx 到期或取消时强制 Close 活动连接，
// 避免慢 handler/SSE/pprof 请求把关闭流程拖入共享过期上下文。
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
		if s.events != nil {
			s.events.close()
		}
	})
	s.mu.Lock()
	if s.stopStarted {
		done := s.stopDone
		s.mu.Unlock()
		return s.waitStop(ctx, done)
	}
	if s.ln == nil {
		s.mu.Unlock()
		return nil
	}
	s.stopStarted = true
	done := make(chan struct{})
	s.stopDone = done
	s.ln = nil
	srv := s.http
	s.mu.Unlock()

	err := srv.Shutdown(ctx)
	if err != nil {
		if closeErr := srv.Close(); closeErr != nil && !errors.Is(closeErr, http.ErrServerClosed) {
			err = errors.Join(err, closeErr)
		}
	}
	s.mu.Lock()
	s.stopErr = err
	close(done)
	s.mu.Unlock()
	return err
}

func (s *Server) waitStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return s.stopResult()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.stopResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) stopResult() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopErr
}

// auth 解析 Bearer token 并把 Actor 写入请求上下文。
//
// 未配置 token 时保持旧的“回环免鉴权”语义：请求以 owner 身份运行，但 New 已经
// 保证这种模式只能绑定回环地址。配置 token 后，非 GET/HEAD/OPTIONS 请求默认要求
// operator，否则拒绝；因此新增写端点天然 fail-closed。GET /api/v1/doctor 会执行
// 目录探针和本地 state 打开（可能短暂创建探针文件/锁），不是纯只读检查，因此
// 同样要求 operator 及以上，viewer 不能触发（#354）。
func (s *Server) auth(next http.Handler) http.Handler {
	if len(s.tokens) == 0 {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
				next.ServeHTTP(w, r)
				return
			}
			actor := Actor{Name: "loopback", Role: RoleOwner, Source: "loopback"}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		requestID := s.requestID(r)
		actor, ok := s.identify(r)
		if !ok {
			if !isReadMethod(r.Method) {
				s.audit(AuditEvent{
					Action: "http." + strings.ToLower(r.Method), Target: r.URL.Path,
					Actor: "unknown", RemoteAddr: r.RemoteAddr, RequestID: requestID,
					Result: AuditResultUnauthorized, Status: http.StatusUnauthorized,
					Error: "missing or invalid bearer token",
				})
			}
			w.Header().Set(HeaderRequestID, requestID)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("WWW-Authenticate", `Bearer realm="remilia-admin"`)
			writeJSON(w, http.StatusUnauthorized, errorResponse{
				Error: "unauthorized", Code: "unauthorized", RequestID: requestID,
			})
			return
		}
		if !isReadMethod(r.Method) && !actor.Role.Allows(RoleOperator) {
			s.audit(AuditEvent{
				Action: "http." + strings.ToLower(r.Method), Target: r.URL.Path,
				Actor: actor.Name, Role: actor.Role, RemoteAddr: r.RemoteAddr,
				RequestID: requestID, Result: AuditResultDenied, Status: http.StatusForbidden,
				Error: "mutation requires operator or owner role",
			})
			w.Header().Set(HeaderRequestID, requestID)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusForbidden, errorResponse{
				Error: "forbidden", Code: "forbidden", Role: actor.Role,
				RequiredRole: RoleOperator, RequestID: requestID,
			})
			return
		}
		// pprof 会暴露堆栈、内存与命令行；即使挂在 admin mux 上也只允许 owner。
		if strings.HasPrefix(r.URL.Path, "/debug/pprof") && !actor.Role.Allows(RoleOwner) {
			w.Header().Set(HeaderRequestID, requestID)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusForbidden, errorResponse{
				Error: "forbidden", Code: "forbidden", Role: actor.Role,
				RequiredRole: RoleOwner, RequestID: requestID,
			})
			return
		}
		// doctor 会探测现有目录可写性并打开本地 state，viewer 不得触发（#354）。
		if r.URL.Path == "/api/v1/doctor" && !actor.Role.Allows(RoleOperator) {
			w.Header().Set(HeaderRequestID, requestID)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusForbidden, errorResponse{
				Error: "forbidden", Code: "forbidden", Role: actor.Role,
				RequiredRole: RoleOperator, RequestID: requestID,
			})
			return
		}
		next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := healthResponse{
		Status:              "ok",
		Node:                s.cfg.Node,
		Version:             s.cfg.Version,
		DistributionVersion: s.cfg.DistributionVersion,
		FrameworkVersion:    s.cfg.FrameworkVersion,
		Commit:              s.cfg.Commit,
		UptimeSeconds:       time.Since(s.started).Seconds(),
	}
	if s.cfg.Reload != nil {
		status := s.cfg.Reload()
		resp.ConfigReload = &status
	}
	if s.cfg.MediaStats != nil || s.cfg.MediaHealth != nil {
		mediaState := &mediaHealthStatus{Enabled: true, Healthy: true}
		if s.cfg.MediaStats != nil {
			stats := s.cfg.MediaStats()
			mediaState.Backend = stats.Backend
			if mediaState.Backend == "" {
				mediaState.Backend = "local"
			}
		}
		if s.cfg.MediaHealth != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			err := s.cfg.MediaHealth(ctx)
			cancel()
			if err != nil {
				mediaState.Healthy = false
				mediaState.Error = err.Error()
			}
		}
		resp.Media = mediaState
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleMedia 返回媒体缓存容量/命中/错误/GC 统计与后端健康状态（#432）。
// 媒体缓存是辅助能力：后端不可用时仍返回 200，由 health=error 表达降级。
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	resp := mediaResponse{
		Node:        s.cfg.Node,
		Enabled:     s.cfg.MediaStats != nil || s.cfg.MediaHealth != nil,
		Health:      "disabled",
		GeneratedAt: s.now().UTC(),
	}
	if s.cfg.MediaStats != nil {
		resp.Stats = s.cfg.MediaStats()
		resp.Backend = resp.Stats.Backend
		if resp.Backend == "" {
			resp.Backend = "local"
		}
		resp.Health = "ok"
	}
	if s.cfg.MediaHealth != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		err := s.cfg.MediaHealth(ctx)
		cancel()
		if err != nil {
			resp.Health = "error"
			resp.Error = err.Error()
		} else if resp.Health == "disabled" {
			resp.Health = "ok"
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.cfg.Ready(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "not_ready",
				"error":  err.Error(),
			})
			return
		}
	}
	if s.cfg.PluginHealthAffectsReady {
		if err := s.pluginHealthReadyError(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "not_ready",
				"error":  err.Error(),
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleAccounts(w http.ResponseWriter, _ *http.Request) {
	accounts := append([]runtime.AccountStatus(nil), s.cfg.Accounts()...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].Account.Key() < accounts[j].Account.Key()
	})
	writeJSON(w, http.StatusOK, accountsResponse{
		Node:        s.cfg.Node,
		Version:     s.cfg.Version,
		GeneratedAt: s.now().UTC(),
		Accounts:    accounts,
	})
}

func (s *Server) handleLeases(w http.ResponseWriter, _ *http.Request) {
	accounts := append([]runtime.AccountStatus(nil), s.cfg.Accounts()...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].Account.Key() < accounts[j].Account.Key()
	})
	leases := make([]LeaseStatus, 0, len(accounts))
	for _, st := range accounts {
		// #256：AccountManager.Status 会为未持有的账号返回 Owned=false 的占位行，
		// 其 Owner/Epoch/Expires 都是零值。这里只暴露本节点实际持有的租约，
		// 避免把占位行伪装成“无 owner、epoch 0、已过期”的真实租约。
		if !st.Owned {
			continue
		}
		leases = append(leases, LeaseStatus{
			Key:     "account/" + st.Account.Key(),
			Owner:   st.Owner,
			Epoch:   st.Epoch,
			Expires: st.LeaseExpires,
		})
	}
	writeJSON(w, http.StatusOK, leasesResponse{
		Node:        s.cfg.Node,
		GeneratedAt: s.now().UTC(),
		Leases:      leases,
	})
}

func (s *Server) handleShards(w http.ResponseWriter, _ *http.Request) {
	accounts := append([]runtime.AccountStatus(nil), s.cfg.Accounts()...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].Account.Key() < accounts[j].Account.Key()
	})
	shards := make([]shardEntry, 0, len(accounts))
	for _, st := range accounts {
		shards = append(shards, shardEntry{
			Account:   st.Account,
			ShardID:   st.Shard.ID,
			Total:     st.Shard.Total,
			Supported: st.Shard.Supported,
		})
	}
	writeJSON(w, http.StatusOK, shardsResponse{
		Node:        s.cfg.Node,
		GeneratedAt: s.now().UTC(),
		Shards:      shards,
	})
}

type connectorsResponse struct {
	Node        string            `json:"node"`
	GeneratedAt time.Time         `json:"generated_at"`
	Connectors  []connector.Stats `json:"connectors"`
}

func (s *Server) handleConnectors(w http.ResponseWriter, _ *http.Request) {
	stats := []connector.Stats{}
	if s.cfg.ConnectorStats != nil {
		stats = sortedConnectorStats(s.cfg.ConnectorStats())
	}
	writeJSON(w, http.StatusOK, connectorsResponse{
		Node:        s.cfg.Node,
		GeneratedAt: s.now().UTC(),
		Connectors:  stats,
	})
}

// DrainResponse 是 POST /api/v1/accounts/{tenant}/{platform}/{account}/drain 的结果。
type DrainResponse struct {
	Account   identity.AccountRef `json:"account"`
	Result    runtime.DrainResult `json:"result"`
	Error     string              `json:"error,omitempty"`
	Actor     string              `json:"actor,omitempty"`
	Role      Role                `json:"role,omitempty"`
	RequestID string              `json:"request_id,omitempty"`
}

// handleDrain 触发单个账号的计划内 handover。
//
// 鉴权/幂等/审计由 handleMutation 统一处理；这里只负责状态码映射。
func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	account := identity.AccountRef{
		Tenant:   r.PathValue("tenant"),
		Platform: r.PathValue("platform"),
		Account:  r.PathValue("account"),
	}
	s.handleMutation(w, r, mutation{
		Action:   "drain",
		Target:   "account/" + account.Key(),
		Account:  account,
		Required: RoleOperator,
		Timeout:  s.cfg.DrainTimeout,
		AuditResult: func(_ int, err error) string {
			switch {
			case err == nil:
				return AuditResultSuccess
			case errors.Is(err, identity.ErrInvalidAccountRef):
				return "invalid"
			case errors.Is(err, runtime.ErrNotOwned):
				return "not_owned"
			case errors.Is(err, runtime.ErrClosed):
				return "closed"
			case errors.Is(err, runtime.ErrDrainIncomplete),
				errors.Is(err, context.DeadlineExceeded),
				errors.Is(err, context.Canceled):
				return "incomplete"
			default:
				return "error"
			}
		},
		Run: func(ctx context.Context, _ *http.Request, actor Actor, requestID string) (int, any, error) {
			resp := DrainResponse{Account: account, Actor: actor.Name, Role: actor.Role, RequestID: requestID}
			if err := account.Validate(); err != nil {
				resp.Error = err.Error()
				return http.StatusBadRequest, resp, err
			}
			res, err := s.cfg.Drain(ctx, account)
			resp.Result = res
			status := http.StatusOK
			switch {
			case err == nil:
			case errors.Is(err, runtime.ErrNotOwned), errors.Is(err, runtime.ErrClosed):
				status = http.StatusConflict
			case errors.Is(err, runtime.ErrDrainIncomplete),
				errors.Is(err, context.DeadlineExceeded),
				errors.Is(err, context.Canceled):
				status = http.StatusRequestTimeout
			default:
				status = http.StatusInternalServerError
			}
			if err != nil {
				resp.Error = err.Error()
			}
			return status, resp, err
		},
	})
}

// audit 写一条写操作审计日志。
//
// 顺序：先脱敏，再写持久化 store，最后回调/标准日志。审计失败绝不改变业务
// 响应，但会记录一条错误日志。
func (s *Server) audit(event AuditEvent) {
	if event.At.IsZero() {
		event.At = s.now().UTC()
	}
	s.redactEvent(&event)
	storeFailed := false
	if s.cfg.AuditStore != nil {
		if err := s.cfg.AuditStore.Append(event); err != nil {
			storeFailed = true
			log.Printf("[audit] append %s result=%s: %v", event.Action, event.Result, err)
		}
	}
	s.publishControlEvent(event)
	if s.cfg.Audit != nil {
		s.cfg.Audit(event)
		return
	}
	if s.cfg.AuditStore != nil && !storeFailed {
		return
	}
	raw, err := jsonx.Marshal(event)
	if err != nil {
		log.Printf("[audit] %s %s result=%s error=%v", event.Action, event.Account.Key(), event.Result, event.Error)
		return
	}
	log.Printf("[audit] %s", raw)
}

// handleDoctor 运行离线自检并返回稳定 JSON 报告；存在 fail 时返回 503。
func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	// 10 项检查各自有 10s 上限；这里再给整个请求一个总上限，避免慢后端长期占用连接。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	report := s.cfg.Doctor(ctx)
	status := http.StatusOK
	if report.Failed() {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, report)
}

type healthResponse struct {
	Status              string             `json:"status"`
	Node                string             `json:"node"`
	Version             string             `json:"version,omitempty"`
	DistributionVersion string             `json:"distribution_version,omitempty"`
	FrameworkVersion    string             `json:"framework_version,omitempty"`
	Commit              string             `json:"commit,omitempty"`
	UptimeSeconds       float64            `json:"uptime_seconds"`
	ConfigReload        *ReloadStatus      `json:"config_reload,omitempty"`
	Media               *mediaHealthStatus `json:"media,omitempty"`
}

// mediaHealthStatus 是 /healthz 中的媒体后端健康摘要（#432）。
type mediaHealthStatus struct {
	Backend string `json:"backend,omitempty"`
	Error   string `json:"error,omitempty"`
	Enabled bool   `json:"enabled"`
	Healthy bool   `json:"healthy"`
}

// mediaResponse 是 GET /api/v1/media 的统计响应（#432）。
type mediaResponse struct {
	Node        string      `json:"node"`
	Enabled     bool        `json:"enabled"`
	Backend     string      `json:"backend,omitempty"`
	Health      string      `json:"health"`
	Error       string      `json:"error,omitempty"`
	Stats       media.Stats `json:"stats"`
	GeneratedAt time.Time   `json:"generated_at"`
}

// ReloadStatus 是配置热加载的最近状态，写入 /healthz 的 config_reload 字段。
//
// 它只用于观测：失败的重载会让 Error 非空，但不会改变 /readyz。
type ReloadStatus struct {
	// Enabled 表示启动时是否启用了配置监听。
	Enabled bool `json:"enabled"`
	// LastAttempt 是最近一次解析/应用尝试的时间。
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	// LastSuccess 是最近一次成功应用的时间。
	LastSuccess time.Time `json:"last_success,omitzero"`
	// AppliedSections 是最近一次成功应用时通过热加载生效的顶层配置段。
	AppliedSections []string `json:"applied_sections,omitempty"`
	// AppliedPlugins 是最近一次成功应用时原地重载的插件名。
	AppliedPlugins []string `json:"applied_plugins,omitempty"`
	// RestartRequired 列出本次变化中需要重启才能生效的顶层配置段。
	RestartRequired []string `json:"restart_required,omitempty"`
	// RestartRequiredPlugins 列出本次变化中需要重启才能生效的插件名。
	RestartRequiredPlugins []string `json:"restart_required_plugins,omitempty"`
	// Error 是最近一次失败原因；成功后清空。
	Error string `json:"error,omitempty"`
	// RestartDiagnostics 为需要重启的变更提供可读诊断（不含敏感值，#429）。
	RestartDiagnostics []string `json:"restart_diagnostics,omitempty"`
}

type accountsResponse struct {
	Node        string                  `json:"node"`
	Version     string                  `json:"version,omitempty"`
	GeneratedAt time.Time               `json:"generated_at"`
	Accounts    []runtime.AccountStatus `json:"accounts"`
}

// LeaseStatus 是 admin API 暴露的租约视图。
type LeaseStatus struct {
	Key     string    `json:"key"`
	Owner   string    `json:"owner"`
	Epoch   uint64    `json:"epoch"`
	Expires time.Time `json:"expires"`
}

type leasesResponse struct {
	Node        string        `json:"node"`
	GeneratedAt time.Time     `json:"generated_at"`
	Leases      []LeaseStatus `json:"leases"`
}

// ShardEntry 是一个账号的 source 分片视图。
type ShardEntry struct {
	Account   identity.AccountRef `json:"account"`
	ShardID   int                 `json:"shard_id"`
	Total     int                 `json:"shard_total"`
	Supported bool                `json:"supported"`
}

type shardEntry = ShardEntry

type shardsResponse struct {
	Node        string       `json:"node"`
	GeneratedAt time.Time    `json:"generated_at"`
	Shards      []ShardEntry `json:"shards"`
}

// IsLoopbackListen 报告监听地址是否只绑定回环接口（支持 :0 端口）。
// cmd/remilia 的配置校验复用该判定，让 --check 与 control.New 使用同一规则（#285）。
func IsLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLoopbackListen 保留 master pprof 新增代码使用的内部名称。
func isLoopbackListen(addr string) bool { return IsLoopbackListen(addr) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := jsonx.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"encode"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
