package interaction

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// TestNewRouterUsesNowForInternalRegistry 验证注入时钟同时约束内部 Registry，
// 避免真实时间晚于模拟 Expires 时注册被误判过期（#624）。
func TestNewRouterUsesNowForInternalRegistry(t *testing.T) {
	base := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	now := base
	r := NewRouter(Options{
		Store: state.NewMemory(),
		Now:   func() time.Time { return now },
	})
	var called int
	token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: true,
	}, func(*engine.Context, string) error {
		called++
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction with injected past clock: %v", err)
	}
	rec, err := r.Registry().Get(context.Background(), token)
	if err != nil {
		t.Fatalf("Registry.Get: %v", err)
	}
	if want := base.Add(time.Minute); !rec.Expires.Equal(want) {
		t.Fatalf("record expires = %v, want %v", rec.Expires, want)
	}
	now = base.Add(2 * time.Minute)
	if _, err := r.Registry().Get(context.Background(), token); !errors.Is(err, ErrExpired) {
		t.Fatalf("Registry.Get after simulated expiry = %v, want ErrExpired", err)
	}
	res, err := r.Route(engine.NewContext(context.Background(), clickEvent(token, "c1", "u1", "d-clock", "i-clock"), nil))
	if err != nil || res.Handled || res.Outcome != OutcomeExpired {
		t.Fatalf("Route after simulated expiry = %+v, %v; want OutcomeExpired", res, err)
	}
	if called != 0 {
		t.Fatalf("handler called after expiry = %d, want 0", called)
	}
}

// TestNewRouterPreservesInjectedRegistryClock 验证未提供 Options.Now 时不会
// 覆盖显式传入 Registry 的时钟。
func TestNewRouterPreservesInjectedRegistryClock(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)
	registry := NewRegistry(state.NewMemory())
	registry.SetClock(func() time.Time { return now })
	_ = NewRouter(Options{Registry: registry})
	rec, err := registry.Register(context.Background(), Record{Expires: now.Add(time.Minute)})
	if err != nil {
		t.Fatalf("Registry.Register: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := registry.Get(context.Background(), rec.Token); !errors.Is(err, ErrExpired) {
		t.Fatalf("Registry.Get after injected clock expiry = %v, want ErrExpired", err)
	}
}
