package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type capturedInteraction struct {
	event   event.Event
	spec    InteractionSpec
	handler InteractionHandler
}

type fakeInteractionService struct {
	mu       sync.Mutex
	captured []capturedInteraction
}

func (f *fakeInteractionService) RegisterInteraction(_ context.Context, ev event.Event, spec InteractionSpec, h InteractionHandler) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captured = append(f.captured, capturedInteraction{event: ev, spec: spec, handler: h})
	return "token-" + spec.Payload, nil
}

func (f *fakeInteractionService) DispatchInteraction(*Context) (bool, error) { return false, nil }

func (f *fakeInteractionService) last() capturedInteraction {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.captured[len(f.captured)-1]
}

func TestContextOnInteractionRegistersSpec(t *testing.T) {
	eng := New()
	svc := &fakeInteractionService{}
	eng.SetInteractionService(svc)
	var plainToken, choiceToken string
	eng.OnCommand(event.KindGroupMessage, "ask").ID("test/ask").Handle(func(c *Context) error {
		var err error
		plainToken, err = c.OnInteraction(func(*Context, string) error { return nil }, time.Minute)
		if err != nil {
			return err
		}
		choiceToken, err = c.OnInteractionChoice("b", func(*Context, string) error { return nil }, 0)
		return err
	})
	ev := testEvent(event.KindGroupMessage, "ask")
	ev.Sender.ID = "u1"
	if err := eng.Process(context.Background(), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if plainToken != "token-" || choiceToken != "token-b" {
		t.Fatalf("tokens = %q/%q", plainToken, choiceToken)
	}
	choice := svc.last()
	if choice.spec.Payload != "b" || !choice.spec.SingleUse {
		t.Fatalf("spec = %+v", choice.spec)
	}
	if choice.spec.Chat != "chat-1" || choice.spec.User != "u1" || choice.spec.Handler != "test/ask" {
		t.Fatalf("binding = %+v", choice.spec)
	}
	if choice.spec.TTL != DefaultInteractionTTL {
		t.Fatalf("default ttl = %v, want %v", choice.spec.TTL, DefaultInteractionTTL)
	}
	if choice.event.Kind != event.KindGroupMessage || choice.handler == nil {
		t.Fatalf("captured = %+v", choice)
	}
}

func TestContextOnInteractionRequiresService(t *testing.T) {
	eng := New()
	eng.OnCommand(event.KindGroupMessage, "ask").ID("test/ask").Handle(func(c *Context) error {
		if _, err := c.OnInteraction(func(*Context, string) error { return nil }, 0); !errors.Is(err, ErrInteractionServiceMissing) {
			t.Fatalf("OnInteraction err = %v", err)
		}
		if c.InteractionService() != nil {
			t.Fatal("InteractionService() should be nil")
		}
		return nil
	})
	if err := eng.Process(context.Background(), testEvent(event.KindGroupMessage, "ask")); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

// TestInteractionServiceSurvivesCOW 验证 Use/SetAuthorizer 等 COW 更新不会丢失
// 已注入的交互服务。
func TestInteractionServiceSurvivesCOW(t *testing.T) {
	eng := New()
	svc := &fakeInteractionService{}
	eng.SetInteractionService(svc)
	eng.Use(func(next Handler) Handler { return next })
	eng.SetAuthorizer(nil)
	eng.OnCommand(event.KindGroupMessage, "ask").ID("test/ask").Handle(func(c *Context) error {
		if _, err := c.OnInteraction(func(*Context, string) error { return nil }, 0); err != nil {
			return err
		}
		return nil
	})
	if err := eng.Process(context.Background(), testEvent(event.KindGroupMessage, "ask")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := eng.InteractionService(); got != svc {
		t.Fatalf("InteractionService = %v, want injected service", got)
	}
	if len(svc.captured) != 1 {
		t.Fatalf("captured = %d", len(svc.captured))
	}
}
