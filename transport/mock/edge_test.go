package mock

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newMockSource(t *testing.T) *Source {
	t.Helper()
	return NewSource(identity.AccountRef{Tenant: "t", Platform: "mock", Account: "edge"})
}

func TestRecvHonorsContextCancel(t *testing.T) {
	s := newMockSource(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Recv(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv err = %v, want context.Canceled", err)
	}
}

func TestPushFullAndCloseEdges(t *testing.T) {
	s := newMockSource(t)
	for i := range cap(s.ch) {
		if !s.Push(transport.Delivery{Receipt: transport.Receipt("r")}) {
			t.Fatalf("Push %d failed before buffer full", i)
		}
	}
	if s.Push(transport.Delivery{Receipt: "overflow"}) {
		t.Fatal("Push should fail when buffer is full")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if s.Push(transport.Delivery{Receipt: "after-close"}) {
		t.Fatal("Push after Close should fail")
	}
	// 已缓冲的 delivery 仍可被读出，排空后 Recv 返回关闭错误。
	for range cap(s.ch) {
		if _, err := s.Recv(context.Background()); err != nil {
			t.Fatalf("draining buffered delivery: %v", err)
		}
	}
	if _, err := s.Recv(context.Background()); err == nil {
		t.Fatal("Recv after Close and drain should fail")
	}
}

func TestCommitCursorAndSnapshotIsolation(t *testing.T) {
	s := newMockSource(t)
	ctx := context.Background()
	if err := s.CommitCursor(ctx, "c1"); err != nil {
		t.Fatalf("CommitCursor c1: %v", err)
	}
	if err := s.CommitCursor(ctx, "c2"); err != nil {
		t.Fatalf("CommitCursor c2: %v", err)
	}
	cursors := s.Cursors()
	if len(cursors) != 2 || cursors[0] != "c1" || cursors[1] != "c2" {
		t.Fatalf("Cursors = %v", cursors)
	}
	cursors[0] = "mutated"
	if got := s.Cursors(); got[0] != "c1" {
		t.Fatalf("Cursors snapshot leaked mutation: %v", got)
	}
	if err := s.Ack(ctx, "r1"); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	acked := s.Acked()
	acked[0] = "mutated"
	if got := s.Acked(); got[0] != "r1" {
		t.Fatalf("Acked snapshot leaked mutation: %v", got)
	}
	if err := s.Nack(ctx, "r2", errors.New("boom")); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	nacked := s.Nacked()
	nacked[0] = "mutated"
	if got := s.Nacked(); got[0] != "r2" {
		t.Fatalf("Nacked snapshot leaked mutation: %v", got)
	}
}
