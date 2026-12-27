package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
)

// newPluginManager 根据已校验的 v2 配置构造包管理器。
func newPluginManager(cfg *Config, configPath string) (*pkgmgr.Manager, error) {
	if cfg == nil {
		return nil, errors.New("plugin manager: config is nil")
	}
	return pkgmgr.New(pkgmgr.Options{
		Config:     cfg.PluginRegistry,
		Trust:      cfg.PluginTrust,
		ConfigPath: configPath,
		ValidateConfig: func(raw []byte) error {
			next, err := ParseConfig(raw)
			if err != nil {
				return err
			}
			if err := next.PluginTrust.Validate(); err != nil {
				return err
			}
			return next.PluginRegistry.Validate()
		},
	})
}

// pluginPackagesRelevant 报告配置是否启用了包管理器/外部插件，避免未使用该
// 功能的节点在 --check/doctor 中创建默认 state_dir 或扫描无关目录。
func pluginPackagesRelevant(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.ExternalPlugins) > 0 {
		return true
	}
	r := cfg.PluginRegistry
	return len(r.Sources) > 0 || strings.TrimSpace(r.InstallDir) != "" || strings.TrimSpace(r.StateDir) != "" ||
		strings.TrimSpace(r.Channel) != "" || strings.TrimSpace(r.Timeout) != "" || r.AllowPrerelease ||
		r.AllowDowngrade || r.Retries != 0 || r.MaxIndexBytes != 0 || r.MaxArtifactBytes != 0 ||
		r.MaxExtractBytes != 0 || r.MaxExtractFiles != 0
}

// inspectPluginPackages 为 doctor 生成只读安装健康投影（不执行 guest 代码）。
func inspectPluginPackages(cfg *Config, configPath string) []doctor.PluginPackage {
	if !pluginPackagesRelevant(cfg) {
		return nil
	}
	mgr, err := newPluginManager(cfg, configPath)
	if err != nil {
		return []doctor.PluginPackage{{Name: "(plugin-manager)", Status: "fail", Message: err.Error()}}
	}
	defer mgr.Close()
	inspection := mgr.Inspect(context.Background())
	out := make([]doctor.PluginPackage, 0, len(inspection.Plugins)+2)
	for _, entry := range inspection.Plugins {
		out = append(out, doctor.PluginPackage{
			Name: entry.Name, Version: entry.Version, Source: entry.Source, Path: entry.Path,
			Managed: entry.Managed, Status: entry.Status, Message: entry.Message,
		})
	}
	if inspection.PendingTransaction {
		out = append(out, doctor.PluginPackage{
			Name: "(transaction)", Status: "fail",
			Message: fmt.Sprintf("pending plugin transaction operation=%s plugin=%s; run remilia plugin recover",
				inspection.PendingOperation, inspection.PendingPlugin),
		})
	}
	if inspection.StateError != "" {
		out = append(out, doctor.PluginPackage{Name: "(plugin-state)", Status: "fail", Message: inspection.StateError})
	}
	return out
}

// checkPluginPackagesBeforeLoad 在启动/--check 加载外部插件前恢复挂起事务并检查
// 安装健康；若恢复回滚了配置则返回 reload=true 让调用方重新加载配置。
func checkPluginPackagesBeforeLoad(ctx context.Context, cfg *Config, configPath string) (recovery pkgmgr.RecoveryResult, reload bool, err error) {
	if cfg == nil || (len(cfg.ExternalPlugins) == 0 && !pluginPackagesRelevant(cfg)) {
		return pkgmgr.RecoveryResult{}, false, nil
	}
	mgr, err := newPluginManager(cfg, configPath)
	if err != nil {
		return pkgmgr.RecoveryResult{}, false, err
	}
	recovery, recErr := mgr.Recover(ctx)
	if recErr != nil {
		mgr.Close()
		return recovery, false, fmt.Errorf("plugin transaction recovery: %w", recErr)
	}
	if recovery.Recovered && recovery.Action == "rolled-back" {
		mgr.Close()
		return recovery, true, nil
	}
	inspection := mgr.Inspect(ctx)
	mgr.Close()
	if !inspection.OK() {
		return recovery, false, fmt.Errorf("plugin installation check failed: %s (run remilia plugin verify)",
			strings.Join(inspection.Errors(), "; "))
	}
	return recovery, false, nil
}

type pluginCommonOptions struct {
	ConfigPath string
	JSON       bool
	SBOM       bool
}

