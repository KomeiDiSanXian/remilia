package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func dedupEvent(dedupKey, text string) event.Event {
	return event.Event{
		ID: "evt-" + dedupKey, DedupKey: dedupKey, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g", IsGroup: true},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newDedupTestEngine(store state.Store, ttl time.Duration, opts ...DedupOption) (*engine.Engine, *atomic.Int64) {
	eng := engine.New()
	var runs atomic.Int64
	eng.OnCommand(event.KindGroupMessage, "once").
		ID("once").
		Use(Dedup(store, ttl, opts...)).
		Handle(func(*engine.Context) error {
			runs.Add(1)
			return nil
		})
	return eng, &runs
}

// getBarrierStore 让前 parties 次目标 Get 都先读到同一个快照，再一起返回。
//
// 旧的非原子 Get-then-Put 会在所有 Get 都未命中后依次 Put，从而稳定地执行
// 多次 handler；原子 CAS claim 只有一个赢家。CASWithTTL 直接委托底层原子实现。
type getBarrierStore struct {
	state.Store
	parties int
	ns      string
	key     string

	mu       sync.Mutex
	arrived  int
	released chan struct{}
}

func newGetBarrierStore(inner state.Store, parties int, ns, key string) *getBarrierStore {
	return &getBarrierStore{
		Store:    inner,
		parties:  parties,
		ns:       ns,
		key:      key,
		released: make(chan struct{}),
	}
}

func (s *getBarrierStore) matches(ns, key string) bool {
	if s.ns != "" && s.ns != ns {
		return false
	}
	if s.key != "" && s.key != key {
		return false
	}
	return true
}

func (s *getBarrierStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	value, err := s.Store.Get(ctx, ns, key)
	if !s.matches(ns, key) {
		return value, err
	}
	s.mu.Lock()
	s.arrived++
	if s.arrived == s.parties {
		close(s.released)
	}
	s.mu.Unlock()
	select {
	case <-s.released:
		return value, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *getBarrierStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

func testEnvelopeKeyring(t *testing.T) *envelope.Keyring {
	t.Helper()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{0x31}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func newMiddlewareRedisStore(t *testing.T) state.Store {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis middleware dedup integration test")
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
		t.Fatalf("Ping Redis: %v", err)
	}
	prefix := testutil.UniqueName(t, "middleware-dedup:") + ":"
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		_ = client.Close()
		t.Fatalf("redisstore.Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 128).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	return store
}

func TestDedupConcurrentSameKeyExecutesOnceAcrossBackends(t *testing.T) {
	const workers = 8
	backends := []struct {
		name     string
		newStore func(t *testing.T) state.Store
	}{
		{name: "memory", newStore: func(*testing.T) state.Store { return state.NewMemory() }},
		{name: "file", newStore: func(t *testing.T) state.Store {
			s, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return s
		}},
		{name: "sqlite", newStore: func(t *testing.T) state.Store {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
		{name: "encrypted", newStore: func(t *testing.T) state.Store {
			s, err := encrypted.New(state.NewMemory(), encrypted.Config{
				Scope: "t/p/a", Keyring: testEnvelopeKeyring(t), AllowLegacyPlaintext: true,
			})
			if err != nil {
				t.Fatalf("encrypted.New: %v", err)
			}
			return s
		}},
		{name: "redis", newStore: newMiddlewareRedisStore},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			store := newGetBarrierStore(backend.newStore(t), workers, "", "")
			eng, runs := newDedupTestEngine(store, time.Hour)
			ev := dedupEvent("concurrent-same-key", "/once")
			start := make(chan struct{})
			errCh := make(chan error, workers)
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					<-start
					errCh <- eng.Process(t.Context(), ev)
				})
			}
			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				if err != nil {
					t.Fatalf("Process: %v", err)
				}
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("concurrent handler runs = %d, want 1", got)
			}
			// 顺序重投保持抑制，新 DedupKey 仍独立执行。
			if err := eng.Process(t.Context(), ev); err != nil {
				t.Fatalf("sequential duplicate: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after sequential duplicate = %d, want 1", got)
			}
			if err := eng.Process(t.Context(), dedupEvent("concurrent-other-key", "/once")); err != nil {
				t.Fatalf("new dedup key: %v", err)
			}
			if got := runs.Load(); got != 2 {
				t.Fatalf("handler runs after new key = %d, want 2", got)
			}
		})
	}
}

type dedupEmitter struct {
	mu     sync.Mutex
	texts  []string
	failOn error
}

