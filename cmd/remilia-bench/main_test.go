package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/loadtest"
)

func TestRunSingleWritesMachineReadableReport(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "nested", "report.json")
	code := run([]string{
		"--suite", "single", "--name", "cli-test",
		"--accounts", "2", "--chats", "4", "--events", "12",
		"--workers", "2", "--queue-size", "4", "--backend", "memory",
		"--seed", "77", "--out", out,
	})
	if code != 0 {
		t.Fatalf("run exit = %d, want 0", code)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report loadtest.SuiteReport
	if err := jsonx.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.SchemaVersion != 1 || len(report.Reports) != 1 {
		t.Fatalf("suite report = %+v", report)
	}
	r := report.Reports[0]
	if r.Scenario.Name != "cli-test" || r.EventsOffered != 24 || r.EventsHandled != 24 || r.EffectsSent != 24 {
		t.Fatalf("report counts = %+v", r)
	}
	if report.Metadata.GoVersion == "" || r.Metadata.GOOS == "" || r.PlanDigest == "" {
		t.Fatalf("missing metadata/digest: suite=%+v report=%+v", report.Metadata, r)
	}
	if r.Skipped || r.Error != "" {
		t.Fatalf("unexpected skip/error: %+v", r)
	}
}

func TestRunRejectsInvalidSuiteAndScenario(t *testing.T) {
	if code := run([]string{"--suite", "bogus"}); code != 2 {
		t.Fatalf("bogus suite exit = %d, want 2", code)
	}
	if code := run([]string{"--suite", "single", "--accounts", "0"}); code != 2 {
		t.Fatalf("invalid scenario exit = %d, want 2", code)
	}
}

func TestRunSmokeSuiteOfflineSkipsRedisHonestly(t *testing.T) {
	t.Setenv("REDIS_URL", "")
	dir := t.TempDir()
	out := filepath.Join(dir, "smoke.json")
	if code := run([]string{"--suite", "smoke", "--out", out}); code != 0 {
		t.Fatalf("smoke suite exit = %d, want 0", code)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read smoke report: %v", err)
	}
	var report loadtest.SuiteReport
	if err := jsonx.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode smoke report: %v", err)
	}
	if len(report.Reports) != len(loadtest.SmokeScenarios()) {
		t.Fatalf("reports = %d, want %d", len(report.Reports), len(loadtest.SmokeScenarios()))
	}
	sawRedisSkip := false
	for _, r := range report.Reports {
		if r.Error != "" {
			t.Fatalf("smoke scenario %s error: %s", r.Scenario.Name, r.Error)
		}
		if r.Scenario.Backend == loadtest.BackendRedis {
			if !r.Skipped || r.SkipReason == "" {
				t.Fatalf("redis scenario must be explicitly skipped: %+v", r)
			}
			sawRedisSkip = true
			continue
		}
		if r.EventsHandled != r.Scenario.Accounts*r.Scenario.EventsPerAccount || r.EffectsSent != r.EventsHandled {
			t.Fatalf("smoke scenario %s counts = %+v", r.Scenario.Name, r)
		}
	}
	if !sawRedisSkip {
		t.Fatal("smoke suite did not include redis skip scenario")
	}
}
