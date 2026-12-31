package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type backupRestoreOptions struct {
	ConfigPath     string
	Archive        string
	Account        string
	DryRun         bool
	Overwrite      bool
	Offline        bool
	LeaseProtected bool
	RemapNodeScope bool
	AuditPath      string
	// guardHooks 仅用于包内确定性测试注入租约/时钟；CLI 解析不设置。
	guardHooks ownershipGuardHooks
}

func parseBackupRestoreArgs(args []string, stderr io.Writer) (backupRestoreOptions, error) {
	opts := backupRestoreOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("backup restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Archive, "archive", "", "archive path")
	fs.StringVar(&opts.Account, "account", "", "restore only this account: tenant/platform/account")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "verify archive and print restore plan without writing")
	fs.BoolVar(&opts.Overwrite, "overwrite", false, "replace non-empty target (audited)")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/account is stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during restore (fails if actively owned)")
	fs.BoolVar(&opts.RemapNodeScope, "remap-node-scope", false, "rewrite @node/<archive-node-id>/ plugin-scope namespaces to @node/<config-node-id>/")
	fs.StringVar(&opts.AuditPath, "audit-path", "", "audit log path override for overwrite (default admin.audit_path or data/admin-audit.jsonl)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia backup restore --archive <archive> [--config path] [--account tenant/platform/account] [--dry-run] [--overwrite] [--offline | --lease-protected] [--remap-node-scope] [--audit-path path]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		if fs.NArg() == 1 && strings.TrimSpace(opts.Archive) == "" {
			opts.Archive = fs.Arg(0)
		} else {
			return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
		}
	}
	if strings.TrimSpace(opts.Archive) == "" {
		return opts, errors.New("--archive <archive> is required")
	}
	if _, err := resolveConsistencyMode(opts.Offline, opts.LeaseProtected); err != nil {
		return opts, err
	}
	return opts, nil
}

type restoreAccountPlan struct {
	Account app.AccountConfig
	Entries []state.Entry
}

func runBackupRestore(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseBackupRestoreArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "backup restore: %v\n", err)
		return 2
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "backup restore: load config: %v\n", err)
		return 1
	}
	if err := executeBackupRestore(ctx, cfg, opts, stdout); err != nil {
		printRedactedError(stderr, "backup restore", err, cfg)
		return 1
	}
	return 0
}

