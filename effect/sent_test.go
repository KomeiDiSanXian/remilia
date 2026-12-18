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

type faultySent struct {
	seenErr   error
	markErr   error
	seenCalls int
	markCalls int
	marked    bool
}

func (f *faultySent) Seen(context.Context, string) (bool, error) {
	f.seenCalls++
	if f.seenErr != nil {
		return false, f.seenErr
	}
	return f.marked, nil
}

func (f *faultySent) Mark(context.Context, string, time.Duration) error {
	f.markCalls++
	if f.markErr == nil {
		f.marked = true
	}
	return f.markErr
}

func TestDedupSendStoreErrorAbortsBeforeSend(t *testing.T) {
	storeErr := errors.New("redis down")
	store := &faultySent{seenErr: storeErr}
	var calls int
	send := DedupSend(store, func(context.Context, Effect) error {
		calls++
		return nil
	}, time.Minute)
	if err := send(context.Background(), Effect{DedupKey: "effect:3"}); !errors.Is(err, storeErr) {
		t.Fatalf("send error = %v, want store error", err)
	}
	if calls != 0 || store.markCalls != 0 {
		t.Fatalf("next calls=%d mark calls=%d, want 0/0 when Seen fails", calls, store.markCalls)
	}
}

func TestDedupSendMarkFailureStillCommits(t *testing.T) {
	store := &faultySent{markErr: errors.New("mark failed")}
	var calls int
	send := DedupSend(store, func(context.Context, Effect) error {
		calls++
		return nil
	}, time.Minute)
	e := Effect{DedupKey: "effect:4"}
	if err := send(context.Background(), e); err != nil {
		t.Fatalf("send with Mark failure = %v, want nil (message already sent; commit avoids resend)", err)
	}
	if calls != 1 || store.markCalls != 1 {
		t.Fatalf("calls=%d markCalls=%d, want 1/1", calls, store.markCalls)
	}
	// Mark 未生效时下一次仍可能重发（at-least-once 允许窗口），但不能报错阻止 outbox commit。
	if err := send(context.Background(), e); err != nil {
		t.Fatalf("second send = %v, want nil", err)
	}
	if calls != 2 {
		t.Fatalf("calls after failed mark = %d, want 2 (at-least-once window)", calls)
	}
}

func TestDedupSendSkipsStoreForEmptyKeyNilOrInvalidTTL(t *testing.T) {
	store := &faultySent{}
	var calls int
	next := func(context.Context, Effect) error { calls++; return nil }
	send := DedupSend(store, next, time.Minute)
	if err := send(context.Background(), Effect{}); err != nil {
		t.Fatalf("empty key send: %v", err)
	}
	if store.seenCalls != 0 || calls != 1 {
		t.Fatalf("empty key: seenCalls=%d calls=%d, want 0/1", store.seenCalls, calls)
	}

	store = &faultySent{}
	send = DedupSend(store, next, time.Minute)
	if err := send(context.Background(), Effect{DedupKey: "k"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if store.seenCalls != 1 || store.markCalls != 1 || calls != 2 {
		t.Fatalf("normal: seen=%d mark=%d calls=%d, want 1/1/2", store.seenCalls, store.markCalls, calls)
	}

	store = &faultySent{}
	send = DedupSend(store, next, 0)
	if err := send(context.Background(), Effect{DedupKey: "k"}); err != nil {
		t.Fatalf("zero ttl send: %v", err)
	}
	if store.seenCalls != 0 || calls != 3 {
		t.Fatalf("zero ttl: seenCalls=%d calls=%d, want 0/3", store.seenCalls, calls)
	}
	if err := DedupSend(nil, next, time.Minute)(context.Background(), Effect{DedupKey: "k"}); err != nil {
		t.Fatalf("nil store send: %v", err)
	}
	if calls != 4 {
		t.Fatalf("nil store calls = %d, want 4", calls)
	}
}
