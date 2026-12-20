package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// doctorOptions 是 remilia doctor 的命令行参数。
type doctorOptions struct {
	ConfigPath string
	JSON       bool
	Online     bool
	Account    string
	Timeout    time.Duration
}

// parseDoctorArgs 解析 remilia doctor 的参数；helper 单独抽出便于测试。
func parseDoctorArgs(args []string, stderr io.Writer) (doctorOptions, error) {
	opts := doctorOptions{Timeout: doctor.DefaultTimeout}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.BoolVar(&opts.JSON, "json", false, "print only the JSON report")
	fs.BoolVar(&opts.Online, "online", false, "probe platform credentials (read-only identity calls)")
	fs.StringVar(&opts.Account, "account", "", "restrict account-scoped checks to tenant/platform/account")
	fs.DurationVar(&opts.Timeout, "timeout", doctor.DefaultTimeout, "per-check timeout")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia doctor [--config path] [--json] [--online] [--account tenant/platform/account] [--timeout 10s]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.Timeout <= 0 {
		return opts, errors.New("--timeout must be positive")
	}
	return opts, nil
}

// runDoctorCommand 执行 remilia doctor 并返回进程退出码：
// 0 = 无 fail，1 = 至少一项 fail，2 = 用法/参数错误。
func runDoctorCommand(args []string, stdout, stderr io.Writer) int {
	opts, err := parseDoctorArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "doctor: %v\n", err)
		return 2
	}

	input := doctorInputFromFlags(opts)
	report := doctor.Run(context.Background(), input)
	if opts.JSON {
		raw, err := jsonx.Marshal(report)
		if err != nil {
			fmt.Fprintf(stderr, "doctor: encode report: %v\n", err)
			return 2
		}
		fmt.Fprintln(stdout, string(raw))
	} else {
		printDoctorReport(stdout, report)
	}
	if report.Failed() {
		return 1
	}
	return 0
}

func doctorInputFromFlags(opts doctorOptions) doctor.Input {
	input := doctor.Input{
		Version:          resolvedDistributionVersion(),
		FrameworkVersion: resolvedFrameworkVersion(),
		ConfigPath:       opts.ConfigPath,
		Online:           opts.Online,
		Account:          opts.Account,
		Timeout:          opts.Timeout,
	}
	var cfg *Config
	var err error
	if opts.Online {
		// #550：--online 必须使用在线配置加载路径解析外部密钥引用，避免把
		// `secret:<provider>/...` 引用原文发送给平台/对象存储探测端点。
		cfg, err = app.LoadConfigWithOptions(opts.ConfigPath, app.ParseOptions{})
		if err != nil {
			input.SecretResolveErr = err
			// 保留离线投影以便其余静态检查继续执行并给出 secrets 诊断；
			// 平台/媒体探测由 SecretResolveErr 阻止。
			offlineCfg, offlineErr := app.LoadConfigForDoctor(opts.ConfigPath)
			if offlineErr != nil {
				input.ConfigErr = offlineErr
				return input
			}
			cfg = offlineCfg
		}
	} else {
		cfg, err = app.LoadConfigForDoctor(opts.ConfigPath)
		if err != nil {
			input.ConfigErr = err
			return input
		}
	}
	input.Config = projectDoctorConfig(cfg, opts.ConfigPath)
	input.SecretCheck = func(ctx context.Context, online bool) doctor.SecretCheckResult {
		return projectDoctorSecrets(cfg.SecretStatus(ctx, online))
	}
	registry, err := builtinRegistry()
	if err != nil {
		input.RegistryErr = err
		return input
	}
	// #186：doctor 与启动使用同一份插件清单，否则 plugins.<external> 会被
	// 误报为“没有注册 manifest”。
	if policy, err := cfg.PluginTrustPolicy(); err != nil {
		input.RegistryErr = err
	} else {
		if policy != nil {
			registry.SetTrustPolicy(policy)
		}
		if err := cfg.RegisterExternalPlugins(registry, nil); err != nil {
			input.RegistryErr = err
		}
	}
	input.Registry = registry
	if scopeErr := app.ValidatePluginScopeState(cfg, registry, cfg.DisabledPlugins()); scopeErr != nil {
		input.ConfigErr = scopeErr
	}
	return input
}