func addPluginCommonFlags(fs *flag.FlagSet, opts *pluginCommonOptions) {
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.BoolVar(&opts.JSON, "json", false, "print a single JSON report")
	fs.BoolVar(&opts.SBOM, "sbom", false, "print deterministic SBOM JSON (verify/list/install)")
}

type pluginLoad struct {
	cfg     *Config
	secrets []string
	path    string
}

func loadPluginConfig(path string) (*pluginLoad, error) {
	raw, _ := os.ReadFile(path)
	secrets := app.CollectConfigSecretsFromYAML(raw)
	cfg, err := LoadConfig(path)
	if err != nil {
		return &pluginLoad{secrets: secrets, path: path}, err
	}
	secrets = append(secrets, app.CollectConfigSecrets(cfg)...)
	for _, source := range cfg.PluginRegistry.Sources {
		envName := strings.TrimSpace(source.TokenEnv)
		if envName == "" {
			continue
		}
		if value, ok := os.LookupEnv(envName); ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, strings.TrimSpace(value))
		}
	}
	return &pluginLoad{cfg: cfg, secrets: secrets, path: path}, nil
}

func (l *pluginLoad) redact(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if l != nil {
		text = app.RedactSecrets(text, l.secrets)
		text = pkgmgr.RedactString(text, l.secrets...)
	}
	return errors.New(text)
}

func (l *pluginLoad) manager() (*pkgmgr.Manager, error) {
	if l == nil || l.cfg == nil {
		return nil, errors.New("config is unavailable")
	}
	return newPluginManager(l.cfg, l.path)
}

func runPluginCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		pluginUsage(stderr)
		return 2
	}
	switch args[0] {
	case "install":
		return runPluginInstall(args[1:], stdout, stderr)
	case "update":
		return runPluginUpdate(args[1:], stdout, stderr)
	case "rollback":
		return runPluginRollback(args[1:], stdout, stderr)
	case "remove":
		return runPluginRemove(args[1:], stdout, stderr)
	case "list":
		return runPluginList(args[1:], stdout, stderr)
	case "outdated":
		return runPluginOutdated(args[1:], stdout, stderr)
	case "verify":
		return runPluginVerify(args[1:], stdout, stderr)
	case "recover":
		return runPluginRecover(args[1:], stdout, stderr)
	case "new", "init":
		return runPluginNew(args[1:], stdout, stderr)
	case "dev":
		return runPluginDev(args[1:], stdout, stderr)
	case "test":
		return runPluginTest(args[1:], stdout, stderr)
	case "inspect":
		return runPluginInspect(args[1:], stdout, stderr)
	case "validate":
		return runPluginValidate(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		pluginUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "plugin: unknown command %q\n", args[0])
		pluginUsage(stderr)
		return 2
	}
}

func pluginUsage(w io.Writer) {
	fmt.Fprintln(w, `plugin - plugin package manager and registry CLI

Usage:
  remilia plugin install [--config path] <name[@constraint]> [--channel stable|rc|beta] [--source name] [--allow-prerelease] [--allow-downgrade] [--json] [--sbom]
  remilia plugin update  [--config path] [<name[@constraint]>] [--constraint expr] [--channel ...] [--source name] [--allow-prerelease] [--allow-downgrade] [--json]
  remilia plugin rollback [--config path] <name> [--json]
  remilia plugin remove  [--config path] <name> [--json]
  remilia plugin list    [--config path] [--json] [--sbom]
  remilia plugin outdated [--config path] [--channel ...] [--source name] [--allow-prerelease] [--json]
  remilia plugin verify  [--config path] [<name>] [--json] [--sbom]
  remilia plugin recover [--config path] [--json]
  remilia plugin new     <name> [--type wasm|native] [--dir path] [--version 1.0.0] [--scope account|node|cluster] [--capability list] [--sdk path] [--force]
  remilia plugin init    <name> ... (alias of new)
  remilia plugin dev     [--dir path] [--type auto|wasm|native] [--config path] [--event json] [--no-watch] [--json] [--state-dir path]
  remilia plugin test    [--dir path] [--fixtures path] [--artifact path] [--no-build] [--run name] [--concurrency n] [--json]
  remilia plugin inspect [--dir path] [--json]
  remilia plugin validate [dir] [--dir path] [--json] [--trust-config path] [--lockfile path] [--artifact path] [--no-tests]

Notes:
  - new/dev/test/inspect are the local plugin tooling (#425/#820): new scaffolds a buildable WASM
    guest SDK project with manifest/config schema/fixtures/README; --type native scaffolds an
    independent Go module native plugin using typed config/services/resources/plugintest; init is an
    alias of new; dev rebuilds and hot-reloads guest/config with a deterministic mock platform for
    WASM, and for native projects (auto-detected from plugin.yaml type: native or --type native)
    builds a temporary runner module + subprocess, injects local events, captures effects/state/
    logs and keeps state across rebuilds (trusted in-process code, not sandboxed); test runs fixture
    assertions (effects, host calls, capability denials, state) through the real wazero sandbox and
    exits non-zero with path diffs.
  - validate runs pre-delivery checks for wasm projects (manifest/api/source/scope/dependencies/
    capabilities/config schema/config/fixtures/package files/trust) and native Go projects
    (plugin.yaml/go.mod/Go sources/public-API-only imports/go test ./...). Output reports stage, reason,
    details and suggested action; --json prints stable structured checks.
  - install/update fetch signed manifest + artifact from plugins.registry.sources (local directory or HTTPS index),
    verify checksum/manifest/lockfile signature/trust policy, then stage and commit atomically.
  - Failures leave existing artifacts, external_plugins config and plugin lockfile unchanged.
  - verify is offline against the configured lockfile/trust policy; --sbom prints schema=1 component JSON.
  - credentials are read from token_env environment variables and never printed.`)
}

