package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/cassette"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func transportRaw(text string) transport.RawEvent {
	return transport.RawEvent{Payload: []byte(text)}
}

type deterministicProbe struct {
	mu    sync.Mutex
	jobs  []string
	timer error
}

func (p *deterministicProbe) addJob(s string) {
	p.mu.Lock()
	p.jobs = append(p.jobs, s)
	p.mu.Unlock()
}

func deterministicProbeRegistry(t *testing.T, probe *deterministicProbe, fetch bool) *plugin.Registry {
	t.Helper()
	reg := plugin.NewRegistry()
	err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "detprobe", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				if pctx.Scheduler != nil {
					if err := pctx.Scheduler.After("detprobe/job", 30*time.Second, func(context.Context) error {
						if probe.timer != nil {
							return probe.timer
						}
						id := pctx.NewID("job")
						at := pctx.Now().UTC().Format(time.RFC3339)
						probe.addJob(id + "@" + at)
						return pctx.Emitter.Emit(context.Background(), effect.Effect{
							ID:       id,
							DedupKey: "detprobe/job/" + id,
							Action:   effect.ActionSend,
							Chat:     event.Chat{ID: "scheduled-chat"},
							Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "job:" + id + ":" + at}}},
						})
					}); err != nil {
						return nil, err
					}
				}
				pctx.Engine.OnCommand(event.KindGroupMessage, "probe").ID("detprobe/probe").Handle(func(c *engine.Context) error {
					text := fmt.Sprintf("now=%s id=%s roll=%d rnd=%.6f",
						c.Now().UTC().Format(time.RFC3339), c.NewID("evt"), c.RandIntN(1000000), c.RandFloat64())
					return c.Reply(event.Segment{Type: event.SegmentText, Text: text})
				})
				if fetch {
					pctx.Engine.OnCommand(event.KindGroupMessage, "fetch").ID("detprobe/fetch").Handle(func(c *engine.Context) error {
						client := pctx.HTTPClient("http")
						if client == nil {
							return errors.New("no http client injected")
						}
						resp, err := client.Get("https://example.invalid/data?token=super-secret-query-token")
						if resp != nil {
							_ = resp.Body.Close()
						}
						if err == nil {
							return errors.New("guard unexpectedly allowed external call")
						}
						if !errors.Is(err, cassette.ErrUnrecorded) {
							return fmt.Errorf("unexpected external call error: %w", err)
						}
						if strings.Contains(err.Error(), "super-secret-query-token") {
							return errors.New("unrecorded error leaked token")
						}
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "blocked"})
					})
				}
				return struct{}{}, nil
			},
		}
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

func deterministicFixture(t *testing.T, probe *deterministicProbe, fetch bool) (Options, time.Time) {
	t.Helper()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	opts := testOptions(t)
	opts.Deps = app.Deps{Registry: deterministicProbeRegistry(t, probe, fetch), Logger: slog.Default()}
	opts.From = start
	opts.To = start.Add(2 * time.Minute)
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transportRaw("/probe"), ReceivedAt: start},
		{Receipt: "r-2", Seq: 2, Raw: transportRaw("/probe"), ReceivedAt: start.Add(time.Minute)},
	}
	opts.Deterministic = true
	opts.Seed = 42
	opts.VirtualStart = start
	opts.VirtualEnd = start.Add(2 * time.Minute)
	return opts, start
}

