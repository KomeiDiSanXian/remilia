package broadcast

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func ev(chat, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #217：/broadcast 会向其他会话发消息，需要配置的账号级 admin。
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func TestBroadcastToKnownChats(t *testing.T) {
	eng, h := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	// 记录两个群。
	if err := eng.Process(ctx, ev("g1", "hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("track g1: %v", err)
	}
	if err := eng.Process(ctx, ev("g2", "hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("track g2: %v", err)
	}
	inst, _ := h.Get("broadcast")
	if len(inst.(*Plugin).Chats()) != 2 {
		t.Fatalf("chats = %+v", inst.(*Plugin).Chats())
	}
	em.effects = nil
	if err := eng.Process(ctx, ev("g1", "/broadcast notice", event.GroupRoleMember)); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	// 一条发往 g2，一条回复 g1。
	var toG2 int
	for _, eff := range em.effects {
		if eff.Chat.ID == "g2" && eff.Action == effect.ActionSend {
			toG2++
		}
	}
	if toG2 != 1 {
		t.Fatalf("effects = %+v", em.effects)
	}
}

var errInjectedPut = errors.New("injected state put failure")

// injectedPutStore 包装真实 state.Store，用于确定性注入前 N 次 Put 失败与观察写入次数。
type injectedPutStore struct {
	state.Store
	mu        sync.Mutex
	failFirst int
	attempts  int
	successes int
	onPut     func(attempt int)
}

func (s *injectedPutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	attempt := s.attempts
	s.attempts++
	hook := s.onPut
	s.mu.Unlock()
	if hook != nil {
		hook(attempt)
	}
	if attempt < s.failFirst {
		return errInjectedPut
	}
	err := s.Store.Put(ctx, namespace, key, value, opts...)
	if err == nil {
		s.mu.Lock()
		s.successes++
		s.mu.Unlock()
	}
	return err
}

func (s *injectedPutStore) counts() (attempts, successes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts, s.successes
}

func newHostWithState(t *testing.T, st state.Store, broadcastCfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register broadcast: %v", err)
	}
	cfg := map[string]map[string]any{
		"permission": {"admins": []any{"u"}},
	}
	if broadcastCfg != nil {
		cfg["broadcast"] = broadcastCfg
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: st, Config: cfg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func evSeq(id, chat, text string) event.Event {
	return event.Event{
		ID: id, DedupKey: id, Kind: event.KindGroupMessage,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: "u", GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func broadcastPlugin(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("broadcast")
	if !ok {
		t.Fatal("broadcast plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("broadcast instance type = %T", inst)
	}
	return p
}

func persistedChats(t *testing.T, st state.Store) map[string]chatRecord {
	t.Helper()
	items, err := st.List(context.Background(), namespace, "chat:", 0)
	if err != nil {
		t.Fatalf("List persisted chats: %v", err)
	}
	out := make(map[string]chatRecord, len(items))
	for _, item := range items {
		if !strings.HasPrefix(item.Key, "chat:") {
			continue
		}
		var rec chatRecord
		if err := jsonx.Unmarshal(item.Value, &rec); err != nil {
			t.Fatalf("decode persisted chat %s: %v", item.Key, err)
		}
		out[rec.ID] = rec
	}
	return out
}

// TestBroadcastTrackRetriesAfterTransientPutFailure579 复现 #579：首次 Put 失败后
// 会话不得成为内存幽灵，下一次事件必须重试持久化，重启/重载后仍出现在广播目标中。
func TestBroadcastTrackRetriesAfterTransientPutFailure579(t *testing.T) {
	ctx := context.Background()
	st := &injectedPutStore{Store: state.NewMemory(), failFirst: 1}
	eng, h := newHostWithState(t, st, nil)
	p := broadcastPlugin(t, h)

	if err := eng.Process(ctx, evSeq("e1", "g1", "hello")); err == nil || !strings.Contains(err.Error(), errInjectedPut.Error()) {
		t.Fatalf("first event error = %v, want injected put failure", err)
	}
	if chats := p.Chats(); len(chats) != 0 {
		t.Fatalf("failed Put left phantom in-memory chats: %+v", chats)
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 0 {
		t.Fatalf("failed Put persisted chats: %+v", persisted)
	}
	if attempts, successes := st.counts(); attempts != 1 || successes != 0 {
		t.Fatalf("after failed Put attempts=%d successes=%d, want 1/0", attempts, successes)
	}

	if err := eng.Process(ctx, evSeq("e2", "g1", "hello again")); err != nil {
		t.Fatalf("second event retry: %v", err)
	}
	if chats := p.Chats(); len(chats) != 1 || chats[0].ID != "g1" {
		t.Fatalf("chats after retry = %+v", chats)
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 1 || persisted["g1"].ID != "g1" {
		t.Fatalf("persisted after retry = %+v", persisted)
	}
	if attempts, successes := st.counts(); attempts != 2 || successes != 1 {
		t.Fatalf("after retry attempts=%d successes=%d, want 2/1", attempts, successes)
	}
	// 已持久化会话的后续事件不得重复写入。
	if err := eng.Process(ctx, evSeq("e3", "g1", "third")); err != nil {
		t.Fatalf("third event: %v", err)
	}
	if attempts, successes := st.counts(); attempts != 2 || successes != 1 {
		t.Fatalf("existing chat wrote again: attempts=%d successes=%d", attempts, successes)
	}

	// 模拟重启/重载：新 Host 共享同一 store，必须从持久化状态恢复并把记录作为广播目标。
	reloadedEng, reloadedHost := newHostWithState(t, st, nil)
	reloaded := broadcastPlugin(t, reloadedHost)
	if chats := reloaded.Chats(); len(chats) != 1 || chats[0].ID != "g1" {
		t.Fatalf("reloaded chats = %+v, want g1", chats)
	}
	em := &emitter{}
	if err := reloadedEng.Process(engine.WithEmitter(ctx, em), evSeq("e4", "g2", "track")); err != nil {
		t.Fatalf("track g2 after reload: %v", err)
	}
	em.effects = nil
	if err := reloadedEng.Process(engine.WithEmitter(ctx, em), evSeq("e5", "g2", "/broadcast notice")); err != nil {
		t.Fatalf("broadcast after reload: %v", err)
	}
	var deliveredToG1 bool
	for _, eff := range em.effects {
		if eff.Chat.ID == "g1" && eff.Action == effect.ActionSend {
			deliveredToG1 = true
		}
	}
	if !deliveredToG1 {
		t.Fatalf("broadcast after reload did not target persisted g1: %+v", em.effects)
	}
}

// TestBroadcastTrackFailureDoesNotConsumeMaxChats579 验证失败记录不占 maxChats，
// 其它会话仍可被记录，达到容量后不再追踪新会话。
func TestBroadcastTrackFailureDoesNotConsumeMaxChats579(t *testing.T) {
	ctx := context.Background()
	st := &injectedPutStore{Store: state.NewMemory(), failFirst: 1}
	eng, h := newHostWithState(t, st, map[string]any{"max_chats": 1})
	p := broadcastPlugin(t, h)

	if err := eng.Process(ctx, evSeq("e1", "g1", "hello")); err == nil {
		t.Fatal("first Put failure was not surfaced")
	}
	if len(p.Chats()) != 0 {
		t.Fatalf("failed chat consumed capacity: %+v", p.Chats())
	}
	if err := eng.Process(ctx, evSeq("e2", "g2", "hello")); err != nil {
		t.Fatalf("track g2 after failed g1: %v", err)
	}
	if chats := p.Chats(); len(chats) != 1 || chats[0].ID != "g2" {
		t.Fatalf("chats after g2 = %+v, want only g2", chats)
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 1 || persisted["g2"].ID != "g2" {
		t.Fatalf("persisted after g2 = %+v", persisted)
	}
	if err := eng.Process(ctx, evSeq("e3", "g1", "again")); err != nil {
		t.Fatalf("g1 at capacity: %v", err)
	}
	if chats := p.Chats(); len(chats) != 1 || chats[0].ID != "g2" {
		t.Fatalf("capacity exceeded: %+v", chats)
	}
	if attempts, successes := st.counts(); attempts != 2 || successes != 1 {
		t.Fatalf("attempts=%d successes=%d, want 2/1", attempts, successes)
	}
}

// TestBroadcastTrackCanceledContextDoesNotPublish579 验证取消的 Put 不留下内存条目，
// 下一次正常事件仍可重试成功。
func TestBroadcastTrackCanceledContextDoesNotPublish579(t *testing.T) {
	st := &injectedPutStore{Store: state.NewMemory()}
	eng, h := newHostWithState(t, st, nil)
	p := broadcastPlugin(t, h)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := eng.Process(canceled, evSeq("e1", "g1", "hello")); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled track error = %v, want context.Canceled", err)
	}
	if len(p.Chats()) != 0 {
		t.Fatalf("canceled Put left chat: %+v", p.Chats())
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 0 {
		t.Fatalf("canceled Put persisted chat: %+v", persisted)
	}
	if err := eng.Process(context.Background(), evSeq("e2", "g1", "hello")); err != nil {
		t.Fatalf("retry after canceled Put: %v", err)
	}
	if chats := p.Chats(); len(chats) != 1 || chats[0].ID != "g1" {
		t.Fatalf("chats after retry = %+v", chats)
	}
	if attempts, successes := st.counts(); attempts != 2 || successes != 1 {
		t.Fatalf("attempts=%d successes=%d, want 2/1", attempts, successes)
	}
}

// TestBroadcastTrackConcurrentSameChatSinglePersist579 验证同会话并发事件在首次失败后
// 仅重试一次并成功持久化一次，不产生重复写入或幽灵条目。
func TestBroadcastTrackConcurrentSameChatSinglePersist579(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	st := &injectedPutStore{
		Store: state.NewMemory(), failFirst: 1,
		onPut: func(attempt int) {
			if attempt == 0 {
				startedOnce.Do(func() { close(started) })
				<-release
			}
		},
	}
	eng, h := newHostWithState(t, st, nil)
	p := broadcastPlugin(t, h)

	const workers = 12
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- eng.Process(context.Background(), evSeq("ev-"+string(rune('a'+i)), "g1", "hello"))
		}(i)
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)

	var failures, successCount int
	for err := range errs {
		if err == nil {
			successCount++
			continue
		}
		failures++
		if !strings.Contains(err.Error(), errInjectedPut.Error()) {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if failures != 1 || successCount != workers-1 {
		t.Fatalf("concurrent outcomes: failures=%d successes=%d, want 1/%d", failures, successCount, workers-1)
	}
	if attempts, successes := st.counts(); attempts != 2 || successes != 1 {
		t.Fatalf("attempts=%d successes=%d, want 2/1", attempts, successes)
	}
	if chats := p.Chats(); len(chats) != 1 || chats[0].ID != "g1" {
		t.Fatalf("chats = %+v", chats)
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 1 || persisted["g1"].ID != "g1" {
		t.Fatalf("persisted = %+v", persisted)
	}
}

// TestBroadcastTrackConcurrentDifferentChatsRespectMaxChats579 验证并发的不同会话不会
// 超额持久化，最终内存/落盘数量都等于 maxChats 且无竞态。
func TestBroadcastTrackConcurrentDifferentChatsRespectMaxChats579(t *testing.T) {
	st := &injectedPutStore{Store: state.NewMemory()}
	eng, h := newHostWithState(t, st, map[string]any{"max_chats": 3})
	p := broadcastPlugin(t, h)

	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- eng.Process(context.Background(), evSeq("ev-"+string(rune('a'+i)), "g"+string(rune('a'+i)), "hello"))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent track error: %v", err)
		}
	}
	if chats := p.Chats(); len(chats) != 3 {
		t.Fatalf("chats = %d (%+v), want 3", len(chats), chats)
	}
	if attempts, successes := st.counts(); successes != 3 || attempts != 3 {
		t.Fatalf("attempts=%d successes=%d, want 3/3", attempts, successes)
	}
	if persisted := persistedChats(t, st.Store); len(persisted) != 3 {
		t.Fatalf("persisted chats = %d, want 3", len(persisted))
	}
}

// TestBroadcastTrackPersistenceAcrossBackends579 验证 memory/file/sqlite 后端在失败重试后
// 均可重载恢复；Redis 由独立 env-gated 用例覆盖。
func TestBroadcastTrackPersistenceAcrossBackends579(t *testing.T) {
	factories := []struct {
		name string
		open func(t *testing.T) state.Store
	}{
		{"memory", func(*testing.T) state.Store { return state.NewMemory() }},
		{"file", func(t *testing.T) state.Store {
			st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "state")})
			if err != nil {
				t.Fatalf("filestore.Open: %v", err)
			}
			return st
		}},
		{"sqlite", func(t *testing.T) state.Store {
			st, err := sqlitestore.Open(sqlitestore.Config{Path: filepath.Join(t.TempDir(), "state.db")})
			if err != nil {
				t.Fatalf("sqlitestore.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		}},
	}
	for _, tc := range factories {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.open(t)
			st := &injectedPutStore{Store: raw, failFirst: 1}
			eng, _ := newHostWithState(t, st, nil)
			if err := eng.Process(context.Background(), evSeq("e1", "g1", "hello")); err == nil {
				t.Fatal("first Put failure was not surfaced")
			}
			if err := eng.Process(context.Background(), evSeq("e2", "g1", "hello")); err != nil {
				t.Fatalf("retry Put: %v", err)
			}
			_, reloaded := newHostWithState(t, raw, nil)
			chats := broadcastPlugin(t, reloaded).Chats()
			if len(chats) != 1 || chats[0].ID != "g1" {
				t.Fatalf("reloaded chats = %+v", chats)
			}
		})
	}
}

// TestBroadcastTrackRedisLoaderEnvGated579 验证 Redis 后端失败重试/重载一致性；
// 未配置 REDIS_URL 时显式跳过，由 CI service 执行，本地跳过不计为通过。
func TestBroadcastTrackRedisEnvGated579(t *testing.T) {
	raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis broadcast persistence integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Redis ping: %v", err)
	}
	prefix := testutil.UniqueName(t, "testbroadcast:") + ":"
	store, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		_ = client.Close()
		t.Fatalf("redisstore.Open: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		iter := client.Scan(cleanupCtx, 0, prefix+"*", 256).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
		_ = client.Close()
	})
	wrapped := &injectedPutStore{Store: store, failFirst: 1}
	eng, _ := newHostWithState(t, wrapped, nil)
	if err := eng.Process(ctx, evSeq("e1", "g1", "hello")); err == nil {
		t.Fatal("first Redis Put failure was not surfaced")
	}
	if err := eng.Process(ctx, evSeq("e2", "g1", "hello")); err != nil {
		t.Fatalf("Redis retry Put: %v", err)
	}
	_, reloaded := newHostWithState(t, store, nil)
	chats := broadcastPlugin(t, reloaded).Chats()
	if len(chats) != 1 || chats[0].ID != "g1" {
		t.Fatalf("Redis reloaded chats = %+v", chats)
	}
}
