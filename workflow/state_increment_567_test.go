package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// incrementBarrierStore 让目标 key 的前 parties 次并发读取同步拿到同一旧值，
// 用于确定性复现旧 Get+Put 实现的丢失更新，无 time.Sleep。
type incrementBarrierStore struct {
	state.Store
	ns      string
	key     string
	parties int

	mu       sync.Mutex
	arrived  int
	released chan struct{}
}

func newIncrementBarrierStore(inner state.Store, parties int, ns, key string) *incrementBarrierStore {
	return &incrementBarrierStore{
		Store:    inner,
		ns:       ns,
		key:      key,
		parties:  parties,
		released: make(chan struct{}),
	}
}

func (s *incrementBarrierStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	value, err := s.Store.Get(ctx, ns, key)
	if ns != s.ns || key != s.key {
		return value, err
	}
	s.mu.Lock()
	if s.arrived >= s.parties {
		s.mu.Unlock()
		return value, err
	}
	s.arrived++
	if s.arrived == s.parties {
		close(s.released)
	}
	released := s.released
	s.mu.Unlock()
	select {
	case <-released:
		return value, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *incrementBarrierStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

type alwaysConflictStore struct {
	state.Store
	casCalls atomic.Int32
	putCalls atomic.Int32
}

func (s *alwaysConflictStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	s.casCalls.Add(1)
	return false, nil
}

func (s *alwaysConflictStore) CASWithTTL(context.Context, string, string, []byte, []byte, time.Duration) (bool, error) {
	s.casCalls.Add(1)
	return false, nil
}

func (s *alwaysConflictStore) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	s.putCalls.Add(1)
	return s.Store.Put(ctx, ns, key, value, opts...)
}

type cancelOnCASStore struct {
	state.Store
	cancel   context.CancelFunc
	casCalls atomic.Int32
}

func (s *cancelOnCASStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	if s.casCalls.Add(1) == 1 {
		s.cancel()
	}
	return false, nil
}

func incrementRuleDoc(t *testing.T, scope, key string, delta int, ttl string, dryRun bool, maxConcurrency int) *Document {
	t.Helper()
	action := map[string]any{
		"type": "state", "op": "increment", "scope": scope, "key": key, "delta": delta,
	}
	if ttl != "" {
		action["ttl"] = ttl
	}
	raw := map[string]any{
		"version": 1,
		"dry_run": dryRun,
		"rules": []any{map[string]any{
			"id":      "inc",
			"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{action},
		}},
	}
	if maxConcurrency > 0 {
		raw["limits"] = map[string]any{"max_concurrency": maxConcurrency}
	}
	return executorDoc(t, raw)
}

func TestStateIncrementConcurrentRulesAcrossBackends567(t *testing.T) {
	const workers = 8
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fullKey := StateKey("account", account, "12345", "quota")
	doc := incrementRuleDoc(t, "account", "quota", 1, "", false, workers)

	backends := []struct {
		name     string
		newStore func(*testing.T) state.Store
	}{
		{
			name: "memory",
			newStore: func(*testing.T) state.Store {
				return state.NewMemory()
			},
		},
		{
			name: "file",
			newStore: func(t *testing.T) state.Store {
				store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return store
			},
		},
		{
			name: "sqlite",
			newStore: func(t *testing.T) state.Store {
				store, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name: "redis",
			newStore: func(t *testing.T) state.Store {
				raw := os.Getenv("REDIS_URL")
				if raw == "" {
					t.Skip("REDIS_URL not set; skipping Redis state increment contract test")
				}
				opt, err := redis.ParseURL(raw)
				if err != nil {
					t.Fatalf("redis.ParseURL: %v", err)
				}
				client := redis.NewClient(opt)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.Ping(ctx).Err(); err != nil {
					_ = client.Close()
					t.Fatalf("redis Ping: %v", err)
				}
				prefix := testutil.UniqueName(t, "testworkflow-inc:") + ":"
				store, err := redisstore.Open(t.Context(), redisstore.Config{Client: client, Prefix: prefix})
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
			},
		},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			inner := backend.newStore(t)
			barrier := newIncrementBarrierStore(inner, workers, DefaultNamespace, fullKey)
			emit := &testEmitter{}
			exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Store = barrier })

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			start := make(chan struct{})
			errCh := make(chan error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					ev := executorEvent(event.KindGroupMessage, "hi", fmt.Sprintf("inc-%d", i))
					ev.ID = fmt.Sprintf("evt-inc-%d", i)
					ev.Chat.ID = fmt.Sprintf("chat-%d", i)
					<-start
					if err := exec.ExecuteEvent(engine.NewContext(ctx, ev, emit)); err != nil {
						errCh <- err
					}
				})
			}
			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("ExecuteEvent: %v", err)
			}
			raw, err := inner.Get(ctx, DefaultNamespace, fullKey)
			if err != nil {
				t.Fatalf("read final counter: %v", err)
			}
			want := strconv.Itoa(workers)
			if string(raw) != want {
				t.Fatalf("concurrent increment final value = %q, want %q", raw, want)
			}
			if got := exec.Stats().Runs["inc"]; got != workers {
				t.Fatalf("rule runs = %d, want %d", got, workers)
			}
			if got := exec.Stats().Failures["inc"]; got != 0 {
				t.Fatalf("rule failures = %d, want 0", got)
			}
		})
	}
}

