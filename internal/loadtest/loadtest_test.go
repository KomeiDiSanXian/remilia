package loadtest

// 回归/基线 #640, #641：性能审计负载、对等回放与持久化基准的确定性测试。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPlanEventsDeterministicCountsAndValidation(t *testing.T) {
	scenario := Scenario{
		Name:             "plan",
		Accounts:         2,
		ChatsPerAccount:  4,
		EventsPerAccount: 25,
		Workers:          4,
		QueueSize:        8,
		Backend:          BackendMemory,
		Seed:             42,
	}
	first, digest1 := planEvents(scenario)
	second, digest2 := planEvents(scenario)
	if digest1 != digest2 {
		t.Fatalf("plan digest differs for same seed: %s vs %s", digest1, digest2)
	}
	if len(first) != 50 || len(second) != 50 {
		t.Fatalf("plan counts = %d/%d, want 50", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("plan[%d] = %+v, want %+v", i, first[i], second[i])
		}
		if first[i].chat < 0 || first[i].chat >= scenario.ChatsPerAccount {
			t.Fatalf("plan[%d].chat = %d out of range", i, first[i].chat)
		}
		if first[i].seq < 0 || first[i].seq >= scenario.EventsPerAccount {
			t.Fatalf("plan[%d].seq = %d out of range", i, first[i].seq)
		}
	}
	// First event per account targets chat-0 so backlog scenarios always block.
	if first[0].chat != 0 || first[25].chat != 0 {
		t.Fatalf("first event chats = %d/%d, want 0", first[0].chat, first[25].chat)
	}
	changed := scenario
	changed.Seed++
	if _, digest3 := planEvents(changed); digest3 == digest1 {
		t.Fatal("different seed produced same plan digest")
	}

	invalid := []Scenario{
		{Accounts: 0, ChatsPerAccount: 1, EventsPerAccount: 1, Workers: 1, QueueSize: 1},
		{Accounts: 1, ChatsPerAccount: 0, EventsPerAccount: 1, Workers: 1, QueueSize: 1},
		{Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 0, Workers: 1, QueueSize: 1},
		{Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 1, OfferedPerSecond: -1, Workers: 1, QueueSize: 1},
		{Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 1, Workers: 0, QueueSize: 1},
		{Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 1, Workers: 1, QueueSize: 0},
		{Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 1, Workers: 1, QueueSize: 1, Backend: "bogus"},
	}
	for _, tc := range invalid {
		if err := tc.Validate(); err == nil {
			t.Fatalf("Validate(%+v) = nil, want error", tc)
		}
	}
	if err := scenario.Validate(); err != nil {
		t.Fatalf("valid scenario rejected: %v", err)
	}
}

func TestSummarizeLatencyAndDispatchBuckets(t *testing.T) {
	samples := []time.Duration{
		4 * time.Millisecond, 1 * time.Millisecond, 3 * time.Millisecond,
		2 * time.Millisecond, 10 * time.Millisecond,
	}
	summary := Summarize(samples)
	if summary.Count != 5 || summary.MinMs != 1 || summary.P50Ms != 3 ||
		summary.P95Ms != 10 || summary.P99Ms != 10 || summary.MaxMs != 10 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.MeanMs != 4 {
		t.Fatalf("mean = %v, want 4", summary.MeanMs)
	}
	if len(samples) != 5 || samples[0] != 4*time.Millisecond {
		t.Fatal("Summarize mutated input order")
	}
	if got := Summarize(nil); got.Count != 0 {
		t.Fatalf("empty summary = %+v", got)
	}

	// runtime.QueueWaitBuckets = {0.01,0.05,0.1,0.25,0.5,1,2.5,5,10,30,60}
	// cumulative buckets: 1 sample <= 10ms, 2 <= 50ms, 3 <= 100ms.
	buckets := []uint64{1, 2, 3, 3, 3, 3, 3, 3, 3, 3, 3}
	wait := SummarizeDispatchWait(3, 0.12, buckets, 0.09)
	if wait.Count != 3 || wait.MeanMs != 40 || wait.P50Ms != 50 ||
		wait.P95Ms != 100 || wait.P99Ms != 100 || wait.QueueAge != 0.09 {
		t.Fatalf("dispatch wait summary = %+v", wait)
	}
	if got := SummarizeDispatchWait(0, 0, nil, 0); got.Count != 0 {
		t.Fatalf("empty dispatch summary = %+v", got)
	}
}