func executeBackupRestore(ctx context.Context, cfg *app.Config, opts backupRestoreOptions, stdout io.Writer) (retErr error) {
	manifest, err := backup.InspectFile(opts.Archive)
	if err != nil {
		return err
	}
	// #766：较新 framework 归档拒绝恢复（含 --dry-run），且在任何目标写入/租约保护前失败。
	if err := backup.CheckToolCompatibility(manifest, resolvedFrameworkVersion()); err != nil {
		return err
	}
	selectedKeys, err := selectRestoreAccounts(manifest, cfg, opts.Account)
	if err != nil {
		return err
	}
	accountByKey := make(map[string]app.AccountConfig, len(cfg.Accounts))
	for _, ac := range cfg.Accounts {
		accountByKey[ac.AccountRef().Key()] = ac
	}
	selectedRefs := make([]identity.AccountRef, 0, len(selectedKeys))
	for _, key := range selectedKeys {
		ac, ok := accountByKey[key]
		if !ok {
			return fmt.Errorf("archive account %s is not configured in config; add the account or select a subset with --account", key)
		}
		selectedRefs = append(selectedRefs, ac.AccountRef())
	}
	needKey := archiveHasEncryptedComponents(manifest)
	var ring *envelope.Keyring
	if cfg.EncryptionEnabled() {
		ring, err = cfg.EncryptionKeyring()
		if err != nil {
			return err
		}
	}
	if needKey && ring == nil {
		return fmt.Errorf("%w: archive contains encrypted components but secrets.encryption is not enabled/configured in config", envelope.ErrNoKey)
	}
	rejectPlaintext := cfg.EncryptionEnabled() && cfg.EncryptsBackups() && !cfg.Secrets.Encryption.AllowsLegacyPlaintext()
	if rejectPlaintext && !manifest.Encryption.Enabled {
		return fmt.Errorf("%w: archive is not encrypted; enable backup encryption or allow legacy plaintext in config", envelope.ErrPlaintext)
	}
	if len(selectedRefs) > 0 {
		guard, err := acquireOwnershipGuardWith(ctx, cfg, selectedRefs, opts.Offline, opts.LeaseProtected, opts.guardHooks)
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
	}
	archive, err := backup.DecodeFile(opts.Archive, backup.VerifyOptions{
		Keyring:                 ring,
		RejectPlaintext:         rejectPlaintext,
		CurrentFrameworkVersion: resolvedFrameworkVersion(),
	})
	if err != nil {
		return err
	}
	backend := normalizeStateBackend(cfg.State.Backend)
	if backend == "memory" {
		// #766：memory 目标不是持久化恢复，明确警告避免误当持久化数据。
		fmt.Fprintln(stdout, "warning: state.backend=memory is ephemeral; restored records are lost when this process exits; use file/sqlite/redis for durable restore")
	}
	plans, mediaFiles, haveMedia, err := buildRestorePlan(archive, cfg, selectedKeys, backend, opts.Account == "")
	if err != nil {
		return err
	}
	pluginScopeEntries, havePluginScope, err := buildRestorePluginScopePlan(archive, opts.Account == "", cfg.Node.ID, opts.RemapNodeScope)
	if err != nil {
		return err
	}
	// 目标非空检查（默认禁止静默覆盖）。
	for i := range plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		plan := &plans[i]
		existing, err := snapshotAccountTarget(ctx, cfg, plan.Account, backend)
		if err != nil {
			return fmt.Errorf("inspect target account %s: %w", plan.Account.AccountRef().Key(), err)
		}
		if len(existing) > 0 && !opts.Overwrite {
			return fmt.Errorf("%w: target account %s is not empty (%d record(s)); restore requires an empty target or explicit --overwrite (audited)",
				backup.ErrTargetNotEmpty, plan.Account.AccountRef().Key(), len(existing))
		}
	}
	if havePluginScope {
		existing, err := snapshotPluginScopeTarget(ctx, cfg, backend)
		if err != nil {
			return fmt.Errorf("inspect target plugin-scope state: %w", err)
		}
		if len(existing) > 0 && !opts.Overwrite {
			return fmt.Errorf("%w: target plugin-scope state is not empty (%d record(s)); restore requires an empty target or explicit --overwrite (audited)",
				backup.ErrTargetNotEmpty, len(existing))
		}
	}
	if haveMedia {
		if cfg.Media.BackendKind() == "object" {
			return errors.New("archive contains media component but media.backend=object is not supported for local restore")
		}
		if !cfg.Media.Enabled() {
			return errors.New("archive contains media component but media.dir is not configured")
		}
		empty, err := backup.MediaDirEmpty(cfg.Media.Dir)
		if err != nil {
			return err
		}
		if !empty && !opts.Overwrite {
			return fmt.Errorf("%w: media target %s is not empty; restore requires an empty target or explicit --overwrite (audited)", backup.ErrTargetNotEmpty, cfg.Media.Dir)
		}
	}
	if opts.DryRun {
		totalRecords := 0
		for _, plan := range plans {
			totalRecords += len(plan.Entries)
			fmt.Fprintf(stdout, "dry-run: would restore account=%s records=%d\n", plan.Account.AccountRef().Key(), len(plan.Entries))
		}
		if havePluginScope {
			fmt.Fprintf(stdout, "dry-run: would restore plugin-scope records=%d\n", len(pluginScopeEntries))
			if opts.RemapNodeScope {
				fmt.Fprintf(stdout, "dry-run: plugin-scope node namespaces remapped to @node/%s/\n", cfg.Node.ID)
			}
		}
		if haveMedia {
			fmt.Fprintf(stdout, "dry-run: would restore media files=%d\n", len(mediaFiles))
		}
		fmt.Fprintf(stdout, "dry-run: restore plan archive=%s accounts=%d media=%t plugin_scope=%t records=%d overwrite=%t\n",
			opts.Archive, len(plans), haveMedia, havePluginScope, totalRecords, opts.Overwrite)
		return nil
	}
	var auditLog *control.FileAuditLog
	if opts.Overwrite {
		auditPath := strings.TrimSpace(opts.AuditPath)
		if auditPath == "" {
			auditPath = strings.TrimSpace(cfg.Admin.AuditPath)
		}
		if auditPath == "" {
			auditPath = filepath.Join("data", "admin-audit.jsonl")
		}
		if cfg.EncryptsAudit() {
			ringAudit, err := cfg.EncryptionKeyring()
			if err != nil {
				return err
			}
			auditLog, err = control.OpenEncryptedFileAuditLog(auditPath, ringAudit, "audit")
			if err != nil {
				return fmt.Errorf("open overwrite audit log: %w", err)
			}
		} else {
			auditLog, err = control.OpenFileAuditLog(auditPath)
			if err != nil {
				return fmt.Errorf("open overwrite audit log: %w", err)
			}
		}
		defer func() { _ = auditLog.Close() }()
		defer func() {
			if retErr == nil {
				return
			}
			msg := secret.Redact(retErr.Error(), cfg.SecretValues()...)
			for _, ref := range selectedRefs {
				_ = auditLog.Append(control.AuditEvent{
					Action:  "backup.restore.overwrite",
					Target:  opts.Archive,
					Account: ref,
					Actor:   "remilia-cli",
					Result:  control.AuditResultFailure,
					Error:   msg,
					At:      time.Now().UTC(),
				})
			}
		}()
	}
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := restoreAccountState(ctx, cfg, plan, backend); err != nil {
			return err
		}
	}
	if havePluginScope {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := restorePluginScopeState(ctx, cfg, pluginScopeEntries, backend); err != nil {
			return err
		}
	}
	if haveMedia {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := backup.RestoreMediaDir(cfg.Media.Dir, mediaFiles, opts.Overwrite); err != nil {
			return err
		}
		if err := verifyRestoredMedia(cfg.Media.Dir, mediaFiles); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if auditLog != nil {
		now := time.Now().UTC()
		if len(selectedRefs) == 0 {
			if err := auditLog.Append(control.AuditEvent{
				Action: "backup.restore.overwrite",
				Target: opts.Archive,
				Actor:  "remilia-cli",
				Result: control.AuditResultSuccess,
				At:     now,
			}); err != nil {
				return fmt.Errorf("write overwrite audit log: %w", err)
			}
		}
		for _, ref := range selectedRefs {
			if err := auditLog.Append(control.AuditEvent{
				Action:  "backup.restore.overwrite",
				Target:  opts.Archive,
				Account: ref,
				Actor:   "remilia-cli",
				Result:  control.AuditResultSuccess,
				At:      now,
			}); err != nil {
				return fmt.Errorf("write overwrite audit log: %w", err)
			}
		}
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
	fmt.Fprintf(stdout, "post-restore doctor: pass=%d fail=%d skip=%d unknown=%d\n",
		report.Summary.Pass, report.Summary.Fail, report.Summary.Skip, report.Summary.Unknown)
	if report.Failed() {
		for _, check := range report.Checks {
			if check.Status == doctor.StatusFail {
				fmt.Fprintf(stdout, "doctor check failed: %s: %s\n", check.Name, check.Message)
				if check.Hint != "" {
					fmt.Fprintf(stdout, "  hint: %s\n", check.Hint)
				}
			}
		}
		return fmt.Errorf("post-restore doctor check failed: %d check(s) failed", report.Summary.Fail)
	}
	totalRecords := 0
	for _, plan := range plans {
		totalRecords += len(plan.Entries)
	}
	fmt.Fprintf(stdout, "restored archive=%s accounts=%d media=%t plugin_scope=%t records=%d overwrite=%t doctor=pass\n",
		opts.Archive, len(plans), haveMedia, havePluginScope, totalRecords, opts.Overwrite)
	return nil
}

func selectRestoreAccounts(manifest backup.Manifest, cfg *app.Config, accountFilter string) ([]string, error) {
	configured := make(map[string]struct{}, len(cfg.Accounts))
	for _, ac := range cfg.Accounts {
		configured[ac.AccountRef().Key()] = struct{}{}
	}
	if strings.TrimSpace(accountFilter) != "" {
		ref, err := identity.ParseKey(strings.TrimSpace(accountFilter))
		if err != nil {
			return nil, fmt.Errorf("--account: %w", err)
		}
		found := false
		for _, acct := range manifest.Accounts {
			if acct == ref.Key() {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("account %s is not present in archive accounts", ref.Key())
		}
		if _, ok := configured[ref.Key()]; !ok {
			return nil, fmt.Errorf("account %s is not configured in config", ref.Key())
		}
		return []string{ref.Key()}, nil
	}
	out := append([]string(nil), manifest.Accounts...)
	sort.Strings(out)
	for _, key := range out {
		if _, ok := configured[key]; !ok {
			return nil, fmt.Errorf("archive account %s is not configured in config; add it or restore a subset with --account", key)
		}
	}
	return out, nil
}

func buildRestorePlan(archive *backup.Archive, cfg *app.Config, selectedKeys []string, backend string, includeMedia bool) ([]restoreAccountPlan, []backup.MediaFile, bool, error) {
	selected := make(map[string]struct{}, len(selectedKeys))
	plansByKey := make(map[string]*restoreAccountPlan, len(selectedKeys))
	for _, key := range selectedKeys {
		selected[key] = struct{}{}
		plansByKey[key] = &restoreAccountPlan{}
	}
	for _, ac := range cfg.Accounts {
		key := ac.AccountRef().Key()
		if plan := plansByKey[key]; plan != nil {
			plan.Account = ac
		}
	}
	var mediaFiles []backup.MediaFile
	haveMedia := false
	for _, dc := range archive.Components {
		comp := dc.Component
		if comp.Kind == backup.KindMedia {
			if !includeMedia {
				continue
			}
			if haveMedia {
				return nil, nil, false, fmt.Errorf("%w: archive contains more than one media component", backup.ErrCorrupt)
			}
			haveMedia = true
			mediaFiles = append(mediaFiles, dc.MediaFiles...)
			continue
		}
		plan := plansByKey[comp.Account]
		if plan == nil {
			continue
		}
		for _, rec := range dc.StateRecords {
			ns := rec.Namespace
			accountKey := comp.Account
			if !strings.HasPrefix(ns, accountKey+"/") {
				return nil, nil, false, fmt.Errorf("%w: record namespace %q is outside component account scope %q",
					backup.ErrScopeViolation, ns, accountKey)
			}
			if err := validateRestoredStateNamespace(accountKey, ns); err != nil {
				return nil, nil, false, err
			}
			plan.Entries = append(plan.Entries, stateEntryFromBackup(rec))
		}
	}
	// 确保只恢复 archive 中存在组件的账号；空账号计划也会执行空的原子替换（用于清空/验证）。
	keys := make([]string, 0, len(plansByKey))
	for key := range plansByKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	plans := make([]restoreAccountPlan, 0, len(keys))
	for _, key := range keys {
		plan := plansByKey[key]
		if plan.Account.AccountRef().Key() == "" {
			return nil, nil, false, fmt.Errorf("archive account %s has no matching configuration", key)
		}
		plans = append(plans, *plan)
	}
	return plans, mediaFiles, haveMedia, nil
}

func validateRestoredStateNamespace(accountKey, ns string) error {
	logical := strings.TrimPrefix(ns, accountKey+"/")
	switch {
	case strings.HasPrefix(logical, "wasm/"):
		rest := strings.TrimPrefix(logical, "wasm/")
		accountPrefix := accountKey + "/"
		if !strings.HasPrefix(rest, accountPrefix) {
			return fmt.Errorf("%w: wasm namespace %q is not scoped to account %q", backup.ErrScopeViolation, ns, accountKey)
		}
		rest = strings.TrimPrefix(rest, accountPrefix)
		pluginName, _, ok := strings.Cut(rest, "/")
		if !ok || pluginName == "" {
			return fmt.Errorf("%w: wasm namespace %q is missing plugin/guest scope", backup.ErrScopeViolation, ns)
		}
		if err := plugin.ValidatePluginName(pluginName); err != nil {
			return fmt.Errorf("%w: wasm namespace %q: %v", backup.ErrScopeViolation, ns, err)
		}
	case strings.HasPrefix(logical, "plugin/"):
		rest := strings.TrimPrefix(logical, "plugin/")
		pluginName, _, ok := strings.Cut(rest, "/")
		if !ok || pluginName == "" {
			return fmt.Errorf("%w: plugin namespace %q is missing plugin scope", backup.ErrScopeViolation, ns)
		}
		if err := plugin.ValidatePluginName(pluginName); err != nil {
			return fmt.Errorf("%w: plugin namespace %q: %v", backup.ErrScopeViolation, ns, err)
		}
	}
	return nil
}

func stateTargetPath(cfg *app.Config, ac app.AccountConfig, backend string) (string, error) {
	switch backend {
	case "file":
		if strings.TrimSpace(ac.StateDir) == "" {
			return "", errors.New("account state_dir is empty (file backend)")
		}
		return ac.StateDir, nil
	case "sqlite":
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

func snapshotAccountTarget(ctx context.Context, cfg *app.Config, ac app.AccountConfig, backend string) ([]state.Entry, error) {
	if backend == "file" || backend == "sqlite" {
		path, err := stateTargetPath(cfg, ac, backend)
		if err != nil {
			return nil, err
		}
		if backend == "file" {
			if err := filestore.RecoverDir(path); err != nil {
				return nil, err
			}
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	store, closeStore, err := app.BuildState(ctx, cfg, ac)
	if err != nil {
		return nil, err
	}
	prefix := ""
	if backend == "redis" {
		prefix = ac.AccountRef().Key() + "/"
	}
	entries, snapshotErr := state.SnapshotFiltered(ctx, store, prefix)
	closeErr := closeStore()
	if err := errors.Join(snapshotErr, closeErr); err != nil {
		return nil, err
	}
	return entries, nil
}

func restoreAccountState(ctx context.Context, cfg *app.Config, plan restoreAccountPlan, backend string) error {
	accountKey := plan.Account.AccountRef().Key()
	store, closeStore, err := app.BuildState(ctx, cfg, plan.Account)
	if err != nil {
		return fmt.Errorf("open target store for account %s: %w", accountKey, err)
	}
	replacer, ok := store.(state.Replacer)
	if !ok {
		_ = closeStore()
		return fmt.Errorf("%w: target store %T does not support atomic restore", state.ErrUnsupportedOperation, store)
	}
	prefix := ""
	if backend == "redis" {
		prefix = accountKey + "/"
	}
	replaceErr := replacer.ReplaceScope(ctx, prefix, plan.Entries)
	if backend == "memory" {
		// memory 后端是进程内存储，关闭/重开无法重新观察；在同一次调用中校验。
		var (
			actual  []state.Entry
			snapErr error
		)
		if replaceErr == nil {
			actual, snapErr = state.SnapshotFiltered(ctx, store, prefix)
		}
		closeErr := closeStore()
		if err := errors.Join(replaceErr, snapErr, closeErr); err != nil {
			return fmt.Errorf("restore account %s: %w", accountKey, err)
		}
		return verifyRestoredAccountEntries(accountKey, plan.Entries, actual)
	}
	closeErr := closeStore()
	if err := errors.Join(replaceErr, closeErr); err != nil {
		return fmt.Errorf("restore account %s: %w", accountKey, err)
	}
	actual, err := snapshotAccountTarget(ctx, cfg, plan.Account, backend)
	if err != nil {
		return fmt.Errorf("verify restored account %s: %w", accountKey, err)
	}
	return verifyRestoredAccountEntries(accountKey, plan.Entries, actual)
}

func verifyRestoredAccountEntries(accountKey string, expectedEntries, actual []state.Entry) error {
	return verifyRestoredEntries("account "+accountKey, expectedEntries, actual)
}

func verifyRestoredEntries(label string, expectedEntries, actual []state.Entry) error {
	now := time.Now()
	expected := state.LiveEntries(expectedEntries, now)
	actual = state.LiveEntries(actual, now)
	if len(actual) != len(expected) || state.ChecksumEntries(actual) != state.ChecksumEntries(expected) {
		return fmt.Errorf("post-restore verification failed for %s: restored count=%d checksum=%s, archive count=%d checksum=%s",
			label, len(actual), state.ChecksumEntries(actual), len(expected), state.ChecksumEntries(expected))
	}
	expectedExpiry := make(map[string]bool, len(expected))
	for _, entry := range expected {
		expectedExpiry[entry.Namespace+"\x00"+entry.Key] = entry.ExpiresAt != nil
	}
	for _, entry := range actual {
		wantExpiring := expectedExpiry[entry.Namespace+"\x00"+entry.Key]
		if wantExpiring != (entry.ExpiresAt != nil) {
			return fmt.Errorf("post-restore verification failed for %s: TTL semantics mismatch at %s/%s", label, entry.Namespace, entry.Key)
		}
	}
	return nil
}

func verifyRestoredMedia(targetDir string, expected []backup.MediaFile) error {
	actual, err := backup.CollectMediaSources(targetDir)
	if err != nil {
		return fmt.Errorf("verify restored media: %w", err)
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("post-restore media verification failed: files=%d want=%d", len(actual), len(expected))
	}
	want := make(map[string][]byte, len(expected))
	for _, file := range expected {
		want[file.Path] = file.Data
	}
	buf := make([]byte, 64<<10)
	for _, file := range actual {
		data, ok := want[file.Path]
		if !ok || int64(len(data)) != file.Size {
			return fmt.Errorf("post-restore media verification failed at %q", file.Path)
		}
		delete(want, file.Path)
		restored, err := os.Open(filepath.Join(targetDir, filepath.FromSlash(file.Path)))
		if err != nil {
			return fmt.Errorf("post-restore media verification failed at %q: %w", file.Path, err)
		}
		offset := 0
		for {
			n, readErr := restored.Read(buf)
			if n > 0 {
				if offset+n > len(data) || !bytes.Equal(buf[:n], data[offset:offset+n]) {
					_ = restored.Close()
					return fmt.Errorf("post-restore media verification failed at %q", file.Path)
				}
				offset += n
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = restored.Close()
				return fmt.Errorf("post-restore media verification failed at %q: %w", file.Path, readErr)
			}
		}
		if closeErr := restored.Close(); closeErr != nil {
			return fmt.Errorf("post-restore media verification failed at %q: %w", file.Path, closeErr)
		}
		if offset != len(data) {
			return fmt.Errorf("post-restore media verification failed at %q", file.Path)
		}
	}
	if len(want) != 0 {
		return fmt.Errorf("post-restore media verification failed: %d expected file(s) missing", len(want))
	}
	return nil
}
