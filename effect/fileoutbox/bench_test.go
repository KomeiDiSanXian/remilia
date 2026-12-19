package fileoutbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
)

func benchOutboxEffect(index int) effect.Effect {
	key := fmt.Sprintf("bench-%d", index)
	return effect.Effect{
		ID:       key,
		DedupKey: key,
		ShardKey: "chat-bench",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat-bench"},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	}
}

func benchOutboxConfig(dir string, backlog int, compact bool) Config {
	cfg := Config{
		Dir:       dir,
		Workers:   1,
		QueueSize: max(1024, backlog+16),
		Send:      func(context.Context, effect.Effect) error { return nil },
	}
	if compact {
		cfg.DoneRetention = time.Nanosecond
		cfg.CompactMinBytes = 1
		cfg.CompactInterval = time.Nanosecond
	}
	return cfg
}

// prebuildPendingOutbox writes backlog effect frames into a fresh outbox log
// without starting workers (setup outside timer), then resets started so the
// benchmark measures Start+replay/drain of a real durable backlog.
func prebuildPendingOutbox(b *testing.B, dir string, backlog int, compact bool) *Outbox {
	b.Helper()
	ctx := context.Background()
	o, err := Open(ctx, benchOutboxConfig(dir, backlog, compact))
	if err != nil {
		b.Fatalf("Open prefill: %v", err)
	}
	o.mu.Lock()
	o.started = true
	o.mu.Unlock()
	for i := range backlog {
		if err := o.Enqueue(ctx, benchOutboxEffect(i)); err != nil {
			b.Fatalf("prefill Enqueue %d: %v", i, err)
		}
	}
	o.mu.Lock()
	o.started = false
	o.mu.Unlock()
	return o
}

// BenchmarkFileOutboxEnqueueDrain measures durable Enqueue->worker send->
// commit frame->WaitIdle per event with QueueSize intact and no backlog:
// 1 worker, no-op Send, b.TempDir isolation; ns/op/allocs, p99-ns tail.
func BenchmarkFileOutboxEnqueueDrain(b *testing.B) {
	ctx := context.Background()
	o, err := OpenAndStart(ctx, Config{
		Dir:       b.TempDir(),
		Workers:   1,
		QueueSize: 8,
		Send:      func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		b.Fatalf("OpenAndStart: %v", err)
	}
	defer func() { _ = o.Close(context.Background()) }()
	var recorder benchmetrics.Recorder
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		if err := o.Enqueue(ctx, benchOutboxEffect(i)); err != nil {
			b.Fatalf("Enqueue: %v", err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			b.Fatalf("WaitIdle: %v", err)
		}
		recorder.Add(time.Since(start))
	}
	b.StopTimer()
	b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
}

// BenchmarkFileOutboxBacklogDrain measures draining a pre-filled durable
// backlog (default backlog=16) per batch, with compaction off/on. Prefill and
// Close/file cleanup are excluded from the timer; custom ns/event and p99-batch
// report per-event drain cost and batch tail. Each iteration creates an
// isolated temp subdirectory.
func BenchmarkFileOutboxBacklogDrain(b *testing.B) {
	ctx := context.Background()
	const backlog = 16
	for _, compact := range []bool{false, true} {
		b.Run(fmt.Sprintf("compaction=%t/backlog=%d", compact, backlog), func(b *testing.B) {
			var recorder benchmetrics.Recorder
			var total time.Duration
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				dir := filepath.Join(b.TempDir(), fmt.Sprintf("iter-%d", i))
				o := prebuildPendingOutbox(b, dir, backlog, compact)
				b.StartTimer()
				start := time.Now()
				if err := o.Start(ctx); err != nil {
					b.Fatalf("Start: %v", err)
				}
				if err := o.WaitIdle(ctx); err != nil {
					b.Fatalf("WaitIdle: %v", err)
				}
				elapsed := time.Since(start)
				total += elapsed
				recorder.Add(elapsed)
				b.StopTimer()
				if err := o.Close(ctx); err != nil {
					b.Fatalf("Close: %v", err)
				}
				_ = os.RemoveAll(dir)
			}
			if b.N > 0 {
				b.ReportMetric(float64(total.Nanoseconds())/float64(b.N*backlog), "ns/event")
			}
			b.ReportMetric(float64(recorder.Summary().P99), "p99-batch-ns")
		})
	}
}

// BenchmarkFileOutboxRestartReplay measures restart recovery: a durable
// uncommitted backlog log is copied into a fresh directory (outside timer),
// then Open(load parse)+Start+WaitIdle replay/commit is measured. ns/event is
// per replayed event; prefill/cleanup are excluded.
func BenchmarkFileOutboxRestartReplay(b *testing.B) {
	ctx := context.Background()
	const backlog = 16
	templateDir := filepath.Join(b.TempDir(), "template")
	template := prebuildPendingOutbox(b, templateDir, backlog, false)
	if err := template.Close(ctx); err != nil {
		b.Fatalf("template Close: %v", err)
	}
	logBytes, err := os.ReadFile(filepath.Join(templateDir, "outbox.log"))
	if err != nil {
		b.Fatalf("read template log: %v", err)
	}
	var recorder benchmetrics.Recorder
	var total time.Duration
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := filepath.Join(b.TempDir(), fmt.Sprintf("replay-%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "outbox.log"), logBytes, 0o600); err != nil {
			b.Fatalf("write log: %v", err)
		}
		b.StartTimer()
		start := time.Now()
		o, err := Open(ctx, benchOutboxConfig(dir, backlog, false))
		if err != nil {
			b.Fatalf("Open replay: %v", err)
		}
		if err := o.Start(ctx); err != nil {
			b.Fatalf("Start: %v", err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			b.Fatalf("WaitIdle: %v", err)
		}
		elapsed := time.Since(start)
		total += elapsed
		recorder.Add(elapsed)
		b.StopTimer()
		if err := o.Close(ctx); err != nil {
			b.Fatalf("Close: %v", err)
		}
		_ = os.RemoveAll(dir)
	}
	if b.N > 0 {
		b.ReportMetric(float64(total.Nanoseconds())/float64(b.N*backlog), "ns/event")
	}
	b.ReportMetric(float64(recorder.Summary().P99), "p99-batch-ns")
}