func (e *dedupEmitter) Emit(_ context.Context, eff effect.Effect) error {
	if e.failOn != nil {
		return e.failOn
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *dedupEmitter) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.texts...)
}

func TestDedupSequentialDuplicateReturnsConfiguredReplyOrNoOp(t *testing.T) {
	t.Run("no reply", func(t *testing.T) {
		eng := engine.New()
		var runs atomic.Int64
		eng.OnCommand(event.KindGroupMessage, "once").
			ID("once").
			Use(Dedup(state.NewMemory(), time.Hour)).
			Handle(func(c *engine.Context) error {
				runs.Add(1)
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "handler"})
			})
		em := &dedupEmitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		ev := dedupEvent("no-reply", "/once")
		for range 3 {
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("Process: %v", err)
			}
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("handler runs = %d, want 1", got)
		}
		if got := em.snapshot(); len(got) != 1 || got[0] != "handler" {
			t.Fatalf("replies = %v, want [handler]", got)
		}
	})

	t.Run("configured reply", func(t *testing.T) {
		eng := engine.New()
		var runs atomic.Int64
		eng.OnCommand(event.KindGroupMessage, "once").
			ID("once").
			Use(Dedup(state.NewMemory(), time.Hour, WithDedupReply("duplicate"))).
			Handle(func(c *engine.Context) error {
				runs.Add(1)
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "handler"})
			})
		em := &dedupEmitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		ev := dedupEvent("with-reply", "/once")
		for range 3 {
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("Process: %v", err)
			}
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("handler runs = %d, want 1", got)
		}
		got := em.snapshot()
		want := []string{"handler", "duplicate", "duplicate"}
		if len(got) != len(want) {
			t.Fatalf("replies = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("replies = %v, want %v", got, want)
			}
		}
	})
}

func TestDedupPreservesNamespaceTTLAndEmptyKeyBypass(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	store := state.NewMemoryWithClock(func() time.Time { return now })
	eng, runs := newDedupTestEngine(store, 30*time.Second, WithDedupNamespace("custom-dedup"))
	ev := dedupEvent("ttl-event", "/once")
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	raw, err := store.Get(t.Context(), "custom-dedup", "once:ttl-event")
	if err != nil || string(raw) != "1" {
		t.Fatalf("claim value = (%q, %v), want (\"1\", nil)", raw, err)
	}
	if _, err := store.Get(t.Context(), "dedup", "once:ttl-event"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("default namespace unexpectedly written: %v", err)
	}
	now = now.Add(29 * time.Second)
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("duplicate before ttl: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs before ttl = %d, want 1", got)
	}
	now = now.Add(2 * time.Second)
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("after ttl expiry: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after ttl expiry = %d, want 2", got)
	}

	// ttl<=0 仍归一化为 24h 默认值，不得写成永久键。
	defaultNow := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	defaultStore := state.NewMemoryWithClock(func() time.Time { return defaultNow })
	defaultEng, defaultRuns := newDedupTestEngine(defaultStore, 0)
	defaultEv := dedupEvent("default-ttl", "/once")
	if err := defaultEng.Process(t.Context(), defaultEv); err != nil {
		t.Fatalf("default ttl first: %v", err)
	}
	defaultNow = defaultNow.Add(23 * time.Hour)
	if err := defaultEng.Process(t.Context(), defaultEv); err != nil {
		t.Fatalf("default ttl duplicate: %v", err)
	}
	if got := defaultRuns.Load(); got != 1 {
		t.Fatalf("default ttl runs before expiry = %d, want 1", got)
	}
	defaultNow = defaultNow.Add(2 * time.Hour)
	if err := defaultEng.Process(t.Context(), defaultEv); err != nil {
		t.Fatalf("default ttl after expiry: %v", err)
	}
	if got := defaultRuns.Load(); got != 2 {
		t.Fatalf("default ttl runs after expiry = %d, want 2", got)
	}

	// 空 DedupKey 在 store 完全不可用时也必须直接绕过 dedup 调用 handler。
	broken := &alwaysFailDedupStore{Store: state.NewMemory(), err: errors.New("store unavailable")}
	bypassEng, bypassRuns := newDedupTestEngine(broken, time.Hour)
	for i := range 3 {
		ev := dedupEvent("", "/once")
		ev.ID = fmt.Sprintf("empty-%d", i)
		if err := bypassEng.Process(t.Context(), ev); err != nil {
			t.Fatalf("empty dedup key process %d: %v", i, err)
		}
	}
	if got := bypassRuns.Load(); got != 3 {
		t.Fatalf("empty DedupKey handler runs = %d, want 3", got)
	}
	if got := broken.calls.Load(); got != 0 {
		t.Fatalf("empty DedupKey touched store %d times, want 0", got)
	}
}

