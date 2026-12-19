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
	"time"

	"github.com/gofrs/flock"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	dlqExitOK       = 0
	dlqExitError    = 1
	dlqExitUsage    = 2
	dlqExitConflict = 3
)

func runDLQCommand(args []string, stdout, stderr io.Writer) int {
	return runDLQCommandContext(context.Background(), args, stdout, stderr)
}

func runDLQCommandContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		printDLQUsage(stderr)
		return dlqExitUsage
	}
	switch args[0] {
	case "handlers":
		if len(args) < 2 {
			printDLQUsage(stderr)
			return dlqExitUsage
		}
		switch args[1] {
		case "list":
			return runHandlerDLQList(ctx, args[2:], stdout, stderr)
		case "redrive":
			return runHandlerDLQRedrive(ctx, args[2:], stdout, stderr)
		case "stats":
			return runHandlerDLQStats(ctx, args[2:], stdout, stderr)
		case "prune":
			return runHandlerDLQPrune(ctx, args[2:], stdout, stderr)
		case "-h", "--help", "help":
			printHandlerDLQUsage(stdout)
			return dlqExitOK
		default:
			fmt.Fprintf(stderr, "dlq handlers: unknown subcommand %q\n", args[1])
			printHandlerDLQUsage(stderr)
			return dlqExitUsage
		}
	case "-h", "--help", "help":
		printDLQUsage(stdout)
		return dlqExitOK
	default:
		fmt.Fprintf(stderr, "dlq: unknown subcommand %q\n", args[0])
		printDLQUsage(stderr)
		return dlqExitUsage
	}
}

func printDLQUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  remilia dlq handlers list --config path [--account tenant/platform/account] [--file handler.jsonl]")
	fmt.Fprintln(w, "                              [--since time] [--until time] [--kind kind] [--error text] [--limit n] [--json]")
	fmt.Fprintln(w, "  remilia dlq handlers redrive --config path [--account tenant/platform/account] [--file handler.jsonl]")
	fmt.Fprintln(w, "                                 (--id record-id ... | --since time | --until time) [--kind kind] [--error text]")
	fmt.Fprintln(w, "                                 [--dry-run] [--json] [--offline | --lease-protected] [--audit-path path]")
	fmt.Fprintln(w, "  remilia dlq handlers stats --config path [--account tenant/platform/account] [--file handler.jsonl] [--json]")
	fmt.Fprintln(w, "  remilia dlq handlers prune --config path [--account tenant/platform/account] [--file handler.jsonl]")
	fmt.Fprintln(w, "                                 [--max-bytes n] [--max-records n] [--max-age duration] [--archive-dir dir]")
	fmt.Fprintln(w, "                                 [--max-archives n] [--disabled] [--json]")
}

func printHandlerDLQUsage(w io.Writer) {
	printDLQUsage(w)
}

type dlqListOptions struct {
	ConfigPath    string
	Account       string
	File          string
	SinceRaw      string
	UntilRaw      string
	Kind          string
	ErrorContains string
	Limit         int
	JSON          bool
}

