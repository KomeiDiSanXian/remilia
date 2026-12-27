package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/nativedev"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/scaffold"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/harness"
)

func generatePluginProject(dir, name, version, scope, projectType string, caps []string, sdkPath string, force bool) (scaffold.Result, error) {
	opts := scaffold.Options{
		Name:         name,
		Version:      version,
		Scope:        scope,
		Capabilities: caps,
		Type:         projectType,
		SDKPath:      sdkPath,
		Force:        force,
	}
	return scaffold.Generate(dir, opts)
}

type pluginStringList struct {
	values []string
}

func (s *pluginStringList) String() string { return strings.Join(s.values, ",") }

func (s *pluginStringList) Set(value string) error {
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			s.values = append(s.values, item)
		}
	}
	return nil
}

func newPluginCommandContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// detectLocalSDKRoot 在当前工作目录及其父目录查找 remilia/v2 模块根，用于 scaffold
// 在仓库内/离线环境自动写入 go.mod replace；找不到时返回空串（使用正常模块下载）。
func detectLocalSDKRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for range 12 {
		data, readErr := os.ReadFile(filepath.Join(dir, "go.mod"))
		if readErr == nil {
			text := string(data)
			if strings.Contains(text, "module github.com/KomeiDiSanXian/remilia/v2") {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
	return ""
}

func runPluginNew(args []string, stdout, stderr io.Writer) int {
	var opts struct {
		dir          string
		version      string
		scope        string
		projectType  string
		sdk          string
		force        bool
		capabilities pluginStringList
	}
	fs := flag.NewFlagSet("plugin new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.dir, "dir", "", "output directory (default: <name>)")
	fs.StringVar(&opts.version, "version", "1.0.0", "plugin version")
	fs.StringVar(&opts.scope, "scope", "account", "plugin scope: account|node|cluster")
	fs.StringVar(&opts.projectType, "type", "wasm", "project type: wasm|native")
	fs.StringVar(&opts.sdk, "sdk", "", "local remilia/v2 module path for go.mod replace (default: auto-detect or REMILIA_SDK_PATH)")
	fs.BoolVar(&opts.force, "force", false, "overwrite generated files in a non-empty directory")
	fs.Var(&opts.capabilities, "capability", "capability grant (repeatable/comma-separated; default config,state)")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("new", err, stderr)
	}
	if fs.NArg() != 1 {
		return pluginFlagUsageError("new", errors.New("usage: remilia plugin (new|init) <name> [--type wasm|native] [--dir path] [--sdk path]"), stderr)
	}
	sdkPath := strings.TrimSpace(opts.sdk)
	if sdkPath == "" {
		sdkPath = strings.TrimSpace(os.Getenv("REMILIA_SDK_PATH"))
	}
	if sdkPath == "" {
		sdkPath = detectLocalSDKRoot()
	}
	result, err := generatePluginProject(opts.dir, fs.Arg(0), opts.version, opts.scope, opts.projectType, opts.capabilities.values, sdkPath, opts.force)
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin new: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "created %s plugin project in %s\n", result.Name, result.Dir)
	for _, file := range result.Files {
		fmt.Fprintf(stdout, "  %s\n", file)
	}
	return 0
}

func runPluginTest(args []string, stdout, stderr io.Writer) int {
	var opts struct {
		dir         string
		fixtures    string
		artifact    string
		noBuild     bool
		json        bool
		concurrency int
		seed        uint64
		timeout     time.Duration
		runs        pluginStringList
	}
	fs := flag.NewFlagSet("plugin test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.dir, "dir", ".", "plugin project directory")
	fs.StringVar(&opts.fixtures, "fixtures", "", "fixture directory override")
	fs.StringVar(&opts.artifact, "artifact", "", "use existing .wasm artifact instead of building")
	fs.BoolVar(&opts.noBuild, "no-build", false, "use prebuilt build.output artifact in project directory")
	fs.BoolVar(&opts.json, "json", false, "print a single JSON report")
	fs.IntVar(&opts.concurrency, "concurrency", 4, "parallel fixture workers")
	fs.Uint64Var(&opts.seed, "seed", 1, "deterministic ID generator seed")
	fs.DurationVar(&opts.timeout, "timeout", 0, "overall test timeout (0 = no timeout)")
	fs.Var(&opts.runs, "run", "run fixtures whose name matches or contains value (repeatable/comma-separated)")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("test", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("test", errors.New("usage: remilia plugin test [--dir path] [--run name] [--json]"), stderr)
	}
	ctx, cancel := newPluginCommandContext()
	defer cancel()
	if opts.timeout > 0 {
		var timeoutCancel context.CancelFunc
		ctx, timeoutCancel = context.WithTimeout(ctx, opts.timeout)
		defer timeoutCancel()
	}
	report, err := harness.RunProjectTests(ctx, harness.ProjectTestOptions{
		Dir:          opts.dir,
		FixtureDir:   opts.fixtures,
		ArtifactPath: opts.artifact,
		NoBuild:      opts.noBuild,
		Filters:      opts.runs.values,
		Concurrency:  opts.concurrency,
		Base: harness.Options{
			Seed:   opts.seed,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	})
	if opts.json {
		if err != nil {
			fmt.Fprintf(stderr, "remilia plugin test: %v\n", err)
			return 1
		}
		if printErr := printPluginJSON(stdout, report); printErr != nil {
			fmt.Fprintf(stderr, "remilia plugin test: %v\n", printErr)
			return 1
		}
		if report.Failed > 0 {
			return 1
		}
		return 0
	}
	if err != nil {
		if report.Project != "" || len(report.Fixtures) > 0 {
			printProjectTestReport(stdout, report)
		}
		fmt.Fprintf(stderr, "remilia plugin test: %v\n", err)
		return 1
	}
	printProjectTestReport(stdout, report)
	if report.Failed > 0 {
		return 1
	}
	return 0
}

func printProjectTestReport(w io.Writer, report harness.ProjectTestReport) {
	fmt.Fprintf(w, "plugin %s: %d passed, %d failed\n", report.Project, report.Passed, report.Failed)
	for _, fixture := range report.Fixtures {
		status := "PASS"
		if !fixture.Passed {
			status = "FAIL"
		}
		fmt.Fprintf(w, "%s %s\n", status, fixture.Name)
		if fixture.Passed {
			continue
		}
		if len(fixture.Diffs) > 0 {
			for _, diff := range fixture.Diffs {
				fmt.Fprintf(w, "  - %s\n", diff.String())
			}
		} else if fixture.Error != "" {
			fmt.Fprintf(w, "  - %s\n", fixture.Error)
		}
	}
}

func runPluginDev(args []string, stdout, stderr io.Writer) int {
	var opts struct {
		dir           string
		config        string
		event         string
		noWatch       bool
		json          bool
		seed          uint64
		watchInterval time.Duration
		projectType   string
		stateDir      string
	}
	fs := flag.NewFlagSet("plugin dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.dir, "dir", ".", "plugin project directory")
	fs.StringVar(&opts.config, "config", "", "plugin config path override")
	fs.StringVar(&opts.event, "event", "", "process one compact JSON event and exit")
	fs.BoolVar(&opts.noWatch, "no-watch", false, "disable file watcher (stdin events only)")
	fs.BoolVar(&opts.json, "json", false, "print event results as single-line JSON")
	fs.Uint64Var(&opts.seed, "seed", 1, "deterministic ID generator seed")
	fs.DurationVar(&opts.watchInterval, "watch-interval", 250*time.Millisecond, "polling watcher interval")
	fs.StringVar(&opts.projectType, "type", "auto", "project type: auto|wasm|native")
	fs.StringVar(&opts.stateDir, "state-dir", "", "persistent dev state directory (native)")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("dev", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("dev", errors.New("usage: remilia plugin dev [--dir path] [--type auto|wasm|native] [--config path] [--event json] [--no-watch] [--json] [--state-dir path]"), stderr)
	}
	projectType := strings.ToLower(strings.TrimSpace(opts.projectType))
	switch projectType {
	case "", "auto":
		projectType = detectPluginDevType(opts.dir)
	case "wasm", "native":
	default:
		return pluginFlagUsageError("dev", fmt.Errorf("invalid --type %q (want auto|wasm|native)", opts.projectType), stderr)
	}
	ctx, cancel := newPluginCommandContext()
	defer cancel()
	if projectType == "native" {
		return runNativePluginDev(ctx, opts.dir, opts.config, opts.event, opts.noWatch, opts.json, opts.seed, opts.watchInterval, opts.stateDir, stdout, stderr)
	}
	var singleEvent *harness.FixtureEvent
	if strings.TrimSpace(opts.event) != "" {
		var spec harness.FixtureEvent
		if err := jsonx.Unmarshal([]byte(opts.event), &spec); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: parse --event: %v\n", err)
			return 2
		}
		singleEvent = &spec
	}
	dev, err := harness.NewDevSession(ctx, harness.DevOptions{
		Dir:           opts.dir,
		ConfigPath:    opts.config,
		Seed:          opts.seed,
		WatchInterval: opts.watchInterval,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnReload: func(result harness.ReloadResult, err error) {
			if err != nil {
				fmt.Fprintf(stderr, "[reload] error: %v\n", err)
				return
			}
			if result.Changed {
				fmt.Fprintf(stderr, "[reload] source_rebuilt=%t config_reloaded=%t\n", result.SourceRebuilt, result.ConfigReloaded)
			}
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin dev: %v\n", err)
		return 1
	}
	closeDev := func() bool {
		if err := dev.Close(); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: close: %v\n", err)
			return false
		}
		return true
	}
	defer closeDev()

	if singleEvent != nil {
		result, runErr := dev.ProcessEventSpec(ctx, *singleEvent)
		if exit := outputDevResult(stdout, stderr, result, runErr, opts.json); exit != 0 {
			return exit
		}
		return 0
	}

	project := dev.Project()
	if project == nil {
		fmt.Fprintln(stderr, "remilia plugin dev: project unavailable")
		return 1
	}
	fmt.Fprintf(stdout, "dev ready: plugin=%s capabilities=%s clock=%s state=isolated mock_platform=local network=disabled\n",
		project.Manifest.Name, joinCapabilities(project.Manifest.Capabilities), harness.DefaultStartTime)
	if !opts.noWatch {
		if err := dev.StartWatcher(ctx); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: start watcher: %v\n", err)
			return 1
		}
	}
	lines := make(chan string)
	stdinErr := make(chan error, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			stdinErr <- err
		}
	}()
	for {
		select {
		case <-ctx.Done():
			if !closeDev() {
				return 1
			}
			return 0
		case raw, ok := <-lines:
			if !ok {
				select {
				case err := <-stdinErr:
					if err != nil {
						fmt.Fprintf(stderr, "remilia plugin dev: read stdin: %v\n", err)
						return 1
					}
				default:
				}
				if !closeDev() {
					return 1
				}
				return 0
			}
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			var spec harness.FixtureEvent
			if err := jsonx.Unmarshal([]byte(line), &spec); err != nil {
				fmt.Fprintf(stderr, "remilia plugin dev: invalid event JSON: %v\n", err)
				continue
			}
			result, runErr := dev.ProcessEventSpec(ctx, spec)
			outputDevResult(stdout, stderr, result, runErr, opts.json)
		}
	}
}

func detectPluginDevType(dir string) string {
	desc, ok, err := readValidateProjectDescriptor(filepath.Join(dir, "plugin.yaml"))
	if err == nil && ok && strings.EqualFold(strings.TrimSpace(desc.Type), "native") {
		return "native"
	}
	return "wasm"
}

func runNativePluginDev(ctx context.Context, dir, configPath, eventJSON string, noWatch, jsonOutput bool, seed uint64, watchInterval time.Duration, stateDir string, stdout, stderr io.Writer) int {
	var singleEvent *nativedev.EventSpec
	if strings.TrimSpace(eventJSON) != "" {
		var spec nativedev.EventSpec
		if err := jsonx.Unmarshal([]byte(eventJSON), &spec); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: parse --event: %v\n", err)
			return 2
		}
		singleEvent = &spec
	}
	dev, err := nativedev.NewSession(ctx, nativedev.Options{
		Dir:           dir,
		ConfigPath:    configPath,
		StateDir:      stateDir,
		Seed:          seed,
		WatchInterval: watchInterval,
		OnLog: func(line string) {
			fmt.Fprintf(stderr, "[plugin] %s\n", line)
		},
		OnReload: func(result nativedev.ReloadResult, err error) {
			if err != nil {
				fmt.Fprintf(stderr, "[reload] error: %v\n", err)
				return
			}
			if result.Changed {
				fmt.Fprintf(stderr, "[reload] source_rebuilt=%t config_reloaded=%t\n", result.SourceRebuilt, result.ConfigReloaded)
			}
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin dev: %v\n", err)
		return 1
	}
	closeDev := func() bool {
		if err := dev.Close(); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: close: %v\n", err)
			return false
		}
		return true
	}
	defer closeDev()

	if singleEvent != nil {
		result, runErr := dev.ProcessEventSpec(ctx, *singleEvent)
		converted := nativeDevResultToHarness(result)
		if exit := outputDevResult(stdout, stderr, converted, runErr, jsonOutput); exit != 0 {
			return exit
		}
		return 0
	}

	project := dev.Project()
	if project == nil {
		fmt.Fprintln(stderr, "remilia plugin dev: project unavailable")
		return 1
	}
	fmt.Fprintf(stdout, "dev ready: plugin=%s type=native scope=%s clock=%s state_dir=%s config=%s mock_platform=local trusted_inproc=true sandbox=false\n",
		project.Manifest.Name, project.Manifest.Scope, nativedev.DefaultStartTime, dev.StateDir(), project.ConfigPath)
	if !noWatch {
		if err := dev.StartWatcher(ctx); err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: start watcher: %v\n", err)
			return 1
		}
	}
	lines := make(chan string)
	stdinErr := make(chan error, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			stdinErr <- err
		}
	}()
	for {
		select {
		case <-ctx.Done():
			if !closeDev() {
				return 1
			}
			return 0
		case raw, ok := <-lines:
			if !ok {
				select {
				case err := <-stdinErr:
					if err != nil {
						fmt.Fprintf(stderr, "remilia plugin dev: read stdin: %v\n", err)
						return 1
					}
				default:
				}
				if !closeDev() {
					return 1
				}
				return 0
			}
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			var spec nativedev.EventSpec
			if err := jsonx.Unmarshal([]byte(line), &spec); err != nil {
				fmt.Fprintf(stderr, "remilia plugin dev: invalid event JSON: %v\n", err)
				continue
			}
			result, runErr := dev.ProcessEventSpec(ctx, spec)
			outputDevResult(stdout, stderr, nativeDevResultToHarness(result), runErr, jsonOutput)
		}
	}
}