// 回归 #567：覆盖 CAS 冲突耗尽、取消、非整数目标、原始字节 CAS 比较
// 与 TTL 刷新/过期语义。
func TestStateIncrementConflictExhaustionCancellationAndErrors567(t *testing.T) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fullKey := StateKey("chat", account, "12345", "counter")
	doc := incrementRuleDoc(t, "chat", "counter", 1, "", false, 0)

	compiledAction := func(exec *Executor) (*compiledDocument, *compiledAction, event.Event, map[string]any) {
		comp := exec.Document().compiled
		cr := comp.rules[0]
		ev := executorEvent(event.KindGroupMessage, "hi", "direct-inc")
		return comp, &cr.actions[0], ev, exec.templateData(ev, cr.rule.ID)
	}

	t.Run("conflict exhaustion returns clear error and makes no write", func(t *testing.T) {
		inner := state.NewMemory()
		if err := inner.Put(t.Context(), DefaultNamespace, fullKey, []byte("0")); err != nil {
			t.Fatal(err)
		}
		conflict := &alwaysConflictStore{Store: inner}
		exec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.Store = conflict })
		comp, ca, ev, data := compiledAction(exec)
		err := exec.doStateAction(t.Context(), comp, ca, ev, data, false)
		if err == nil || !errors.Is(err, errStateIncrementConflict) {
			t.Fatalf("conflict exhaustion error = %v, want errStateIncrementConflict", err)
		}
		if !strings.Contains(err.Error(), strconv.Itoa(stateIncrementMaxCASAttempts)) {
			t.Fatalf("conflict error = %q, want attempt count %d", err, stateIncrementMaxCASAttempts)
		}
		if got := conflict.casCalls.Load(); got != stateIncrementMaxCASAttempts {
			t.Fatalf("CAS attempts = %d, want %d", got, stateIncrementMaxCASAttempts)
		}
		if got := conflict.putCalls.Load(); got != 0 {
			t.Fatalf("Put calls = %d, want 0", got)
		}
		raw, err := inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "0" {
			t.Fatalf("value after conflict = %q, %v; want unchanged 0", raw, err)
		}
	})

	t.Run("pre-canceled context returns cancellation without CAS", func(t *testing.T) {
		inner := state.NewMemory()
		conflict := &alwaysConflictStore{Store: inner}
		exec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.Store = conflict })
		comp, ca, ev, data := compiledAction(exec)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := exec.doStateAction(ctx, comp, ca, ev, data, false)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled increment error = %v, want context.Canceled", err)
		}
		if got := conflict.casCalls.Load(); got != 0 {
			t.Fatalf("CAS calls after pre-cancel = %d, want 0", got)
		}
	})

	t.Run("canceled mid-loop stops without write", func(t *testing.T) {
		inner := state.NewMemory()
		if err := inner.Put(t.Context(), DefaultNamespace, fullKey, []byte("0")); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		conflict := &cancelOnCASStore{Store: inner, cancel: cancel}
		exec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.Store = conflict })
		comp, ca, ev, data := compiledAction(exec)
		err := exec.doStateAction(ctx, comp, ca, ev, data, false)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-loop cancel error = %v, want context.Canceled", err)
		}
		if got := conflict.casCalls.Load(); got != 1 {
			t.Fatalf("CAS calls before cancel = %d, want 1", got)
		}
		raw, err := inner.Get(context.Background(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "0" {
			t.Fatalf("value after canceled increment = %q, %v; want unchanged 0", raw, err)
		}
	})

	t.Run("non-integer target rejected without modifying value", func(t *testing.T) {
		inner := state.NewMemory()
		if err := inner.Put(t.Context(), DefaultNamespace, fullKey, []byte("not-a-number")); err != nil {
			t.Fatal(err)
		}
		conflict := &alwaysConflictStore{Store: inner}
		exec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.Store = conflict })
		comp, ca, ev, data := compiledAction(exec)
		err := exec.doStateAction(t.Context(), comp, ca, ev, data, false)
		if err == nil || !strings.Contains(err.Error(), "not an integer") {
			t.Fatalf("non-integer error = %v, want not an integer", err)
		}
		if got := conflict.casCalls.Load(); got != 0 {
			t.Fatalf("CAS calls on non-integer = %d, want 0", got)
		}
		raw, err := inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "not-a-number" {
			t.Fatalf("value after non-integer error = %q, %v; want unchanged", raw, err)
		}
	})

	t.Run("whitespace formatted integer preserves raw CAS comparison", func(t *testing.T) {
		inner := state.NewMemory()
		if err := inner.Put(t.Context(), DefaultNamespace, fullKey, []byte(" 5 ")); err != nil {
			t.Fatal(err)
		}
		exec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.Store = inner })
		comp, ca, ev, data := compiledAction(exec)
		if err := exec.doStateAction(t.Context(), comp, ca, ev, data, false); err != nil {
			t.Fatalf("increment whitespace integer: %v", err)
		}
		raw, err := inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "6" {
			t.Fatalf("value after whitespace increment = %q, %v; want 6", raw, err)
		}
	})

	t.Run("absent key creates delta and TTL refreshes atomically", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
		inner := state.NewMemoryWithClock(func() time.Time { return now })
		ttlDoc := incrementRuleDoc(t, "chat", "counter", 1, "1h", false, 0)
		exec := newCoreExecutor(t, ttlDoc, &testEmitter{}, func(cfg *ExecutorConfig) {
			cfg.Store = inner
			cfg.Clock = clock.NewVirtual(now)
		})
		ttlComp := exec.Document().compiled
		ttlRule := ttlComp.rules[0]
		ttlAction := &ttlRule.actions[0]
		ev := executorEvent(event.KindGroupMessage, "hi", "ttl-inc")
		data := exec.templateData(ev, ttlRule.rule.ID)
		if err := exec.doStateAction(t.Context(), ttlComp, ttlAction, ev, data, false); err != nil {
			t.Fatalf("first increment: %v", err)
		}
		raw, err := inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "1" {
			t.Fatalf("after first increment = %q, %v; want 1", raw, err)
		}
		now = now.Add(30 * time.Minute)
		if err := exec.doStateAction(t.Context(), ttlComp, ttlAction, ev, data, false); err != nil {
			t.Fatalf("second increment: %v", err)
		}
		raw, err = inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "2" {
			t.Fatalf("after second increment = %q, %v; want 2", raw, err)
		}
		now = now.Add(30 * time.Minute) // 距第一次 1h，距第二次 30m
		raw, err = inner.Get(t.Context(), DefaultNamespace, fullKey)
		if err != nil || string(raw) != "2" {
			t.Fatalf("TTL not refreshed by CASWithTTL: value=%q err=%v", raw, err)
		}
		now = now.Add(30 * time.Minute) // 距第二次正好 1h，过期边界
		if _, err := inner.Get(t.Context(), DefaultNamespace, fullKey); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("TTL entry after refresh window = %v, want ErrNotFound", err)
		}
	})
}

