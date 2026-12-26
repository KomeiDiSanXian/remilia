package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

type backupVerifyOptions struct {
	ConfigPath string
	Archive    string
	JSON       bool
}

func parseBackupVerifyArgs(args []string, stderr io.Writer) (backupVerifyOptions, error) {
	opts := backupVerifyOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("backup verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path (needed for encrypted archives or strict plaintext policy)")
	fs.StringVar(&opts.Archive, "archive", "", "archive path")
	fs.BoolVar(&opts.JSON, "json", false, "print machine-readable JSON report")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia backup verify --archive <archive> [--config path] [--json]")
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
	return opts, nil
}

func runBackupVerify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseBackupVerifyArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "backup verify: %v\n", err)
		return 2
	}
	_ = ctx
	manifest, inspectErr := backup.InspectFile(opts.Archive)
	if inspectErr != nil {
		printRedactedError(stderr, "backup verify", inspectErr, nil)
		return 1
	}
	// #766：framework 版本较新的归档必须升级二进制后再校验/恢复。
	if err := backup.CheckToolCompatibility(manifest, resolvedFrameworkVersion()); err != nil {
		printRedactedError(stderr, "backup verify", err, nil)
		return 1
	}
	needKey := archiveHasEncryptedComponents(manifest)
	// 只有显式传入或默认配置存在/加密归档需要时才加载配置，纯明文归档可离线校验。
	configPath := strings.TrimSpace(opts.ConfigPath)
	var cfg *app.Config
	loadConfig := needKey || configExplicitGuard(args, "config")
	if !loadConfig && configPath != "" {
		if _, statErr := os.Stat(configPath); statErr == nil {
			loadConfig = true
		}
	}
	if loadConfig {
		loaded, err := app.LoadConfig(configPath)
		if err != nil {
			if needKey {
				wrapped := fmt.Errorf("%w: archive contains encrypted components; provide --config with matching secrets.encryption keys (load config: %v)", envelope.ErrNoKey, err)
				printRedactedError(stderr, "backup verify", wrapped, nil)
				return 1
			}
			// 明文归档遇到损坏配置时应报错而不是静默忽略显式配置。
			fmt.Fprintf(stderr, "backup verify: load config: %v\n", err)
			return 1
		}
		cfg = loaded
	}
	var ring *envelope.Keyring
	if cfg != nil && cfg.EncryptionEnabled() {
		ring, err = cfg.EncryptionKeyring()
		if err != nil {
			printRedactedError(stderr, "backup verify", err, cfg)
			return 1
		}
	}
	if needKey && ring == nil {
		err := fmt.Errorf("%w: archive contains encrypted components but secrets.encryption is not enabled in config", envelope.ErrNoKey)
		printRedactedError(stderr, "backup verify", err, cfg)
		return 1
	}
	rejectPlaintext := cfg != nil && cfg.EncryptionEnabled() && cfg.EncryptsBackups() && !cfg.Secrets.Encryption.AllowsLegacyPlaintext()
	if rejectPlaintext && !manifest.Encryption.Enabled && !archiveHasEncryptedComponents(manifest) {
		err := fmt.Errorf("%w: archive is not encrypted; enable encryption or set allow_legacy_plaintext: true in config", envelope.ErrPlaintext)
		printRedactedError(stderr, "backup verify", err, cfg)
		return 1
	}
	report, err := backup.VerifyFile(opts.Archive, backup.VerifyOptions{
		Keyring:                 ring,
		RejectPlaintext:         rejectPlaintext,
		CurrentFrameworkVersion: resolvedFrameworkVersion(),
	})
	if err != nil {
		printRedactedError(stderr, "backup verify", err, cfg)
		return 1
	}
	if opts.JSON {
		raw, err := jsonx.MarshalIndent(report)
		if err != nil {
			printRedactedError(stderr, "backup verify", err, cfg)
			return 1
		}
		fmt.Fprintln(stdout, string(raw))
		return 0
	}
	totalRecords := 0
	for _, comp := range report.Components {
		totalRecords += comp.Records
		fmt.Fprintf(stdout, "verified component=%s id=%s kind=%s account=%s records=%d size=%d encrypted=%t\n",
			comp.Component.Name, comp.Component.ID, comp.Component.Kind, componentAccountLabel(comp.Component.Account), comp.Records, comp.Component.Size, comp.Encrypted)
	}
	fmt.Fprintf(stdout, "verified archive=%s schema=%d backend=%s accounts=%d components=%d records=%d encrypted=%t\n",
		opts.Archive, report.Manifest.SchemaVersion, report.Manifest.Source.Backend, len(report.Manifest.Accounts), len(report.Components), totalRecords, report.Encrypted)
	return 0
}

func archiveHasEncryptedComponents(manifest backup.Manifest) bool {
	for _, comp := range manifest.Components {
		if comp.Encryption != nil {
			return true
		}
	}
	return false
}

func configExplicitGuard(args []string, name string) bool {
	for _, arg := range args {
		if arg == "--"+name || arg == "-"+name || strings.HasPrefix(arg, "--"+name+"=") || strings.HasPrefix(arg, "-"+name+"=") {
			return true
		}
	}
	return false
}

func componentAccountLabel(account string) string {
	if account == "" {
		return "node"
	}
	return account
}
