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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/all"
	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/etcdlease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/k8slease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/redislease"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/observability"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"sort"
)

func main() {
	// `remilia doctor` / `remilia drain` 必须在标准 flag.Parse 之前拦截，
	// 避免与主命令的 -config/-check 参数冲突。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "doctor":
			os.Exit(runDoctorCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "drain":
			os.Exit(runDrainCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "drain-all":
			os.Exit(runDrainAllCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "resume":
			os.Exit(runResumeCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "top":
			os.Exit(runTopCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "plugin":
			os.Exit(runPluginCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "backup":
			os.Exit(runBackupCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "state":
			os.Exit(runStateCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "dlq":
			os.Exit(runDLQCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "storage":
			os.Exit(runStorageCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "media":
			os.Exit(runMediaCommand(os.Args[2:], os.Stdout, os.Stderr))
		}
	}
	if err := run(); err != nil {
		// 保留标准 flag 的参数错误退出码（2）；flag 包已输出错误与用法。
		if errors.Is(err, errFlagUsage) {
			os.Exit(2)
		}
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

// normalizeBuildVersion 保证 v2 二进制永远不会报告 v1 版本（#257）。
// Makefile 已只匹配 v2 标签；这里再兜底一次，防止外部 ldflags 注入 v1.*/1.*。
func normalizeBuildVersion(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "dev"
	}
	if strings.HasPrefix(trimmed, "v1.") || strings.HasPrefix(trimmed, "1.") {
		return "dev"
	}
	return trimmed
}

// resolvedDistributionVersion 返回实际生效的 distribution 版本。
func resolvedDistributionVersion() string {
	if distributionVersion != "" {
		return normalizeBuildVersion(distributionVersion)
	}
	return normalizeBuildVersion(version)
}

// resolvedFrameworkVersion 返回实际生效的 framework 版本。
func resolvedFrameworkVersion() string {
	return normalizeBuildVersion(frameworkVersion)
}

// versionInfo 是 --version 的单行输出；发布流程会分别注入两条版本线。
func versionInfo() string {
	return fmt.Sprintf("remilia distribution_version=%s framework_version=%s commit=%s built=%s",
		resolvedDistributionVersion(), resolvedFrameworkVersion(), commit, date)
}

// currentVersionInfo 是注入给插件的运行期版本信息。
func currentVersionInfo() plugin.VersionInfo {
	return plugin.VersionInfo{
		Distribution: resolvedDistributionVersion(),
		Framework:    resolvedFrameworkVersion(),
		Commit:       commit,
		Built:        date,
	}
}

// runtimeServices 构造注入所有插件 Host 的进程级只读服务。
func runtimeServices(cancel context.CancelFunc, draining func() bool, mediaCache *media.Cache, identityManager identity.Manager) map[string]any {
	services := map[string]any{plugin.ServiceVersion: currentVersionInfo()}
	if cancel != nil {
		services[plugin.ServiceShutdown] = func() { cancel() }
	}
	if draining != nil {
		// updater 等插件据此拒绝在 drain 窗口内执行更新（#236）。
		services[plugin.ServiceDraining] = draining
	}
	if mediaCache != nil {
		services[plugin.ServiceMedia] = mediaCache
	}
	if identityManager != nil && identityManager.Enabled() {
		services["identity"] = identityManager
	}
	return services
}

// errFlagUsage 标记命令行参数解析失败，供 main 保持与标准 flag 一致的退出码。
var errFlagUsage = errors.New("flag usage error")

// shutdownTimeout 是进程优雅停机的总预算（admin/pprof 停止、runtime drain、
// outbox 排空与 lease 释放）。部署模板的 stop_grace_period / TimeoutStopSec
// 必须大于该预算并留出余量，避免编排器提前 SIGKILL（#645）。
const shutdownTimeout = 20 * time.Second

func run() error {
	return runWith(context.Background(), os.Args[1:], os.Stdout, os.Stderr)
}

// runWith 是 run 的可测试入口：使用局部 FlagSet 避免污染全局 flag 状态，
// 并注入根 context 与输出目标；run 保持原有调用约定。
func runWith(parent context.Context, args []string, stdout, stderr io.Writer) error {
	if parent == nil {
		parent = context.Background()
	}
	fs := flag.NewFlagSet("remilia", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "config.v2.yaml", "v2 config path")
	check := fs.Bool("check", false, "validate config and exit")
	showVersion := fs.Bool("version", false, "print version information and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %w", errFlagUsage, err)
	}

	if *showVersion {
		fmt.Fprintln(stdout, versionInfo())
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
	// #427：启动/--check 在加载外部插件前恢复未完成事务并检查安装健康；若恢复
	// 回滚了配置文件则重新加载，避免使用已回退的内存配置继续激活。
	_, reloadNeeded, err := checkPluginPackagesBeforeLoad(parent, cfg, *configPath)
	if err != nil {
		return err
	}
	if reloadNeeded {
		cfg, err = LoadConfig(*configPath)
		if err != nil {
			return err
		}
		if _, _, err := checkPluginPackagesBeforeLoad(parent, cfg, *configPath); err != nil {
			return err
		}
	}
	// #239：启动（含 --check）即加载 plugins.trust 与 lockfile；lockfile
	// 缺失或签名配置非法时快速失败，而不是等到第一次加载外部插件。
	trustPolicy, err := cfg.PluginTrustPolicy()
	if err != nil {
		return err
	}
	if trustPolicy != nil {
		registry.SetTrustPolicy(trustPolicy)
	}
	// #186：external_plugins 声明的是 WASM 外部插件；注册发生在信任策略
	// 生效之后、ValidatePluginNames 之前，这样 plugins.<name> 也能引用外部
	// 插件。加载失败会带插件名/路径/信任错误中止启动。
	if err := cfg.RegisterExternalPlugins(registry, nil); err != nil {
		return err
	}
	// #285/#679：--check 和启动都拒绝没有对应 manifest 的 plugins.* 配置；
	// 预发布别名 plugins.lang 已移除，必须使用 plugins.i18n。
	if err := cfg.ValidatePluginNames(registry.Names()); err != nil {
		return err
	}
	// #629：node/cluster 插件状态与集群调度必须持久化；memory 或缺少 state.dir
	// 的 file/sqlite 配置在 --check 与启动时明确拒绝，不静默使用进程内易失状态。
	if err := app.ValidatePluginScopeState(cfg, registry, cfg.DisabledPlugins()); err != nil {
		return err
	}
	if *check {
		// #361：--check 复用插件的 ConfigSchema 校验（与启动时 validatePluginConfig
		// 相同的默认值/类型/未知键策略），只做 schema 校验，不执行 Setup 或 IO。
		if err := registry.ValidatePluginConfigs(cfg.Plugins); err != nil {
			return errors.New(secret.Redact(err.Error(), cfg.SecretValues()...))
		}
		// #432：对象存储凭据文件引用在 --check 中静态解析（只读本地文件，不访问网络）。
		if _, err := cfg.MediaObjectStoreSettings(); err != nil {
			return err
		}
		log.Printf("[remilia] config %s is valid (version=%d accounts=%d plugins=%d logging=%s/%s reload=%t)",
			*configPath, cfg.Version, len(cfg.Accounts), len(cfg.Plugins), cfg.Logging.Level, cfg.Logging.Format, cfg.Reload.Enabled)
		return nil
	}
	// #429：密钥脱敏注册表在日志/热加载/管理面/审计间共享；只保存解析值，不落盘。
	secretRegistry := secret.NewRegistry(cfg.SecretValues()...)
	// 日志器要在其余组件之前建立：启动告警、tracing 初始化等都要走同一 sink。
	logs := logbuf.New(1000)
	logMgr, err := newLogManagerWithRedactor(cfg.Logging, stderr, logs, secretRegistry)
	if err != nil {
		return err
	}
	defer func() { _ = logMgr.Close() }()
	logger := logMgr.Logger()
	// 让未显式注入 Logger 的插件回退到同一份可热加载配置。
	slog.SetDefault(logger)
	log.SetOutput(logMgr.Writer())

	if cfg.HA.Mode == "node" && cfg.HA.Outbox.Backend == "file" && cfg.HA.Outbox.AllowUnsafeFile {
		log.Printf("[warn] ha.mode=node with outbox backend file (ha.outbox.allow_unsafe_file: true): effects may be lost on crash takeover; use outbox backend redis")
	}
	if cfg.HA.AllowUnsafeSharedDirs {
		log.Printf("[warn] ha.allow_unsafe_shared_dirs: true: overlapping per-account spool/outbox/state directories are allowed; concurrent runtimes can corrupt data")
	}
	if cfg.HA.Lease.Backend == "redis" {
		log.Printf("[warn] redis lease cannot guarantee fencing across failover; only use with ha.profile=standard + allow_unsafe_redis")
	}
	// 修复 #181：filestore 每次写入都重写整个 namespace，key 越多写放大越明显。
	// 启动时显式警告，并可用 state.max_entries 让误用快速失败。
	if cfg.State.Backend == "file" {
		log.Printf("[warn] state.backend=file rewrites the entire namespace file on every write; use state.backend=sqlite or redis for large state (state.max_entries can cap a namespace)")
	}
	if cfg.State.Backend == "memory" && cfg.QoS.FairEnabled() && cfg.QoS.Settings().QuotaEnabled() {
		log.Printf("[warn] state.backend=memory with qos quota: daily_used/token bucket state is process-local and resets on drain/resume/restart; use state.backend=file/sqlite/redis for persistent quotas")
	}
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// #238：节点级媒体缓存；未配置 media.dir 时为 nil，不改变既有行为。
	mediaCache, err := app.BuildMedia(cfg)
	if err != nil {
		return err
	}
	if mediaCache != nil {
		if cfg.Media.BackendKind() == "object" {
			// 不记录 endpoint/凭据；只记录非敏感拓扑与容量参数。
			log.Printf("[remilia] media cache enabled: backend=object bucket=%s region=%s prefix=%s max_bytes=%d max_entries=%d ttl=%s upload_ttl=%s gc_interval=%s",
				cfg.Media.ObjectStore.Bucket, cfg.Media.ObjectStore.Region, cfg.Media.ObjectStore.Prefix,
				cfg.Media.MaxBytes, cfg.Media.MaxEntries, cfg.Media.TTL, cfg.Media.UploadTTL, cfg.Media.GCInterval)
		} else {
			log.Printf("[remilia] media cache enabled: backend=local dir=%s max_bytes=%d max_entries=%d ttl=%s upload_ttl=%s gc_interval=%s",
				cfg.Media.Dir, cfg.Media.MaxBytes, cfg.Media.MaxEntries, cfg.Media.TTL, cfg.Media.UploadTTL, cfg.Media.GCInterval)
		}
		defer func() { _ = mediaCache.Close() }()
		go runMediaGC(ctx, mediaCache, duration(cfg.Media.GCInterval))
	}

	// #234：跨平台身份图是节点级、租户作用域的服务。未启用时返回 nil，
	// 账号插件 Host 不注入 identity 服务，行为保持账号级。
	identityManager, closeIdentity, err := app.BuildIdentity(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = closeIdentity() }()
	if identityManager != nil {
		log.Printf("[remilia] identity graph enabled: backend=%s (tenant-scoped)", cfg.Identity.Backend)
	}

	// #237：节点级出站事件订阅；默认关闭，未启用时不做任何事。
	egressDispatcher, err := app.BuildEgress(cfg, logger)
	if err != nil {
		return err
	}
	var egressPublisher app.EgressPublisher
	if egressDispatcher != nil {
		egressPublisher = egressDispatcher
		log.Printf("[remilia] egress enabled: subscriptions=%d workers=%d queue_size=%d drop_policy=%s dlq_dir=%s",
			len(cfg.Egress.Subscriptions), cfg.Egress.Workers, cfg.Egress.QueueSize, cfg.Egress.DropPolicy, cfg.Egress.DLQDir)
		defer func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer closeCancel()
			if closeErr := egressDispatcher.Close(closeCtx); closeErr != nil {
				log.Printf("[remilia] egress close: %v", closeErr)
			}
		}()
	}

	// managerRef 让插件（如 updater）看到 drain 状态，也允许配置热加载把
	// 插件配置/scheduler.jobs 应用到所有账号运行时；manager 在后续构造。
	var managerRef atomic.Pointer[runtime.AccountManager]

	// #554：通用插件配置热加载事务（插件按需 Reload/rollback、scheduler.jobs
	// 原子替换、logging 热应用）与失败回滚；校验/应用失败时旧配置与旧实例保持不变。
	applier := &runtimeConfigApplier{
		registry:       registry,
		log:            logMgr,
		secretRegistry: secretRegistry,
		manager: func() configApplyBackend {
			mgr := managerRef.Load()
			if mgr == nil {
				return nil
			}
			return mgr
		},
	}
	if egressDispatcher != nil {
		applier.egress = egressDispatcher
	}
	reloader, err := newConfigReloader(reloadOptions{
		Enabled:  cfg.Reload.Enabled,
		Path:     *configPath,
		Interval: duration(cfg.Reload.Interval),
		Debounce: defaultReloadDebounce,
		Logger:   logger,
		Initial:  cfg,
		Classify: applier.Classify,
		Validate: func(next *Config) error {
			if err := next.ValidatePluginNames(registry.Names()); err != nil {
				return err
			}
			// #440：轮询/写入都在应用前执行完整 ConfigSchema + ValidateConfig，
			// 非法工作流规则不会进入 Apply，旧规则继续生效。
			return registry.ValidatePluginConfigs(next.Plugins)
		},
		// API 持久化写入额外复用插件 ConfigSchema 校验（与 --check/启动一致），
		// 避免把未知键/错误类型写进配置文件；轮询热加载保持既有校验范围。
		WriteValidate:   func(next *Config) error { return registry.ValidatePluginConfigs(next.Plugins) },
		ApplyTransition: applier.Apply,
		RollbackTransition: func(ctx context.Context, previous, next *Config) error {
			return errors.Join(applier.Rollback(ctx, previous, next), applier.RollbackConfig(previous, next))
		},
		ApplyConfig: applier.ApplyConfig,
	})
	if err != nil {
		return err
	}
	defer reloader.Close()

	// tracing provider 必须在 runtime/engine 启动前安装；observability.* 仅支持重启生效。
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
		ref := a.AccountRef()
		byKey[ref.Key()] = a
		accounts = append(accounts, ref)
	}

	bundle := i18n.New(cfg.I18N.Fallback)
	if cfg.I18N.Dir != "" {
		if err := bundle.LoadDir(cfg.I18N.Dir); err != nil {
			return err
		}
	}
	clusterResolver := &plugin.DynamicResolver{}
	draining := func() bool {
		if mgr := managerRef.Load(); mgr != nil {
			return mgr.Draining()
		}
		return false
	}
	nodeServices := runtimeServices(cancel, draining, mediaCache, identityManager)
	extensions := plugin.NewExtensionRegistry()
	sharedAITools := coreai.NewToolHub()
	nodeState, clusterState, closePluginState, err := app.OpenPluginStateStores(ctx, cfg, cfg.Node.ID)
	if err != nil {
		return fmt.Errorf("plugin scope state: %w", err)
	}
	defer func() {
		if closeErr := closePluginState(); closeErr != nil {
			log.Printf("[remilia] plugin scope state close: %v", closeErr)
		}
	}()
	nodeScheduler := scheduler.New(
		scheduler.WithState(nodeState),
		scheduler.WithNamespace("scheduler"),
	)
	eventRouter := &nodeClusterEventRouter{}
	nodeHost, err := newPluginHost(plugin.HostConfig{
		Scope:      plugin.ScopeNode,
		Registry:   registry,
		Resolver:   clusterResolver,
		Config:     cfg.Plugins,
		Services:   nodeServices,
		Disabled:   cfg.DisabledPlugins(),
		Logger:     logger,
		I18n:       bundle,
		Logs:       logs,
		State:      nodeState,
		Scheduler:  nodeScheduler,
		Extensions: extensions,
		AITools:    sharedAITools,
	})
	if err != nil {
		return fmt.Errorf("node plugin host: %w", err)
	}
	eventRouter.node = nodeHost
	if err := nodeHost.Start(ctx); err != nil {
		return fmt.Errorf("node plugin start: %w", err)
	}
	if err := nodeScheduler.Start(); err != nil {
		_ = nodeHost.Stop(context.Background())
		return fmt.Errorf("node plugin scheduler: %w", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = nodeScheduler.Stop(stopCtx)
		_ = nodeHost.Stop(stopCtx)
	}()

	if cfg.HA.ClusterLeader {
		leaderCtx, leaderCancel := context.WithCancel(context.Background())
		defer leaderCancel()
		leaderDone := make(chan struct{})
		var clusterSchedMu sync.Mutex
		clusterScheds := make(map[*plugin.Host]*scheduler.Scheduler)
		leader, err := plugin.NewLeader(plugin.LeaderConfig{
			Leases:        leases,
			Owner:         cfg.Node.ID,
			TTL:           duration(cfg.HA.Lease.TTL),
			RenewInterval: duration(cfg.HA.Lease.Renew),
			NewHostWithFence: func(fence *plugin.LeaderFence) (*plugin.Host, error) {
				sched := scheduler.New(
					scheduler.WithState(clusterState),
					scheduler.WithNamespace("scheduler"),
					scheduler.WithOwnership(fence),
				)
				h, err := newPluginHost(plugin.HostConfig{
					Scope:      plugin.ScopeCluster,
					Registry:   registry,
					Config:     cfg.Plugins,
					Services:   nodeServices,
					Disabled:   cfg.DisabledPlugins(),
					Logger:     logger,
					I18n:       bundle,
					Logs:       logs,
					State:      clusterState,
					Scheduler:  sched,
					Extensions: extensions,
					AITools:    sharedAITools,
				})
				if err != nil {
					return nil, err
				}
				clusterSchedMu.Lock()
				clusterScheds[h] = sched
				clusterSchedMu.Unlock()
				return h, nil
			},
			OnActive: func(h *plugin.Host) {
				clusterSchedMu.Lock()
				sched := clusterScheds[h]
				clusterSchedMu.Unlock()
				if sched != nil {
					if err := sched.Start(); err != nil {
						log.Printf("[leader] scheduler: %v", err)
					}
				}
				eventRouter.cluster.Store(h)
				clusterResolver.Set(h)
			},
			OnInactive: func(h *plugin.Host) {
				eventRouter.cluster.Store(nil)
				clusterResolver.Set(nil)
				clusterSchedMu.Lock()
				sched := clusterScheds[h]
				delete(clusterScheds, h)
				clusterSchedMu.Unlock()
				if sched != nil {
					stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = sched.Stop(stopCtx)
					stopCancel()
				}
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
	// #187：账号级插件 Host/FSM/Scheduler 在 buildRuntime 中构造；用节点级注册表
	// 把它们接到 admin 写 API，control 仍然只看到窄回调。
	nodeAdmin := app.NewAdmin()

	factory := func(account identity.AccountRef) (*runtime.Runtime, error) {
		ac, ok := byKey[account.Key()]
		if !ok {
			return nil, fmt.Errorf("account %s not configured", account.Key())
		}
		return buildRuntimeWithRedactorOptions(ctx, cfg, ac, registry, resolver, logger, bundle, logs, secretRegistry, mediaCache, currentVersionInfo(), identityManager, func() { cancel() }, egressPublisher, nodeAdmin, extensions, sharedAITools, app.RuntimeOptions{Managed: true}, draining, eventRouter)
	}
	var placementMu sync.Mutex
	lastPlacementSkip := make(map[string]string)
	mgr, err := runtime.NewAccountManager(runtime.ManagerConfig{
		Leases:         leases,
		LeaseTTL:       duration(cfg.HA.Lease.TTL),
		RenewInterval:  duration(cfg.HA.Lease.Renew),
		SelfFenceGrace: duration(cfg.HA.Lease.Grace),
		StandbyPrepare: cfg.HA.Mode == "node",
		NewRuntime:     factory,
		OnError:        func(err error) { log.Printf("[manager] %v", err) },
		Placement:      cfg.PlacementPolicy(),
		PlacementWatch: cfg.PlacementWatch(),
		OnPlacementSkip: func(account identity.AccountRef, reason string) {
			// Reconcile 每 2s 运行一次；只在原因变化时打日志，避免刷屏。
			placementMu.Lock()
			previous := lastPlacementSkip[account.Key()]
			lastPlacementSkip[account.Key()] = reason
			placementMu.Unlock()
			if previous != reason {
				log.Printf("[placement] skip account %s: %s", account.Key(), reason)
			}
		},
	})
	if err != nil {
		return err
	}
	managerRef.Store(mgr)
	if err := mgr.Start(ctx, accounts); err != nil {
		return err
	}
	reloader.Start(ctx)
	var admin *control.Server
	pprofOnAdmin := cfg.Observability.PProf.Enabled && cfg.Observability.PProf.Listen == cfg.Admin.Listen
	if cfg.Admin.Listen != "" {
		tokens, tokenErr := cfg.AdminTokenRules()
		if tokenErr != nil {
			_ = mgr.Stop(context.Background())
			return tokenErr
		}
		var auditStore control.AuditStore
		if cfg.Admin.AuditPath != "" {
			var auditLog *control.FileAuditLog
			if cfg.EncryptsAudit() {
				ring, keyErr := cfg.EncryptionKeyring()
				if keyErr != nil {
					log.Printf("[warn] admin audit disabled: %v", keyErr)
				} else {
					auditLog, err = control.OpenEncryptedFileAuditLog(cfg.Admin.AuditPath, ring, "audit")
				}
			} else {
				auditLog, err = control.OpenFileAuditLog(cfg.Admin.AuditPath)
			}
			if err != nil {
				// 审计不可写不应让节点无法启动；此时退回标准日志，并在启动日志里告警。
				log.Printf("[warn] admin audit disabled: %v", err)
			} else if auditLog != nil {
				auditStore = auditLog
				defer func() { _ = auditLog.Close() }()
				if cfg.EncryptsAudit() {
					log.Printf("[remilia] admin audit log: %s (envelope encrypted)", cfg.Admin.AuditPath)
				} else {
					log.Printf("[remilia] admin audit log: %s", cfg.Admin.AuditPath)
				}
			}
		}
		var idempotency control.IdempotencyStore = control.NewMemoryIdempotencyStore(duration(cfg.Admin.IdempotencyTTL))
		if cfg.Admin.IdempotencyPath != "" {
			store, storeErr := control.OpenFileIdempotencyStore(cfg.Admin.IdempotencyPath, duration(cfg.Admin.IdempotencyTTL))
			if storeErr != nil {
				log.Printf("[warn] admin idempotency using memory store: %v", storeErr)
			} else {
				idempotency = store
				log.Printf("[remilia] admin idempotency store: %s (ttl=%s)", cfg.Admin.IdempotencyPath, duration(cfg.Admin.IdempotencyTTL))
			}
		}
		admin, err = control.New(control.Config{
			Node:                     cfg.Node.ID,
			Version:                  resolvedDistributionVersion(),
			DistributionVersion:      resolvedDistributionVersion(),
			FrameworkVersion:         resolvedFrameworkVersion(),
			Commit:                   commit,
			Addr:                     cfg.Admin.Listen,
			Tokens:                   tokens,
			Accounts:                 mgr.Status,
			Drains:                   mgr.DrainMetrics,
			Drain:                    mgr.Drain,
			DrainAll:                 mgr.DrainAll,
			Resume:                   mgr.ResumeAccount,
			DrainTimeout:             30 * time.Second,
			AuditStore:               auditStore,
			Idempotency:              idempotency,
			Plugins:                  nodeAdmin.Plugins,
			FSMCancel:                nodeAdmin.FSMCancel,
			JobAction:                nodeAdmin.JobAction,
			JobList:                  nodeAdmin.Jobs,
			JobStatus:                nodeAdmin.JobStatus,
			JobHistory:               nodeAdmin.JobHistory,
			JobMetrics:               nodeAdmin.JobMetrics,
			JobListAll:               nodeAdmin.JobsAll,
			FSMList:                  nodeAdmin.FSMList,
			PluginInventory:          pluginInventoryFunc(nodeHost, nodeAdmin),
			DLQList:                  dlqListFunc(egressDispatcher),
			MediaEntries:             mediaEntriesFunc(mediaCache),
			IdentityEnabled:          identityEnabledFunc(identityManager),
			IdentityList:             identityListFunc(identityManager),
			PlacementReport:          placementReportFunc(mgr),
			PlacementRebalance:       placementRebalanceFunc(mgr),
			PlacementReload:          placementReloadFunc(reloader, mgr),
			LogSource:                logs,
			SSEMaxSubscribers:        cfg.Admin.SSEMaxSubscribers,
			SSESubscriberBuffer:      cfg.Admin.SSESubscriberBuffer,
			SSEHeartbeat:             duration(cfg.Admin.SSEHeartbeat),
			ConfigReload:             reloader.ReloadNow,
			ConfigWrite:              reloader.WriteConfig,
			ConfigWriteConditional:   reloader.WriteConfigConditional,
			ConfigRead:               reloader.ReadConfig,
			ConfigValidate:           reloader.ValidateConfig,
			ConfigRollback:           reloader.RollbackConfig,
			Ready:                    readyFunc(mgr),
			PProf:                    pprofOnAdmin,
			Doctor:                   doctorAdminCheck(cfg, *configPath, registry, extensions),
			Reload:                   reloader.Health,
			MediaStats:               mediaStatsFunc(mediaCache),
			MediaHealth:              mediaHealthFunc(mediaCache),
			MediaKeyStatus:           mediaKeyStatusFunc(mediaCache, cfg),
			EgressStats:              egressStatsFunc(egressDispatcher),
			ConnectorStats:           connectorStatsFunc(mgr),
			Extensions:               extensions,
			PluginHealthAffectsReady: cfg.Admin.PluginHealthAffectsReady,
			Secrets:                  cfg.SecretValues(),
			SecretValues:             secretRegistry.Values,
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
	var placementWatchDone chan struct{}
	if cfg.Placement.Watch.Enabled {
		placementWatchDone = make(chan struct{})
		go func() {
			defer close(placementWatchDone)
			if err := mgr.RunPlacementWatch(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, runtime.ErrClosed) {
				log.Printf("[placement] watch: %v", err)
			}
		}()
	}
	var pprofSrv *control.PProfServer
	if cfg.Observability.PProf.Enabled && !pprofOnAdmin {
		token := cfg.Observability.PProf.Token
		if token == "" {
			token = cfg.AdminPrimaryToken()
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
		resolvedDistributionVersion(), resolvedFrameworkVersion(), commit, date, cfg.Node.ID, len(mgr.Accounts()), cfg.HA.Lease.Backend, cfg.HA.Spool.Backend)

	<-ctx.Done()
	shutdownOpts := shutdownOptions{
		placementWatchDone: placementWatchDone,
		manager:            mgr,
		adminTimeout:       adminShutdownTimeout,
		pprofTimeout:       pprofShutdownTimeout,
		managerTimeout:     managerShutdownTimeout,
		logf:               log.Printf,
	}
	if admin != nil {
		shutdownOpts.admin = admin
	}
	if pprofSrv != nil {
		shutdownOpts.pprof = pprofSrv
	}
	return shutdownNode(shutdownOpts)
}

// builtinRegistry 注册 distribution 附带的内置插件；run 与 doctor 共用同一份清单。
//
// 清单由 builtin/all 统一维护，remilia-replay 也复用它，避免生产与离线回放
// 看到的插件集合漂移。
func builtinRegistry() (*plugin.Registry, error) {
	registry := plugin.NewRegistry()
	for _, factory := range all.Factories() {
		if err := registry.Register(factory); err != nil {
			return nil, fmt.Errorf("plugin register: %w", err)
		}
	}
	return registry, nil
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

// buildRuntime 保留既有测试/调用签名，不注入密钥脱敏注册表。
func buildRuntime(ctx context.Context, cfg *Config, ac AccountConfig, registry *plugin.Registry, resolver plugin.Resolver, logger *slog.Logger, bundle *i18n.Bundle, logs *logbuf.Buffer, mediaCache *media.Cache, version plugin.VersionInfo, identityManager identity.Manager, shutdown func(), egress app.EgressPublisher, admin *app.Admin, extensions *plugin.ExtensionRegistry, draining func() bool, eventDispatchers ...plugin.EventDispatcher) (*runtime.Runtime, error) {
	return buildRuntimeWithRedactorOptions(ctx, cfg, ac, registry, resolver, logger, bundle, logs, nil, mediaCache, version, identityManager, shutdown, egress, admin, extensions, nil, app.RuntimeOptions{}, draining, eventDispatchers...)
}

func buildRuntimeWithRedactor(ctx context.Context, cfg *Config, ac AccountConfig, registry *plugin.Registry, resolver plugin.Resolver, logger *slog.Logger, bundle *i18n.Bundle, logs *logbuf.Buffer, redactor *secret.Registry, mediaCache *media.Cache, version plugin.VersionInfo, identityManager identity.Manager, shutdown func(), egress app.EgressPublisher, admin *app.Admin, extensions *plugin.ExtensionRegistry, sharedAITools *coreai.ToolHub, draining func() bool, eventDispatchers ...plugin.EventDispatcher) (*runtime.Runtime, error) {
	return buildRuntimeWithRedactorOptions(ctx, cfg, ac, registry, resolver, logger, bundle, logs, redactor, mediaCache, version, identityManager, shutdown, egress, admin, extensions, sharedAITools, app.RuntimeOptions{}, draining, eventDispatchers...)
}

func buildRuntimeWithRedactorOptions(ctx context.Context, cfg *Config, ac AccountConfig, registry *plugin.Registry, resolver plugin.Resolver, logger *slog.Logger, bundle *i18n.Bundle, logs *logbuf.Buffer, redactor *secret.Registry, mediaCache *media.Cache, version plugin.VersionInfo, identityManager identity.Manager, shutdown func(), egress app.EgressPublisher, admin *app.Admin, extensions *plugin.ExtensionRegistry, sharedAITools *coreai.ToolHub, opts app.RuntimeOptions, draining func() bool, eventDispatchers ...plugin.EventDispatcher) (*runtime.Runtime, error) {
	var eventDispatcher plugin.EventDispatcher
	if len(eventDispatchers) > 0 {
		eventDispatcher = eventDispatchers[0]
	}
	return app.BuildRuntimeWithOptions(ctx, cfg, ac, app.Deps{
		Registry:        registry,
		Resolver:        resolver,
		Logger:          logger,
		I18n:            bundle,
		Logs:            logs,
		Redactor:        redactor,
		Version:         version,
		Shutdown:        shutdown,
		Draining:        draining,
		Media:           mediaCache,
		Identity:        identityManager,
		Egress:          egress,
		Admin:           admin,
		Extensions:      extensions,
		EventDispatcher: eventDispatcher,
		AITools:         sharedAITools,
	}, opts)
}

// mediaStatsFunc 把媒体缓存统计适配成 control.Config 的回调；未启用时返回 nil。
func mediaStatsFunc(cache *media.Cache) func() media.Stats {
	if cache == nil {
		return nil
	}
	return cache.Stats
}

// mediaHealthFunc 把媒体缓存健康检查适配成 control.Config 的回调（#432）。
func mediaHealthFunc(cache *media.Cache) func(context.Context) error {
	if cache == nil {
		return nil
	}
	return cache.Health
}

// mediaKeyStatusFunc 把媒体缓存 key 分布检查适配到 control.Config 的回调（#583）。
func mediaKeyStatusFunc(cache *media.Cache, cfg *Config) func(context.Context) (media.KeyReport, error) {
	if cache == nil || cfg == nil || !cfg.MediaEncryptionConfigured() {
		return nil
	}
	return cache.KeyReport
}

// egressStatsFunc 把出口订阅统计适配成 control.Config 的回调；未启用时返回 nil。
func egressStatsFunc(dispatcher *egress.Dispatcher) func() []egress.SubscriptionStats {
	if dispatcher == nil {
		return nil
	}
	return dispatcher.Stats
}

// connectorStatsFunc 把各账号 Runtime 的连接器状态汇总成 control.Config 的回调（#439）。
// 状态只包含计数/健康快照，不含 URL、请求头、secret 或游标内容。
func connectorStatsFunc(mgr *runtime.AccountManager) func() []connector.Stats {
	if mgr == nil {
		return nil
	}
	return func() []connector.Stats {
		var out []connector.Stats
		for _, st := range mgr.Status() {
			out = append(out, st.Connectors...)
		}
		return out
	}
}

// pluginInventoryFunc 汇总节点级与账号级 Host 的插件清单（#430）。
func pluginInventoryFunc(nodeHost *plugin.Host, nodeAdmin *app.Admin) func() []control.PluginInventoryEntry {
	return func() []control.PluginInventoryEntry {
		out := make([]control.PluginInventoryEntry, 0)
		if nodeHost != nil {
			for _, item := range nodeHost.Inventory() {
				out = append(out, control.PluginInventoryEntry{
					Plugin: item.Name, Scope: string(item.Scope), Account: item.Account,
					Version: item.Version, Enabled: item.Enabled, Loaded: item.Loaded,
					Generation: uint64(item.Generation),
				})
			}
		}
		if nodeAdmin != nil {
			out = append(out, nodeAdmin.PluginInventory()...)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Scope != out[j].Scope {
				return out[i].Scope < out[j].Scope
			}
			if out[i].Plugin != out[j].Plugin {
				return out[i].Plugin < out[j].Plugin
			}
			return out[i].Account < out[j].Account
		})
		return out
	}
}

// dlqListFunc 把 egress DLQ 读取适配为只读控制面回调（不返回原始 body）。
func dlqListFunc(dispatcher *egress.Dispatcher) func(context.Context, string) ([]egress.DLQRecord, error) {
	if dispatcher == nil {
		return nil
	}
	return func(ctx context.Context, subscription string) ([]egress.DLQRecord, error) {
		dlq := dispatcher.DLQ()
		if dlq == nil {
			return nil, nil
		}
		names := make([]string, 0)
		if subscription != "" {
			names = append(names, subscription)
		} else {
			set := make(map[string]struct{})
			for _, stat := range dispatcher.Stats() {
				if stat.Name == "" {
					continue
				}
				if _, ok := set[stat.Name]; ok {
					continue
				}
				set[stat.Name] = struct{}{}
				names = append(names, stat.Name)
			}
			sort.Strings(names)
		}
		out := make([]egress.DLQRecord, 0)
		for _, name := range names {
			records, err := dlq.List(ctx, name)
			if err != nil {
				return nil, err
			}
			out = append(out, records...)
		}
		return out, nil
	}
}

func mediaEntriesFunc(cache *media.Cache) func() []media.Entry {
	if cache == nil {
		return nil
	}
	return cache.EntrySnapshot
}

func identityEnabledFunc(manager identity.Manager) func() bool {
	if manager == nil {
		return nil
	}
	return manager.Enabled
}

func identityListFunc(manager identity.Manager) func(context.Context, string) ([]identity.User, error) {
	if manager == nil {
		return nil
	}
	return func(ctx context.Context, tenant string) ([]identity.User, error) {
		return manager.Graph(tenant).List(ctx, tenant, 0)
	}
}

func placementReportFunc(mgr *runtime.AccountManager) func() runtime.PlacementReport {
	if mgr == nil {
		return nil
	}
	return mgr.PlacementReport
}

func placementRebalanceFunc(mgr *runtime.AccountManager) func(context.Context, bool) (runtime.PlacementRebalanceResult, error) {
	if mgr == nil {
		return nil
	}
	return mgr.RebalancePlacement
}

// placementReloadFunc 从配置监听器当前已接受的配置重新加载 placement 策略（#430）。
func placementReloadFunc(reloader *configReloader, mgr *runtime.AccountManager) func(context.Context) (runtime.PlacementPolicy, error) {
	if mgr == nil {
		return nil
	}
	return func(ctx context.Context) (runtime.PlacementPolicy, error) {
		if err := ctx.Err(); err != nil {
			return runtime.PlacementPolicy{}, err
		}
		var policy runtime.PlacementPolicy
		if reloader != nil {
			cfg := reloader.CurrentConfig()
			if cfg != nil {
				policy = cfg.PlacementPolicy()
			} else {
				return runtime.PlacementPolicy{}, control.Internalf("configuration snapshot is unavailable")
			}
		} else {
			return runtime.PlacementPolicy{}, control.Internalf("configuration reloader is unavailable")
		}
		if err := mgr.UpdatePlacementPolicy(policy); err != nil {
			return runtime.PlacementPolicy{}, control.Conflictf("placement policy rejected: %v", err)
		}
		return policy, nil
	}
}

// runMediaGC 按 media.gc_interval 周期性清理过期/超限媒体与上传缓存。
func runMediaGC(ctx context.Context, cache *media.Cache, interval time.Duration) {
	if cache == nil || interval <= 0 {
		return
	}
	run := func() {
		result, err := cache.GC(ctx, time.Now())
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, media.ErrClosed) {
				log.Printf("[remilia] media gc: %v", err)
			}
			return
		}
		if result.Removed > 0 {
			log.Printf("[remilia] media gc: removed=%d expired=%d evicted=%d orphans=%d bytes=%d",
				result.Removed, result.Expired, result.Evicted, result.Orphans, result.Bytes)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// readyFunc 返回 /readyz 使用的生产就绪检查。
//
// #267：账号未 ready 时把 runtime.Health 的 reason/last_error 带进错误文本，
// 让 /readyz 503 响应能定位 source Recv/适配器永久错误/gateway 故障。
func readyFunc(mgr *runtime.AccountManager) func(context.Context) error {
	return func(context.Context) error {
		for _, st := range mgr.Status() {
			if !st.Owned {
				continue
			}
			if !st.Ready {
				return fmt.Errorf("account %s owned but not ready%s", st.Account.Key(), readinessDetail(st.Health))
			}
			if st.Stale {
				return fmt.Errorf("account %s has stale cross-scope dependencies", st.Account.Key())
			}
		}
		return nil
	}
}

// readinessDetail 格式化 runtime 健康原因与最后错误。
func readinessDetail(h runtime.Health) string {
	reason := strings.TrimSpace(h.Reason)
	lastErr := strings.TrimSpace(h.LastError)
	switch {
	case reason != "" && lastErr != "":
		return ": " + reason + ": " + lastErr
	case reason != "":
		return ": " + reason
	case lastErr != "":
		return ": " + lastErr
	default:
		return ""
	}
}