func parseHandlerDLQListArgs(args []string, stderr io.Writer) (dlqListOptions, error) {
	opts := dlqListOptions{ConfigPath: "config.v2.yaml", Limit: 100}
	fs := flag.NewFlagSet("dlq handlers list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Account, "account", "", "filter by account tenant/platform/account")
	fs.StringVar(&opts.File, "file", "", "handler.jsonl path override (default: account DLQ path from config)")
	fs.StringVar(&opts.SinceRaw, "since", "", "inclusive lower time bound (RFC3339, YYYY-MM-DD or Unix seconds)")
	fs.StringVar(&opts.UntilRaw, "until", "", "inclusive upper time bound (RFC3339, YYYY-MM-DD or Unix seconds)")
	fs.StringVar(&opts.Kind, "kind", "", "filter by event kind")
	fs.StringVar(&opts.ErrorContains, "error", "", "filter by error substring (case-insensitive)")
	fs.IntVar(&opts.Limit, "limit", 100, "max records to print (0 = unlimited)")
	fs.BoolVar(&opts.JSON, "json", false, "print one redacted record JSON per line")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia dlq handlers list --config path [--account tenant/platform/account] [--file handler.jsonl] [--since time] [--until time] [--kind kind] [--error text] [--limit n] [--json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.Limit < 0 {
		return opts, errors.New("--limit must be >= 0")
	}
	return opts, nil
}

type handlerDLQFile struct {
	AccountKey string
	Account    app.AccountConfig
	Path       string
	DLQDir     string
}

func loadOptionalDLQConfig(path string, explicit bool) (*app.Config, error) {
	if !explicit {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	return app.LoadConfig(path)
}

func resolveHandlerDLQFiles(cfg *app.Config, accountFilter, fileOverride string) ([]handlerDLQFile, error) {
	accountFilter = strings.TrimSpace(accountFilter)
	if strings.TrimSpace(fileOverride) != "" {
		path := filepath.Clean(fileOverride)
		out := []handlerDLQFile{{Path: path, DLQDir: filepath.Dir(path)}}
		if cfg != nil {
			if accountFilter != "" {
				accounts, err := selectConfigAccounts(cfg, accountFilter)
				if err != nil {
					return nil, err
				}
				ac := accounts[0]
				out[0].Account = ac
				out[0].AccountKey = ac.AccountRef().Key()
			} else {
				for _, ac := range cfg.Accounts {
					if filepath.Clean(cfg.AccountDLQFilePath(ac)) == path {
						out[0].Account = ac
						out[0].AccountKey = ac.AccountRef().Key()
						break
					}
				}
			}
		}
		return out, nil
	}
	if cfg == nil {
		return nil, errors.New("config is required to locate handler DLQ files (or pass --file)")
	}
	if accountFilter != "" {
		accounts, err := selectConfigAccounts(cfg, accountFilter)
		if err != nil {
			return nil, err
		}
		ac := accounts[0]
		path := cfg.AccountDLQFilePath(ac)
		return []handlerDLQFile{{AccountKey: ac.AccountRef().Key(), Account: ac, Path: path, DLQDir: filepath.Dir(path)}}, nil
	}
	accounts := append([]app.AccountConfig(nil), cfg.Accounts...)
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].AccountRef().Key() < accounts[j].AccountRef().Key()
	})
	out := make([]handlerDLQFile, 0, len(accounts))
	for _, ac := range accounts {
		path := cfg.AccountDLQFilePath(ac)
		out = append(out, handlerDLQFile{
			AccountKey: ac.AccountRef().Key(),
			Account:    ac,
			Path:       path,
			DLQDir:     filepath.Dir(path),
		})
	}
	return out, nil
}

func parseDLQTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q (want RFC3339, YYYY-MM-DD or Unix seconds)", raw)
}

