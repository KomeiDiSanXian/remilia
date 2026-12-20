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
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/migrate"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

type stateMigrateOptions struct {
	ConfigPath       string
	FromBackend      string
	ToBackend        string
	FromDir          string
	ToDir            string
	FromAddr         string
	ToAddr           string
	FromUsername     string
	FromPassword     string
	ToUsername       string
	ToPassword       string
	FromPrefix       string
	ToPrefix         string
	FromPluginPrefix string
	ToPluginPrefix   string
	Account          string
	DryRun           bool
	Offline          bool
	LeaseProtected   bool
	// guardHooks 仅用于包内确定性测试注入租约/时钟；CLI 解析不设置。
	guardHooks ownershipGuardHooks
}

// runStateCommand 执行 `remilia state <migrate>`；返回进程退出码。
func runStateCommand(args []string, stdout, stderr io.Writer) int {
	return runStateCommandContext(context.Background(), args, stdout, stderr)
}

func runStateCommandContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printStateUsage(stderr)
		return 2
	}
	switch args[0] {
	case "migrate":
		return runStateMigrate(ctx, args[1:], stdout, stderr)
	case "reencrypt":
		return runStateReencrypt(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printStateUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "state: unknown subcommand %q\n", args[0])
		printStateUsage(stderr)
		return 2
	}
}

func printStateUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  remilia state migrate --to-backend memory|file|sqlite|redis [--from-backend ...] [--config path] [--account tenant/platform/account]")
	fmt.Fprintln(w, "                         [--from-dir root] [--to-dir root] [--from-addr addr] [--to-addr addr]")
	fmt.Fprintln(w, "                         [--from-username u] [--from-password p] [--to-username u] [--to-password p]")
	fmt.Fprintln(w, "                         [--from-prefix state:] [--to-prefix state:] [--from-plugin-prefix plugin-state:] [--to-plugin-prefix plugin-state:] [--dry-run] [--offline | --lease-protected]")
	fmt.Fprintln(w, "  remilia state reencrypt --config path [--account tenant/platform/account] [--dry-run] [--json]")
	fmt.Fprintln(w, "                          [--offline | --lease-protected] [--backup file ...] [--backup-scope scope] [--audit-path path]")
}

