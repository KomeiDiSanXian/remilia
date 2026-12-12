package fsm

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func benchFSM(b *testing.B) (*Manager, *engine.Context) {
	b.Helper()
	m := New(state.NewMemory())
	if err := m.Register(Definition{
		Name:    "form",
		Initial: "start",
		Handler: func(*engine.Context, *Session) error { return nil },
	}); err != nil {
		b.Fatal(err)
	}
	ev := event.Event{
		Kind: event.KindGroupMessage,
		Chat: event.Chat{ID: "chat-1"},
		Sender: event.User{
			ID: "user-1",
		},
	}
	c := engine.NewContext(context.Background(), ev, nil)
	if _, err := m.Begin(context.Background(), c, "form"); err != nil {
		b.Fatal(err)
	}
	return m, c
}

func BenchmarkParityFSM(b *testing.B) {
	ctx := context.Background()
	m, c := benchFSM(b)
	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := m.Get(ctx, c, "form"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("GetCacheMiss", func(b *testing.B) {
		s, err := m.Get(ctx, c, "form")
		if err != nil {
			b.Fatal(err)
		}
		k := key(s)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			// 单 goroutine 基准：手动清缓存条目，模拟接管/重启后的首次读取。
			m.cacheDelete(k)
			if _, err := m.Get(ctx, c, "form"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Save", func(b *testing.B) {
		s, err := m.Get(ctx, c, "form")
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s.Set("n", i)
			if err := m.Save(ctx, s); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Begin", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := m.Begin(ctx, c, "form"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
