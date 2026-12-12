package fsm

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// withSessionStores 在 memory 与 sqlite 两个后端上运行同一用例（#279 acceptance）。
func withSessionStores(t *testing.T, fn func(t *testing.T, st state.Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		fn(t, state.NewMemory())
	})
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
		if err != nil {
			t.Fatalf("sqlite Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		fn(t, st)
	})
}

func newFormManager(t *testing.T, st state.Store) (*Manager, *engine.Context) {
	t.Helper()
	m := New(st)
	if err := m.Register(Definition{
		Name: "form", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	c := engine.NewContext(context.Background(), auditEvent(), nil)
	return m, c
}

// 修复 #279：End+Begin 之后，另一个 Manager 保留的旧 *Session 不能删除或
// 墓碑遮蔽新会话。
func TestFSMStaleEndDoesNotKillNewSession(t *testing.T) {
	withSessionStores(t, func(t *testing.T, st state.Store) {
		ctx := context.Background()
		m1, c := newFormManager(t, st)
		m2, _ := newFormManager(t, st)

		first, err := m1.Begin(ctx, c, "form")
		if err != nil {
			t.Fatalf("Begin first: %v", err)
		}
		// m2 读到的是旧代数的句柄；它的 ended 标记为 false。
		stale, err := m2.Get(ctx, c, "form")
		if err != nil {
			t.Fatalf("m2 Get stale: %v", err)
		}
		if err := m1.End(ctx, first); err != nil {
			t.Fatalf("m1 End first: %v", err)
		}
		fresh, err := m1.Begin(ctx, c, "form")
		if err != nil {
			t.Fatalf("Begin fresh: %v", err)
		}
		if fresh.Generation <= stale.Generation {
			t.Fatalf("generation not bumped: stale=%d fresh=%d", stale.Generation, fresh.Generation)
		}
		fresh.Set("owner", "fresh")
		if err := m1.Save(ctx, fresh); err != nil {
			t.Fatalf("Save fresh: %v", err)
		}

		if err := m2.End(ctx, stale); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("stale End = %v, want ErrNotFound", err)
		}
		// 同一句柄重复 End 是幂等的 no-op（#203 语义保持不变）。
		if err := m1.End(ctx, first); err != nil {
			t.Fatalf("repeated End = %v, want nil no-op", err)
		}

		got, err := m1.Get(ctx, c, "form")
		if err != nil {
			t.Fatalf("Get after stale End: %v", err)
		}
		if got.Generation != fresh.Generation {
			t.Fatalf("generation = %d, want %d", got.Generation, fresh.Generation)
		}
		if v, _ := got.Get("owner"); v != "fresh" {
			t.Fatalf("session was overwritten by stale handle: %#v", got.Data)
		}
	})
}

// hookStore 在 CAS 真正执行前插入一个回调，用于复现 #279 的读写竞争窗口。
type hookStore struct {
	state.Store
	mu   sync.Mutex
	hook func()
}

func (s *hookStore) arm(hook func()) {
	s.mu.Lock()
	s.hook = hook
	s.mu.Unlock()
}

func (s *hookStore) runHook() {
	s.mu.Lock()
	hook := s.hook
	s.hook = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (s *hookStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.runHook()
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *hookStore) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	s.runHook()
	return state.CASWithTTL(ctx, s.Store, namespace, key, old, new, ttl)
}

// 修复 #279：Save 在读取旧记录之后、写入之前，若 Begin 创建了新会话，
// 旧 Save 必须失败而不是覆盖新会话（CAS 而不是 check-then-Put）。
func TestFSMSaveDoesNotOverwriteNewerSession(t *testing.T) {
	withSessionStores(t, func(t *testing.T, st state.Store) {
		ctx := context.Background()
		hs := &hookStore{Store: st}
		m, c := newFormManager(t, hs)

		stale, err := m.Begin(ctx, c, "form")
		if err != nil {
			t.Fatalf("Begin stale: %v", err)
		}
		stale.Set("owner", "stale")
		if err := m.Save(ctx, stale); err != nil {
			t.Fatalf("Save stale: %v", err)
		}

		var hookErr error
		hs.arm(func() {
			// 在旧 Save 的 CAS 前插入一次合法的重新 Begin。
			fresh, err := m.Begin(ctx, c, "form")
			if err != nil {
				hookErr = err
				return
			}
			fresh.Set("owner", "fresh")
			hookErr = m.Save(ctx, fresh)
		})

		stale.Set("owner", "overwritten")
		if err := m.Save(ctx, stale); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("stale Save = %v, want ErrNotFound", err)
		}
		if hookErr != nil {
			t.Fatalf("hook: %v", hookErr)
		}
		got, err := m.Get(ctx, c, "form")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Generation != stale.Generation+1 {
			t.Fatalf("generation = %d, want %d", got.Generation, stale.Generation+1)
		}
		if v, _ := got.Get("owner"); v != "fresh" {
			t.Fatalf("stale Save overwrote newer session: %#v", got.Data)
		}
	})
}