func nativeDevResultToHarness(result nativedev.Result) harness.RunResult {
	state := make([]harness.StateEntry, len(result.State))
	for i, entry := range result.State {
		state[i] = harness.StateEntry{Namespace: entry.Namespace, Key: entry.Key, Value: entry.Value}
	}
	return harness.RunResult{
		Effects: result.Effects,
		Audits:  result.Audits,
		State:   state,
		Error:   result.Error,
	}
}

func joinCapabilities(caps []plugin.Capability) string {
	if len(caps) == 0 {
		return "(none)"
	}
	parts := make([]string, len(caps))
	for i, capability := range caps {
		parts[i] = string(capability)
	}
	return strings.Join(parts, ",")
}

func outputDevResult(stdout, stderr io.Writer, result harness.RunResult, runErr error, jsonOutput bool) int {
	if jsonOutput {
		payload := struct {
			harness.RunResult
			RunError string `json:"run_error,omitempty"`
		}{RunResult: result}
		if runErr != nil {
			payload.RunError = runErr.Error()
		}
		data, err := jsonx.Marshal(payload)
		if err != nil {
			fmt.Fprintf(stderr, "remilia plugin dev: encode result: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		if runErr != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "effects=%d host_calls=%d capability_denials=%d state_entries=%d\n",
		len(result.Effects), len(result.HostCalls), len(result.CapabilityDenials), len(result.State))
	for i, effect := range result.Effects {
		fmt.Fprintf(stdout, "  effect[%d]: action=%s target=%s chat=%s message=%s\n",
			i, effect.Action, effect.Target, effect.Chat.ID, summarizeEffectMessage(effect))
	}
	for i, call := range result.HostCalls {
		status := "ok"
		if !call.OK {
			status = "error"
		}
		fmt.Fprintf(stdout, "  host_call[%d]: function=%s capability=%s status=%s error_code=%s\n",
			i, call.Function, call.Capability, status, call.ErrorCode)
	}
	for _, state := range result.State {
		fmt.Fprintf(stdout, "  state: %s/%s=%s\n", state.Namespace, state.Key, state.Value)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "remilia plugin dev: event error: %v\n", runErr)
		return 1
	}
	return 0
}

func summarizeEffectMessage(eff effect.Effect) string {
	var parts []string
	if eff.Message.Markdown != "" {
		parts = append(parts, "markdown="+eff.Message.Markdown)
	}
	for _, segment := range eff.Message.Segments {
		if segment.Type == "text" {
			parts = append(parts, segment.Text)
		} else {
			parts = append(parts, string(segment.Type))
		}
	}
	return strings.Join(parts, "|")
}

func runPluginInspect(args []string, stdout, stderr io.Writer) int {
	var opts struct {
		dir  string
		json bool
	}
	fs := flag.NewFlagSet("plugin inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.dir, "dir", ".", "plugin project directory")
	fs.BoolVar(&opts.json, "json", false, "print a single JSON summary")
	if err := parsePluginFlags(fs, args); err != nil {
		return pluginFlagUsageError("inspect", err, stderr)
	}
	if fs.NArg() != 0 {
		return pluginFlagUsageError("inspect", errors.New("usage: remilia plugin inspect [--dir path] [--json]"), stderr)
	}
	project, err := harness.LoadProject(opts.dir)
	if err != nil {
		fmt.Fprintf(stderr, "remilia plugin inspect: %v\n", err)
		return 1
	}
	fixtures, fixtureErr := harness.LoadFixtures(project.FixturesDir)
	if fixtureErr != nil {
		fixtures = nil
	}
	summary := struct {
		Name         string               `json:"name"`
		Version      string               `json:"version"`
		Scope        string               `json:"scope"`
		Capabilities []string             `json:"capabilities"`
		ConfigSchema []plugin.ConfigField `json:"config_schema"`
		Fixtures     []string             `json:"fixtures"`
		BuildCommand string               `json:"build_command"`
		ManifestPath string               `json:"manifest_path"`
		Dir          string               `json:"dir"`
	}{
		Name:         project.Manifest.Name,
		Version:      project.Manifest.Version,
		Scope:        string(project.Manifest.Scope),
		Capabilities: capabilitiesToStrings(project.Manifest.Capabilities),
		ConfigSchema: project.Schema,
		BuildCommand: strings.Join(append([]string{project.Descriptor.Build.Command}, project.Descriptor.Build.Args...), " "),
		ManifestPath: project.ManifestPath,
		Dir:          project.Dir,
	}
	for _, fixture := range fixtures {
		summary.Fixtures = append(summary.Fixtures, fixture.Name)
	}
	if summary.Fixtures == nil {
		summary.Fixtures = []string{}
	}
	if opts.json {
		if err := printPluginJSON(stdout, summary); err != nil {
			fmt.Fprintf(stderr, "remilia plugin inspect: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "plugin %s@%s scope=%s capabilities=%s\n",
		summary.Name, summary.Version, summary.Scope, joinCapabilities(project.Manifest.Capabilities))
	fmt.Fprintf(stdout, "manifest: %s\n", summary.ManifestPath)
	fmt.Fprintf(stdout, "build: %s\n", summary.BuildCommand)
	fmt.Fprintf(stdout, "config schema fields: %d\n", len(summary.ConfigSchema))
	for _, field := range summary.ConfigSchema {
		extra := ""
		if field.Required {
			extra += " required"
		}
		if len(field.Enum) > 0 {
			extra += " enum=" + strings.Join(field.Enum, "|")
		}
		if field.Pattern != "" {
			extra += " pattern=" + field.Pattern
		}
		if field.Min != nil {
			extra += fmt.Sprintf(" min=%v", *field.Min)
		}
		if field.Max != nil {
			extra += fmt.Sprintf(" max=%v", *field.Max)
		}
		if field.IsSecret() {
			extra += " secret"
		}
		if field.RequiredIf != nil {
			op := field.RequiredIf.Op
			if op == "" {
				op = "equals"
			}
			extra += fmt.Sprintf(" required_if=%s:%s", field.RequiredIf.Key, op)
		}
		fmt.Fprintf(stdout, "  - %s (%s)%s\n", field.Key, field.Type, extra)
	}
	fmt.Fprintf(stdout, "fixtures: %d\n", len(summary.Fixtures))
	for _, name := range summary.Fixtures {
		fmt.Fprintf(stdout, "  - %s\n", name)
	}
	if fixtureErr != nil {
		fmt.Fprintf(stderr, "remilia plugin inspect: warning: %v\n", fixtureErr)
	}
	return 0
}

func capabilitiesToStrings(caps []plugin.Capability) []string {
	out := make([]string, len(caps))
	for i, capability := range caps {
		out[i] = string(capability)
	}
	return out
}
