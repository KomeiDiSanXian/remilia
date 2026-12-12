package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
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

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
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