// doctorAdminCheck 是 admin 端点使用的安全子集：强制离线，不探测平台凭据。
// 运行中的插件注册表通过 extensions 传入，使插件 doctor 检查随 admin 端点执行（#426）。
func doctorAdminCheck(cfg *Config, configPath string, registry *plugin.Registry, extensions *plugin.ExtensionRegistry) func(context.Context) doctor.Report {
	input := doctor.Input{
		Version:          resolvedDistributionVersion(),
		FrameworkVersion: resolvedFrameworkVersion(),
		ConfigPath:       configPath,
		Config:           projectDoctorConfig(cfg, configPath),
		Registry:         registry,
		Extensions:       extensions,
		Online:           false,
		Timeout:          doctor.DefaultTimeout,
	}
	if cfg != nil {
		input.SecretCheck = func(ctx context.Context, _ bool) doctor.SecretCheckResult {
			return projectDoctorSecrets(cfg.SecretStatus(ctx, false))
		}
		if scopeErr := app.ValidatePluginScopeState(cfg, registry, cfg.DisabledPlugins()); scopeErr != nil {
			input.ConfigErr = scopeErr
		}
	}
	return func(ctx context.Context) doctor.Report {
		return doctor.Run(ctx, input)
	}
}

// projectDoctorConfig 把 v2 配置投影为 doctor 视图；凭据只用于探测，不进入报告。
func projectDoctorConfig(cfg *Config, path string) *doctor.Config {
	// #305/#536：所有共享 Redis 消费方（spool/state/outbox/dedup/sent/identity）
	// 与运行期构建器共用同一份凭据解析；显式 ha.spool 凭据优先，etcd/k8s
	// 租约凭据只投影给 lease 后端，不发送给 Redis。
	redisUser, redisPass := cfg.RedisCredentials()
	out := &doctor.Config{
		Path: path,
		Node: cfg.Node.ID,
		State: doctor.StateBackend{
			Backend:  cfg.State.Backend,
			Dir:      cfg.State.Dir,
			Addr:     redisAddrOrDefault(cfg.State.Backend, stateRedisAddr(cfg)),
			Username: redisUser,
			Password: redisPass,
		},
		Lease: doctor.LeaseBackend{
			Backend:   cfg.HA.Lease.Backend,
			Dir:       cfg.HA.Lease.Dir,
			Addr:      cfg.HA.Lease.Addr,
			Username:  cfg.HA.Lease.Username,
			Password:  cfg.HA.Lease.Password,
			Endpoints: append([]string(nil), cfg.HA.Lease.Endpoints...),
			Namespace: cfg.HA.Lease.Namespace,
		},
		Spool: doctor.SpoolBackend{
			Backend:  cfg.HA.Spool.Backend,
			Addr:     redisAddrOrDefault(cfg.HA.Spool.Backend, cfg.HA.Spool.Addr),
			Username: redisUser,
			Password: redisPass,
		},
		Outbox: doctor.OutboxBackend{
			Backend:  cfg.HA.Outbox.Backend,
			Addr:     redisAddrOrDefault(cfg.HA.Outbox.Backend, cfg.HA.Outbox.Addr),
			Username: redisUser,
			Password: redisPass,
		},
		Admin:            doctor.AdminConfig{Listen: cfg.Admin.Listen, Token: cfg.Admin.Token, Tokens: len(cfg.Admin.Tokens)},
		Plugins:          cfg.Plugins,
		PluginPackages:   inspectPluginPackages(cfg, path),
		Secrets:          cfg.SecretValues(),
		SecretConfigured: cfg.CheckSecretsConfigured() == nil,
		QoSQuotaMemory:   cfg.State.Backend == "memory" && cfg.QoS.FairEnabled() && cfg.QoS.Settings().QuotaEnabled(),
		Warnings:         cfg.DeprecationWarningLines(),
		HAMode:           cfg.HA.Mode,
		// #646：目录/监听冲突与 node+file outbox 的 unsafe 显式 opt-in 需投影给
		// doctor，使告警/失败判定与 --check/启动一致。
		AllowUnsafeSharedDirs: cfg.HA.AllowUnsafeSharedDirs,
		AllowUnsafeFileOutbox: cfg.HA.Outbox.AllowUnsafeFile,
	}
	for _, listener := range cfg.ListenerEndpoints() {
		out.Listeners = append(out.Listeners, doctor.Listener{
			Owner:   listener.Owner,
			Address: listener.Address,
		})
	}
	mediaCfg, mediaSecrets := projectDoctorMedia(cfg)
	out.Media = mediaCfg
	out.Secrets = append(out.Secrets, mediaSecrets...)
	for _, account := range cfg.Accounts {
		out.Accounts = append(out.Accounts, projectDoctorAccount(cfg, account))
		out.Secrets = append(out.Secrets, connectorSecrets(account)...)
	}
	out.Secrets = append(out.Secrets, pluginRegistrySecrets(cfg)...)
	out.PluginScope = projectDoctorPluginScope(cfg)
	return out
}