func parsePluginSpec(raw string) (name, constraint string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("plugin name is required")
	}
	name, constraint, _ = strings.Cut(raw, "@")
	name = strings.TrimSpace(name)
	constraint = strings.TrimSpace(constraint)
	if name == "" {
		return "", "", errors.New("plugin name is required")
	}
	return name, constraint, nil
}

func resolvePluginConstraint(inline, flagConstraint, versionFlag string) (string, error) {
	flagConstraint = strings.TrimSpace(flagConstraint)
	versionFlag = strings.TrimSpace(versionFlag)
	if flagConstraint != "" && versionFlag != "" {
		return "", errors.New("--constraint and --version cannot be combined")
	}
	expr := flagConstraint
	if expr == "" {
		expr = versionFlag
	}
	if inline != "" && expr != "" {
		return "", errors.New("constraint specified both in plugin@constraint and --constraint/--version")
	}
	if inline != "" {
		expr = inline
	}
	return expr, nil
}

func pluginFlagUsageError(tool string, err error, stderr io.Writer) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	fmt.Fprintf(stderr, "remilia plugin %s: %v\n", tool, err)
	return 2
}

// parsePluginFlags 允许 flag 与位置参数任意顺序（Go 标准 flag 只解析首个位置
// 参数之前的 flag）。未知 flag 仍交给 flag.FlagSet 报错。
func parsePluginFlags(fs *flag.FlagSet, args []string) error {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, 2)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			if strings.Contains(name, "=") {
				continue
			}
			f := fs.Lookup(name)
			if f == nil {
				continue
			}
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
				continue
			}
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positionals = append(positionals, arg)
	}
	return fs.Parse(append(flags, positionals...))
}

func printPluginJSON(w io.Writer, value any) error {
	data, err := jsonx.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}

func printPluginConfigLoadError(tool, path string, load *pluginLoad, err error, stderr io.Writer) int {
	// 配置无法加载时仍尽量从原始 YAML 的敏感字段脱敏。
	if load == nil {
		load = &pluginLoad{secrets: app.CollectConfigSecretsFromYAML(mustReadFile(path))}
	}
	fmt.Fprintf(stderr, "remilia plugin %s: %v\n", tool, load.redact(err))
	return 1
}