func runHandlerDLQList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseHandlerDLQListArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return dlqExitOK
		}
		fmt.Fprintf(stderr, "dlq handlers list: %v\n", err)
		return dlqExitUsage
	}
	since, err := parseDLQTime(opts.SinceRaw)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers list: --since: %v\n", err)
		return dlqExitUsage
	}
	until, err := parseDLQTime(opts.UntilRaw)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers list: --until: %v\n", err)
		return dlqExitUsage
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		fmt.Fprintln(stderr, "dlq handlers list: --since must not be after --until")
		return dlqExitUsage
	}
	explicitConfig := configExplicitGuard(args, "config")
	cfg, err := loadOptionalDLQConfig(opts.ConfigPath, explicitConfig)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers list: load config: %v\n", err)
		return dlqExitError
	}
	if cfg == nil && opts.File == "" {
		// 没配置且没有显式 --file 时无法定位账号文件。
		fmt.Fprintf(stderr, "dlq handlers list: load config: open %s: file does not exist\n", opts.ConfigPath)
		return dlqExitError
	}
	files, err := resolveHandlerDLQFiles(cfg, opts.Account, opts.File)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers list: %v\n", err)
		return dlqExitError
	}
	filter := dlq.Filter{Account: opts.Account, Since: since, Until: until, Kind: opts.Kind, ErrorContains: opts.ErrorContains}
	var secrets []string
	if cfg != nil {
		secrets = cfg.SecretValues()
	}
	emitted := 0
	stopErr := &dlqListStop{}
	header := false
	printRecord := func(rec dlq.Record, fileAccount string) error {
		if opts.Limit > 0 && emitted >= opts.Limit {
			return stopErr
		}
		rec = dlq.RedactRecord(rec, secrets...)
		if opts.JSON {
			raw, err := jsonx.Marshal(rec)
			if err != nil {
				return err
			}
			fmt.Fprintln(stdout, string(raw))
		} else {
			if !header {
				fmt.Fprintln(stdout, "ID\tTIME\tACCOUNT\tKIND\tHANDLER\tERROR")
				header = true
			}
			account := rec.Event.Tenant + "/" + rec.Event.Platform + "/" + rec.Event.Account
			if rec.Event.Tenant == "" && rec.Event.Platform == "" && rec.Event.Account == "" {
				account = fileAccount
			}
			clean := func(s string) string {
				s = strings.ReplaceAll(s, "\t", " ")
				s = strings.ReplaceAll(s, "\r", " ")
				s = strings.ReplaceAll(s, "\n", " ")
				return s
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\n",
				rec.ID, rec.Time.UTC().Format(time.RFC3339Nano), clean(account),
				clean(string(rec.Event.Kind)), clean(rec.Handler), clean(rec.Error))
		}
		emitted++
		return nil
	}
	var errs []error
	for _, file := range files {
		if opts.Limit > 0 && emitted >= opts.Limit {
			break
		}
		if _, statErr := os.Stat(file.Path); errors.Is(statErr, os.ErrNotExist) {
			if opts.File != "" {
				errs = append(errs, fmt.Errorf("%s: %w", file.Path, statErr))
			}
			continue
		} else if statErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.Path, statErr))
			continue
		}
		_, scanErr := dlq.ScanFile(ctx, file.Path, dlq.ScanOptions{
			OnTornTail: func(line int, offset int64) {
				fmt.Fprintf(stderr, "dlq handlers list: warning: %s line %d offset %d is a torn tail (ignored)\n", file.Path, line, offset)
			},
			OnRecord: func(rec dlq.Record) error {
				if !filter.Matches(rec) {
					return nil
				}
				// 显式 --file 且配置匹配时无需额外过滤。
				return printRecord(rec, file.AccountKey)
			},
		})
		if errors.Is(scanErr, stopErr) {
			break
		}
		if scanErr != nil {
			if errors.Is(scanErr, context.Canceled) {
				errs = append(errs, scanErr)
			} else {
				errs = append(errs, fmt.Errorf("%s: %w", file.Path, scanErr))
			}
		}
	}
	if len(errs) > 0 {
		fmt.Fprintf(stderr, "dlq handlers list: %v\n", errors.Join(errs...))
		return dlqExitError
	}
	return dlqExitOK
}

type dlqListStop struct{}

func (*dlqListStop) Error() string { return "dlq list limit reached" }

type dlqRedriveOptions struct {
	ConfigPath     string
	Account        string
	File           string
	IDs            []string
	SinceRaw       string
	UntilRaw       string
	Kind           string
	ErrorContains  string
	DryRun         bool
	JSON           bool
	Offline        bool
	LeaseProtected bool
	AuditPath      string
	guardHooks     ownershipGuardHooks
	openSpool      func(ctx context.Context, cfg *app.Config, ac app.AccountConfig) (spool.Spool, func() error, error)
}

