package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	secretbackup "github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
)

type stateReencryptOptions struct {
	ConfigPath     string
	Account        string
	DryRun         bool
	JSON           bool
	Offline        bool
	LeaseProtected bool
	Backups        []string
	BackupScope    string
	AuditPath      string
	guardHooks     ownershipGuardHooks
}

type repeatedStringFlag struct {
	values *[]string
}

func (f repeatedStringFlag) String() string {
	if f.values == nil {
		return ""
	}
	return strings.Join(*f.values, ",")
}

func (f repeatedStringFlag) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return errors.New("value must not be empty")
	}
	*f.values = append(*f.values, value)
	return nil
}

type rekeyNamespaceReport struct {
	Namespace       string `json:"namespace"`
	Scanned         int    `json:"scanned"`
	Migrated        int    `json:"migrated"`
	AlreadyActive   int    `json:"already_active"`
	LegacyPlaintext int    `json:"legacy_plaintext"`
	WouldMigrate    int    `json:"would_migrate,omitempty"`
	Failed          int    `json:"failed"`
	Verified        bool   `json:"verified"`
	Error           string `json:"error,omitempty"`
}

type rekeyAccountReport struct {
	Account         string                 `json:"account"`
	Skipped         string                 `json:"skipped,omitempty"`
	Scanned         int                    `json:"scanned"`
	Migrated        int                    `json:"migrated"`
	AlreadyActive   int                    `json:"already_active"`
	LegacyPlaintext int                    `json:"legacy_plaintext"`
	WouldMigrate    int                    `json:"would_migrate,omitempty"`
	Failed          int                    `json:"failed"`
	Verified        bool                   `json:"verified"`
	Namespaces      []rekeyNamespaceReport `json:"namespaces"`
	Error           string                 `json:"error,omitempty"`
}

type rekeyAuditReport struct {
	Path            string `json:"path"`
	Scanned         int    `json:"scanned"`
	Migrated        int    `json:"migrated"`
	AlreadyActive   int    `json:"already_active"`
	LegacyPlaintext int    `json:"legacy_plaintext"`
	WouldMigrate    int    `json:"would_migrate,omitempty"`
	Failed          int    `json:"failed"`
	Verified        int    `json:"verified"`
	Error           string `json:"error,omitempty"`
}

type rekeyBackupReport struct {
	Path            string `json:"path"`
	Format          string `json:"format"`
	Scanned         int    `json:"scanned"`
	Migrated        int    `json:"migrated"`
	AlreadyActive   int    `json:"already_active"`
	LegacyPlaintext int    `json:"legacy_plaintext"`
	WouldMigrate    int    `json:"would_migrate,omitempty"`
	Failed          int    `json:"failed"`
	Verified        int    `json:"verified"`
	Error           string `json:"error,omitempty"`
}

type rekeyReport struct {
	Schema          int                     `json:"schema"`
	DryRun          bool                    `json:"dry_run"`
	ActiveKeyID     string                  `json:"active_key_id,omitempty"`
	Accounts        []rekeyAccountReport    `json:"accounts"`
	PluginScope     *rekeyPluginScopeReport `json:"plugin_scope,omitempty"`
	Audit           *rekeyAuditReport       `json:"audit,omitempty"`
	Backups         []rekeyBackupReport     `json:"backups,omitempty"`
	Scanned         int                     `json:"scanned"`
	Migrated        int                     `json:"migrated"`
	AlreadyActive   int                     `json:"already_active"`
	LegacyPlaintext int                     `json:"legacy_plaintext"`
	WouldMigrate    int                     `json:"would_migrate,omitempty"`
	Failed          int                     `json:"failed"`
	Verified        bool                    `json:"verified"`
	OK              bool                    `json:"ok"`
}

