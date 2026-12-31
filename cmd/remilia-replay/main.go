// Command remilia-replay 离线回放账号 spool 历史并输出机器可读报告（#231）。
//
// 它不会发送消息、不会调用平台 API、不会写生产 outbox：效果只进入内存
// recorder。使用 -baseline 可以比较两次构建/两次插件版本的行为差异。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/all"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	// exitDiff 只在 --fail-on-diff 且发现差异时返回，便于 CI 使用。
	exitDiff = 3

	dateLayout = "2006-01-02"
)

// 以下变量由发布流程通过 -X 注入；本地构建保持 dev/unknown。
//
// distributionVersion 对应 distribution 版本（remilia-v2.x.y 去掉 remilia-v 前缀），
// frameworkVersion 对应 framework 版本（v2.x.y）。version 是旧的单一注入点，保留为
// distributionVersion 的兼容别名（#345）。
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

// versionInfo 是 --version 的单行输出；与 remilia 主程序保持同一格式。
func versionInfo() string {
	return fmt.Sprintf("remilia-replay distribution_version=%s framework_version=%s commit=%s built=%s",
		resolvedDistributionVersion(), frameworkVersion, commit, date)
}

// currentVersionInfo 是注入给插件 Host 的运行期版本信息。
func currentVersionInfo() plugin.VersionInfo {
	return plugin.VersionInfo{
		Distribution: resolvedDistributionVersion(),
		Framework:    frameworkVersion,
		Commit:       commit,
		Built:        date,
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	configPath               string
	account                  string
	from                     string
	to                       string
	out                      string
	baseline                 string
	stateDir                 string
	virtualStart             string
	virtualEnd               string
	cassetteDir              string
	cassetteMode             string
	cassetteMiss             string
	limit                    int
	seed                     uint64
	cassetteMaxResponseBytes int64
	cassetteMaxRequestBytes  int64
	cassetteMaxEntries       int
	failOnDiff               bool
	showVersion              bool
	deterministic            bool
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithInput(args, os.Stdin, stdout, stderr)
}

// runWithInput 是 run 的可测试入口：显式注入 stdin，便于验证 -baseline - 而不修改全局 os.Stdin。
func runWithInput(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("remilia-replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts options
	fs.StringVar(&opts.configPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.account, "account", "", "tenant/platform/account (required)")
	fs.StringVar(&opts.from, "from", "", "inclusive start (RFC3339 or YYYY-MM-DD, UTC); empty = no lower bound")
	fs.StringVar(&opts.to, "to", "", "inclusive end (RFC3339 or YYYY-MM-DD, UTC end-of-day); empty = no upper bound")
	fs.IntVar(&opts.limit, "limit", 0, "max events to replay (0 = all, earliest first)")
	fs.StringVar(&opts.out, "out", "-", "report output path, '-' for stdout")
	fs.StringVar(&opts.baseline, "baseline", "", "baseline replay report to diff against ('-' for stdin)")
	fs.BoolVar(&opts.failOnDiff, "fail-on-diff", false, "exit with code 3 when the diff is non-empty")
	fs.StringVar(&opts.stateDir, "state-dir", "", "optional copied state dir for file store (default: in-memory)")
	fs.BoolVar(&opts.showVersion, "version", false, "print version information and exit")
	fs.BoolVar(&opts.deterministic, "deterministic", false, "enable opt-in deterministic mode (seed, virtual clock, normalized report)")
	fs.Uint64Var(&opts.seed, "seed", 0, "deterministic seed for random/IDs (requires -deterministic or config replay.deterministic)")
	fs.StringVar(&opts.virtualStart, "virtual-start", "", "virtual clock start (RFC3339 or YYYY-MM-DD, UTC)")
	fs.StringVar(&opts.virtualEnd, "virtual-end", "", "virtual clock end (RFC3339 or YYYY-MM-DD, UTC end-of-day)")
	fs.StringVar(&opts.cassetteDir, "cassette-dir", "", "external-call cassette directory (record/replay)")
	fs.StringVar(&opts.cassetteMode, "cassette-mode", "", "external-call cassette mode: off|record|replay")
	fs.StringVar(&opts.cassetteMiss, "cassette-miss", "", "cassette cache miss policy: fail|record|passthrough|fallback")
	fs.Int64Var(&opts.cassetteMaxResponseBytes, "cassette-max-response-bytes", 0, "max recorded response body bytes (0 = default 4 MiB)")
	fs.Int64Var(&opts.cassetteMaxRequestBytes, "cassette-max-request-bytes", 0, "max request body bytes read for matching (0 = default 4 MiB)")
	fs.IntVar(&opts.cassetteMaxEntries, "cassette-max-entries", 0, "max cassette entries per service (0 = default 10000)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
	if opts.showVersion {
		fmt.Fprintln(stdout, versionInfo())
		return exitOK
	}
	if opts.account == "" {
		fmt.Fprintln(stderr, "remilia-replay: --account is required")
		return exitUsage
	}
	if opts.limit < 0 {
		fmt.Fprintln(stderr, "remilia-replay: --limit must be >= 0")
		return exitUsage
	}
	ref, err := parseAccount(opts.account)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitUsage
	}
	from, err := parseBoundary(opts.from, false)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay: --from:", err)
		return exitUsage
	}
	to, err := parseBoundary(opts.to, true)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay: --to:", err)
		return exitUsage
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		fmt.Fprintln(stderr, "remilia-replay: --from must not be after --to")
		return exitUsage
	}

	cfg, err := app.LoadConfig(opts.configPath)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	ac, ok := findAccount(cfg, ref)
	if !ok {
		fmt.Fprintf(stderr, "remilia-replay: account %s not found in %s\n", ref.Key(), opts.configPath)
		return exitError
	}
	if cfg.HA.Spool.Backend != "wal" && cfg.HA.Spool.Backend != "redis" {
		fmt.Fprintf(stderr, "remilia-replay: unsupported spool backend %q\n", cfg.HA.Spool.Backend)
		return exitError
	}
	detCLI, err := resolveDeterministicCLI(cfg.Replay, opts, setFlags)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitUsage
	}
	cassetteMgr, err := detCLI.openManager()
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay: cassette:", err)
		return exitError
	}
	if cassetteMgr != nil {
		defer func() { _ = cassetteMgr.Close() }()
	}

	registry := plugin.NewRegistry()
	for _, factory := range all.Factories() {
		if err := registry.Register(factory); err != nil {
			fmt.Fprintln(stderr, "remilia-replay: plugin register:", err)
			return exitError
		}
	}
	// #345：与生产入口保持一致的插件加载顺序：先加载并设置 plugins.trust
	// 信任策略，再注册 external_plugins（WASM），最后校验 plugins.* 名称；
	// 任一环节失败都 fail closed，不能带着缺失的生产 handler 输出报告。
	trustPolicy, err := cfg.PluginTrustPolicy()
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	if trustPolicy != nil {
		registry.SetTrustPolicy(trustPolicy)
	}
	if err := cfg.RegisterExternalPlugins(registry, nil); err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	if err := cfg.ValidatePluginNames(registry.Names()); err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	logs := logbuf.New(1000)
	bundle := i18n.New(cfg.I18N.Fallback)
	if cfg.I18N.Dir != "" {
		if err := bundle.LoadDir(cfg.I18N.Dir); err != nil {
			fmt.Fprintln(stderr, "remilia-replay:", err)
			return exitError
		}
	}
	deps := app.Deps{Registry: registry, Logger: logger, I18n: bundle, Logs: logs, Version: currentVersionInfo()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var st state.Store
	if opts.stateDir != "" {
		// 与生产 BuildState 相同：按配置启用账号作用域信封加密，避免把密文
		// 直接交给插件 Get/List；keyring 不可用时明确失败（#535）。
		store, closeStore, err := app.OpenStateStore(ctx, cfg, ac, app.StateBackendSpec{
			Backend: "file",
			Dir:     opts.stateDir,
		})
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: state:", err)
			return exitError
		}
		st = store
		defer func() { _ = closeStore() }()
	}
	report, err := replay.Run(ctx, replay.Options{
		Config:              cfg,
		Account:             ac,
		From:                from,
		To:                  to,
		Limit:               opts.limit,
		Deps:                deps,
		State:               st,
		DistributionVersion: resolvedDistributionVersion(),
		FrameworkVersion:    frameworkVersion,
		Deterministic:       detCLI.Enabled,
		Seed:                detCLI.Seed,
		VirtualStart:        detCLI.VirtualStart,
		VirtualEnd:          detCLI.VirtualEnd,
		Cassette:            cassetteMgr,
	})
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	if cassetteMgr != nil {
		if err := cassetteMgr.Close(); err != nil {
			fmt.Fprintln(stderr, "remilia-replay: cassette:", err)
			return exitError
		}
	}

	if opts.baseline != "" {
		baseData, err := readInput(opts.baseline, stdin)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: baseline:", err)
			return exitError
		}
		baseline, err := replay.ParseReport(baseData)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: baseline:", err)
			return exitError
		}
		generatedAt := time.Now().UTC()
		if detCLI.Enabled {
			generatedAt = report.GeneratedAt
		}
		diff, err := replay.Diff(baseline, report, opts.baseline, "replay", generatedAt)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay:", err)
			return exitError
		}
		data, err := replay.MarshalDiff(diff)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay:", err)
			return exitError
		}
		if err := writeOutput(opts.out, data, stdout); err != nil {
			fmt.Fprintln(stderr, "remilia-replay:", err)
			return exitError
		}
		printDiffSummary(stderr, diff)
		if opts.failOnDiff && diff.HasChanges() {
			return exitDiff
		}
		return exitOK
	}

	data, err := replay.MarshalReport(report)
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	if err := writeOutput(opts.out, data, stdout); err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}
	printSummary(stderr, report)
	return exitOK
}

