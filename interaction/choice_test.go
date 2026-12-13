package interaction

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newTestManager(t *testing.T) *fsm.Manager {
	t.Helper()
	mgr := fsm.New(state.NewMemory())
	if err := mgr.Register(fsm.Definition{
		Name: "confirm", Initial: "idle", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return mgr
}

func TestAwaitChoiceButtonsResumeSession(t *testing.T) {
	r := newTestRouter()
	mgr := newTestManager(t)
	em := &captureEmitter{}
	c := engine.NewContext(context.Background(), groupEvent(), em)
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Prompt: "选一个",
		Options: []Choice{
			{Value: "a", Label: "A"},
			{Value: "b", Label: "B"},
		},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("tokens = %v", tokens)
	}
	eff, ok := em.last()
	if !ok || len(eff.Message.Buttons) != 2 {
		t.Fatalf("effect = %+v", eff)
	}
	if eff.Message.Buttons[1].ID != tokens[1] || eff.Message.Buttons[1].Label != "B" {
		t.Fatalf("buttons = %+v", eff.Message.Buttons)
	}
	if !strings.Contains(eff.Message.Segments[0].Text, "1. A") {
		t.Fatalf("prompt = %q", eff.Message.Segments[0].Text)
	}
	sess, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if sess.State != "idle" {
		t.Fatalf("state = %q, want idle", sess.State)
	}
	if choices, ok := PendingChoices(sess); !ok || len(choices) != 2 {
		t.Fatalf("pending choices = %v, %v", choices, ok)
	}

	click := clickEvent(tokens[1], "c1", "u1", "d-click", "i-click")
	res, err := r.Route(engine.NewContext(context.Background(), click, em))
	if err != nil || !res.Handled || res.Value != "b" {
		t.Fatalf("Route = %+v, %v", res, err)
	}
	sess, err = mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get after click: %v", err)
	}
	if sess.State != "b" {
		t.Fatalf("state after click = %q, want b", sess.State)
	}
	if _, ok := PendingChoices(sess); ok {
		t.Fatal("pending choices not cleared after click")
	}
	last, _ := em.last()
	if got := last.Message.Segments[0].Text; !strings.Contains(got, "已选择：B") {
		t.Fatalf("confirmation = %q", got)
	}
}

func TestAwaitChoiceWrongUserCannotResume(t *testing.T) {
	r := newTestRouter()
	mgr := newTestManager(t)
	c := engine.NewContext(context.Background(), groupEvent(), &captureEmitter{})
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	click := clickEvent(tokens[0], "c1", "u2", "d-other", "i-other")
	res, err := r.Route(engine.NewContext(context.Background(), click, nil))
	if err != nil || res.Handled || res.Outcome != OutcomeWrongUser {
		t.Fatalf("Route = %+v, %v", res, err)
	}
}

func TestAwaitChoiceTextFallback(t *testing.T) {
	r := newTestRouter()
	mgr := newTestManager(t)
	em := &captureEmitter{}
	c := engine.NewContext(context.Background(), groupEvent(), em)
	if _, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Prompt:  "选一个",
		Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
		TTL:     time.Minute,
		Buttons: false,
	}); err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	eff, _ := em.last()
	if len(eff.Message.Buttons) != 0 {
		t.Fatalf("text fallback sent buttons: %+v", eff.Message.Buttons)
	}
	text := eff.Message.Segments[0].Text
	if !strings.Contains(text, "1. A") || !strings.Contains(text, "2. B") {
		t.Fatalf("fallback prompt = %q", text)
	}
	sess, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	value, ok, err := ApplyTextChoice(context.Background(), mgr, sess, "2")
	if err != nil || !ok || value != "b" {
		t.Fatalf("ApplyTextChoice = %q, %v, %v", value, ok, err)
	}
	sess, err = mgr.Get(context.Background(), c, "confirm")
	if err != nil {
		t.Fatalf("Get after text: %v", err)
	}
	if sess.State != "b" {
		t.Fatalf("state = %q, want b", sess.State)
	}
	if _, ok, err := ApplyTextChoice(context.Background(), mgr, sess, "1"); err != nil || ok {
		t.Fatalf("second ApplyTextChoice = %v, %v (pending should be cleared)", ok, err)
	}
}

