package redis

import (
	"context"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

// redisClient 读取 REDIS_URL；未设置时跳过，与仓库其他 Redis 集成测试一致。
func redisClient(t *testing.T) goredis.UniversalClient {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	opt, err := goredis.ParseURL(url)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := goredis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Ping: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestRedisSinkDeliversEnvelope(t *testing.T) {
	client := redisClient(t)
	stream := testutil.UniqueName(t, "remilia:test:egress-")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Del(ctx, stream).Err()
	})

	sink, err := Open(context.Background(), Config{Client: client, Stream: stream})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	env := egress.Envelope{
		Schema:     egress.SchemaVersion,
		ID:         "e1",
		Type:       egress.TypeEvent,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       string(event.KindGroupMessage),
		OccurredAt: at,
		Event: &event.Event{
			Schema:     event.SchemaVersion,
			ID:         "e1",
			DedupKey:   "d1",
			Tenant:     "t",
			Platform:   "p",
			Account:    "a",
			Kind:       event.KindGroupMessage,
			OccurredAt: at,
			ReceivedAt: at,
			Chat:       event.Chat{ID: "c1"},
		},
	}
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := sink.Deliver(context.Background(), egress.Delivery{Envelope: env, Body: body}); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	envelopes, err := Read(context.Background(), client, stream, "-", 10)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(envelopes) != 1 || envelopes[0].ID != "e1" || envelopes[0].Type != egress.TypeEvent {
		t.Fatalf("unexpected envelopes: %+v", envelopes)
	}
	if envelopes[0].AccountRef() != (identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}) {
		t.Fatalf("account = %+v", envelopes[0].AccountRef())
	}
}