func parseAccount(raw string) (identity.AccountRef, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 3 {
		return identity.AccountRef{}, errors.New("--account must be tenant/platform/account")
	}
	ref := identity.AccountRef{Tenant: parts[0], Platform: parts[1], Account: parts[2]}
	if err := ref.Validate(); err != nil {
		return identity.AccountRef{}, err
	}
	return ref, nil
}

func findAccount(cfg *app.Config, ref identity.AccountRef) (app.AccountConfig, bool) {
	for _, ac := range cfg.Accounts {
		if ac.AccountRef() == ref {
			return ac, true
		}
	}
	return app.AccountConfig{}, false
}

// parseBoundary 接受 RFC3339 或 UTC 日期；日期形式的 to 取当天最后一纳秒。
func parseBoundary(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.ParseInLocation(dateLayout, raw, time.UTC); err == nil {
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond), nil
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q (want RFC3339 or YYYY-MM-DD)", raw)
}

func readInput(path string, stdin io.Reader) ([]byte, error) {
	if path == "-" {
		if stdin == nil {
			return nil, errors.New("stdin is unavailable")
		}
		return io.ReadAll(stdin)
	}
	return os.ReadFile(path)
}

func writeOutput(path string, data []byte, stdout io.Writer) error {
	data = append(data, '\n')
	if path == "-" {
		_, err := stdout.Write(data)
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func printSummary(w io.Writer, r *replay.Report) {
	fmt.Fprintf(w, "replay: account=%s events=%d matched=%d handled=%d errors=%d effects=%d duration=%dms\n",
		r.Account.Key(), r.Summary.Events, r.Summary.Matched, r.Summary.Handled,
		r.Summary.Errors, r.Summary.Effects, r.Summary.DurationMS)
}

func printDiffSummary(w io.Writer, d *replay.DiffReport) {
	fmt.Fprintf(w, "diff: baseline_events=%d candidate_events=%d changed_events=%d added=%d removed=%d effects_added=%d effects_removed=%d effects_changed=%d handlers_changed=%d errors_changed=%d\n",
		d.Summary.BaselineEvents, d.Summary.CandidateEvents, d.Summary.ChangedEvents,
		d.Summary.Added, d.Summary.Removed,
		d.Summary.EffectsAdded, d.Summary.EffectsRemoved, d.Summary.EffectsChanged,
		d.Summary.HandlersChanged, d.Summary.ErrorsChanged)
}