func TestRunMemorySingleAndMultiAccount(t *testing.T) {
	tempRoot := t.TempDir()
	opts := Options{TempRoot: tempRoot}
	single := Scenario{
		Name: "single", Accounts: 1, ChatsPerAccount: 8, EventsPerAccount: 80,
		Workers: 4, QueueSize: 8, Backend: BackendMemory, Seed: 7,
	}
	report, err := RunWithOptions(context.Background(), single, opts)
	if err != nil {
		t.Fatalf("Run single: %v", err)
	}
	if report.Skipped || report.Error != "" {
		t.Fatalf("unexpected skips/error: %+v", report)
	}
	if report.EventsOffered != 80 || report.EventsHandled != 80 || report.EffectsSent != 80 {
		t.Fatalf("counts = offered:%d handled:%d effects:%d, want 80",
			report.EventsOffered, report.EventsHandled, report.EffectsSent)
	}
	if report.EndToEndLatency.Count != 80 || report.ThroughputPerSec <= 0 {
		t.Fatalf("latency/throughput = %+v / %v", report.EndToEndLatency, report.ThroughputPerSec)
	}
	if report.DispatchWait.Count != 80 {
		t.Fatalf("dispatch wait count = %d, want 80", report.DispatchWait.Count)
	}
	if report.Metadata.GoVersion == "" || report.Metadata.GOOS == "" || report.Metadata.GOARCH == "" {
		t.Fatalf("missing metadata: %+v", report.Metadata)
	}
	if report.PlanDigest == "" {
		t.Fatal("missing plan digest")
	}
	if report.RestartVerified {
		t.Fatal("memory backend should not claim restart verification")
	}

	// Same seed produces identical deterministic plan digest and counts.
	report2, err := RunWithOptions(context.Background(), single, opts)
	if err != nil {
		t.Fatalf("Run single repeat: %v", err)
	}
	if report2.PlanDigest != report.PlanDigest || report2.EventsHandled != report.EventsHandled {
		t.Fatalf("repeat mismatch: digest %s vs %s", report.PlanDigest, report2.PlanDigest)
	}

	multi := Scenario{
		Name: "multi", Accounts: 4, ChatsPerAccount: 4, EventsPerAccount: 40,
		Workers: 4, QueueSize: 8, Backend: BackendMemory, Seed: 9,
	}
	multiReport, err := RunWithOptions(context.Background(), multi, opts)
	if err != nil {
		t.Fatalf("Run multi: %v", err)
	}
	if multiReport.EventsOffered != 160 || multiReport.EventsHandled != 160 || multiReport.EffectsSent != 160 {
		t.Fatalf("multi counts = %+v, want 160", multiReport)
	}
	if multiReport.GoroutinesAfter > multiReport.GoroutinesBefore {
		t.Fatalf("goroutines leaked: before=%d after=%d", multiReport.GoroutinesBefore, multiReport.GoroutinesAfter)
	}
	entries, err := readDirNames(tempRoot)
	if err != nil {
		t.Fatalf("read temp root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("temp root not cleaned: %v", entries)
	}
}

func TestRunBacklogRecoveryAndPacedScenario(t *testing.T) {
	opts := Options{TempRoot: t.TempDir()}
	backlog := Scenario{
		Name: "backlog", Accounts: 1, ChatsPerAccount: 4, EventsPerAccount: 120,
		Workers: 4, QueueSize: 4, Backend: BackendMemory, Backlog: true, Seed: 11,
	}
	report, err := RunWithOptions(context.Background(), backlog, opts)
	if err != nil {
		t.Fatalf("Run backlog: %v", err)
	}
	if report.EventsHandled != 120 || report.EffectsSent != 120 {
		t.Fatalf("backlog counts = handled:%d effects:%d, want 120", report.EventsHandled, report.EffectsSent)
	}
	if report.BacklogPending <= 0 {
		t.Fatalf("backlog_pending_at_release = %d, want > 0 (blocked chat backlog)", report.BacklogPending)
	}
	// Windows timer resolution can quantize sub-millisecond pipeline drain to
	// 0ms; assert the metric is present/non-negative and the backlog was real.
	if report.RecoveryMs < 0 {
		t.Fatalf("recovery_ms = %v, want >= 0", report.RecoveryMs)
	}
	if report.EndToEndLatency.Count != 120 || report.DispatchWait.Count != 120 {
		t.Fatalf("latency counts = e2e:%d dispatch:%d, want 120",
			report.EndToEndLatency.Count, report.DispatchWait.Count)
	}

	// Paced scenario uses a low bounded rate; correctness/counts are asserted,
	// not wall-clock SLA (pacing itself takes ~25ms for 5 events at 200/s).
	paced := Scenario{
		Name: "paced", Accounts: 1, ChatsPerAccount: 2, EventsPerAccount: 5,
		OfferedPerSecond: 200, Workers: 2, QueueSize: 4, Backend: BackendMemory, Seed: 12,
	}
	pacedReport, err := RunWithOptions(context.Background(), paced, opts)
	if err != nil {
		t.Fatalf("Run paced: %v", err)
	}
	if pacedReport.EventsHandled != 5 || pacedReport.EffectsSent != 5 || pacedReport.ThroughputPerSec <= 0 {
		t.Fatalf("paced report = %+v", pacedReport)
	}
}

func TestRunPersistentWALAndFileOutboxRestartVerified(t *testing.T) {
	opts := Options{TempRoot: t.TempDir()}
	for _, backend := range []Backend{BackendWAL, BackendFileOutbox, BackendWALFileOutbox} {
		scenario := Scenario{
			Name: "persistent-" + string(backend), Accounts: 1, ChatsPerAccount: 2,
			EventsPerAccount: 8, Workers: 2, QueueSize: 4, Backend: backend, Seed: 13,
		}
		report, err := RunWithOptions(context.Background(), scenario, opts)
		if err != nil {
			t.Fatalf("Run %s: %v", backend, err)
		}
		if report.EventsHandled != 8 || report.EffectsSent != 8 {
			t.Fatalf("%s counts = %+v", backend, report)
		}
		if !report.RestartVerified {
			t.Fatalf("%s restart_verified = false, want true", backend)
		}
	}
}

func TestRunRedisBackendSkipsWithExplicitReason(t *testing.T) {
	t.Setenv("REDIS_URL", "")
	report, err := RunWithOptions(context.Background(), Scenario{
		Name: "redis", Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 4,
		Workers: 1, QueueSize: 2, Backend: BackendRedis, Seed: 14,
	}, Options{TempRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("skipped redis scenario returned error: %v", err)
	}
	if !report.Skipped || !strings.Contains(report.SkipReason, "REDIS_URL") {
		t.Fatalf("redis skip report = %+v", report)
	}
}

func TestRunInvalidAndCanceledContext(t *testing.T) {
	if _, err := RunWithOptions(context.Background(), Scenario{}, Options{}); err == nil {
		t.Fatal("invalid scenario returned nil error")
	} else if !strings.Contains(err.Error(), "accounts must be > 0") {
		t.Fatalf("invalid scenario error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := RunWithOptions(ctx, Scenario{
		Name: "canceled", Accounts: 1, ChatsPerAccount: 1, EventsPerAccount: 4,
		Workers: 1, QueueSize: 2, Backend: BackendMemory, Seed: 15,
	}, Options{TempRoot: t.TempDir()})
	if err == nil {
		t.Fatal("canceled context run returned nil error")
	}
}

func readDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}
