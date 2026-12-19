package filestore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func openPrefilledFilestore(b *testing.B, syncMode bool, n int) *Store {
	b.Helper()
	dir := filepath.Join(b.TempDir(), fmt.Sprintf("sync-%t-n-%d", syncMode, n))
	s, err := Open(Config{Dir: dir, Sync: &syncMode})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	ns, err := s.namespace("bench")
	if err != nil {
		b.Fatalf("namespace: %v", err)
	}
	value := []byte("value-0123456789")
	for i := range n {
		ns.entries[fmt.Sprintf("key:%06d", i)] = entry{Value: append([]byte(nil), value...)}
	}
	ns.dirty = true
	if err := s.save(ns); err != nil {
		b.Fatalf("prefill save: %v", err)
	}
	return s
}

// BenchmarkFilestoreOperations covers Put/Get/CAS/CASWithTTL/List with
// persistent fsync Sync=true and Sync=false at n=10/100/1000/10000 entries.
// Prefill is a single direct namespace snapshot outside the timer (setup is
// not measured). One goroutine, b.TempDir isolation, namespace state cached
// after prefill; ns/op includes whole-namespace JSON encode + atomic write
// (fsync for Sync=true), allocs/op from ReportAllocs, p99-ns per operation.
func BenchmarkFilestoreOperations(b *testing.B) {
	for _, syncMode := range []bool{false, true} {
		for _, n := range []int{10, 100, 1000, 10000} {
			name := fmt.Sprintf("sync=%t/n=%d", syncMode, n)
			b.Run(name+"/Put", func(b *testing.B) {
				s := openPrefilledFilestore(b, syncMode, n)
				ctx := context.Background()
				value := []byte("value-0123456789")
				var recorder benchmetrics.Recorder
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					if err := s.Put(ctx, "bench", "key:000000", value); err != nil {
						b.Fatalf("Put: %v", err)
					}
					recorder.Add(time.Since(start))
				}
				b.StopTimer()
				b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
				b.ReportMetric(float64(n), "entries")
			})
			b.Run(name+"/Get", func(b *testing.B) {
				s := openPrefilledFilestore(b, syncMode, n)
				ctx := context.Background()
				var recorder benchmetrics.Recorder
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					if _, err := s.Get(ctx, "bench", "key:000000"); err != nil {
						b.Fatalf("Get: %v", err)
					}
					recorder.Add(time.Since(start))
				}
				b.StopTimer()
				b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
				b.ReportMetric(float64(n), "entries")
			})
			b.Run(name+"/CAS", func(b *testing.B) {
				s := openPrefilledFilestore(b, syncMode, n)
				ctx := context.Background()
				current := []byte("value-0123456789")
				next := []byte("value-0123456780")
				var recorder benchmetrics.Recorder
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					old, newValue := current, next
					if i%2 == 1 {
						old, newValue = next, current
					}
					start := time.Now()
					ok, err := s.CAS(ctx, "bench", "key:000000", old, newValue)
					if err != nil {
						b.Fatalf("CAS: %v", err)
					}
					if !ok {
						b.Fatal("CAS unexpectedly failed")
					}
					recorder.Add(time.Since(start))
				}
				b.StopTimer()
				b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
				b.ReportMetric(float64(n), "entries")
			})
			b.Run(name+"/CASWithTTL", func(b *testing.B) {
				s := openPrefilledFilestore(b, syncMode, n)
				ctx := context.Background()
				current := []byte("value-0123456789")
				next := []byte("value-0123456780")
				var recorder benchmetrics.Recorder
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					old, newValue := current, next
					if i%2 == 1 {
						old, newValue = next, current
					}
					start := time.Now()
					ok, err := s.CASWithTTL(ctx, "bench", "key:000000", old, newValue, time.Hour)
					if err != nil {
						b.Fatalf("CASWithTTL: %v", err)
					}
					if !ok {
						b.Fatal("CASWithTTL unexpectedly failed")
					}
					recorder.Add(time.Since(start))
				}
				b.StopTimer()
				b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
				b.ReportMetric(float64(n), "entries")
			})
			b.Run(name+"/List", func(b *testing.B) {
				s := openPrefilledFilestore(b, syncMode, n)
				ctx := context.Background()
				var recorder benchmetrics.Recorder
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					items, err := s.List(ctx, "bench", "key:", 10)
					if err != nil {
						b.Fatalf("List: %v", err)
					}
					if len(items) != 10 {
						b.Fatalf("List len = %d, want 10", len(items))
					}
					recorder.Add(time.Since(start))
				}
				b.StopTimer()
				b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
				b.ReportMetric(float64(n), "entries")
			})
		}
	}
}

// Keep state imported in benchmark helper environment when running only
// compile-time checks.
var _ state.Store = (*Store)(nil)