func parseStateMigrateArgs(args []string, stderr io.Writer) (stateMigrateOptions, error) {
	opts := stateMigrateOptions{
		ConfigPath:       "config.v2.yaml",
		FromPrefix:       "state:",
		ToPrefix:         "state:",
		FromPluginPrefix: app.PluginScopeRedisPrefix,
		ToPluginPrefix:   app.PluginScopeRedisPrefix,
	}
	fs := flag.NewFlagSet("state migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.FromBackend, "from-backend", "", "source state backend: memory|file|sqlite|redis (default: config state.backend)")
	fs.StringVar(&opts.ToBackend, "to-backend", "", "destination state backend: memory|file|sqlite|redis (required)")
	fs.StringVar(&opts.FromDir, "from-dir", "", "source root directory override for file/sqlite")
	fs.StringVar(&opts.ToDir, "to-dir", "", "destination root directory override for file/sqlite")
	fs.StringVar(&opts.FromAddr, "from-addr", "", "source Redis address override")
	fs.StringVar(&opts.ToAddr, "to-addr", "", "destination Redis address override")
	fs.StringVar(&opts.FromUsername, "from-username", "", "source Redis username override")
	fs.StringVar(&opts.FromPassword, "from-password", "", "source Redis password override")
	fs.StringVar(&opts.ToUsername, "to-username", "", "destination Redis username override")
	fs.StringVar(&opts.ToPassword, "to-password", "", "destination Redis password override")
	fs.StringVar(&opts.FromPrefix, "from-prefix", "state:", "source Redis key prefix")
	fs.StringVar(&opts.ToPrefix, "to-prefix", "state:", "destination Redis key prefix")
	fs.StringVar(&opts.FromPluginPrefix, "from-plugin-prefix", app.PluginScopeRedisPrefix, "source Redis prefix for node/cluster plugin-scope state")
	fs.StringVar(&opts.ToPluginPrefix, "to-plugin-prefix", app.PluginScopeRedisPrefix, "destination Redis prefix for node/cluster plugin-scope state")
	fs.StringVar(&opts.Account, "account", "", "account to migrate: tenant/platform/account (default: all accounts)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "verify and print migration plan/conflicts without writing")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/account is stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during migration (fails if actively owned)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia state migrate --to-backend memory|file|sqlite|redis [--from-backend ...] [--config path] [--account tenant/platform/account] [--dry-run] [--offline | --lease-protected]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(opts.ToBackend) == "" {
		return opts, errors.New("--to-backend is required (memory|file|sqlite|redis)")
	}
	if err := validateStateBackendFlag("--to-backend", opts.ToBackend); err != nil {
		return opts, err
	}
	if strings.TrimSpace(opts.FromBackend) != "" {
		if err := validateStateBackendFlag("--from-backend", opts.FromBackend); err != nil {
			return opts, err
		}
	}
	if _, err := resolveConsistencyMode(opts.Offline, opts.LeaseProtected); err != nil {
		return opts, err
	}
	return opts, nil
}

func validateMigrateSourceSchema(entries []state.Entry) error {
	live := state.LiveEntries(entries, time.Now())
	items := make([]schema.Entry, 0, len(live))
	for _, entry := range live {
		items = append(items, schema.Entry{Namespace: entry.Namespace, Key: entry.Key, Value: entry.Value})
	}
	if issues := schema.InspectEntries(items); len(issues) > 0 {
		return &schema.Error{Issues: issues}
	}
	return nil
}

func validateStateBackendFlag(flagName, backend string) error {
	switch normalizeStateBackend(backend) {
	case "memory", "file", "sqlite", "redis":
		return nil
	default:
		return fmt.Errorf("%s: unsupported state backend %q (want memory|file|sqlite|redis)", flagName, backend)
	}
}

func runStateMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseStateMigrateArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "state migrate: %v\n", err)
		return 2
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "state migrate: load config: %v\n", err)
		return 1
	}
	if err := executeStateMigrate(ctx, cfg, opts, stdout); err != nil {
		printRedactedError(stderr, "state migrate", err, cfg)
		return 1
	}
	return 0
}

