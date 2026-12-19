package redisoutbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
)

func TestRedisOutboxBackpressureAndDuplicateAtFull(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	o, _ := testOutbox(t, Config{
		Workers:        1,
		ShardQueueSize: 1,
		PollInterval:   10 * time.Millisecond,
		Send: func(_ context.Context, e effect.Effect) error {
			if e.DedupKey == "effect:e1" {
				once.Do(func() { entered <- struct{}{} })
				<-release
			}
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e1 := eff(o.cfg.Account, "chat1", "e1")
	if err := o.Enqueue(ctx, e1); err != nil {
		t.Fatalf("Enqueue e1: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("send did not start")
	}
	e2 := eff(o.cfg.Account, "chat1", "e2")
	if err := o.Enqueue(ctx, e2); !errors.Is(err, effect.ErrBackpressure) {
		close(release)
		t.Fatalf("Enqueue over ShardQueueSize = %v, want ErrBackpressure", err)
	}
	// 已存在 receipt 的重复入队先命中 dedup，不因队列满被拒绝。
	if err := o.Enqueue(ctx, e1); err != nil {
		close(release)
		t.Fatalf("duplicate Enqueue at full queue = %v, want nil", err)
	}
	close(release)
	waitFor(t, "e1 committed", func() bool { return o.Stats().Committed == 1 })
	if got := o.Stats(); got.Enqueued != 1 || got.Deduped < 1 || got.Sent != 1 {
		t.Fatalf("Stats = %+v, want enqueued=1 deduped>=1 sent=1", got)
	}
	if err := o.Enqueue(ctx, e2); err != nil {
		t.Fatalf("Enqueue e2 after drain: %v", err)
	}
	waitFor(t, "e2 committed", func() bool { return o.Stats().Committed == 2 })
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRedisOutboxGCAndDLQMaxLen(t *testing.T) {
	ctx := context.Background()
	o, client := testOutbox(t, Config{DLQMaxLen: 1})
	// ghost active 成员没有对应 LIST：GC 必须删除 active 项。
	if err := client.ZAdd(ctx, o.prefix+"active", redis.Z{Score: 1, Member: "ghost"}).Err(); err != nil {
		t.Fatalf("ZAdd ghost: %v", err)
	}
	// 有 LIST 的 shard 必须保留（分数按队首 seq 重写）。
	if err := client.RPush(ctx, o.listKey("keep"), "1|effect:keep").Err(); err != nil {
		t.Fatalf("RPush keep: %v", err)
	}
	if err := client.ZAdd(ctx, o.prefix+"active", redis.Z{Score: 99, Member: "keep"}).Err(); err != nil {
		t.Fatalf("ZAdd keep: %v", err)
	}
	// 直接塞入超过 DLQMaxLen 的 DLQ 条目，GC 必须触发裁剪。
	const before = 200
	for i := range before {
		if err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: o.prefix + "dlq",
			Values: map[string]any{"dedup": fmt.Sprintf("d-%d", i), "shard": "s", "error": "e"},
		}).Err(); err != nil {
			t.Fatalf("XAdd dlq %d: %v", i, err)
		}
	}
	if err := o.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if _, err := client.ZScore(ctx, o.prefix+"active", "ghost").Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("ghost active member not removed: %v", err)
	}
	if score, err := client.ZScore(ctx, o.prefix+"active", "keep").Result(); err != nil || score != 1 {
		t.Fatalf("keep active score = %v, %v; want 1", score, err)
	}
	after, err := client.XLen(ctx, o.prefix+"dlq").Result()
	if err != nil {
		t.Fatalf("XLen: %v", err)
	}
	if after == 0 || after >= before {
		t.Fatalf("DLQ length after GC = %d, want trimmed below %d (and > 0)", after, before)
	}
}

func TestRedisOutboxDeadLetterPaginationAndRequeueCorruption(t *testing.T) {
	ctx := context.Background()
	o, client := testOutbox(t, Config{
		Workers:     1,
		MaxAttempts: 1,
		Send:        func(context.Context, effect.Effect) error { return errors.New("boom") },
	})
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const total = 5
	for i := range total {
		if err := o.Enqueue(ctx, eff(o.cfg.Account, "chat", fmt.Sprintf("dl-%d", i))); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	waitFor(t, "dead letters", func() bool { return o.Stats().DeadLettered == total })

	var all []DeadLetter
	from := ""
	for {
		page, err := o.DeadLetters(ctx, from, 2)
		if err != nil {
			t.Fatalf("DeadLetters(from=%q): %v", from, err)
		}
		if len(page) == 0 {
			break
		}
		if len(page) > 2 {
			t.Fatalf("DeadLetters page = %d, want <= 2", len(page))
		}
		all = append(all, page...)
		from = page[len(page)-1].StreamID
		if len(all) > total+1 {
			t.Fatal("DeadLetters pagination did not advance")
		}
	}
	if len(all) != total {
		t.Fatalf("paged dead letters = %d, want %d", len(all), total)
	}
	seen := map[string]bool{}
	for _, dl := range all {
		if dl.StreamID == "" || dl.DedupKey == "" || dl.ShardKey == "" || dl.Effect.DedupKey == "" {
			t.Fatalf("incomplete dead letter = %+v", dl)
		}
		if dl.DeadAt.IsZero() || dl.Attempts != 1 {
			t.Fatalf("dead letter metadata = %+v, want deadAt/attempts", dl)
		}
		if seen[dl.StreamID] {
			t.Fatalf("duplicate stream id in pagination: %s", dl.StreamID)
		}
		seen[dl.StreamID] = true
	}

	// 损坏/不完整 DLQ 条目：Requeue 必须报错，且不能删除原条目。
	validEffect := eff(o.cfg.Account, "chat", "corrupt")
	rawValid, err := jsonx.Marshal(validEffect)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	validJSON := string(rawValid)
	corruptEntries := []map[string]any{
		{"shard": eff(o.cfg.Account, "chat", "c1").ShardKey, "json": validJSON},                    // 缺 dedup
		{"dedup": "effect:c2", "json": validJSON},                                                  // 缺 shard
		{"dedup": "effect:c3", "shard": eff(o.cfg.Account, "chat", "c3").ShardKey},                 // 缺 json
		{"dedup": "effect:c4", "shard": eff(o.cfg.Account, "chat", "c4").ShardKey, "json": "{bad"}, // 非法 json
	}
	for i, values := range corruptEntries {
		id, err := client.XAdd(ctx, &redis.XAddArgs{
			Stream: o.prefix + "dlq",
			Values: values,
		}).Result()
		if err != nil {
			t.Fatalf("XAdd corrupt %d: %v", i, err)
		}
		before, err := client.XLen(ctx, o.prefix+"dlq").Result()
		if err != nil {
			t.Fatalf("XLen: %v", err)
		}
		if _, err := o.Requeue(ctx, id); err == nil {
			t.Fatalf("Requeue corrupt entry %d should fail", i)
		}
		after, err := client.XLen(ctx, o.prefix+"dlq").Result()
		if err != nil {
			t.Fatalf("XLen: %v", err)
		}
		if after != before {
			t.Fatalf("corrupt Requeue deleted entry %d: len %d -> %d", i, before, after)
		}
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRedisOutboxRecoversSendPanic(t *testing.T) {
	ctx := context.Background()
	errCh := make(chan error, 4)
	deadCh := make(chan error, 4)
	o, _ := testOutbox(t, Config{
		Workers:     1,
		MaxAttempts: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			if e.DedupKey == "effect:boom" {
				panic("send panic")
			}
			return nil
		},
		OnError:      func(_ effect.Effect, err error) { errCh <- err },
		OnDeadLetter: func(_ effect.Effect, err error) { deadCh <- err },
	})
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Enqueue(ctx, eff(o.cfg.Account, "chat", "boom")); err != nil {
		t.Fatalf("Enqueue boom: %v", err)
	}
	if err := o.Enqueue(ctx, eff(o.cfg.Account, "chat", "ok")); err != nil {
		t.Fatalf("Enqueue ok: %v", err)
	}
	waitFor(t, "panic dead-lettered and next sent", func() bool {
		return o.Stats().DeadLettered == 1 && o.Stats().Sent == 1 && o.Stats().Committed == 1
	})
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "send panic") {
			t.Fatalf("OnError = %v, want panic detail", err)
		}
	default:
		t.Fatal("OnError not called for panic")
	}
	select {
	case err := <-deadCh:
		if !strings.Contains(err.Error(), "send panic") {
			t.Fatalf("OnDeadLetter = %v, want panic detail", err)
		}
	default:
		t.Fatal("OnDeadLetter not called for panic")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRedisOutboxCloseDuringSendLeavesBacklog(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{}, 1)
	sendCtxErr := make(chan error, 1)
	o, client := testOutbox(t, Config{
		Workers:     1,
		SendTimeout: 30 * time.Second,
		Send: func(sendCtx context.Context, _ effect.Effect) error {
			entered <- struct{}{}
			<-sendCtx.Done()
			sendCtxErr <- sendCtx.Err()
			return sendCtx.Err()
		},
	})
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(o.cfg.Account, "chat-close", "c1")
	if err := o.Enqueue(ctx, e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("send did not start")
	}
	closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := o.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-sendCtxErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("send ctx error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel in-flight send context")
	}
	// 效果未发送/未提交：仍在队列和 effect hash 中，供下一个 owner 重放。
	if llen, err := client.LLen(ctx, o.listKey(e.ShardKey)).Result(); err != nil || llen != 1 {
		t.Fatalf("list length after Close = %d, %v; want 1", llen, err)
	}
	if exists, err := client.Exists(ctx, o.prefix+"e:"+e.DedupKey).Result(); err != nil || exists != 1 {
		t.Fatalf("effect hash after Close exists=%d, err=%v; want 1", exists, err)
	}
	if got := o.Stats(); got.Sent != 0 || got.Committed != 0 || got.DeadLettered != 0 {
		t.Fatalf("Stats after Close during send = %+v, want no sent/commit/dead-letter", got)
	}
}

func TestRedisOutboxTurnLostAccounting(t *testing.T) {
	ctx := context.Background()
	o, client := testOutbox(t, Config{
		Workers:      1,
		PollInterval: 10 * time.Millisecond,
		MaxAttempts:  2,
		Send:         func(context.Context, effect.Effect) error { return nil },
	})
	var once sync.Once
	o.beforeRenew = func(shard, _ string) {
		once.Do(func() {
			_ = client.Set(ctx, o.turnKey(shard), o.cfg.InstanceID+"|1|stale", o.cfg.TurnTTL).Err()
		})
	}
	o.SetEpoch(1)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Enqueue(ctx, eff(o.cfg.Account, "chat", "lost")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, "sent after turn lost", func() bool {
		return o.Stats().Sent == 1 && o.Stats().Committed == 1
	})
	if got := o.Stats(); got.TurnLost != 1 {
		t.Fatalf("TurnLost = %d, want 1 (stats=%+v)", got.TurnLost, got)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRedisOutboxSameEpochOwnerConflicts(t *testing.T) {
	ctx := context.Background()
	o, client := testOutbox(t, Config{InstanceID: "inst-a"})
	key := o.turnKey("shard-1")
	claim := func(token string, epoch int64, instance string) int64 {
		t.Helper()
		res, err := claimTurnScript.Run(ctx, client, []string{key, o.epochKey()},
			token, epoch, int64(time.Minute/time.Millisecond), instance).Int64()
		if err != nil {
			t.Fatalf("claimTurn(%s): %v", token, err)
		}
		return res
	}
	if got := claim("inst-a|1|one", 1, "inst-a"); got != 1 {
		t.Fatalf("initial claim = %d, want 1", got)
	}
	if got := claim("inst-b|1|two", 1, "inst-b"); got != 0 {
		t.Fatalf("same-epoch other-owner claim = %d, want 0", got)
	}
	if got := claim("inst-a|1|three", 1, "inst-a"); got != 1 {
		t.Fatalf("same-owner same-epoch reclaim = %d, want 1", got)
	}
	if got := client.Get(ctx, key).Val(); got != "inst-a|1|three" {
		t.Fatalf("turn key = %q, want reclaimed token", got)
	}
	if got := claim("inst-a|2|four", 2, "inst-a"); got != 2 {
		t.Fatalf("higher-epoch claim = %d, want 2 (stolen)", got)
	}
	if got := client.Get(ctx, key).Val(); got != "inst-a|2|four" {
		t.Fatalf("turn key after steal = %q", got)
	}
	if got := client.Get(ctx, o.epochKey()).Val(); got != "2" {
		t.Fatalf("epoch watermark after steal = %q, want 2", got)
	}
	// #568：释放/删除 TURN 后水位仍然 fencing 旧 epoch。
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatalf("Del turn: %v", err)
	}
	if got := claim("inst-a|1|stale", 1, "inst-a"); got != -1 {
		t.Fatalf("stale claim after TURN removal = %d, want -1", got)
	}
}

func TestRedisOutboxFairDiscoveryPagination(t *testing.T) {
	ctx := context.Background()
	o, client := testOutbox(t, Config{
		Workers: 1,
		Fair:    &qos.ShardPolicy{MaxBatch: 1},
	})
	// 直接调用 discoverShards 绕过 Start，需要与 Start 相同的上下文初始化。
	o.ctx = context.Background()
	const total = 150
	z := make([]redis.Z, 0, total)
	for i := range total {
		z = append(z, redis.Z{Score: float64(i + 1), Member: fmt.Sprintf("shard-%03d", i)})
	}
	if err := client.ZAdd(ctx, o.prefix+"active", z...).Err(); err != nil {
		t.Fatalf("ZAdd active: %v", err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	pageSize := int64(64) // min(max(Workers(1)*8, 64), 512)
	if size := min(max(int64(o.cfg.Workers*8), int64(dispatchPageMin)), int64(dispatchPageMax)); size != pageSize {
		pageSize = size
	}
	o.discoverShards(now)
	if o.scanCursor != pageSize || len(o.sweepSeen) != int(pageSize) {
		t.Fatalf("after page 1: cursor=%d seen=%d, want %d/%d", o.scanCursor, len(o.sweepSeen), pageSize, pageSize)
	}
	o.discoverShards(now)
	if o.scanCursor != 2*pageSize || len(o.sweepSeen) != int(2*pageSize) {
		t.Fatalf("after page 2: cursor=%d seen=%d, want %d/%d", o.scanCursor, len(o.sweepSeen), 2*pageSize, 2*pageSize)
	}
	o.discoverShards(now)
	if o.scanCursor != 0 || len(o.sweepSeen) != 0 {
		t.Fatalf("after final partial page: cursor=%d seen=%d, want 0/0", o.scanCursor, len(o.sweepSeen))
	}
	// 空 active 集合同样结束扫描并复位。
	if err := client.Del(ctx, o.prefix+"active").Err(); err != nil {
		t.Fatalf("Del active: %v", err)
	}
	o.discoverShards(now)
	if o.scanCursor != 0 || len(o.sweepSeen) != 0 {
		t.Fatalf("after empty sweep: cursor=%d seen=%d, want 0/0", o.scanCursor, len(o.sweepSeen))
	}
}
