package redisoutbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// newWatermarkTestClient 创建带唯一账号与前缀清理的 Redis 测试环境。
// Redis 不可用且未设置 REDIS_URL 时由 testClient 显式跳过。
func newWatermarkTestClient(t *testing.T) (*redis.Client, string, identity.AccountRef) {
	t.Helper()
	client := testClient(t)
	account := uniqueTestAccount()
	prefix := "{a:" + account.Key() + "}:ob:"
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanup, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
		_ = client.Close()
	})
	return client, prefix, account
}

func seedWatermarkedEffect(t *testing.T, ctx context.Context, client *redis.Client, prefix string, e effect.Effect, epoch uint64) {
	t.Helper()
	raw, err := jsonx.Marshal(e)
	if err != nil {
		t.Fatalf("marshal effect: %v", err)
	}
	keys := []string{
		prefix + "dedup:" + e.DedupKey,
		prefix + "seq",
		prefix + "e:" + e.DedupKey,
		prefix + "q:" + e.ShardKey,
		prefix + "active",
		prefix + "epoch",
	}
	res, err := enqueueScript.Run(ctx, client, keys,
		e.DedupKey,
		string(raw),
		e.ShardKey,
		int64(time.Hour/time.Millisecond),
		int64(1024),
		epoch,
		int64(1),
		int64(24*time.Hour/time.Millisecond),
	).Slice()
	if err != nil {
		t.Fatalf("seed enqueue script: %v", err)
	}
	if len(res) != 2 || toInt(res[0]) != 0 {
		t.Fatalf("seed enqueue result = %v, want [0 seq]", res)
	}
}

func openManualOutbox(t *testing.T, ctx context.Context, client *redis.Client, account identity.AccountRef, epoch uint64, instance string, send effect.SendFunc) *Outbox {
	t.Helper()
	o, err := Open(ctx, Config{
		Account:        account,
		Client:         client,
		InstanceID:     instance,
		PollInterval:   time.Hour,
		SendTimeout:    5 * time.Second,
		TurnTTL:        time.Minute,
		ShardQueueSize: 1024,
		Send:           send,
	})
	if err != nil {
		t.Fatalf("Open %s: %v", instance, err)
	}
	o.SetEpoch(epoch)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start %s: %v", instance, err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = o.Close(closeCtx)
	})
	return o
}

// TestStaleEpochCannotClaimAfterHigherEpochRelease 回归 #568：
// epoch 2 完成发送并释放 TURN 后，TURN key 为空；旧 epoch 1 drainShard
// 仍必须被持久 epoch 水位拒绝且零发送，当前 epoch 2 可正常接管提交。
func TestStaleEpochCannotClaimAfterHigherEpochRelease(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)

	var currentSends atomic.Int32
	current := openManualOutbox(t, ctx, client, account, 2, "current", func(context.Context, effect.Effect) error {
		currentSends.Add(1)
		return nil
	})
	first := eff(account, "s1", "e1")
	if err := current.Enqueue(ctx, first); err != nil {
		t.Fatalf("Enqueue e1: %v", err)
	}
	waitFor(t, "epoch2 commits first effect", func() bool { return current.Stats().Committed == 1 })
	waitFor(t, "epoch2 releases TURN", func() bool {
		n, err := client.Exists(ctx, prefix+"turn:"+first.ShardKey).Result()
		return err == nil && n == 0
	})
	if err := current.Close(ctx); err != nil {
		t.Fatalf("Close current: %v", err)
	}

	pending := eff(account, "s1", "e2")
	seedWatermarkedEffect(t, ctx, client, prefix, pending, 2)
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("watermark after epoch2 release = %q, want 2", got)
	}
	if ttl, err := client.TTL(ctx, prefix+"epoch").Result(); err != nil || ttl != -1 {
		t.Fatalf("watermark TTL = %s, %v; want persistent (-1)", ttl, err)
	}

	var staleSends atomic.Int32
	stale := openManualOutbox(t, ctx, client, account, 1, "stale", func(context.Context, effect.Effect) error {
		staleSends.Add(1)
		return nil
	})
	empty, yielded := stale.drainShard(dispatchJob{shard: pending.ShardKey, batch: 10})
	if empty || yielded {
		t.Fatalf("stale drainShard = empty:%v yielded:%v, want false/false", empty, yielded)
	}
	if got := staleSends.Load(); got != 0 {
		t.Fatalf("stale epoch sent %d effects after TURN release, want 0", got)
	}
	if got := stale.Stats(); got.StaleEpoch == 0 || got.Sent != 0 || got.Committed != 0 {
		t.Fatalf("stale stats = %+v, want stale rejection with zero sent/committed", got)
	}
	if got, err := client.LLen(ctx, prefix+"q:"+pending.ShardKey).Result(); err != nil || got != 1 {
		t.Fatalf("list length after stale rejection = %d, %v; want 1 pending", got, err)
	}

	var delivered []string
	var mu sync.Mutex
	next := openManualOutbox(t, ctx, client, account, 2, "next", func(_ context.Context, e effect.Effect) error {
		mu.Lock()
		delivered = append(delivered, e.DedupKey)
		mu.Unlock()
		return nil
	})
	empty, yielded = next.drainShard(dispatchJob{shard: pending.ShardKey, batch: 10})
	if !empty || yielded {
		t.Fatalf("current drainShard = empty:%v yielded:%v, want true/false", empty, yielded)
	}
	if got := next.Stats(); got.Sent != 1 || got.Committed != 1 {
		t.Fatalf("current epoch stats = %+v, want sent/committed 1", got)
	}
	mu.Lock()
	if len(delivered) != 1 || delivered[0] != pending.DedupKey {
		t.Fatalf("current delivered = %v, want [%s]", delivered, pending.DedupKey)
	}
	mu.Unlock()
}

