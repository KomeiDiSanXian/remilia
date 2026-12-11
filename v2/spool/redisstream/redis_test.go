package redisstream

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func testSpool(t *testing.T) (*Spool, *redis.Client) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis Streams integration test")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	s, err := Open(context.Background(), Config{
		Account: identity.AccountRef{
			Tenant:   "t",
			Platform: "p",
			Account:  fmt.Sprintf("%d", time.Now().UnixNano()),
		},
		Client:   client,
		DedupTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := client.Keys(ctx, s.prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	})
	return s, client
}

func delivery(receipt string) transport.Delivery {
	return transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: []byte(receipt)},
	}
}

func TestAppendReadCommitReplay(t *testing.T) {
	ctx := context.Background()
	s, _ := testSpool(t)
	for _, r := range []string{"a", "b", "c"} {
		stored, err := s.Append(ctx, delivery(r))
		if err != nil {
			t.Fatalf("Append(%s): %v", r, err)
		}
		if stored.Seq == 0 || stored.Pos == "" {
			t.Fatalf("Append(%s) returned empty position: %+v", r, stored)
		}
	}
	dup, err := s.Append(ctx, delivery("b"))
	if err != nil {
		t.Fatalf("duplicate Append: %v", err)
	}
	if dup.Seq != 2 {
		t.Fatalf("duplicate seq = %d, want 2", dup.Seq)
	}
	items, err := s.Read(ctx, "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if items[0].Seq != 1 || items[1].Seq != 2 || items[2].Seq != 3 {
		t.Fatalf("unexpected seq: %d %d %d", items[0].Seq, items[1].Seq, items[2].Seq)
	}
	rest, err := s.Read(ctx, items[0].Pos)
	if err != nil {
		t.Fatalf("Read from pos: %v", err)
	}
	if len(rest) != 2 || rest[0].Receipt != "b" || rest[1].Receipt != "c" {
		t.Fatalf("unexpected tail: %+v", rest)
	}

	if err := s.Commit(ctx, "b"); err != nil {
		t.Fatalf("Commit b: %v", err)
	}
	replayed := collect(t, ctx, s)
	if len(replayed) != 2 || replayed[0].Receipt != "a" || replayed[1].Receipt != "c" {
		t.Fatalf("after out-of-order commit b, replay = %v, want [a c]", receipts(replayed))
	}
	if err := s.Commit(ctx, "a"); err != nil {
		t.Fatalf("Commit a: %v", err)
	}
	replayed = collect(t, ctx, s)
	if len(replayed) != 1 || replayed[0].Receipt != "c" {
		t.Fatalf("after commit a, replay = %v, want [c]", receipts(replayed))
	}
	if err := s.Commit(ctx, "c"); err != nil {
		t.Fatalf("Commit c: %v", err)
	}
	if replayed = collect(t, ctx, s); len(replayed) != 0 {
		t.Fatalf("after commit c, replay = %v, want empty", receipts(replayed))
	}
}

func TestCommitMissing(t *testing.T) {
	s, _ := testSpool(t)
	if err := s.Commit(context.Background(), "nope"); err == nil {
		t.Fatal("expected error for missing receipt")
	}
}

func collect(t *testing.T, ctx context.Context, s *Spool) []transport.Delivery {
	t.Helper()
	ch, err := s.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var out []transport.Delivery
	for d := range ch {
		out = append(out, d)
	}
	return out
}

func receipts(items []transport.Delivery) []transport.Receipt {
	out := make([]transport.Receipt, len(items))
	for i, d := range items {
		out[i] = d.Receipt
	}
	return out
}
