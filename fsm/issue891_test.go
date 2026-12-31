// 回归 #891：同代数并发 FSM 保存/路由更新必须串行化或检测内容冲突，
// 不得用旧句柄静默覆盖较新同代数数据；End 写入墓碑后条件删除失败也必须
// 失效缓存并让 Get/Sessions/AllSessions 与墓碑一致，且允许重试 End 清理。
package fsm

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func issue891Event(content string) event.Event {
	return event.Event{
		ID: "issue891-" + content, DedupKey: "issue891-" + content,
		Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "chat", IsGroup: true}, Sender: event.User{ID: "user"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: content}},
	}
}

func registerIssue891Machine(t *testing.T, m *Manager, name string, handler Handler) {
	t.Helper()
	if handler == nil {
		handler = func(*engine.Context, *Session) error { return nil }
	}
	if err := m.Register(Definition{
		Name: name, Initial: "start", TTL: time.Minute, Handler: handler,
	}); err != nil {
		t.Fatalf("Register %s: %v", name, err)
	}
}

// 回归 #891：两个并发的同会话路由 handler 都基于同一代数加载并各自递增 n，
// 修复前两者都 Save 成功且最终 n=1（静默丢失一次更新）；修复后要么串行执行
// 使两次递增都生效（n=2），要么其中一个返回冲突且不得覆盖成功更新。
func TestFSMConcurrentRouteSameGenerationPreservesIncrementsOrConflicts891(t *testing.T) {
	ctx := context.Background()
	m := New(state.NewMemory())
	const workers = 2
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	registerIssue891Machine(t, m, "counter", func(c *engine.Context, s *Session) error {
		entered <- struct{}{}
		<-release
		raw, _ := s.Get("n")
		n, _ := raw.(int)
		s.Set("n", n+1)
		s.Set("seen_"+event.Content(c.Event()), true)
		return nil
	})
	eng := engine.New()
	if err := m.Attach(eng); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := m.Begin(ctx, engine.NewContext(ctx, issue891Event("start"), nil), "counter"); err != nil {
		t.Fatalf("Begin: %v", err)
	}

	results := make(chan error, workers)
	for _, content := range []string{"a", "b"} {
		ev := issue891Event(content)
		go func() {
			results <- eng.Process(ctx, ev)
		}()
	}
	// 确定性屏障：确保两个 handler 都已在各自句柄上读取同一代数会话后再递增/保存。
	for range workers {
		<-entered
	}
	close(release)

	var successes, conflicts int
	for range workers {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, errSessionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected route error: %v", err)
		}
	}
	got, err := m.Get(ctx, engine.NewContext(ctx, issue891Event("read"), nil), "counter")
	if err != nil {
		t.Fatalf("Get after concurrent routes: %v", err)
	}
	rawN, _ := got.Get("n")
	n := 0
	switch v := rawN.(type) {
	case int:
		n = v
	case int64:
		n = int(v)
	case float64:
		n = int(v)
	}
	seen := 0
	for _, key := range []string{"seen_a", "seen_b"} {
		if v, ok := got.Get(key); ok && v == true {
			seen++
		}
	}
	switch {
	case successes == workers && conflicts == 0:
		if n != workers || seen != workers {
			t.Fatalf("serialized routes lost update: n=%d seen=%d, want n=%d seen=%d data=%#v",
				n, seen, workers, workers, got.Data)
		}
	case successes == 1 && conflicts == 1:
		if n != 1 || seen != 1 {
			t.Fatalf("conflicting route overwrote winner: n=%d seen=%d, want n=1 seen=1 data=%#v",
				n, seen, got.Data)
		}
	default:
		t.Fatalf("route outcomes = successes:%d conflicts:%d, want both success or one conflict",
			successes, conflicts)
	}
}

