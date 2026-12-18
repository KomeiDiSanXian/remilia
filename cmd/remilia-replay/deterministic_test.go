package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/replay"
)

func TestReplayCLIDeterministicReportRepeatableAcrossRunsAndTimezones(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-det-1", at), pingDelivery("r-det-2", at.Add(time.Minute)))
	start := at.Add(-time.Hour).Format(time.RFC3339)
	end := at.Add(time.Hour).Format(time.RFC3339)

	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })
	runDet := func(zone string, out string) []byte {
		time.Local = time.FixedZone(zone, 8*3600)
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"-config", env.configPath,
			"-account", "default/terminal/local",
			"-deterministic", "-seed", "42",
			"-virtual-start", start,
			"-virtual-end", end,
			"-out", out,
		}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("run deterministic code = %d stderr=%s", code, stderr.String())
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("ReadFile %s: %v", out, err)
		}
		return data
	}
	first := runDet("ZoneA", filepath.Join(env.dir, "det1.json"))
	second := runDet("ZoneB", filepath.Join(env.dir, "det2.json"))
	if !bytes.Equal(first, second) {
		t.Fatalf("deterministic CLI reports differ:\n%s\n%s", first, second)
	}
	report, err := replay.ParseReport(first)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if report.Determinism == nil || report.Determinism.Seed != "42" || !report.Determinism.VirtualClock {
		t.Fatalf("determinism = %+v", report.Determinism)
	}
	if report.GeneratedAt.Format(time.RFC3339) != end {
		t.Fatalf("generated_at = %v, want virtual end %s", report.GeneratedAt, end)
	}
	if report.Summary.Events != 2 || report.Summary.Effects != 2 || report.Summary.DurationMS != 0 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	for i, ev := range report.Events {
		if ev.LatencyMS != 0 || ev.OccurredAt.Location() != time.UTC {
			t.Fatalf("event %d = %+v", i, ev)
		}
	}
	foundBoundary := false
	for _, note := range report.Nondeterminism {
		if note.Kind == "platform_service" {
			foundBoundary = true
		}
	}
	if !foundBoundary {
		t.Fatalf("nondeterminism notes = %+v", report.Nondeterminism)
	}

	// 确定性 baseline diff 的 generated_at 也来自虚拟时间，重复运行字节一致。
	diffOut1 := filepath.Join(env.dir, "diff1.json")
	diffOut2 := filepath.Join(env.dir, "diff2.json")
	runDiff := func(out string) []byte {
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"-config", env.configPath,
			"-account", "default/terminal/local",
			"-deterministic", "-seed", "42",
			"-virtual-start", start,
			"-virtual-end", end,
			"-baseline", filepath.Join(env.dir, "det1.json"),
			"-out", out,
		}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("diff code = %d stderr=%s", code, stderr.String())
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("ReadFile diff: %v", err)
		}
		return data
	}
	time.Local = time.FixedZone("DiffA", 3600)
	diff1 := runDiff(diffOut1)
	time.Local = time.FixedZone("DiffB", -3600)
	diff2 := runDiff(diffOut2)
	if !bytes.Equal(diff1, diff2) {
		t.Fatalf("deterministic diff differs:\n%s\n%s", diff1, diff2)
	}
	var diff map[string]any
	if err := jsonx.Unmarshal(diff1, &diff); err != nil {
		t.Fatalf("decode diff: %v", err)
	}
	if diff["generated_at"] != end {
		t.Fatalf("diff generated_at = %v, want %s", diff["generated_at"], end)
	}
}

func TestReplayCLIConfigReplayDefaultsAndLegacyCompatibility(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-config", at))
	vstart := at.Format(time.RFC3339)
	vend := at.Add(5 * time.Minute).Format(time.RFC3339)
	cfgPath := env.configWith(t, fmt.Sprintf(`replay:
  deterministic: true
  seed: 99
  virtual_start: %q
  virtual_end: %q
`, vstart, vend))
	out := filepath.Join(env.dir, "cfg-det.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-config", cfgPath, "-account", "default/terminal/local", "-out", out}, &stdout, &stderr); code != exitOK {
		t.Fatalf("config deterministic code = %d stderr=%s", code, stderr.String())
	}
	report := readReport(t, out)
	if report.Determinism == nil || report.Determinism.Seed != "99" || report.GeneratedAt.Format(time.RFC3339) != vend {
		t.Fatalf("config deterministic report = %+v determinism=%+v", report, report.Determinism)
	}

	// 未启用确定性时保持旧行为：无 determinism/nondeterminism 字段，生成时间来自墙钟。
	legacyOut := filepath.Join(env.dir, "legacy.json")
	if code := run([]string{"-config", env.configPath, "-account", "default/terminal/local", "-out", legacyOut}, &stdout, &stderr); code != exitOK {
		t.Fatalf("legacy code = %d stderr=%s", code, stderr.String())
	}
	raw, err := os.ReadFile(legacyOut)
	if err != nil {
		t.Fatalf("ReadFile legacy: %v", err)
	}
	for _, key := range []string{`"determinism"`, `"nondeterminism"`} {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatalf("legacy report included %s: %s", key, raw)
		}
	}
}

