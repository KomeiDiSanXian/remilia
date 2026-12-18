package interaction

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *captureEmitter) last() (effect.Effect, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.effects) == 0 {
		return effect.Effect{}, false
	}
	return e.effects[len(e.effects)-1], true
}

func groupEvent() event.Event {
	now := fixedInteractionTestTime
	return event.Event{
		Schema: event.SchemaVersion, ID: "e1", DedupKey: "d1",
		Tenant: "t", Platform: "test", Account: "a",
		Kind: event.KindGroupMessage, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "c1", IsGroup: true}, Sender: event.User{ID: "u1"},
	}
}

func clickEvent(token, chat, user, dedupKey, nativeID string) event.Event {
	now := fixedInteractionTestTime
	return event.Event{
		Schema: event.SchemaVersion, ID: "e-" + dedupKey, DedupKey: dedupKey, NativeID: nativeID,
		Tenant: "t", Platform: "test", Account: "a",
		Kind: event.KindInteraction, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: chat}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: token}},
	}
}

func newTestRouter() *Router {
	return NewRouter(Options{Store: state.NewMemory(), Tenant: "t", Platform: "test", Account: "a"})
}

func TestRouterRouteHandlesValue(t *testing.T) {
	r := newTestRouter()
	em := &captureEmitter{}
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "opt-b", TTL: time.Minute, SingleUse: true,
	}, func(c *engine.Context, value string) error {
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "chosen:" + value})
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	c := engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-click", "i1"), em)
	res, err := r.Route(c)
	if err != nil || !res.Handled || res.Value != "opt-b" || res.Outcome != OutcomeHandled {
		t.Fatalf("Route = %+v, %v", res, err)
	}
	eff, ok := em.last()
	if !ok || len(eff.Message.Segments) != 1 || eff.Message.Segments[0].Text != "chosen:opt-b" {
		t.Fatalf("effects = %+v", em.effects)
	}
	// 新的平台交互 ID（重放）必须被拒绝，而不是再次执行 handler。
	res, err = r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-click-2", "i2"), em))
	if err != nil || res.Handled || res.Outcome != OutcomeReplayed {
		t.Fatalf("replay = %+v, %v", res, err)
	}
}

func TestRouterRejectsWrongUserChatAndExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	r := NewRouter(Options{Store: state.NewMemory(), Now: func() time.Time { return now }})
	r.Registry().SetClock(func() time.Time { return now })
	var called atomic.Int32
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: true,
	}, func(*engine.Context, string) error {
		called.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	cases := []struct {
		name string
		ev   event.Event
		want Outcome
	}{
		{"wrong-user", clickEvent(token, "c1", "u2", "d-u2", "i-u2"), OutcomeWrongUser},
		{"wrong-chat", clickEvent(token, "c2", "u1", "d-c2", "i-c2"), OutcomeWrongChat},
	}
	for _, tc := range cases {
		res, err := r.Route(engine.NewContext(context.Background(), tc.ev, nil))
		if err != nil || res.Handled || res.Outcome != tc.want {
			t.Fatalf("%s = %+v, %v", tc.name, res, err)
		}
	}
	if called.Load() != 0 {
		t.Fatalf("handler called for rejected clicks: %d", called.Load())
	}
	now = now.Add(2 * time.Minute)
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-late", "i-late"), nil))
	if err != nil || res.Handled || res.Outcome != OutcomeExpired {
		t.Fatalf("expired = %+v, %v", res, err)
	}
	if called.Load() != 0 {
		t.Fatalf("handler called for expired click: %d", called.Load())
	}
}

func TestRouterUnknownTokenIsNonBlocking(t *testing.T) {
	r := newTestRouter()
	c := engine.NewContext(context.Background(), clickEvent("missing", "c1", "u1", "d-x", "i-x"), nil)
	res, err := r.Route(c)
	if err != nil || res.Handled || res.Outcome != OutcomeUnknown || !errors.Is(res.Err, ErrUnknown) {
		t.Fatalf("Route = %+v, %v", res, err)
	}
	handled, err := r.DispatchInteraction(c)
	if err != nil || handled {
		t.Fatalf("DispatchInteraction = %v, %v", handled, err)
	}
}

