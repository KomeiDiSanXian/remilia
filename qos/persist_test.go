package qos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type testFence struct {
	mu    sync.Mutex
	epoch uint64
	owned bool
}

func (f *testFence) Epoch() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch
}

func (f *testFence) Owned() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owned
}

func (f *testFence) set(epoch uint64, owned bool) {
	f.mu.Lock()
	f.epoch = epoch
	f.owned = owned
	f.mu.Unlock()
}

type quotaStateBackend struct {
	name string
	open func(t *testing.T) (state.Store, func())
}

func quotaStateBackends() []quotaStateBackend {
	return []quotaStateBackend{
		{name: "memory", open: func(t *testing.T) (state.Store, func()) {
			return state.NewMemory(), func() {}
		}},
		{name: "file", open: func(t *testing.T) (state.Store, func()) {
			s, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return s, func() {}
		}},
		{name: "sqlite", open: func(t *testing.T) (state.Store, func()) {
			s, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s, func() { _ = s.Close() }
		}},
	}
}

// quotaStateBackendsWithRedis 追加 Redis 后端（REDIS_URL 未设置时显式 skip），
// 供 #895 的所有后端 fencing 契约测试覆盖 memory/file/sqlite/redis。
func quotaStateBackendsWithRedis() []quotaStateBackend {
	backends := quotaStateBackends()
	return append(backends, quotaStateBackend{name: "redis", open: func(t *testing.T) (state.Store, func()) {
		rawURL := os.Getenv("REDIS_URL")
		if rawURL == "" {
			t.Skip("REDIS_URL not set; Redis quota persistence integration test skipped")
		}
		parsed, err := redis.ParseURL(rawURL)
		if err != nil {
			t.Fatalf("ParseURL: %v", err)
		}
		client := redis.NewClient(parsed)
		ctx := context.Background()
		if err := client.Ping(ctx).Err(); err != nil {
			_ = client.Close()
			t.Fatalf("Ping: %v", err)
		}
		prefix := testutil.UniqueName(t, "qos-persist-") + ":"
		s, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
		if err != nil {
			_ = client.Close()
			t.Fatalf("redisstore.Open: %v", err)
		}
		return s, func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			keys, _ := client.Keys(cleanupCtx, prefix+"*").Result()
			if len(keys) > 0 {
				_ = client.Del(cleanupCtx, keys...).Err()
			}
			_ = client.Close()
		}
	}})
}

func TestLimiterPersistentContinuityFencingDayRollover630(t *testing.T) {
	for _, backend := range quotaStateBackends() {
		t.Run(backend.name, func(t *testing.T) {
			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			store, closeStore := backend.open(t)
			defer closeStore()
			ref := testRef("persist")
			cfg := Config{PerSecond: 10, Burst: 5, DailyQuota: 3}
			fence1 := &testFence{epoch: 1, owned: true}
			l1, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence1))
			if err != nil {
				t.Fatalf("NewLimiter l1: %v", err)
			}
			for i := range 3 {
				if err := l1.Allow(ref); err != nil {
					t.Fatalf("Allow #%d: %v", i, err)
				}
			}
			if err := l1.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("4th Allow = %v, want ErrQuotaExceeded", err)
			}

			// drain/resume 或 failover：新 Limiter 同 store、更高 epoch 恢复状态。
			fence2 := &testFence{epoch: 2, owned: true}
			l2, err := NewLimiter(cfg, WithClock(clock), WithState(store, fence2))
			if err != nil {
				t.Fatalf("NewLimiter l2: %v", err)
			}
			stats := l2.Stats(ref)
			if stats.DailyUsed != 3 || stats.Allowed != 3 || stats.Throttled != 1 || stats.Tokens != 2 {
				t.Fatalf("resumed stats = %+v, want dailyUsed=3 allowed=3 throttled=1 tokens=2", stats)
			}
			if err := l2.Allow(ref); !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("resumed Allow = %v, want daily quota rejection", err)
			}
			if got := l2.Stats(ref).Throttled; got != 2 {
				t.Fatalf("throttled after denied allow = %d, want 2", got)
			}

			// 旧 epoch / 失去所有权被拒绝。
			if err := l1.Allow(ref); !errors.Is(err, ErrStaleOwner) {
				t.Fatalf("stale epoch Allow = %v, want ErrStaleOwner", err)
			}
			fence1.set(2, false)
			fence2.set(2, false)
			if err := l2.Allow(ref); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("unowned Allow = %v, want ErrNotOwner", err)
			}
			fence2.set(2, true)

			// UTC 日起回滚：dailyUsed 清零，token 桶按经过时间补充到 burst。
			now = now.Add(24 * time.Hour)
			if err := l2.Allow(ref); err != nil {
				t.Fatalf("Allow next day: %v", err)
			}
			stats = l2.Stats(ref)
			if stats.DailyUsed != 1 || stats.Tokens != 4 {
				t.Fatalf("next-day stats = %+v, want dailyUsed=1 tokens=4", stats)
			}
		})
	}
}

