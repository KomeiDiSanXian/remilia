package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type prefixedDedupCodec733 struct{ pipelineCodec }

func (c prefixedDedupCodec733) Decode(d transport.Delivery) (event.Event, error) {
	ev, err := c.pipelineCodec.Decode(d)
	if err != nil {
		return ev, err
	}
	ev.DedupKey = "evt:" + ev.DedupKey
	return ev, nil
}

type commitCaptureSpool733 struct {
	spool.Spool
	commits chan transport.Receipt
}

func (s *commitCaptureSpool733) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Spool.Commit(ctx, receipt); err != nil {
		return err
	}
	s.commits <- receipt
	return nil
}

// 回归 #733：真实 WAL + fileoutbox + engine 链路在 DedupKey != Receipt 时
// 必须使用 stored receipt 提交，并完成 drain。
func TestRuntimeWALCommitUsesStoredReceipt733(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)
	commits := &commitCaptureSpool733{Spool: obs, commits: make(chan transport.Receipt, 4)}
	codec := prefixedDedupCodec733{account: testAccount}
	sink := newRecordingSink(8)
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         filepath.Join(dir, "outbox"),
		Workers:     1,
		MaxAttempts: 2,
		RetryDelay:  time.Millisecond,
		Send: func(ctx context.Context, e effect.Effect) error {
			cmd, err := codec.Encode(e)
			if err != nil {
				return err
			}
			_, err = sink.Send(ctx, cmd)
			return err
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	src := mock.NewSource(testAccount)
	rt, err := runtime.New(runtime.Config{
		Account:           testAccount,
		Sources:           []transport.Source{src},
		Codec:             codec,
		Spool:             commits,
		Outbox:            box,
		CloseOutbox:       true,
		Handler:           newPingEngine(),
		Dedup:             state.NewMemoryDedup(),
		ChatWorkers:       1,
		ChatQueueSize:     8,
		DispatchQueueSize: 16,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	if !src.Push(deliveryJSON("r1", "chat-1", "/ping")) {
		t.Fatal("Push r1 failed")
	}
	cmd := recvWithin(t, sink.sent, "pipeline effect")
	if got := commandPayload(t, cmd); got.Text != "pong:chat-1:evt:r1" {
		t.Fatalf("effect text = %q, want pong:chat-1:evt:r1", got.Text)
	}
	if receipt := recvWithin(t, commits.commits, "stored receipt commit"); receipt != "r1" {
		t.Fatalf("Commit receipt = %q, want stored receipt r1", receipt)
	}
	if stats := w.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("WAL stats = %+v, want pending=0 committed=1", stats)
	}
	drainRes, err := rt.Drain(ctx)
	if err != nil {
		t.Fatalf("rt.Drain: %v", err)
	}
	if drainRes.Phase != runtime.DrainPhaseDrained {
		t.Fatalf("drain phase = %q, want drained", drainRes.Phase)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
}

// 回归 #733：Redis Stream 后端（REDIS_URL 未设置时显式 skip）在
// DedupKey != Receipt 时仍点对点提交 stored receipt，pending 归零。
func TestRuntimeRedisStreamCommitUsesStoredReceipt733(t *testing.T) {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set; skipping Redis Stream commit receipt regression (env-gated)")
	}
	opt, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatalf("Redis ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("Redis Ping: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: fmt.Sprintf("commit733-%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		keys, _ := client.Keys(cleanCtx, "*"+account.Account+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanCtx, keys...).Err()
		}
		_ = client.Close()
	})
	sp, err := redisstream.Open(ctx, redisstream.Config{Account: account, Client: client, DedupTTL: time.Hour})
	if err != nil {
		t.Fatalf("redisstream.Open: %v", err)
	}
	t.Cleanup(func() { _ = sp.Close() })
	commits := &commitCaptureSpool733{Spool: sp, commits: make(chan transport.Receipt, 4)}
	src := mock.NewSource(account)
	handled := make(chan struct{}, 1)
	rt, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   prefixedDedupCodec733{pipelineCodec: pipelineCodec{account: account}},
		Spool:   commits,
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
			select {
			case handled <- struct{}{}:
			default:
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	if !src.Push(deliveryJSON("r-redis-1", "chat-r", "/ping")) {
		t.Fatal("Push failed")
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run")
	}
	select {
	case receipt := <-commits.commits:
		if receipt != "r-redis-1" {
			t.Fatalf("Redis Commit receipt = %q, want stored receipt r-redis-1", receipt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Redis Stream Commit was not called")
	}
	if n, err := sp.PendingCount(ctx); err != nil || n != 0 {
		t.Fatalf("Redis Stream pending = %d/%v, want 0/nil", n, err)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
}