// 回归 #891：两个同代数句柄并发 Save 时，必须检测存储内容已被另一写入修改，
// 返回冲突错误而不是让后提交者静默覆盖先提交者的数据；同一成功句柄随后仍可
// 基于新基线继续保存。
func TestFSMSameGenerationSaveDetectsContentConflict891(t *testing.T) {
	ctx := context.Background()
	m := New(state.NewMemory())
	registerIssue891Machine(t, m, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	base, err := m.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	first, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get first: %v", err)
	}
	second, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get second: %v", err)
	}
	first.Set("first", true)
	second.Set("second", true)

	type saveResult struct {
		name string
		err  error
	}
	start := make(chan struct{})
	results := make(chan saveResult, 2)
	go func() {
		<-start
		results <- saveResult{name: "first", err: m.Save(ctx, first)}
	}()
	go func() {
		<-start
		results <- saveResult{name: "second", err: m.Save(ctx, second)}
	}()
	close(start)

	var winner string
	successes, conflicts := 0, 0
	for range 2 {
		res := <-results
		switch {
		case res.err == nil:
			successes++
			winner = res.name
		case errors.Is(res.err, errSessionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected Save error for %s: %v", res.name, res.err)
		}
	}
	if successes != 1 || conflicts != 1 || winner == "" {
		t.Fatalf("Save outcomes = successes:%d conflicts:%d winner:%q, want one success and one conflict",
			successes, conflicts, winner)
	}

	got, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get after conflict: %v", err)
	}
	if got.Generation != base.Generation {
		t.Fatalf("generation = %d, want %d", got.Generation, base.Generation)
	}
	if winner == "first" {
		if v, _ := got.Get("first"); v != true {
			t.Fatalf("winner data missing: %#v", got.Data)
		}
		if _, ok := got.Get("second"); ok {
			t.Fatalf("losing Save was silently applied: %#v", got.Data)
		}
	} else {
		if v, _ := got.Get("second"); v != true {
			t.Fatalf("winner data missing: %#v", got.Data)
		}
		if _, ok := got.Get("first"); ok {
			t.Fatalf("losing Save was silently applied: %#v", got.Data)
		}
	}

	var winnerHandle *Session
	if winner == "first" {
		winnerHandle = first
	} else {
		winnerHandle = second
	}
	winnerHandle.Set("after", true)
	if err := m.Save(ctx, winnerHandle); err != nil {
		t.Fatalf("Save winner again after successful commit: %v", err)
	}
	got, err = m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get after winner resave: %v", err)
	}
	if v, _ := got.Get("after"); v != true {
		t.Fatalf("winner resave missing: %#v", got.Data)
	}
}

// 回归 #891 组件契约：共享 store 的两个 Manager 基于同一代数句柄并发/先后保存时，
// 后写者必须检测内容冲突，不能覆盖另一 Manager 已提交的数据。
func TestFSMMultiManagerSameGenerationSaveConflict891(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	m1 := New(store)
	m2 := New(store)
	registerIssue891Machine(t, m1, "form", nil)
	registerIssue891Machine(t, m2, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	if _, err := m1.Begin(ctx, c, "form"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	h1, err := m1.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("m1 Get: %v", err)
	}
	h2, err := m2.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("m2 Get: %v", err)
	}
	h1.Set("owner", "m1")
	if err := m1.Save(ctx, h1); err != nil {
		t.Fatalf("m1 Save: %v", err)
	}
	h2.Set("owner", "m2")
	if err := m2.Save(ctx, h2); !errors.Is(err, errSessionConflict) {
		t.Fatalf("stale multi-manager Save = %v, want errSessionConflict", err)
	}
	m3 := New(store)
	registerIssue891Machine(t, m3, "form", nil)
	got, err := m3.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("m3 Get: %v", err)
	}
	if v, _ := got.Get("owner"); v != "m1" {
		t.Fatalf("stored owner = %#v, want m1 (m2 must not overwrite)", v)
	}
}

type issue891BlockingCASStore struct {
	*state.Memory
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *issue891BlockingCASStore) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if s.armed.Load() && namespace == "fsm" && key == "form/chat/user" {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.Memory.CASWithTTL(ctx, namespace, key, old, new, ttl)
}

