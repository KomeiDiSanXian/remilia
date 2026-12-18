package redis

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

type egressFailHook struct {
	fail atomic.Bool
}

func (h *egressFailHook) DialHook(next goredis.DialHook) goredis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (h *egressFailHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if h.fail.Load() {
			return errors.New("simulated redis unavailable")
		}
		return next(ctx, cmd)
	}
}

func (h *egressFailHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []goredis.Cmder) error {
		if h.fail.Load() {
			return errors.New("simulated redis unavailable")
		}
		return next(ctx, cmds)
	}
}

func redisEgressClient(t *testing.T, hook *egressFailHook) *goredis.Client {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping egress redis fault test")
	}
	opt, err := goredis.ParseURL(raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := goredis.NewClient(opt)
	if hook != nil {
		client.AddHook(hook)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Ping: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func egressDelivery(t *testing.T, id string) egress.Delivery {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	env := egress.Envelope{
		Schema:     egress.SchemaVersion,
		ID:         id,
		Type:       egress.TypeEvent,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       "group_message",
		OccurredAt: now,
	}
	body, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return egress.Delivery{Envelope: env, Body: body}
}

// TestSinkUnavailableThenRecoversAndStreamCanRestart 覆盖 Redis 不可用时
// Deliver 返回可重试错误，恢复后可写入；模拟 Redis 重启丢失 Stream 后重新写入。
func TestSinkUnavailableThenRecoversAndStreamCanRestart(t *testing.T) {
	hook := &egressFailHook{}
	client := redisEgressClient(t, hook)
	stream := testutil.UniqueName(t, "remilia:egress:fault-")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Del(ctx, stream).Err()
	})
	ctx := context.Background()
	sink, err := Open(ctx, Config{Client: client, Stream: stream})
	if err != nil {
		t.Fatalf("Open sink: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	d1 := egressDelivery(t, "e1")
	hook.fail.Store(true)
	err = sink.Deliver(ctx, d1)
	if err == nil {
		t.Fatal("Deliver with Redis unavailable succeeded")
	}
	if !egress.IsRetryable(err) {
		t.Fatalf("unavailable error not retryable: %v", err)
	}
	if got, lerr := Read(ctx, client, stream, "-", 10); lerr == nil || len(got) != 0 {
		t.Fatalf("stream while unavailable = %v, %v; want error and empty result", got, lerr)
	}
	hook.fail.Store(false)
	if err := sink.Deliver(ctx, d1); err != nil {
		t.Fatalf("Deliver after recovery: %v", err)
	}
	got, err := Read(ctx, client, stream, "-", 10)
	if err != nil || len(got) != 1 || got[0].ID != "e1" {
		t.Fatalf("Read after recovery = %+v, %v; want e1", got, err)
	}

	// 模拟 Redis 重启丢失 Stream（仅删除本测试唯一 stream）：读取为空，重新写入恢复。
	if err := client.Del(ctx, stream).Err(); err != nil {
		t.Fatalf("Del stream: %v", err)
	}
	if got, err := Read(ctx, client, stream, "-", 10); err != nil || len(got) != 0 {
		t.Fatalf("Read after simulated restart = %+v, %v; want empty", got, err)
	}
	d2 := egressDelivery(t, "e2")
	if err := sink.Deliver(ctx, d2); err != nil {
		t.Fatalf("Deliver after restart: %v", err)
	}
	got, err = Read(ctx, client, stream, "-", 10)
	if err != nil || len(got) != 1 || got[0].ID != "e2" {
		t.Fatalf("Read after restart delivery = %+v, %v; want e2", got, err)
	}
}

// TestSinkCanceledContextMapsRetryableError 覆盖取消/超时错误保持可重试且不泄露凭据。
func TestSinkCanceledContextMapsRetryableError(t *testing.T) {
	hook := &egressFailHook{}
	client := redisEgressClient(t, hook)
	stream := testutil.UniqueName(t, "remilia:egress:cancel-")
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
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err = sink.Deliver(canceled, egressDelivery(t, "canceled"))
	if err == nil {
		t.Fatal("Deliver with canceled ctx succeeded")
	}
	if !egress.IsRetryable(err) {
		t.Fatalf("canceled delivery error not retryable: %v", err)
	}
	if strings.Contains(err.Error(), "remilia:egress") {
		t.Fatalf("error leaked stream/key detail: %v", err)
	}
	if err := sink.Close(context.Background()); err != nil {
		t.Fatalf("Close shared sink: %v", err)
	}
}
