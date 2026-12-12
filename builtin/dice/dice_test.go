package dice

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestEvaluate(t *testing.T) {
	roll := func(int) int { return 4 }
	total, detail, err := evaluate("2d6+3", 100, 1000, roll)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if total != 11 || !strings.Contains(detail, "4,4") {
		t.Fatalf("total=%d detail=%s", total, detail)
	}
	total, _, err = evaluate("1d20-2", 100, 1000, func(int) int { return 10 })
	if err != nil || total != 8 {
		t.Fatalf("total=%d err=%v", total, err)
	}
	if _, _, err := evaluate("2d", 100, 1000, roll); err == nil {
		t.Fatal("2d should fail")
	}
	if _, _, err := evaluate("101d6", 100, 1000, roll); err == nil {
		t.Fatal("over max dice should fail")
	}
}

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func TestDiceCommand(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	em := &emitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a", Chat: event.Chat{ID: "g"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/r 1d6"}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) != 1 || !strings.Contains(em.texts[0], "1d6 =") {
		t.Fatalf("texts = %+v", em.texts)
	}
}