// 回归 #891 并发 End/Save：Save 在 CAS 前被暂停，期间 End 完成墓碑与条件删除；
// Save 随后必须因旧记录已消失而返回 ErrNotFound，不得重新创建或复活会话。
func TestFSMConcurrentEndWinsOverInFlightSave891(t *testing.T) {
	ctx := context.Background()
	mem := state.NewMemory()
	store := &issue891BlockingCASStore{
		Memory:  mem,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m := New(store)
	registerIssue891Machine(t, m, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	s, err := m.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	h, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	store.armed.Store(true)
	saveResult := make(chan error, 1)
	s.Set("late", true)
	go func() {
		saveResult <- m.Save(ctx, s)
	}()
	<-store.entered
	if err := m.End(ctx, h); err != nil {
		close(store.release)
		t.Fatalf("End while Save paused: %v", err)
	}
	close(store.release)
	if err := <-saveResult; !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("in-flight Save after End = %v, want ErrNotFound", err)
	}
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after concurrent End/Save = %v, want ErrNotFound", err)
	}
	if raw, err := mem.Get(ctx, namespace, key(s)); !errors.Is(err, state.ErrNotFound) || len(raw) != 0 {
		t.Fatalf("session resurrected after concurrent End/Save = (%d bytes, %v)", len(raw), err)
	}
	if keys, err := m.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
		t.Fatalf("Sessions after concurrent End/Save = (%v, %v), want empty", keys, err)
	}
	if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
		t.Fatalf("AllSessions after concurrent End/Save = (%+v, %v), want empty", all, err)
	}
}

var errIssue891DeleteIf = errors.New("issue891: injected DeleteIf failure")

type issue891FaultStore struct {
	*state.Memory
	failErr   atomic.Bool
	failFalse atomic.Bool
}

func (s *issue891FaultStore) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if s.failErr.Load() {
		return false, errIssue891DeleteIf
	}
	if s.failFalse.Load() {
		return false, nil
	}
	return s.Memory.DeleteIf(ctx, namespace, key, old)
}

// 回归 #891：End 写入墓碑后 DeleteIf 失败（返回错误或持续返回 false）时，
// 本地缓存必须失效，Get/Sessions/AllSessions 必须与墓碑一致，旧句柄 Save
// 不得复活会话；故障消除后用同一句柄重试 End 必须清理残留会话记录。
func TestFSMEndDeleteIfFailureInvalidatesCacheListingsAndRetryCleansUp891(t *testing.T) {
	cases := []struct {
		name  string
		fail  func(*issue891FaultStore)
		clear func(*issue891FaultStore)
	}{
		{
			name:  "error",
			fail:  func(s *issue891FaultStore) { s.failErr.Store(true) },
			clear: func(s *issue891FaultStore) { s.failErr.Store(false) },
		},
		{
			name:  "false",
			fail:  func(s *issue891FaultStore) { s.failFalse.Store(true) },
			clear: func(s *issue891FaultStore) { s.failFalse.Store(false) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &issue891FaultStore{Memory: state.NewMemory()}
			m := New(store)
			registerIssue891Machine(t, m, "form", nil)
			c := engine.NewContext(ctx, issue891Event("init"), nil)
			s, err := m.Begin(ctx, c, "form")
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			s.Set("nested", map[string]any{"step": 1})
			if err := m.Save(ctx, s); err != nil {
				t.Fatalf("Save: %v", err)
			}
			primed, err := m.Get(ctx, c, "form")
			if err != nil {
				t.Fatalf("prime Get: %v", err)
			}
			m.cacheMu.Lock()
			cached := len(m.cache)
			m.cacheMu.Unlock()
			if cached == 0 {
				t.Fatal("precondition: session was not cached")
			}

			tc.fail(store)
			endErr := m.End(ctx, s)
			if endErr == nil {
				t.Fatal("End succeeded while DeleteIf was failing")
			}
			if tc.name == "error" && !errors.Is(endErr, errIssue891DeleteIf) {
				t.Fatalf("End error = %v, want injected DeleteIf error", endErr)
			}
			m.cacheMu.Lock()
			cached = len(m.cache)
			m.cacheMu.Unlock()
			if cached != 0 {
				t.Fatalf("failed End left %d cached entries", cached)
			}

			// 缓存命中路径必须与墓碑一致，不得再返回已结束会话。
			if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("Get after failed End = %v, want ErrNotFound", err)
			}
			keys, err := m.Sessions(ctx, "form")
			if err != nil || len(keys) != 0 {
				t.Fatalf("Sessions after failed End = (%v, %v), want empty", keys, err)
			}
			all, err := m.AllSessions(ctx)
			if err != nil || len(all) != 0 {
				t.Fatalf("AllSessions after failed End = (%+v, %v), want empty", all, err)
			}

			// 故障前置条件：墓碑已写入且会话记录仍留在 store。
			tomb, err := m.tombstoneGen(ctx, key(s))
			if err != nil || tomb != s.Generation {
				t.Fatalf("tombstone = (%d, %v), want generation %d", tomb, err, s.Generation)
			}
			if raw, err := store.Get(ctx, namespace, key(s)); err != nil || len(raw) == 0 {
				t.Fatalf("precondition: session record should remain after failed DeleteIf = (%d bytes, %v)", len(raw), err)
			}

			// 失败句柄的 Save 不得重新写入或复活已墓碑化的会话。
			primed.Set("resurrect", true)
			if err := m.Save(ctx, primed); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("Save on ended handle = %v, want ErrNotFound", err)
			}

			// 另一个共享 store 的 Manager 同样看到墓碑，列表也不显示残留记录。
			m2 := New(store)
			registerIssue891Machine(t, m2, "form", nil)
			c2 := engine.NewContext(ctx, issue891Event("read"), nil)
			if _, err := m2.Get(ctx, c2, "form"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("other Manager Get after failed End = %v, want ErrNotFound", err)
			}
			if keys, err := m2.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
				t.Fatalf("other Manager Sessions = (%v, %v), want empty", keys, err)
			}
			if all, err := m2.AllSessions(ctx); err != nil || len(all) != 0 {
				t.Fatalf("other Manager AllSessions = (%+v, %v), want empty", all, err)
			}

			// 故障消除后，重试同一 End 必须真正删除残留记录并保持幂等。
			tc.clear(store)
			if err := m.End(ctx, s); err != nil {
				t.Fatalf("retry End: %v", err)
			}
			if _, err := store.Get(ctx, namespace, key(s)); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("session record still present after retry End: %v", err)
			}
			if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("Get after retry End = %v, want ErrNotFound", err)
			}
			if keys, err := m.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
				t.Fatalf("Sessions after retry End = (%v, %v), want empty", keys, err)
			}
			if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
				t.Fatalf("AllSessions after retry End = (%+v, %v), want empty", all, err)
			}
			if err := m.End(ctx, s); err != nil {
				t.Fatalf("repeated End after cleanup: %v", err)
			}
		})
	}
}