type alwaysFailDedupStore struct {
	state.Store
	err   error
	calls atomic.Int64
}

func (s *alwaysFailDedupStore) Get(context.Context, string, string) ([]byte, error) {
	s.calls.Add(1)
	return nil, s.err
}

func (s *alwaysFailDedupStore) Put(context.Context, string, string, []byte, ...state.Opt) error {
	s.calls.Add(1)
	return s.err
}

func (s *alwaysFailDedupStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	s.calls.Add(1)
	return false, s.err
}

func (s *alwaysFailDedupStore) CASWithTTL(context.Context, string, string, []byte, []byte, time.Duration) (bool, error) {
	s.calls.Add(1)
	return false, s.err
}

// plainClaimStore 隐藏 TTLCAS 扩展，验证自定义 Store 的原子 CAS 回退路径。
type plainClaimStore struct {
	state.Store
	mu    sync.Mutex
	ttls  map[string]time.Duration
	putNS map[string]string
}

func newPlainClaimStore(inner state.Store) *plainClaimStore {
	return &plainClaimStore{Store: inner, ttls: make(map[string]time.Duration), putNS: make(map[string]string)}
}

func (s *plainClaimStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	ttl := state.TTL(opts...)
	s.mu.Lock()
	s.ttls[key] = ttl
	s.putNS[key] = namespace
	s.mu.Unlock()
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *plainClaimStore) recordedTTL(key string) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ttl, ok := s.ttls[key]
	return ttl, ok
}

func TestDedupPlainStoreFallbackPreservesTTLAndNamespace(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	inner := state.NewMemoryWithClock(func() time.Time { return now })
	store := newPlainClaimStore(inner)
	eng, runs := newDedupTestEngine(store, 45*time.Second, WithDedupNamespace("fallback-ns"))
	ev := dedupEvent("fallback-key", "/once")
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	ttl, ok := store.recordedTTL("once:fallback-key")
	if !ok || ttl != 45*time.Second {
		t.Fatalf("fallback Put TTL = (%v, %v), want (45s, true)", ttl, ok)
	}
	store.mu.Lock()
	ns := store.putNS["once:fallback-key"]
	store.mu.Unlock()
	if ns != "fallback-ns" {
		t.Fatalf("fallback Put namespace = %q, want fallback-ns", ns)
	}
	now = now.Add(44 * time.Second)
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("duplicate before ttl: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs before ttl = %d, want 1", got)
	}
	now = now.Add(2 * time.Second)
	if err := eng.Process(t.Context(), ev); err != nil {
		t.Fatalf("after ttl: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after ttl = %d, want 2", got)
	}
}

type getFailingStore struct {
	state.Store
	err  error
	fail atomic.Bool
}

func (s *getFailingStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	if s.fail.Load() {
		return nil, s.err
	}
	return s.Store.Get(ctx, ns, key)
}

type casFailingStore struct {
	state.Store
	err  error
	fail atomic.Bool
}

func (s *casFailingStore) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	if s.fail.Load() {
		return false, s.err
	}
	return s.Store.CAS(ctx, ns, key, old, new)
}

type ttlCASFailingStore struct {
	state.Store
	err  error
	fail atomic.Bool
}

func (s *ttlCASFailingStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if s.fail.Load() {
		return false, s.err
	}
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

type putFailingStore struct {
	state.Store
	err  error
	fail atomic.Bool
}

func (s *putFailingStore) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	if s.fail.CompareAndSwap(true, false) {
		return s.err
	}
	return s.Store.Put(ctx, ns, key, value, opts...)
}

