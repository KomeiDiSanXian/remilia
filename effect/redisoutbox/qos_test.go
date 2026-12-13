package redisoutbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

// TestFairSchedulingNoisyShardDoesNotStarve 覆盖 #241/#210：一个巨大积压的
// noisy shard 不能把其他 shard 推迟到整个积压之后。两个 shard 等权时，
// quiet 的 3 条效果应在 noisy 的 6 条之内完成。
func TestFairSchedulingNoisyShardDoesNotStarve(t *testing.T) {
	var mu sync.Mutex
	sent := make(map[string]int)
	o, _ := testOutbox(t, Config{
		Workers:      1,
		MaxAttempts:  3,
		PollInterval: 20 * time.Millisecond,
		Fair:         &qos.ShardPolicy{MaxBatch: 1},
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			sent[e.Chat.ID]++
			mu.Unlock()
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	enqueueN := func(shard string, n int) {
		for i := 0; i < n; i++ {
			if err := o.Enqueue(context.Background(), eff(o.cfg.Account, shard, shard+"-"+itoaN(i))); err != nil {
				t.Fatalf("Enqueue %s #%d: %v", shard, i, err)
			}
		}
	}
	enqueueN("noisy", 30)
	// 等 noisy 的积压真正开始消费，再注入 quiet；否则统计的是“quiet 还不存在
	// 时 noisy 已经发送”的部分，不能说明公平性。
	waitFor(t, "noisy backlog active", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sent["noisy"] >= 2
	})
	mu.Lock()
	noisyBefore := sent["noisy"]
	mu.Unlock()
	enqueueN("quiet", 3)
	waitFor(t, "quiet shard fully sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sent["quiet"] == 3
	})
	mu.Lock()
	noisyDelta := sent["noisy"] - noisyBefore
	mu.Unlock()
	// quiet 的 3 条与 noisy 交错：严格 1:1 时 delta 为 3；给调度/在途留出
	// 2 个 shard 的余量，仍远小于 30 的积压。
	if noisyDelta > 8 {
		t.Fatalf("noisy sent %d more effects while quiet drained 3, bound is 8", noisyDelta)
	}
}