// 回归 #891 行为矩阵边界：本地缓存条目按 Manager 时钟已过期且 store 仍保留
// 会话记录时，End 的 DeleteIf 失败也必须让后续 Get/列表与墓碑一致。
func TestFSMExpiredCacheEntryDuringEndFailure891(t *testing.T) {
	ctx := context.Background()
	store := &issue891FaultStore{Memory: state.NewMemory()}
	start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := start
	m := New(store).SetClock(func() time.Time { return now })
	registerIssue891Machine(t, m, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	s, err := m.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := m.Get(ctx, c, "form"); err != nil {
		t.Fatalf("prime Get: %v", err)
	}
	// Manager 时钟越过 TTL（store 仍保留记录），缓存命中路径已判定过期。
	now = start.Add(2 * time.Minute)
	store.failErr.Store(true)
	if err := m.End(ctx, s); !errors.Is(err, errIssue891DeleteIf) {
		t.Fatalf("End with DeleteIf error = %v, want injected error", err)
	}
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get after expired-cache End failure = %v, want ErrNotFound", err)
	}
	if keys, err := m.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
		t.Fatalf("Sessions after expired-cache End failure = (%v, %v), want empty", keys, err)
	}
	if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
		t.Fatalf("AllSessions after expired-cache End failure = (%+v, %v), want empty", all, err)
	}
	store.failErr.Store(false)
	if err := m.End(ctx, s); err != nil {
		t.Fatalf("retry End: %v", err)
	}
	if _, err := store.Get(ctx, namespace, key(s)); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("session record remains after retry End: %v", err)
	}
}

