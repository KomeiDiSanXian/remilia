package middleware

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func cooldownEvent(user string) event.Event {
	return event.Event{
		ID: "evt-" + user, DedupKey: "cooldown-key-" + user, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g", IsGroup: true},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/daily"}},
	}
}

func newCooldownTestEngine(store state.Store, d time.Duration, em *dedupEmitter, opts ...CooldownOption) (*engine.Engine, *atomic.Int64) {
	eng := engine.New()
	var runs atomic.Int64
	eng.OnCommand(event.KindGroupMessage, "daily").
		ID("daily").
		Use(Cooldown(store, d, opts...)).
		Handle(func(*engine.Context) error {
			runs.Add(1)
			return nil
		})
	return eng, &runs
}

func TestCooldownConcurrentSameKeyExecutesOnceAcrossBackends(t *testing.T) {
	const (
		workers = 8
		message = "cooldown-active"
	)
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
			em := &dedupEmitter{}
			eng, runs := newCooldownTestEngine(store, time.Hour, em, WithCooldownMessage(message))
			ev := cooldownEvent("u1")
			start := make(chan struct{})
			errCh := make(chan error, workers)
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					<-start
					ctx := engine.WithEmitter(context.Background(), em)
					errCh <- eng.Process(ctx, ev)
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
			replies := em.snapshot()
			if len(replies) != workers-1 {
				t.Fatalf("cooldown replies = %v, want %d configured messages", replies, workers-1)
			}
			for i, reply := range replies {
				if reply != message {
					t.Fatalf("cooldown reply[%d] = %q, want %q", i, reply, message)
				}
			}
			// 顺序重投仍命中冷却并返回配置消息，不执行 handler。
			ctx := engine.WithEmitter(context.Background(), em)
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("sequential duplicate: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after sequential duplicate = %d, want 1", got)
			}
			if got := len(em.snapshot()); got != workers {
				t.Fatalf("replies after sequential duplicate = %d, want %d", got, workers)
			}
			// 其他用户键互不冲突。
			if err := eng.Process(ctx, cooldownEvent("u2")); err != nil {
				t.Fatalf("other user: %v", err)
			}
			if got := runs.Load(); got != 2 {
				t.Fatalf("handler runs after other user = %d, want 2", got)
			}
			if got := len(em.snapshot()); got != workers {
				t.Fatalf("other user unexpectedly replied: replies = %v", em.snapshot())
			}
		})
	}
}

func TestCooldownStoreErrorsReturnErrorWithoutHandlerAndRetryRecovers(t *testing.T) {
	injected := errors.New("injected cooldown store error")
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
				return store, func() {}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, recoverStore := tc.build(t)
			em := &dedupEmitter{}
			eng, runs := newCooldownTestEngine(store, time.Hour, em)
			ctx := engine.WithEmitter(context.Background(), em)
			ev := cooldownEvent("u1")
			err := eng.Process(ctx, ev)
			if !errors.Is(err, injected) {
				t.Fatalf("Process error = %v, want injected error", err)
			}
			if !strings.Contains(err.Error(), "middleware: cooldown:") {
				t.Fatalf("Process error = %v, want middleware: cooldown prefix", err)
			}
			if got := runs.Load(); got != 0 {
				t.Fatalf("handler runs after claim error = %d, want 0", got)
			}
			recoverStore()
			if _, err := store.Get(ctx, "cooldown", "daily:u1"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("stale claim key after failed claim: %v", err)
			}
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("retry after recovery: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after recovery = %d, want 1", got)
			}
			// 回收后继续遵循冷却语义并返回默认消息。
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("duplicate after recovery: %v", err)
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("handler runs after duplicate = %d, want 1", got)
			}
			replies := em.snapshot()
			if len(replies) != 1 || replies[0] != defaultCooldownMessage {
				t.Fatalf("cooldown replies = %v, want [%s]", replies, defaultCooldownMessage)
			}
		})
	}
}

