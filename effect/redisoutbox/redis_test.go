package redisoutbox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testClient(t *testing.T) *redis.Client {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	fromEnv := raw != ""
	if raw == "" {
		// 本地没有 REDIS_URL 时尝试默认实例；不可用则跳过集成测试。
		raw = "redis://127.0.0.1:6379/0"
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		if fromEnv {
			t.Fatalf("Ping %s: %v", raw, err)
		}
		t.Skipf("redis unavailable at %s: %v", raw, err)
	}
	return client
}

// uniqueTestAccount 生成跨调用/跨进程唯一的 Redis outbox 测试账号。
//
// #421：不能用 time.Now().UnixNano()；Windows 时钟粒度较粗且并发测试进程
// 共享 Redis 时可能得到相同账号，导致前缀和 cleanup 相互覆盖。
func uniqueTestAccount() identity.AccountRef {
	return identity.AccountRef{
		Tenant:   "t",
		Platform: "p",
		Account:  fmt.Sprintf("%d-%s", os.Getpid(), rand.Text()),
	}
}

// TestTestOutboxAccountNamespaceUnique 覆盖 #421：大量快速生成的测试命名空间
// 必须互不重复且满足 account/key 校验，不依赖 Redis 或时钟。
func TestTestOutboxAccountNamespaceUnique(t *testing.T) {
	const n = 1000
	seen := make(map[string]struct{}, n)
	for i := range n {
		ref := uniqueTestAccount()
		if err := ref.Validate(); err != nil {
			t.Fatalf("account %d invalid: %v", i, err)
		}
		if strings.ContainsAny(ref.Key(), "{}") {
			t.Fatalf("account %d key contains braces: %q", i, ref.Key())
		}
		if _, dup := seen[ref.Account]; dup {
			t.Fatalf("account namespace collision at %d: %q", i, ref.Account)
		}
		seen[ref.Account] = struct{}{}
	}
}

func testOutbox(t *testing.T, cfg Config) (*Outbox, *redis.Client) {
	t.Helper()
	return testOutboxWithAccount(t, uniqueTestAccount(), cfg)
}

func testOutboxWithAccount(t *testing.T, account identity.AccountRef, cfg Config) (*Outbox, *redis.Client) {
	t.Helper()
	client := testClient(t)
	t.Cleanup(func() { _ = client.Close() })
	cfg.Account = account
	cfg.Client = client
	if cfg.Send == nil {
		cfg.Send = func(context.Context, effect.Effect) error { return nil }
	}
	o, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = o.Close(ctx)
		keys, _ := client.Keys(ctx, o.prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
	})
	return o, client
}

func eff(account identity.AccountRef, shard, dedup string) effect.Effect {
	return effect.Effect{
		ID:       dedup,
		DedupKey: "effect:" + dedup,
		ShardKey: effect.MakeShardKey(account, shard),
		Epoch:    1,
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: shard},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: dedup}}},
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestConfigValidation(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	send := func(context.Context, effect.Effect) error { return nil }
	if _, err := Open(context.Background(), Config{Account: account}); err == nil {
		t.Fatal("missing send should fail")
	}
	if _, err := Open(context.Background(), Config{Account: account, Send: send, DedupTTL: time.Minute, PendingTTL: time.Hour}); err == nil {
		t.Fatal("PendingTTL > DedupTTL should fail")
	}
	bad := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a{b}"}
	if _, err := Open(context.Background(), Config{Account: bad, Send: send}); err == nil {
		t.Fatal("account key with braces should fail")
	}

	o, _ := testOutbox(t, Config{})
	if err := o.Start(context.Background()); err == nil {
		t.Fatal("Start without SetEpoch should fail")
	}
	if err := o.Enqueue(context.Background(), eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "x"}, "c", "d")); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Enqueue before Start = %v, want ErrNotStarted", err)
	}
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrAlreadyStarted", err)
	}
}

