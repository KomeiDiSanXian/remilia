package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
)

type mediaRekeyOptions struct {
	ConfigPath     string
	Backend        string
	Account        string
	DryRun         bool
	JSON           bool
	Offline        bool
	LeaseProtected bool
	// guardHooks 仅用于包内确定性测试注入租约/时钟；CLI 解析不设置。
	guardHooks ownershipGuardHooks
}

// runMediaCommand 执行 `remilia media <rekey>`；返回进程退出码。
func runMediaCommand(args []string, stdout, stderr io.Writer) int {
	return runMediaCommandContext(context.Background(), args, stdout, stderr)
}

func runMediaCommandContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printMediaUsage(stderr)
		return 2
	}
	switch args[0] {
	case "rekey":
		return runMediaRekey(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printMediaUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "media: unknown subcommand %q\n", args[0])
		printMediaUsage(stderr)
		return 2
	}
}

func printMediaUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  remilia media rekey [--config path] [--backend local|object] [--account tenant/platform/account]")
	fmt.Fprintln(w, "                      [--dry-run] [--json] [--offline | --lease-protected]")
}

func parseMediaRekeyArgs(args []string, stderr io.Writer) (mediaRekeyOptions, error) {
	opts := mediaRekeyOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("media rekey", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Backend, "backend", "", "media backend override: local|object (default: config media.backend)")
	fs.StringVar(&opts.Account, "account", "", "account to hold lease for in --lease-protected mode: tenant/platform/account (default: all accounts)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "scan and verify counts without rewriting objects")
	fs.BoolVar(&opts.JSON, "json", false, "emit JSON report")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/account is stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during rekey (fails if actively owned)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia media rekey [--config path] [--backend local|object] [--account tenant/platform/account] [--dry-run] [--json] [--offline | --lease-protected]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if backend := strings.ToLower(strings.TrimSpace(opts.Backend)); backend != "" {
		if backend != "local" && backend != "object" {
			return opts, fmt.Errorf("--backend: unsupported media backend %q (want local|object)", opts.Backend)
		}
		opts.Backend = backend
	}
	if _, err := resolveConsistencyMode(opts.Offline, opts.LeaseProtected); err != nil {
		return opts, err
	}
	return opts, nil
}

func runMediaRekey(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseMediaRekeyArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "media rekey: %v\n", err)
		return 2
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "media rekey: load config: %v\n", err)
		return 1
	}
	report, err := executeMediaRekey(ctx, cfg, opts)
	if err != nil {
		printRedactedError(stderr, "media rekey", err, cfg)
		return 1
	}
	if err := writeMediaRekeyReport(stdout, report, opts.JSON); err != nil {
		fmt.Fprintf(stderr, "media rekey: write report: %v\n", err)
		return 1
	}
	return 0
}

func executeMediaRekey(ctx context.Context, cfg *app.Config, opts mediaRekeyOptions) (report media.RekeyReport, retErr error) {
	if cfg == nil {
		return media.RekeyReport{}, errors.New("config is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Backend != "" {
		cfgCopy := *cfg
		cfg = &cfgCopy
		switch opts.Backend {
		case "object":
			cfg.Media.Backend = "object"
		case "local":
			if strings.TrimSpace(cfg.Media.Dir) == "" {
				return media.RekeyReport{}, errors.New("--backend local requires media.dir to be configured")
			}
			cfg.Media.Backend = "local"
		}
	}
	accounts := append([]app.AccountConfig(nil), cfg.Accounts...)
	if strings.TrimSpace(opts.Account) != "" || len(accounts) == 0 {
		if strings.TrimSpace(opts.Account) != "" {
			selected, err := selectConfigAccounts(cfg, opts.Account)
			if err != nil {
				return media.RekeyReport{}, err
			}
			accounts = selected
		}
	}
	guard, err := acquireOwnershipGuardWith(ctx, cfg, accountRefs(accounts), opts.Offline, opts.LeaseProtected, opts.guardHooks)
	if err != nil {
		return media.RekeyReport{}, err
	}
	ctx = guard.Context()
	defer func() {
		retErr = errors.Join(retErr, guard.Close())
	}()
	if err := ctx.Err(); err != nil {
		return media.RekeyReport{}, err
	}
	cache, err := app.BuildMedia(cfg)
	if err != nil {
		return media.RekeyReport{}, err
	}
	if cache == nil {
		return media.RekeyReport{}, errors.New("media cache is not enabled (configure media.dir or media.backend: object)")
	}
	defer func() {
		retErr = errors.Join(retErr, cache.Close())
	}()
	return cache.Rekey(ctx, media.RekeyOptions{DryRun: opts.DryRun})
}

func writeMediaRekeyReport(w io.Writer, report media.RekeyReport, asJSON bool) error {
	if asJSON {
		raw, err := jsonx.MarshalIndent(report)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(raw))
		return err
	}
	prefix := "media rekey complete"
	if report.DryRun {
		prefix = "dry-run: media rekey"
	}
	_, err := fmt.Fprintf(w,
		"%s backend=%s active_key_id=%s scanned=%d migrated=%d already_active=%d legacy_migrated=%d plaintext_migrated=%d old_key_objects=%d failed=%d\n",
		prefix, report.Backend, report.ActiveKeyID, report.Scanned, report.Migrated, report.AlreadyActive,
		report.LegacyMigrated, report.PlaintextMigrated, report.OldKeyObjects, report.Failed)
	return err
}
