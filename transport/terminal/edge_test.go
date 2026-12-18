package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newEdgeAdapter(t *testing.T, input string) (*Adapter, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
		Input:   strings.NewReader(input),
		Output:  &out,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, &out
}

func TestTerminalConnectAndCloseEdgeCases(t *testing.T) {
	t.Run("CloseBeforeConnectIsIdempotent", func(t *testing.T) {
		a, _ := newEdgeAdapter(t, "")
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close before Connect: %v", err)
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := a.Connect(context.Background()); err == nil {
			t.Fatal("Connect after Close should fail")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := a.Recv(ctx); err == nil {
			t.Fatal("Recv after Close should fail")
		}
	})

	t.Run("DoubleConnectRejected", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		a, err := New(Config{
			Account: identity.AccountRef{Tenant: "t", Platform: "terminal", Account: "local"},
			Input:   pr,
			Output:  &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if err := a.Connect(context.Background()); err == nil {
			t.Fatal("second Connect should fail")
		}
		_ = a.Close(context.Background())
	})

	t.Run("RecvAfterCloseReturnsError", func(t *testing.T) {
		a, _ := newEdgeAdapter(t, "hello\n")
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := a.Recv(ctx); err == nil {
			t.Fatal("Recv after Close should fail instead of blocking")
		}
	})

	t.Run("EOFEndsReadLoop", func(t *testing.T) {
		a, _ := newEdgeAdapter(t, "")
		if err := a.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		select {
		case <-a.readDone:
		case <-time.After(2 * time.Second):
			t.Fatal("readLoop did not exit on EOF")
		}
		if err := a.Close(context.Background()); err != nil {
			t.Fatalf("Close after EOF: %v", err)
		}
	})
}

func TestTerminalInputAndSendErrors(t *testing.T) {
	t.Run("BlankLinesSkippedAndNonJSONFallsBackToText", func(t *testing.T) {
		a, _ := newEdgeAdapter(t, "\n   \nraw text\n")
		ctx := context.Background()
		if err := a.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		t.Cleanup(func() { _ = a.Close(context.Background()) })

		d, err := a.Recv(ctx)
		if err != nil || len(d) != 1 {
			t.Fatalf("Recv = %d %v, want 1 delivery", len(d), err)
		}
		ev, err := a.Decode(d[0])
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if len(ev.Segments) != 1 || ev.Segments[0].Text != "raw text" {
			t.Fatalf("event segments = %+v", ev.Segments)
		}

		// Decode 直接接收非 JSON payload 时按纯文本处理；空白输入必须拒绝。
		ev, err = a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("plain payload")}})
		if err != nil || len(ev.Segments) != 1 || ev.Segments[0].Text != "plain payload" {
			t.Fatalf("Decode non-JSON = %+v %v", ev, err)
		}
		if _, err := a.Decode(transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: []byte(`{"text":"   "}`)}}); err == nil {
			t.Fatal("blank payload should fail Decode")
		}
	})

	t.Run("SendInvalidJSONAndEmptyEncode", func(t *testing.T) {
		a, _ := newEdgeAdapter(t, "")
		if _, err := a.Send(context.Background(), transport.RawCommand{Payload: []byte("{")}); err == nil {
			t.Fatal("Send invalid JSON should fail")
		}
		if _, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "terminal"}}); err == nil {
			t.Fatal("Encode empty send should fail")
		}
		if _, err := a.Encode(effect.Effect{Action: effect.ActionEdit, Chat: event.Chat{ID: "terminal"}}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("Encode unsupported action err = %v, want ErrNotSupported", err)
		}
	})
}