func TestRunDeterministicReportIsByteIdenticalAcrossRunsAndTimezones(t *testing.T) {
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })

	probe := &deterministicProbe{}
	opts, start := deterministicFixture(t, probe, false)
	opts.Deterministic = true
	opts.Seed = 42
	time.Local = time.FixedZone("A", 8*3600)
	first, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run first: %v", err)
	}
	time.Local = time.FixedZone("B", -5*3600)
	probe2 := &deterministicProbe{}
	opts.Deps = app.Deps{Registry: deterministicProbeRegistry(t, probe2, false), Logger: slog.Default()}
	second, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run second: %v", err)
	}
	rawFirst, err := MarshalReport(first)
	if err != nil {
		t.Fatalf("MarshalReport first: %v", err)
	}
	rawSecond, err := MarshalReport(second)
	if err != nil {
		t.Fatalf("MarshalReport second: %v", err)
	}
	if !bytes.Equal(rawFirst, rawSecond) {
		t.Fatalf("deterministic reports differ:\n%s\n%s", rawFirst, rawSecond)
	}
	if first.Determinism == nil || !first.Determinism.Enabled || first.Determinism.Seed != "42" ||
		!first.Determinism.VirtualClock || !first.Determinism.Normalized {
		t.Fatalf("determinism metadata = %+v", first.Determinism)
	}
	if !first.Determinism.VirtualStart.Equal(start) || !first.Determinism.VirtualEnd.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("determinism window = %+v", first.Determinism)
	}
	if !first.GeneratedAt.Equal(start.Add(2 * time.Minute)) {
		t.Fatalf("generated_at = %v, want virtual end", first.GeneratedAt)
	}
	if first.Summary.DurationMS != 0 {
		t.Fatalf("duration_ms = %d, want 0", first.Summary.DurationMS)
	}
	for i, ev := range first.Events {
		if ev.LatencyMS != 0 {
			t.Fatalf("event %d latency_ms = %d", i, ev.LatencyMS)
		}
		if ev.OccurredAt.Location() != time.UTC || ev.ReceivedAt.Location() != time.UTC {
			t.Fatalf("event %d times not normalized UTC: %+v", i, ev)
		}
	}
	if first.Summary.Events != 2 || first.Summary.Effects != 2 || first.Summary.Errors != 0 {
		t.Fatalf("summary = %+v", first.Summary)
	}
	if len(first.ScheduledEffects) != 1 || first.Summary.ScheduledEffects != 1 {
		t.Fatalf("scheduled effects = %+v summary=%+v", first.ScheduledEffects, first.Summary)
	}
	if !first.ScheduledEffects[0].At.Equal(start.Add(30 * time.Second)) {
		t.Fatalf("scheduled effect at = %v, want virtual +30s", first.ScheduledEffects[0].At)
	}
	if len(probe.jobs) != 1 || len(probe2.jobs) != 1 || probe.jobs[0] != probe2.jobs[0] {
		t.Fatalf("scheduled job ids not reproducible: %v / %v", probe.jobs, probe2.jobs)
	}
	if len(first.Nondeterminism) == 0 {
		t.Fatal("deterministic report must explicitly list non-deterministic boundaries")
	}
	foundPlatform, foundSyscall := false, false
	for _, note := range first.Nondeterminism {
		switch note.Kind {
		case "platform_service":
			foundPlatform = true
		case "plugin_direct_syscall":
			foundSyscall = true
		}
	}
	if !foundPlatform || !foundSyscall {
		t.Fatalf("nondeterminism notes = %+v", first.Nondeterminism)
	}

	// 不同 seed 必须改变依赖随机/ID 的效果摘要。
	otherProbe := &deterministicProbe{}
	otherOpts := opts
	otherOpts.Seed = 43
	otherOpts.Deps = app.Deps{Registry: deterministicProbeRegistry(t, otherProbe, false), Logger: slog.Default()}
	other, err := Run(context.Background(), otherOpts)
	if err != nil {
		t.Fatalf("Run other seed: %v", err)
	}
	rawOther, err := MarshalReport(other)
	if err != nil {
		t.Fatalf("MarshalReport other: %v", err)
	}
	if bytes.Equal(rawFirst, rawOther) {
		t.Fatal("different seed produced identical report")
	}
	// 显式传入的延迟/耗时元数据不会被写入确定性报告。
	var decoded map[string]any
	if err := jsonx.Unmarshal(rawFirst, &decoded); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if _, ok := decoded["determinism"]; !ok {
		t.Fatalf("raw report missing determinism: %s", rawFirst)
	}
}

func TestRunLegacyReportRemainsCompatible(t *testing.T) {
	probe := &deterministicProbe{}
	opts, start := deterministicFixture(t, probe, false)
	opts.Deterministic = false
	opts.Now = func() time.Time { return start.Add(3 * time.Hour) }
	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run legacy: %v", err)
	}
	if report.Determinism != nil || report.Nondeterminism != nil || report.ScheduledEffects != nil {
		t.Fatalf("legacy report has deterministic fields: %+v", report)
	}
	if !report.GeneratedAt.Equal(start.Add(3 * time.Hour)) {
		t.Fatalf("legacy generated_at = %v", report.GeneratedAt)
	}
	if report.Summary.ScheduledEffects != 0 || len(report.Events) != 2 {
		t.Fatalf("legacy report summary = %+v", report.Summary)
	}
	raw, err := MarshalReport(report)
	if err != nil {
		t.Fatalf("MarshalReport: %v", err)
	}
	for _, key := range []string{`"determinism"`, `"nondeterminism"`, `"scheduled_effects"`} {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatalf("legacy report unexpectedly contains %s: %s", key, raw)
		}
	}
}

func TestRunDeterministicReportsUnrecordedExternalCallsWithoutSecrets(t *testing.T) {
	probe := &deterministicProbe{}
	opts, start := deterministicFixture(t, probe, true)
	opts.Historian = testHistorian{
		{Receipt: "r-fetch", Seq: 1, Raw: transportRaw("/fetch"), ReceivedAt: start},
	}
	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Summary.Errors != 0 || report.Summary.Handled != 1 {
		t.Fatalf("summary = %+v events=%+v", report.Summary, report.Events)
	}
	raw, err := MarshalReport(report)
	if err != nil {
		t.Fatalf("MarshalReport: %v", err)
	}
	if strings.Contains(string(raw), "super-secret-query-token") {
		t.Fatalf("report leaked external query token: %s", raw)
	}
	foundUnrecorded, foundGuard := false, false
	for _, note := range report.Nondeterminism {
		if note.Kind == "unrecorded_external_call" {
			foundUnrecorded = true
			if strings.Contains(note.Detail, "super-secret-query-token") {
				t.Fatalf("nondeterminism detail leaked token: %+v", note)
			}
		}
		if note.Kind == "external_http" {
			foundGuard = true
		}
	}
	if !foundUnrecorded || !foundGuard {
		t.Fatalf("nondeterminism notes = %+v", report.Nondeterminism)
	}
}

func TestRunDeterministicScheduledJobErrorsAreReported(t *testing.T) {
	probe := &deterministicProbe{timer: errors.New("scheduled boom")}
	opts, start := deterministicFixture(t, probe, false)
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transportRaw("/probe"), ReceivedAt: start},
	}
	report, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, note := range report.Nondeterminism {
		if note.Kind == "scheduled_job_error" && note.Count == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("scheduled job error not reported: %+v", report.Nondeterminism)
	}
}

func TestRunDeterministicCancellationReturnsErrorWithoutEffects(t *testing.T) {
	probe := &deterministicProbe{}
	opts, _ := deterministicFixture(t, probe, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run canceled = %v, want context.Canceled", err)
	}
}
