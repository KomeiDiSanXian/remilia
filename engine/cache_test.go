package engine

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func TestMiddlewareAddedAfterFirstProcessInvalidatesChain(t *testing.T) {
	e := New()
	var hits []string
	e.OnCommand(event.KindGroupMessage, "ping").ID("ping").Handle(func(*Context) error {
		hits = append(hits, "handler")
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process before: %v", err)
	}
	e.Use(func(next Handler) Handler {
		return func(c *Context) error {
			hits = append(hits, "mw")
			return next(c)
		}
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process after: %v", err)
	}
	if len(hits) != 3 || hits[0] != "handler" || hits[1] != "mw" || hits[2] != "handler" {
		t.Fatalf("hits = %v, want handler,mw,handler", hits)
	}
}

func TestRegisterAfterFirstProcessInvalidatesCandidates(t *testing.T) {
	e := New()
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/new")); err != nil {
		t.Fatalf("Process before register: %v", err)
	}
	called := false
	e.OnCommand(event.KindGroupMessage, "new").ID("new").Handle(func(*Context) error {
		called = true
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/new")); err != nil {
		t.Fatalf("Process after register: %v", err)
	}
	if !called {
		t.Fatal("new command not routed after registration")
	}
}

func TestRemoveGroupAfterFirstProcessInvalidatesCandidates(t *testing.T) {
	e := New()
	called := false
	e.OnCommand(event.KindGroupMessage, "ping").Group("g").Handle(func(*Context) error {
		called = true
		return nil
	})
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process before remove: %v", err)
	}
	if !called {
		t.Fatal("command not routed before remove")
	}
	if removed := e.RemoveGroup("g"); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	called = false
	if err := e.Process(context.Background(), testEvent(event.KindGroupMessage, "/ping")); err != nil {
		t.Fatalf("Process after remove: %v", err)
	}
	if called {
		t.Fatal("removed command still routed")
	}
}
