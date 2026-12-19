package fsm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type countBox struct {
	N int
}

func auditEvent() event.Event {
	return event.Event{
		Kind:   event.KindGroupMessage,
		Chat:   event.Chat{ID: "chat"},
		Sender: event.User{ID: "user"},
	}
}

func registerAuditDef(t *testing.T, m *Manager, name string, ttl time.Duration) {
	t.Helper()
	if err := m.Register(Definition{
		Name:    name,
		Initial: "start",
		TTL:     ttl,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

// 修复 #196：缓存必须深拷贝 Data 中的嵌套 map/slice/指针/结构体，
// 否则未 Save 的修改会通过缓存泄漏给下一次 Get。
func TestSessionCacheDeepCloneIsolation(t *testing.T) {
	ctx := context.Background()
	m := New(state.NewMemory())
	registerAuditDef(t, m, "deep", time.Minute)
	c := engine.NewContext(ctx, auditEvent(), nil)
	s, err := m.Begin(ctx, c, "deep")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	s.Set("nested", map[string]int{"x": 1})
	s.Set("slice", []string{"a", "b"})
	s.Set("ptr", &countBox{N: 1})
	if err := m.Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := m.Get(ctx, c, "deep")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	nested, ok := got.Data["nested"].(map[string]int)
	if !ok {
		t.Fatalf("nested concrete type lost: %T", got.Data["nested"])
	}
	nested["x"] = 99
	got.Data["slice"].([]string)[0] = "dirty"
	got.Data["ptr"].(*countBox).N = 99

	again, err := m.Get(ctx, c, "deep")
	if err != nil {
		t.Fatalf("Get again: %v", err)
	}
	if v := again.Data["nested"].(map[string]int)["x"]; v != 1 {
		t.Fatalf("nested mutation leaked through cache: %d", v)
	}
	if v := again.Data["slice"].([]string)[0]; v != "a" {
		t.Fatalf("slice mutation leaked through cache: %q", v)
	}
	if v := again.Data["ptr"].(*countBox).N; v != 1 {
		t.Fatalf("pointer mutation leaked through cache: %d", v)
	}
}

// 修复 #199：从 store 重新加载时，缓存 TTL 必须按 UpdatedAt + def.TTL 的剩余时间计算。
func TestLoadCachesRemainingStoreTTL(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	st := newFakeStore(clock)
	ctx := context.Background()
	c := engine.NewContext(ctx, auditEvent(), nil)

	a := New(st)
	a.now = clock.Now
	a.revalidate = 0 // 关闭 revalidation 上限，便于观察真实的剩余 TTL
	registerAuditDef(t, a, "ttl", 10*time.Minute)
	if _, err := a.Begin(ctx, c, "ttl"); err != nil {
		t.Fatalf("Begin: %v", err)
	}

	clock.Advance(9 * time.Minute)
	b := New(st)
	b.now = clock.Now
	b.revalidate = 0
	registerAuditDef(t, b, "ttl", 10*time.Minute)
	got, err := b.Get(ctx, c, "ttl")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	b.cacheMu.Lock()
	entry, ok := b.cache[key(got)]
	b.cacheMu.Unlock()
	if !ok {
		t.Fatal("reloaded session was not cached")
	}
	want := clock.Now().Add(time.Minute)
	if !entry.expires.Equal(want) {
		t.Fatalf("cache expires at %v, want remaining TTL %v", entry.expires, want)
	}
}

// 修复 #199/#573：剩余 TTL 已耗尽时不得写入缓存，也不得返回 store 中残留的过期记录。
func TestLoadDoesNotCacheExpiredSession(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	st := newFakeStore(clock)
	ctx := context.Background()
	c := engine.NewContext(ctx, auditEvent(), nil)

	a := New(st)
	a.now = clock.Now
	a.revalidate = 0
	registerAuditDef(t, a, "stale", 10*time.Minute)
	s, err := a.Begin(ctx, c, "stale")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// store 记录仍有效（TTL 从当前时间起算），但 UpdatedAt 已超过完整 TTL。
	s.UpdatedAt = clock.Now().Add(-11 * time.Minute)
	if err := a.save(ctx, s, 10*time.Minute); err != nil {
		t.Fatalf("save stale: %v", err)
	}

	b := New(st)
	b.now = clock.Now
	b.revalidate = 0
	registerAuditDef(t, b, "stale", 10*time.Minute)
	if _, err := b.Get(ctx, c, "stale"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired Get error = %v, want ErrNotFound", err)
	}
	if raw, err := st.Get(ctx, namespace, key(s)); err != nil || len(raw) == 0 {
		t.Fatalf("test precondition: store should retain expired record, got len=%d err=%v", len(raw), err)
	}
	b.cacheMu.Lock()
	cached := len(b.cache)
	b.cacheMu.Unlock()
	if cached != 0 {
		t.Fatalf("expired session cached: %d entries", cached)
	}
}

// 修复 #203：共享 store 的两个 Manager 之间，End 必须在一个 revalidation 周期内可见，
// 且旧 Session 的 Save 不能把已结束的会话重新写回。
func TestManagerCacheObservesEndFromAnotherManager(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	st := newFakeStore(clock)
	ctx := context.Background()
	c := engine.NewContext(ctx, auditEvent(), nil)

	a := New(st)
	a.now = clock.Now
	registerAuditDef(t, a, "shared", 10*time.Minute)
	b := New(st)
	b.now = clock.Now
	registerAuditDef(t, b, "shared", 10*time.Minute)

	s, err := a.Begin(ctx, c, "shared")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	stale, err := b.Get(ctx, c, "shared")
	if err != nil {
		t.Fatalf("B Get: %v", err)
	}

	if err := a.End(ctx, s); err != nil {
		t.Fatalf("A End: %v", err)
	}
	// 在 revalidation 窗口内 B 仍可能命中旧缓存；越过窗口后必须看到墓碑。
	clock.Advance(cacheRevalidate + time.Second)
	if _, err := b.Get(ctx, c, "shared"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("B Get after A End = %v, want ErrNotFound", err)
	}
	if err := b.Save(ctx, stale); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("B Save after A End = %v, want ErrNotFound", err)
	}
	if _, err := st.Get(ctx, namespace, key(stale)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("ended session was re-persisted, Get = %v", err)
	}

	// 重新 Begin 必须清除墓碑，让共享 store 的其它 Manager 能看到新会话。
	if _, err := b.Begin(ctx, c, "shared"); err != nil {
		t.Fatalf("B Begin again: %v", err)
	}
	fresh := New(st)
	fresh.now = clock.Now
	registerAuditDef(t, fresh, "shared", 10*time.Minute)
	if _, err := fresh.Get(ctx, c, "shared"); err != nil {
		t.Fatalf("fresh Manager Get after re-Begin: %v", err)
	}
}