// TestAwaitChoiceTextFallbackThroughFSM 走完整的 fsm 路由：选择提示发出后，
// 同一用户的下一条文本消息被 Definition.Handler 解析为选项 2。
func TestAwaitChoiceTextFallbackThroughFSM(t *testing.T) {
	store := state.NewMemory()
	mgr := fsm.New(store)
	eng := engine.New()
	if err := mgr.Attach(eng); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := mgr.Register(fsm.Definition{
		Name: "pick", Initial: "idle", TTL: time.Minute,
		Handler: func(c *engine.Context, s *fsm.Session) error {
			value, ok, err := ApplyTextChoice(c.Context(), mgr, s, event.Content(c.Event()))
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "已选择：" + value})
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r := NewRouter(Options{Store: store})
	em := &captureEmitter{}
	eng.OnCommand(event.KindGroupMessage, "pick").
		ID("pick/ask").
		Handle(func(c *engine.Context) error {
			_, err := r.AwaitChoice(c, mgr, "pick", AwaitChoiceOptions{
				Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
				TTL:     time.Minute,
				Buttons: false,
			})
			return err
		})
	ask := groupEvent()
	ask.Segments = []event.Segment{{Type: event.SegmentText, Text: "/pick"}}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ask); err != nil {
		t.Fatalf("Process ask: %v", err)
	}
	answer := groupEvent()
	answer.DedupKey = "d-answer"
	answer.Segments = []event.Segment{{Type: event.SegmentText, Text: "2"}}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), answer); err != nil {
		t.Fatalf("Process answer: %v", err)
	}
	c := engine.NewContext(context.Background(), groupEvent(), em)
	sess, err := mgr.Get(context.Background(), c, "pick")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if sess.State != "b" {
		t.Fatalf("state = %q, want b", sess.State)
	}
	last, _ := em.last()
	if !strings.Contains(last.Message.Segments[0].Text, "已选择：b") {
		t.Fatalf("reply = %q", last.Message.Segments[0].Text)
	}
}

func TestAwaitInteractionSingleOption(t *testing.T) {
	r := newTestRouter()
	mgr := newTestManager(t)
	em := &captureEmitter{}
	c := engine.NewContext(context.Background(), groupEvent(), em)
	token, err := r.AwaitInteraction(c, mgr, "confirm", AwaitInteractionOptions{
		Prompt: "确认？", Value: "yes", Label: "确认", TTL: time.Minute, Buttons: true,
	})
	if err != nil || token == "" {
		t.Fatalf("AwaitInteraction = %q, %v", token, err)
	}
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-yes", "i-yes"), em))
	if err != nil || !res.Handled || res.Value != "yes" {
		t.Fatalf("Route = %+v, %v", res, err)
	}
	sess, err := mgr.Get(context.Background(), c, "confirm")
	if err != nil || sess.State != "yes" {
		t.Fatalf("session = %+v, %v", sess, err)
	}
	if _, err := r.AwaitInteraction(c, mgr, "confirm", AwaitInteractionOptions{Value: ""}); err == nil {
		t.Fatal("empty interaction value accepted")
	}
}

type fakeReporter struct{ caps transport.Capabilities }

func (f fakeReporter) Capabilities() transport.Capabilities { return f.caps }

func TestSupportsButtons(t *testing.T) {
	if SupportsButtons(nil) {
		t.Fatal("nil services reported button support")
	}
	if SupportsButtons(map[string]any{"platform": "not-a-reporter"}) {
		t.Fatal("non-reporter reported button support")
	}
	services := map[string]any{"platform": fakeReporter{caps: transport.Capabilities{Buttons: true}}}
	if !SupportsButtons(services) {
		t.Fatal("reporter with Buttons=true not detected")
	}
	services = map[string]any{"platform": fakeReporter{caps: transport.Capabilities{}}}
	if SupportsButtons(services) {
		t.Fatal("reporter with Buttons=false detected as button-capable")
	}
}