// projectDoctorPluginScope 投影 node/cluster 插件作用域状态诊断（#677）。
// 仅当当前 file/sqlite 配置存在插件作用域工件（含另一后端遗留工件）或使用
// Redis 后端时启用；回调只读且结果不含密钥材料。
func projectDoctorPluginScope(cfg *Config) *doctor.PluginScopeConfig {
	if cfg == nil || !app.PluginScopeArtifactsPresent(cfg) {
		return nil
	}
	return &doctor.PluginScopeConfig{
		Enabled: true,
		Inspect: func(ctx context.Context) doctor.PluginScopeStatus {
			res := app.InspectPluginScopeState(ctx, cfg, app.PluginScopeStoreSpec{})
			status := doctor.PluginScopeStatus{
				Backend:                 res.Backend,
				Location:                res.Location,
				Present:                 res.Present,
				Records:                 res.Records,
				Namespaces:              append([]string(nil), res.Namespaces...),
				Encrypted:               res.Encrypted,
				ActiveKeyID:             res.ActiveKeyID,
				KeyIDs:                  append([]string(nil), res.KeyIDs...),
				ActiveKeyRecords:        res.ActiveKeyRecords,
				OldKeyRecords:           res.OldKeyRecords,
				UnknownKeyRecords:       res.UnknownKeyRecords,
				PlaintextRecords:        res.PlaintextRecords,
				IncompatibleRecords:     res.IncompatibleRecords,
				InvalidNamespaceRecords: res.InvalidNamespaceRecords,
				Leftover:                res.Leftover,
				LeftoverPaths:           append([]string(nil), res.LeftoverPaths...),
				AllowLegacyPlaintext:    cfg.Secrets.Encryption.AllowsLegacyPlaintext(),
				Error:                   res.Error,
			}
			if status.Error != "" {
				status.Error = secret.Redact(status.Error, cfg.SecretValues()...)
			}
			return status
		},
	}
}