// 回归 #891 行为矩阵边界：会话记录仍存在但墓碑代数等于会话代数时，
// 即使缓存中仍有旧条目也必须隐藏会话；重新 Begin 的新代数不受旧墓碑遮蔽。
func TestFSMTombstoneEqualGenerationHidesCacheListingsAndWrites891(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	m := New(store)
	registerIssue891Machine(t, m, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	s, err := m.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	s.Set("nested", map[string]any{"k": "v"})
	if err := m.Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cached, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("prime Get: %v", err)
	}
	if err := store.Put(ctx, endNamespace, key(s), []byte(strconv.FormatUint(s.Generation, 10))); err != nil {
		t.Fatalf("Put tombstone: %v", err)
	}
	if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("cached Get with equal-generation tombstone = %v, want ErrNotFound", err)
	}
	if keys, err := m.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
		t.Fatalf("Sessions with equal-generation tombstone = (%v, %v), want empty", keys, err)
	}
	if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
		t.Fatalf("AllSessions with equal-generation tombstone = (%+v, %v), want empty", all, err)
	}
	cached.Set("nested", map[string]any{"k": "resurrect"})
	if err := m.Save(ctx, cached); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Save with equal-generation tombstone = %v, want ErrNotFound", err)
	}
	fresh, err := m.Begin(ctx, c, "form")
	if err != nil {
		t.Fatalf("Begin after tombstone: %v", err)
	}
	if fresh.Generation <= s.Generation {
		t.Fatalf("new generation = %d, want > %d", fresh.Generation, s.Generation)
	}
	got, err := m.Get(ctx, c, "form")
	if err != nil || got.Generation != fresh.Generation {
		t.Fatalf("Get after fresh Begin = (%+v, %v), want generation %d", got, err, fresh.Generation)
	}
}

type issue891CancelOnTombstoneStore struct {
	*state.Memory
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (s *issue891CancelOnTombstoneStore) armCancel(cancel context.CancelFunc) {
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
}

func (s *issue891CancelOnTombstoneStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.Memory.Put(ctx, namespace, key, value, opts...); err != nil {
		return err
	}
	if namespace != endNamespace {
		return nil
	}
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// 回归 #891 行为矩阵取消场景：取消的 route 不持久化 handler 的部分修改；
// 墓碑写入后取消使 DeleteIf 返回 context.Canceled 时保持墓碑与列表一致，
// 新上下文重试 End 可清理残留记录。
func TestFSMCanceledRouteAndDeleteIfLeaveCoherentState891(t *testing.T) {
	t.Run("canceled route does not persist partial changes", func(t *testing.T) {
		ctx := context.Background()
		m := New(state.NewMemory())
		routeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		registerIssue891Machine(t, m, "cancel", func(c *engine.Context, s *Session) error {
			s.Set("partial", true)
			cancel()
			return nil
		})
		eng := engine.New()
		if err := m.Attach(eng); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		c := engine.NewContext(ctx, issue891Event("init"), nil)
		if _, err := m.Begin(ctx, c, "cancel"); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		err := eng.Process(routeCtx, issue891Event("input"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled route error = %v, want context.Canceled", err)
		}
		got, err := m.Get(ctx, c, "cancel")
		if err != nil {
			t.Fatalf("Get after canceled route: %v", err)
		}
		if _, ok := got.Get("partial"); ok {
			t.Fatalf("canceled route persisted partial mutation: %#v", got.Data)
		}
	})

	t.Run("canceled End after tombstone stays coherent and retry cleans up", func(t *testing.T) {
		ctx := context.Background()
		store := &issue891CancelOnTombstoneStore{Memory: state.NewMemory()}
		m := New(store)
		registerIssue891Machine(t, m, "form", nil)
		c := engine.NewContext(ctx, issue891Event("init"), nil)
		s, err := m.Begin(ctx, c, "form")
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if _, err := m.Get(ctx, c, "form"); err != nil {
			t.Fatalf("prime Get: %v", err)
		}
		endCtx, cancel := context.WithCancel(ctx)
		store.armCancel(cancel)
		err = m.End(endCtx, s)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled End error = %v, want context.Canceled", err)
		}
		// 墓碑已写入：Get/列表与墓碑一致，句柄未标记 ended 可重试。
		if _, err := m.Get(ctx, c, "form"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get after canceled End = %v, want ErrNotFound", err)
		}
		if keys, err := m.Sessions(ctx, "form"); err != nil || len(keys) != 0 {
			t.Fatalf("Sessions after canceled End = (%v, %v), want empty", keys, err)
		}
		if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
			t.Fatalf("AllSessions after canceled End = (%+v, %v), want empty", all, err)
		}
		if err := m.End(ctx, s); err != nil {
			t.Fatalf("retry End after cancellation: %v", err)
		}
		if _, err := store.Get(ctx, namespace, key(s)); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("session record remains after retry End: %v", err)
		}
	})
}

