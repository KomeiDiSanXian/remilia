// Package control 提供 v2 的 admin HTTP API 与 Prometheus metrics。
//
// 只读：账号/租约/积压/健康状态；不做写操作，避免 admin 面成为第二个副作用源。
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

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// Config 是 admin server 配置。
type Config struct {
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
	// Token 非空时要求 Authorization: Bearer <token>（/healthz、/readyz 除外）。
	Token string
	// Accounts 返回当前 owner 账号；默认返回空。
	Accounts func() []runtime.AccountStatus
	// Drains 可选；返回 drain/handover 累计快照（#236）。
	Drains func() runtime.DrainMetrics
	// Drain 可选；非 nil 时提供 POST /api/v1/accounts/{tenant}/{platform}/{account}/drain。
	// 这是 admin API 中唯一的写操作，复用 admin token 鉴权并写审计日志。
	Drain func(context.Context, identity.AccountRef) (runtime.DrainResult, error)
	// DrainTimeout 是单个 drain 请求的上限，默认 30s。
	DrainTimeout time.Duration
	// Audit 可选；写操作审计回调；为空时写标准日志。
	Audit func(AuditEvent)
	// Ready 可选；返回非 nil 时 /readyz 为 503。
	Ready func(context.Context) error
	// Doctor 可选；非 nil 时提供 GET /api/v1/doctor（安全子集，离线检查）。
	Doctor func(context.Context) doctor.Report
	// Reload 可选；非 nil 时把配置热加载状态写入 /healthz 的 config_reload 字段。
	// 该状态不影响 /readyz：一次失败的重载不会让节点退出就绪。
	Reload func() ReloadStatus
	// MediaStats 可选；非 nil 时暴露 media cache 容量/命中指标（#238）。
	MediaStats func() media.Stats
	// EgressStats 可选；非 nil 时暴露出口订阅投递/失败/丢弃/队列/DLQ 指标（#237）。
	EgressStats func() []egress.SubscriptionStats
	// Registry 可选；默认新建独立 registry。
	Registry *prometheus.Registry
	// PProf 为 true 时在 admin mux 上挂载 /debug/pprof/。
	// 端点复用 admin 的 token/回环校验；默认关闭。
	PProf bool
}

