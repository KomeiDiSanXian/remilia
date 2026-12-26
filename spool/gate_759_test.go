package spool_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/delivery"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
)

type blockingAppendSpool759 struct {
	spool.Spool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingAppendSpool759) Append(ctx context.Context, d delivery.Delivery) (spool.Stored, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.Spool.Append(ctx, d)
}

// 回归 #759：DrainGate 在 BeginDrain 后拒绝新 Append，并等待在途 Append 完成。
func TestDrainGateRejectsAfterBeginAndWaitsInFlight759(t *testing.T) {
	ctx := context.Background()
	inner := &blockingAppendSpool759{
		Spool:   spool.NewMemory(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	gate := spool.NewDrainGate(inner)

	appendDone := make(chan error, 1)
	go func() {
		_, err := gate.Append(ctx, delivery.Delivery{Receipt: "r1", Raw: delivery.RawEvent{Payload: []byte("x")}})
		appendDone <- err
	}()
	select {
	case <-inner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Append did not enter inner spool")
	}

	began := make(chan struct{})
	go func() {
		gate.BeginDrain()
		close(began)
	}()
	select {
	case <-began:
		t.Fatal("BeginDrain returned before in-flight Append completed")
	case <-time.After(5 * time.Second):
	}
	close(inner.release)
	select {
	case err := <-appendDone:
		if err != nil {
			t.Fatalf("in-flight Append error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight Append did not finish")
	}
	select {
	case <-began:
	case <-time.After(5 * time.Second):
		t.Fatal("BeginDrain did not return after in-flight Append completed")
	}
	if !gate.Draining() {
		t.Fatal("Draining() = false after BeginDrain")
	}
	if _, err := gate.Append(ctx, delivery.Delivery{Receipt: "r2", Raw: delivery.RawEvent{Payload: []byte("y")}}); !errors.Is(err, spool.ErrDraining) {
		t.Fatalf("Append after BeginDrain = %v, want ErrDraining", err)
	}
	if stats := gate.Stats(); stats.Appended != 1 || stats.Pending != 1 {
		t.Fatalf("gate stats = %+v, want appended=1 pending=1", stats)
	}
	if pending, err := gate.PendingCount(ctx); err != nil || pending != 1 {
		t.Fatalf("PendingCount = %d/%v, want 1/nil", pending, err)
	}
	if err := gate.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit after drain = %v, want forwarded", err)
	}
	ch, err := gate.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay after drain = %v", err)
	}
	for range ch {
		t.Fatal("committed record unexpectedly replayed")
	}
}