func TestReplayCLIDeterministicFlagsErrors(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-flags", at))
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantText string
	}{
		{
			name:     "invalid cassette mode",
			args:     []string{"-cassette-mode", "nope"},
			wantCode: exitUsage,
			wantText: "--cassette-mode",
		},
		{
			name:     "invalid cassette miss policy",
			args:     []string{"-cassette-miss", "nope"},
			wantCode: exitUsage,
			wantText: "--cassette-miss",
		},
		{
			name:     "reversed virtual bounds",
			args:     []string{"-virtual-start", "2026-12-02T00:00:00Z", "-virtual-end", "2026-12-01T00:00:00Z"},
			wantCode: exitUsage,
			wantText: "--virtual-end must not be before --virtual-start",
		},
		{
			name:     "cassette dir required",
			args:     []string{"-cassette-mode", "replay"},
			wantCode: exitUsage,
			wantText: "--cassette-dir is required",
		},
		{
			name:     "missing replay dir",
			args:     []string{"-cassette-mode", "replay", "-cassette-dir", filepath.Join(env.dir, "missing-cassettes")},
			wantCode: exitError,
			wantText: "cassette:",
		},
		{
			name:     "negative response limit",
			args:     []string{"-cassette-max-response-bytes", "-1"},
			wantCode: exitUsage,
			wantText: "--cassette-max-response-bytes",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.json")
			args := append([]string{
				"-config", env.configPath,
				"-account", "default/terminal/local",
				"-out", out,
			}, tc.args...)
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d stderr=%s", code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantText) {
				t.Fatalf("stderr = %q, want contains %q", stderr.String(), tc.wantText)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("error run wrote output: %v", err)
			}
		})
	}

	t.Run("invalid replay config rejected by loader", func(t *testing.T) {
		bad := env.configWith(t, `replay:
  cassette:
    mode: bogus
`)
		var stdout, stderr bytes.Buffer
		code := run([]string{"-config", bad, "-account", "default/terminal/local"}, &stdout, &stderr)
		if code != exitError || !strings.Contains(stderr.String(), "replay.cassette.mode") {
			t.Fatalf("code=%d stderr=%s", code, stderr.String())
		}
	})
}

func TestReplayCLISubscriptionVirtualSchedulerAndCassetteRecordReplay(t *testing.T) {
	var hits atomic.Int32
	body := "v1 feed body"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	env := newTestEnv(t)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env.record(t, pingDelivery("r-sub", at))
	cfgPath := env.configWith(t, fmt.Sprintf(`plugins:
  subscription:
    feeds:
      - name: news
        url: %q
        chat_id: "g1"
        group: true
        interval: 10s
        initial: true
`, server.URL))
	cassetteDir := filepath.Join(env.dir, "cassettes")
	start := at.Format(time.RFC3339)
	end := at.Add(15 * time.Second).Format(time.RFC3339)
	common := []string{
		"-config", cfgPath,
		"-account", "default/terminal/local",
		"-deterministic", "-seed", "7",
		"-virtual-start", start,
		"-virtual-end", end,
		"-cassette-dir", cassetteDir,
	}
	recordOut := filepath.Join(env.dir, "record.json")
	var stdout, stderr bytes.Buffer
	recordArgs := append(append([]string{}, common...), "-cassette-mode", "record", "-out", recordOut)
	if code := run(recordArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("record code = %d stderr=%s", code, stderr.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("record live hits = %d, want 1", hits.Load())
	}
	if _, err := os.Stat(filepath.Join(cassetteDir, "subscription.json")); err != nil {
		t.Fatalf("subscription cassette missing: %v", err)
	}
	recordReport := readReport(t, recordOut)
	if recordReport.Summary.Events != 1 || recordReport.Summary.ScheduledEffects != 1 || len(recordReport.ScheduledEffects) != 1 {
		t.Fatalf("record summary = %+v scheduled=%+v", recordReport.Summary, recordReport.ScheduledEffects)
	}
	if recordReport.Events[0].Effects[0].Action != "send" {
		t.Fatalf("ping event effects = %+v", recordReport.Events[0].Effects)
	}
	if recordReport.ScheduledEffects[0].At.IsZero() || recordReport.ScheduledEffects[0].At.Before(at) {
		t.Fatalf("scheduled effect time = %v", recordReport.ScheduledEffects[0].At)
	}

	// 关闭真实 server，回放必须只读磁带且报告字节一致。
	server.Close()
	replayOut := filepath.Join(env.dir, "replay.json")
	stdout.Reset()
	stderr.Reset()
	replayArgs := append(append([]string{}, common...), "-cassette-mode", "replay", "-out", replayOut)
	if code := run(replayArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("replay code = %d stderr=%s", code, stderr.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("replay hit live server: %d", hits.Load())
	}
	recordBytes, err := os.ReadFile(recordOut)
	if err != nil {
		t.Fatalf("ReadFile record: %v", err)
	}
	replayBytes, err := os.ReadFile(replayOut)
	if err != nil {
		t.Fatalf("ReadFile replay: %v", err)
	}
	if !bytes.Equal(recordBytes, replayBytes) {
		t.Fatalf("record/replay reports differ:\n%s\n%s", recordBytes, replayBytes)
	}
	// 记录阶段的非录制秘密/外部调用边界字段：确定性报告仍显式列出平台服务等边界。
	if len(recordReport.Nondeterminism) == 0 {
		t.Fatalf("missing nondeterminism entries")
	}
}