// Server 是 admin HTTP server。
type Server struct {
	cfg      Config
	registry *prometheus.Registry
	started  time.Time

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
	// Version 是旧字段；调用方只传其中任意一个时保持一致。
	if cfg.Version == "" {
		cfg.Version = cfg.DistributionVersion
	}
	if cfg.DistributionVersion == "" {
		cfg.DistributionVersion = cfg.Version
	}
	// 未配置 token 时只允许绑定回环地址，避免 admin/metrics 意外暴露到公网。
	// 需要对外提供服务时必须显式配置 token。
	if cfg.Token == "" && !IsLoopbackListen(cfg.Addr) {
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
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return nil, fmt.Errorf("control: register runtime metrics: %w", err)
			}
		}
	}
	s := &Server{cfg: cfg, registry: registry, started: time.Now()}
	collector := newAccountCollector(cfg.Node, cfg.Version, cfg.DistributionVersion, cfg.FrameworkVersion, cfg.Commit, cfg.Accounts, cfg.Drains)
	if err := registry.Register(collector); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			return nil, fmt.Errorf("control: register metrics: %w", err)
		}
	}
	if cfg.MediaStats != nil {
		if err := registry.Register(newMediaCollector(cfg.Node, cfg.MediaStats)); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return nil, fmt.Errorf("control: register media metrics: %w", err)
			}
		}
	}
	if cfg.EgressStats != nil {
		if err := registry.Register(newEgressCollector(cfg.Node, cfg.EgressStats)); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return nil, fmt.Errorf("control: register egress metrics: %w", err)
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /api/v1/accounts", s.handleAccounts)
	mux.HandleFunc("GET /api/v1/leases", s.handleLeases)
	mux.HandleFunc("GET /api/v1/shards", s.handleShards)
	// 账号 key 是 tenant/platform/account 三段；用三个 path value 避免 URL
	// 转义 '/' 在某些代理上被重新解码的问题（#236）。
	if cfg.Drain != nil {
		mux.HandleFunc("POST /api/v1/accounts/{tenant}/{platform}/{account}/drain", s.handleDrain)
	}
	if cfg.Doctor != nil {
		mux.HandleFunc("GET /api/v1/doctor", s.handleDoctor)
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
		Handler:           s.auth(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s, nil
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
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	s.mu.Unlock()
	if ln == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}

func (s *Server) auth(next http.Handler) http.Handler {
	if s.cfg.Token == "" {
		return next
	}
	protected := tokenAuth(next, s.cfg.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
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
		GeneratedAt: time.Now().UTC(),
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
		GeneratedAt: time.Now().UTC(),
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
		GeneratedAt: time.Now().UTC(),
		Shards:      shards,
	})
}

// AuditEvent 是写操作（当前只有 drain）的审计记录（#236）。
type AuditEvent struct {
	Action     string              `json:"action"`
	Account    identity.AccountRef `json:"account"`
	RemoteAddr string              `json:"remote_addr"`
	Result     string              `json:"result"`
	Error      string              `json:"error,omitempty"`
	At         time.Time           `json:"at"`
}

// DrainResponse 是 POST /api/v1/accounts/{tenant}/{platform}/{account}/drain 的结果。
type DrainResponse struct {
	Account identity.AccountRef `json:"account"`
	Result  runtime.DrainResult `json:"result"`
	Error   string              `json:"error,omitempty"`
}

// handleDrain 触发单个账号的计划内 handover。
//
// 这是 admin API 唯一的写端点：鉴权复用 token/回环规则，结果写审计日志。
func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	account := identity.AccountRef{
		Tenant:   r.PathValue("tenant"),
		Platform: r.PathValue("platform"),
		Account:  r.PathValue("account"),
	}
	if err := account.Validate(); err != nil {
		s.audit(AuditEvent{
			Action: "drain", Account: account, RemoteAddr: r.RemoteAddr,
			Result: "invalid", Error: err.Error(), At: time.Now().UTC(),
		})
		writeJSON(w, http.StatusBadRequest, DrainResponse{Account: account, Error: err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.DrainTimeout)
	defer cancel()
	res, err := s.cfg.Drain(ctx, account)

	status := http.StatusOK
	result := "success"
	switch {
	case err == nil:
	case errors.Is(err, runtime.ErrNotOwned):
		status, result = http.StatusConflict, "not_owned"
	case errors.Is(err, runtime.ErrClosed):
		status, result = http.StatusConflict, "closed"
	case errors.Is(err, runtime.ErrDrainIncomplete), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		status, result = http.StatusRequestTimeout, "incomplete"
	default:
		status, result = http.StatusInternalServerError, "error"
	}
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	s.audit(AuditEvent{
		Action: "drain", Account: account, RemoteAddr: r.RemoteAddr,
		Result: result, Error: errText, At: time.Now().UTC(),
	})
	writeJSON(w, status, DrainResponse{Account: account, Result: res, Error: errText})
}

// audit 写一条写操作审计日志；未配置回调时使用标准日志。
func (s *Server) audit(event AuditEvent) {
	if s.cfg.Audit != nil {
		s.cfg.Audit(event)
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
	Status              string        `json:"status"`
	Node                string        `json:"node"`
	Version             string        `json:"version,omitempty"`
	DistributionVersion string        `json:"distribution_version,omitempty"`
	FrameworkVersion    string        `json:"framework_version,omitempty"`
	Commit              string        `json:"commit,omitempty"`
	UptimeSeconds       float64       `json:"uptime_seconds"`
	ConfigReload        *ReloadStatus `json:"config_reload,omitempty"`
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
	// RestartRequired 列出本次变化中需要重启才能生效的顶层配置段。
	RestartRequired []string `json:"restart_required,omitempty"`
	// Error 是最近一次失败原因；成功后清空。
	Error string `json:"error,omitempty"`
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
