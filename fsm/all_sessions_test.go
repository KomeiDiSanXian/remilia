package fsm

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestManagerAllSessionsListsActiveSessionsSortedAndSkipsExpired(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	m := New(store).SetClock(func() time.Time { return now })
	for _, name := range []string{"alpha", "beta"} {
		if err := m.Register(Definition{
			Name: name, Initial: "start", TTL: time.Minute,
			Handler: func(*engine.Context, *Session) error { return nil },
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	ctx := context.Background()
	beginAlpha := func(chat, user string) {
		e := ev("x")
		e.Chat.ID = chat
		e.Sender.ID = user
		c := engine.NewContext(ctx, e, nil)
		if _, err := m.Begin(ctx, c, "alpha"); err != nil {
			t.Fatalf("Begin alpha: %v", err)
		}
	}
	beginAlpha("chat-b", "user-1")
	beginAlpha("chat-a", "user-2")
	if err := m.Register(Definition{
		Name: "chats", Initial: "start", Scope: ScopeChat, TTL: time.Minute,
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register chats: %v", err)
	}
	e := ev("x")
	e.Chat.ID = "chat-c"
	if _, err := m.Begin(ctx, engine.NewContext(ctx, e, nil), "chats"); err != nil {
		t.Fatalf("Begin chats: %v", err)
	}

	sessions, err := m.AllSessions(ctx)
	if err != nil {
		t.Fatalf("AllSessions: %v", err)
	}
	if len(sessions) != 3 {
		t.Fatalf("sessions = %+v, want 3", sessions)
	}
	// 排序：machine -> chat -> user。
	wantOrder := [][3]string{
		{"alpha", "chat-a", "user-2"},
		{"alpha", "chat-b", "user-1"},
		{"chats", "chat-c", "u1"},
	}
	for i, want := range wantOrder {
		got := sessions[i]
		if got.Machine != want[0] || got.ChatID != want[1] || got.UserID != want[2] {
			t.Fatalf("session[%d] = %+v, want %v", i, got, want)
		}
	}
	// 返回副本：修改不改变 store 中的会话。
	sessions[0].State = "mutated"
	again, err := m.AllSessions(ctx)
	if err != nil || len(again) != 3 || again[0].State == "mutated" {
		t.Fatalf("AllSessions returned shared state: %+v err=%v", again, err)
	}
	// 过期会话不返回。
	if err := store.Put(ctx, namespace, "alpha/chat-b/user-1", []byte(`{"machine":"alpha","scope":"user","chat_id":"chat-b","user_id":"user-1","state":"old","updated_at":"2020-01-01T00:00:00Z"}`)); err != nil {
		t.Fatalf("Put expired: %v", err)
	}
	now = now.Add(2 * time.Minute)
	sessions, err = m.AllSessions(ctx)
	if err != nil {
		t.Fatalf("AllSessions after expiry: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expired sessions still returned: %+v", sessions)
	}
	// 取消的上下文返回错误。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.AllSessions(canceled); err == nil {
		t.Fatal("canceled context should return error")
	}
}
