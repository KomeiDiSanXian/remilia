package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type testEnv struct {
	dir        string
	configPath string
	spoolDir   string
}

func newTestEnv(t *testing.T) testEnv {
	t.Helper()
	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "spool")
	configPath := filepath.Join(dir, "config.yaml")
	body := fmt.Sprintf(`
version: 1
node: {id: test}
state: {backend: memory}
ha:
  mode: process
  lease: {backend: memory}
  spool: {backend: wal, history_retention: 24h}
  outbox: {backend: file}
accounts:
  - tenant: default
    platform: terminal
    account: local
    terminal: {chat_id: terminal}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`, filepath.ToSlash(spoolDir), filepath.ToSlash(filepath.Join(dir, "outbox")), filepath.ToSlash(filepath.Join(dir, "state")))
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	return testEnv{dir: dir, configPath: configPath, spoolDir: spoolDir}
}

func (e testEnv) record(t *testing.T, deliveries ...transport.Delivery) {
	t.Helper()
	w, err := wal.OpenConfig(wal.Config{Dir: e.spoolDir})
	if err != nil {
		t.Fatalf("Open WAL: %v", err)
	}
	ctx := context.Background()
	for _, d := range deliveries {
		if _, err := w.Append(ctx, d); err != nil {
			t.Fatalf("Append %s: %v", d.Receipt, err)
		}
		if err := w.Commit(ctx, d.Receipt); err != nil {
			t.Fatalf("Commit %s: %v", d.Receipt, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close WAL: %v", err)
	}
}

// configWith 在基础配置后追加顶层 YAML 片段，返回新配置文件路径。
func (e testEnv) configWith(t *testing.T, extra string) string {
	t.Helper()
	raw, err := os.ReadFile(e.configPath)
	if err != nil {
		t.Fatalf("ReadFile config: %v", err)
	}
	path := filepath.Join(e.dir, "config-extra.yaml")
	if err := os.WriteFile(path, append(raw, []byte("\n"+extra)...), 0o600); err != nil {
		t.Fatalf("WriteFile config extra: %v", err)
	}
	return path
}

func pingDelivery(receipt string, at time.Time) transport.Delivery {
	return transport.Delivery{
		Receipt:    transport.Receipt(receipt),
		Raw:        transport.RawEvent{Payload: []byte(`{"text":"/ping"}`)},
		ReceivedAt: at,
	}
}

func TestReplayCLIReportAndDryRun(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-1", at), pingDelivery("r-2", at.Add(time.Minute)))
	out := filepath.Join(env.dir, "report.json")

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", out,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("run code = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "replay: account=default/terminal/local") {
		t.Fatalf("missing summary: %s", stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile report: %v", err)
	}
	report, err := replay.ParseReport(data)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if report.Summary.Events != 2 || report.Summary.Matched != 2 ||
		report.Summary.Handled != 2 || report.Summary.Effects != 2 || report.Summary.Errors != 0 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	for i, ev := range report.Events {
		if !containsString(ev.Handlers, "ping/group") {
			t.Fatalf("event %d handlers = %v, want ping/group", i, ev.Handlers)
		}
		if len(ev.Effects) != 1 {
			t.Fatalf("event %d effects = %+v", i, ev.Effects)
		}
		if ev.Effects[0].Action != "send" || ev.Effects[0].MessageDigest == "" || ev.Effects[0].DedupKey == "" {
			t.Fatalf("event %d effect = %+v", i, ev.Effects[0])
		}
	}
	// dry-run 绝不能创建生产 outbox/state 目录。
	if _, err := os.Stat(filepath.Join(env.dir, "outbox")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote outbox dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.dir, "state")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote state dir: %v", err)
	}

	// 第二次回放必须产生相同的 ID/去重键/消息摘要。
	out2 := filepath.Join(env.dir, "report2.json")
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-out", out2}, &stdout, &stderr); code != exitOK {
		t.Fatalf("second run code = %d (stderr: %s)", code, stderr.String())
	}
	data2, err := os.ReadFile(out2)
	if err != nil {
		t.Fatalf("ReadFile report2: %v", err)
	}
	report2, err := replay.ParseReport(data2)
	if err != nil {
		t.Fatalf("ParseReport2: %v", err)
	}
	for i := range report.Events {
		if report.Events[i].EventID != report2.Events[i].EventID || report.Events[i].DedupKey != report2.Events[i].DedupKey {
			t.Fatalf("event %d not deterministic", i)
		}
		if report.Events[i].Effects[0].MessageDigest != report2.Events[i].Effects[0].MessageDigest {
			t.Fatalf("event %d digest not deterministic", i)
		}
	}
}