// projectDoctorSecrets 把 app 密钥诊断投影为 doctor 类型（不含密钥值）。
func projectDoctorSecrets(report app.SecretStatusReport) doctor.SecretCheckResult {
	out := doctor.SecretCheckResult{
		Encryption: doctor.SecretEncryptionCheck{
			Enabled:              report.Encryption.Enabled,
			ActiveKeyID:          report.Encryption.ActiveKeyID,
			KeyIDs:               append([]string(nil), report.Encryption.KeyIDs...),
			EncryptState:         report.Encryption.EncryptState,
			EncryptAudit:         report.Encryption.EncryptAudit,
			EncryptBackups:       report.Encryption.EncryptBackups,
			AllowLegacyPlaintext: report.Encryption.AllowLegacyPlaintext,
			Ready:                report.Encryption.Ready,
			Pending:              report.Encryption.Pending,
			Error:                report.Encryption.Error,
		},
	}
	for _, ref := range report.Refs {
		out.Refs = append(out.Refs, doctor.SecretRefCheck{
			Path: ref.Path, Provider: ref.Provider, Name: ref.Name, Version: ref.Version,
			Local: ref.Local, Resolved: ref.Resolved, Pending: ref.Pending, Error: ref.Error,
		})
	}
	for _, p := range report.Providers {
		out.Providers = append(out.Providers, doctor.SecretProviderCheck{
			Name: p.Name, Local: p.Local, Configured: p.Configured, Checked: p.Checked,
			OK: p.OK, Skipped: p.Skipped, SkipReason: p.SkipReason, Error: p.Error,
		})
	}
	return out
}

