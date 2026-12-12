package engine

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// TestContextStreamEmitsSnapshots 对应 #184：handler 可以通过 Context.Stream
// 产出流式分片；同一 (stream, seq) 的 DedupKey 必须稳定，供 outbox 去重。
func TestContextStreamEmitsSnapshots(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("streamer").
		Handle(func(c *Context) error {
			if err := c.Stream("answer", 0, false, "Hel"); err != nil {
				return err
			}
			// 重复产出同一 (stream, seq) 必须得到同一个 DedupKey。
			if err := c.Stream("answer", 0, false, "Hel"); err != nil {
				return err
			}
			return c.Stream("answer", 1, true, "Hello")
		})
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "hi")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 3 {
		t.Fatalf("effects = %d, want 3", len(effects))
	}
	if effects[0].DedupKey != effects[1].DedupKey {
		t.Fatalf("duplicate chunk keys differ: %q != %q", effects[0].DedupKey, effects[1].DedupKey)
	}
	if effects[0].DedupKey == effects[2].DedupKey {
		t.Fatal("different seq must produce different dedup keys")
	}
	if want := effect.MakeStreamDedupKey("dedup-1", "streamer", "answer", 1); effects[2].DedupKey != want {
		t.Fatalf("dedup key = %q, want %q", effects[2].DedupKey, want)
	}
	last := effects[2]
	if last.Action != effect.ActionSend || last.Message.Stream == nil {
		t.Fatalf("stream effect = %+v", last)
	}
	if *last.Message.Stream != (effect.StreamSpec{ID: "answer", Seq: 1, Final: true}) {
		t.Fatalf("stream spec = %+v", *last.Message.Stream)
	}
	if len(last.Message.Segments) != 1 || last.Message.Segments[0].Text != "Hello" {
		t.Fatalf("stream body = %+v", last.Message.Segments)
	}
	if last.ReplyTo != "dedup-1" || last.ShardKey == "" {
		t.Fatalf("stream effect identity = %+v", last)
	}
}

func TestContextStreamValidation(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	var errs []error
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("streamer").
		Handle(func(c *Context) error {
			errs = append(errs, c.Stream("", 0, false, "x"))
			errs = append(errs, c.Stream("answer", -1, false, "x"))
			return nil
		})
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "hi")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(errs) != 2 || errs[0] == nil || errs[1] == nil {
		t.Fatalf("validation errors = %v", errs)
	}
	if got := len(em.snapshot()); got != 0 {
		t.Fatalf("effects = %d, want 0", got)
	}
}

// TestContextStreamToUsesTargetChat 确保 StreamTo 可以跨会话广播流式分片。
func TestContextStreamToUsesTargetChat(t *testing.T) {
	e := New()
	em := &captureEmitter{}
	e.On(event.KindGroupMessage, func(*Context) bool { return true }).
		ID("streamer").
		Handle(func(c *Context) error {
			return c.StreamTo(event.Chat{ID: "other"}, "answer", 0, true, "hi")
		})
	if err := e.Process(WithEmitter(context.Background(), em), testEvent(event.KindGroupMessage, "hi")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	effects := em.snapshot()
	if len(effects) != 1 || effects[0].Chat.ID != "other" {
		t.Fatalf("effects = %+v", effects)
	}
	if want := effect.MakeStreamDedupKey("dedup-1", "streamer", "answer", 0); effects[0].DedupKey != want {
		t.Fatalf("dedup key = %q, want %q", effects[0].DedupKey, want)
	}
}
