package ping

import (
	"context"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (c *captureEmitter) Emit(_ context.Context, e effect.Effect) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, e)
	return nil
}

func TestPingPlugin(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	eng := engine.New()
	em := &captureEmitter{}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		Emitter:  em,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer host.Stop(ctx)

	ev := event.Event{
		ID:       "e1",
		DedupKey: "d1",
		Kind:     event.KindGroupMessage,
		Seq:      1,
		Chat:     event.Chat{ID: "chat"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "ping"}},
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
	}
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	em.mu.Lock()
	defer em.mu.Unlock()
	if len(em.effects) != 1 {
		t.Fatalf("effects = %d, want 1", len(em.effects))
	}
	if em.effects[0].DedupKey == "" || em.effects[0].ReplyTo != "d1" {
		t.Fatalf("unexpected effect: %+v", em.effects[0])
	}
}
