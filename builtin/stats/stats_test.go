package stats

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func ev(chat, user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
	}
}

func newHost(t *testing.T, st *filestore.Store) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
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

func TestStatsCountFlushAndReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if err := eng.Process(ctx, ev("g2", "u2")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	inst, _ := h.Get("stats")
	p := inst.(*Plugin)
	if p.Total() != 4 {
		t.Fatalf("total = %d", p.Total())
	}
	snap := p.Snapshot()
	if snap.Chats["g1"] != 3 || snap.Users["g1"]["u1"] != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if err := p.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reg := plugin.NewRegistry()
	_ = reg.Register(New)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h2, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: st2})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(ctx); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(ctx)
	inst2, _ := h2.Get("stats")
	if got := inst2.(*Plugin).Total(); got != 4 {
		t.Fatalf("reloaded total = %d", got)
	}
}