func parseStateReencryptArgs(args []string, stderr io.Writer) (stateReencryptOptions, error) {
	opts := stateReencryptOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("state reencrypt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Account, "account", "", "account to re-encrypt: tenant/platform/account (default: all accounts)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "scan and report counts without writing state, audit logs or backups")
	fs.BoolVar(&opts.JSON, "json", false, "print machine-readable JSON report")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/accounts are stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during re-encryption (fails if actively owned)")
	fs.Var(repeatedStringFlag{values: &opts.Backups}, "backup", "backup records file (secret/backup JSONL) or backup archive (.rbk) to re-encrypt (repeatable)")
	fs.StringVar(&opts.BackupScope, "backup-scope", "", "fallback backup scope for legacy plaintext secret/backup records (default: inferred from file/namespace)")
	fs.StringVar(&opts.AuditPath, "audit-path", "", "audit log path override (default admin.audit_path or data/admin-audit.jsonl)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia state reencrypt --config path [--account tenant/platform/account] [--dry-run] [--json] [--offline | --lease-protected] [--backup file ...]")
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

func runStateReencrypt(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseStateReencryptArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "state reencrypt: %v\n", err)
		return 2
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "state reencrypt: load config: %v\n", redactWithConfig(nil, err.Error()))
		return 1
	}
	report, execErr := executeStateReencrypt(ctx, cfg, opts)
	if opts.JSON {
		raw, marshalErr := jsonx.MarshalIndent(report)
		if marshalErr != nil {
			fmt.Fprintf(stderr, "state reencrypt: encode report: %v\n", marshalErr)
			return 1
		}
		fmt.Fprintln(stdout, string(raw))
	} else {
		printStateReencryptReport(stdout, report)
	}
	if execErr != nil {
		printRedactedError(stderr, "state reencrypt", execErr, cfg)
		return 1
	}
	if !report.OK {
		return 1
	}
	return 0
}

func redactWithConfig(cfg *app.Config, text string) string {
	if cfg == nil {
		return text
	}
	return secret.Redact(text, cfg.SecretValues()...)
}

