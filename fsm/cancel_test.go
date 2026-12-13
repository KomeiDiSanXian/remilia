package fsm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestManagerCancelUserSession(t *testing.T) {
	m, _, _ := setup(t, state.NewMemory())
	ctx := context.Background()
	c := engine.NewContext(ctx, ev("/start"), nil)
	if _, err := m.Begin(ctx, c, "echo"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := m.Get(ctx, c, "echo"); err != nil {
		t.Fatalf("Get before cancel: %v", err)
	}

	canceled, err := m.Cancel(ctx, "echo", "g1", "u1")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !canceled {
		t.Fatal("Cancel = false, want true")
	}
	if _, err := m.Get(ctx, c, "echo"); err == nil {
		t.Fatal("session still active after Cancel")
	}
	if canceled, err := m.Cancel(ctx, "echo", "g1", "u1"); err != nil || canceled {
		t.Fatalf("second Cancel = %t, %v", canceled, err)
	}
}

func TestManagerCancelChatScopeSession(t *testing.T) {
	m, _, _ := setup(t, state.NewMemory())
	if err := m.Register(Definition{
		Name: "chat", Scope: ScopeChat, TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx := context.Background()
	c := engine.NewContext(ctx, ev("/start"), nil)
	session, err := m.Begin(ctx, c, "chat")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if session.Scope != ScopeChat {
		t.Fatalf("scope = %q", session.Scope)
	}
	// chat-scope 会话忽略 userID，空 user 也能取消。
	canceled, err := m.Cancel(ctx, "chat", "g1", "")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !canceled {
		t.Fatal("chat session not canceled")
	}
}

func TestManagerCancelEndedSession(t *testing.T) {
	m, _, _ := setup(t, state.NewMemory())
	ctx := context.Background()
	c := engine.NewContext(ctx, ev("/start"), nil)
	session, err := m.Begin(ctx, c, "echo")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := m.End(ctx, session); err != nil {
		t.Fatalf("End: %v", err)
	}
	if canceled, err := m.Cancel(ctx, "echo", "g1", "u1"); err != nil || canceled {
		t.Fatalf("Cancel ended session = %t, %v", canceled, err)
	}
}

func TestManagerCancelValidation(t *testing.T) {
	m, _, _ := setup(t, state.NewMemory())
	ctx := context.Background()
	if _, err := m.Cancel(ctx, "missing", "g1", "u1"); !errors.Is(err, ErrUnknownMachine) {
		t.Fatalf("unknown machine error = %v", err)
	}
	if _, err := m.Cancel(ctx, "echo", "", "u1"); !errors.Is(err, ErrInvalidSessionRef) {
		t.Fatalf("empty chat error = %v", err)
	}
	if _, err := m.Cancel(ctx, "echo", "g1", ""); !errors.Is(err, ErrInvalidSessionRef) {
		t.Fatalf("missing user error = %v", err)
	}
}