func TestRouterDuplicateInteractionIgnored(t *testing.T) {
	r := newTestRouter()
	var called atomic.Int32
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: false,
	}, func(*engine.Context, string) error {
		called.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	first := clickEvent(token, "c1", "u1", "d-same", "i-same")
	if res, err := r.Route(engine.NewContext(context.Background(), first, nil)); err != nil || !res.Handled {
		t.Fatalf("first = %+v, %v", res, err)
	}
	// 同一平台交互 ID 的重复投递：不执行 handler。
	res, err := r.Route(engine.NewContext(context.Background(), first, nil))
	if err != nil || res.Handled || res.Outcome != OutcomeDuplicate {
		t.Fatalf("duplicate = %+v, %v", res, err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", called.Load())
	}
	// 同一条消息上的另一次点击（不同 DedupKey）仍然有效。
	second := clickEvent(token, "c1", "u1", "d-other", "i-same")
	if res, err := r.Route(engine.NewContext(context.Background(), second, nil)); err != nil || !res.Handled {
		t.Fatalf("second click = %+v, %v", res, err)
	}
	if called.Load() != 2 {
		t.Fatalf("handler calls = %d, want 2", called.Load())
	}
}

func TestRouterNoHandlerDoesNotConsume(t *testing.T) {
	r := newTestRouter()
	rec, err := r.Registry().Register(context.Background(), Record{
		Chat: "c1", User: "u1", Payload: "resume", SingleUse: true,
		Expires: fixedInteractionTestTime.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(rec.Token, "c1", "u1", "d-1", "i-1"), nil))
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler || !errors.Is(res.Err, ErrNoHandler) {
		t.Fatalf("no handler = %+v, %v", res, err)
	}
	var value string
	r.Register(rec.Token, func(_ *engine.Context, v string) error {
		value = v
		return nil
	})
	res, err = r.Route(engine.NewContext(context.Background(), clickEvent(rec.Token, "c1", "u1", "d-2", "i-2"), nil))
	if err != nil || !res.Handled || value != "resume" {
		t.Fatalf("after register = %+v, %v, value=%q", res, err, value)
	}
}

func TestRouterConcurrentClicksSingleWinner(t *testing.T) {
	r := newTestRouter()
	var called atomic.Int32
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: true,
	}, func(*engine.Context, string) error {
		called.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	const workers = 16
	var wins, replays atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			ev := clickEvent(token, "c1", "u1", "d-"+strconv.Itoa(n), "i-"+strconv.Itoa(n))
			res, err := r.Route(engine.NewContext(context.Background(), ev, nil))
			switch {
			case err == nil && res.Handled:
				wins.Add(1)
			case err == nil && res.Outcome == OutcomeReplayed:
				replays.Add(1)
			default:
				t.Errorf("route = %+v, %v", res, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || replays.Load() != workers-1 || called.Load() != 1 {
		t.Fatalf("wins=%d replays=%d called=%d, want 1/%d/1", wins.Load(), replays.Load(), called.Load(), workers-1)
	}
}

func TestRouterHandlerFailureIsReported(t *testing.T) {
	r := newTestRouter()
	wantErr := errors.New("boom")
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: true,
	}, func(*engine.Context, string) error { return wantErr })
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-err", "i-err"), nil))
	if !res.Handled || res.Outcome != OutcomeFailed || !errors.Is(err, wantErr) {
		t.Fatalf("Route = %+v, %v", res, err)
	}
}

func TestTokenFromEvent(t *testing.T) {
	ev := clickEvent("tok", "c1", "u1", "d1", "i1")
	ev.Segments = []event.Segment{
		{Type: event.SegmentText, Text: "some noise"},
		{Type: event.SegmentText, Text: "ignored", Extra: map[string]jsonx.RawMessage{"custom_id": jsonx.RawMessage(`"extra-token"`)}},
	}
	if got := TokenFromEvent(ev); got != "extra-token" {
		t.Fatalf("TokenFromEvent = %q, want extra-token", got)
	}
	// Discord 组件交互的文本形如 "custom_id v1,v2"。
	discord := clickEvent("b1 v1,v2", "c1", "u1", "d2", "i2")
	if got := TokenFromEvent(discord); got != "b1" {
		t.Fatalf("TokenFromEvent(discord) = %q, want b1", got)
	}
	if got := TokenFromEvent(event.Event{}); got != "" {
		t.Fatalf("empty event token = %q", got)
	}
	if got := InteractionID(clickEvent("x", "c", "u", "d3", "i3")); got != "i3|d3" {
		t.Fatalf("InteractionID = %q", got)
	}
}

func TestRouterIgnoresOtherKinds(t *testing.T) {
	r := newTestRouter()
	res, err := r.Route(engine.NewContext(context.Background(), groupEvent(), nil))
	if err != nil || res.Outcome != OutcomeIgnored || res.Handled {
		t.Fatalf("Route = %+v, %v", res, err)
	}
}

// transientGetStore 包装 state.Store，在第 failFrom 次起的 Get 返回临时后端错误，
// 用于模拟 Redis/状态后端瞬时故障（#385）。
type transientGetStore struct {
	state.Store
	mu       sync.Mutex
	gets     int
	failFrom int
	err      error
}

func (s *transientGetStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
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

func (s *transientGetStore) setFailFrom(failFrom int) {
	s.mu.Lock()
	s.failFrom = failFrom
	s.mu.Unlock()
}

// transientCASStore 拦截 Consume 阶段的 CAS 失败（#234/#235 验证计划）。
type transientCASStore struct {
	state.Store
	fail atomic.Bool
	err  error
}

func (s *transientCASStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if s.fail.Load() {
		return false, s.err
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

// TestInteractionStorageErrorReturnsErrorAndIsRetryable 覆盖 #385：Consume
// 阶段的存储故障必须返回非 nil error，且不能留下 InteractionID 去重 claim
// 阻止同一点击重试；业务域错误保持 nil error。
func TestInteractionStorageErrorReturnsErrorAndIsRetryable(t *testing.T) {
	ctx := context.Background()
	st := &transientGetStore{Store: state.NewMemory(), err: errors.New("transient backend unavailable")}
	// 第 1 次 Get 是 Route 预读，第 2 次 Get 在 Consume 内应失败。
	st.setFailFrom(2)
	r := NewRouter(Options{Store: st, Tenant: "t", Platform: "test", Account: "a"})
	var called atomic.Int32
	var value atomic.Value
	token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
		Payload: "multi", TTL: time.Minute, SingleUse: false,
	}, func(_ *engine.Context, v string) error {
		called.Add(1)
		value.Store(v)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	click := clickEvent(token, "c1", "u1", "d-transient", "i-transient")
	res, err := r.Route(engine.NewContext(ctx, click, nil))
	if err == nil {
		t.Fatalf("Route on storage failure = %+v, nil; want non-nil error", res)
	}
	if !errors.Is(err, st.err) {
		t.Fatalf("Route error = %v, want backend failure %v", err, st.err)
	}
	if res.Handled || called.Load() != 0 {
		t.Fatalf("storage failure handled=%v called=%d, want false/0", res.Handled, called.Load())
	}
	if res.Outcome == OutcomeHandled {
		t.Fatalf("storage failure outcome = %s, must not be handled", res.Outcome)
	}

	// 清除故障后，同一点击（同一 InteractionID）必须可重试，而不是 Duplicate。
	st.setFailFrom(0)
	res, err = r.Route(engine.NewContext(ctx, click, nil))
	if err != nil || !res.Handled || res.Outcome != OutcomeHandled {
		t.Fatalf("retry after storage recovery = %+v, %v; want OutcomeHandled, nil", res, err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", called.Load())
	}
	if got, _ := value.Load().(string); got != "multi" {
		t.Fatalf("handler value = %q, want multi", got)
	}
	// 真正重复投递仍必须去重。
	res, err = r.Route(engine.NewContext(ctx, click, nil))
	if err != nil || res.Handled || res.Outcome != OutcomeDuplicate {
		t.Fatalf("duplicate delivery = %+v, %v; want OutcomeDuplicate, nil", res, err)
	}
	if called.Load() != 1 {
		t.Fatalf("handler calls after duplicate = %d, want 1", called.Load())
	}

	t.Run("domain outcomes stay non-error", func(t *testing.T) {
		newRouterAt := func(now *time.Time) *Router {
			clock := func() time.Time { return *now }
			r := NewRouter(Options{Store: state.NewMemory(), Now: clock, Tenant: "t", Platform: "test", Account: "a"})
			r.Registry().SetClock(clock)
			return r
		}
		handler := func(*engine.Context, string) error { return nil }
		check := func(t *testing.T, name string, res Result, err error, want Outcome, wantErr error) {
			t.Helper()
			if err != nil || res.Handled || res.Outcome != want {
				t.Fatalf("%s = %+v, %v; want outcome=%s, err=nil", name, res, err, want)
			}
			if !errors.Is(res.Err, wantErr) {
				t.Fatalf("%s Err = %v, want %v", name, res.Err, wantErr)
			}
		}

		now := time.Unix(1_700_000_000, 0)
		r := newRouterAt(&now)
		res, err := r.Route(engine.NewContext(ctx, clickEvent("unknown-token", "c1", "u1", "d-unknown", "i-unknown"), nil))
		check(t, "unknown", res, err, OutcomeUnknown, ErrUnknown)

		now = time.Unix(1_700_000_000, 0)
		r = newRouterAt(&now)
		expiredToken, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction expired: %v", err)
		}
		now = now.Add(2 * time.Minute)
		res, err = r.Route(engine.NewContext(ctx, clickEvent(expiredToken, "c1", "u1", "d-expired", "i-expired"), nil))
		check(t, "expired", res, err, OutcomeExpired, ErrExpired)

		now = time.Unix(1_700_000_000, 0)
		r = newRouterAt(&now)
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction bound: %v", err)
		}
		res, err = r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u2", "d-wrong-user", "i-wrong-user"), nil))
		check(t, "wrong-user", res, err, OutcomeWrongUser, ErrWrongUser)
		res, err = r.Route(engine.NewContext(ctx, clickEvent(token, "c2", "u1", "d-wrong-chat", "i-wrong-chat"), nil))
		check(t, "wrong-chat", res, err, OutcomeWrongChat, ErrWrongChat)

		now = time.Unix(1_700_000_000, 0)
		r = newRouterAt(&now)
		token, err = r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction replay: %v", err)
		}
		first := clickEvent(token, "c1", "u1", "d-replay-1", "i-replay-1")
		if res, err := r.Route(engine.NewContext(ctx, first, nil)); err != nil || !res.Handled {
			t.Fatalf("first click = %+v, %v; want handled", res, err)
		}
		res, err = r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-replay-2", "i-replay-2"), nil))
		check(t, "replayed", res, err, OutcomeReplayed, ErrReplayed)
	})

	// #234/#235 验证计划：Consume/CAS 阶段存储错误同样必须返回可重试 error，
	// 且不得留下 InteractionID 去重 claim。
	t.Run("consume CAS failure is retryable", func(t *testing.T) {
		casErr := errors.New("transient cas backend")
		st := &transientCASStore{Store: state.NewMemory(), err: casErr}
		r := NewRouter(Options{Store: st, Tenant: "t", Platform: "test", Account: "a"})
		var called atomic.Int32
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "single", TTL: time.Minute, SingleUse: true,
		}, func(*engine.Context, string) error {
			called.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("RegisterInteraction: %v", err)
		}
		click := clickEvent(token, "c1", "u1", "d-cas", "i-cas")
		st.fail.Store(true)
		res, err := r.Route(engine.NewContext(ctx, click, nil))
		if !errors.Is(err, casErr) || res.Handled || res.Outcome == OutcomeHandled {
			t.Fatalf("CAS failure Route = %+v, %v; want non-nil backend error, not handled", res, err)
		}
		if called.Load() != 0 {
			t.Fatalf("handler called on CAS failure: %d", called.Load())
		}
		st.fail.Store(false)
		res, err = r.Route(engine.NewContext(ctx, click, nil))
		if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "single" {
			t.Fatalf("retry after CAS recovery = %+v, %v; want handled single", res, err)
		}
		if called.Load() != 1 {
			t.Fatalf("handler calls after retry = %d, want 1", called.Load())
		}
		// 成功消费后重复投递仍按去重拒绝，不重复执行 handler。
		res, err = r.Route(engine.NewContext(ctx, click, nil))
		if err != nil || res.Handled || res.Outcome != OutcomeDuplicate {
			t.Fatalf("duplicate after CAS recovery = %+v, %v; want OutcomeDuplicate", res, err)
		}
		if called.Load() != 1 {
			t.Fatalf("handler calls after duplicate = %d, want 1", called.Load())
		}
	})

	// #235 验证计划：handler 在消费后失败不得导致同一点击重复执行。
	t.Run("handler failure does not double execute", func(t *testing.T) {
		r := newTestRouter()
		handlerErr := errors.New("handler boom")
		var called atomic.Int32
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "once", TTL: time.Minute, SingleUse: true,
		}, func(*engine.Context, string) error {
			called.Add(1)
			return handlerErr
		})
		if err != nil {
			t.Fatalf("RegisterInteraction: %v", err)
		}
		click := clickEvent(token, "c1", "u1", "d-handler-fail", "i-handler-fail")
		res, err := r.Route(engine.NewContext(ctx, click, nil))
		if !errors.Is(err, handlerErr) || res.Outcome != OutcomeFailed || !res.Handled {
			t.Fatalf("first failing click = %+v, %v; want OutcomeFailed wrapping handler error", res, err)
		}
		if called.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1", called.Load())
		}
		// 同一交互 ID 重复投递必须被去重，不再次执行 handler。
		res, err = r.Route(engine.NewContext(ctx, click, nil))
		if err != nil || res.Handled || res.Outcome != OutcomeDuplicate {
			t.Fatalf("duplicate failing click = %+v, %v; want OutcomeDuplicate", res, err)
		}
		// 换新交互 ID 重放同一 single-use token 必须是 OutcomeReplayed，不执行 handler。
		res, err = r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-handler-fail-2", "i-handler-fail-2"), nil))
		if err != nil || res.Handled || res.Outcome != OutcomeReplayed {
			t.Fatalf("replayed after failed handler = %+v, %v; want OutcomeReplayed", res, err)
		}
		if called.Load() != 1 {
			t.Fatalf("handler calls after duplicate/replay = %d, want 1", called.Load())
		}
	})
}

func TestRouterCloseReleasesHandlers(t *testing.T) {
	r := newTestRouter()
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: false,
	}, func(*engine.Context, string) error { return nil })
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	r.Close()
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d", "i"), nil))
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler {
		t.Fatalf("after Close = %+v, %v", res, err)
	}
	if !strings.Contains(ErrNoHandler.Error(), "handler") {
		t.Fatalf("ErrNoHandler = %v", ErrNoHandler)
	}
}