// TestStaleEpochCannotClaimAfterTurnExpiry 回归 #568：
// TURN key 过期（用 DEL 确定性模拟 TTL 到期）后，旧 epoch 仍不能 claim/send；
// epoch 水位不随 TURN 删除而消失。
func TestStaleEpochCannotClaimAfterTurnExpiry(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)
	pending := eff(account, "s1", "expired-turn")
	seedWatermarkedEffect(t, ctx, client, prefix, pending, 2)
	turnKey := prefix + "turn:" + pending.ShardKey
	if err := client.Set(ctx, turnKey, "dead-owner|2|token", time.Minute).Err(); err != nil {
		t.Fatalf("Set TURN: %v", err)
	}
	// 模拟 TURN TTL 到期：删除 TURN key，水位键保持不变。
	if err := client.Del(ctx, turnKey).Err(); err != nil {
		t.Fatalf("Del TURN: %v", err)
	}
	if n, err := client.Exists(ctx, turnKey).Result(); err != nil || n != 0 {
		t.Fatalf("TURN key exists=%d err=%v, want expired/absent", n, err)
	}

	var staleSends atomic.Int32
	stale := openManualOutbox(t, ctx, client, account, 1, "stale", func(context.Context, effect.Effect) error {
		staleSends.Add(1)
		return nil
	})
	empty, yielded := stale.drainShard(dispatchJob{shard: pending.ShardKey, batch: 10})
	if empty || yielded {
		t.Fatalf("stale drainShard on expired TURN = empty:%v yielded:%v, want false/false", empty, yielded)
	}
	if got := staleSends.Load(); got != 0 {
		t.Fatalf("stale epoch sent %d effects after TURN expiry, want 0", got)
	}
	if got := stale.Stats(); got.StaleEpoch == 0 || got.Committed != 0 {
		t.Fatalf("stale stats = %+v, want stale rejection", got)
	}
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("watermark after TURN expiry = %q, want 2", got)
	}

	// 当前 epoch 2 仍可 claim 并提交。
	var delivered atomic.Int32
	current := openManualOutbox(t, ctx, client, account, 2, "current", func(context.Context, effect.Effect) error {
		delivered.Add(1)
		return nil
	})
	empty, yielded = current.drainShard(dispatchJob{shard: pending.ShardKey, batch: 10})
	if !empty || yielded {
		t.Fatalf("current drainShard = empty:%v yielded:%v, want true/false", empty, yielded)
	}
	if delivered.Load() != 1 || current.Stats().Committed != 1 {
		t.Fatalf("current delivered=%d stats=%+v, want one commit", delivered.Load(), current.Stats())
	}
}

