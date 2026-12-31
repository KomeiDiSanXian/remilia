package conformance

// #908 回归：Milky/OneBot 未支持消息段必须返回 typed transport.ErrNotSupported，
// 且 Encode 失败时不产生部分 payload；已支持段组合保持可编码。

import (
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestMilkyAndOneBotUnsupportedSegmentsAreTypedAndAtomic908(t *testing.T) {
	adapters := []Adapter{
		milkyAdapter(),
		oneBotAdapter(),
		oneBotForwardAdapter(),
		oneBotHTTPPostAdapter(),
	}
	fileSeg := event.Segment{Type: event.SegmentFile, Name: "a.txt", URL: "https://example.com/a.txt"}
	textSeg := event.Segment{Type: event.SegmentText, Text: "caption"}
	unsupported := event.Segment{Type: event.SegmentForward}
	cases := []struct {
		name     string
		segments []event.Segment
	}{
		{"unsupported-only", []event.Segment{unsupported}},
		{"text-unsupported", []event.Segment{textSeg, unsupported}},
		{"text-unsupported-file", []event.Segment{textSeg, unsupported, fileSeg}},
		{"file-unsupported", []event.Segment{fileSeg, unsupported}},
	}
	for _, spec := range adapters {
		t.Run(spec.Name+"/"+spec.Mode, func(t *testing.T) {
			h := mustNew(t, spec)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cmd, err := h.Encode(effect.Effect{
						Action:  effect.ActionSend,
						Chat:    event.Chat{ID: "conformance-chat", IsGroup: true},
						Message: effect.Message{Segments: tc.segments},
					})
					if !errors.Is(err, transport.ErrNotSupported) {
						t.Fatalf("Encode err = %v, want errors.Is(ErrNotSupported)", err)
					}
					if len(cmd.Payload) != 0 || cmd.ChatID != "" || len(cmd.Headers) != 0 {
						t.Fatalf("failed Encode returned partial command: %+v", cmd)
					}
				})
			}
			cmd, err := h.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    event.Chat{ID: "conformance-chat", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{textSeg, fileSeg}},
			})
			if err != nil || len(cmd.Payload) == 0 {
				t.Fatalf("supported text+file Encode = %+v err=%v, want success", cmd, err)
			}
		})
	}
}
