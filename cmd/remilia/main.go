// Command remilia is the v2 all-in-one/node entrypoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/about"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/acl"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/admin"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/antispam"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/auditlog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/broadcast"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/dice"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/help"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/jobs"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/keywordfilter"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/lang"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/logviewer"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/moderation"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/ping"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/pluginctrl"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/remind"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/stats"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/subscription"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/verifycode"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/welcome"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/etcdlease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/k8slease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/redislease"
	"github.com/KomeiDiSanXian/remilia/v2/observability"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisdedup"
	"github.com/KomeiDiSanXian/remilia/v2/state/redissent"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
	"github.com/KomeiDiSanXian/remilia/v2/transport/terminal"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
)

func main() {
	// `remilia doctor` 必须在标准 flag.Parse 之前拦截，避免与主命令的
	// -config/-check 参数冲突。
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctorCommand(os.Args[2:], os.Stdout, os.Stderr))
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// 以下变量由发布流程通过 -X 注入；本地构建保持 dev/unknown。
//
// distributionVersion 对应 distribution 版本（remilia-v2.x.y 去掉 remilia-v 前缀），
// frameworkVersion 对应 framework 版本（v2.x.y）。version 是旧的单一注入点，保留为
// distributionVersion 的兼容别名，供仍在传 -X main.version 的外部构建脚本使用。
var (
	version             = "dev"
	distributionVersion = ""
	frameworkVersion    = "dev"
	commit              = "unknown"
	date                = "unknown"
)

// resolvedDistributionVersion 返回实际生效的 distribution 版本。
func resolvedDistributionVersion() string {
	if distributionVersion != "" {
		return distributionVersion
	}
	return version
}

// versionInfo 是 --version 的单行输出；发布流程会分别注入两条版本线。
func versionInfo() string {
	return fmt.Sprintf("remilia distribution_version=%s framework_version=%s commit=%s built=%s",
		resolvedDistributionVersion(), frameworkVersion, commit, date)
}

