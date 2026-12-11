package runtime

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func chatEvent(chat string, seq uint64) event.Event {
	return event.Event{Chat: event.Chat{ID: chat}, Seq: seq}
}

func TestChatRunnerSerialPerChat(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []event.Event
	set := NewChatRunnerSet(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		return nil
	}), 8, nil)

	for i := uint64(0); i < 5; i++ {
		if err := set.Submit(ctx, chatEvent("a", i)); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("len(got) = %d, want 5", len(got))
	}
	for i, e := range got {
		if e.Seq != uint64(i) {
			t.Fatalf("order[%d] = %d, want %d", i, e.Seq, i)
		}
	}
}

func TestChatRunnerParallelAcrossChats(t *testing.T) {
	ctx := context.Background()
	started := make(chan string, 2)
	release := make(chan struct{})
	set := NewChatRunnerSet(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
		started <- e.Chat.ID
		<-release
		return nil
	}), 4, nil)

	if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
		t.Fatalf("Submit a: %v", err)
	}
	if err := set.Submit(ctx, chatEvent("b", 1)); err != nil {
		t.Fatalf("Submit b: %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for both chats to start")
		}
	}
	close(release)
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestChatRunnerQueueFull(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	set := NewChatRunnerSet(ctx, HandlerFunc(func(context.Context, event.Event) error {
		started <- struct{}{}
		<-release
		return nil
	}), 1, nil)

	if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
		t.Fatalf("first Submit: %v", err)
	}
	<-started
	if err := set.Submit(ctx, chatEvent("a", 2)); err != nil {
		t.Fatalf("second Submit: %v", err)
	}
	if err := set.Submit(ctx, chatEvent("a", 3)); err != ErrQueueFull {
		t.Fatalf("third Submit = %v, want ErrQueueFull", err)
	}
	close(release)
	_ = set.Close(ctx)
}

func TestChatRunnerCloseRejectsSubmit(t *testing.T) {
	ctx := context.Background()
	set := NewChatRunnerSet(ctx, HandlerFunc(func(context.Context, event.Event) error { return nil }), 1, nil)
	if err := set.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := set.Submit(ctx, chatEvent("a", 1)); err != ErrClosed {
		t.Fatalf("Submit after close = %v, want ErrClosed", err)
	}
}
