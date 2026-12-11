package mock

import (
	"context"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestSource(t *testing.T) {
	ref := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	s := NewSource(ref)
	if err := s.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if got := s.Identity(); got != ref {
		t.Fatalf("Identity = %+v, want %+v", got, ref)
	}
	d := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}
	if !s.Push(d) {
		t.Fatal("Push failed")
	}
	items, err := s.Recv(context.Background())
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "r1" {
		t.Fatalf("unexpected delivery: %+v", items)
	}
	if err := s.Ack(context.Background(), "r1"); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := s.Nack(context.Background(), "r2", nil); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	if got := s.Acked(); len(got) != 1 || got[0] != "r1" {
		t.Fatalf("Acked = %v", got)
	}
	if got := s.Nacked(); len(got) != 1 || got[0] != "r2" {
		t.Fatalf("Nacked = %v", got)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if s.Push(d) {
		t.Fatal("Push after close should fail")
	}
}
