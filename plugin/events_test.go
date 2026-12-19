package plugin

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type receiverInstance struct {
	mu     sync.Mutex
	order  *[]string
	name   string
	events []event.Event
	err    error
}

func (r *receiverInstance) HandlePluginEvent(_ context.Context, ev event.Event, emitter effect.Emitter) error {
	if emitter == nil {
		return errors.New("nil emitter")
	}
	r.mu.Lock()
	r.events = append(r.events, ev)
	if r.order != nil {
		*r.order = append(*r.order, r.name)
	}
	r.mu.Unlock()
	return r.err
}

type plainInstance struct{}

type testNoopEmitter struct{}

func (testNoopEmitter) Emit(context.Context, effect.Effect) error { return nil }

func TestHostDispatchEventSortedAndIsolated(t *testing.T) {
	registry := NewRegistry()
	order := make([]string, 0, 2)
	var mu sync.Mutex
	newReceiver := func(name string, err error) Factory {
		return func() *Descriptor {
			return &Descriptor{
				Manifest: Manifest{
					APIVersion: "v2", Name: name, Version: "1.0.0",
					Scope: ScopeNode, Source: SourceBuiltin, Isolation: IsolationInProc,
				},
				Setup: func(*Context) (any, error) {
					return &receiverInstance{name: name, order: &order, err: err}, nil
				},
			}
		}
	}
	if err := registry.Register(newReceiver("b", nil)); err != nil {
		t.Fatalf("register b: %v", err)
	}
	if err := registry.Register(newReceiver("a", nil)); err != nil {
		t.Fatalf("register a: %v", err)
	}
	if err := registry.Register(func() *Descriptor {
		return &Descriptor{
			Manifest: Manifest{
				APIVersion: "v2", Name: "plain", Version: "1.0.0",
				Scope: ScopeNode, Source: SourceBuiltin, Isolation: IsolationInProc,
			},
			Setup: func(*Context) (any, error) { return &plainInstance{}, nil },
		}
	}); err != nil {
		t.Fatalf("register plain: %v", err)
	}
	host, err := NewHost(HostConfig{Scope: ScopeNode, Registry: registry})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })

	em := testNoopEmitter{}
	if err := host.DispatchEvent(context.Background(), event.Event{ID: "e1", Kind: event.KindGroupMessage}, em); err != nil {
		t.Fatalf("DispatchEvent: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("dispatch order = %v, want [a b]", got)
	}

	if err := host.DispatchEvent(context.Background(), event.Event{ID: "e2"}, nil); err == nil {
		t.Fatal("DispatchEvent accepted nil emitter")
	}
	if err := host.DisablePlugin(context.Background(), "a"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	mu.Lock()
	order = order[:0]
	mu.Unlock()
	if err := host.DispatchEvent(context.Background(), event.Event{ID: "e3"}, em); err != nil {
		t.Fatalf("DispatchEvent after disable: %v", err)
	}
	mu.Lock()
	got = append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("dispatch after disable = %v, want [b]", got)
	}
}