func TestReplayCLIWindowAndLimit(t *testing.T) {
	env := newTestEnv(t)
	day1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	env.record(t,
		pingDelivery("r-1", day1),
		pingDelivery("r-2", day1.Add(time.Hour)),
		pingDelivery("r-3", day2),
	)
	out := filepath.Join(env.dir, "window.json")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-from", "2026-12-01",
		"-to", "2026-12-01",
		"-out", out,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("run code = %d (stderr: %s)", code, stderr.String())
	}
	report := readReport(t, out)
	if report.Summary.Events != 2 {
		t.Fatalf("window events = %d, want 2", report.Summary.Events)
	}
	if !report.From.Equal(day1.Truncate(24 * time.Hour)) {
		t.Fatalf("report.from = %v", report.From)
	}

	outLimit := filepath.Join(env.dir, "limit.json")
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-limit", "1", "-out", outLimit}, &stdout, &stderr); code != exitOK {
		t.Fatalf("limit run code = %d (stderr: %s)", code, stderr.String())
	}
	limited := readReport(t, outLimit)
	if limited.Summary.Events != 1 || limited.Events[0].Receipt != "r-1" {
		t.Fatalf("limit report = %+v", limited.Events)
	}
}

func TestReplayCLIBaselineDiffExitCodes(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-1", at))
	baselinePath := filepath.Join(env.dir, "baseline.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-out", baselinePath}, &stdout, &stderr); code != exitOK {
		t.Fatalf("baseline run code = %d (stderr: %s)", code, stderr.String())
	}
	base := readReport(t, baselinePath)

	// 无差异时不因 --fail-on-diff 失败。
	diffOut := filepath.Join(env.dir, "diff-ok.json")
	if code := run([]string{
		"-config", env.configPath, "-account", "default/terminal/local",
		"-baseline", baselinePath, "-out", diffOut, "-fail-on-diff",
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("no-diff run code = %d (stderr: %s)", code, stderr.String())
	}
	diff := readDiff(t, diffOut)
	if diff.HasChanges() {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// 篡改基线效果摘要：必须报告 changed，并在 --fail-on-diff 时退出 3。
	base.Events[0].Effects[0].MessageDigest = "sha256:deadbeef"
	data, err := replay.MarshalReport(base)
	if err != nil {
		t.Fatalf("MarshalReport: %v", err)
	}
	if err := os.WriteFile(baselinePath, data, 0o600); err != nil {
		t.Fatalf("WriteFile baseline: %v", err)
	}
	changedOut := filepath.Join(env.dir, "diff-changed.json")
	if code := run([]string{
		"-config", env.configPath, "-account", "default/terminal/local",
		"-baseline", baselinePath, "-out", changedOut,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("changed run without fail flag = %d (stderr: %s)", code, stderr.String())
	}
	changed := readDiff(t, changedOut)
	if changed.Summary.EffectsChanged != 1 {
		t.Fatalf("effects_changed = %d, want 1", changed.Summary.EffectsChanged)
	}
	if code := run([]string{
		"-config", env.configPath, "-account", "default/terminal/local",
		"-baseline", baselinePath, "-out", changedOut, "-fail-on-diff",
	}, &stdout, &stderr); code != exitDiff {
		t.Fatalf("changed run with fail flag = %d, want %d", code, exitDiff)
	}
}

func TestReplayCLIUsageErrors(t *testing.T) {
	env := newTestEnv(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-config", env.configPath}, &stdout, &stderr); code != exitUsage {
		t.Fatalf("missing account code = %d, want %d", code, exitUsage)
	}
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/missing"}, &stdout, &stderr); code != exitError {
		t.Fatalf("unknown account code = %d, want %d", code, exitError)
	}
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-from", "nope"}, &stdout, &stderr); code != exitUsage {
		t.Fatalf("bad from code = %d, want %d", code, exitUsage)
	}
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-limit", "-1"}, &stdout, &stderr); code != exitUsage {
		t.Fatalf("negative limit code = %d, want %d", code, exitUsage)
	}
}