// TestFairSchedulingBatchCapYields 覆盖两个独立契约（#241）：
//
//  1. 单个 shard 的一轮最多处理 max_batch 条记录（per-turn cap）；
//  2. 一个 shard 连续赢得多少“轮”由 SWRR 权重决定，而不是由 max_batch 决定。
//
// quiet 只有 1 条效果：它被服务后 shard 立即变空并被移出调度集合，因此之后
// 只剩 noisy 的轮次是正常行为，不是饥饿。用 onTurn 钩子观察每轮选中的 shard
// 和 batch，不依赖 worker/Send 的 goroutine 时序。
func TestFairSchedulingBatchCapYields(t *testing.T) {
	const batch = 2
	type turn struct {
		job       dispatchJob
		sentStart int
	}
	turns := make(chan turn, 128)
	var mu sync.Mutex
	sentTotal := 0
	sentQuiet := 0
	firstSend := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	o, _ := testOutbox(t, Config{
		Workers:      1,
		PollInterval: 20 * time.Millisecond,
		Fair:         &qos.ShardPolicy{MaxBatch: batch},
		onTurn: func(job dispatchJob) {
			mu.Lock()
			start := sentTotal
			mu.Unlock()
			turns <- turn{job: job, sentStart: start}
		},
		Send: func(_ context.Context, e effect.Effect) error {
			// 第一轮先停住，保证 quiet 在下一轮选择前已经 durable。
			once.Do(func() {
				close(firstSend)
				<-release
			})
			mu.Lock()
			sentTotal++
			if e.Chat.ID == "quiet" {
				sentQuiet++
			}
			mu.Unlock()
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i := 0; i < 10; i++ {
		if err := o.Enqueue(context.Background(), eff(o.cfg.Account, "noisy", "noisy-"+itoaN(i))); err != nil {
			t.Fatalf("Enqueue noisy #%d: %v", i, err)
		}
	}
	select {
	case <-firstSend:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first send")
	}
	// 第一轮仍在 Send 中；quiet 入队后对下一轮选择可见。
	if err := o.Enqueue(context.Background(), eff(o.cfg.Account, "quiet", "quiet-0")); err != nil {
		t.Fatalf("Enqueue quiet: %v", err)
	}
	close(release)

	shardName := func(key string) string {
		if i := strings.LastIndexByte(key, '/'); i >= 0 {
			return key[i+1:]
		}
		return key
	}
	shardNames := func(ts []turn) []string {
		names := make([]string, len(ts))
		for i, tr := range ts {
			names[i] = shardName(tr.job.shard)
		}
		return names
	}

	// 收集轮次，直到 quiet 被选中。此时可调度集合权重和 W=2（noisy+quiet），
	// quiet 最迟在第 2 次选择中出现（0-based index <= 2，含第一轮）。
	var got []turn
	deadline := time.After(5 * time.Second)
	for {
		select {
		case tr := <-turns:
			got = append(got, tr)
			if shardName(tr.job.shard) == "quiet" {
				goto collected
			}
		case <-deadline:
			t.Fatalf("timed out waiting for quiet turn; turns=%v", shardNames(got))
		}
	}
collected:
	quietIdx := len(got) - 1
	if quietIdx > 2 {
		t.Fatalf("quiet selected at turn %d, SWRR bound is 2 (turns=%v)", quietIdx, shardNames(got))
	}
	for _, tr := range got {
		if tr.job.batch != batch {
			t.Fatalf("turn %s batch = %d, want %d", shardName(tr.job.shard), tr.job.batch, batch)
		}
	}
	// 对已经结束的轮次，用下一轮开始时已发送数量计算本轮记录数。
	for i := 0; i < quietIdx; i++ {
		records := got[i+1].sentStart - got[i].sentStart
		if records > got[i].job.batch {
			t.Fatalf("turn %s sent %d records, batch cap is %d",
				shardName(got[i].job.shard), records, got[i].job.batch)
		}
		if shardName(got[i].job.shard) == "noisy" && records != batch {
			t.Fatalf("noisy turn %d sent %d records, want %d (turns=%v)",
				i, records, batch, shardNames(got))
		}
	}
	// quiet 的轮次只有 1 条效果，且不能超过 batch。
	waitFor(t, "quiet effect sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sentQuiet == 1
	})
	if sentQuiet > got[quietIdx].job.batch {
		t.Fatalf("quiet turn sent %d records, batch cap is %d", sentQuiet, got[quietIdx].job.batch)
	}
}

// TestDispatchPagesPastDelayedShardsFair 是 #210 回归测试在公平调度路径上的版本：
// 前排 shard 处于退避时，后面的新 shard 仍必须被派发。
func TestDispatchPagesPastDelayedShardsFair(t *testing.T) {
	var mu sync.Mutex
	sent := make(map[string]int)
	o, _ := testOutbox(t, Config{
		Workers:       1,
		MaxAttempts:   10,
		RetryDelay:    30 * time.Second,
		MaxRetryDelay: 30 * time.Second,
		PollInterval:  20 * time.Millisecond,
		Fair:          &qos.ShardPolicy{MaxBatch: 1},
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			sent[e.Chat.ID]++
			mu.Unlock()
			if e.Chat.ID == "a" || e.Chat.ID == "b" {
				return errors.New("platform down")
			}
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, shard := range []string{"a", "b"} {
		if err := o.Enqueue(context.Background(), eff(o.cfg.Account, shard, "d-"+shard)); err != nil {
			t.Fatalf("Enqueue %s: %v", shard, err)
		}
	}
	waitFor(t, "a/b retry backoff", func() bool {
		o.mu.Lock()
		delayed := len(o.delayed)
		o.mu.Unlock()
		return delayed == 2 && o.Stats().Retries >= 2
	})
	if err := o.Enqueue(context.Background(), eff(o.cfg.Account, "c", "d-c")); err != nil {
		t.Fatalf("Enqueue c: %v", err)
	}
	waitFor(t, "fresh shard c sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sent["c"] > 0
	})
}

// itoaN 是测试用的无依赖整数格式化。
func itoaN(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
