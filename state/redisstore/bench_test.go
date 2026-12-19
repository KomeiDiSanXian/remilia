package redisstore

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

func benchStore(b *testing.B) (*Store, *redis.Client) {
	b.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		b.Skip("REDIS_URL not set; skipping Redis state benchmark (configure Redis service)")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		b.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		b.Fatalf("Ping Redis: %v", err)
	}
	prefix := testutil.UniqueName(b, "bench:state:") + ":"
	s, err := Open(context.Background(), Config{Client: client, Prefix: prefix})
	if err != nil {
		_ = client.Close()
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return s, client
}

// BenchmarkRedisStoreOperations requires REDIS_URL. Covers Put/Get/CAS/
// CASWithTTL/List on one goroutine with a unique per-benchmark Redis prefix
// cleaned via b.Cleanup. List prefill (100 keys) is outside the timer;
// ns/op/allocs and p99-ns are reported.
func BenchmarkRedisStoreOperations(b *testing.B) {
	ctx := context.Background()
	value := []byte("value-0123456789")
	b.Run("Put", func(b *testing.B) {
		s, _ := benchStore(b)
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			if err := s.Put(ctx, "bench", "hot", value); err != nil {
				b.Fatalf("Put: %v", err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
	b.Run("Get", func(b *testing.B) {
		s, _ := benchStore(b)
		if err := s.Put(ctx, "bench", "hot", value); err != nil {
			b.Fatalf("prefill Put: %v", err)
		}
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			if _, err := s.Get(ctx, "bench", "hot"); err != nil {
				b.Fatalf("Get: %v", err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
	b.Run("CAS", func(b *testing.B) {
		s, _ := benchStore(b)
		if err := s.Put(ctx, "bench", "hot", []byte("0")); err != nil {
			b.Fatalf("prefill Put: %v", err)
		}
		current, next := []byte("0"), []byte("1")
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			old, newValue := current, next
			if i%2 == 1 {
				old, newValue = next, current
			}
			start := time.Now()
			ok, err := s.CAS(ctx, "bench", "hot", old, newValue)
			if err != nil || !ok {
				b.Fatalf("CAS = %v, %v", ok, err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
	b.Run("CASWithTTL", func(b *testing.B) {
		s, _ := benchStore(b)
		if err := s.Put(ctx, "bench", "hot", []byte("0")); err != nil {
			b.Fatalf("prefill Put: %v", err)
		}
		current, next := []byte("0"), []byte("1")
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			old, newValue := current, next
			if i%2 == 1 {
				old, newValue = next, current
			}
			start := time.Now()
			ok, err := s.CASWithTTL(ctx, "bench", "hot", old, newValue, time.Hour)
			if err != nil || !ok {
				b.Fatalf("CASWithTTL = %v, %v", ok, err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
	b.Run("List", func(b *testing.B) {
		s, _ := benchStore(b)
		for i := range 100 {
			if err := s.Put(ctx, "list", fmt.Sprintf("item:%03d", i), value); err != nil {
				b.Fatalf("prefill List Put: %v", err)
			}
		}
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			items, err := s.List(ctx, "list", "item:", 10)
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
	})
}