func TestCooldownCancellationDoesNotRunHandlerOrLeaveStaleKey(t *testing.T) {
	t.Run("canceled before claim", func(t *testing.T) {
		eng, runs := newCooldownTestEngine(state.NewMemory(), time.Hour, &dedupEmitter{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ev := cooldownEvent("u1")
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
		eng, runs := newCooldownTestEngine(store, time.Hour, &dedupEmitter{})
		ctx, cancel := context.WithCancel(context.Background())
		ev := cooldownEvent("u1")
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
		eng, runs := newCooldownTestEngine(store, time.Hour, &dedupEmitter{})
		ev := cooldownEvent("u1")
		err := eng.Process(ctx, ev)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Process error = %v, want context.Canceled", err)
		}
		if got := runs.Load(); got != 0 {
			t.Fatalf("handler runs = %d, want 0", got)
		}
		if _, err := store.Get(context.Background(), "cooldown", "daily:u1"); !errors.Is(err, state.ErrNotFound) {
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

func TestCooldownPreservesTTLNamespaceMessageAndDefaultTTL(t *testing.T) {
	now := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	store := state.NewMemoryWithClock(func() time.Time { return now })
	em := &dedupEmitter{}
	eng, runs := newCooldownTestEngine(store, 30*time.Second, em,
		WithCooldownNamespace("custom-cooldown"), WithCooldownMessage("wait"))
	ctx := engine.WithEmitter(context.Background(), em)
	ev := cooldownEvent("u1")
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("first handler runs = %d, want 1", got)
	}
	raw, err := store.Get(context.Background(), "custom-cooldown", "daily:u1")
	if err != nil || string(raw) != "1" {
		t.Fatalf("claim value = (%q, %v), want (\"1\", nil)", raw, err)
	}
	if _, err := store.Get(context.Background(), "cooldown", "daily:u1"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("default namespace unexpectedly written: %v", err)
	}
	now = now.Add(29 * time.Second)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("duplicate before ttl: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs before ttl = %d, want 1", got)
	}
	if replies := em.snapshot(); len(replies) != 1 || replies[0] != "wait" {
		t.Fatalf("custom cooldown replies = %v, want [wait]", replies)
	}
	now = now.Add(2 * time.Second)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("after ttl expiry: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after ttl expiry = %d, want 2", got)
	}

	// 空选项值被忽略；0 TTL 回退到 1 分钟默认值并返回默认提示。
	defaultNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	defaultStore := state.NewMemoryWithClock(func() time.Time { return defaultNow })
	defaultEm := &dedupEmitter{}
	defaultEng, defaultRuns := newCooldownTestEngine(defaultStore, 0, defaultEm,
		WithCooldownNamespace(""), WithCooldownMessage(""))
	defaultCtx := engine.WithEmitter(context.Background(), defaultEm)
	defaultEv := cooldownEvent("u2")
	if err := defaultEng.Process(defaultCtx, defaultEv); err != nil {
		t.Fatalf("default first: %v", err)
	}
	raw, err = defaultStore.Get(context.Background(), "cooldown", "daily:u2")
	if err != nil || string(raw) != "1" {
		t.Fatalf("default claim = (%q, %v), want (\"1\", nil)", raw, err)
	}
	defaultNow = defaultNow.Add(defaultCooldownTTL - time.Second)
	if err := defaultEng.Process(defaultCtx, defaultEv); err != nil {
		t.Fatalf("default duplicate before ttl: %v", err)
	}
	if got := defaultRuns.Load(); got != 1 {
		t.Fatalf("default runs before ttl = %d, want 1", got)
	}
	if replies := defaultEm.snapshot(); len(replies) != 1 || replies[0] != defaultCooldownMessage {
		t.Fatalf("default replies = %v, want [%s]", replies, defaultCooldownMessage)
	}
	defaultNow = defaultNow.Add(2 * time.Second)
	if err := defaultEng.Process(defaultCtx, defaultEv); err != nil {
		t.Fatalf("default after ttl: %v", err)
	}
	if got := defaultRuns.Load(); got != 2 {
		t.Fatalf("default runs after ttl = %d, want 2", got)
	}
}

func TestCooldownPlainStoreFallbackPreservesTTLAndNamespace(t *testing.T) {
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	inner := state.NewMemoryWithClock(func() time.Time { return now })
	store := newPlainClaimStore(inner)
	em := &dedupEmitter{}
	eng, runs := newCooldownTestEngine(store, 45*time.Second, em, WithCooldownNamespace("plain-cd"))
	ctx := engine.WithEmitter(context.Background(), em)
	ev := cooldownEvent("u1")
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	ttl, ok := store.recordedTTL("daily:u1")
	if !ok || ttl != 45*time.Second {
		t.Fatalf("fallback Put TTL = (%v, %v), want (45s, true)", ttl, ok)
	}
	store.mu.Lock()
	ns := store.putNS["daily:u1"]
	store.mu.Unlock()
	if ns != "plain-cd" {
		t.Fatalf("fallback Put namespace = %q, want plain-cd", ns)
	}
	now = now.Add(44 * time.Second)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("duplicate before ttl: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs before ttl = %d, want 1", got)
	}
	if replies := em.snapshot(); len(replies) != 1 || replies[0] != defaultCooldownMessage {
		t.Fatalf("fallback duplicate replies = %v, want [%s]", replies, defaultCooldownMessage)
	}
	now = now.Add(2 * time.Second)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("after ttl: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after ttl = %d, want 2", got)
	}
}

