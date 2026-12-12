package effect

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeSent struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (f *fakeSent) Seen(_ context.Context, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[key], nil
}
func (f *fakeSent) Mark(_ context.Context, key string, _ time.Duration) error {
	f.mu.Lock()
	f.seen[key] = true
	f.mu.Unlock()
	return nil
}

func TestDedupSendMarksAfterSuccess(t *testing.T) {
	store := &fakeSent{seen: make(map[string]bool)}
	var calls int
	next := func(context.Context, Effect) error {
		calls++
		return nil
	}
	send := DedupSend(store, next, time.Minute)
	e := Effect{DedupKey: "effect:1"}
	if err := send(context.Background(), e); err != nil {
		t.Fatalf("first send: %v", err)
	}
	if err := send(context.Background(), e); err != nil {
		t.Fatalf("second send: %v", err)
	}
	if calls != 1 {
		t.Fatalf("send calls = %d, want 1", calls)
	}
}

func TestDedupSendDoesNotMarkFailure(t *testing.T) {
	store := &fakeSent{seen: make(map[string]bool)}
	next := func(context.Context, Effect) error { return errors.New("down") }
	send := DedupSend(store, next, time.Minute)
	e := Effect{DedupKey: "effect:2"}
	if err := send(context.Background(), e); err == nil {
		t.Fatal("expected send failure")
	}
	if seen, _ := store.Seen(context.Background(), e.DedupKey); seen {
		t.Fatal("failed send must not be marked")
	}
}
