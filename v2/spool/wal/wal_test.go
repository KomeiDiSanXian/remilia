package wal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func delivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

func TestAppendDedupReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := w.Append(ctx, delivery("b")); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append duplicate: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if items[0].Seq != 1 || items[1].Seq != 2 {
		t.Fatalf("unexpected seq: %d %d", items[0].Seq, items[1].Seq)
	}
	if _, err := w.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append c: %v", err)
	}
	items, err = w.Read(ctx, "2")
	if err != nil {
		t.Fatalf("Read after append: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "c" || items[0].Seq != 3 {
		t.Fatalf("unexpected delivery: %+v", items)
	}
}

func TestCommitReplayReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, r := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	if err := w.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []transport.Receipt
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 1 || got[0] != "c" {
		t.Fatalf("unexpected replay: %v", got)
	}
	if err := w.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after commit: %v", err)
	}
	for range ch {
		t.Fatal("expected no pending deliveries")
	}
}

func TestOutOfOrderCommit(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	for _, r := range []string{"a", "b", "c"} {
		if _, err := w.Append(ctx, delivery(r)); err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
	}
	if err := w.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []transport.Receipt
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("after out-of-order commit c, replay = %v, want [a b]", got)
	}
	if stats := w.Stats(); stats.Pending != 2 {
		t.Fatalf("pending = %d, want 2", stats.Pending)
	}
	if err := w.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after a: %v", err)
	}
	got = got[:0]
	for d := range ch {
		got = append(got, d.Receipt)
	}
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("after commit a, replay = %v, want [b]", got)
	}
	if err := w.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	ch, err = w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after b: %v", err)
	}
	for range ch {
		t.Fatal("expected no pending deliveries")
	}
}

func TestTruncatedTail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := w.Append(ctx, delivery("b")); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(dir, "wal.log")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if err := os.Truncate(path, info.Size()-3); err != nil {
		t.Fatalf("Truncate: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Open after truncate: %v", err)
	}
	defer w.Close()
	items, err := w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 1 || items[0].Receipt != "a" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if _, err := w.Append(ctx, delivery("c")); err != nil {
		t.Fatalf("Append c: %v", err)
	}
	items, err = w.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read after append: %v", err)
	}
	if len(items) != 2 || items[1].Receipt != "c" || items[1].Seq != 2 {
		t.Fatalf("unexpected items after append: %+v", items)
	}
}

func TestClosed(t *testing.T) {
	ctx := context.Background()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.Append(ctx, delivery("a")); err != ErrClosed {
		t.Fatalf("Append after close = %v, want ErrClosed", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestEmptyReceipt(t *testing.T) {
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()
	if _, err := w.Append(context.Background(), transport.Delivery{}); err != ErrEmptyReceipt {
		t.Fatalf("Append empty receipt = %v, want ErrEmptyReceipt", err)
	}
}

func TestConcurrentAppendUniqueAndReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const n = 256
	var wg sync.WaitGroup
	seqs := make(chan uint64, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stored, err := w.Append(ctx, delivery(fmt.Sprintf("r-%d", i)))
			if err != nil {
				errs <- err
				return
			}
			seqs <- stored.Seq
		}(i)
	}
	wg.Wait()
	close(seqs)
	close(errs)
	for err := range errs {
		t.Fatalf("Append: %v", err)
	}
	seen := make(map[uint64]bool, n)
	for seq := range seqs {
		if seen[seq] {
			t.Fatalf("duplicate seq %d", seq)
		}
		seen[seq] = true
	}
	if len(seen) != n {
		t.Fatalf("unique seqs = %d, want %d", len(seen), n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = Open(dir)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer w.Close()
	ch, err := w.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	count := 0
	for range ch {
		count++
	}
	if count != n {
		t.Fatalf("replayed = %d, want %d", count, n)
	}
}

func BenchmarkAppendSequential(b *testing.B) {
	w, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer w.Close()
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.Append(ctx, delivery(fmt.Sprintf("seq-%d", i))); err != nil {
			b.Fatalf("Append: %v", err)
		}
	}
}

func BenchmarkAppendParallel(b *testing.B) {
	w, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer w.Close()
	ctx := context.Background()
	var counter atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := counter.Add(1)
			if _, err := w.Append(ctx, delivery(fmt.Sprintf("par-%d", id))); err != nil {
				b.Fatalf("Append: %v", err)
			}
		}
	})
}