func TestCooldownKeysIsolateHandlerAndUser(t *testing.T) {
	store := state.NewMemory()
	em := &dedupEmitter{}
	eng := engine.New()
	var firstRuns, secondRuns atomic.Int64
	eng.OnCommand(event.KindGroupMessage, "daily").
		ID("first").
		Use(Cooldown(store, time.Hour)).
		Handle(func(*engine.Context) error {
			firstRuns.Add(1)
			return nil
		})
	eng.OnCommand(event.KindGroupMessage, "daily").
		ID("second").
		Use(Cooldown(store, time.Hour)).
		Handle(func(*engine.Context) error {
			secondRuns.Add(1)
			return nil
		})
	ctx := engine.WithEmitter(context.Background(), em)
	ev := cooldownEvent("u1")
	for range 2 {
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("Process u1: %v", err)
		}
	}
	if firstRuns.Load() != 1 || secondRuns.Load() != 1 {
		t.Fatalf("handler runs = (%d, %d), want (1, 1)", firstRuns.Load(), secondRuns.Load())
	}
	if replies := em.snapshot(); len(replies) != 2 {
		t.Fatalf("duplicate replies = %v, want 2", replies)
	}
	if err := eng.Process(ctx, cooldownEvent("u2")); err != nil {
		t.Fatalf("Process u2: %v", err)
	}
	if firstRuns.Load() != 2 || secondRuns.Load() != 2 {
		t.Fatalf("handler runs after u2 = (%d, %d), want (2, 2)", firstRuns.Load(), secondRuns.Load())
	}
	if replies := em.snapshot(); len(replies) != 2 {
		t.Fatalf("u2 unexpectedly replied: %v", replies)
	}
}

func TestCooldownClaimSurvivesPersistentStoreReopen(t *testing.T) {
	ev := cooldownEvent("u1")
	otherUser := cooldownEvent("u2")

	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		first, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open first: %v", err)
		}
		em1 := &dedupEmitter{}
		eng1, runs1 := newCooldownTestEngine(first, time.Hour, em1)
		if err := eng1.Process(engine.WithEmitter(context.Background(), em1), ev); err != nil {
			t.Fatalf("first process: %v", err)
		}
		if got := runs1.Load(); got != 1 {
			t.Fatalf("first runs = %d, want 1", got)
		}

		reopened, err := filestore.Open(filestore.Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open reopened: %v", err)
		}
		em2 := &dedupEmitter{}
		eng2, runs2 := newCooldownTestEngine(reopened, time.Hour, em2)
		ctx2 := engine.WithEmitter(context.Background(), em2)
		if err := eng2.Process(ctx2, ev); err != nil {
			t.Fatalf("duplicate after reopen: %v", err)
		}
		if got := runs2.Load(); got != 0 {
			t.Fatalf("duplicate handler runs after reopen = %d, want 0", got)
		}
		if replies := em2.snapshot(); len(replies) != 1 || replies[0] != defaultCooldownMessage {
			t.Fatalf("cooldown replies after reopen = %v, want [%s]", replies, defaultCooldownMessage)
		}
		if err := eng2.Process(ctx2, otherUser); err != nil {
			t.Fatalf("other user after reopen: %v", err)
		}
		if got := runs2.Load(); got != 1 {
			t.Fatalf("other user handler runs after reopen = %d, want 1", got)
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.db")
		first, err := sqlitestore.Open(sqlitestore.Config{Path: path})
		if err != nil {
			t.Fatalf("Open first: %v", err)
		}
		em1 := &dedupEmitter{}
		eng1, runs1 := newCooldownTestEngine(first, time.Hour, em1)
		if err := eng1.Process(engine.WithEmitter(context.Background(), em1), ev); err != nil {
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
		em2 := &dedupEmitter{}
		eng2, runs2 := newCooldownTestEngine(reopened, time.Hour, em2)
		ctx2 := engine.WithEmitter(context.Background(), em2)
		if err := eng2.Process(ctx2, ev); err != nil {
			t.Fatalf("duplicate after reopen: %v", err)
		}
		if got := runs2.Load(); got != 0 {
			t.Fatalf("duplicate handler runs after reopen = %d, want 0", got)
		}
		if replies := em2.snapshot(); len(replies) != 1 || replies[0] != defaultCooldownMessage {
			t.Fatalf("cooldown replies after reopen = %v, want [%s]", replies, defaultCooldownMessage)
		}
		if err := eng2.Process(ctx2, otherUser); err != nil {
			t.Fatalf("other user after reopen: %v", err)
		}
		if got := runs2.Load(); got != 1 {
			t.Fatalf("other user handler runs after reopen = %d, want 1", got)
		}
	})
}
