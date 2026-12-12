package transport_test

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type streamReporter struct{ caps transport.Capabilities }

func (r streamReporter) Capabilities() transport.Capabilities { return r.caps }

// TestStreamFallback 锁定 #184 的跨平台降级策略：不支持流式的适配器只发送
// Final 分片，并把它作为普通消息；不支持流式的适配器由能力声明决定。
func TestStreamFallback(t *testing.T) {
	chunk := func(seq int, final bool) effect.Effect {
		return effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c"},
			Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "A"}},
				Stream:   &effect.StreamSpec{ID: "s", Seq: seq, Final: final},
			},
		}
	}

	capable := transport.Capabilities{Stream: true}
	for _, final := range []bool{false, true} {
		in := chunk(0, final)
		out, ok := transport.StreamFallback(capable, in)
		if !ok || out.Message.Stream == nil {
			t.Fatalf("stream-capable adapter must pass chunks through (final=%v)", final)
		}
	}

	plain := transport.Capabilities{}
	if _, ok := transport.StreamFallback(plain, chunk(0, false)); ok {
		t.Fatal("non-final chunk must be dropped without stream capability")
	}
	if _, ok := transport.StreamFallback(plain, chunk(1, false)); ok {
		t.Fatal("non-final chunk must be dropped without stream capability")
	}

	out, ok := transport.StreamFallback(plain, chunk(2, true))
	if !ok {
		t.Fatal("final chunk must be sent without stream capability")
	}
	if out.Message.Stream != nil {
		t.Fatal("final fallback must clear the stream marker")
	}
	if len(out.Message.Segments) != 1 || out.Message.Segments[0].Text != "A" {
		t.Fatalf("final fallback body = %+v", out.Message.Segments)
	}

	ordinary := effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "c"}}
	if out, ok := transport.StreamFallback(plain, ordinary); !ok || out.Message.Stream != nil {
		t.Fatal("ordinary effects must pass through unchanged")
	}
}

func TestCapabilitiesOf(t *testing.T) {
	if caps := transport.CapabilitiesOf(streamReporter{caps: transport.Capabilities{Stream: true}}); !caps.Stream {
		t.Fatal("CapabilitiesOf should read CapabilityReporter")
	}
	if caps := transport.CapabilitiesOf(struct{}{}); caps.Stream {
		t.Fatal("unknown adapters must report zero capabilities")
	}
}