func parseHandlerDLQRedriveArgs(args []string, stderr io.Writer) (dlqRedriveOptions, error) {
	opts := dlqRedriveOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("dlq handlers redrive", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Account, "account", "", "owning account tenant/platform/account")
	fs.StringVar(&opts.File, "file", "", "handler.jsonl path override")
	fs.Var(repeatedStringFlag{values: &opts.IDs}, "id", "record ID to redrive (repeatable)")
	fs.StringVar(&opts.SinceRaw, "since", "", "select records at/after time (RFC3339, YYYY-MM-DD or Unix seconds)")
	fs.StringVar(&opts.UntilRaw, "until", "", "select records at/before time (RFC3339, YYYY-MM-DD or Unix seconds)")
	fs.StringVar(&opts.Kind, "kind", "", "filter by event kind")
	fs.StringVar(&opts.ErrorContains, "error", "", "filter by error substring (case-insensitive)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "report planned redrive without writing spool, markers or audit")
	fs.BoolVar(&opts.JSON, "json", false, "print one JSON result per line")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms owner is stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account lease during redrive (fails if actively owned)")
	fs.StringVar(&opts.AuditPath, "audit-path", "", "audit log path override (default admin.audit_path or data/admin-audit.jsonl)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia dlq handlers redrive --config path [--account tenant/platform/account] [--file handler.jsonl] (--id record-id ... | --since time | --until time) [--kind kind] [--error text] [--dry-run] [--json] [--offline | --lease-protected] [--audit-path path]")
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
	if len(opts.IDs) == 0 && strings.TrimSpace(opts.SinceRaw) == "" && strings.TrimSpace(opts.UntilRaw) == "" {
		return opts, errors.New("select records with --id or a --since/--until time window")
	}
	return opts, nil
}

type dlqRedriveResult struct {
	RecordID        string `json:"record_id"`
	Account         string `json:"account"`
	Receipt         string `json:"receipt"`
	Status          string `json:"status"`
	DryRun          bool   `json:"dry_run,omitempty"`
	SpoolSeq        uint64 `json:"spool_seq,omitempty"`
	SpoolPos        string `json:"spool_pos,omitempty"`
	SupersededCount int    `json:"superseded_count,omitempty"`
	Error           string `json:"error,omitempty"`
}

type dlqRedriveSelection struct {
	RecordID   string
	AccountKey string
	FilePath   string
	DLQDir     string
	Time       time.Time
}

func runHandlerDLQRedrive(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseHandlerDLQRedriveArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return dlqExitOK
		}
		fmt.Fprintf(stderr, "dlq handlers redrive: %v\n", err)
		return dlqExitUsage
	}
	since, err := parseDLQTime(opts.SinceRaw)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers redrive: --since: %v\n", err)
		return dlqExitUsage
	}
	until, err := parseDLQTime(opts.UntilRaw)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers redrive: --until: %v\n", err)
		return dlqExitUsage
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		fmt.Fprintln(stderr, "dlq handlers redrive: --since must not be after --until")
		return dlqExitUsage
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers redrive: load config: %v\n", err)
		return dlqExitError
	}
	results, err := executeHandlerDLQRedrive(ctx, cfg, opts, since, until)
	for _, res := range results {
		if opts.JSON {
			raw, marshalErr := jsonx.Marshal(res)
			if marshalErr != nil {
				continue
			}
			fmt.Fprintln(stdout, string(raw))
		} else {
			fmt.Fprintf(stdout, "redrive: id=%s account=%s receipt=%s status=%s dry_run=%t superseded=%d",
				res.RecordID, res.Account, res.Receipt, res.Status, res.DryRun, res.SupersededCount)
			if res.SpoolSeq != 0 {
				fmt.Fprintf(stdout, " seq=%d", res.SpoolSeq)
			}
			if res.SpoolPos != "" {
				fmt.Fprintf(stdout, " pos=%s", res.SpoolPos)
			}
			fmt.Fprintln(stdout)
		}
	}
	if err != nil {
		printRedactedError(stderr, "dlq handlers redrive", err, cfg)
		if isDLQConflictError(err) {
			return dlqExitConflict
		}
		return dlqExitError
	}
	return dlqExitOK
}

func isDLQConflictError(err error) bool {
	return errors.Is(err, dlq.ErrAlreadyRedriven) || errors.Is(err, lease.ErrHeld)
}