func executeStateMigrate(ctx context.Context, cfg *app.Config, opts stateMigrateOptions, stdout io.Writer) (retErr error) {
	accounts, err := selectConfigAccounts(cfg, opts.Account)
	if err != nil {
		return err
	}
	fromBackend := normalizeStateBackend(opts.FromBackend)
	if strings.TrimSpace(opts.FromBackend) == "" {
		fromBackend = normalizeStateBackend(cfg.State.Backend)
	}
	toBackend := normalizeStateBackend(opts.ToBackend)
	guard, err := acquireOwnershipGuardWith(ctx, cfg, accountRefs(accounts), opts.Offline, opts.LeaseProtected, opts.guardHooks)
	if err != nil {
		return err
	}
	ctx = guard.Context()
	defer func() {
		retErr = errors.Join(retErr, guard.Close())
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	// #677：插件作用域迁移在任何账号写入前先做无写入预检（schema/冲突），避免
	// plugin-scope 冲突时已经部分提交账号目标。
	if !opts.DryRun {
		preflight := opts
		preflight.DryRun = true
		if _, err := migratePluginScopeState(ctx, cfg, fromBackend, toBackend, preflight, io.Discard); err != nil {
			return err
		}
	}
	totalSource := 0
	totalWritten := 0
	for _, ac := range accounts {
		ref := ac.AccountRef()
		accountKey := ref.Key()
		if err := ctx.Err(); err != nil {
			return err
		}
		srcSpec, err := buildMigrateSpec(cfg, ac, fromBackend, opts.FromDir, opts.FromAddr, opts.FromUsername, opts.FromPassword, opts.FromPrefix)
		if err != nil {
			return err
		}
		dstSpec, err := buildMigrateSpec(cfg, ac, toBackend, opts.ToDir, opts.ToAddr, opts.ToUsername, opts.ToPassword, opts.ToPrefix)
		if err != nil {
			return err
		}
		srcStore, closeSrc, err := app.OpenStateStore(ctx, cfg, ac, srcSpec)
		if err != nil {
			return fmt.Errorf("open source backend %s for account %s: %w", fromBackend, accountKey, err)
		}
		srcPrefix := ""
		if fromBackend == "redis" {
			srcPrefix = accountKey + "/"
		}
		// 提前读取并校验源（含 schema 版本），避免目标后端在源损坏/未来版本时被创建或修改。
		srcEntries, err := state.SnapshotFiltered(ctx, srcStore, srcPrefix)
		if err != nil {
			_ = closeSrc()
			return fmt.Errorf("read source backend %s for account %s: %w", fromBackend, accountKey, err)
		}
		if err := validateMigrateSourceSchema(srcEntries); err != nil {
			_ = closeSrc()
			return fmt.Errorf("validate source schema for account %s: %w", accountKey, err)
		}
		dstPrefix := ""
		if toBackend == "redis" {
			dstPrefix = accountKey + "/"
		}
		var (
			dstStore state.Store
			closeDst = func() error { return nil }
		)
		if opts.DryRun && (toBackend == "file" || toBackend == "sqlite") {
			dstPath, pathErr := migrateBackendPath(cfg, ac, toBackend, opts.ToDir)
			if pathErr != nil {
				_ = closeSrc()
				return pathErr
			}
			if toBackend == "file" {
				if err := filestore.RecoverDir(dstPath); err != nil {
					_ = closeSrc()
					return err
				}
			}
			if _, statErr := os.Stat(dstPath); errors.Is(statErr, os.ErrNotExist) {
				// dry-run 不创建缺失目标，用内存空 store 代表空目标做冲突/计划检查。
				dstStore = state.NewMemory()
			} else if statErr != nil {
				_ = closeSrc()
				return fmt.Errorf("inspect destination path %s: %w", dstPath, statErr)
			}
		}
		if dstStore == nil {
			dstStore, closeDst, err = app.OpenStateStore(ctx, cfg, ac, dstSpec)
			if err != nil {
				_ = closeSrc()
				return fmt.Errorf("open destination backend %s for account %s: %w", toBackend, accountKey, err)
			}
		}
		result, runErr := migrate.Run(ctx, srcStore, dstStore, migrate.Options{
			SourcePrefix:      srcPrefix,
			DestinationPrefix: dstPrefix,
			DryRun:            opts.DryRun,
		})
		closeErr := errors.Join(closeDst(), closeSrc())
		if runErr != nil {
			if closeErr != nil {
				return fmt.Errorf("migrate account %s: %w (close: %v)", accountKey, runErr, closeErr)
			}
			return fmt.Errorf("migrate account %s: %w", accountKey, runErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close stores for account %s: %w", accountKey, closeErr)
		}
		totalSource += result.SourceRecords
		totalWritten += result.RecordsWritten
		if err := ctx.Err(); err != nil {
			return err
		}
		if !result.Verified && !opts.DryRun {
			return fmt.Errorf("migrate account %s: %w: destination verification did not pass", accountKey, migrate.ErrVerification)
		}
		if opts.DryRun {
			fmt.Fprintf(stdout, "dry-run: account=%s source_records=%d dest_records_before=%d would_write=%d skipped=%d already_migrated=%t checksum=%s\n",
				accountKey, result.SourceRecords, result.DestinationRecordsBefore, result.RecordsWritten, result.RecordsSkipped, result.AlreadyMigrated, result.Checksum)
			continue
		}
		if result.AlreadyMigrated {
			fmt.Fprintf(stdout, "already-migrated account=%s records=%d verified=%t checksum=%s\n",
				accountKey, result.SourceRecords, result.Verified, result.Checksum)
			continue
		}
		fmt.Fprintf(stdout, "migrated account=%s records=%d written=%d skipped=%d verified=%t checksum=%s\n",
			accountKey, result.SourceRecords, result.RecordsWritten, result.RecordsSkipped, result.Verified, result.Checksum)
	}
	// #677：同时迁移 node/cluster 插件作用域存储（@node/<id> / @cluster）。
	pluginScope, err := migratePluginScopeState(ctx, cfg, fromBackend, toBackend, opts, stdout)
	if err != nil {
		return err
	}
	totalSource += pluginScope.SourceRecords
	totalWritten += pluginScope.Written
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.DryRun {
		fmt.Fprintf(stdout, "dry-run: state migrate plan from=%s to=%s accounts=%d source_records=%d would_write=%d plugin_scope_source_records=%d plugin_scope_would_write=%d\n",
			fromBackend, toBackend, len(accounts), totalSource, totalWritten, pluginScope.SourceRecords, pluginScope.Written)
		return nil
	}
	doctorInput := doctorInputFromFlags(doctorOptions{
		ConfigPath: opts.ConfigPath,
		Account:    opts.Account,
		Timeout:    doctor.DefaultTimeout,
	})
	report := doctor.Run(ctx, doctorInput)
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "post-migrate doctor: pass=%d fail=%d skip=%d unknown=%d\n",
		report.Summary.Pass, report.Summary.Fail, report.Summary.Skip, report.Summary.Unknown)
	if report.Failed() {
		return fmt.Errorf("post-migrate doctor check failed: %d check(s) failed", report.Summary.Fail)
	}
	fmt.Fprintf(stdout, "state migrate complete from=%s to=%s accounts=%d source_records=%d written=%d plugin_scope_source_records=%d plugin_scope_written=%d verified=true\n",
		fromBackend, toBackend, len(accounts), totalSource, totalWritten, pluginScope.SourceRecords, pluginScope.Written)
	return nil
}

func buildMigrateSpec(cfg *app.Config, ac app.AccountConfig, backend, dirRoot, addr, username, password, prefix string) (app.StateBackendSpec, error) {
	spec := app.StateBackendSpec{
		Backend:  backend,
		Addr:     strings.TrimSpace(addr),
		Username: username,
		Password: password,
		Prefix:   strings.TrimSpace(prefix),
	}
	if backend == "file" || backend == "sqlite" {
		if strings.TrimSpace(dirRoot) != "" {
			path, err := migrateBackendPath(cfg, ac, backend, dirRoot)
			if err != nil {
				return spec, err
			}
			spec.Dir = path
		}
	}
	return spec, nil
}

func migrateBackendPath(cfg *app.Config, ac app.AccountConfig, backend, dirRoot string) (string, error) {
	root := strings.TrimSpace(dirRoot)
	switch backend {
	case "file":
		if root != "" {
			return filepath.Join(root, ac.Tenant, ac.Platform, ac.Account, "state"), nil
		}
		if strings.TrimSpace(ac.StateDir) == "" {
			return "", errors.New("account state_dir is empty (file backend)")
		}
		return ac.StateDir, nil
	case "sqlite":
		if root != "" {
			return filepath.Join(root, ac.Tenant, ac.Platform, ac.Account, "state.db"), nil
		}
		if cfg.State.Dir != "" {
			return filepath.Join(cfg.State.Dir, ac.Tenant, ac.Platform, ac.Account, "state.db"), nil
		}
		if strings.TrimSpace(ac.StateDir) == "" {
			return "", errors.New("account state_dir is empty (sqlite backend)")
		}
		return filepath.Join(ac.StateDir, "state.db"), nil
	default:
		return "", nil
	}
}