// 回归 #567：dry-run 下的 increment 使用隔离 PreviewStore 的 CAS 循环，
// 报告预期值且绝不写入基础 store。
func TestStateIncrementDryRunPreviewExpectedValuesNoBaseWrites567(t *testing.T) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fullKey := StateKey("chat", account, "12345", "counter")
	base := state.NewMemory()
	if err := base.Put(t.Context(), DefaultNamespace, fullKey, []byte("5")); err != nil {
		t.Fatal(err)
	}
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"dry_run": true,
		"rules": []any{map[string]any{
			"id":      "inc",
			"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{
				map[string]any{"type": "state", "op": "increment", "scope": "chat", "key": "counter", "delta": 2, "ttl": "1h"},
				map[string]any{"type": "state", "op": "increment", "scope": "chat", "key": "counter", "delta": 3},
			},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Store = base })
	ev := executorEvent(event.KindGroupMessage, "hi", "dry-inc")
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("ExecuteEvent: %v", err)
	}
	if emit.count() != 0 {
		t.Fatalf("dry-run emitted effects: %d", emit.count())
	}
	report := exec.Report()
	if len(report.Plans) != 1 || report.Plans[0].Status != "planned" || len(report.Plans[0].Actions) != 2 {
		t.Fatalf("dry-run report = %+v", report.Plans)
	}
	want := []StateDiff{
		{Namespace: DefaultNamespace, Key: fullKey, Op: "set", Before: "5", After: "7"},
		{Namespace: DefaultNamespace, Key: fullKey, Op: "set", Before: "7", After: "10"},
	}
	got := report.Plans[0].Diffs
	if len(got) != len(want) {
		t.Fatalf("dry-run diffs = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dry-run diff[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if raw, err := base.Get(t.Context(), DefaultNamespace, fullKey); err != nil || string(raw) != "5" {
		t.Fatalf("dry-run mutated base store = %q, %v; want 5", raw, err)
	}
	if raw, err := exec.PreviewStore().Get(t.Context(), DefaultNamespace, fullKey); err != nil || string(raw) != "10" {
		t.Fatalf("preview final value = %q, %v; want 10", raw, err)
	}
}