// failOnceStore 让第一次 CAS 返回冲突，用于验证 Save 的 CAS 重试路径。
type failOnceStore struct {
	state.Store
	fail int
}

func (s *failOnceStore) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if s.fail > 0 {
		s.fail--
		return false, nil
	}
	return state.CASWithTTL(ctx, s.Store, namespace, key, old, new, ttl)
}

// 修复 #279：CAS 冲突后 Save 必须重新读取并重试，而不是直接失败或覆盖。
func TestFSMSaveRetriesOnCASConflict(t *testing.T) {
	withSessionStores(t, func(t *testing.T, st state.Store) {
		ctx := context.Background()
		fs := &failOnceStore{Store: st}
		m, c := newFormManager(t, fs)

		s, err := m.Begin(ctx, c, "form")
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		fs.fail = 1
		s.Set("step", "second")
		if err := m.Save(ctx, s); err != nil {
			t.Fatalf("Save with one CAS conflict: %v", err)
		}
		if fs.fail != 0 {
			t.Fatalf("CAS was not retried: remaining failures %d", fs.fail)
		}
		got, err := m.Get(ctx, c, "form")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if v, _ := got.Get("step"); v != "second" {
			t.Fatalf("saved data missing: %#v", got.Data)
		}
	})
}

// 验证 #279 的 CAS 写入仍会刷新 store TTL：活跃会话不会在 Begin 后固定过期。
func TestFSMSaveRefreshesStoreTTL(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	st := newFakeStore(clock)
	ctx := context.Background()
	m := New(st)
	m.now = clock.Now
	if err := m.Register(Definition{
		Name: "ttl", Initial: "start", TTL: 10 * time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	c := engine.NewContext(ctx, auditEvent(), nil)
	s, err := m.Begin(ctx, c, "ttl")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	clock.Advance(6 * time.Minute)
	s.Set("step", 2)
	if err := m.Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Save 发生在第 6 分钟，TTL 应刷新到第 16 分钟；第 12 分钟仍然存在。
	clock.Advance(6 * time.Minute)
	if _, err := st.Get(ctx, namespace, key(s)); err != nil {
		t.Fatalf("session expired despite Save refresh: %v", err)
	}
}

// 验证 #181：本地缓存只加速读取，不得破坏重启/接管恢复；新 Manager 必须从
// 持久化 store 恢复会话内容与代数。
func TestFSMCacheDoesNotBreakRestartRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st1, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	ctx := context.Background()
	m1, c := newFormManager(t, st1)
	s, err := m1.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	s.Set("owner", "before-restart")
	if err := m1.Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// 缓存命中路径。
	if _, err := m1.Get(ctx, c, "form"); err != nil {
		t.Fatalf("cached Get: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	m2, c2 := newFormManager(t, st2)
	got, err := m2.Get(ctx, c2, "form")
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if got.Generation != s.Generation {
		t.Fatalf("generation after restart = %d, want %d", got.Generation, s.Generation)
	}
	if v, _ := got.Get("owner"); v != "before-restart" {
		t.Fatalf("session data lost across restart: %#v", got.Data)
	}
}
