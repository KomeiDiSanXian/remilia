//go:build v1parity

package fsm

import (
	"testing"
	"time"

	corectx "github.com/KomeiDiSanXian/remilia/core/context"
	"github.com/KomeiDiSanXian/remilia/platform"
)

type parityEvent struct {
	content string
}

func (e *parityEvent) Platform() string          { return "test" }
func (e *parityEvent) Kind() platform.EventKind  { return platform.EventKindPrivateMessage }
func (e *parityEvent) RawType() string           { return "private" }
func (e *parityEvent) ID() string                { return "ev" }
func (e *parityEvent) Chat() platform.ChatInfo   { return platform.ChatInfo{ID: "chat-1"} }
func (e *parityEvent) Sender() platform.UserInfo { return platform.UserInfo{ID: "user-1"} }
func (e *parityEvent) Timestamp() time.Time      { return time.Time{} }
func (e *parityEvent) RawPayload() any           { return nil }
func (e *parityEvent) Segments() []platform.Segment {
	return []platform.Segment{{Type: platform.SegmentText, Text: e.content}}
}

func parityCtx(content string) *corectx.Context {
	return corectx.NewContextFromEvent(&parityEvent{content: content}, &platform.NoopSender{})
}

func BenchmarkParityFSM(b *testing.B) {
	eng := NewEngine(nil)
	if err := eng.Register(&FSM{
		Name:    "form",
		Initial: "start",
		Events: []Event{{
			Name: "go", From: "start", To: "next",
			Match: func(*corectx.Context) bool { return true },
		}},
	}); err != nil {
		b.Fatal(err)
	}
	c := parityCtx("/form")
	if err := eng.StartSession(c, "form", "sess-1"); err != nil {
		b.Fatal(err)
	}
	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if eng.GetSession("sess-1") == nil {
				b.Fatal("missing session")
			}
		}
	})
	b.Run("Save", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !eng.UpdateSessionData("sess-1", func(m map[string]any) { m["n"] = i }) {
				b.Fatal("update failed")
			}
		}
	})
	b.Run("Begin", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			sid := "sess-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
			eng.EndSession(sid)
			if err := eng.StartSession(c, "form", sid); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Transition", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			eng.EndSession("sess-1")
			if err := eng.StartSession(c, "form", "sess-1"); err != nil {
				b.Fatal(err)
			}
			if _, ok, err := eng.TryTransition(c, "sess-1"); err != nil || !ok {
				b.Fatalf("transition %v %v", ok, err)
			}
		}
	})
}
