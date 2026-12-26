package hello_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/examples/plugins/hello"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.effects = append(e.effects, eff)
	return nil
}

func (e *captureEmitter) texts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.effects))
	for _, eff := range e.effects {
		var b strings.Builder
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
		out = append(out, b.String())
	}
	return out
}

func TestHelloPlugin(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	eng := engine.New()
	em := &captureEmitter{}
	reg := plugin.NewRegistry()
	if err := reg.Register(hello.New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		Emitter:  em,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	if _, ok := host.Get("hello"); !ok {
		t.Fatal("hello plugin instance missing")
	}

	events := []struct {
		kind event.Kind
		text string
		want string
	}{
		{kind: event.KindGroupMessage, text: "/hello Remilia", want: "hello, Remilia"},
		{kind: event.KindPrivateMessage, text: "/hello", want: "hello, world"},
	}
	for i, tc := range events {
		ev := event.Event{
			ID:       "e" + strconv.Itoa(i),
			DedupKey: "d" + strconv.Itoa(i),
			Kind:     tc.kind,
			Seq:      uint64(i + 1),
			Tenant:   "t",
			Platform: "p",
			Account:  "a",
			Chat:     event.Chat{ID: "chat"},
			Segments: []event.Segment{{Type: event.SegmentText, Text: tc.text}},
		}
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process %s: %v", tc.text, err)
		}
	}
	got := em.texts()
	if len(got) != len(events) {
		t.Fatalf("effects = %v, want %d", got, len(events))
	}
	for i, tc := range events {
		if got[i] != tc.want {
			t.Fatalf("effect[%d] = %q, want %q", i, got[i], tc.want)
		}
	}

	if _, err := hello.New().Setup(&plugin.Context{}); err == nil || !strings.Contains(err.Error(), "engine is required") {
		t.Fatalf("Setup without engine err = %v, want engine is required", err)
	}
}