// pluginRegistrySecrets 收集注册表 token_env 指向的环境变量值，供 doctor
// 统一脱敏输出使用（值本身不写入报告）。
func pluginRegistrySecrets(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var out []string
	for _, source := range cfg.PluginRegistry.Sources {
		env := strings.TrimSpace(source.TokenEnv)
		if env == "" {
			continue
		}
		if value, ok := os.LookupEnv(env); ok && strings.TrimSpace(value) != "" {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

// projectDoctorMedia 把媒体后端配置投影到 doctor，并收集需要脱敏的凭据/
// endpoint（不把 endpoint 或凭据写入报告）。
func projectDoctorMedia(cfg *Config) (doctor.MediaConfig, []string) {
	out := doctor.MediaConfig{
		Enabled: cfg.Media.Enabled(),
		Backend: cfg.Media.BackendKind(),
	}
	if out.Enabled && cfg.MediaEncryptionConfigured() {
		out.KeyCheck = func(ctx context.Context, online bool) doctor.MediaKeyStatus {
			active, ids, _ := cfg.MediaKeySummary()
			status := doctor.MediaKeyStatus{ActiveKeyID: active, KeyIDs: ids}
			report, err := cfg.MediaKeyReport(ctx, online)
			if errors.Is(err, app.ErrMediaKeyScanPending) {
				status.Pending = true
				return status
			}
			if err != nil {
				status.Error = secret.Redact(err.Error(), cfg.SecretValues()...)
				return status
			}
			status.Checked = true
			status.ActiveKeyID = report.ActiveKeyID
			status.KeyIDs = append([]string(nil), report.KeyIDs...)
			status.Scanned = report.Scanned
			status.Plaintext = report.Plaintext
			status.LegacyFormat = report.LegacyFormat
			status.OldKeyObjects = report.OldKeyObjects
			status.UnknownKeyObjects = report.UnknownKeyObjects
			status.Errors = report.Errors
			return status
		}
	}
	secrets := nonEmptySecrets(
		cfg.Media.ObjectStore.Endpoint,
		cfg.Media.ObjectStore.AccessKey,
		cfg.Media.ObjectStore.SecretKey,
		cfg.Media.ObjectStore.SessionToken,
	)
	if out.Backend != "object" {
		return out, secrets
	}
	settings, err := cfg.MediaObjectStoreSettings()
	if err != nil {
		// 即使凭据文件缺失也保留原始 endpoint/凭据用于脱敏。
		out.ConfigErr = err.Error()
		return out, secrets
	}
	out.ObjectStore = settings
	secrets = append(secrets, nonEmptySecrets(
		settings.Endpoint,
		settings.AccessKey,
		settings.SecretKey,
		settings.SessionToken,
	)...)
	return out, secrets
}

func nonEmptySecrets(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

// connectorSecrets 收集连接器配置中的敏感值供 doctor 报告统一脱敏（#439）。
// 不读取 secret_file 文件内容；报告本身也不应该输出 secret_file 内容。
func connectorSecrets(ac AccountConfig) []string {
	var secrets []string
	sensitiveHeader := func(name string) bool {
		lower := strings.ToLower(name)
		return strings.Contains(lower, "auth") || strings.Contains(lower, "token") ||
			strings.Contains(lower, "secret") || strings.Contains(lower, "cookie") ||
			strings.Contains(lower, "key") || strings.Contains(lower, "password")
	}
	for _, cc := range ac.Connectors {
		if cc.Webhook != nil {
			secrets = append(secrets, cc.Webhook.Secret, cc.Webhook.SecretPrevious)
		}
		if cc.Poll != nil {
			secrets = append(secrets, cc.Poll.Secret)
			for name, value := range cc.Poll.Headers {
				if sensitiveHeader(name) {
					secrets = append(secrets, credentialVariants(value)...)
				}
			}
		}
	}
	return secrets
}

// credentialVariants 返回完整头值及去掉 Bearer/Basic/Token 前缀后的凭据本体，
// 使错误文本中只出现裸 token 时也能被 doctor 脱敏。
func credentialVariants(value string) []string {
	out := []string{value}
	fields := strings.Fields(value)
	if len(fields) >= 2 {
		switch strings.ToLower(fields[0]) {
		case "bearer", "basic", "token":
			out = append(out, fields[1])
		}
	}
	return out
}

func projectDoctorAccount(cfg *Config, ac AccountConfig) doctor.Account {
	out := doctor.Account{
		Ref:       ac.AccountRef(),
		StateDir:  ac.StateDir,
		SpoolDir:  ac.SpoolDir,
		OutboxDir: ac.OutboxDir,
		DLQDir:    cfg.AccountDLQDir(ac),
		Telegram:  doctor.TelegramCredential{Token: ac.Telegram.Token, BaseURL: ac.Telegram.BaseURL},
		Discord:   doctor.DiscordCredential{Token: ac.Discord.Token},
		QQ:        doctor.QQCredential{AppID: ac.QQ.AppID, AppSecret: ac.QQ.AppSecret, TokenURL: ac.QQ.TokenURL},
		Satori:    doctor.SatoriCredential{ServerURL: ac.Satori.ServerURL, Version: ac.Satori.Version, Token: ac.Satori.Token},
		Milky:     doctor.MilkyCredential{BaseURL: ac.Milky.BaseURL, AccessToken: ac.Milky.AccessToken},
	}
	if cfg.State.Backend == "sqlite" {
		if cfg.State.Dir != "" {
			out.StatePath = filepath.Join(cfg.State.Dir, ac.Tenant, ac.Platform, ac.Account, "state.db")
		} else {
			out.StatePath = filepath.Join(ac.StateDir, "state.db")
		}
	}
	return out
}

// stateRedisAddr 复刻 buildState 的 Redis 地址回退顺序。
func stateRedisAddr(cfg *Config) string {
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
	return addr
}

// redisAddrOrDefault 复刻各 redis 客户端在 addr 为空时的默认地址。
func redisAddrOrDefault(backend, addr string) string {
	if backend == "redis" && addr == "" {
		return "127.0.0.1:6379"
	}
	return addr
}

func printDoctorReport(w io.Writer, report doctor.Report) {
	if report.Version != "" || report.FrameworkVersion != "" {
		fmt.Fprintf(w, "version: distribution=%s framework=%s node=%s\n",
			report.Version, report.FrameworkVersion, report.Node)
	}
	for _, check := range report.Checks {
		fmt.Fprintf(w, "[%s] %s: %s (%dms)\n", strings.ToUpper(string(check.Status)), check.Name, check.Message, check.DurationMS)
		if check.Hint != "" {
			fmt.Fprintf(w, "       hint: %s\n", check.Hint)
		}
	}
	fmt.Fprintf(w, "summary: pass=%d fail=%d skip=%d unknown=%d\n",
		report.Summary.Pass, report.Summary.Fail, report.Summary.Skip, report.Summary.Unknown)
}