func TestEnqueueDedupAndEpochRestamp(t *testing.T) {
	sent := make(chan effect.Effect, 4)
	o, _ := testOutbox(t, Config{
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	o.SetEpoch(5)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(o.cfg.Account, "c1", "d1")
	if err := o.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("duplicate Enqueue: %v", err)
	}
	select {
	case got := <-sent:
		if got.DedupKey != e.DedupKey {
			t.Fatalf("sent = %+v", got)
		}
		if got.Epoch != 5 {
			t.Fatalf("sent epoch = %d, want 5", got.Epoch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("effect was not sent")
	}
	waitFor(t, "commit", func() bool { return o.Stats().Committed == 1 })
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case extra := <-sent:
		t.Fatalf("duplicate send: %+v", extra)
	default:
	}
	if got := o.Stats(); got.Sent != 1 {
		t.Fatalf("sent = %d, want 1", got.Sent)
	}
	if o.Stats().Deduped == 0 {
		t.Fatal("expected dedup counter")
	}
}

func TestSameShardFIFO(t *testing.T) {
	var mu sync.Mutex
	order := make(map[string][]string)
	o, client := testOutbox(t, Config{
		Workers: 4,
		OnError: func(e effect.Effect, err error) {
			t.Logf("outbox error effect=%s: %v", e.DedupKey, err)
		},
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			order[e.Chat.ID] = append(order[e.Chat.ID], e.DedupKey)
			mu.Unlock()
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, x := range []struct{ shard, id string }{
		{"a", "a1"}, {"a", "a2"}, {"b", "b1"}, {"a", "a3"},
	} {
		if err := o.Enqueue(context.Background(), eff(o.cfg.Account, x.shard, x.id)); err != nil {
			t.Fatalf("Enqueue %s: %v", x.id, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && o.Stats().Sent < 4 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := o.Stats(); got.Sent < 4 {
		backlog, _ := o.Backlog(context.Background())
		keys, _ := client.Keys(context.Background(), o.prefix+"*").Result()
		dump := make(map[string]int64, len(keys))
		for _, k := range keys {
			dump[k], _ = client.LLen(context.Background(), k).Result()
		}
		t.Fatalf("all sends = %+v backlog=%+v keys=%v", got, backlog, dump)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"effect:a1", "effect:a2", "effect:a3"}
	if got := order["a"]; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("shard a order = %v, want %v", got, want)
	}
}

func TestReplayAfterClose(t *testing.T) {
	entered := make(chan struct{}, 1)
	account := uniqueTestAccount()
	o1, _ := testOutboxWithAccount(t, account, Config{
		Send: func(ctx context.Context, _ effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		},
	})
	o1.SetEpoch(1)
	if err := o1.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(account, "c1", "r1")
	if err := o1.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("send did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := o1.Close(ctx); err != nil {
		t.Fatalf("Close o1: %v", err)
	}

	got := make(chan effect.Effect, 1)
	o2, _ := testOutboxWithAccount(t, account, Config{
		Send: func(_ context.Context, e effect.Effect) error {
			got <- e
			return nil
		},
	})
	o2.SetEpoch(2)
	if err := o2.Start(context.Background()); err != nil {
		t.Fatalf("Start o2: %v", err)
	}
	select {
	case e := <-got:
		if e.DedupKey != "effect:r1" || e.Epoch != 2 {
			t.Fatalf("replayed = %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("effect was not replayed")
	}
	waitFor(t, "commit", func() bool { return o2.Stats().Committed == 1 })
}

func TestTakeoverStealsTurnImmediately(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSend)
	entered := make(chan struct{}, 1)
	account := uniqueTestAccount()
	o1, _ := testOutboxWithAccount(t, account, Config{
		SendTimeout: 30 * time.Second,
		TurnTTL:     30 * time.Second,
		Send: func(context.Context, effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return nil
		},
	})
	o1.SetEpoch(1)
	if err := o1.Start(context.Background()); err != nil {
		t.Fatalf("Start o1: %v", err)
	}
	if err := o1.Enqueue(context.Background(), eff(account, "c1", "t1")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("o1 send did not start")
	}

	got := make(chan effect.Effect, 1)
	o2, _ := testOutboxWithAccount(t, account, Config{
		SendTimeout: 30 * time.Second,
		TurnTTL:     30 * time.Second,
		Send: func(_ context.Context, e effect.Effect) error {
			got <- e
			return nil
		},
	})
	o2.SetEpoch(2)
	if err := o2.Start(context.Background()); err != nil {
		t.Fatalf("Start o2: %v", err)
	}
	select {
	case e := <-got:
		if e.DedupKey != "effect:t1" {
			t.Fatalf("sent = %+v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("epoch 2 did not steal the turn")
	}
	waitFor(t, "o2 commit", func() bool { return o2.Stats().Committed == 1 })
	if got := o2.Stats().TurnStolen; got != 1 {
		t.Fatalf("o2 Stats.TurnStolen = %d, want 1", got)
	}
	releaseSend()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := o1.Close(ctx); err != nil {
		t.Fatalf("Close o1: %v", err)
	}
	if err := o2.Close(ctx); err != nil {
		t.Fatalf("Close o2: %v", err)
	}
}

// TestRedisOutboxStaleFinishAndDeadLetterFenced634 回归 #634：旧 epoch 在
// Send 期间被更高 epoch 抢占 turn 后，其成功 finish 与 fatal dead-letter 必须
// 被 Lua token 校验原子拒绝，不得变更 LIST/HASH/active/DLQ；当前 owner 正常提交。
func TestRedisOutboxStaleFinishAndDeadLetterFenced634(t *testing.T) {
	t.Run("stale-success-finish", func(t *testing.T) {
		account := uniqueTestAccount()
		release1 := make(chan struct{})
		release2 := make(chan struct{})
		entered1 := make(chan struct{})
		entered2 := make(chan struct{})
		var once1, once2 sync.Once
		o1, client := testOutboxWithAccount(t, account, Config{
			Workers: 1, PollInterval: time.Hour, SendTimeout: 30 * time.Second, TurnTTL: 30 * time.Second,
			Send: func(context.Context, effect.Effect) error {
				once1.Do(func() { close(entered1) })
				<-release1
				return nil
			},
		})
		o1.SetEpoch(1)
		if err := o1.Start(context.Background()); err != nil {
			t.Fatalf("Start o1: %v", err)
		}
		e := eff(account, "c1", "fence-success")
		if err := o1.Enqueue(context.Background(), e); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-entered1:
		case <-time.After(5 * time.Second):
			t.Fatal("o1 send did not start")
		}
		o2, _ := testOutboxWithAccount(t, account, Config{
			Workers: 1, PollInterval: 10 * time.Millisecond, SendTimeout: 30 * time.Second, TurnTTL: 30 * time.Second,
			Send: func(context.Context, effect.Effect) error {
				once2.Do(func() { close(entered2) })
				<-release2
				return nil
			},
		})
		o2.SetEpoch(2)
		if err := o2.Start(context.Background()); err != nil {
			t.Fatalf("Start o2: %v", err)
		}
		select {
		case <-entered2:
		case <-time.After(5 * time.Second):
			t.Fatal("o2 send did not start")
		}
		close(release1)
		waitFor(t, "stale finish rejected", func() bool { return o1.Stats().TurnRejected >= 1 })
		if o1.Stats().Committed != 0 {
			t.Fatalf("stale owner committed: %+v", o1.Stats())
		}
		if n, err := client.LLen(context.Background(), o1.listKey(e.ShardKey)).Result(); err != nil || n != 1 {
			t.Fatalf("list length after stale finish = %d/%v, want 1", n, err)
		}
		if exists, err := client.Exists(context.Background(), o1.prefix+"e:"+e.DedupKey).Result(); err != nil || exists != 1 {
			t.Fatalf("effect hash after stale finish exists=%d err=%v, want 1", exists, err)
		}
		close(release2)
		waitFor(t, "current owner commits", func() bool { return o2.Stats().Committed == 1 })
		if n, err := client.LLen(context.Background(), o2.listKey(e.ShardKey)).Result(); err != nil || n != 0 {
			t.Fatalf("list length after current commit = %d/%v, want 0", n, err)
		}
	})
	t.Run("stale-fatal-deadletter", func(t *testing.T) {
		account := uniqueTestAccount()
		release1 := make(chan struct{})
		release2 := make(chan struct{})
		entered1 := make(chan struct{})
		entered2 := make(chan struct{})
		var once1, once2 sync.Once
		var deadCalls atomic.Int32
		o1, client := testOutboxWithAccount(t, account, Config{
			Workers: 1, PollInterval: time.Hour, MaxAttempts: 1, SendTimeout: 30 * time.Second, TurnTTL: 30 * time.Second,
			Send: func(context.Context, effect.Effect) error {
				once1.Do(func() { close(entered1) })
				<-release1
				return errors.New("fatal platform error")
			},
			OnDeadLetter: func(effect.Effect, error) { deadCalls.Add(1) },
		})
		o1.SetEpoch(1)
		if err := o1.Start(context.Background()); err != nil {
			t.Fatalf("Start o1: %v", err)
		}
		e := eff(account, "c1", "fence-dlq")
		if err := o1.Enqueue(context.Background(), e); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-entered1:
		case <-time.After(5 * time.Second):
			t.Fatal("o1 fatal send did not start")
		}
		o2, _ := testOutboxWithAccount(t, account, Config{
			Workers: 1, PollInterval: 10 * time.Millisecond, MaxAttempts: 1, SendTimeout: 30 * time.Second, TurnTTL: 30 * time.Second,
			Send: func(context.Context, effect.Effect) error {
				once2.Do(func() { close(entered2) })
				<-release2
				return nil
			},
		})
		o2.SetEpoch(2)
		if err := o2.Start(context.Background()); err != nil {
			t.Fatalf("Start o2: %v", err)
		}
		select {
		case <-entered2:
		case <-time.After(5 * time.Second):
			t.Fatal("o2 send did not start")
		}
		close(release1)
		waitFor(t, "stale dead-letter rejected", func() bool { return o1.Stats().TurnRejected >= 1 })
		if o1.Stats().DeadLettered != 0 || deadCalls.Load() != 0 {
			t.Fatalf("stale owner dead-lettered: stats=%+v calls=%d", o1.Stats(), deadCalls.Load())
		}
		if n, err := client.XLen(context.Background(), o1.prefix+"dlq").Result(); err != nil || n != 0 {
			t.Fatalf("DLQ length after stale dead-letter = %d/%v, want 0", n, err)
		}
		if n, err := client.LLen(context.Background(), o1.listKey(e.ShardKey)).Result(); err != nil || n != 1 {
			t.Fatalf("list length after stale dead-letter = %d/%v, want 1", n, err)
		}
		close(release2)
		waitFor(t, "current owner commits after stale fatal", func() bool { return o2.Stats().Committed == 1 })
	})
}

// TestStaleEpochCannotClaimTurnOrRenewWhileNewOwnerActive 覆盖 #397：
// 新 owner（更高 epoch）持有 turn 时，旧 epoch 不能 claim turn、不能续约旧 token，
// 也不能发送队列中的效果。
func TestStaleEpochCannotClaimTurnOrRenewWhileNewOwnerActive(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTurn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseTurn()

	var oldSends atomic.Int32
	account := uniqueTestAccount()
	oOld, _ := testOutboxWithAccount(t, account, Config{
		PollInterval: time.Hour,
		Send: func(context.Context, effect.Effect) error {
			oldSends.Add(1)
			return nil
		},
	})
	oOld.SetEpoch(1)
	if err := oOld.Start(context.Background()); err != nil {
		t.Fatalf("Start old: %v", err)
	}

	oNew, _ := testOutboxWithAccount(t, account, Config{
		PollInterval: 5 * time.Millisecond,
		Send: func(context.Context, effect.Effect) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return nil
		},
	})
	oNew.SetEpoch(2)
	if err := oNew.Start(context.Background()); err != nil {
		t.Fatalf("Start new: %v", err)
	}
	e := eff(account, "c1", "stale")
	if err := oNew.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("new owner did not claim turn")
	}

	// 新 owner 正持有 turn（epoch=2）并阻塞在 Send 内。
	before := oOld.Stats().Sent
	if empty, yielded := oOld.drainShard(dispatchJob{shard: e.ShardKey, batch: 1}); empty || yielded {
		t.Fatalf("stale drainShard = empty:%v yielded:%v, want false/false", empty, yielded)
	}
	if got := oOld.Stats().Sent; got != before || oldSends.Load() != 0 {
		t.Fatalf("stale owner sent effects: sent=%d oldSends=%d", got, oldSends.Load())
	}
	if oOld.renewTurn(e.ShardKey, "node-old|1|stale-token") {
		t.Fatal("stale turn token was renewed")
	}

	releaseTurn()
	waitFor(t, "new owner commit", func() bool { return oNew.Stats().Committed == 1 })
}

func TestDeadLetter(t *testing.T) {
	o, client := testOutbox(t, Config{
		MaxAttempts:   2,
		RetryDelay:    5 * time.Millisecond,
		MaxRetryDelay: 10 * time.Millisecond,
		Send:          func(context.Context, effect.Effect) error { return errors.New("platform down") },
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(o.cfg.Account, "c1", "dl1")
	if err := o.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, "dead letter", func() bool { return o.Stats().DeadLettered == 1 })

	msgs, err := client.XRange(context.Background(), o.prefix+"dlq", "-", "+").Result()
	if err != nil {
		t.Fatalf("XRange: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("dlq entries = %d, want 1", len(msgs))
	}
	if got := fmt.Sprint(msgs[0].Values["dedup"]); got != e.DedupKey {
		t.Fatalf("dlq dedup = %s, want %s", got, e.DedupKey)
	}
	var stored effect.Effect
	if err := jsonx.Unmarshal([]byte(fmt.Sprint(msgs[0].Values["json"])), &stored); err != nil {
		t.Fatalf("decode dlq effect: %v", err)
	}
	if stored.DedupKey != e.DedupKey || stored.ShardKey != e.ShardKey {
		t.Fatalf("stored = %+v", stored)
	}
	backlog, err := o.Backlog(context.Background())
	if err != nil {
		t.Fatalf("Backlog: %v", err)
	}
	if backlog.DeadLetters != 1 {
		t.Fatalf("backlog = %+v", backlog)
	}
}

func TestExpiredReplyDeadLettersImmediately(t *testing.T) {
	var calls atomic.Int32
	o, _ := testOutbox(t, Config{
		MaxAttempts: 3,
		Send: func(context.Context, effect.Effect) error {
			calls.Add(1)
			return effect.ErrReplyWindowExpired
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff(o.cfg.Account, "c1", "exp1")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, "dead letter", func() bool { return o.Stats().DeadLettered == 1 })
	if got := calls.Load(); got != 1 {
		t.Fatalf("send calls = %d, want 1", got)
	}
	if got := o.ExpiredReplies(); got != 1 {
		t.Fatalf("expired replies = %d, want 1", got)
	}
}

func TestDeadLetterRequeue(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	sent := make(chan effect.Effect, 1)
	o, _ := testOutbox(t, Config{
		MaxAttempts: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			if fail.Load() {
				return errors.New("platform down")
			}
			sent <- e
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(o.cfg.Account, "c1", "rq1")
	if err := o.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, "dead letter", func() bool { return o.Stats().DeadLettered == 1 })

	letters, err := o.DeadLetters(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("DeadLetters: %v", err)
	}
	if len(letters) != 1 || letters[0].DedupKey != e.DedupKey {
		t.Fatalf("letters = %+v", letters)
	}

	fail.Store(false)
	if _, err := o.Requeue(context.Background(), letters[0].StreamID); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	select {
	case got := <-sent:
		if got.DedupKey != e.DedupKey {
			t.Fatalf("sent = %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("requeued effect was not sent")
	}
	waitFor(t, "commit", func() bool { return o.Stats().Committed == 1 })

	if _, err := o.Requeue(context.Background(), "0-0"); !errors.Is(err, ErrDLQNotFound) {
		t.Fatalf("Requeue unknown = %v, want ErrDLQNotFound", err)
	}
}

func TestFallbackActive(t *testing.T) {
	var calls atomic.Int32
	sent := make(chan effect.Effect, 1)
	o, _ := testOutbox(t, Config{
		ReplyPolicy: effect.ReplyPolicyFallbackActive,
		Send: func(_ context.Context, e effect.Effect) error {
			if calls.Add(1) == 1 {
				return effect.ErrReplyWindowExpired
			}
			sent <- e
			return nil
		},
	})
	o.SetEpoch(1)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := eff(o.cfg.Account, "c1", "fb1")
	e.ReplyTo = "passive"
	if err := o.Enqueue(context.Background(), e); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case got := <-sent:
		if got.ReplyTo != "" {
			t.Fatalf("fallback ReplyTo = %q", got.ReplyTo)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fallback not sent")
	}
	waitFor(t, "commit", func() bool { return o.Stats().Committed == 1 })
	if calls.Load() != 2 || o.ExpiredReplies() != 0 {
		t.Fatalf("calls=%d expired=%d", calls.Load(), o.ExpiredReplies())
	}
}

// TestDispatchPagesPastDelayedShards 覆盖 #210：Workers=1 时，前两个 active shard
// 处于重试退避，后面的新 shard 仍必须被派发，不能被固定的 2*Workers 扫描窗口饿死。
func TestDispatchPagesPastDelayedShards(t *testing.T) {
	var mu sync.Mutex
	sent := make(map[string]int)
	o, _ := testOutbox(t, Config{
		Workers:       1,
		MaxAttempts:   10,
		RetryDelay:    30 * time.Second,
		MaxRetryDelay: 30 * time.Second,
		PollInterval:  20 * time.Millisecond,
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