// 回归 #567：file/sqlite 重启后计数保留，串行 increment 语义不变。
func TestStateIncrementPersistsAcrossReopen567(t *testing.T) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fullKey := StateKey("account", account, "12345", "counter")
	doc := incrementRuleDoc(t, "account", "counter", 1, "", false, 0)

	runIncrement := func(t *testing.T, store state.Store, dedup string) {
		t.Helper()
		emit := &testEmitter{}
		exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Store = store })
		ev := executorEvent(event.KindGroupMessage, "hi", dedup)
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent: %v", err)
		}
	}

	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			open := func(t *testing.T) (state.Store, func()) {
				t.Helper()
				if backend == "file" {
					store, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open: %v", err)
					}
					return store, func() {}
				}
				store, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(dir, "state.db")})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				return store, func() { _ = store.Close() }
			}
			store, closeFn := open(t)
			runIncrement(t, store, "persist-1")
			runIncrement(t, store, "persist-2")
			closeFn()

			reopened, closeReopened := open(t)
			t.Cleanup(closeReopened)
			raw, err := reopened.Get(t.Context(), DefaultNamespace, fullKey)
			if err != nil || string(raw) != "2" {
				t.Fatalf("counter after reopen = %q, %v; want 2", raw, err)
			}
			runIncrement(t, reopened, "persist-3")
			raw, err = reopened.Get(t.Context(), DefaultNamespace, fullKey)
			if err != nil || string(raw) != "3" {
				t.Fatalf("counter after post-reopen increment = %q, %v; want 3", raw, err)
			}
		})
	}
}
