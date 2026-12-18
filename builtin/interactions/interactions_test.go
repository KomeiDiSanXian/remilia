package interactions

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

var fixedInteractionTestTime = time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)

type testEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *testEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *testEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.effects)
}

func newMessage(text string) event.Event {
	now := fixedInteractionTestTime
	return event.Event{
		Schema: event.SchemaVersion, ID: "e-" + text, DedupKey: "d-" + text,
		Tenant: "t", Platform: "test", Account: "a",
		Kind: event.KindGroupMessage, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "c1", IsGroup: true}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newClick(token, dedup string) event.Event {
	now := fixedInteractionTestTime
	return event.Event{
		Schema: event.SchemaVersion, ID: "e-" + dedup, DedupKey: dedup, NativeID: "i-" + dedup,
		Tenant: "t", Platform: "test", Account: "a",
		Kind: event.KindInteraction, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "c1", IsGroup: true}, Sender: event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: token}},
	}
}

func setupPlugin(t *testing.T) (*engine.Engine, *interaction.Router, *plugin.Context) {
	t.Helper()
	return setupPluginWithState(t, state.NewMemory())
}

func setupPluginWithState(t *testing.T, st state.Store) (*engine.Engine, *interaction.Router, *plugin.Context) {
	t.Helper()
	eng := engine.New()
	pctx := &plugin.Context{
		Ctx:     context.Background(),
		Engine:  eng,
		State:   st,
		Account: &testAccount,
		Logger:  slog.New(slog.DiscardHandler),
	}
	inst, err := setup(pctx)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	router, ok := inst.(*interaction.Router)
	if !ok {
		t.Fatalf("instance = %T, want *interaction.Router", inst)
	}
	return eng, router, pctx
}

var testAccount = identity.AccountRef{Tenant: "t", Platform: "test", Account: "a"}

// TestPluginDispatchesRegisteredToken 覆盖 OnInteraction → 按钮 token → 点击回调。
func TestPluginDispatchesRegisteredToken(t *testing.T) {
	eng, router, _ := setupPlugin(t)
	em := &testEmitter{}
	var got atomic.Value
	eng.OnCommand(event.KindGroupMessage, "ask").ID("ask").Handle(func(c *engine.Context) error {
		token, err := c.OnInteractionChoice("yes", func(ic *engine.Context, value string) error {
			got.Store(value)
			return ic.Reply(event.Segment{Type: event.SegmentText, Text: "ok:" + value})
		}, time.Minute)
		if err != nil {
			return err
		}
		got.Store("token:" + token)
		return nil
	})
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, newMessage("ask")); err != nil {
		t.Fatalf("Process ask: %v", err)
	}
	token, _ := got.Load().(string)
	if token == "" || token[:6] != "token:" {
		t.Fatalf("token = %q", token)
	}
	token = token[6:]
	before := em.count()
	if err := eng.Process(ctx, newClick(token, "d-click")); err != nil {
		t.Fatalf("Process click: %v", err)
	}
	if value, _ := got.Load().(string); value != "yes" {
		t.Fatalf("handler value = %q, want yes", value)
	}
	if em.count() != before+1 {
		t.Fatalf("effects = %d, want %d", em.count(), before+1)
	}
	// 重放（新的平台交互 ID）被静默拒绝，不向引擎返回错误。
	if err := eng.Process(ctx, newClick(token, "d-replay")); err != nil {
		t.Fatalf("Process replay: %v", err)
	}
	if em.count() != before+1 {
		t.Fatalf("replay produced effects: %d", em.count())
	}
	if router.Registry() == nil {
		t.Fatal("router registry is nil")
	}
}