func run() error {
	configPath := flag.String("config", "config.v2.yaml", "v2 config path")
	check := flag.Bool("check", false, "validate config and exit")
	showVersion := flag.Bool("version", false, "print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(versionInfo())
		return nil
	}

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return err
	}
	registry, err := builtinRegistry()
	if err != nil {
		return err
	}
	// #285：--check 和启动都拒绝没有对应 manifest 的 plugins.* 配置；
	// 历史别名（plugins.lang -> i18n）已在 LoadConfig 中归一化。
	if err := cfg.ValidatePluginNames(registry.Names()); err != nil {
		return err
	}
	if *check {
		log.Printf("[remilia] config %s is valid (version=%d accounts=%d plugins=%d)", *configPath, cfg.Version, len(cfg.Accounts), len(cfg.Plugins))
		return nil
	}
	if cfg.HA.Mode == "node" && cfg.HA.Outbox.Backend == "file" {
		log.Printf("[warn] ha.mode=node with outbox backend file: effects may be lost on crash takeover; use outbox backend redis")
	}
	if cfg.HA.Lease.Backend == "redis" {
		log.Printf("[warn] redis lease cannot guarantee fencing across failover; only use with ha.profile=standard + allow_unsafe_redis")
	}
	// 修复 #181：filestore 每次写入都重写整个 namespace，key 越多写放大越明显。
	// 启动时显式警告，并可用 state.max_entries 让误用快速失败。
	if cfg.State.Backend == "file" {
		log.Printf("[warn] state.backend=file rewrites the entire namespace file on every write; use state.backend=sqlite or redis for large state (state.max_entries can cap a namespace)")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// tracing provider 必须在 runtime/engine 启动前安装；配置热加载见 #179。
	sampleRatio := -1.0
	if cfg.Observability.Tracing.SampleRatio != nil {
		sampleRatio = *cfg.Observability.Tracing.SampleRatio
	}
	if sampleRatio < 0 {
		sampleRatio = 1.0
	}
	shutdownTracing, err := observability.Setup(ctx, observability.Config{
		Enabled:     cfg.Observability.Tracing.Enabled,
		Endpoint:    cfg.Observability.Tracing.Endpoint,
		ServiceName: cfg.Observability.Tracing.ServiceName,
		SampleRatio: sampleRatio,
		Insecure:    cfg.Observability.Tracing.Insecure,
		Headers:     cfg.Observability.Tracing.Headers,
	})
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			log.Printf("[remilia] tracing shutdown: %v", err)
		}
	}()
	if cfg.Observability.Tracing.Enabled {
		log.Printf("[remilia] tracing enabled: endpoint=%s service=%s sample_ratio=%v",
			cfg.Observability.Tracing.Endpoint, cfg.Observability.Tracing.ServiceName, sampleRatio)
	}
	if cfg.Observability.CoreDump.Enabled {
		stopDump, dumpErr := observability.DumpOnSignal(ctx,
			observability.DumpConfig{Dir: cfg.Observability.CoreDump.Dir},
			func(paths []string) {
				log.Printf("[remilia] coredump written: %s", strings.Join(paths, ", "))
			},
			func(err error) { log.Printf("[remilia] coredump: %v", err) },
		)
		if dumpErr != nil {
			return dumpErr
		}
		defer stopDump()
		log.Printf("[remilia] coredump hook enabled: dir=%s (SIGQUIT/SIGABRT)", cfg.Observability.CoreDump.Dir)
	}

	leases, closeLease, err := buildLease(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = closeLease() }()

	byKey := make(map[string]AccountConfig, len(cfg.Accounts))
	accounts := make([]identity.AccountRef, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		ref := a.accountRef()
		byKey[ref.Key()] = a
		accounts = append(accounts, ref)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logs := logbuf.New(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	bundle := i18n.New(cfg.I18N.Fallback)
	if cfg.I18N.Dir != "" {
		if err := bundle.LoadDir(cfg.I18N.Dir); err != nil {
			return err
		}
	}
	clusterResolver := &plugin.DynamicResolver{}
	nodeHost, err := newPluginHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: registry,
		Resolver: clusterResolver,
		Config:   cfg.Plugins,
		Disabled: cfg.disabledPlugins(),
		Logger:   logger,
		I18n:     bundle,
		Logs:     logs,
	})
	if err != nil {
		return fmt.Errorf("node plugin host: %w", err)
	}
	if err := nodeHost.Start(ctx); err != nil {
		return fmt.Errorf("node plugin start: %w", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = nodeHost.Stop(stopCtx)
	}()

	if cfg.HA.ClusterLeader {
		leaderCtx, leaderCancel := context.WithCancel(context.Background())
		defer leaderCancel()
		leaderDone := make(chan struct{})
		leader, err := plugin.NewLeader(plugin.LeaderConfig{
			Leases:        leases,
			Owner:         cfg.Node.ID,
			TTL:           duration(cfg.HA.Lease.TTL),
			RenewInterval: duration(cfg.HA.Lease.Renew),
			NewHost: func() (*plugin.Host, error) {
				return newPluginHost(plugin.HostConfig{
					Scope:    plugin.ScopeCluster,
					Registry: registry,
					Config:   cfg.Plugins,
					Disabled: cfg.disabledPlugins(),
					Logger:   logger,
					I18n:     bundle,
					Logs:     logs,
				})
			},
			OnActive: func(h *plugin.Host) { clusterResolver.Set(h) },
			OnInactive: func(*plugin.Host) {
				clusterResolver.Set(nil)
			},
			OnError: func(err error) { log.Printf("[leader] %v", err) },
		})
		if err != nil {
			return err
		}
		go func() {
			defer close(leaderDone)
			if err := leader.Run(leaderCtx); err != nil {
				log.Printf("[leader] run: %v", err)
			}
		}()
		defer func() {
			leaderCancel()
			<-leaderDone
		}()
	}
	resolver := plugin.Resolvers{nodeHost, clusterResolver}

	factory := func(account identity.AccountRef) (*runtime.Runtime, error) {
		ac, ok := byKey[account.Key()]
		if !ok {
			return nil, fmt.Errorf("account %s not configured", account.Key())
		}
		return buildRuntime(ctx, cfg, ac, registry, resolver, logger, bundle, logs)
	}
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:         leases,
		LeaseTTL:       duration(cfg.HA.Lease.TTL),
		RenewInterval:  duration(cfg.HA.Lease.Renew),
		SelfFenceGrace: duration(cfg.HA.Lease.Grace),
		StandbyPrepare: cfg.HA.Mode == "node",
		NewRuntime:     factory,
		OnError:        func(err error) { log.Printf("[manager] %v", err) },
	})
	if err != nil {
		return err
	}
	if err := mgr.Start(ctx, accounts); err != nil {
		return err
	}
	var admin *control.Server
	pprofOnAdmin := cfg.Observability.PProf.Enabled && cfg.Observability.PProf.Listen == cfg.Admin.Listen
	if cfg.Admin.Listen != "" {
		admin, err = control.New(control.Config{
			Node:                cfg.Node.ID,
			Version:             resolvedDistributionVersion(),
			DistributionVersion: resolvedDistributionVersion(),
			FrameworkVersion:    frameworkVersion,
			Commit:              commit,
			Addr:                cfg.Admin.Listen,
			Token:               cfg.Admin.Token,
			Accounts:            mgr.Status,
			Ready:               readyFunc(mgr),
			PProf:               pprofOnAdmin,
			Doctor:              doctorAdminCheck(cfg, *configPath, registry),
		})
		if err != nil {
			_ = mgr.Stop(context.Background())
			return err
		}
		if err := admin.Start(); err != nil {
			_ = mgr.Stop(context.Background())
			return err
		}
		log.Printf("[remilia] admin listening on %s", admin.Addr())
	}
	var pprofSrv *control.PProfServer
	if cfg.Observability.PProf.Enabled && !pprofOnAdmin {
		token := cfg.Observability.PProf.Token
		if token == "" {
			token = cfg.Admin.Token
		}
		pprofSrv, err = control.NewPProf(control.PProfConfig{
			Addr:  cfg.Observability.PProf.Listen,
			Token: token,
		})
		if err != nil {
			if admin != nil {
				_ = admin.Stop(context.Background())
			}
			_ = mgr.Stop(context.Background())
			return err
		}
		if err := pprofSrv.Start(); err != nil {
			if admin != nil {
				_ = admin.Stop(context.Background())
			}
			_ = mgr.Stop(context.Background())
			return err
		}
		log.Printf("[remilia] pprof listening on %s", pprofSrv.Addr())
	}
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := mgr.Reconcile(ctx, accounts); err != nil && !errors.Is(err, runtime.ErrClosed) {
					log.Printf("[manager] reconcile: %v", err)
				}
			}
		}
	}()
	log.Printf("[remilia] v2 running: distribution_version=%s framework_version=%s commit=%s built=%s node=%s accounts=%d lease=%s spool=%s",
		resolvedDistributionVersion(), frameworkVersion, commit, date, cfg.Node.ID, len(mgr.Accounts()), cfg.HA.Lease.Backend, cfg.HA.Spool.Backend)

	<-ctx.Done()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer stopCancel()
	if admin != nil {
		if err := admin.Stop(stopCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[remilia] admin stop: %v", err)
		}
	}
	if pprofSrv != nil {
		if err := pprofSrv.Stop(stopCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[remilia] pprof stop: %v", err)
		}
	}
	if err := mgr.Stop(stopCtx); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}

