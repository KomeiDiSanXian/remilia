package spool

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func delivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

func TestAppendDedupAndSeq(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	r1, err := s.Append(ctx, delivery("a"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	r2, err := s.Append(ctx, delivery("b"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if r1.Receipt != "a" || r2.Receipt != "b" {
		t.Fatalf("unexpected receipts: %q %q", r1.Receipt, r2.Receipt)
	}
	if r1.Seq != 1 || r2.Seq != 2 || r1.Pos != "1" || r2.Pos != "2" {
		t.Fatalf("unexpected stored positions: %+v %+v", r1, r2)
	}
	r3, err := s.Append(ctx, delivery("a"))
	if err != nil {
		t.Fatalf("duplicate Append: %v", err)
	}
	if r3.Receipt != "a" || r3.Seq != 1 {
		t.Fatalf("duplicate stored = %+v, want receipt a seq 1", r3)
	}
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if items[0].Seq != 1 || items[1].Seq != 2 {
		t.Fatalf("unexpected seq: %d %d", items[0].Seq, items[1].Seq)
	}
	stats := s.Stats()
	if stats.Appended != 2 || stats.Deduped != 1 || stats.Pending != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestReadCommitReplay(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	for _, r := range []string{"a", "b", "c"} {
		if _, err := s.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	items, err := s.Read(ctx, "1")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 2 || items[0].Receipt != "b" || items[1].Receipt != "c" {
		t.Fatalf("unexpected read result: %+v", items)
	}
	ch, err := s.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var replayed []transport.Receipt
	for d := range ch {
		replayed = append(replayed, d.Receipt)
	}
	if len(replayed) != 2 || replayed[0] != "b" || replayed[1] != "c" {
		t.Fatalf("unexpected replay: %v", replayed)
	}
	if err := s.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	if err := s.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	ch, err = s.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after commit: %v", err)
	}
	for range ch {
		t.Fatal("expected no pending deliveries")
	}
}

func TestAppendRequiresReceipt(t *testing.T) {
	s := NewMemory()
	if _, err := s.Append(context.Background(), transport.Delivery{}); err == nil {
		t.Fatal("expected empty receipt error")
	}
}

func TestConcurrentAppendUniqueSeq(t *testing.T) {
	ctx := context.Background()
	s := NewMemory()
	const n = 100
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			if _, err := s.Append(ctx, delivery(fmt.Sprintf("r-%d", i))); err != nil {
				t.Errorf("Append: %v", err)
			}
		}(i)
	}
	wg.Wait()
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != n {
		t.Fatalf("len(items) = %d, want %d", len(items), n)
	}
	seen := make(map[uint64]bool, n)
	for _, d := range items {
		if seen[d.Seq] {
			t.Fatalf("duplicate seq %d", d.Seq)
		}
		seen[d.Seq] = true
	}
}