// TestUnknownTokenDoesNotBlockOtherHandlers 覆盖“未知 token 返回 nil + 不阻断”。
func TestUnknownTokenDoesNotBlockOtherHandlers(t *testing.T) {
	eng, _, _ := setupPlugin(t)
	var observed atomic.Int32
	// 优先级 0，位于 interactions（-900）之后；如果插件 Block 或返回错误就收不到。
	eng.On(event.KindInteraction).ID("observer").Handle(func(*engine.Context) error {
		observed.Add(1)
		return nil
	})
	if err := eng.Process(context.Background(), newClick("unknown-token", "d-unknown")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if observed.Load() != 1 {
		t.Fatalf("observer calls = %d, want 1", observed.Load())
	}
}

// TestDuplicateDeliveryIgnored 覆盖平台交互 ID 去重（多击 token 也不会重复执行）。
func TestDuplicateDeliveryIgnored(t *testing.T) {
	eng, router, _ := setupPlugin(t)
	var called atomic.Int32
	emit := newMessage("emit")
	emit.Chat.ID = "c1"
	token, err := router.RegisterInteraction(context.Background(), emit, engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: false,
	}, func(*engine.Context, string) error {
		called.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	click := newClick(token, "d-same")
	if err := eng.Process(context.Background(), click); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if err := eng.Process(context.Background(), click); err != nil {
		t.Fatalf("Process duplicate: %v", err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", called.Load())
	}
}

// transientInteractionStore 从第 failFrom 次 Get 起返回临时后端错误（#385）。
type transientInteractionStore struct {
	state.Store
	mu       sync.Mutex
	gets     int
	failFrom int
	err      error
}

func (s *transientInteractionStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	s.gets++
	fail := s.err != nil && s.failFrom > 0 && s.gets >= s.failFrom
	failErr := s.err
	s.mu.Unlock()
	if fail {
		return nil, failErr
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *transientInteractionStore) setFailFrom(failFrom int) {
	s.mu.Lock()
	s.failFrom = failFrom
	s.mu.Unlock()
}

// TestInteractionStorageErrorReturnsErrorAndIsRetryable 覆盖 #385：交互插件
// 的 dispatch 必须把存储错误返回给 engine/runtime（而不是吞掉导致事件提交），
// 且故障清除后同一点击可重试并命中多击 token handler。
func TestInteractionStorageErrorReturnsErrorAndIsRetryable(t *testing.T) {
	ctx := context.Background()
	st := &transientInteractionStore{Store: state.NewMemory(), err: errors.New("transient backend unavailable")}
	// Get #1 为 Route 预读成功，Get #2 在 Consume 中失败。
	st.setFailFrom(2)
	eng, router, _ := setupPluginWithState(t, st)
	var called atomic.Int32
	token, err := router.RegisterInteraction(ctx, newMessage("emit"), engine.InteractionSpec{
		Payload: "multi", TTL: time.Minute, SingleUse: false,
	}, func(*engine.Context, string) error {
		called.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	click := newClick(token, "d-storage")
	if err := eng.Process(ctx, click); err == nil {
		t.Fatal("Process on storage failure returned nil, want propagated backend error")
	} else if !errors.Is(err, st.err) {
		t.Fatalf("Process error = %v, want backend error %v", err, st.err)
	}
	if called.Load() != 0 {
		t.Fatalf("handler called on storage failure = %d, want 0", called.Load())
	}

	st.setFailFrom(0)
	if err := eng.Process(ctx, click); err != nil {
		t.Fatalf("Process retry after recovery: %v", err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls after retry = %d, want 1", called.Load())
	}
	// 成功后真正重复投递仍按平台交互 ID 去重且不报错。
	if err := eng.Process(ctx, click); err != nil {
		t.Fatalf("Process duplicate: %v", err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls after duplicate = %d, want 1", called.Load())
	}
}

func TestTeardownClearsEngineService(t *testing.T) {
	eng, _, pctx := setupPlugin(t)
	if eng.InteractionService() == nil {
		t.Fatal("interaction service not installed")
	}
	if err := teardown(pctx); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if eng.InteractionService() != nil {
		t.Fatal("interaction service still installed after teardown")
	}
}

func TestManifest(t *testing.T) {
	d := New()
	if err := d.Manifest.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if d.Manifest.Scope != plugin.ScopeAccount || d.Manifest.Source != plugin.SourceBuiltin {
		t.Fatalf("manifest = %+v", d.Manifest)
	}
}