// 回归 #891 复审：legacy schema v1 省略 generation（代数 0）的记录在 End 写入
// 墓碑 "0" 后 DeleteIf 失败时，墓碑存在但代数为 0 不能被当作“无墓碑”；Get、
// Sessions、AllSessions、Cancel、旧句柄 Save 与重试 End 必须全部与墓碑一致。
func TestFSMLegacyGenerationZeroEndDeleteIfFailureAgreesWithTombstone891(t *testing.T) {
	cases := []struct {
		name  string
		fail  func(*issue891FaultStore)
		clear func(*issue891FaultStore)
	}{
		{
			name:  "error",
			fail:  func(s *issue891FaultStore) { s.failErr.Store(true) },
			clear: func(s *issue891FaultStore) { s.failErr.Store(false) },
		},
		{
			name:  "false",
			fail:  func(s *issue891FaultStore) { s.failFalse.Store(true) },
			clear: func(s *issue891FaultStore) { s.failFalse.Store(false) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const legacyKey = "legacy/chat/user"
			legacy := []byte(`{"schema_version":1,"machine":"legacy","scope":"user","chat_id":"chat","user_id":"user","state":"start","data":{"nested":{"step":1}}}`)
			store := &issue891FaultStore{Memory: state.NewMemory()}
			if err := store.Put(ctx, namespace, legacyKey, legacy); err != nil {
				t.Fatalf("seed legacy record: %v", err)
			}
			m := New(store)
			registerIssue891Machine(t, m, "legacy", nil)
			c := engine.NewContext(ctx, issue891Event("init"), nil)
			handle, err := m.Get(ctx, c, "legacy")
			if err != nil {
				t.Fatalf("Get legacy: %v", err)
			}
			if handle.Generation != 0 {
				t.Fatalf("legacy generation = %d, want 0", handle.Generation)
			}
			// 再次 Get 走缓存命中，确认缓存已持有该 legacy 会话。
			if _, err := m.Get(ctx, c, "legacy"); err != nil {
				t.Fatalf("prime cached Get legacy: %v", err)
			}

			tc.fail(store)
			endErr := m.End(ctx, handle)
			if endErr == nil {
				t.Fatal("End succeeded while DeleteIf was failing")
			}
			if tc.name == "error" && !errors.Is(endErr, errIssue891DeleteIf) {
				t.Fatalf("End error = %v, want injected DeleteIf error", endErr)
			}
			tombRaw, err := store.Get(ctx, endNamespace, legacyKey)
			if err != nil || string(tombRaw) != "0" {
				t.Fatalf("legacy tombstone = (%q, %v), want present generation 0", tombRaw, err)
			}
			m.cacheMu.Lock()
			cached := len(m.cache)
			m.cacheMu.Unlock()
			if cached != 0 {
				t.Fatalf("failed legacy End left %d cached entries", cached)
			}

			if _, err := m.Get(ctx, c, "legacy"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("Get legacy after failed End = %v, want ErrNotFound", err)
			}
			if keys, err := m.Sessions(ctx, "legacy"); err != nil || len(keys) != 0 {
				t.Fatalf("Sessions legacy after failed End = (%v, %v), want empty", keys, err)
			}
			if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
				t.Fatalf("AllSessions after failed legacy End = (%+v, %v), want empty", all, err)
			}
			if canceled, err := m.Cancel(ctx, "legacy", "chat", "user"); err != nil || canceled {
				t.Fatalf("Cancel legacy after failed End = (%v, %v), want (false, nil)", canceled, err)
			}

			handle.Set("resurrect", true)
			if err := m.Save(ctx, handle); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("stale legacy Save after failed End = %v, want ErrNotFound", err)
			}
			if raw, err := store.Get(ctx, namespace, legacyKey); err != nil || string(raw) != string(legacy) {
				t.Fatalf("stale legacy Save changed record = (%q, %v), want original bytes", raw, err)
			}

			m2 := New(store)
			registerIssue891Machine(t, m2, "legacy", nil)
			c2 := engine.NewContext(ctx, issue891Event("read"), nil)
			if _, err := m2.Get(ctx, c2, "legacy"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("other Manager Get legacy after failed End = %v, want ErrNotFound", err)
			}
			if keys, err := m2.Sessions(ctx, "legacy"); err != nil || len(keys) != 0 {
				t.Fatalf("other Manager Sessions legacy = (%v, %v), want empty", keys, err)
			}
			if all, err := m2.AllSessions(ctx); err != nil || len(all) != 0 {
				t.Fatalf("other Manager AllSessions legacy = (%+v, %v), want empty", all, err)
			}

			tc.clear(store)
			if err := m.End(ctx, handle); err != nil {
				t.Fatalf("retry legacy End: %v", err)
			}
			if _, err := store.Get(ctx, namespace, legacyKey); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("legacy record remains after retry End: %v", err)
			}
			if _, err := m.Get(ctx, c, "legacy"); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("Get legacy after retry End = %v, want ErrNotFound", err)
			}
			if keys, err := m.Sessions(ctx, "legacy"); err != nil || len(keys) != 0 {
				t.Fatalf("Sessions legacy after retry End = (%v, %v), want empty", keys, err)
			}
			if all, err := m.AllSessions(ctx); err != nil || len(all) != 0 {
				t.Fatalf("AllSessions legacy after retry End = (%+v, %v), want empty", all, err)
			}

			// 墓碑 "0" 不得遮蔽之后 Begin 的新代数会话。
			fresh, err := m.Begin(ctx, c, "legacy")
			if err != nil {
				t.Fatalf("Begin after legacy End cleanup: %v", err)
			}
			if fresh.Generation != 1 {
				t.Fatalf("fresh generation after legacy gen0 = %d, want 1", fresh.Generation)
			}
			got, err := m.Get(ctx, c, "legacy")
			if err != nil || got.Generation != fresh.Generation {
				t.Fatalf("Get after legacy Begin = (%+v, %v), want generation %d", got, err, fresh.Generation)
			}
		})
	}
}