func TestDedupStoreErrorsReturnErrorWithoutHandlerAndRetryRecovers(t *testing.T) {
	injected := errors.New("injected dedup store error")
	cases := []struct {
		name  string
		build func(t *testing.T) (state.Store, func())
	}{
		{
			name: "get error",
			build: func(t *testing.T) (state.Store, func()) {
				store := &getFailingStore{Store: state.NewMemory(), err: injected}
				store.fail.Store(true)
				return store, func() { store.fail.Store(false) }
			},
		},
		{
			name: "cas error",
			build: func(t *testing.T) (state.Store, func()) {
				store := &casFailingStore{Store: state.NewMemory(), err: injected}
				store.fail.Store(true)
				return store, func() { store.fail.Store(false) }
			},
		},
		{
			name: "ttl cas error",
			build: func(t *testing.T) (state.Store, func()) {
				store := &ttlCASFailingStore{Store: state.NewMemory(), err: injected}
				store.fail.Store(true)
				return store, func() { store.fail.Store(false) }
			},
		},
		{
			name: "put ttl error releases claim",
			build: func(t *testing.T) (state.Store, func()) {
				store := &putFailingStore{Store: state.NewMemory(), err: injected}
				store.fail.Store(true)
				// 首次 Put 失败后已自动恢复，无需额外操作。
				return store, func() {}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, recoverStore := tc.build(t)
			eng, runs := newDedupTestEngine(store, time.Hour)
			ev := dedupEvent("error-key", "/once")
			err := eng.Process(t.Context(), ev)
			if !errors.Is(err, injected) {
				t.Fatalf("Process error = %v, want injected error", err)
			}
			if got := runs.Load(); got != 0 {
				t.Fatalf("handler runs after claim error = %d, want 0", got)
			}
			recoverStore()
			if _, err := store.Get(t.Context(), "dedup", "once:error-key"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("stale claim key after failed claim: %v", err)
			}
			if err := eng.Process(t.Context(), ev); err != nil {
				t.Fatalf("retry after recovery: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after recovery = %d, want 1", got)
			}
			// 回收后继续遵循幂等语义。
			if err := eng.Process(t.Context(), ev); err != nil {
				t.Fatalf("duplicate after recovery: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after duplicate = %d, want 1", got)
			}
		})
	}
}

// blockOnceClaimStore 在首次 CASWithTTL 时阻塞到 ctx 取消，用于验证取消路径。
type blockOnceClaimStore struct {
	state.Store
	entered chan struct{}
	once    sync.Once
}

func (s *blockOnceClaimStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	block := false
	s.once.Do(func() {
		block = true
		close(s.entered)
	})
	if block {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

// cancelAfterClaimStore 在首次 claim 成功后立刻取消调用方 context。
type cancelAfterClaimStore struct {
	state.Store
	cancel context.CancelFunc
	once   sync.Once
}

func (s *cancelAfterClaimStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	ok, err := state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
	if ok && err == nil {
		s.once.Do(s.cancel)
	}
	return ok, err
}

func TestDedupCancellationDuringClaimDoesNotRunHandlerOrLeaveStaleKey(t *testing.T) {
	t.Run("canceled before claim", func(t *testing.T) {
		eng, runs := newDedupTestEngine(state.NewMemory(), time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ev := dedupEvent("pre-canceled", "/once")
		err := eng.Process(ctx, ev)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Process error = %v, want context.Canceled", err)
		}
		if got := runs.Load(); got != 0 {
			t.Fatalf("handler runs = %d, want 0", got)
		}
		if err := eng.Process(context.Background(), ev); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("handler runs after retry = %d, want 1", got)
		}
	})

	t.Run("canceled while claim blocked", func(t *testing.T) {
		store := &blockOnceClaimStore{
			Store:   state.NewMemory(),
			entered: make(chan struct{}),
		}
		eng, runs := newDedupTestEngine(store, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		ev := dedupEvent("blocked-cancel", "/once")
		result := make(chan error, 1)
		go func() { result <- eng.Process(ctx, ev) }()
		<-store.entered
		cancel()
		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Process error = %v, want context.Canceled", err)
		}
		if got := runs.Load(); got != 0 {
			t.Fatalf("handler runs = %d, want 0", got)
		}
		if err := eng.Process(context.Background(), ev); err != nil {
			t.Fatalf("retry after canceled claim: %v", err)
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("handler runs after retry = %d, want 1", got)
		}
	})

	t.Run("canceled after claim releases claim", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		store := &cancelAfterClaimStore{Store: state.NewMemory(), cancel: cancel}
		eng, runs := newDedupTestEngine(store, time.Hour)
		ev := dedupEvent("cancel-after-claim", "/once")
		err := eng.Process(ctx, ev)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Process error = %v, want context.Canceled", err)
		}
		if got := runs.Load(); got != 0 {
			t.Fatalf("handler runs = %d, want 0", got)
		}
		if _, err := store.Get(context.Background(), "dedup", "once:cancel-after-claim"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("stale claim after cancellation: %v", err)
		}
		if err := eng.Process(context.Background(), ev); err != nil {
			t.Fatalf("retry after cancellation: %v", err)
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("handler runs after retry = %d, want 1", got)
		}
	})
}