// builtinRegistry 注册 distribution 附带的内置插件；run 与 doctor 共用同一份清单。
func builtinRegistry() (*plugin.Registry, error) {
	registry := plugin.NewRegistry()
	for _, factory := range builtinFactories() {
		if err := registry.Register(factory); err != nil {
			return nil, fmt.Errorf("plugin register: %w", err)
		}
	}
	return registry, nil
}

// builtinFactories 返回内置插件工厂；新增内置插件时只需改这里。
func builtinFactories() []plugin.Factory {
	return []plugin.Factory{
		about.New,
		acl.New,
		admin.New,
		antispam.New,
		auditlog.New,
		autoresponder.New,
		broadcast.New,
		customcommands.New,
		dice.New,
		help.New,
		jobs.New,
		keywordfilter.New,
		lang.New,
		logviewer.New,
		messagelog.New,
		moderation.New,
		permission.New,
		ping.New,
		pluginctrl.New,
		remind.New,
		stats.New,
		subscription.New,
		verifycode.New,
		welcome.New,
	}
}

// newPluginRegistry 保留给配置名回归测试；等价于 builtinRegistry。
func newPluginRegistry() (*plugin.Registry, error) {
	return builtinRegistry()
}

func buildLease(ctx context.Context, cfg *Config) (lease.Assigner, func() error, error) {
	switch cfg.HA.Lease.Backend {
	case "memory":
		m := lease.NewMemory()
		return m, func() error { m.Close(); return nil }, nil
	case "file":
		a, err := filelease.Open(filelease.Config{Dir: cfg.HA.Lease.Dir, Owner: cfg.Node.ID})
		if err != nil {
			return nil, nil, err
		}
		return a, a.Close, nil
	case "redis":
		a, err := redislease.Open(ctx, redislease.Config{
			Addr:     cfg.HA.Lease.Addr,
			Username: cfg.HA.Lease.Username,
			Password: cfg.HA.Lease.Password,
			Owner:    cfg.Node.ID,
			Prefix:   cfg.HA.Lease.Prefix,
		})
		if err != nil {
			return nil, nil, err
		}
		return a, a.Close, nil
	case "etcd":
		a, err := etcdlease.Open(ctx, etcdlease.Config{
			Endpoints: cfg.HA.Lease.Endpoints,
			Username:  cfg.HA.Lease.Username,
			Password:  cfg.HA.Lease.Password,
			Owner:     cfg.Node.ID,
			Prefix:    cfg.HA.Lease.Prefix,
		})
		if err != nil {
			return nil, nil, err
		}
		return a, a.Close, nil
	case "k8s":
		a, err := k8slease.New(k8slease.Config{Namespace: cfg.HA.Lease.Namespace, Owner: cfg.Node.ID})
		if err != nil {
			return nil, nil, err
		}
		return a, func() error { return nil }, nil
	default:
		return nil, nil, fmt.Errorf("unsupported lease backend %q", cfg.HA.Lease.Backend)
	}
}

