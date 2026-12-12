package fsm

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestManagerEndDeletesSession(t *testing.T) {
	m := New(state.NewMemory())
	if err := m.Register(Definition{
		Name: "x", TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	c := engine.NewContext(context.Background(), ev("/start"), nil)
	s, err := m.Begin(context.Background(), c, "x")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := m.Get(context.Background(), c, "x"); err != nil {
		t.Fatalf("Get before end: %v", err)
	}
	if err := m.End(context.Background(), s); err != nil {
		t.Fatalf("End: %v", err)
	}
	if _, err := m.Get(context.Background(), c, "x"); err == nil {
		t.Fatal("session still present after End")
	}
}

func TestSessionKeyStable(t *testing.T) {
	e := event.Event{Chat: event.Chat{ID: "g"}, Sender: event.User{ID: "u"}}
	k1, _ := sessionKey(Definition{Name: "m", Scope: ScopeUser}, e)
	k2, _ := sessionKey(Definition{Name: "m", Scope: ScopeUser}, e)
	if k1 != k2 || k1 != "m/g/u" {
		t.Fatalf("key = %q %q", k1, k2)
	}
}
