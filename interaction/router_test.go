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
	now := time.Now()
	return event.Event{
		Schema: event.SchemaVersion, ID: "e1", DedupKey: "d1",
		Tenant: "t", Platform: "test", Account: "a",
		Kind: event.KindGroupMessage, OccurredAt: now, ReceivedAt: now,
		Chat: event.Chat{ID: "c1", IsGroup: true}, Sender: event.User{ID: "u1"},
	}
}

func clickEvent(token, chat, user, dedupKey, nativeID string) event.Event {
	now := time.Now()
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
		Expires: time.Now().Add(time.Minute),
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
	for i := 0; i < workers; i++ {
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