func executeHandlerDLQRedrive(ctx context.Context, cfg *app.Config, opts dlqRedriveOptions, since, until time.Time) (results []dlqRedriveResult, retErr error) {
	if cfg == nil {
		return nil, errors.New("config is nil")
	}
	files, err := resolveHandlerDLQFiles(cfg, opts.Account, opts.File)
	if err != nil {
		return nil, err
	}
	accountByKey := make(map[string]app.AccountConfig, len(cfg.Accounts))
	var accounts []app.AccountConfig
	for _, ac := range cfg.Accounts {
		accountByKey[ac.AccountRef().Key()] = ac
		accounts = append(accounts, ac)
	}
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].AccountRef().Key() < accounts[j].AccountRef().Key()
	})
	filter := dlq.Filter{Since: since, Until: until, Kind: opts.Kind, ErrorContains: opts.ErrorContains, IDs: opts.IDs}
	selected := make([]dlqRedriveSelection, 0)
	seenSelection := make(map[string]struct{})
	for _, file := range files {
		if _, statErr := os.Stat(file.Path); errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return nil, fmt.Errorf("%s: %w", file.Path, statErr)
		}
		_, scanErr := dlq.ScanFile(ctx, file.Path, dlq.ScanOptions{
			OnRecord: func(rec dlq.Record) error {
				if !filter.Matches(rec) {
					return nil
				}
				accountKey := file.AccountKey
				eventKey := rec.Event.Tenant + "/" + rec.Event.Platform + "/" + rec.Event.Account
				hasEventAccount := rec.Event.Tenant != "" || rec.Event.Platform != "" || rec.Event.Account != ""
				if accountKey != "" && hasEventAccount && eventKey != accountKey {
					return fmt.Errorf("%w: record %s account %s does not match file account %s", dlq.ErrMalformed, rec.ID, eventKey, accountKey)
				}
				if accountKey == "" {
					if !hasEventAccount {
						return fmt.Errorf("%w: record %s has no account (pass --account)", dlq.ErrMalformed, rec.ID)
					}
					if _, parseErr := identity.ParseKey(eventKey); parseErr != nil {
						return fmt.Errorf("%w: record %s account %q is invalid: %v", dlq.ErrMalformed, rec.ID, eventKey, parseErr)
					}
					accountKey = eventKey
				}
				if _, ok := accountByKey[accountKey]; !ok {
					return fmt.Errorf("account %s from record %s is not configured", accountKey, rec.ID)
				}
				key := file.DLQDir + "\x00" + rec.ID
				if _, dup := seenSelection[key]; dup {
					return nil
				}
				seenSelection[key] = struct{}{}
				selected = append(selected, dlqRedriveSelection{
					RecordID:   rec.ID,
					AccountKey: accountKey,
					FilePath:   file.Path,
					DLQDir:     file.DLQDir,
					Time:       rec.Time,
				})
				return nil
			},
		})
		if scanErr != nil {
			return nil, fmt.Errorf("%s: %w", file.Path, scanErr)
		}
	}
	if len(selected) == 0 {
		return nil, dlq.ErrRecordIDMissing
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].AccountKey != selected[j].AccountKey {
			return selected[i].AccountKey < selected[j].AccountKey
		}
		if !selected[i].Time.Equal(selected[j].Time) {
			return selected[i].Time.Before(selected[j].Time)
		}
		return selected[i].RecordID < selected[j].RecordID
	})
	selectedRefsMap := make(map[string]identity.AccountRef)
	for _, sel := range selected {
		selectedRefsMap[sel.AccountKey] = accountByKey[sel.AccountKey].AccountRef()
	}
	refs := make([]identity.AccountRef, 0, len(selectedRefsMap))
	for key := range selectedRefsMap {
		refs = append(refs, selectedRefsMap[key])
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Key() < refs[j].Key() })
	guard, guardErr := acquireOwnershipGuardWith(ctx, cfg, refs, opts.Offline, opts.LeaseProtected, opts.guardHooks)
	if guardErr != nil {
		return nil, guardErr
	}
	ctx = guard.Context()
	defer func() {
		retErr = errors.Join(retErr, guard.Close())
	}()

	byAccount := make(map[string][]dlqRedriveSelection)
	for _, sel := range selected {
		byAccount[sel.AccountKey] = append(byAccount[sel.AccountKey], sel)
	}
	accountKeys := make([]string, 0, len(byAccount))
	for key := range byAccount {
		accountKeys = append(accountKeys, key)
	}
	sort.Strings(accountKeys)

	results = make([]dlqRedriveResult, 0, len(selected))
	var errs []error
	var auditEvents []control.AuditEvent
	for _, accountKey := range accountKeys {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		ac := accountByKey[accountKey]
		accountSelections := byAccount[accountKey]
		var (
			lock       *flock.Flock
			sp         spool.Spool
			closeSpool func() error
		)
		if !opts.DryRun {
			dlqDir := accountSelections[0].DLQDir
			lock = flock.New(dlq.RedriveLockPath(dlqDir))
			locked, lockErr := lock.TryLockContext(ctx, 10*time.Millisecond)
			if lockErr != nil || !locked {
				_ = lock.Close()
				lock = nil
				if lockErr == nil {
					lockErr = errors.New("dlq: redrive lock is held by another process")
				}
				errs = append(errs, fmt.Errorf("account %s: %w", accountKey, lockErr))
				for _, sel := range accountSelections {
					results = append(results, dlqRedriveResult{
						RecordID: sel.RecordID, Account: accountKey, Receipt: string(transport.RedriveReceipt(sel.RecordID)),
						Status: "failed", Error: lockErr.Error(),
					})
				}
				continue
			}
			openSpool := opts.openSpool
			if openSpool == nil {
				openSpool = func(ctx context.Context, cfg *app.Config, ac app.AccountConfig) (spool.Spool, func() error, error) {
					return app.BuildSpool(ctx, cfg, ac)
				}
			}
			opened, closeFn, openErr := openSpool(ctx, cfg, ac)
			if openErr != nil {
				_ = lock.Unlock()
				_ = lock.Close()
				lock = nil
				errs = append(errs, fmt.Errorf("account %s: open spool: %w", accountKey, openErr))
				for _, sel := range accountSelections {
					results = append(results, dlqRedriveResult{
						RecordID: sel.RecordID, Account: accountKey, Receipt: string(transport.RedriveReceipt(sel.RecordID)),
						Status: "failed", Error: openErr.Error(),
					})
				}
				continue
			}
			sp = opened
			closeSpool = closeFn
		}

		idSet := make(map[string]dlqRedriveSelection, len(accountSelections))
		for _, sel := range accountSelections {
			idSet[sel.RecordID] = sel
		}
		processed := make(map[string]struct{}, len(idSet))
		filesByPath := make(map[string][]dlqRedriveSelection)
		for _, sel := range accountSelections {
			filesByPath[sel.FilePath] = append(filesByPath[sel.FilePath], sel)
		}
		filePaths := make([]string, 0, len(filesByPath))
		for path := range filesByPath {
			filePaths = append(filePaths, path)
		}
		sort.Strings(filePaths)
		for _, path := range filePaths {
			if ctx.Err() != nil {
				break
			}
			_, scanErr := dlq.ScanFile(ctx, path, dlq.ScanOptions{
				OnRecord: func(rec dlq.Record) error {
					sel, ok := idSet[rec.ID]
					if !ok {
						return nil
					}
					if _, done := processed[rec.ID]; done {
						return nil
					}
					processed[rec.ID] = struct{}{}
					res, events, procErr := redriveOneHandlerRecord(ctx, cfg, ac, sel, rec, sp, opts)
					results = append(results, res)
					auditEvents = append(auditEvents, events...)
					if procErr != nil {
						errs = append(errs, fmt.Errorf("record %s account %s: %w", rec.ID, accountKey, procErr))
					}
					return nil
				},
			})
			if scanErr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", path, scanErr))
			}
		}
		for _, sel := range accountSelections {
			if _, ok := processed[sel.RecordID]; ok {
				continue
			}
			err := fmt.Errorf("%w: %s", dlq.ErrRecordIDMissing, sel.RecordID)
			errs = append(errs, err)
			results = append(results, dlqRedriveResult{
				RecordID: sel.RecordID, Account: accountKey, Receipt: string(transport.RedriveReceipt(sel.RecordID)),
				Status: "failed", Error: redactWithConfig(cfg, err.Error()),
			})
		}
		if closeSpool != nil {
			if closeErr := closeSpool(); closeErr != nil {
				errs = append(errs, fmt.Errorf("account %s close spool: %w", accountKey, closeErr))
			}
		}
		if lock != nil {
			_ = lock.Unlock()
			_ = lock.Close()
		}
	}
	if !opts.DryRun && len(auditEvents) > 0 {
		if auditErr := appendCLIAudit(cfg, opts.AuditPath, auditEvents...); auditErr != nil {
			errs = append(errs, fmt.Errorf("write audit log: %w", auditErr))
		}
	}
	if len(errs) > 0 {
		retErr = errors.Join(errs...)
	}
	return results, retErr
}

