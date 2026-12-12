package redissent

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestSeenMarkExpiry(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis SentStore integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	defer client.Close()
	ctx := context.Background()
	s, err := Open(ctx, Config{Client: client, Prefix: fmt.Sprintf("testsent:%d:", time.Now().UnixNano())})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if seen, err := s.Seen(ctx, "k"); err != nil || seen {
		t.Fatalf("Seen before = %v/%v", seen, err)
	}
	if err := s.Mark(ctx, "k", 30*time.Millisecond); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if seen, err := s.Seen(ctx, "k"); err != nil || !seen {
		t.Fatalf("Seen after = %v/%v", seen, err)
	}
	time.Sleep(50 * time.Millisecond)
	if seen, err := s.Seen(ctx, "k"); err != nil || seen {
		t.Fatalf("Seen after expiry = %v/%v", seen, err)
	}
}