func executeStateReencrypt(ctx context.Context, cfg *app.Config, opts stateReencryptOptions) (report rekeyReport, retErr error) {
	report = rekeyReport{Schema: 1, DryRun: opts.DryRun, Accounts: make([]rekeyAccountReport, 0), OK: true, Verified: !opts.DryRun}
	if cfg == nil {
		return report, errors.New("config is nil")
	}
	if !cfg.EncryptionEnabled() {
		return report, errors.New("secrets.encryption.enabled is required for re-encryption")
	}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		return report, err
	}
	report.ActiveKeyID = ring.ActiveKeyID()
	var accounts []app.AccountConfig
	if strings.TrimSpace(opts.Account) != "" {
		accounts, err = selectConfigAccounts(cfg, opts.Account)
		if err != nil {
			return report, err
		}
	} else {
		accounts = append([]app.AccountConfig(nil), cfg.Accounts...)
		sort.Slice(accounts, func(i, j int) bool {
			return accounts[i].AccountRef().Key() < accounts[j].AccountRef().Key()
		})
	}
	var errs []error
	if len(accounts) > 0 {
		guard, guardErr := acquireOwnershipGuardWith(ctx, cfg, accountRefs(accounts), opts.Offline, opts.LeaseProtected, opts.guardHooks)
		if guardErr != nil {
			return report, guardErr
		}
		ctx = guard.Context()
		defer func() {
			retErr = errors.Join(retErr, guard.Close())
		}()
	}
	backend := normalizeStateBackend(cfg.State.Backend)
	for _, ac := range accounts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		ref := ac.AccountRef()
		accountKey := ref.Key()
		acct := rekeyAccountReport{Account: accountKey, Namespaces: make([]rekeyNamespaceReport, 0)}
		if !cfg.EncryptsState() {
			acct.Skipped = "encrypt_state disabled"
			acct.Verified = true
			report.Accounts = append(report.Accounts, acct)
			continue
		}
		if backend == "file" || backend == "sqlite" {
			path, pathErr := stateTargetPath(cfg, ac, backend)
			if pathErr != nil {
				acct.Failed = 1
				acct.Error = redactWithConfig(cfg, pathErr.Error())
				acct.Verified = false
				report.Accounts = append(report.Accounts, acct)
				errs = append(errs, fmt.Errorf("account %s: %w", accountKey, pathErr))
				continue
			}
			if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
				acct.Verified = true
				report.Accounts = append(report.Accounts, acct)
				continue
			} else if statErr != nil {
				wrapped := fmt.Errorf("inspect state path: %w", statErr)
				acct.Failed = 1
				acct.Error = redactWithConfig(cfg, wrapped.Error())
				acct.Verified = false
				report.Accounts = append(report.Accounts, acct)
				errs = append(errs, fmt.Errorf("account %s: %w", accountKey, wrapped))
				continue
			}
		}
		store, closeStore, openErr := app.BuildState(ctx, cfg, ac)
		if openErr != nil {
			wrapped := fmt.Errorf("open state: %w", openErr)
			acct.Failed = 1
			acct.Error = redactWithConfig(cfg, wrapped.Error())
			acct.Verified = false
			report.Accounts = append(report.Accounts, acct)
			errs = append(errs, fmt.Errorf("account %s: %w", accountKey, wrapped))
			continue
		}
		enc, ok := store.(*encrypted.Store)
		if !ok {
			_ = closeStore()
			wrapped := fmt.Errorf("state store %T is not wrapped with state/encrypted", store)
			acct.Failed = 1
			acct.Error = redactWithConfig(cfg, wrapped.Error())
			acct.Verified = false
			report.Accounts = append(report.Accounts, acct)
			errs = append(errs, fmt.Errorf("account %s: %w", accountKey, wrapped))
			continue
		}
		namespaces, listErr := enc.ListNamespaces(ctx)
		if listErr != nil {
			_ = closeStore()
			wrapped := fmt.Errorf("list namespaces: %w", listErr)
			acct.Failed = 1
			acct.Error = redactWithConfig(cfg, wrapped.Error())
			acct.Verified = false
			report.Accounts = append(report.Accounts, acct)
			errs = append(errs, fmt.Errorf("account %s: %w", accountKey, wrapped))
			continue
		}
		sort.Strings(namespaces)
		accountFailed := false
		for _, ns := range namespaces {
			if backend == "redis" && !strings.HasPrefix(ns, accountKey+"/") {
				continue
			}
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				accountFailed = true
				break
			}
			nsReport := rekeyNamespaceReport{Namespace: ns}
			migrated, migErr := enc.MigrateNamespaceWithOptions(ctx, ns, encrypted.MigrateOptions{DryRun: opts.DryRun})
			nsReport.Scanned = migrated.Scanned
			nsReport.Migrated = migrated.Migrated
			nsReport.AlreadyActive = migrated.AlreadyActive
			nsReport.LegacyPlaintext = migrated.LegacyPlaintext
			nsReport.WouldMigrate = migrated.WouldMigrate
			if migErr != nil {
				nsReport.Failed = 1
				nsReport.Error = redactWithConfig(cfg, migErr.Error())
				accountFailed = true
				errs = append(errs, fmt.Errorf("account %s namespace %s: %w", accountKey, ns, migErr))
			} else if !opts.DryRun {
				if _, verifyErr := enc.VerifyNamespace(ctx, ns); verifyErr != nil {
					nsReport.Failed = 1
					nsReport.Error = redactWithConfig(cfg, verifyErr.Error())
					accountFailed = true
					errs = append(errs, fmt.Errorf("account %s namespace %s verify: %w", accountKey, ns, verifyErr))
				} else {
					nsReport.Verified = true
				}
			}
			acct.Namespaces = append(acct.Namespaces, nsReport)
			acct.Scanned += nsReport.Scanned
			acct.Migrated += nsReport.Migrated
			acct.AlreadyActive += nsReport.AlreadyActive
			acct.LegacyPlaintext += nsReport.LegacyPlaintext
			acct.WouldMigrate += nsReport.WouldMigrate
			acct.Failed += nsReport.Failed
		}
		if closeErr := closeStore(); closeErr != nil {
			accountFailed = true
			acct.Failed++
			if acct.Error == "" {
				acct.Error = redactWithConfig(cfg, closeErr.Error())
			}
			errs = append(errs, fmt.Errorf("account %s close state: %w", accountKey, closeErr))
		}
		if accountFailed && acct.Error == "" {
			acct.Error = "one or more namespaces failed"
		}
		acct.Verified = !opts.DryRun && !accountFailed && acct.Failed == 0
		report.Accounts = append(report.Accounts, acct)
		report.Scanned += acct.Scanned
		report.Migrated += acct.Migrated
		report.AlreadyActive += acct.AlreadyActive
		report.LegacyPlaintext += acct.LegacyPlaintext
		report.WouldMigrate += acct.WouldMigrate
		report.Failed += acct.Failed
	}

	// #677：node/cluster 插件作用域状态（Scope plugin-state）与账号状态一并扫描/
	// 迁移/校验；缺失工件/未启用 encrypt_state 时按 no-op 成功报告。
	pluginScopeReport, pluginScopeErr := reencryptPluginScope(ctx, cfg, opts)
	if pluginScopeReport != nil {
		report.PluginScope = pluginScopeReport
		report.Scanned += pluginScopeReport.Scanned
		report.Migrated += pluginScopeReport.Migrated
		report.AlreadyActive += pluginScopeReport.AlreadyActive
		report.LegacyPlaintext += pluginScopeReport.LegacyPlaintext
		report.WouldMigrate += pluginScopeReport.WouldMigrate
		report.Failed += pluginScopeReport.Failed
	}
	if pluginScopeErr != nil {
		errs = append(errs, pluginScopeErr)
	}

	if cfg.EncryptsAudit() {
		auditPath := cliAuditPath(cfg, opts.AuditPath)
		auditReport := &rekeyAuditReport{Path: auditPath}
		ar, auditErr := control.MigrateFileAuditLogWithOptions(auditPath, ring, "audit", control.AuditMigrationOptions{DryRun: opts.DryRun})
		auditReport.Scanned = ar.Scanned
		auditReport.Migrated = ar.Migrated
		auditReport.AlreadyActive = ar.AlreadyActive
		auditReport.LegacyPlaintext = ar.LegacyPlaintext
		auditReport.WouldMigrate = ar.WouldMigrate
		auditReport.Verified = ar.Verified
		if auditErr != nil {
			auditReport.Failed = 1
			auditReport.Error = redactWithConfig(cfg, auditErr.Error())
			errs = append(errs, fmt.Errorf("audit log: %w", auditErr))
		}
		report.Audit = auditReport
		report.Scanned += ar.Scanned
		report.Migrated += ar.Migrated
		report.AlreadyActive += ar.AlreadyActive
		report.LegacyPlaintext += ar.LegacyPlaintext
		report.WouldMigrate += ar.WouldMigrate
		report.Failed += auditReport.Failed
	}

	backups := append([]string(nil), opts.Backups...)
	sort.Strings(backups)
	for _, backupPath := range backups {
		backupReport := rekeyBackupReport{Path: backupPath, Format: "records"}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		isArchive, detectErr := isBackupArchive(backupPath)
		if detectErr != nil {
			backupReport.Failed = 1
			backupReport.Error = redactWithConfig(cfg, detectErr.Error())
			report.Backups = append(report.Backups, backupReport)
			report.Failed++
			errs = append(errs, fmt.Errorf("backup %s: %w", backupPath, detectErr))
			continue
		}
		if isArchive {
			backupReport.Format = "archive"
			br, reencryptErr := backup.ReencryptFile(ctx, backupPath, ring, backup.ReencryptOptions{
				DryRun:      opts.DryRun,
				AllowLegacy: cfg.Secrets.Encryption.AllowsLegacyPlaintext(),
			})
			backupReport.Scanned = br.Scanned
			backupReport.Migrated = br.Migrated
			backupReport.AlreadyActive = br.AlreadyActive
			backupReport.LegacyPlaintext = br.LegacyPlaintext
			backupReport.WouldMigrate = br.WouldMigrate
			backupReport.Verified = br.Verified
			if reencryptErr != nil {
				backupReport.Failed = 1
				backupReport.Error = redactWithConfig(cfg, reencryptErr.Error())
				errs = append(errs, fmt.Errorf("backup %s: %w", backupPath, reencryptErr))
			}
		} else {
			br, migrateErr := secretbackup.MigrateFile(ctx, backupPath, ring, opts.BackupScope, secretbackup.MigrateOptions{DryRun: opts.DryRun})
			backupReport.Scanned = br.Scanned
			backupReport.Migrated = br.Migrated
			backupReport.AlreadyActive = br.AlreadyActive
			backupReport.LegacyPlaintext = br.LegacyPlaintext
			backupReport.WouldMigrate = br.WouldMigrate
			backupReport.Verified = br.Verified
			if migrateErr != nil {
				backupReport.Failed = 1
				backupReport.Error = redactWithConfig(cfg, migrateErr.Error())
				errs = append(errs, fmt.Errorf("backup %s: %w", backupPath, migrateErr))
			}
		}
		report.Backups = append(report.Backups, backupReport)
		report.Scanned += backupReport.Scanned
		report.Migrated += backupReport.Migrated
		report.AlreadyActive += backupReport.AlreadyActive
		report.LegacyPlaintext += backupReport.LegacyPlaintext
		report.WouldMigrate += backupReport.WouldMigrate
		report.Failed += backupReport.Failed
	}

	report.OK = report.Failed == 0 && len(errs) == 0
	if !opts.DryRun && report.OK {
		for _, acct := range report.Accounts {
			if !acct.Verified && acct.Skipped == "" {
				report.OK = false
				break
			}
		}
		if report.PluginScope != nil && report.PluginScope.Skipped == "" && !report.PluginScope.Verified {
			report.OK = false
		}
		if report.Audit != nil && report.Audit.Scanned > 0 && report.Audit.Verified != report.Audit.Scanned {
			report.OK = false
		}
		for _, b := range report.Backups {
			if b.Scanned > 0 && b.Verified != b.Scanned {
				report.OK = false
			}
		}
	}
	if report.OK {
		report.Verified = !opts.DryRun
	} else {
		report.Verified = false
	}
	if !opts.DryRun {
		events := buildRekeyAuditEvents(cfg, report)
		if len(events) > 0 {
			if auditErr := appendCLIAudit(cfg, opts.AuditPath, events...); auditErr != nil {
				errs = append(errs, fmt.Errorf("write audit log: %w", auditErr))
				report.OK = false
				report.Verified = false
			}
		}
	}
	if len(errs) > 0 {
		retErr = errors.Join(errs...)
	}
	return report, retErr
}

