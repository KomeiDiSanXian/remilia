package redisstream

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchSpool(b *testing.B) (*Spool, *redis.Client) {
	b.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		b.Skip("REDIS_URL not set; skipping Redis stream benchmark (configure Redis service)")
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
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(b, "bench-stream-")}
	s, err := Open(context.Background(), Config{Account: account, Client: client})
	if err != nil {
		_ = client.Close()
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		iter := client.Scan(cleanupCtx, 0, s.prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = s.Close()
		_ = client.Close()
	})
	return s, client
}

// BenchmarkRedisStreamAppendCommit requires REDIS_URL. One goroutine appends
// unique receipts (Append Lua script XADD+dedup) and advances commit watermark
// (Commit Lua script) per iteration; reports ns/op/allocs and p99-ns. Unique
// account namespace is removed via b.Cleanup.
func BenchmarkRedisStreamAppendCommit(b *testing.B) {
	ctx := context.Background()
	s, _ := benchSpool(b)
	delivery := transport.Delivery{Receipt: "r", Raw: transport.RawEvent{Payload: []byte("payload")}}
	var recorder benchmetrics.Recorder
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		delivery.Receipt = transport.Receipt(fmt.Sprintf("append-commit-%d", i))
		start := time.Now()
		if _, err := s.Append(ctx, delivery); err != nil {
			b.Fatalf("Append: %v", err)
		}
		if err := s.Commit(ctx, delivery.Receipt); err != nil {
			b.Fatalf("Commit: %v", err)
		}
		recorder.Add(time.Since(start))
	}
	b.StopTimer()
	b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
}

// BenchmarkRedisStreamRead requires REDIS_URL. Reads a 100-entry stream
// (prefilled outside timer) with Read(ctx,""), measuring decode/allocation
// per Read call; ns/op/allocs and p99-ns reported.
func BenchmarkRedisStreamRead(b *testing.B) {
	ctx := context.Background()
	s, _ := benchSpool(b)
	const entries = 100
	for i := range entries {
		if _, err := s.Append(ctx, transport.Delivery{
			Receipt: transport.Receipt(fmt.Sprintf("read-%d", i)),
			Raw:     transport.RawEvent{Payload: []byte("payload")},
		}); err != nil {
			b.Fatalf("prefill Append: %v", err)
		}
	}
	var recorder benchmetrics.Recorder
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		items, err := s.Read(ctx, "")
		if err != nil {
			b.Fatalf("Read: %v", err)
		}
		if len(items) != entries {
			b.Fatalf("Read len = %d, want %d", len(items), entries)
		}
		recorder.Add(time.Since(start))
	}
	b.StopTimer()
	b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
}
