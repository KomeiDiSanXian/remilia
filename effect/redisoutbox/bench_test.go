package redisoutbox

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/benchmetrics"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

func benchOutbox(b *testing.B, workers, backlog int, fair bool) (*Outbox, *redis.Client, identity.AccountRef) {
	b.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		b.Skip("REDIS_URL not set; skipping Redis outbox benchmark (configure Redis service)")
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
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(b, "bench-outbox-")}
	cfg := Config{
		Account:        account,
		Client:         client,
		Workers:        workers,
		PollInterval:   2 * time.Millisecond,
		ShardQueueSize: int64(max(64, backlog+16)),
		SendTimeout:    5 * time.Second,
		Send:           func(context.Context, effect.Effect) error { return nil },
	}
	if fair {
		cfg.Fair = &qos.ShardPolicy{DefaultWeight: 1, MaxBatch: max(1, backlog)}
	}
	o, err := Open(context.Background(), cfg)
	if err != nil {
		_ = client.Close()
		b.Fatalf("Open: %v", err)
	}
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		_ = client.Close()
		b.Fatalf("Start: %v", err)
	}
	b.Cleanup(func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		_ = o.Close(cleanupCtx)
		iter := client.Scan(cleanupCtx, 0, o.prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return o, client, account
}

func benchOutboxEffect(account identity.AccountRef, shard int, index int) effect.Effect {
	key := fmt.Sprintf("bench-%d-%d", shard, index)
	return effect.Effect{
		ID:       key,
		DedupKey: key,
		ShardKey: effect.MakeShardKey(account, fmt.Sprintf("shard-%d", shard)),
		Epoch:    1,
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: fmt.Sprintf("shard-%d", shard)},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	}
}

// BenchmarkRedisOutboxEnqueueWaitIdle requires REDIS_URL. Measures one
// Enqueue -> WaitIdle roundtrip (Redis durable LIST/HASH append + dispatcher/
// worker drain + commit) across 1 or 8 shards; ns/op/allocs and p99-ns.
func BenchmarkRedisOutboxEnqueueWaitIdle(b *testing.B) {
	ctx := context.Background()
	for _, shards := range []int{1, 8} {
		b.Run(fmt.Sprintf("shards=%d", shards), func(b *testing.B) {
			o, _, account := benchOutbox(b, 4, 1, false)
			var recorder benchmetrics.Recorder
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				eff := benchOutboxEffect(account, i%shards, i)
				start := time.Now()
				if err := o.Enqueue(ctx, eff); err != nil {
					b.Fatalf("Enqueue: %v", err)
				}
				if err := o.WaitIdle(ctx); err != nil {
					b.Fatalf("WaitIdle: %v", err)
				}
				recorder.Add(time.Since(start))
			}
			b.StopTimer()
			b.ReportMetric(float64(recorder.Summary().P99), "p99-ns")
		})
	}
}

// BenchmarkRedisOutboxBacklogDrain requires REDIS_URL. Enqueues a batch of 8
// effects spread over 4 shards (fair SWRR scheduler enabled), then WaitIdle
// drains the backlog; reports per-batch ns/op and custom ns/event and p99.
func BenchmarkRedisOutboxBacklogDrain(b *testing.B) {
	ctx := context.Background()
	const batch = 8
	const shards = 4
	o, _, account := benchOutbox(b, 4, batch, true)
	var recorder benchmetrics.Recorder
	var total time.Duration
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		effects := make([]effect.Effect, batch)
		for j := range batch {
			effects[j] = benchOutboxEffect(account, j%shards, i*batch+j)
		}
		b.StartTimer()
		start := time.Now()
		for _, eff := range effects {
			if err := o.Enqueue(ctx, eff); err != nil {
				b.Fatalf("Enqueue: %v", err)
			}
		}
		if err := o.WaitIdle(ctx); err != nil {
			b.Fatalf("WaitIdle: %v", err)
		}
		elapsed := time.Since(start)
		total += elapsed
		recorder.Add(elapsed)
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(total.Nanoseconds())/float64(b.N*batch), "ns/event")
	}
	b.ReportMetric(float64(recorder.Summary().P99), "p99-batch-ns")
}