func isBackupArchive(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, len(backup.ArchiveMagic))
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return false, readErr
	}
	return n == len(buf) && string(buf) == backup.ArchiveMagic, nil
}

func buildRekeyAuditEvents(cfg *app.Config, report rekeyReport) []control.AuditEvent {
	var events []control.AuditEvent
	for _, acct := range report.Accounts {
		ref, _ := parseAccountIfValid(acct.Account)
		if acct.Failed > 0 {
			events = append(events, control.AuditEvent{
				Action:  "state.reencrypt",
				Target:  acct.Account,
				Account: ref,
				Actor:   "remilia-cli",
				Result:  control.AuditResultFailure,
				Error:   acct.Error,
			})
		}
		if acct.Migrated > 0 {
			events = append(events, control.AuditEvent{
				Action:  "state.reencrypt",
				Target:  acct.Account,
				Account: ref,
				Actor:   "remilia-cli",
				Result:  control.AuditResultSuccess,
			})
		}
	}
	if report.PluginScope != nil {
		if report.PluginScope.Failed > 0 {
			events = append(events, control.AuditEvent{
				Action: "state.reencrypt",
				Target: "plugin-scope",
				Actor:  "remilia-cli",
				Result: control.AuditResultFailure,
				Error:  report.PluginScope.Error,
			})
		} else if report.PluginScope.Migrated > 0 {
			events = append(events, control.AuditEvent{
				Action: "state.reencrypt",
				Target: "plugin-scope",
				Actor:  "remilia-cli",
				Result: control.AuditResultSuccess,
			})
		}
	}
	if report.Audit != nil {
		if report.Audit.Failed > 0 {
			events = append(events, control.AuditEvent{
				Action: "audit.reencrypt",
				Target: report.Audit.Path,
				Actor:  "remilia-cli",
				Result: control.AuditResultFailure,
				Error:  report.Audit.Error,
			})
		} else if report.Audit.Migrated > 0 {
			events = append(events, control.AuditEvent{
				Action: "audit.reencrypt",
				Target: report.Audit.Path,
				Actor:  "remilia-cli",
				Result: control.AuditResultSuccess,
			})
		}
	}
	for _, b := range report.Backups {
		if b.Failed > 0 {
			events = append(events, control.AuditEvent{
				Action: "backup.reencrypt",
				Target: b.Path,
				Actor:  "remilia-cli",
				Result: control.AuditResultFailure,
				Error:  b.Error,
			})
		} else if b.Migrated > 0 {
			events = append(events, control.AuditEvent{
				Action: "backup.reencrypt",
				Target: b.Path,
				Actor:  "remilia-cli",
				Result: control.AuditResultSuccess,
			})
		}
	}
	return events
}

