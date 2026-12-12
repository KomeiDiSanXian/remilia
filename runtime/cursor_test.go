package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

func TestRuntimeCommitsSourceCursorAfterAppend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	rt, _ := testRuntime(t, account, src, HandlerFunc(func(context.Context, event.Event) error { return nil }))
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(context.Background())

	cursor := transport.Cursor("tg:42")
	if !src.Push(transport.Delivery{Receipt: "r1", Cursor: &cursor, Raw: transport.RawEvent{Payload: []byte("chat")}}) {
		t.Fatal("push failed")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cursors := src.Cursors()
		if len(cursors) == 1 && cursors[0] == cursor {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("cursors = %+v", src.Cursors())
}
