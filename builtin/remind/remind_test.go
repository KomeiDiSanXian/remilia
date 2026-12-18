package remind

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.mu.Lock()
	c.effects = append(c.effects, e)
	c.mu.Unlock()
	return nil
}

func (c *captureEmitter) snapshot() []effect.Effect {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]effect.Effect(nil), c.effects...)
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host, *captureEmitter) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	em := &captureEmitter{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Emitter: em,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h, em
}

func msg(text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestRemindFire(t *testing.T) {
	eng, h, em := newHost(t)
	inst, _ := h.Get("remind")
	p := inst.(*Plugin)
	if p.emitter == nil {
		t.Fatal("emitter not injected")
	}
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return base }
	if err := eng.Process(engine.WithEmitter(context.Background(), em), msg("/remind 10m 喝水")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	em.mu.Lock()
	em.effects = nil
	em.mu.Unlock()
	p.now = func() time.Time { return base.Add(11 * time.Minute) }
	if err := p.due(context.Background()); err != nil {
		t.Fatalf("due: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 || effects[0].Chat.ID != "g" || effects[0].Message.Segments[0].Text != "喝水" {
		t.Fatalf("effects = %+v", effects)
	}
	// 触发后应删除。
	items, _ := p.store.List(context.Background(), namespace, "remind:", 0)
	if len(items) != 0 {
		t.Fatalf("reminders left = %d", len(items))
	}
}

func TestRemindListAndDeleteOwnership(t *testing.T) {
	eng, h, em := newHost(t)
	if err := eng.Process(engine.WithEmitter(context.Background(), em), msg("/remind 1h a")); err != nil {
		t.Fatalf("Process add: %v", err)
	}
	inst, _ := h.Get("remind")
	p := inst.(*Plugin)
	list := p.list(context.Background(), "u")
	if len(list) != 1 {
		t.Fatalf("list = %+v", list)
	}
	if err := p.delete(context.Background(), "missing", "u"); err == nil {
		t.Fatal("missing reminder should fail")
	}
}