func TestDedupClaimSurvivesPersistentStoreReopen(t *testing.T) {
	ev := dedupEvent("reopen-key", "/once")
	newEv := dedupEvent("reopen-other", "/once")

	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		first, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open first: %v", err)
		}
		eng1, runs1 := newDedupTestEngine(first, time.Hour)
		if err := eng1.Process(t.Context(), ev); err != nil {
			t.Fatalf("first process: %v", err)
		}
		if got := runs1.Load(); got != 1 {
			t.Fatalf("first runs = %d, want 1", got)
		}

		reopened, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open reopened: %v", err)
		}
		eng2, runs2 := newDedupTestEngine(reopened, time.Hour)
		if err := eng2.Process(t.Context(), ev); err != nil {
			t.Fatalf("duplicate after reopen: %v", err)
		}
		if got := runs2.Load(); got != 0 {
			t.Fatalf("duplicate handler runs after reopen = %d, want 0", got)
		}
		if err := eng2.Process(t.Context(), newEv); err != nil {
			t.Fatalf("new event after reopen: %v", err)
		}
		if got := runs2.Load(); got != 1 {
			t.Fatalf("new event handler runs after reopen = %d, want 1", got)
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.db")
		first, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			t.Fatalf("Open first: %v", err)
		}
		eng1, runs1 := newDedupTestEngine(first, time.Hour)
		if err := eng1.Process(t.Context(), ev); err != nil {
			t.Fatalf("first process: %v", err)
		}
		if got := runs1.Load(); got != 1 {
			t.Fatalf("first runs = %d, want 1", got)
		}
		if err := first.Close(); err != nil {
			t.Fatalf("Close first: %v", err)
		}

		reopened, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			t.Fatalf("Open reopened: %v", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		eng2, runs2 := newDedupTestEngine(reopened, time.Hour)
		if err := eng2.Process(t.Context(), ev); err != nil {
			t.Fatalf("duplicate after reopen: %v", err)
		}
		if got := runs2.Load(); got != 0 {
			t.Fatalf("duplicate handler runs after reopen = %d, want 0", got)
		}
		if err := eng2.Process(t.Context(), newEv); err != nil {
			t.Fatalf("new event after reopen: %v", err)
		}
		if got := runs2.Load(); got != 1 {
			t.Fatalf("new event handler runs after reopen = %d, want 1", got)
		}
	})
}

func TestDedupSameEventDifferentHandlerIDsStayIndependent(t *testing.T) {
	store := state.NewMemory()
	eng := engine.New()
	var firstRuns, secondRuns atomic.Int64
	eng.OnCommand(event.KindGroupMessage, "once").
		ID("first").
		Use(Dedup(store, time.Hour)).
		Handle(func(*engine.Context) error {
			firstRuns.Add(1)
			return nil
		})
	eng.OnCommand(event.KindGroupMessage, "once").
		ID("second").
		Use(Dedup(store, time.Hour)).
		Handle(func(*engine.Context) error {
			secondRuns.Add(1)
			return nil
		})
	ev := dedupEvent("shared-dedup", "/once")
	for range 2 {
		if err := eng.Process(t.Context(), ev); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if firstRuns.Load() != 1 || secondRuns.Load() != 1 {
		t.Fatalf("handler runs = (%d, %d), want (1, 1)", firstRuns.Load(), secondRuns.Load())
	}
}

// 确认修复后的错误文本仍带 middleware: dedup 前缀，便于上层分类。
func TestDedupErrorWrapsPrefix(t *testing.T) {
	injected := errors.New("boom")
	store := &getFailingStore{Store: state.NewMemory(), err: injected}
	store.fail.Store(true)
	eng, runs := newDedupTestEngine(store, time.Hour)
	err := eng.Process(t.Context(), dedupEvent("prefix", "/once"))
	if err == nil || !strings.Contains(err.Error(), "middleware: dedup:") {
		t.Fatalf("error = %v, want middleware: dedup prefix", err)
	}
	if !errors.Is(err, injected) {
		t.Fatalf("error = %v, want wrapped injected error", err)
	}
	if runs.Load() != 0 {
		t.Fatalf("handler runs = %d, want 0", runs.Load())
	}
}