// TestStaleEpochRejectedForEnqueueRequeueAndWatermarkPersists 验证 #568：
// 旧 epoch 的 Enqueue/Requeue 被持久水位拒绝且不产生副作用；GC 不清理水位；
// 当前 epoch 仍可入队；水位没有 TTL。
func TestStaleEpochRejectedForEnqueueRequeueAndWatermarkPersists(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)

	var currentSends atomic.Int32
	current := openManualOutbox(t, ctx, client, account, 2, "current", func(context.Context, effect.Effect) error {
		currentSends.Add(1)
		return nil
	})
	if err := current.Enqueue(ctx, eff(account, "s1", "seed")); err != nil {
		t.Fatalf("epoch2 Enqueue: %v", err)
	}
	waitFor(t, "epoch2 seed commit", func() bool { return current.Stats().Committed == 1 })
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("watermark = %q, want 2", got)
	}

	stale := openManualOutbox(t, ctx, client, account, 1, "stale", func(context.Context, effect.Effect) error { return nil })
	staleEffect := eff(account, "s1", "stale-enqueue")
	err := stale.Enqueue(ctx, staleEffect)
	if !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("stale Enqueue error = %v, want ErrStaleEpoch", err)
	}
	if !strings.Contains(err.Error(), "watermark") {
		t.Fatalf("stale Enqueue error = %q, want actionable watermark detail", err)
	}
	if got := stale.Stats().StaleEpoch; got != 1 {
		t.Fatalf("stale Enqueue StaleEpoch = %d, want 1", got)
	}
	for _, key := range []string{
		prefix + "dedup:" + staleEffect.DedupKey,
		prefix + "e:" + staleEffect.DedupKey,
	} {
		if n, err := client.Exists(ctx, key).Result(); err != nil || n != 0 {
			t.Fatalf("stale enqueue created %s (exists=%d err=%v)", key, n, err)
		}
	}
	if got, err := client.LLen(ctx, prefix+"q:"+staleEffect.ShardKey).Result(); err != nil || got != 0 {
		t.Fatalf("stale enqueue list length = %d, %v; want 0", got, err)
	}

	// Requeue 同样受水位 fencing。
	dlqJSON, err := jsonx.Marshal(staleEffect)
	if err != nil {
		t.Fatalf("marshal stale effect: %v", err)
	}
	streamID, err := client.XAdd(ctx, &redis.XAddArgs{
		Stream: prefix + "dlq",
		Values: map[string]any{
			"dedup": staleEffect.DedupKey,
			"shard": staleEffect.ShardKey,
			"json":  string(dlqJSON),
		},
	}).Result()
	if err != nil {
		t.Fatalf("XAdd DLQ: %v", err)
	}
	if _, err := stale.Requeue(ctx, streamID); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("stale Requeue error = %v, want ErrStaleEpoch", err)
	}
	if got, err := client.XLen(ctx, prefix+"dlq").Result(); err != nil || got != 1 {
		t.Fatalf("stale requeue removed DLQ entry: len=%d err=%v", got, err)
	}

	// GC 与 TURN 清理不得删除水位；TTL 必须是 -1（持久）。
	if err := stale.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("watermark after stale GC = %q, want 2", got)
	}
	if ttl, err := client.TTL(ctx, prefix+"epoch").Result(); err != nil || ttl != -1 {
		t.Fatalf("watermark TTL = %s, %v; want -1", ttl, err)
	}

	// 当前 epoch 2 仍可正常入队并提交；stale 的拒绝不影响当前 epoch。
	currentEffect := eff(account, "s1", "current-ok")
	if err := current.Enqueue(ctx, currentEffect); err != nil {
		t.Fatalf("current epoch Enqueue: %v", err)
	}
	waitFor(t, "current epoch commit after stale rejection", func() bool {
		return current.Stats().Committed == 2
	})
	if got := current.Stats(); got.Sent != 2 || got.StaleEpoch != 0 {
		t.Fatalf("current stats = %+v, want sent=2 stale=0", got)
	}
}