func redriveOneHandlerRecord(ctx context.Context, cfg *app.Config, ac app.AccountConfig, sel dlqRedriveSelection, rec dlq.Record, sp spool.Spool, opts dlqRedriveOptions) (dlqRedriveResult, []control.AuditEvent, error) {
	ref := ac.AccountRef()
	accountKey := ref.Key()
	receipt := transport.RedriveReceipt(rec.ID)
	result := dlqRedriveResult{
		RecordID: rec.ID,
		Account:  accountKey,
		Receipt:  string(receipt),
		DryRun:   opts.DryRun,
	}
	markerPath := dlq.RedriveMarkerPath(sel.DLQDir, rec.ID)
	existing, exists, markerErr := dlq.ReadRedriveMarker(markerPath)
	if markerErr != nil {
		result.Status = "failed"
		err := fmt.Errorf("read redrive marker: %w", markerErr)
		result.Error = redactWithConfig(cfg, err.Error())
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultFailure, Error: result.Error,
		}}, err
	}
	if exists && existing.Status == dlq.RedriveStatusDone {
		result.Status = "already-redriven"
		err := fmt.Errorf("%w: %s", dlq.ErrAlreadyRedriven, rec.ID)
		result.Error = redactWithConfig(cfg, err.Error())
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultConflict, Error: result.Error,
		}}, err
	}
	delivery, err := transport.NewRedriveDelivery(rec.Event, rec.ID)
	if err != nil {
		result.Status = "failed"
		result.Error = redactWithConfig(cfg, err.Error())
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultFailure, Error: result.Error,
		}}, err
	}
	if opts.DryRun {
		result.Status = "planned"
		return result, nil, nil
	}
	existingPending := exists && existing.Status == dlq.RedriveStatusPending
	marker := dlq.RedriveMarker{
		Schema: 1, RecordID: rec.ID, Account: accountKey, Receipt: string(receipt),
		Status: dlq.RedriveStatusPending, RedrivenAt: time.Now().UTC(),
	}
	if err := dlq.WriteRedriveMarkerAtomic(markerPath, marker); err != nil {
		result.Status = "failed"
		result.Error = redactWithConfig(cfg, err.Error())
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultFailure, Error: result.Error,
		}}, err
	}
	fail := func(cause error) (dlqRedriveResult, []control.AuditEvent, error) {
		if !existingPending {
			_ = dlq.RemoveRedriveMarker(markerPath)
		}
		result.Status = "failed"
		result.Error = redactWithConfig(cfg, cause.Error())
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultFailure, Error: result.Error,
		}}, cause
	}
	superseded, err := pendingReceiptsFor(ctx, sp, rec.Event.DedupKey)
	if err != nil {
		return fail(fmt.Errorf("inspect pending original receipts: %w", err))
	}
	stored, err := sp.Append(ctx, delivery)
	if err != nil {
		return fail(fmt.Errorf("append spool delivery: %w", err))
	}
	for _, oldReceipt := range superseded {
		if err := sp.Commit(ctx, oldReceipt); err != nil {
			return fail(fmt.Errorf("commit superseded pending receipt %s: %w", oldReceipt, err))
		}
	}
	marker.Status = dlq.RedriveStatusDone
	marker.SpoolSeq = stored.Seq
	marker.SpoolPos = string(stored.Pos)
	marker.SupersededCount = len(superseded)
	marker.RedrivenAt = time.Now().UTC()
	if err := dlq.WriteRedriveMarkerAtomic(markerPath, marker); err != nil {
		return result, []control.AuditEvent{{
			Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
			Result: control.AuditResultFailure, Error: redactWithConfig(cfg, err.Error()),
		}}, err
	}
	result.Status = "redriven"
	result.SpoolSeq = stored.Seq
	result.SpoolPos = string(stored.Pos)
	result.SupersededCount = len(superseded)
	return result, []control.AuditEvent{{
		Action: "dlq.handler.redrive", Target: rec.ID, Account: ref, Actor: "remilia-cli",
		Result: control.AuditResultSuccess,
	}}, nil
}

func pendingReceiptsFor(ctx context.Context, sp spool.Spool, dedupKey string) ([]transport.Receipt, error) {
	if dedupKey == "" || sp == nil {
		return nil, nil
	}
	ch, err := sp.Replay(ctx)
	if err != nil {
		return nil, err
	}
	var out []transport.Receipt
	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case d, ok := <-ch:
			if !ok {
				return out, nil
			}
			if string(d.Receipt) == dedupKey {
				out = append(out, d.Receipt)
			}
		}
	}
}
