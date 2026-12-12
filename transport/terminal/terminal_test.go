package terminal

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func TestTerminalRoundTrip(t *testing.T) {
	var out bytes.Buffer
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   strings.NewReader("hello\n/ping\n"),
		Output:  &out,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer a.Close(context.Background())

	for i := 0; i < 2; i++ {
		items, err := a.Recv(ctx)
		if err != nil || len(items) != 1 {
			t.Fatalf("Recv %d = %d %v", i, len(items), err)
		}
		ev, err := a.Decode(items[0])
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if ev.Chat.ID != "terminal" || ev.Segments[0].Text == "" {
			t.Fatalf("event = %+v", ev)
		}
	}

	raw, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "terminal"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := a.Send(ctx, raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if strings.TrimSpace(out.String()) != "pong" {
		t.Fatalf("output = %q", out.String())
	}
}