// #345：外部插件无法加载或信任策略无法执行时必须 fail closed，不能静默
// 忽略外部 handler 后仍输出“生产等价”的报告。
func TestReplayRejectsUnloadableExternalPlugin(t *testing.T) {
	t.Run("missing module", func(t *testing.T) {
		env := newTestEnv(t)
		at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		env.record(t, pingDelivery("r-1", at))
		missing := filepath.Join(env.dir, "plugins", "missing.wasm")
		cfgPath := env.configWith(t, fmt.Sprintf(
			"external_plugins:\n  - name: missing\n    path: %q\n    version: 1.0.0\n",
			filepath.ToSlash(missing)))
		out := filepath.Join(env.dir, "missing-report.json")
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"-config", cfgPath,
			"-account", "default/terminal/local",
			"-out", out,
		}, &stdout, &stderr)
		if code != exitError {
			t.Fatalf("run code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
		}
		if !strings.Contains(stderr.String(), "missing") || !strings.Contains(stderr.String(), "missing.wasm") {
			t.Fatalf("stderr = %q, want plugin name and path", stderr.String())
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("failed run still wrote report: %v", err)
		}
	})

	t.Run("trust policy lockfile unreadable", func(t *testing.T) {
		env := newTestEnv(t)
		at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		env.record(t, pingDelivery("r-1", at))
		missingLock := filepath.Join(env.dir, "missing.lock")
		cfgPath := env.configWith(t, fmt.Sprintf(
			"plugins:\n  trust:\n    lockfile: %q\n",
			filepath.ToSlash(missingLock)))
		out := filepath.Join(env.dir, "trust-report.json")
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"-config", cfgPath,
			"-account", "default/terminal/local",
			"-out", out,
		}, &stdout, &stderr)
		if code != exitError {
			t.Fatalf("run code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
		}
		if !strings.Contains(stderr.String(), "lockfile") {
			t.Fatalf("stderr = %q, want trust lockfile error", stderr.String())
		}
	})

	t.Run("unsigned external plugin rejected by trust policy", func(t *testing.T) {
		env := newTestEnv(t)
		at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		env.record(t, pingDelivery("r-1", at))
		wasmPath := filepath.Join(env.dir, "dummy.wasm")
		if err := os.WriteFile(wasmPath, []byte("not wasm"), 0o600); err != nil {
			t.Fatalf("WriteFile wasm: %v", err)
		}
		lockPath := filepath.Join(env.dir, "plugin.lock")
		if err := trust.SaveLockfile(lockPath, trust.NewLockfile()); err != nil {
			t.Fatalf("SaveLockfile: %v", err)
		}
		cfgPath := env.configWith(t, fmt.Sprintf(
			"external_plugins:\n  - name: unsigned\n    path: %q\n    version: 1.0.0\nplugins:\n  trust:\n    lockfile: %q\n",
			filepath.ToSlash(wasmPath), filepath.ToSlash(lockPath)))
		out := filepath.Join(env.dir, "unsigned-report.json")
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"-config", cfgPath,
			"-account", "default/terminal/local",
			"-out", out,
		}, &stdout, &stderr)
		if code != exitError {
			t.Fatalf("run code = %d, want %d (stderr: %s)", code, exitError, stderr.String())
		}
		if !strings.Contains(stderr.String(), "unsigned") || !strings.Contains(stderr.String(), "lockfile") {
			t.Fatalf("stderr = %q, want unsigned/lockfile trust error", stderr.String())
		}
	})
}

// #345：--version 与回放报告都必须暴露 distribution_version 与 framework_version。
func TestReplayVersionFlag(t *testing.T) {
	oldVersion, oldDistribution, oldFramework := version, distributionVersion, frameworkVersion
	oldCommit, oldDate := commit, date
	t.Cleanup(func() {
		version, distributionVersion, frameworkVersion = oldVersion, oldDistribution, oldFramework
		commit, date = oldCommit, oldDate
	})

	version = "dev"
	distributionVersion = "2.0.1"
	frameworkVersion = "v2.0.0"
	commit = "abc1234"
	date = "2026-12-13T00:00:00Z"

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--version"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("--version code = %d (stderr: %s)", code, stderr.String())
	}
	want := "remilia-replay distribution_version=2.0.1 framework_version=v2.0.0 commit=abc1234 built=2026-12-13T00:00:00Z"
	if got := strings.TrimSpace(stdout.String()); got != want {
		t.Fatalf("--version = %q, want %q", got, want)
	}

	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-1", at))
	out := filepath.Join(env.dir, "versioned-report.json")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{
		"-config", env.configPath,
		"-account", "default/terminal/local",
		"-out", out,
	}, &stdout, &stderr); code != exitOK {
		t.Fatalf("run code = %d (stderr: %s)", code, stderr.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile report: %v", err)
	}
	report, err := replay.ParseReport(raw)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if report.DistributionVersion != "2.0.1" || report.FrameworkVersion != "v2.0.0" {
		t.Fatalf("report versions = %q/%q", report.DistributionVersion, report.FrameworkVersion)
	}
	var fields map[string]any
	if err := jsonx.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode raw report: %v", err)
	}
	if fields["distribution_version"] != "2.0.1" || fields["framework_version"] != "v2.0.0" {
		t.Fatalf("raw report versions = %v/%v", fields["distribution_version"], fields["framework_version"])
	}
}

func containsString(list []string, target string) bool {
	return slices.Contains(list, target)
}

func readReport(t *testing.T, path string) *replay.Report {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	r, err := replay.ParseReport(data)
	if err != nil {
		t.Fatalf("ParseReport %s: %v", path, err)
	}
	return r
}

func readDiff(t *testing.T, path string) *replay.DiffReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	var d replay.DiffReport
	if err := jsonx.Unmarshal(data, &d); err != nil {
		t.Fatalf("diff decode: %v", err)
	}
	return &d
}
