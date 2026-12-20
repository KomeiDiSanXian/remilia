package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

const (
	storageExitHealthy = 0
	storageExitError   = 1
	storageExitUsage   = 2
	storageExitWarning = 3
)

type storageOptions struct {
	ConfigPath     string
	Account        string
	JSON           bool
	Repair         bool
	Offline        bool
	LeaseProtected bool
	AuditPath      string
	guardHooks     ownershipGuardHooks
}

type bucketState struct {
	Status       string   `json:"status"`
	BeforeStatus string   `json:"before_status,omitempty"`
	Changed      bool     `json:"changed,omitempty"`
	Actions      []string `json:"actions,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type walSpoolReport struct {
	bucketState
	Dir               string `json:"dir"`
	Initialized       bool   `json:"initialized"`
	Records           uint64 `json:"records"`
	Committed         uint64 `json:"committed"`
	Pending           uint64 `json:"pending"`
	Bytes             int64  `json:"bytes"`
	NextSeq           uint64 `json:"next_seq"`
	Truncated         bool   `json:"truncated"`
	Corrupt           bool   `json:"corrupt"`
	OrphanTempFiles   int    `json:"orphan_temp_files"`
	OrphanBackupFiles int    `json:"orphan_backup_files"`
	HistoryFiles      int    `json:"history_files"`
	HistoryBytes      int64  `json:"history_bytes"`
	HistoryTornTail   bool   `json:"history_torn_tail"`
	NeedsRepair       bool   `json:"needs_repair"`
}

type fileOutboxReport struct {
	bucketState
	Dir         string `json:"dir"`
	Initialized bool   `json:"initialized"`
	Bytes       int64  `json:"bytes"`
	Effects     uint64 `json:"effects"`
	Commits     uint64 `json:"commits"`
	Pending     uint64 `json:"pending"`
	Corrupted   bool   `json:"corrupted"`
	Truncated   bool   `json:"truncated"`
	OrphanTemps int    `json:"orphan_temps"`
	NeedsRepair bool   `json:"needs_repair"`
}

type filestoreReport struct {
	bucketState
	Dir            string `json:"dir"`
	Exists         bool   `json:"exists"`
	SnapshotFiles  int    `json:"snapshot_files"`
	Namespaces     int    `json:"namespaces"`
	Entries        int    `json:"entries"`
	ExpiredEntries int    `json:"expired_entries"`
	CorruptFiles   int    `json:"corrupt_files"`
	JournalPresent bool   `json:"journal_present"`
	JournalValid   bool   `json:"journal_valid"`
	JournalPhase   string `json:"journal_phase,omitempty"`
	StageDirs      int    `json:"stage_dirs"`
	OldDirs        int    `json:"old_dirs"`
	TempFiles      int    `json:"temp_files"`
	JournalTemps   int    `json:"journal_temps"`
	NeedsRepair    bool   `json:"needs_repair"`
}

type sqliteReport struct {
	bucketState
	Path        string   `json:"path"`
	Exists      bool     `json:"exists"`
	IntegrityOK bool     `json:"integrity_ok"`
	Integrity   []string `json:"integrity,omitempty"`
	Rows        int64    `json:"rows"`
	LiveRows    int64    `json:"live_rows"`
	Namespaces  int64    `json:"namespaces"`
	SchemaOK    bool     `json:"schema_ok"`
}

type redisStateReport struct {
	bucketState
	Keys        int `json:"keys"`
	Namespaces  int `json:"namespaces"`
	InvalidKeys int `json:"invalid_keys"`
}

type storageAccountReport struct {
	Account   string            `json:"account"`
	Status    string            `json:"status"`
	Spool     walSpoolReport    `json:"wal_spool"`
	Outbox    fileOutboxReport  `json:"file_outbox"`
	Filestore filestoreReport   `json:"filestore"`
	SQLite    sqliteReport      `json:"sqlite"`
	Redis     *redisStateReport `json:"redis_state,omitempty"`
	Warnings  []string          `json:"warnings,omitempty"`
	Errors    []string          `json:"errors,omitempty"`
}

type storageReport struct {
	Schema      int                       `json:"schema"`
	Repair      bool                      `json:"repair"`
	Status      string                    `json:"status"`
	Healthy     bool                      `json:"healthy"`
	Warnings    int                       `json:"warnings"`
	Errors      int                       `json:"errors"`
	Accounts    []storageAccountReport    `json:"accounts"`
	PluginScope *pluginScopeStorageReport `json:"plugin_scope,omitempty"`
}

func parseStorageOptions(args []string, stderr io.Writer) (storageOptions, error) {
	opts := storageOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("storage inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Account, "account", "", "account to inspect: tenant/platform/account (default: all accounts)")
	fs.BoolVar(&opts.JSON, "json", false, "print machine-readable JSON report")
	fs.BoolVar(&opts.Repair, "repair", false, "perform documented safe recovery under offline/lease ownership")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/accounts are stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during repair (fails if actively owned)")
	fs.StringVar(&opts.AuditPath, "audit-path", "", "audit log path override for repair mutations")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia storage inspect --config path [--account tenant/platform/account] [--json] [--repair] [--offline | --lease-protected] [--audit-path path]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if _, err := resolveConsistencyMode(opts.Offline, opts.LeaseProtected); err != nil {
		return opts, err
	}
	return opts, nil
}

func runStorageCommand(args []string, stdout, stderr io.Writer) int {
	return runStorageCommandContext(context.Background(), args, stdout, stderr)
}

func runStorageCommandContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		printStorageUsage(stderr)
		return storageExitUsage
	}
	switch args[0] {
	case "inspect":
		return runStorageInspect(ctx, args[1:], false, stdout, stderr)
	case "repair":
		return runStorageInspect(ctx, args[1:], true, stdout, stderr)
	case "-h", "--help", "help":
		printStorageUsage(stdout)
		return storageExitHealthy
	default:
		fmt.Fprintf(stderr, "storage: unknown subcommand %q\n", args[0])
		printStorageUsage(stderr)
		return storageExitUsage
	}
}

func printStorageUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  remilia storage inspect --config path [--account tenant/platform/account] [--json] [--repair] [--offline | --lease-protected] [--audit-path path]")
	fmt.Fprintln(w, "  remilia storage repair --config path [--account tenant/platform/account] [--json] [--offline | --lease-protected] [--audit-path path]")
}

func runStorageInspect(ctx context.Context, args []string, forceRepair bool, stdout, stderr io.Writer) int {
	opts, err := parseStorageOptions(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return storageExitHealthy
		}
		fmt.Fprintf(stderr, "storage inspect: %v\n", err)
		return storageExitUsage
	}
	if forceRepair {
		opts.Repair = true
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "storage inspect: load config: %v\n", err)
		return storageExitError
	}
	report, err := executeStorageInspect(ctx, cfg, opts)
	if opts.JSON {
		raw, marshalErr := jsonx.MarshalIndent(report)
		if marshalErr != nil {
			fmt.Fprintf(stderr, "storage inspect: encode report: %v\n", marshalErr)
			return storageExitError
		}
		fmt.Fprintln(stdout, string(raw))
	} else {
		printStorageReport(stdout, report)
	}
	if err != nil {
		printRedactedError(stderr, "storage inspect", err, cfg)
		return storageExitError
	}
	switch report.Status {
	case "error":
		return storageExitError
	case "warning":
		return storageExitWarning
	default:
		return storageExitHealthy
	}
}

func selectStorageAccounts(cfg *app.Config, filter string) ([]app.AccountConfig, error) {
	if strings.TrimSpace(filter) != "" {
		return selectConfigAccounts(cfg, filter)
	}
	accounts := append([]app.AccountConfig(nil), cfg.Accounts...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].AccountRef().Key() < accounts[j].AccountRef().Key()
	})
	return accounts, nil
}

func executeStorageInspect(ctx context.Context, cfg *app.Config, opts storageOptions) (report storageReport, retErr error) {
	report = storageReport{Schema: 1, Repair: opts.Repair, Status: "healthy", Healthy: true, Accounts: make([]storageAccountReport, 0)}
	if cfg == nil {
		return report, errors.New("config is nil")
	}
	accounts, err := selectStorageAccounts(cfg, opts.Account)
	if err != nil {
		return report, err
	}
	before := make([]storageAccountReport, 0, len(accounts))
	for _, ac := range accounts {
		if err := ctx.Err(); err != nil {
			return finalizeStorageReport(report, before), err
		}
		before = append(before, inspectStorageAccount(ctx, cfg, ac))
	}
	report.PluginScope = inspectStoragePluginScope(ctx, cfg)
	if !opts.Repair {
		return finalizeStorageReport(report, before), nil
	}
	if len(accounts) > 0 {
		guard, guardErr := acquireOwnershipGuardWith(ctx, cfg, accountRefs(accounts), opts.Offline, opts.LeaseProtected, opts.guardHooks)
		if guardErr != nil {
			return finalizeStorageReport(report, before), guardErr
		}
		ctx = guard.Context()
		defer func() {
			retErr = errors.Join(retErr, guard.Close())
		}()
	}
	after := make([]storageAccountReport, 0, len(accounts))
	var errs []error
	var auditEvents []control.AuditEvent
	type bucketMeta struct {
		status  string
		actions []string
		changed bool
		err     string
	}
	for i, ac := range accounts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			after = append(after, before[i])
			continue
		}
		b := before[i]
		metas := map[string]*bucketMeta{
			"wal":       {status: b.Spool.Status},
			"outbox":    {status: b.Outbox.Status},
			"filestore": {status: b.Filestore.Status},
			"sqlite":    {status: b.SQLite.Status},
		}
		if b.Redis != nil {
			metas["redis"] = &bucketMeta{status: b.Redis.Status}
		}
		var accountErrors []string
		if cfg.HA.Spool.Backend == "wal" && (b.Spool.Truncated || b.Spool.Corrupt || b.Spool.OrphanTempFiles > 0 || b.Spool.OrphanBackupFiles > 0 || b.Spool.HistoryTornTail || b.Spool.NeedsRepair) {
			// WAL 中间帧损坏时 Repair 会返回 ErrCorrupt 且不改写日志；交给 Repair 验证并报告。
			repairErr := wal.Repair(ctx, wal.Config{
				Dir:              ac.SpoolDir,
				HistoryRetention: app.Duration(cfg.HA.Spool.HistoryRetention),
			})
			actions := walRepairActions(b.Spool)
			meta := metas["wal"]
			meta.actions = actions
			if repairErr != nil {
				accountErrors = append(accountErrors, fmt.Sprintf("wal spool: %v", repairErr))
				meta.status = "error"
				meta.err = redactWithConfig(cfg, repairErr.Error())
				errs = append(errs, fmt.Errorf("account %s wal spool repair: %w", ac.AccountRef().Key(), repairErr))
			} else if len(actions) > 0 {
				meta.changed = true
			}
		}
		if cfg.HA.Outbox.Backend == "file" && (b.Outbox.Corrupted || b.Outbox.Truncated || b.Outbox.OrphanTemps > 0) {
			repairErr := fileoutbox.Repair(ctx, ac.OutboxDir)
			actions := outboxRepairActions(b.Outbox)
			meta := metas["outbox"]
			meta.actions = actions
			if repairErr != nil {
				accountErrors = append(accountErrors, fmt.Sprintf("file outbox: %v", repairErr))
				meta.status = "error"
				meta.err = redactWithConfig(cfg, repairErr.Error())
				errs = append(errs, fmt.Errorf("account %s file outbox repair: %w", ac.AccountRef().Key(), repairErr))
			} else if len(actions) > 0 {
				meta.changed = true
			}
		}
		if normalizeStateBackend(cfg.State.Backend) == "file" && b.Filestore.NeedsRepair {
			res, repairErr := filestore.Repair(ac.StateDir)
			meta := metas["filestore"]
			meta.actions = append([]string(nil), res.Actions...)
			if repairErr != nil {
				accountErrors = append(accountErrors, fmt.Sprintf("filestore: %v", repairErr))
				meta.status = "error"
				meta.err = redactWithConfig(cfg, repairErr.Error())
				errs = append(errs, fmt.Errorf("account %s filestore repair: %w", ac.AccountRef().Key(), repairErr))
			} else if res.Changed || len(res.Actions) > 0 {
				meta.changed = true
			}
		}
		a := inspectStorageAccount(ctx, cfg, ac)
		applyMeta := func(bs *bucketState, meta *bucketMeta) {
			bs.BeforeStatus = meta.status
			bs.Actions = append([]string(nil), meta.actions...)
			bs.Changed = meta.changed
			if meta.err != "" {
				bs.Status = "error"
				bs.Error = meta.err
			}
		}
		applyMeta(&a.Spool.bucketState, metas["wal"])
		applyMeta(&a.Outbox.bucketState, metas["outbox"])
		applyMeta(&a.Filestore.bucketState, metas["filestore"])
		applyMeta(&a.SQLite.bucketState, metas["sqlite"])
		if a.Redis != nil && metas["redis"] != nil {
			applyMeta(&a.Redis.bucketState, metas["redis"])
		}
		a = recomputeAccountStatus(a)
		after = append(after, a)
		changedAny := false
		for _, meta := range metas {
			if meta.changed {
				changedAny = true
			}
		}
		if changedAny || len(accountErrors) > 0 {
			ref := ac.AccountRef()
			event := control.AuditEvent{Action: "storage.repair", Target: ref.Key(), Account: ref, Actor: "remilia-cli", Result: control.AuditResultSuccess}
			if len(accountErrors) > 0 {
				event.Result = control.AuditResultFailure
				event.Error = strings.Join(accountErrors, "; ")
			}
			auditEvents = append(auditEvents, event)
		}
	}
	report = finalizeStorageReport(report, after)
	if len(errs) > 0 {
		retErr = errors.Join(errs...)
	}
	if len(auditEvents) > 0 {
		if auditErr := appendCLIAudit(cfg, opts.AuditPath, auditEvents...); auditErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("write audit log: %w", auditErr))
		}
	}
	return report, retErr
}

func walRepairActions(b walSpoolReport) []string {
	var actions []string
	if b.OrphanTempFiles > 0 || b.OrphanBackupFiles > 0 || (!b.Initialized && b.NeedsRepair) {
		actions = append(actions, "recover_compaction_files")
	}
	if b.Truncated {
		actions = append(actions, "truncate_torn_tail")
	}
	if b.HistoryTornTail {
		actions = append(actions, "truncate_history_tail")
	}
	if len(actions) == 0 && b.NeedsRepair {
		actions = append(actions, "rewrite_wal")
	}
	return actions
}

func outboxRepairActions(b fileOutboxReport) []string {
	var actions []string
	if b.Corrupted || b.Truncated {
		actions = append(actions, "rewrite_outbox_log")
	}
	if b.OrphanTemps > 0 {
		actions = append(actions, "remove_compact_temps")
	}
	return actions
}

func recomputeAccountStatus(a storageAccountReport) storageAccountReport {
	a.Warnings = nil
	a.Errors = nil
	a.Status = "healthy"
	add := func(name string, st bucketState) {
		switch st.Status {
		case "error":
			a.Status = "error"
			msg := name
			if st.Error != "" {
				msg += ": " + st.Error
			}
			a.Errors = append(a.Errors, msg)
		case "warning":
			if a.Status != "error" {
				a.Status = "warning"
			}
			a.Warnings = append(a.Warnings, name)
		}
	}
	add("wal_spool", a.Spool.bucketState)
	add("file_outbox", a.Outbox.bucketState)
	add("filestore", a.Filestore.bucketState)
	add("sqlite", a.SQLite.bucketState)
	if a.Redis != nil {
		add("redis_state", a.Redis.bucketState)
	}
	return a
}

func finalizeStorageReport(report storageReport, accounts []storageAccountReport) storageReport {
	report.Accounts = append(report.Accounts, accounts...)
	report.Warnings = 0
	report.Errors = 0
	for _, acct := range report.Accounts {
		report.Warnings += len(acct.Warnings)
		report.Errors += len(acct.Errors)
	}
	if report.PluginScope != nil {
		switch report.PluginScope.Status {
		case "error":
			report.Errors++
		case "warning":
			report.Warnings++
		}
	}
	switch {
	case report.Errors > 0:
		report.Status = "error"
	case report.Warnings > 0:
		report.Status = "warning"
	default:
		report.Status = "healthy"
	}
	report.Healthy = report.Status == "healthy"
	return report
}

func inspectStorageAccount(ctx context.Context, cfg *app.Config, ac app.AccountConfig) storageAccountReport {
	accountKey := ac.AccountRef().Key()
	stateBackend := normalizeStateBackend(cfg.State.Backend)
	report := storageAccountReport{
		Account: accountKey,
		Spool:   inspectWALBucket(cfg, ac, ctx),
		Outbox:  inspectOutboxBucket(cfg, ac),
	}
	switch stateBackend {
	case "file":
		report.Filestore = inspectFilestoreBucket(cfg, ac)
		report.SQLite = skippedSQLite("not_applicable")
	case "sqlite":
		report.Filestore = skippedFilestore("not_applicable")
		report.SQLite = inspectSQLiteBucket(ctx, cfg, ac)
	case "redis":
		report.Filestore = skippedFilestore("not_applicable")
		report.SQLite = skippedSQLite("not_applicable")
		report.Redis = inspectRedisBucket(ctx, cfg, accountKey)
	default:
		report.Filestore = skippedFilestore("not_applicable")
		report.SQLite = skippedSQLite("not_applicable")
	}
	return recomputeAccountStatus(report)
}

func skippedWAL(status string) walSpoolReport {
	return walSpoolReport{Status: status}
}

func inspectWALBucket(cfg *app.Config, ac app.AccountConfig, ctx context.Context) walSpoolReport {
	dir := ac.SpoolDir
	if normalizeStateBackend(cfg.HA.Spool.Backend) != "wal" && cfg.HA.Spool.Backend != "" {
		r := skippedWAL("not_applicable")
		r.Dir = dir
		return r
	}
	report := walSpoolReport{Dir: dir}
	if ctx.Err() != nil {
		report.Status = "error"
		report.Error = ctx.Err().Error()
		return report
	}
	logPath := filepath.Join(dir, "wal.log")
	if _, err := os.Stat(logPath); errors.Is(err, os.ErrNotExist) {
		tmpExists := fileExists(logPath + ".tmp")
		bakExists := fileExists(logPath + ".bak")
		if !tmpExists && !bakExists {
			report.Status = "absent"
			return report
		}
		if tmpExists {
			report.OrphanTempFiles = 1
		}
		if bakExists {
			report.OrphanBackupFiles = 1
		}
		report.NeedsRepair = true
		report.Status = "warning"
		return report
	} else if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	info, err := wal.Inspect(dir)
	if err != nil {
		report.Status = "error"
		if errors.Is(err, wal.ErrCorrupt) {
			report.Corrupt = true
		}
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	report.Initialized = true
	report.Records = info.Records
	report.Committed = info.Committed
	report.Pending = info.Pending
	report.Bytes = info.Bytes
	report.NextSeq = info.NextSeq
	report.Truncated = info.Truncated
	report.OrphanTempFiles = info.OrphanTempFiles
	report.OrphanBackupFiles = info.OrphanBackupFiles
	report.HistoryFiles = info.HistoryFiles
	report.HistoryBytes = info.HistoryBytes
	report.HistoryTornTail = info.HistoryTornTail
	report.NeedsRepair = report.Truncated || report.OrphanTempFiles > 0 || report.OrphanBackupFiles > 0 || report.HistoryTornTail
	if report.NeedsRepair {
		report.Status = "warning"
	} else {
		report.Status = "healthy"
	}
	return report
}

func inspectOutboxBucket(cfg *app.Config, ac app.AccountConfig) fileOutboxReport {
	dir := ac.OutboxDir
	if cfg.HA.Outbox.Backend != "" && normalizeStateBackend(cfg.HA.Outbox.Backend) != "file" {
		r := fileOutboxReport{Status: "not_applicable", Dir: dir}
		return r
	}
	report := fileOutboxReport{Dir: dir}
	logPath := filepath.Join(dir, "outbox.log")
	if _, err := os.Stat(logPath); errors.Is(err, os.ErrNotExist) {
		report.Status = "absent"
		return report
	} else if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	info, err := fileoutbox.Inspect(dir)
	if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	report.Initialized = true
	report.Bytes = info.Bytes
	report.Effects = info.Effects
	report.Commits = info.Commits
	report.Pending = info.Pending
	report.Corrupted = info.Corrupted
	report.Truncated = info.Truncated
	report.OrphanTemps = info.OrphanTemps
	report.NeedsRepair = report.Corrupted || report.Truncated || report.OrphanTemps > 0
	switch {
	case report.Corrupted:
		report.Status = "error"
		report.Error = "corrupted outbox log frame"
	case report.NeedsRepair:
		report.Status = "warning"
	default:
		report.Status = "healthy"
	}
	return report
}

func skippedFilestore(status string) filestoreReport {
	return filestoreReport{Status: status}
}

func inspectFilestoreBucket(cfg *app.Config, ac app.AccountConfig) filestoreReport {
	report := filestoreReport{Dir: ac.StateDir}
	info, err := filestore.Inspect(ac.StateDir)
	if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	report.Exists = info.Exists
	if !info.Exists {
		report.Status = "absent"
		return report
	}
	report.SnapshotFiles = info.SnapshotFiles
	report.Namespaces = info.Namespaces
	report.Entries = info.Entries
	report.ExpiredEntries = info.ExpiredEntries
	report.CorruptFiles = info.CorruptFiles
	report.JournalPresent = info.JournalPresent
	report.JournalValid = info.JournalValid
	report.JournalPhase = info.JournalPhase
	report.StageDirs = info.StageDirs
	report.OldDirs = info.OldDirs
	report.TempFiles = info.TempFiles
	report.JournalTemps = info.JournalTemps
	report.NeedsRepair = info.NeedsRepair
	switch {
	case report.CorruptFiles > 0 || (report.JournalPresent && !report.JournalValid):
		report.Status = "error"
		if report.CorruptFiles > 0 {
			report.Error = fmt.Sprintf("%d corrupt snapshot file(s)", report.CorruptFiles)
		} else {
			report.Error = "corrupt replace journal"
		}
	case report.NeedsRepair:
		report.Status = "warning"
	default:
		report.Status = "healthy"
	}
	return report
}

func skippedSQLite(status string) sqliteReport {
	return sqliteReport{Status: status}
}

func inspectSQLiteBucket(ctx context.Context, cfg *app.Config, ac app.AccountConfig) sqliteReport {
	path, err := stateTargetPath(cfg, ac, "sqlite")
	if err != nil {
		return sqliteReport{Status: "error", Error: redactWithConfig(cfg, err.Error())}
	}
	report := sqliteReport{Path: path}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		report.Status = "absent"
		return report
	} else if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	info, err := sqlitestore.InspectFile(ctx, path)
	if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	report.Exists = info.Exists
	report.IntegrityOK = info.IntegrityOK
	report.Integrity = info.Integrity
	report.Rows = info.Rows
	report.LiveRows = info.LiveRows
	report.Namespaces = info.Namespaces
	report.SchemaOK = info.SchemaOK
	if !report.IntegrityOK || !report.SchemaOK {
		report.Status = "error"
		if !report.IntegrityOK {
			report.Error = "sqlite integrity_check failed"
		} else {
			report.Error = "sqlite state table missing"
		}
	} else {
		report.Status = "healthy"
	}
	return report
}

func inspectRedisBucket(ctx context.Context, cfg *app.Config, accountKey string) *redisStateReport {
	report := &redisStateReport{Status: "healthy"}
	addr := strings.TrimSpace(cfg.State.Addr)
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Spool.Addr)
	}
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Lease.Addr)
	}
	if addr == "" {
		addr = strings.TrimSpace(cfg.HA.Outbox.Addr)
	}
	username, password := cfg.RedisCredentials()
	store, err := redisstore.Open(ctx, redisstore.Config{
		Addr:     addr,
		Username: username,
		Password: password,
		Prefix:   "state:",
	})
	if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	defer func() { _ = store.Close() }()
	info, err := store.Inspect(ctx, accountKey+"/")
	if err != nil {
		report.Status = "error"
		report.Error = redactWithConfig(cfg, err.Error())
		return report
	}
	report.Keys = info.Keys
	report.Namespaces = info.Namespaces
	report.InvalidKeys = info.InvalidKeys
	if report.InvalidKeys > 0 {
		report.Status = "error"
		report.Error = fmt.Sprintf("%d key(s) use unsupported key layout", report.InvalidKeys)
	}
	return report
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func printStorageReport(w io.Writer, report storageReport) {
	fmt.Fprintf(w, "storage: repair=%t status=%s healthy=%t warnings=%d errors=%d accounts=%d\n",
		report.Repair, report.Status, report.Healthy, report.Warnings, report.Errors, len(report.Accounts))
	for _, acct := range report.Accounts {
		fmt.Fprintf(w, "account=%s status=%s warnings=%d errors=%d\n", acct.Account, acct.Status, len(acct.Warnings), len(acct.Errors))
		fmt.Fprintf(w, "  wal_spool status=%s initialized=%t records=%d committed=%d pending=%d truncated=%t corrupt=%t orphan_temp=%d orphan_backup=%d history_torn_tail=%t\n",
			acct.Spool.Status, acct.Spool.Initialized, acct.Spool.Records, acct.Spool.Committed, acct.Spool.Pending,
			acct.Spool.Truncated, acct.Spool.Corrupt, acct.Spool.OrphanTempFiles, acct.Spool.OrphanBackupFiles, acct.Spool.HistoryTornTail)
		fmt.Fprintf(w, "  file_outbox status=%s initialized=%t effects=%d commits=%d pending=%d corrupted=%t truncated=%t orphan_temps=%d\n",
			acct.Outbox.Status, acct.Outbox.Initialized, acct.Outbox.Effects, acct.Outbox.Commits, acct.Outbox.Pending,
			acct.Outbox.Corrupted, acct.Outbox.Truncated, acct.Outbox.OrphanTemps)
		fmt.Fprintf(w, "  filestore status=%s exists=%t snapshots=%d namespaces=%d entries=%d corrupt=%d journal=%t/%s stages=%d olds=%d temps=%d\n",
			acct.Filestore.Status, acct.Filestore.Exists, acct.Filestore.SnapshotFiles, acct.Filestore.Namespaces,
			acct.Filestore.Entries, acct.Filestore.CorruptFiles, acct.Filestore.JournalPresent, acct.Filestore.JournalPhase,
			acct.Filestore.StageDirs, acct.Filestore.OldDirs, acct.Filestore.TempFiles)
		fmt.Fprintf(w, "  sqlite status=%s exists=%t integrity_ok=%t rows=%d live=%d namespaces=%d schema_ok=%t\n",
			acct.SQLite.Status, acct.SQLite.Exists, acct.SQLite.IntegrityOK, acct.SQLite.Rows, acct.SQLite.LiveRows,
			acct.SQLite.Namespaces, acct.SQLite.SchemaOK)
		if acct.Redis != nil {
			fmt.Fprintf(w, "  redis_state status=%s keys=%d namespaces=%d invalid_keys=%d\n",
				acct.Redis.Status, acct.Redis.Keys, acct.Redis.Namespaces, acct.Redis.InvalidKeys)
		}
		if len(acct.Spool.Actions) > 0 || len(acct.Outbox.Actions) > 0 || len(acct.Filestore.Actions) > 0 {
			fmt.Fprintf(w, "  repaired wal=%v outbox=%v filestore=%v\n", acct.Spool.Actions, acct.Outbox.Actions, acct.Filestore.Actions)
		}
		for _, warning := range acct.Warnings {
			fmt.Fprintf(w, "  warning=%s\n", warning)
		}
		for _, errText := range acct.Errors {
			fmt.Fprintf(w, "  error=%s\n", errText)
		}
	}
	printPluginScopeStorageReport(w, report.PluginScope)
}