// newPluginHost 创建插件 Host，并为它注入专属的进程内事件总线。
//
// 每个 Host（node / cluster / account）各持有一个 plugin.Bus，生命周期与该 Host
// 一致：Host 停止时其插件订阅随之退订。插件在 Setup/Activate 中通过 Context.Bus
// 订阅 plugin.loaded / plugin.disabled / plugin.reloaded 或自定义主题。
//
// 调用方可以通过 HostConfig.Bus 显式传入总线（例如未来与 runtime 共享），此时沿用它；
// 否则在这里创建，避免包级共享状态。
func newPluginHost(cfg plugin.HostConfig) (*plugin.Host, error) {
	if cfg.Bus == nil {
		cfg.Bus = plugin.NewBus()
	}
	return plugin.NewHost(cfg)
}

func buildRuntime(ctx context.Context, cfg *Config, ac AccountConfig, registry *plugin.Registry, resolver plugin.Resolver, logger *slog.Logger, bundle *i18n.Bundle, logs *logbuf.Buffer) (*runtime.Runtime, error) {
	account := ac.accountRef()
	source, codec, sink, err := buildTransport(ac)
	if err != nil {
		return nil, err
	}
	sp, closeSpool, err := buildSpool(ctx, cfg, ac)
	if err != nil {
		return nil, err
	}

	dedup, closeDedup, err := buildDedup(ctx, cfg)
	if err != nil {
		_ = closeSpool()
		return nil, err
	}

	st, closeState, err := buildState(ctx, cfg, ac)
	if err != nil {
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}
	// 共享后端（Redis）必须按账号隔离 namespace；文件后端多一层前缀也无害。
	st = state.Scoped(st, account.Key())

	deadLetter, closeDLQ, err := buildDLQ(cfg, ac)
	if err != nil {
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}

	eng := engine.New()
	fsmMgr := fsm.New(st)
	sched := scheduler.New(scheduler.WithOnError(func(name string, err error) {
		log.Printf("[scheduler %s] %s: %v", account.Key(), name, err)
	}))
	emitter := &lazyEmitter{}
	host, err := newPluginHost(plugin.HostConfig{
		Scope:     plugin.ScopeAccount,
		Account:   &account,
		Registry:  registry,
		Resolver:  resolver,
		Emitter:   emitter,
		Engine:    eng,
		State:     st,
		FSM:       fsmMgr,
		Scheduler: sched,
		I18n:      bundle,
		Logs:      logs,
		Config:    cfg.Plugins,
		Services:  map[string]any{"platform": source},
		Disabled:  cfg.disabledPlugins(),
		Logger:    logger,
	})
	if err != nil {
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}
	if err := fsmMgr.Attach(eng); err != nil {
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}

	sentStore, closeSent, err := buildSentStore(ctx, cfg)
	if err != nil {
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, fmt.Errorf("sent store: %w", err)
	}
	send := func(ctx context.Context, e effect.Effect) error {
		ctx, span := observability.StartEffectSpan(ctx, e,
			attribute.String("account.key", account.Key()))
		defer span.End()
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
	send = effect.DedupSend(sentStore, send, 24*time.Hour)
	onError := func(e effect.Effect, err error) {
		log.Printf("[outbox %s] %s: %v", account.Key(), e.DedupKey, err)
	}
	onDeadLetter := func(e effect.Effect, err error) {
		log.Printf("[outbox %s] dead-letter %s: %v", account.Key(), e.DedupKey, err)
	}

	var outbox effect.Outbox
	replyPolicy := effect.ReplyPolicy(ac.ReplyPolicy)
	if replyPolicy == "" {
		replyPolicy = effect.ReplyPolicyFail
	}
	switch cfg.HA.Outbox.Backend {
	case "redis":
		outbox, err = redisoutbox.Open(ctx, redisoutbox.Config{
			Account:      account,
			ReplyPolicy:  replyPolicy,
			Addr:         cfg.HA.Outbox.Addr,
			Username:     cfg.HA.Lease.Username,
			Password:     cfg.HA.Lease.Password,
			Workers:      8,
			MaxAttempts:  3,
			RetryDelay:   time.Second,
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
		_ = host.Stop(context.Background())
		_ = closeSent()
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}

	replay := true
	rt, err := runtime.New(runtime.Config{
		Account:           account,
		Sources:           []transport.Source{source},
		Codec:             codec,
		Spool:             sp,
		Outbox:            outbox,
		Handler:           eng,
		Dedup:             dedup,
		ReplyPolicy:       replyPolicy,
		Dependencies:      host.DependencyStatus,
		Lifecycle:         &accountLifecycle{host: host, sched: sched},
		ChatWorkers:       16,
		ChatQueueSize:     64,
		DispatchQueueSize: 1024,
		ReplayOnStart:     &replay,
		CloseOutbox:       true,
		DeadLetter:        deadLetter,
		OnStop: func(ctx context.Context) error {
			spoolErr := closeSpool()
			dedupErr := closeDedup()
			sentErr := closeSent()
			stateErr := closeState()
			dlqErr := closeDLQ()
			return errors.Join(spoolErr, dedupErr, sentErr, stateErr, dlqErr)
		},
		OnError: func(err error) { log.Printf("[runtime %s] %v", account.Key(), err) },
	})
	if err != nil {
		_ = outbox.Close(context.Background())
		_ = host.Stop(context.Background())
		_ = closeSent()
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}
	if err := rt.Prepare(ctx); err != nil {
		_ = outbox.Close(context.Background())
		_ = host.Stop(context.Background())
		_ = closeSent()
		_ = closeState()
		_ = closeDLQ()
		_ = closeDedup()
		_ = closeSpool()
		return nil, err
	}
	emitter.Set(rt)
	return rt, nil
}

func buildState(ctx context.Context, cfg *Config, ac AccountConfig) (state.Store, func() error, error) {
	switch cfg.State.Backend {
	case "file":
		s, err := filestore.Open(filestore.Config{Dir: ac.StateDir, MaxEntries: cfg.State.MaxEntries})
		if err != nil {
			return nil, nil, err
		}
		return s, func() error { return nil }, nil
	case "sqlite":
		path := cfg.State.Dir
		if path != "" {
			path = filepath.Join(path, ac.Tenant, ac.Platform, ac.Account, "state.db")
		} else {
			path = filepath.Join(ac.StateDir, "state.db")
		}
		s, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	case "redis":
		addr := cfg.State.Addr
		if addr == "" {
			addr = cfg.HA.Spool.Addr
		}
		if addr == "" {
			addr = cfg.HA.Lease.Addr
		}
		if addr == "" {
			addr = cfg.HA.Outbox.Addr
		}
		s, err := redisstore.Open(ctx, redisstore.Config{
			Addr:     addr,
			Username: cfg.HA.Lease.Username,
			Password: cfg.HA.Lease.Password,
			Prefix:   "state:",
		})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	default:
		return state.NewMemory(), func() error { return nil }, nil
	}
}

func buildDedup(ctx context.Context, cfg *Config) (state.DedupStore, func() error, error) {
	if cfg.HA.Lease.Backend != "redis" && cfg.HA.Spool.Backend != "redis" {
		return state.NewMemoryDedup(), func() error { return nil }, nil
	}
	addr := cfg.HA.Spool.Addr
	if addr == "" {
		addr = cfg.HA.Lease.Addr
	}
	s, err := redisdedup.Open(ctx, redisdedup.Config{
		Addr:     addr,
		Username: cfg.HA.Lease.Username,
		Password: cfg.HA.Lease.Password,
		Prefix:   "dedup:",
	})
	if err != nil {
		return nil, nil, err
	}
	return s, s.Close, nil
}

func buildSentStore(ctx context.Context, cfg *Config) (effect.SentStore, func() error, error) {
	if cfg.HA.Lease.Backend != "redis" && cfg.HA.Spool.Backend != "redis" && cfg.HA.Outbox.Backend != "redis" {
		return state.NewMemorySent(), func() error { return nil }, nil
	}
	// #270：file outbox 的 addr 不参与后端选择，不能让残留的 localhost 地址
	// 在 node 模式里把 sent 去重状态带到本机 Redis。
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
	s, err := redissent.Open(ctx, redissent.Config{
		Addr:     addr,
		Username: cfg.HA.Lease.Username,
		Password: cfg.HA.Lease.Password,
		Prefix:   "sent:",
	})
	if err != nil {
		return nil, nil, err
	}
	return s, s.Close, nil
}

func buildSpool(ctx context.Context, cfg *Config, ac AccountConfig) (spool.Spool, func() error, error) {
	switch cfg.HA.Spool.Backend {
	case "wal":
		if err := os.MkdirAll(filepath.Dir(ac.SpoolDir), 0o755); err != nil {
			return nil, nil, err
		}
		s, err := wal.Open(ac.SpoolDir)
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	case "redis":
		s, err := redisstream.Open(ctx, redisstream.Config{
			Account: ac.accountRef(),
			Addr:    cfg.HA.Spool.Addr,
		})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	default:
		return nil, nil, fmt.Errorf("unsupported spool backend %q", cfg.HA.Spool.Backend)
	}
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

// readyFunc 返回 /readyz 的判定：本节点持有的账号必须全部 ready 且无 stale 依赖；
// 未持有任何账号的 standby 节点视为 ready（随时可接管）。
func readyFunc(mgr *runtime.AccountManager) func(context.Context) error {
	return func(context.Context) error {
		for _, st := range mgr.Status() {
			if !st.Owned {
				continue
			}
			if !st.Ready {
				return fmt.Errorf("account %s owned but not ready", st.Account.Key())
			}
			if st.Stale {
				return fmt.Errorf("account %s has stale cross-scope dependencies", st.Account.Key())
			}
		}
		return nil
	}
}

func buildTransport(ac AccountConfig) (transport.Source, transport.Codec, transport.Sink, error) {
	account := ac.accountRef()
	switch ac.Platform {
	case "onebot":
		a, err := onebot.New(onebot.Config{
			Account:     account,
			Mode:        ac.OneBot.Mode,
			ListenAddr:  ac.OneBot.Listen,
			WSURL:       ac.OneBot.WSURL,
			APIURL:      ac.OneBot.APIURL,
			Secret:      ac.OneBot.Secret,
			Path:        ac.OneBot.Path,
			AccessToken: ac.OneBot.Token,
			APITimeout:  10 * time.Second,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "telegram":
		a, err := telegram.New(telegram.Config{
			Account:       account,
			Token:         ac.Telegram.Token,
			BaseURL:       ac.Telegram.BaseURL,
			Mode:          ac.Telegram.Mode,
			ListenAddr:    ac.Telegram.Listen,
			Path:          ac.Telegram.Path,
			WebhookSecret: ac.Telegram.WebhookSecret,
			PollTimeout:   duration(ac.Telegram.PollTimeout),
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
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "discord":
		a, err := discord.New(discord.Config{
			Account:    account,
			Token:      ac.Discord.Token,
			Mode:       ac.Discord.Mode,
			ListenAddr: ac.Discord.Listen,
			Path:       ac.Discord.Path,
			PublicKey:  ac.Discord.PublicKey,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "qq":
		a, err := qq.New(qq.Config{
			Account:    account,
			AppID:      ac.QQ.AppID,
			AppSecret:  ac.QQ.AppSecret,
			Mode:       ac.QQ.Mode,
			BaseURL:    ac.QQ.BaseURL,
			TokenURL:   ac.QQ.TokenURL,
			ListenAddr: ac.QQ.Listen,
			Path:       ac.QQ.Path,
			Intents:    ac.QQ.Intents,
		})
		if err != nil {
			return nil, nil, nil, err
		}
		return a, a, a, nil
	case "wechat":
		a, err := wechat.New(wechat.Config{
			Account:        account,
			BotID:          ac.WeChat.BotID,
			Mode:           ac.WeChat.Mode,
			Secret:         ac.WeChat.Secret,
			Token:          ac.WeChat.Token,
			EncodingAESKey: ac.WeChat.EncodingAESKey,
			Endpoint:       ac.WeChat.Endpoint,
			ListenAddr:     ac.WeChat.Listen,
			Path:           ac.WeChat.Path,
			ReconnectDelay: duration(ac.WeChat.ReconnectDelay),
			MaxReconnect:   ac.WeChat.MaxReconnect,
			DialTimeout:    duration(ac.WeChat.DialTimeout),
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

func buildDLQ(cfg *Config, ac AccountConfig) (func(context.Context, event.Event, error) error, func() error, error) {
	dir := cfg.accountDLQDir(ac)
	if dir == "" {
		return nil, func() error { return nil }, nil
	}
	f, err := dlq.Open(filepath.Join(dir, "handler.jsonl"))
	if err != nil {
		// #208：失败时也要返回可调用的 closer。buildRuntime 的错误清理路径会直接
		// 调用 closeDLQ()；返回 nil 会让 nil 函数调用 panic，掩盖真正的配置错误。
		return nil, func() error { return nil }, err
	}
	return f.Append, f.Close, nil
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
