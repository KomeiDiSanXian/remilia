package redissent

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

func benchSentStore(b *testing.B) (*Store, *redis.Client) {
	b.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		b.Skip("REDIS_URL not set; skipping Redis sent benchmark (configure Redis service)")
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
	prefix := testutil.UniqueName(b, "bench:sent:") + ":"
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

// BenchmarkRedisSent requires REDIS_URL. Covers Mark+Seen and Seen(existing)
// with a unique prefix cleaned via b.Cleanup; ns/op/allocs and p99-ns.
func BenchmarkRedisSent(b *testing.B) {
	ctx := context.Background()
	b.Run("MarkSeen", func(b *testing.B) {
		s, _ := benchSentStore(b)
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			if err := s.Mark(ctx, "key", time.Minute); err != nil {
				b.Fatalf("Mark: %v", err)
			}
			seen, err := s.Seen(ctx, "key")
			if err != nil || !seen {
				b.Fatalf("Seen = %v, %v; want true, nil", seen, err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
	b.Run("SeenExisting", func(b *testing.B) {
		s, _ := benchSentStore(b)
		if err := s.Mark(ctx, "key", time.Minute); err != nil {
			b.Fatalf("prefill Mark: %v", err)
		}
		var recorder benchmetrics.Recorder
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			seen, err := s.Seen(ctx, "key")
			if err != nil || !seen {
				b.Fatalf("Seen = %v, %v; want true, nil", seen, err)
			}
			recorder.Add(time.Since(start))
		}
		b.StopTimer()
		b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
	})
}