func parseAccountIfValid(key string) (identity.AccountRef, error) {
	return identity.ParseKey(key)
}

func printStateReencryptReport(w io.Writer, report rekeyReport) {
	fmt.Fprintf(w, "reencrypt: dry_run=%t active_key_id=%s accounts=%d scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d ok=%t verified=%t\n",
		report.DryRun, report.ActiveKeyID, len(report.Accounts), report.Scanned, report.Migrated,
		report.AlreadyActive, report.LegacyPlaintext, report.WouldMigrate, report.Failed, report.OK, report.Verified)
	for _, acct := range report.Accounts {
		if acct.Skipped != "" {
			fmt.Fprintf(w, "account=%s skipped=%s\n", acct.Account, acct.Skipped)
			continue
		}
		fmt.Fprintf(w, "account=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%t\n",
			acct.Account, acct.Scanned, acct.Migrated, acct.AlreadyActive, acct.LegacyPlaintext, acct.WouldMigrate, acct.Failed, acct.Verified)
		for _, ns := range acct.Namespaces {
			fmt.Fprintf(w, "  namespace=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%t\n",
				ns.Namespace, ns.Scanned, ns.Migrated, ns.AlreadyActive, ns.LegacyPlaintext, ns.WouldMigrate, ns.Failed, ns.Verified)
		}
	}
	if report.PluginScope != nil {
		if report.PluginScope.Skipped != "" {
			fmt.Fprintf(w, "plugin_scope scope=%s store=%s skipped=%s\n",
				report.PluginScope.Scope, report.PluginScope.Store, report.PluginScope.Skipped)
		} else {
			fmt.Fprintf(w, "plugin_scope scope=%s store=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%t\n",
				report.PluginScope.Scope, report.PluginScope.Store, report.PluginScope.Scanned, report.PluginScope.Migrated,
				report.PluginScope.AlreadyActive, report.PluginScope.LegacyPlaintext, report.PluginScope.WouldMigrate,
				report.PluginScope.Failed, report.PluginScope.Verified)
			for _, ns := range report.PluginScope.Namespaces {
				fmt.Fprintf(w, "  plugin_scope_namespace=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%t\n",
					ns.Namespace, ns.Scanned, ns.Migrated, ns.AlreadyActive, ns.LegacyPlaintext, ns.WouldMigrate, ns.Failed, ns.Verified)
			}
		}
	}
	if report.Audit != nil {
		fmt.Fprintf(w, "audit=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%d\n",
			report.Audit.Path, report.Audit.Scanned, report.Audit.Migrated, report.Audit.AlreadyActive,
			report.Audit.LegacyPlaintext, report.Audit.WouldMigrate, report.Audit.Failed, report.Audit.Verified)
	}
	for _, b := range report.Backups {
		fmt.Fprintf(w, "backup=%s format=%s scanned=%d migrated=%d already_active=%d legacy_plaintext=%d would_migrate=%d failed=%d verified=%d\n",
			b.Path, b.Format, b.Scanned, b.Migrated, b.AlreadyActive, b.LegacyPlaintext, b.WouldMigrate, b.Failed, b.Verified)
	}
}
