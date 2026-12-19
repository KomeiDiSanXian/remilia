package wal

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// BenchmarkWALAppendCommit measures the durable runtime spool path: each
// iteration appends a unique delivery (fsync) and advances the commit
// watermark via WAL.Commit (commit.json tmp+fsync+rename+dir sync). One
// goroutine, default WAL batch/fsync settings, b.TempDir isolation;
// ns/op is per durable append+commit, p99-ns is the per-iteration tail.
func BenchmarkWALAppendCommit(b *testing.B) {
	ctx := context.Background()
	w, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = w.Close() })
	var recorder benchmetrics.Recorder
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		receipt := fmt.Sprintf("append-commit-%d", i)
		start := time.Now()
		if _, err := w.Append(ctx, delivery(receipt)); err != nil {
			b.Fatalf("Append: %v", err)
		}
		if err := w.Commit(ctx, transport.Receipt(receipt)); err != nil {
			b.Fatalf("Commit: %v", err)
		}
		recorder.Add(time.Since(start))
	}
	b.StopTimer()
	summary := recorder.Summary()
	b.ReportMetric(float64(summary.P99), "p99-ns")
	if got := w.Stats().Pending; got != 0 {
		b.Fatalf("pending after append+commit loop = %d, want 0", got)
	}
}

// BenchmarkWALCommitDrain measures commit watermark drain from a pre-filled
// backlog (100/1000/10000 entries) outside the timer. Prefill uses 16
// concurrent Append workers to amortize fsync setup; then one goroutine commits
// unique receipts in sequence order. Each b.N iteration is one Commit; p99-ns
// is the commit tail; pending is remaining uncommitted backlog at measurement
// end (never treated as a correctness gate).
func BenchmarkWALCommitDrain(b *testing.B) {
	for _, backlog := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("backlog=%d", backlog), func(b *testing.B) {
			ctx := context.Background()
			w, err := Open(b.TempDir())
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer func() { _ = w.Close() }()
			n := max(backlog, b.N)
			receipts := make([]transport.Receipt, n)
			var next atomic.Int64
			var prefillWG sync.WaitGroup
			prefillErr := make(chan error, 16)
			for range 16 {
				prefillWG.Go(func() {
					for {
						idx := int(next.Add(1) - 1)
						if idx >= n {
							return
						}
						receipt := fmt.Sprintf("drain-%d-%d", backlog, idx)
						stored, err := w.Append(ctx, delivery(receipt))
						if err != nil {
							select {
							case prefillErr <- err:
							default:
							}
							return
						}
						receipts[stored.Seq-1] = transport.Receipt(receipt)
					}
				})
			}
			prefillWG.Wait()
			select {
			case err := <-prefillErr:
				b.Fatalf("prefill Append: %v", err)
			default:
			}
			var recorder benchmetrics.Recorder
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				receipt := receipts[i]
				if receipt == "" {
					b.Fatalf("empty prefill receipt at %d", i)
				}
				start := time.Now()
				if err := w.Commit(ctx, receipt); err != nil {
					b.Fatalf("Commit: %v", err)
				}
				recorder.Add(time.Since(start))
			}
			b.StopTimer()
			summary := recorder.Summary()
			b.ReportMetric(float64(summary.P99), "p99-ns")
			b.ReportMetric(float64(w.Stats().Pending), "pending")
		})
	}
}
