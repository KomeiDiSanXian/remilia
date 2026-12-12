package subscription

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *emitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.effects)
}

func TestSubscriptionChange(t *testing.T) {
	body := "v1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	em := &emitter{}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Emitter: em,
		Config: map[string]map[string]any{"subscription": {"feeds": []any{
			map[string]any{"name": "news", "url": srv.URL, "chat_id": "g1", "group": true, "initial": false},
		}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	inst, _ := h.Get("subscription")
	p := inst.(*Plugin)
	feed, _ := p.feed("news")
	ctx := context.Background()
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	if em.count() != 0 {
		t.Fatalf("initial effects = %d", em.count())
	}
	body = "v2"
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("second check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("effects = %d", em.count())
	}
	em.mu.Lock()
	text := em.effects[0].Message.Segments[0].Text
	em.mu.Unlock()
	if !strings.Contains(text, "v2") || !strings.Contains(text, "news") {
		t.Fatalf("text = %q", text)
	}
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("third check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("duplicate effects = %d", em.count())
	}
}

func TestParseFeeds(t *testing.T) {
	feeds := parseFeeds([]any{map[string]any{
		"name": "n", "url": "u", "chat_id": "c", "interval": "1m", "initial": true,
	}})
	if len(feeds) != 1 || feeds[0].Name != "n" || feeds[0].Interval.String() != "1m0s" || !feeds[0].Initial {
		t.Fatalf("feeds = %+v", feeds)
	}
}
