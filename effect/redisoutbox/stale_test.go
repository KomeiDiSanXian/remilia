package redisoutbox

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

// TestStaleEpochCannotClaimTurnHeldByHigherEpoch 直接在当前更高 epoch 占用
// turn 时调用旧 epoch 的 drainShard：claimTurn 必须拒绝旧 epoch 且不发起发送。
func TestStaleEpochCannotClaimTurnHeldByHigherEpoch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testClient(t)
	account := uniqueTestAccount()
	prefix := "{a:" + account.Key() + "}:ob:"
	t.Cleanup(func() {
		cleanup, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		keys, _ := client.Keys(cleanup, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanup, keys...).Err()
		}
		_ = client.Close()
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLeader := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseLeader)
	entered := make(chan struct{})
	var onceEntered sync.Once
	var leaderSent []string
	var sentMu sync.Mutex
	leader, err := Open(ctx, Config{
		Account:        account,
		Client:         client,
		InstanceID:     "leader",
		PollInterval:   5 * time.Millisecond,
		SendTimeout:    10 * time.Second,
		TurnTTL:        10 * time.Second,
		ShardQueueSize: 16,
		Send: func(_ context.Context, e effect.Effect) error {
			if e.DedupKey == "effect:e1" {
				onceEntered.Do(func() { close(entered) })
				<-release
			}
			sentMu.Lock()
			leaderSent = append(leaderSent, e.DedupKey)
			sentMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open leader: %v", err)
	}
	leader.SetEpoch(2)
	if err := leader.Start(ctx); err != nil {
		t.Fatalf("Start leader: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelClose()
		_ = leader.Close(closeCtx)
	})
	if err := leader.Enqueue(ctx, eff(account, "s1", "e1")); err != nil {
		t.Fatalf("Enqueue e1: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not claim turn and enter send")
	}
	// 第二个 item 入队，由 leader 在释放后继续处理。
	if err := leader.Enqueue(ctx, eff(account, "s1", "e2")); err != nil {
		t.Fatalf("Enqueue e2: %v", err)
	}

	var staleSends atomic.Int32
	stale, err := Open(ctx, Config{
		Account:        account,
		Client:         client,
		InstanceID:     "stale",
		PollInterval:   time.Hour, // 禁止后台自动派发，下面显式调用 drainShard
		SendTimeout:    time.Second,
		TurnTTL:        time.Second,
		ShardQueueSize: 16,
		Send: func(context.Context, effect.Effect) error {
			staleSends.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open stale: %v", err)
	}
	stale.SetEpoch(1)
	if err := stale.Start(ctx); err != nil {
		t.Fatalf("Start stale: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelClose()
		_ = stale.Close(closeCtx)
	})
	shard := eff(account, "s1", "e1").ShardKey
	empty, yielded := stale.drainShard(dispatchJob{shard: shard, batch: 1})
	if empty || yielded {
		t.Fatalf("stale drainShard = empty:%v yielded:%v, want false/false when turn owned by higher epoch", empty, yielded)
	}
	if got := staleSends.Load(); got != 0 {
		t.Fatalf("stale epoch sent %d effects while higher epoch held turn", got)
	}
	if stale.Stats().TurnStolen != 0 {
		t.Fatalf("stale epoch stole turn: %+v", stale.Stats())
	}

	releaseLeader()
	waitFor(t, "leader commits both effects", func() bool {
		return leader.Stats().Committed == 2
	})
	sentMu.Lock()
	gotSent := append([]string(nil), leaderSent...)
	sentMu.Unlock()
	if len(gotSent) != 2 || gotSent[0] != "effect:e1" || gotSent[1] != "effect:e2" {
		t.Fatalf("leader sent = %v, want [effect:e1 effect:e2]", gotSent)
	}
	if got := staleSends.Load(); got != 0 {
		t.Fatalf("stale epoch sent %d effects total, want 0", got)
	}
	if stale.Stats().Committed != 0 || stale.Stats().Sent != 0 {
		t.Fatalf("stale stats = %+v, want zero sent/committed", stale.Stats())
	}
}
