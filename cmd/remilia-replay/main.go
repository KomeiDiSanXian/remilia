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
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	// exitDiff 只在 --fail-on-diff 且发现差异时返回，便于 CI 使用。
	exitDiff = 3

	dateLayout = "2006-01-02"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	configPath string
	account    string
	from       string
	to         string
	limit      int
	out        string
	baseline   string
	failOnDiff bool
	stateDir   string
}

func run(args []string, stdout, stderr io.Writer) int {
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
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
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

	registry := plugin.NewRegistry()
	for _, factory := range all.Factories() {
		if err := registry.Register(factory); err != nil {
			fmt.Fprintln(stderr, "remilia-replay: plugin register:", err)
			return exitError
		}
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
	deps := app.Deps{Registry: registry, Logger: logger, I18n: bundle, Logs: logs}

	var st state.Store
	if opts.stateDir != "" {
		store, err := filestore.Open(filestore.Config{Dir: opts.stateDir})
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: state:", err)
			return exitError
		}
		st = store
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	report, err := replay.Run(ctx, replay.Options{
		Config:  cfg,
		Account: ac,
		From:    from,
		To:      to,
		Limit:   opts.limit,
		Deps:    deps,
		State:   st,
	})
	if err != nil {
		fmt.Fprintln(stderr, "remilia-replay:", err)
		return exitError
	}

	if opts.baseline != "" {
		baseData, err := readInput(opts.baseline)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: baseline:", err)
			return exitError
		}
		baseline, err := replay.ParseReport(baseData)
		if err != nil {
			fmt.Fprintln(stderr, "remilia-replay: baseline:", err)
			return exitError
		}
		diff, err := replay.Diff(baseline, report, opts.baseline, "replay", time.Now().UTC())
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

func readInput(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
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
