package redisoutbox

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

// 回归 #757：新 owner 仅 Start（不 Enqueue/claim）就必须原子提升持久 epoch
// 水位；旧 owner 在途 Send 后的 finish 被 fence 拒绝，新 owner 可接管提交。
func TestStartRaisesEpochWatermarkBeforeDispatch757(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)

	sendEntered := make(chan struct{}, 1)
	releaseSend := make(chan struct{})
	var oldSends atomic.Int32
	oldOwner := openManualOutbox(t, ctx, client, account, 1, "old-owner", func(context.Context, effect.Effect) error {
		oldSends.Add(1)
		select {
		case sendEntered <- struct{}{}:
		default:
		}
		<-releaseSend
		return nil
	})
	pending := eff(account, "s1", "takeover-757")
	if err := oldOwner.Enqueue(ctx, pending); err != nil {
		t.Fatalf("old Enqueue: %v", err)
	}
	select {
	case <-sendEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("old owner did not enter Send")
	}
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "1" {
		t.Fatalf("watermark before takeover = %q, want 1", got)
	}

	var newSends atomic.Int32
	newOwner := openManualOutbox(t, ctx, client, account, 2, "new-owner", func(context.Context, effect.Effect) error {
		newSends.Add(1)
		return nil
	})
	// 不 Enqueue 新效果、不手动 claim；Start 本身必须立即建立 epoch=2 水位。
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "2" {
		t.Fatalf("watermark immediately after new owner Start = %q, want 2", got)
	}
	if ttl, err := client.TTL(ctx, prefix+"epoch").Result(); err != nil || ttl != -1 {
		t.Fatalf("watermark TTL after Start = %s/%v, want persistent -1", ttl, err)
	}

	// 放行旧 owner Send：其 finish 必须被水位拒绝，队列/记录保留。
	close(releaseSend)
	waitFor(t, "old owner finish rejected by watermark", func() bool {
		return oldOwner.Stats().StaleEpoch >= 1 && oldOwner.Stats().TurnRejected >= 1
	})
	if got := oldOwner.Stats(); got.Committed != 0 || got.Sent != 1 || oldSends.Load() != 1 {
		t.Fatalf("old owner stats = %+v sends=%d, want committed=0 sent=1", got, oldSends.Load())
	}
	if got, err := client.LLen(ctx, prefix+"q:"+pending.ShardKey).Result(); err != nil || got != 1 {
		t.Fatalf("pending list after stale finish = %d/%v, want 1", got, err)
	}
	if exists, err := client.Exists(ctx, prefix+"e:"+pending.DedupKey).Result(); err != nil || exists != 1 {
		t.Fatalf("effect hash after stale finish exists=%d/%v, want 1", exists, err)
	}

	// 新 owner 直接接管该 shard（模拟下一次 poll/claim）：应 steal TURN 并提交一次。
	empty, yielded := newOwner.drainShard(dispatchJob{shard: pending.ShardKey, batch: 10})
	if !empty || yielded {
		t.Fatalf("new owner drainShard = empty:%v yielded:%v, want true/false", empty, yielded)
	}
	if got := newOwner.Stats(); got.Sent != 1 || got.Committed != 1 || newSends.Load() != 1 {
		t.Fatalf("new owner stats = %+v sends=%d, want sent=1 committed=1", got, newSends.Load())
	}
	if got, err := client.LLen(ctx, prefix+"q:"+pending.ShardKey).Result(); err != nil || got != 0 {
		t.Fatalf("pending list after new owner commit = %d/%v, want 0", got, err)
	}
}

// 回归 #757：旧 epoch 的 Start 不得把已有更高水位回退。
func TestStartDoesNotLowerEpochWatermark757(t *testing.T) {
	ctx := context.Background()
	client, prefix, account := newWatermarkTestClient(t)
	high := openManualOutbox(t, ctx, client, account, 3, "high", func(context.Context, effect.Effect) error { return nil })
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "3" {
		t.Fatalf("watermark after epoch3 Start = %q, want 3", got)
	}
	_ = high
	low := openManualOutbox(t, ctx, client, account, 1, "low", func(context.Context, effect.Effect) error { return nil })
	if got := client.Get(ctx, prefix+"epoch").Val(); got != "3" {
		t.Fatalf("watermark after stale epoch1 Start = %q, want 3", got)
	}
	if err := low.Enqueue(ctx, eff(account, "s1", "stale-757")); err == nil {
		t.Fatal("stale owner Enqueue after higher watermark succeeded")
	}
}
