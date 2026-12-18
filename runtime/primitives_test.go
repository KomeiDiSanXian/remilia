package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type receivedAtCodec struct{}

func (receivedAtCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:         string(d.Receipt),
		DedupKey:   string(d.Receipt),
		Kind:       event.KindGroupMessage,
		Chat:       event.Chat{ID: "chat"},
		Seq:        d.Seq,
		ReceivedAt: d.ReceivedAt,
	}, nil
}

func (receivedAtCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

func TestRuntimeInjectedClockStampsIngressTime(t *testing.T) {
	fixed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	got := make(chan time.Time, 1)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   receivedAtCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			got <- e.ReceivedAt
			return nil
		}),
		Primitives: clock.Source{
			Clock:       clock.Func(func() time.Time { return fixed }),
			Random:      clock.NewSeededRandom(3),
			IDGenerator: clock.NewSeededIDGenerator(3),
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "r-clock", Raw: transport.RawEvent{Payload: []byte("x")}}) {
		t.Fatal("Push failed")
	}
	select {
	case at := <-got:
		if !at.Equal(fixed) || at.Location() != time.UTC {
			t.Fatalf("received_at = %v, want %v UTC", at, fixed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler (deadlock guard)")
	}
}