// TestLegacyTurnKeyPromotesWatermarkAndRejectsStaleOwner 验证旧 keyspace 兼容：
// 没有 epoch 水位键但存在更高 epoch TURN 时，旧 epoch claim 必须被拒绝并把
// 水位初始化为 TURN 的 epoch，之后删除 TURN 旧 epoch 也不能重入。
func TestLegacyTurnKeyPromotesWatermarkAndRejectsStaleOwner(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)
	e := eff(account, "s1", "legacy")
	shard := e.ShardKey
	turnKey := prefix + "turn:" + shard
	if err := client.Set(ctx, turnKey, "legacy-owner|2|token", time.Minute).Err(); err != nil {
		t.Fatalf("Set legacy TURN: %v", err)
	}
	if n, err := client.Exists(ctx, prefix+"epoch").Result(); err != nil || n != 0 {
		t.Fatalf("epoch watermark exists=%d err=%v, want absent for legacy keyspace", n, err)
	}
	seedRaw, err := jsonx.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := client.RPush(ctx, prefix+"q:"+shard, "1|"+e.DedupKey).Err(); err != nil {
		t.Fatalf("seed legacy list: %v", err)
	}
	if err := client.HSet(ctx, prefix+"e:"+e.DedupKey, "j", string(seedRaw), "attempts", 0).Err(); err != nil {
		t.Fatalf("seed legacy effect: %v", err)
	}
	if err := client.ZAdd(ctx, prefix+"active", redis.Z{Score: 1, Member: shard}).Err(); err != nil {
		t.Fatalf("seed active: %v", err)
	}

	var staleSends atomic.Int32
	stale := openManualOutbox(t, ctx, client, account, 1, "stale", func(context.Context, effect.Effect) error {
		staleSends.Add(1)
		return nil
	})
	empty, yielded := stale.drainShard(dispatchJob{shard: shard, batch: 10})
	if empty || yielded {
		t.Fatalf("legacy stale drainShard = empty:%v yielded:%v", empty, yielded)
	}
	if staleSends.Load() != 0 {
		t.Fatalf("legacy stale owner sent %d, want 0", staleSends.Load())
	}
	if got := stale.Stats().StaleEpoch; got == 0 {
		t.Fatalf("legacy stale Stats = %+v, want stale rejection", stale.Stats())
	}
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("promoted legacy watermark = %q, want 2", got)
	}
	// 删除 TURN（模拟释放/过期）后，旧 epoch 仍不能 claim。
	if err := client.Del(ctx, turnKey).Err(); err != nil {
		t.Fatalf("Del TURN: %v", err)
	}
	if empty, yielded := stale.drainShard(dispatchJob{shard: shard, batch: 10}); empty || yielded {
		t.Fatalf("stale drain after legacy TURN removal = empty:%v yielded:%v", empty, yielded)
	}
	if staleSends.Load() != 0 {
		t.Fatalf("stale sent after legacy TURN removal: %d", staleSends.Load())
	}
}

// TestConcurrentHandoverOldEpochNeverSends 验证 #568 并发接管：
// epoch 2 水位已建立且队列有两条待处理效果时，旧 epoch 1 与当前 epoch 2
// 并发 drainShard；每条效果只由当前 epoch 发送一次，旧 epoch 零发送。
func TestConcurrentHandoverOldEpochNeverSends(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)
	first := eff(account, "s1", "c1")
	second := eff(account, "s1", "c2")
	seedWatermarkedEffect(t, ctx, client, prefix, first, 2)
	seedWatermarkedEffect(t, ctx, client, prefix, second, 2)

	var mu sync.Mutex
	var currentSent []string
	current := openManualOutbox(t, ctx, client, account, 2, "current", func(_ context.Context, e effect.Effect) error {
		mu.Lock()
		currentSent = append(currentSent, e.DedupKey)
		mu.Unlock()
		return nil
	})
	var staleSends atomic.Int32
	stale := openManualOutbox(t, ctx, client, account, 1, "stale", func(context.Context, effect.Effect) error {
		staleSends.Add(1)
		return nil
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		current.drainShard(dispatchJob{shard: first.ShardKey, batch: 10})
	}()
	go func() {
		defer wg.Done()
		<-start
		stale.drainShard(dispatchJob{shard: first.ShardKey, batch: 10})
	}()
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent drainShard did not finish (deadlock guard)")
	}

	if got := staleSends.Load(); got != 0 {
		t.Fatalf("stale epoch sent %d effects during concurrent handover, want 0", got)
	}
	if got := stale.Stats(); got.Sent != 0 || got.Committed != 0 || got.StaleEpoch == 0 {
		t.Fatalf("stale stats = %+v, want stale rejection with zero sent/committed", got)
	}
	if got := current.Stats(); got.Sent != 2 || got.Committed != 2 {
		t.Fatalf("current stats = %+v, want sent=2 committed=2", got)
	}
	mu.Lock()
	gotSent := append([]string(nil), currentSent...)
	mu.Unlock()
	if len(gotSent) != 2 || gotSent[0] != first.DedupKey || gotSent[1] != second.DedupKey {
		t.Fatalf("current sent = %v, want [%s %s]", gotSent, first.DedupKey, second.DedupKey)
	}
}