func TestLimiterPersistentConcurrentOwnersNoOverspend630(t *testing.T) {
	for _, backend := range quotaStateBackends() {
		t.Run(backend.name, func(t *testing.T) {
			store, closeStore := backend.open(t)
			defer closeStore()
			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			cfg := Config{PerSecond: 100, Burst: 10, DailyQuota: 5}
			fence := &testFence{epoch: 1, owned: true}
			l1, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(store, fence))
			if err != nil {
				t.Fatalf("NewLimiter l1: %v", err)
			}
			l2, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(store, fence))
			if err != nil {
				t.Fatalf("NewLimiter l2: %v", err)
			}
			ref := testRef("concurrent")
			var allowed, denied, other atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					lim := l1
					if i%2 == 1 {
						lim = l2
					}
					err := lim.Allow(ref)
					switch {
					case err == nil:
						allowed.Add(1)
					case errors.Is(err, ErrQuotaExceeded):
						denied.Add(1)
					default:
						other.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()
			if other.Load() != 0 {
				t.Fatalf("unexpected errors = %d", other.Load())
			}
			if allowed.Load() != 5 || denied.Load() != 15 {
				t.Fatalf("allowed/denied = %d/%d, want 5/15", allowed.Load(), denied.Load())
			}
			if got := l1.Stats(ref).DailyUsed; got != 5 {
				t.Fatalf("persisted DailyUsed = %d, want 5", got)
			}
		})
	}
}

func TestLimiterPersistentFailClosedCancelAndCorrupt630(t *testing.T) {
	store := state.NewMemory()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cfg := Config{PerSecond: 1, Burst: 1, DailyQuota: 2}
	fence := &testFence{epoch: 1, owned: true}
	l, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(store, fence))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := testRef("cancel")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Acquire(ctx, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Acquire = %v, want context.Canceled", err)
	}
	if got := l.Stats(ref).DailyUsed; got != 0 {
		t.Fatalf("canceled Acquire consumed quota: %d", got)
	}

	// 损坏持久化记录必须 fail closed 而不是重置配额。
	if err := store.Put(context.Background(), "qos", l.persistKey(ref), []byte("{corrupt")); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	if err := l.Allow(ref); !errors.Is(err, ErrQuotaStateUnavailable) {
		t.Fatalf("corrupt state Allow = %v, want ErrQuotaStateUnavailable", err)
	}
	raw, err := store.Get(context.Background(), "qos", l.persistKey(ref))
	if err != nil || string(raw) != "{corrupt" {
		t.Fatalf("corrupt record changed: %q, %v", raw, err)
	}

	// 后端读失败 fail closed。
	bad := &failingQuotaStore{err: errors.New("backend down")}
	lBad, err := NewLimiter(cfg, WithClock(func() time.Time { return now }), WithState(bad, &testFence{epoch: 1, owned: true}))
	if err != nil {
		t.Fatalf("NewLimiter bad: %v", err)
	}
	if err := lBad.Allow(ref); !errors.Is(err, ErrQuotaStateUnavailable) {
		t.Fatalf("backend failure Allow = %v, want ErrQuotaStateUnavailable", err)
	}
}

type failingQuotaStore struct {
	err error
}

func (s *failingQuotaStore) Get(context.Context, string, string) ([]byte, error) {
	return nil, s.err
}
func (s *failingQuotaStore) Put(context.Context, string, string, []byte, ...state.Opt) error {
	return s.err
}
func (s *failingQuotaStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	return false, s.err
}
func (s *failingQuotaStore) Delete(context.Context, string, string) error { return s.err }
func (s *failingQuotaStore) List(context.Context, string, string, int) ([]state.KV, error) {
	return nil, s.err
}

// TestLimiterPersistentRedis630 需要 REDIS_URL；未配置时显式 skip（由 CI service 执行）。
func TestLimiterPersistentRedis630(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; Redis quota persistence integration test skipped")
	}
	parsed, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(parsed)
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	prefix := testutil.UniqueName(t, "qos-persist-") + ":"
	store, err := redisstore.Open(ctx, redisstore.Config{
		Client: client,
		Prefix: prefix,
	})
	if err != nil {
		t.Fatalf("redisstore.Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		keys, _ := client.Keys(cleanupCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
	})
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	fence := &testFence{epoch: 1, owned: true}
	l1, err := NewLimiter(Config{PerSecond: 10, Burst: 2, DailyQuota: 2}, WithClock(func() time.Time { return now }), WithState(store, fence))
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: testutil.UniqueName(t, "acct-")}
	if err := l1.Allow(ref); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	l2, err := NewLimiter(Config{PerSecond: 10, Burst: 2, DailyQuota: 2}, WithClock(func() time.Time { return now }), WithState(store, &testFence{epoch: 2, owned: true}))
	if err != nil {
		t.Fatalf("NewLimiter l2: %v", err)
	}
	if got := l2.Stats(ref).DailyUsed; got != 1 {
		t.Fatalf("redis persisted DailyUsed = %d, want 1", got)
	}
}
