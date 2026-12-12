package state

import (
	"context"
	"testing"
	"time"
)

func TestMemorySentExpiry(t *testing.T) {
	s := NewMemorySent()
	ctx := context.Background()
	if seen, _ := s.Seen(ctx, "k"); seen {
		t.Fatal("unexpected seen before mark")
	}
	if err := s.Mark(ctx, "k", 20*time.Millisecond); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if seen, _ := s.Seen(ctx, "k"); !seen {
		t.Fatal("expected seen after mark")
	}
	time.Sleep(30 * time.Millisecond)
	if seen, _ := s.Seen(ctx, "k"); seen {
		t.Fatal("expected expiry after ttl")
	}
}