func mustReadFile(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func runPluginInstall(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	var constraint, versionFlag, channel, source string
	var allowPre, allowDown bool
	fs := flag.NewFlagSet("plugin install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	fs.StringVar(&constraint, "constraint", "", "semver constraint (e.g. ^1.2.0, >=1.0.0,<2.0.0)")
	fs.StringVar(&versionFlag, "version", "", "exact version alias for --constraint")
	fs.StringVar(&channel, "channel", "", "channel: stable|rc|beta (default config)")
	fs.StringVar(&source, "source", "", "registry source name (default: all configured sources)")
	fs.BoolVar(&allowPre, "allow-prerelease", false, "accept prerelease versions regardless of channel")
	fs.BoolVar(&allowDown, "allow-downgrade", false, "allow installing a version lower than installed")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("install", err, stderr)
	}
	if fs.NArg() != 1 {
		return pluginFlagUsageError("install", errors.New("usage: remilia plugin install <name[@constraint]>"), stderr)
	}
	if channel != "" && !pkgmgr.ValidChannel(channel) {
		return pluginFlagUsageError("install", fmt.Errorf("invalid --channel %q (stable|rc|beta)", channel), stderr)
	}
	name, inline, err := parsePluginSpec(fs.Arg(0))
	if err != nil {
		return pluginFlagUsageError("install", err, stderr)
	}
	expr, err := resolvePluginConstraint(inline, constraint, versionFlag)
	if err != nil {
		return pluginFlagUsageError("install", err, stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("install", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin install: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	result, err := mgr.Install(context.Background(), pkgmgr.InstallRequest{
		Name: name,
		Options: pkgmgr.ResolveOptions{
			Constraint: expr, Channel: channel, Source: source,
			AllowPrerelease: allowPre, AllowDowngrade: allowDown,
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin install: %v\n", load.redact(err))
		return 1
	}
	if common.SBOM {
		sbom := pkgmgr.BuildSBOM([]pkgmgr.VerifyEntry{changeToVerifyEntry(result, "ok")})
		if err := printPluginJSON(stdout, sbom); err != nil {
			fmt.Fprintf(stderr, "remilia plugin install: %v\n", err)
			return 1
		}
		return 0
	}
	if common.JSON {
		if err := printPluginJSON(stdout, result); err != nil {
			fmt.Fprintf(stderr, "remilia plugin install: %v\n", err)
			return 1
		}
		return 0
	}
	printChangeResult(stdout, result)
	return 0
}

func changeToVerifyEntry(result pkgmgr.ChangeResult, status string) pkgmgr.VerifyEntry {
	return pkgmgr.VerifyEntry{
		Name: result.Plugin, Version: result.Version, Source: result.Source,
		Path: result.ArtifactPath, ManifestPath: result.ManifestPath,
		Managed: true, Status: status, Registry: result.Registry, Constraint: result.Constraint,
		KeyID: result.KeyID, ManifestSHA256: result.ManifestSHA256, ArtifactSHA256: result.ArtifactSHA256,
	}
}

func printChangeResult(w io.Writer, result pkgmgr.ChangeResult) {
	switch result.Status {
	case "installed":
		fmt.Fprintf(w, "installed %s@%s (registry=%s key=%s path=%s)\n",
			result.Plugin, result.Version, dashValue(result.Registry), dashValue(result.KeyID), dashValue(result.ArtifactPath))
	case "updated":
		fmt.Fprintf(w, "updated %s %s -> %s (registry=%s key=%s path=%s)\n",
			result.Plugin, result.FromVersion, result.Version, dashValue(result.Registry), dashValue(result.KeyID), dashValue(result.ArtifactPath))
	case "up-to-date":
		fmt.Fprintf(w, "%s %s is already installed and up to date\n", result.Plugin, result.Version)
	case "removed":
		fmt.Fprintf(w, "removed %s %s\n", result.Plugin, result.FromVersion)
	case "rolled-back":
		if result.Version != "" {
			fmt.Fprintf(w, "rolled back %s %s -> %s\n", result.Plugin, result.FromVersion, result.Version)
		} else {
			fmt.Fprintf(w, "rolled back %s (previous state had no installed version)\n", result.Plugin)
		}
	default:
		fmt.Fprintf(w, "%s %s: %s\n", result.Plugin, result.Version, result.Status)
	}
}

func dashValue(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func runPluginUpdate(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	var constraint, versionFlag, channel, source string
	var allowPre, allowDown bool
	fs := flag.NewFlagSet("plugin update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	fs.StringVar(&constraint, "constraint", "", "semver constraint override")
	fs.StringVar(&versionFlag, "version", "", "exact version alias for --constraint")
	fs.StringVar(&channel, "channel", "", "channel: stable|rc|beta (default config)")
	fs.StringVar(&source, "source", "", "registry source name")
	fs.BoolVar(&allowPre, "allow-prerelease", false, "accept prerelease versions regardless of channel")
	fs.BoolVar(&allowDown, "allow-downgrade", false, "allow updating to a lower version")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("update", err, stderr)
	}
	if fs.NArg() > 1 {
		return pluginFlagUsageError("update", errors.New("usage: remilia plugin update [<name[@constraint]>]"), stderr)
	}
	if channel != "" && !pkgmgr.ValidChannel(channel) {
		return pluginFlagUsageError("update", fmt.Errorf("invalid --channel %q (stable|rc|beta)", channel), stderr)
	}
	name, inline := "", ""
	if fs.NArg() == 1 {
		var err error
		name, inline, err = parsePluginSpec(fs.Arg(0))
		if err != nil {
			return pluginFlagUsageError("update", err, stderr)
		}
	}
	expr, err := resolvePluginConstraint(inline, constraint, versionFlag)
	if err != nil {
		return pluginFlagUsageError("update", err, stderr)
	}
	if name == "" && expr != "" {
		return pluginFlagUsageError("update", errors.New("--constraint requires a plugin name"), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("update", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin update: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	results, err := mgr.Update(context.Background(), pkgmgr.UpdateRequest{
		Name: name,
		Options: pkgmgr.ResolveOptions{
			Constraint: expr, Channel: channel, Source: source,
			AllowPrerelease: allowPre, AllowDowngrade: allowDown,
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin update: %v\n", load.redact(err))
	}
	if len(results) > 0 || (err == nil && common.JSON) {
		report := struct {
			Plugins []pkgmgr.ChangeResult `json:"plugins"`
		}{Plugins: results}
		if report.Plugins == nil {
			report.Plugins = make([]pkgmgr.ChangeResult, 0)
		}
		if common.JSON {
			if printErr := printPluginJSON(stdout, report); printErr != nil {
				fmt.Fprintf(stderr, "remilia plugin update: %v\n", printErr)
				return 1
			}
		} else {
			for _, result := range results {
				printChangeResult(stdout, result)
			}
		}
	}
	if err != nil {
		return 1
	}
	return 0
}

func runPluginRollback(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	fs := flag.NewFlagSet("plugin rollback", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("rollback", err, stderr)
	}
	if fs.NArg() != 1 {
		return pluginFlagUsageError("rollback", errors.New("usage: remilia plugin rollback <name>"), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("rollback", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin rollback: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	result, err := mgr.Rollback(context.Background(), strings.TrimSpace(fs.Arg(0)))
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin rollback: %v\n", load.redact(err))
		return 1
	}
	if common.JSON {
		if printErr := printPluginJSON(stdout, result); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin rollback: %v\n", printErr)
			return 1
		}
		return 0
	}
	printChangeResult(stdout, result)
	return 0
}

func runPluginRemove(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	fs := flag.NewFlagSet("plugin remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("remove", err, stderr)
	}
	if fs.NArg() != 1 {
		return pluginFlagUsageError("remove", errors.New("usage: remilia plugin remove <name>"), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("remove", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin remove: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	result, err := mgr.Remove(context.Background(), strings.TrimSpace(fs.Arg(0)))
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin remove: %v\n", load.redact(err))
		return 1
	}
	if common.JSON {
		if printErr := printPluginJSON(stdout, result); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin remove: %v\n", printErr)
			return 1
		}
		return 0
	}
	printChangeResult(stdout, result)
	return 0
}

func runPluginList(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	fs := flag.NewFlagSet("plugin list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("list", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("list", errors.New("usage: remilia plugin list"), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("list", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin list: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	report, err := mgr.List(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin list: %v\n", load.redact(err))
		return 1
	}
	if common.SBOM {
		entries := make([]pkgmgr.VerifyEntry, 0, len(report.Plugins))
		for _, p := range report.Plugins {
			entries = append(entries, pkgmgr.VerifyEntry{
				Name: p.Name, Version: p.Version, Source: p.Source, Path: p.Path,
				ManifestPath: p.ManifestPath, Managed: p.Managed, Status: p.Status,
				Registry: p.Registry, Constraint: p.Constraint, KeyID: p.KeyID,
				ManifestSHA256: p.ManifestSHA256, ArtifactSHA256: p.ArtifactSHA256,
				LockfileVersion: p.LockfileVersion,
			})
		}
		if printErr := printPluginJSON(stdout, pkgmgr.BuildSBOM(entries)); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin list: %v\n", printErr)
			return 1
		}
		return 0
	}
	if common.JSON {
		if printErr := printPluginJSON(stdout, report); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin list: %v\n", printErr)
			return 1
		}
		return 0
	}
	if len(report.Plugins) == 0 {
		fmt.Fprintln(stdout, "no external plugins configured or installed")
		return 0
	}
	fmt.Fprintln(stdout, "NAME\tVERSION\tLOCKFILE\tSTATUS\tPATH")
	for _, p := range report.Plugins {
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s",
			p.Name, dashValue(p.Version), dashValue(p.LockfileVersion), p.Status, dashValue(p.Path))
		if len(p.Issues) > 0 {
			line += "\t" + strings.Join(p.Issues, "; ")
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

func runPluginOutdated(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	var channel, source string
	var allowPre bool
	fs := flag.NewFlagSet("plugin outdated", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	fs.StringVar(&channel, "channel", "", "channel: stable|rc|beta (default config)")
	fs.StringVar(&source, "source", "", "registry source name")
	fs.BoolVar(&allowPre, "allow-prerelease", false, "consider prerelease versions")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("outdated", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("outdated", errors.New("usage: remilia plugin outdated"), stderr)
	}
	if channel != "" && !pkgmgr.ValidChannel(channel) {
		return pluginFlagUsageError("outdated", fmt.Errorf("invalid --channel %q (stable|rc|beta)", channel), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("outdated", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin outdated: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	report, err := mgr.Outdated(context.Background(), pkgmgr.OutdatedRequest{
		Channel: channel, Source: source, AllowPrerelease: allowPre,
	})
	if common.JSON {
		if printErr := printPluginJSON(stdout, report); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin outdated: %v\n", printErr)
			return 1
		}
	} else if len(report.Plugins) == 0 {
		fmt.Fprintln(stdout, "no managed plugins installed")
	} else {
		for _, p := range report.Plugins {
			if p.Error != "" {
				fmt.Fprintf(stdout, "%s\t%s\t-\t%s\t%s\n", p.Name, p.InstalledVersion, p.Status, p.Error)
				continue
			}
			line := fmt.Sprintf("%s\t%s\t%s\t%s\tsource=%s channel=%s",
				p.Name, p.InstalledVersion, p.LatestVersion, p.Status, dashValue(p.LatestSource), p.Channel)
			if len(p.Issues) > 0 {
				line += "\tDRIFT: " + strings.Join(p.Issues, "; ")
			}
			fmt.Fprintln(stdout, line)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin outdated: %v\n", load.redact(err))
		return 1
	}
	return 0
}

func runPluginVerify(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	fs := flag.NewFlagSet("plugin verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("verify", err, stderr)
	}
	if fs.NArg() > 1 {
		return pluginFlagUsageError("verify", errors.New("usage: remilia plugin verify [<name>]"), stderr)
	}
	name := ""
	if fs.NArg() == 1 {
		name = strings.TrimSpace(fs.Arg(0))
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("verify", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin verify: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	report, err := mgr.Verify(context.Background(), pkgmgr.VerifyRequest{Name: name})
	if common.SBOM {
		if printErr := printPluginJSON(stdout, pkgmgr.BuildSBOM(report.Plugins)); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin verify: %v\n", printErr)
			return 1
		}
	} else if common.JSON {
		if printErr := printPluginJSON(stdout, report); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin verify: %v\n", printErr)
			return 1
		}
	} else {
		if len(report.Plugins) == 0 {
			fmt.Fprintln(stdout, "no external plugins to verify")
		}
		for _, entry := range report.Plugins {
			if entry.Status == "ok" {
				fmt.Fprintf(stdout, "OK   %s %s key=%s artifact=%s\n",
					entry.Name, dashValue(entry.Version), dashValue(entry.KeyID), dashValue(entry.ArtifactSHA256))
			} else {
				fmt.Fprintf(stdout, "FAIL %s %s: %s\n", entry.Name, dashValue(entry.Version), entry.Error)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin verify: %v\n", load.redact(err))
		return 1
	}
	return 0
}

func runPluginRecover(args []string, stdout, stderr io.Writer) int {
	var common pluginCommonOptions
	fs := flag.NewFlagSet("plugin recover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addPluginCommonFlags(fs, &common)
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("recover", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("recover", errors.New("usage: remilia plugin recover"), stderr)
	}
	load, err := loadPluginConfig(common.ConfigPath)
	if err != nil {
		return printPluginConfigLoadError("recover", common.ConfigPath, load, err, stderr)
	}
	mgr, err := load.manager()
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin recover: %v\n", load.redact(err))
		return 1
	}
	defer mgr.Close()
	result, err := mgr.Recover(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin recover: %v\n", load.redact(err))
		return 1
	}
	if common.JSON {
		if printErr := printPluginJSON(stdout, result); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin recover: %v\n", printErr)
			return 1
		}
		return 0
	}
	if !result.Recovered {
		fmt.Fprintln(stdout, "no pending plugin transaction")
		return 0
	}
	fmt.Fprintf(stdout, "recovered pending transaction action=%s operation=%s plugin=%s\n",
		result.Action, result.Operation, dashValue(result.Plugin))
	return 0
}
