package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestWrapHandlerInvokesConfiguredEventDispatch(t *testing.T) {
	dispatchErr := errors.New("external dispatch failed")
	var gotEvent event.Event
	var gotEmitter effect.Emitter
	var calls int
	r := &Runtime{cfg: Config{
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		EventDispatch: func(_ context.Context, ev event.Event, emitter effect.Emitter) error {
			calls++
			gotEvent = ev
			gotEmitter = emitter
			return dispatchErr
		},
	}}
	err := r.wrapHandler().Process(context.Background(), event.Event{ID: "e1", Kind: event.KindGroupMessage})
	if !errors.Is(err, dispatchErr) {
		t.Fatalf("Process error = %v, want dispatch error", err)
	}
	if calls != 1 || gotEvent.ID != "e1" || gotEmitter == nil {
		t.Fatalf("dispatch calls=%d event=%+v emitter=%v", calls, gotEvent, gotEmitter)
	}

	r.cfg.EventDispatch = func(context.Context, event.Event, effect.Emitter) error {
		calls++
		return nil
	}
	if err := r.wrapHandler().Process(context.Background(), event.Event{ID: "e2"}); err != nil {
		t.Fatalf("Process success path: %v", err)
	}
	if calls != 2 {
		t.Fatalf("dispatch calls = %d, want 2", calls)
	}
}
