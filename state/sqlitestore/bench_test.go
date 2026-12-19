package sqlitestore

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const sqliteBenchWorkers = 16

func openBenchSQLite(b *testing.B) *Store {
	b.Helper()
	s, err := Open(Config{Path: filepath.Join(b.TempDir(), "state.db")})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	return s
}

func prefillSQLite(b *testing.B, s *Store, n int) {
	b.Helper()
	ctx := context.Background()
	value := []byte("value-0123456789")
	for i := range n {
		if err := s.Put(ctx, "bench", fmt.Sprintf("key:%06d", i), value); err != nil {
			b.Fatalf("prefill Put: %v", err)
		}
	}
	for i := range sqliteBenchWorkers {
		if err := s.Put(ctx, "worker", fmt.Sprintf("worker-%02d", i), []byte("0")); err != nil {
			b.Fatalf("prefill worker Put: %v", err)
		}
		if err := s.Put(ctx, "cas", fmt.Sprintf("worker-%02d", i), []byte("0")); err != nil {
			b.Fatalf("prefill cas Put: %v", err)
		}
		if err := s.Put(ctx, "cas-ttl", fmt.Sprintf("worker-%02d", i), []byte("0")); err != nil {
			b.Fatalf("prefill cas-ttl Put: %v", err)
		}
	}
	for i := range 100 {
		if err := s.Put(ctx, "list", fmt.Sprintf("item:%03d", i), value); err != nil {
			b.Fatalf("prefill list Put: %v", err)
		}
	}
}

// BenchmarkSQLiteOperations measures single-goroutine Put/Get/CAS/
// CASWithTTL/List on a pre-filled 1000-row state table (prefill outside
// timer). ns/op/allocs are reported; b.TempDir isolation with Cleanup close.
func BenchmarkSQLiteOperations(b *testing.B) {
	ctx := context.Background()
	b.Run("Put", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		value := []byte("value-0123456789")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := s.Put(ctx, "bench", "key:000000", value); err != nil {
				b.Fatalf("Put: %v", err)
			}
		}
	})
	b.Run("Get", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := s.Get(ctx, "bench", "key:000000"); err != nil {
				b.Fatalf("Get: %v", err)
			}
		}
	})
	b.Run("CAS", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		if err := s.Put(ctx, "bench", "cas-hot", []byte("0")); err != nil {
			b.Fatalf("prefill CAS key: %v", err)
		}
		current, next := []byte("0"), []byte("1")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			old, newValue := current, next
			if i%2 == 1 {
				old, newValue = next, current
			}
			ok, err := s.CAS(ctx, "bench", "cas-hot", old, newValue)
			if err != nil || !ok {
				b.Fatalf("CAS = %v, %v", ok, err)
			}
		}
	})
	b.Run("CASWithTTL", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		if err := s.Put(ctx, "bench", "cas-ttl-hot", []byte("0")); err != nil {
			b.Fatalf("prefill CASWithTTL key: %v", err)
		}
		current, next := []byte("0"), []byte("1")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			old, newValue := current, next
			if i%2 == 1 {
				old, newValue = next, current
			}
			ok, err := s.CASWithTTL(ctx, "bench", "cas-ttl-hot", old, newValue, time.Hour)
			if err != nil || !ok {
				b.Fatalf("CASWithTTL = %v, %v", ok, err)
			}
		}
	})
	b.Run("List", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			items, err := s.List(ctx, "list", "item:", 10)
			if err != nil {
				b.Fatalf("List: %v", err)
			}
			if len(items) != 10 {
				b.Fatalf("List len = %d, want 10", len(items))
			}
		}
	})
}

func runSQLiteConcurrent(b *testing.B, fn func(worker int, i int) error) {
	b.Helper()
	var next atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, sqliteBenchWorkers)
	b.ReportAllocs()
	b.ResetTimer()
	for worker := range sqliteBenchWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= b.N {
					return
				}
				if err := fn(worker, i); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		}(worker)
	}
	wg.Wait()
	b.StopTimer()
	select {
	case err := <-errCh:
		b.Fatalf("concurrent op: %v", err)
	default:
	}
	b.ReportMetric(float64(sqliteBenchWorkers), "workers")
}

// BenchmarkSQLiteConcurrent measures Put/Get/CAS/CASWithTTL/List under 16
// concurrent goroutines sharing one SQLite store (single connection; serialized
// by database/sql). Each worker owns distinct keys to exercise interleaving
// without CAS-retry failures; prefill/setup is outside the timer.
func BenchmarkSQLiteConcurrent(b *testing.B) {
	ctx := context.Background()
	b.Run("Put", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		value := []byte("value-0123456789")
		runSQLiteConcurrent(b, func(worker, _ int) error {
			return s.Put(ctx, "worker", fmt.Sprintf("worker-%02d", worker), value)
		})
	})
	b.Run("Get", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		runSQLiteConcurrent(b, func(worker, _ int) error {
			_, err := s.Get(ctx, "worker", fmt.Sprintf("worker-%02d", worker))
			return err
		})
	})
	b.Run("CAS", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		current := make([][]byte, sqliteBenchWorkers)
		next := make([][]byte, sqliteBenchWorkers)
		ops := make([]int, sqliteBenchWorkers)
		for i := range sqliteBenchWorkers {
			current[i] = []byte("0")
			next[i] = []byte("1")
		}
		runSQLiteConcurrent(b, func(worker, _ int) error {
			seq := ops[worker]
			ops[worker]++
			old, newValue := current[worker], next[worker]
			if seq%2 == 1 {
				old, newValue = next[worker], current[worker]
			}
			ok, err := s.CAS(ctx, "cas", fmt.Sprintf("worker-%02d", worker), old, newValue)
			if err == nil && !ok {
				return fmt.Errorf("CAS conflict for worker %d", worker)
			}
			return err
		})
	})
	b.Run("CASWithTTL", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		current := make([][]byte, sqliteBenchWorkers)
		next := make([][]byte, sqliteBenchWorkers)
		ops := make([]int, sqliteBenchWorkers)
		for i := range sqliteBenchWorkers {
			current[i] = []byte("0")
			next[i] = []byte("1")
		}
		runSQLiteConcurrent(b, func(worker, _ int) error {
			seq := ops[worker]
			ops[worker]++
			old, newValue := current[worker], next[worker]
			if seq%2 == 1 {
				old, newValue = next[worker], current[worker]
			}
			ok, err := s.CASWithTTL(ctx, "cas-ttl", fmt.Sprintf("worker-%02d", worker), old, newValue, time.Hour)
			if err == nil && !ok {
				return fmt.Errorf("CASWithTTL conflict for worker %d", worker)
			}
			return err
		})
	})
	b.Run("List", func(b *testing.B) {
		s := openBenchSQLite(b)
		prefillSQLite(b, s, 1000)
		runSQLiteConcurrent(b, func(worker, _ int) error {
			items, err := s.List(ctx, "list", "item:", 10)
			if err != nil {
				return err
			}
			if len(items) != 10 {
				return fmt.Errorf("List len = %d, want 10", len(items))
			}
			return nil
		})
	})
}
