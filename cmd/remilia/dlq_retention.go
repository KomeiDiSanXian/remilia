package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type handlerDLQMaintenanceOptions struct {
	ConfigPath  string
	Account     string
	File        string
	MaxBytes    int64
	MaxRecords  int
	MaxAge      string
	ArchiveDir  string
	MaxArchives int
	Disabled    bool
	JSON        bool
}

func parseHandlerDLQMaintenanceArgs(name string, args []string, stderr io.Writer, withRetention bool) (handlerDLQMaintenanceOptions, error) {
	opts := handlerDLQMaintenanceOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("dlq handlers "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Account, "account", "", "filter by account tenant/platform/account")
	fs.StringVar(&opts.File, "file", "", "handler.jsonl path override")
	fs.BoolVar(&opts.JSON, "json", false, "print JSON output (one object per file line)")
	if withRetention {
		fs.Int64Var(&opts.MaxBytes, "max-bytes", 0, "override retention max_bytes (0 = keep config/default; negative disables)")
		fs.IntVar(&opts.MaxRecords, "max-records", 0, "override retention max_records (0 = keep config/default; negative disables)")
		fs.StringVar(&opts.MaxAge, "max-age", "", "override retention max_age (<=0 disables)")
		fs.StringVar(&opts.ArchiveDir, "archive-dir", "", "override archive dir for pruned records")
		fs.IntVar(&opts.MaxArchives, "max-archives", 0, "override max retained archive files")
		fs.BoolVar(&opts.Disabled, "disabled", false, "disable all retention limits (repair torn tail only)")
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: remilia dlq handlers %s --config path [--account tenant/platform/account] [--file handler.jsonl] [--json]\n", name)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	return opts, nil
}

func (o handlerDLQMaintenanceOptions) loadTargets(explicitConfig bool) (*Config, []handlerDLQFile, error) {
	cfg, err := loadOptionalDLQConfig(o.ConfigPath, explicitConfig)
	if err != nil {
		return nil, nil, err
	}
	if cfg == nil && o.File == "" {
		return nil, nil, fmt.Errorf("load config: open %s: file does not exist", o.ConfigPath)
	}
	files, err := resolveHandlerDLQFiles(cfg, o.Account, o.File)
	if err != nil {
		return nil, nil, err
	}
	return cfg, files, nil
}

func (o handlerDLQMaintenanceOptions) retentionPolicy(cfg *Config) (dlq.RetentionPolicy, error) {
	var policy dlq.RetentionPolicy
	if cfg != nil {
		p, err := cfg.DLQ.Retention.Policy()
		if err != nil {
			return dlq.RetentionPolicy{}, fmt.Errorf("dlq.retention: %w", err)
		}
		policy = p
	} else {
		policy = dlq.DefaultRetentionPolicy()
	}
	if o.Disabled {
		return dlq.RetentionPolicy{Disabled: true}, nil
	}
	if o.MaxBytes != 0 {
		policy.MaxBytes = o.MaxBytes
	}
	if o.MaxRecords != 0 {
		policy.MaxRecords = o.MaxRecords
	}
	if strings.TrimSpace(o.MaxAge) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(o.MaxAge))
		if err != nil {
			return dlq.RetentionPolicy{}, fmt.Errorf("invalid --max-age %q: %w", o.MaxAge, err)
		}
		if d <= 0 {
			d = -1
		}
		policy.MaxAge = d
	}
	if strings.TrimSpace(o.ArchiveDir) != "" {
		policy.ArchiveDir = strings.TrimSpace(o.ArchiveDir)
	}
	if o.MaxArchives != 0 {
		policy.MaxArchives = o.MaxArchives
	}
	return policy, nil
}

type handlerDLQStatsEntry struct {
	Account string        `json:"account"`
	Path    string        `json:"path"`
	Stats   dlq.FileStats `json:"stats"`
}

type handlerDLQPruneEntry struct {
	Account string        `json:"account"`
	Path    string        `json:"path"`
	Before  dlq.FileStats `json:"before"`
	After   dlq.FileStats `json:"after"`
}

func runHandlerDLQStats(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseHandlerDLQMaintenanceArgs("stats", args, stderr, false)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return dlqExitOK
		}
		fmt.Fprintf(stderr, "dlq handlers stats: %v\n", err)
		return dlqExitUsage
	}
	explicitConfig := configExplicitGuard(args, "config")
	_, files, err := opts.loadTargets(explicitConfig)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers stats: %v\n", err)
		return dlqExitError
	}
	var errs []error
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		stats, statErr := dlq.StatsFile(file.Path)
		if statErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.Path, statErr))
			continue
		}
		if opts.JSON {
			raw, marshalErr := jsonx.Marshal(handlerDLQStatsEntry{Account: file.AccountKey, Path: file.Path, Stats: stats})
			if marshalErr != nil {
				errs = append(errs, marshalErr)
				continue
			}
			fmt.Fprintln(stdout, string(raw))
		} else {
			fmt.Fprintf(stdout, "path=%s account=%s exists=%t bytes=%d records=%d malformed=%d torn_tail=%t\n",
				file.Path, file.AccountKey, stats.Exists, stats.Bytes, stats.Records, stats.Malformed, stats.TornTail)
		}
	}
	if len(errs) > 0 {
		fmt.Fprintf(stderr, "dlq handlers stats: %v\n", errors.Join(errs...))
		return dlqExitError
	}
	return dlqExitOK
}

func runHandlerDLQPrune(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseHandlerDLQMaintenanceArgs("prune", args, stderr, true)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return dlqExitOK
		}
		fmt.Fprintf(stderr, "dlq handlers prune: %v\n", err)
		return dlqExitUsage
	}
	explicitConfig := configExplicitGuard(args, "config")
	cfg, files, err := opts.loadTargets(explicitConfig)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers prune: %v\n", err)
		return dlqExitError
	}
	policy, err := opts.retentionPolicy(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "dlq handlers prune: %v\n", err)
		return dlqExitUsage
	}
	var errs []error
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		before, statErr := dlq.StatsFile(file.Path)
		if statErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.Path, statErr))
			continue
		}
		if !before.Exists {
			continue
		}
		after, pruneErr := dlq.PruneFile(file.Path, policy, nil)
		if pruneErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.Path, pruneErr))
			continue
		}
		if opts.JSON {
			raw, marshalErr := jsonx.Marshal(handlerDLQPruneEntry{Account: file.AccountKey, Path: file.Path, Before: before, After: after})
			if marshalErr != nil {
				errs = append(errs, marshalErr)
				continue
			}
			fmt.Fprintln(stdout, string(raw))
		} else {
			fmt.Fprintf(stdout, "pruned path=%s account=%s records_before=%d records_after=%d bytes_before=%d bytes_after=%d\n",
				file.Path, file.AccountKey, before.Records, after.Records, before.Bytes, after.Bytes)
		}
	}
	if len(errs) > 0 {
		fmt.Fprintf(stderr, "dlq handlers prune: %v\n", errors.Join(errs...))
		return dlqExitError
	}
	return dlqExitOK
}