// 回归 #891 复审：AllSessions 返回的快照必须携带存储内容基线；基于旧快照的
// Save 与并发 Get 句柄冲突时必须返回内容冲突，而不是静默覆盖获胜更新。
func TestFSMAllSessionsSnapshotSaveDetectsContentConflict891(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	m := New(store)
	registerIssue891Machine(t, m, "form", nil)
	c := engine.NewContext(ctx, issue891Event("init"), nil)
	if _, err := m.Begin(ctx, c, "form"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	snapshots, err := m.AllSessions(ctx)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("AllSessions = (%+v, %v), want 1 session", snapshots, err)
	}
	snapshot := snapshots[0]
	fresh, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get fresh: %v", err)
	}
	fresh.Set("winner", "fresh")
	if err := m.Save(ctx, fresh); err != nil {
		t.Fatalf("Save fresh: %v", err)
	}
	if err := m.Save(ctx, fresh); err != nil {
		t.Fatalf("resave fresh: %v", err)
	}

	snapshot.Set("loser", "stale")
	if err := m.Save(ctx, &snapshot); !errors.Is(err, errSessionConflict) {
		t.Fatalf("stale AllSessions snapshot Save = %v, want errSessionConflict", err)
	}
	got, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get after snapshot conflict: %v", err)
	}
	if v, _ := got.Get("winner"); v != "fresh" {
		t.Fatalf("winner overwritten after snapshot conflict: %#v", got.Data)
	}
	if _, ok := got.Get("loser"); ok {
		t.Fatalf("stale snapshot data persisted: %#v", got.Data)
	}
	m2 := New(store)
	registerIssue891Machine(t, m2, "form", nil)
	got2, err := m2.Get(ctx, engine.NewContext(ctx, issue891Event("read"), nil), "form")
	if err != nil {
		t.Fatalf("other Manager Get: %v", err)
	}
	if v, _ := got2.Get("winner"); v != "fresh" {
		t.Fatalf("stored winner overwritten by snapshot: %#v", got2.Data)
	}
	if _, ok := got2.Get("loser"); ok {
		t.Fatalf("stored stale snapshot data: %#v", got2.Data)
	}

	// 新快照拥有最新基线，正常修改与保存仍应成功。
	snapshots, err = m.AllSessions(ctx)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("AllSessions after conflict = (%+v, %v), want 1 session", snapshots, err)
	}
	usable := snapshots[0]
	usable.Set("after", true)
	if err := m.Save(ctx, &usable); err != nil {
		t.Fatalf("Save fresh AllSessions snapshot: %v", err)
	}
	final, err := m.Get(ctx, c, "form")
	if err != nil {
		t.Fatalf("Get after snapshot save: %v", err)
	}
	if v, _ := final.Get("after"); v != true {
		t.Fatalf("fresh snapshot save missing: %#v", final.Data)
	}
}
