package chaos

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/egress"
	egressredis "github.com/KomeiDiSanXian/remilia/v2/egress/redis"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/redislease"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisdedup"
	"github.com/KomeiDiSanXian/remilia/v2/state/redissent"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func chaosRedisID() string {
	return fmt.Sprintf("%d-%s", os.Getpid(), rand.Text())
}

func cleanupRedisPatterns(t *testing.T, client *redis.Client, patterns ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, pattern := range patterns {
			keys, err := client.Keys(ctx, pattern).Result()
			if err != nil || len(keys) == 0 {
				continue
			}
			_ = client.Del(ctx, keys...).Err()
		}
	})
}

func chaosEgressDelivery(id string) egress.Delivery {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         id,
		DedupKey:   id,
		Tenant:     "chaos",
		Platform:   "redis",
		Account:    "egress",
		Kind:       event.KindGroupMessage,
		OccurredAt: now,
		ReceivedAt: now,
		Chat:       event.Chat{ID: "chat"},
	}
	env := egress.EnvelopeForEvent(ev)
	body, err := jsonx.Marshal(env)
	if err != nil {
		panic(err)
	}
	return egress.Delivery{Envelope: env, Body: body}
}

// TestRedisUnavailableOperationsAndRecovery 覆盖 Redis 不可用期间 spool/state/
// dedup/sent/lease/egress/outbox 的显式失败分类，以及恢复后的数据一致性与重试。
func TestRedisUnavailableOperationsAndRecovery(t *testing.T) {
	client := redisClient(t)
	t.Cleanup(func() { _ = client.Close() })
	hook := &failHook{}
	client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	id := chaosRedisID()
	account := identity.AccountRef{Tenant: "chaos", Platform: "redis", Account: "unavail-" + id}
	outboxAccount := identity.AccountRef{Tenant: "chaos", Platform: "redis", Account: "outbox-" + id}
	statePrefix := "chaos:state:" + id + ":"
	dedupPrefix := "chaos:dedup:" + id + ":"
	sentPrefix := "chaos:sent:" + id + ":"
	leasePrefix := "chaos:lease:" + id + ":"
	streamName := "chaos:egress:" + id
	cleanupRedisPatterns(t, client,
		"{a:"+account.Key()+"}:*",
		"{a:"+outboxAccount.Key()+"}:*",
		statePrefix+"*",
		dedupPrefix+"*",
		sentPrefix+"*",
		leasePrefix+"*",
		streamName,
	)
	t.Cleanup(func() { hook.fail.Store(false) })

	sp, err := redisstream.Open(ctx, redisstream.Config{Account: account, Client: client, DedupTTL: time.Minute})
	if err != nil {
		t.Fatalf("redisstream.Open: %v", err)
	}
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: statePrefix})
	if err != nil {
		t.Fatalf("redisstore.Open: %v", err)
	}
	dedup, err := redisdedup.Open(ctx, redisdedup.Config{Client: client, Prefix: dedupPrefix})
	if err != nil {
		t.Fatalf("redisdedup.Open: %v", err)
	}
	sent, err := redissent.Open(ctx, redissent.Config{Client: client, Prefix: sentPrefix})
	if err != nil {
		t.Fatalf("redissent.Open: %v", err)
	}
	leases, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "node-a", Prefix: leasePrefix})
	if err != nil {
		t.Fatalf("redislease.Open: %v", err)
	}
	egressSink, err := egressredis.Open(ctx, egressredis.Config{Client: client, Stream: streamName})
	if err != nil {
		t.Fatalf("egressredis.Open: %v", err)
	}
	outboxSent := make(chan effect.Effect, 4)
	box, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:      outboxAccount,
		Client:       client,
		InstanceID:   "node-u-" + id,
		PollInterval: 10 * time.Millisecond,
		SendTimeout:  2 * time.Second,
		Send: func(_ context.Context, e effect.Effect) error {
			outboxSent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("redisoutbox.Open: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = box.Close(closeCtx)
	})
	box.SetEpoch(1)
	if err := box.Start(ctx); err != nil {
		t.Fatalf("outbox Start: %v", err)
	}

	// 建立基线状态（不可用前成功写入）。
	if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	if err := sent.Mark(ctx, "sent-1", time.Minute); err != nil {
		t.Fatalf("seed sent: %v", err)
	}
	leaseKey := "account/" + account.Key()
	l1, err := leases.Acquire(ctx, leaseKey, time.Minute)
	if err != nil {
		t.Fatalf("seed lease: %v", err)
	}

	hook.fail.Store(true)
	if _, err := sp.Append(ctx, transportDelivery("r-fail")); err == nil {
		t.Fatal("spool Append during Redis outage succeeded")
	}
	if _, err := sp.Read(ctx, ""); err == nil {
		t.Fatal("spool Read during Redis outage succeeded")
	}
	if _, err := sp.Replay(ctx); err == nil {
		t.Fatal("spool Replay during Redis outage succeeded")
	}
	if err := sp.Commit(ctx, "r-fail"); err == nil {
		t.Fatal("spool Commit during Redis outage succeeded")
	}
	if _, err := store.Get(ctx, "ns", "k"); err == nil {
		t.Fatal("state Get during Redis outage succeeded")
	}
	if err := store.Put(ctx, "ns", "k", []byte("during-outage")); err == nil {
		t.Fatal("state Put during Redis outage succeeded")
	}
	if ok, err := store.CAS(ctx, "ns", "k", []byte("old"), []byte("new")); err == nil || ok {
		t.Fatalf("state CAS during Redis outage = %v, %v; want error", ok, err)
	}
	if err := store.Delete(ctx, "ns", "k"); err == nil {
		t.Fatal("state Delete during Redis outage succeeded")
	}
	if _, err := store.List(ctx, "ns", "", 10); err == nil {
		t.Fatal("state List during Redis outage succeeded")
	}
	if ok, err := dedup.Claim(ctx, "claim-fail", time.Minute); err == nil || ok {
		t.Fatalf("dedup Claim during Redis outage = %v, %v; want error", ok, err)
	}
	if err := dedup.Release(ctx, "claim-fail"); err == nil {
		t.Fatal("dedup Release during Redis outage succeeded")
	}
	if _, err := sent.Seen(ctx, "sent-1"); err == nil {
		t.Fatal("sent Seen during Redis outage succeeded")
	}
	if err := sent.Mark(ctx, "sent-fail", time.Minute); err == nil {
		t.Fatal("sent Mark during Redis outage succeeded")
	}
	if _, err := leases.Acquire(ctx, leaseKey, time.Minute); err == nil || errors.Is(err, lease.ErrHeld) || errors.Is(err, lease.ErrStale) {
		t.Fatalf("lease Acquire during Redis outage = %v, want storage error", err)
	}
	if err := leases.Renew(ctx, l1); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("lease Renew during Redis outage = %v, want storage error", err)
	}
	if err := leases.Release(ctx, l1); err == nil || errors.Is(err, lease.ErrStale) {
		t.Fatalf("lease Release during Redis outage = %v, want storage error", err)
	}
	egressDelivery := chaosEgressDelivery("egress-fail")
	if err := egressSink.Deliver(ctx, egressDelivery); err == nil || !egress.IsRetryable(err) {
		t.Fatalf("egress Deliver during Redis outage = %v, want retryable error", err)
	}
	outboxEffect := effect.Effect{
		ID:       "outbox-fail",
		DedupKey: "effect:outbox-fail",
		ShardKey: effect.MakeShardKey(outboxAccount, "chat"),
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat"},
	}
	if err := box.Enqueue(ctx, outboxEffect); err == nil {
		t.Fatal("outbox Enqueue during Redis outage succeeded")
	}

	hook.fail.Store(false)

	// 恢复后：基线数据未被失败操作破坏，失败操作可重试。
	got, err := store.Get(ctx, "ns", "k")
	if err != nil || string(got) != "old" {
		t.Fatalf("state Get after recovery = %q, %v; want old", got, err)
	}
	if ok, err := store.CAS(ctx, "ns", "k", []byte("old"), []byte("new")); err != nil || !ok {
		t.Fatalf("state CAS after recovery = %v, %v; want true", ok, err)
	}
	if got, err := store.Get(ctx, "ns", "k"); err != nil || string(got) != "new" {
		t.Fatalf("state Get after CAS = %q, %v; want new", got, err)
	}
	if ok, err := dedup.Claim(ctx, "claim-ok", time.Minute); err != nil || !ok {
		t.Fatalf("dedup Claim after recovery = %v, %v; want true", ok, err)
	}
	if ok, err := dedup.Claim(ctx, "claim-ok", time.Minute); err != nil || ok {
		t.Fatalf("duplicate dedup Claim after recovery = %v, %v; want false", ok, err)
	}
	if err := dedup.Release(ctx, "claim-ok"); err != nil {
		t.Fatalf("dedup Release after recovery: %v", err)
	}
	if seen, err := sent.Seen(ctx, "sent-1"); err != nil || !seen {
		t.Fatalf("sent Seen baseline after recovery = %v, %v; want true", seen, err)
	}
	if err := sent.Mark(ctx, "sent-2", time.Minute); err != nil {
		t.Fatalf("sent Mark after recovery: %v", err)
	}
	if seen, err := sent.Seen(ctx, "sent-2"); err != nil || !seen {
		t.Fatalf("sent Seen after recovery = %v, %v; want true", seen, err)
	}
	if err := leases.Renew(ctx, l1); err != nil {
		t.Fatalf("lease Renew after recovery: %v", err)
	}
	if err := leases.Release(ctx, l1); err != nil {
		t.Fatalf("lease Release after recovery: %v", err)
	}
	l2, err := leases.Acquire(ctx, leaseKey, time.Minute)
	if err != nil || l2.Epoch <= l1.Epoch {
		t.Fatalf("lease Acquire after recovery = %+v, %v; want epoch > %d", l2, err, l1.Epoch)
	}
	if err := leases.Release(ctx, l2); err != nil {
		t.Fatalf("lease Release l2: %v", err)
	}
	if _, err := sp.Append(ctx, transportDelivery("r-ok")); err != nil {
		t.Fatalf("spool Append after recovery: %v", err)
	}
	replay, err := sp.Replay(ctx)
	if err != nil {
		t.Fatalf("spool Replay after recovery: %v", err)
	}
	count := 0
	for range replay {
		count++
	}
	if count != 1 {
		t.Fatalf("spool replay count = %d, want 1", count)
	}
	if err := sp.Commit(ctx, "r-ok"); err != nil {
		t.Fatalf("spool Commit after recovery: %v", err)
	}
	if err := egressSink.Deliver(ctx, egressDelivery); err != nil {
		t.Fatalf("egress Deliver after recovery: %v", err)
	}
	envs, err := egressredis.Read(ctx, client, streamName, "-", 10)
	if err != nil || len(envs) != 1 || envs[0].ID != "egress-fail" {
		t.Fatalf("egress Read after recovery = %+v, %v; want egress-fail", envs, err)
	}
	if err := box.Enqueue(ctx, outboxEffect); err != nil {
		t.Fatalf("outbox Enqueue after recovery: %v", err)
	}
	select {
	case e := <-outboxSent:
		if e.DedupKey != outboxEffect.DedupKey || e.Epoch != 1 {
			t.Fatalf("outbox sent = %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("outbox did not send after Redis recovery")
	}
	waitFor(t, "outbox commit after recovery", func() bool { return box.Stats().Committed == 1 })
}

func transportDelivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

// TestRedisShortTTLAndLostStateRecovery 覆盖短 TTL 过期/接管以及模拟 Redis
// 重启丢失状态后的恢复与 fencing；明确 at-least-once 允许重复的窗口。
func TestRedisShortTTLAndLostStateRecovery(t *testing.T) {
	client := redisClient(t)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := chaosRedisID()

	leasePrefix := "chaos:lease:short:" + id + ":"
	statePrefix := "chaos:state:short:" + id + ":"
	dedupPrefix := "chaos:dedup:short:" + id + ":"
	sentPrefix := "chaos:sent:short:" + id + ":"
	streamAccount := identity.AccountRef{Tenant: "chaos", Platform: "redis", Account: "stream-ttl-" + id}
	cleanupRedisPatterns(t, client,
		leasePrefix+"*",
		statePrefix+"*",
		dedupPrefix+"*",
		sentPrefix+"*",
		"{a:"+streamAccount.Key()+"}:*",
	)

	// 短 TTL 租约过期后新 owner 接管并递增 epoch；旧 owner 被拒绝。
	leasesA, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "node-a", Prefix: leasePrefix})
	if err != nil {
		t.Fatalf("lease A: %v", err)
	}
	leasesB, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "node-b", Prefix: leasePrefix})
	if err != nil {
		t.Fatalf("lease B: %v", err)
	}
	leaseKey := "account/" + id
	lA, err := leasesA.Acquire(ctx, leaseKey, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("A Acquire: %v", err)
	}
	var lB lease.Lease
	waitFor(t, "B acquires expired short-TTL lease", func() bool {
		l, acquireErr := leasesB.Acquire(ctx, leaseKey, time.Minute)
		if acquireErr == nil {
			lB = l
			return true
		}
		if errors.Is(acquireErr, lease.ErrHeld) {
			return false
		}
		t.Fatalf("B Acquire: %v", acquireErr)
		return false
	})
	if lB.Epoch <= lA.Epoch {
		t.Fatalf("takeover epoch = %d, want > %d", lB.Epoch, lA.Epoch)
	}
	if err := leasesA.Renew(ctx, lA); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Renew = %v, want ErrStale", err)
	}
	if err := leasesA.Release(ctx, lA); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release = %v, want ErrStale", err)
	}
	if err := leasesB.Renew(ctx, lB); err != nil {
		t.Fatalf("B Renew: %v", err)
	}
	if err := leasesB.Release(ctx, lB); err != nil {
		t.Fatalf("B Release: %v", err)
	}

	// 短 TTL state：过期后返回 ErrNotFound，重新 Put 恢复。
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: statePrefix})
	if err != nil {
		t.Fatalf("redisstore.Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "ttl", []byte("v"), state.WithTTL(time.Second)); err != nil {
		t.Fatalf("Put ttl: %v", err)
	}
	waitFor(t, "state TTL expiry", func() bool {
		_, getErr := store.Get(ctx, "ns", "ttl")
		return errors.Is(getErr, state.ErrNotFound)
	})
	if err := store.Put(ctx, "ns", "ttl", []byte("v2")); err != nil {
		t.Fatalf("Put after TTL expiry: %v", err)
	}
	if got, err := store.Get(ctx, "ns", "ttl"); err != nil || string(got) != "v2" {
		t.Fatalf("Get after TTL recovery = %q, %v; want v2", got, err)
	}

	// 短 TTL dedup：过期后同一 key 可重新 claim（允许 takeover 后重放窗口）。
	dedup, err := redisdedup.Open(ctx, redisdedup.Config{Client: client, Prefix: dedupPrefix})
	if err != nil {
		t.Fatalf("redisdedup.Open: %v", err)
	}
	if ok, err := dedup.Claim(ctx, "claim-ttl", time.Second); err != nil || !ok {
		t.Fatalf("first Claim = %v, %v; want true", ok, err)
	}
	if ok, err := dedup.Claim(ctx, "claim-ttl", time.Second); err != nil || ok {
		t.Fatalf("second Claim = %v, %v; want false", ok, err)
	}
	waitFor(t, "dedup claim TTL expiry", func() bool {
		ok, claimErr := dedup.Claim(ctx, "claim-ttl", time.Minute)
		if claimErr != nil {
			t.Fatalf("Claim during TTL wait: %v", claimErr)
		}
		return ok
	})

	// 短 TTL sent：过期后 Seen=false，重复发送在 at-least-once 窗口内允许，
	// 重新 Mark 后恢复去重。
	sent, err := redissent.Open(ctx, redissent.Config{Client: client, Prefix: sentPrefix})
	if err != nil {
		t.Fatalf("redissent.Open: %v", err)
	}
	if err := sent.Mark(ctx, "sent-ttl", time.Second); err != nil {
		t.Fatalf("Mark sent-ttl: %v", err)
	}
	if seen, err := sent.Seen(ctx, "sent-ttl"); err != nil || !seen {
		t.Fatalf("Seen sent-ttl = %v, %v; want true", seen, err)
	}
	waitFor(t, "sent TTL expiry", func() bool {
		seen, seenErr := sent.Seen(ctx, "sent-ttl")
		if seenErr != nil {
			t.Fatalf("Seen during TTL wait: %v", seenErr)
		}
		return !seen
	})
	if err := sent.Mark(ctx, "sent-ttl", time.Minute); err != nil {
		t.Fatalf("re-Mark sent-ttl: %v", err)
	}
	if seen, err := sent.Seen(ctx, "sent-ttl"); err != nil || !seen {
		t.Fatalf("Seen after re-Mark = %v, %v; want true", seen, err)
	}

	// Stream dedup TTL 过期后，持久 ridx 仍能防止未提交记录重复 XADD 并允许 Commit。
	sp, err := redisstream.Open(ctx, redisstream.Config{
		Account:  streamAccount,
		Client:   client,
		DedupTTL: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("redisstream.Open: %v", err)
	}
	first, err := sp.Append(ctx, transportDelivery("short-ttl-receipt"))
	if err != nil {
		t.Fatalf("Append first: %v", err)
	}
	dedupKey := "{a:" + streamAccount.Key() + "}:dedup:short-ttl-receipt"
	waitFor(t, "stream dedup TTL key expiry", func() bool {
		n, existsErr := client.Exists(ctx, dedupKey).Result()
		if existsErr != nil {
			t.Fatalf("Exists dedup key: %v", existsErr)
		}
		return n == 0
	})
	second, err := sp.Append(ctx, transportDelivery("short-ttl-receipt"))
	if err != nil {
		t.Fatalf("Append after dedup expiry: %v", err)
	}
	if second.Seq != first.Seq {
		t.Fatalf("duplicate append seq = %d, want existing %d (ridx dedup)", second.Seq, first.Seq)
	}
	if err := sp.Commit(ctx, "short-ttl-receipt"); err != nil {
		t.Fatalf("Commit after dedup expiry: %v", err)
	}
	if _, err := sp.Append(ctx, transportDelivery("after-commit")); err != nil {
		t.Fatalf("Append after commit: %v", err)
	}
	replay, err := sp.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var pending []string
	for d := range replay {
		pending = append(pending, string(d.Receipt))
	}
	if len(pending) != 1 || pending[0] != "after-commit" {
		t.Fatalf("replay after commit = %v, want [after-commit]", pending)
	}

	// 模拟 Redis 重启丢失本测试前缀下的全部状态：旧 holder 续约/释放必须失败，
	// 新 owner 可重新获取；state/dedup/sent 变为空后可恢复写入。
	restartLeasePrefix := "chaos:lease:restart:" + id + ":"
	restartStatePrefix := "chaos:state:restart:" + id + ":"
	restartDedupPrefix := "chaos:dedup:restart:" + id + ":"
	restartSentPrefix := "chaos:sent:restart:" + id + ":"
	cleanupRedisPatterns(t, client,
		restartLeasePrefix+"*",
		restartStatePrefix+"*",
		restartDedupPrefix+"*",
		restartSentPrefix+"*",
	)
	oldLeases, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "old", Prefix: restartLeasePrefix})
	if err != nil {
		t.Fatalf("restart lease open: %v", err)
	}
	oldLease, err := oldLeases.Acquire(ctx, "account/restart", time.Minute)
	if err != nil {
		t.Fatalf("old lease acquire: %v", err)
	}
	oldStore, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: restartStatePrefix})
	if err != nil {
		t.Fatalf("restart state open: %v", err)
	}
	if err := oldStore.Put(ctx, "ns", "k", []byte("v")); err != nil {
		t.Fatalf("restart state seed: %v", err)
	}
	oldDedup, err := redisdedup.Open(ctx, redisdedup.Config{Client: client, Prefix: restartDedupPrefix})
	if err != nil {
		t.Fatalf("restart dedup open: %v", err)
	}
	if ok, err := oldDedup.Claim(ctx, "k", time.Minute); err != nil || !ok {
		t.Fatalf("restart dedup seed = %v, %v", ok, err)
	}
	oldSent, err := redissent.Open(ctx, redissent.Config{Client: client, Prefix: restartSentPrefix})
	if err != nil {
		t.Fatalf("restart sent open: %v", err)
	}
	if err := oldSent.Mark(ctx, "k", time.Minute); err != nil {
		t.Fatalf("restart sent seed: %v", err)
	}

	// 删除前缀下的所有 key（模拟 Redis 重启后内存状态丢失，不触碰其他测试数据）。
	for _, pattern := range []string{
		restartLeasePrefix + "*",
		restartStatePrefix + "*",
		restartDedupPrefix + "*",
		restartSentPrefix + "*",
	} {
		keys, err := client.Keys(ctx, pattern).Result()
		if err != nil {
			t.Fatalf("Keys(%s): %v", pattern, err)
		}
		if len(keys) > 0 {
			if err := client.Del(ctx, keys...).Err(); err != nil {
				t.Fatalf("Del(%s): %v", pattern, err)
			}
		}
	}
	if err := oldLeases.Renew(ctx, oldLease); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Renew after state loss = %v, want ErrStale", err)
	}
	if err := oldLeases.Release(ctx, oldLease); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Release after state loss = %v, want ErrStale", err)
	}
	newLeases, err := redislease.Open(ctx, redislease.Config{Client: client, Owner: "new", Prefix: restartLeasePrefix})
	if err != nil {
		t.Fatalf("new lease open: %v", err)
	}
	newLease, err := newLeases.Acquire(ctx, "account/restart", time.Minute)
	if err != nil {
		t.Fatalf("new lease acquire after state loss: %v", err)
	}
	if err := oldLeases.Renew(ctx, oldLease); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("old Renew after new acquire = %v, want ErrStale", err)
	}
	if err := newLeases.Renew(ctx, newLease); err != nil {
		t.Fatalf("new Renew: %v", err)
	}
	if err := newLeases.Release(ctx, newLease); err != nil {
		t.Fatalf("new Release: %v", err)
	}
	if _, err := oldStore.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("state Get after loss = %v, want ErrNotFound", err)
	}
	if err := oldStore.Put(ctx, "ns", "k", []byte("recovered")); err != nil {
		t.Fatalf("state Put after loss: %v", err)
	}
	if ok, err := oldDedup.Claim(ctx, "k", time.Minute); err != nil || !ok {
		t.Fatalf("dedup Claim after loss = %v, %v; want true", ok, err)
	}
	if seen, err := oldSent.Seen(ctx, "k"); err != nil || seen {
		t.Fatalf("sent Seen after loss = %v, %v; want false", seen, err)
	}
	if err := oldSent.Mark(ctx, "k", time.Minute); err != nil {
		t.Fatalf("sent Mark after loss: %v", err)
	}
}
