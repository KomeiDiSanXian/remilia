package fsm

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func openFSMExpiryStores(t *testing.T, fn func(t *testing.T, st state.Store)) {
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
	t.Run("file", func(t *testing.T) {
		st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
		if err != nil {
			t.Fatalf("filestore Open: %v", err)
		}
		fn(t, st)
	})
}

func registerExpiryMachine(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.Register(Definition{
		Name: "session", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

// 回归 #573：Manager 时钟到达或超过 UpdatedAt+TTL 后，即使 store 仍保留记录，
// load/Get/Reload/activeSession/Cancel/AllSessions 都必须一致判定为过期；
// 新 Begin 仍可覆盖旧记录并递增代数。
func TestManagerExpiredStoredSessionRejected573(t *testing.T) {
	openFSMExpiryStores(t, func(t *testing.T, st state.Store) {
		ctx := context.Background()
		start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		now := start
		m := New(st).SetClock(func() time.Time { return now })
		registerExpiryMachine(t, m)
		c := engine.NewContext(ctx, auditEvent(), nil)

		session, err := m.Begin(ctx, c, "session")
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		k := key(session)

		// 未到边界：缓存/Get/AllSessions 正常。
		now = start.Add(59 * time.Second)
		got, err := m.Get(ctx, c, "session")
		if err != nil || got.State != "start" {
			t.Fatalf("Get before expiry = (%+v, %v)", got, err)
		}
		if all, err := m.AllSessions(ctx); err != nil || len(all) != 1 {
			t.Fatalf("AllSessions before expiry = (%+v, %v)", all, err)
		}

		// 恰好到达 UpdatedAt+TTL：store 因真实时钟仍保留原始记录。
		now = start.Add(time.Minute)
		if raw, err := st.Get(ctx, namespace, k); err != nil || len(raw) == 0 {
			t.Fatalf("precondition: store retained record = (%d bytes, %v)", len(raw), err)
		}
		if _, err := m.Get(ctx, c, "session"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get at TTL boundary error = %v, want ErrNotFound", err)
		}
		if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
			t.Fatalf("AllSessions at TTL boundary = (%+v, %v), want empty", all, err)
		}
		if _, _, ok := m.activeSession(c); ok {
			t.Fatal("activeSession returned expired session")
		}
		if m.hasAny(c) {
			t.Fatal("hasAny returned true for expired session")
		}
		if _, err := m.Reload(ctx, session); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Reload expired error = %v, want ErrNotFound", err)
		}
		if canceled, err := m.Cancel(ctx, "session", auditEvent().Chat.ID, auditEvent().Sender.ID); err != nil || canceled {
			t.Fatalf("Cancel expired = (%v, %v), want (false, nil)", canceled, err)
		}
		m.cacheMu.Lock()
		cacheEntries := len(m.cache)
		m.cacheMu.Unlock()
		if cacheEntries != 0 {
			t.Fatalf("expired session leaked into cache: %d entries", cacheEntries)
		}

		// 过期后重新 Begin（store 仍有旧记录）必须创建新代数并正常工作。
		fresh, err := m.Begin(ctx, c, "session")
		if err != nil {
			t.Fatalf("Begin over expired record: %v", err)
		}
		if fresh.Generation != session.Generation+1 {
			t.Fatalf("new generation = %d, want %d", fresh.Generation, session.Generation+1)
		}
		fresh.State = "running"
		if err := m.Save(ctx, fresh); err != nil {
			t.Fatalf("Save fresh: %v", err)
		}
		got, err = m.Get(ctx, c, "session")
		if err != nil || got.State != "running" || got.Generation != fresh.Generation {
			t.Fatalf("Get fresh after expired record = (%+v, %v)", got, err)
		}
	})
}

// 回归 #573：缓存命中路径同样按当前定义 TTL 拒绝过期会话；零 UpdatedAt 记录保持兼容。
func TestManagerCacheExpiryAndZeroUpdatedAt573(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	storeClock := newFakeClock(start)
	st := newFakeStore(storeClock) // store 时钟固定，记录不会因 Manager 时钟推进而被驱逐
	now := start
	m := New(st).SetClock(func() time.Time { return now })
	m.revalidate = time.Hour // 避免 5s revalidation 掩盖 TTL 边界
	registerExpiryMachine(t, m)
	c := engine.NewContext(ctx, auditEvent(), nil)

	s, err := m.Begin(ctx, c, "session")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	m.cacheMu.Lock()
	_, cached := m.cache[key(s)]
	m.cacheMu.Unlock()
	if !cached {
		t.Fatal("Begin did not populate cache")
	}
	now = start.Add(time.Minute)
	if _, err := m.Get(ctx, c, "session"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("cached Get at TTL boundary error = %v, want ErrNotFound", err)
	}
	m.cacheMu.Lock()
	cachedEntries := len(m.cache)
	m.cacheMu.Unlock()
	if cachedEntries != 0 {
		t.Fatalf("expired cache entry not removed: %d", cachedEntries)
	}

	// 零 UpdatedAt 的当前 schema 记录不按 TTL 过期（#679 起缺 schema_version 的
	// 预发布记录不再兼容）。
	legacy := `{"schema_version":1,"machine":"session","scope":"user","chat_id":"chat","user_id":"user","state":"legacy","generation":1}`
	if err := st.Put(ctx, namespace, "session/chat/user", []byte(legacy)); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	got, err := m.Get(ctx, c, "session")
	if err != nil || got.State != "legacy" {
		t.Fatalf("Get legacy zero UpdatedAt = (%+v, %v)", got, err)
	}
	if all, err := m.AllSessions(ctx); err != nil || len(all) != 1 || all[0].State != "legacy" {
		t.Fatalf("AllSessions legacy = (%+v, %v)", all, err)
	}
}

type failingGetStore struct{ state.Store }

func (failingGetStore) Get(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("store unavailable")
}

// 回归 #573：过期判定不得吞掉非 ErrNotFound 的 store 错误。
func TestManagerExpiredLoadStillPropagatesStoreErrors573(t *testing.T) {
	ctx := context.Background()
	m := New(failingGetStore{Store: state.NewMemory()})
	registerExpiryMachine(t, m)
	c := engine.NewContext(ctx, auditEvent(), nil)
	if _, err := m.Get(ctx, c, "session"); err == nil || errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get store error = %v, want non-ErrNotFound store error", err)
	}
}
