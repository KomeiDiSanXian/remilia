package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/effect/redisoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

func newPingEngine() *engine.Engine {
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").
		ID("integration/ping").
		Handle(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong:" + c.Event().Chat.ID + ":" + c.Event().DedupKey})
		})
	return eng
}

func waitReceipts(t *testing.T, ch <-chan transport.Receipt, want ...transport.Receipt) {
	t.Helper()
	remaining := make(map[transport.Receipt]int, len(want))
	for _, r := range want {
		remaining[r]++
	}
	for len(remaining) > 0 {
		got := recvWithin(t, ch, "spool receipt "+strings.Join(receiptStrings(want), ","))
		if remaining[got] > 0 {
			remaining[got]--
			if remaining[got] == 0 {
				delete(remaining, got)
			}
		}
	}
}

func receiptStrings(in []transport.Receipt) []string {
	out := make([]string, len(in))
	for i, r := range in {
		out[i] = string(r)
	}
	return out
}

// TestRuntimeWALFileOutboxPipelineRestartAndReplay covers the critical chain
// Transport -> WAL Spool -> Dedup -> Engine/ChatRunner -> File Outbox ->
// Codec Encode -> Sink Send with real on-disk components, duplicate receipt
// suppression, cursor commits, replay ordering and restart idempotency.
func TestRuntimeWALFileOutboxPipelineRestartAndReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	src := mock.NewSource(testAccount)
	eng := newPingEngine()
	codec := pipelineCodec{account: testAccount}

	// Phase 1: normal delivery, duplicate receipt and cursor commit.
	dir := t.TempDir()
	walDir := filepath.Join(dir, "wal")
	outboxDir := filepath.Join(dir, "outbox")
	w, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	obs := newObservingSpool(w)
	sink := newRecordingSink(16)
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         outboxDir,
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
		_ = w.Close()
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account:           testAccount,
		Sources:           []transport.Source{src},
		Codec:             codec,
		Spool:             obs,
		Outbox:            box,
		CloseOutbox:       true,
		Handler:           eng,
		Dedup:             state.NewMemoryDedup(),
		ChatWorkers:       1,
		ChatQueueSize:     8,
		DispatchQueueSize: 16,
	})
	if err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		t.Fatalf("rt.Start: %v", err)
	}

	for _, d := range []transport.Delivery{
		func() transport.Delivery {
			d := deliveryJSON("r1", "chat-1", "/ping")
			c := transport.Cursor("c1")
			d.Cursor = &c
			return d
		}(),
		func() transport.Delivery {
			d := deliveryJSON("r2", "chat-2", "/ping")
			c := transport.Cursor("c2")
			d.Cursor = &c
			return d
		}(),
		deliveryJSON("r1", "chat-1", "/ping"), // duplicate receipt: spool+dedup must suppress
	} {
		if !src.Push(d) {
			t.Fatalf("Push(%s) failed", d.Receipt)
		}
	}

	first := recvWithin(t, sink.sent, "first pipeline effect")
	second := recvWithin(t, sink.sent, "second pipeline effect")
	if got := commandPayload(t, first); got.Text != "pong:chat-1:r1" {
		t.Fatalf("first effect = %+v, want pong:chat-1:r1", got)
	}
	if got := commandPayload(t, second); got.Text != "pong:chat-2:r2" {
		t.Fatalf("second effect = %+v, want pong:chat-2:r2", got)
	}
	waitReceipts(t, obs.committed, "r1", "r2")
	if stats := obs.Stats(); stats.Pending != 0 || stats.Deduped == 0 || stats.Committed < 2 {
		t.Fatalf("spool stats = %+v, want pending=0 deduped>0 committed>=2", stats)
	}
	if handled := rt.Stats().Handled; handled != 2 {
		t.Fatalf("handled = %d, want 2 (duplicate receipt must not run handler)", handled)
	}
	if got := sink.count(); got != 2 {
		t.Fatalf("sink sends = %d, want 2", got)
	}
	acked := src.Acked()
	if len(acked) < 2 {
		t.Fatalf("acked receipts = %v, want r1 and r2", acked)
	}
	cursors := src.Cursors()
	if len(cursors) != 2 || cursors[0] != "c1" || cursors[1] != "c2" {
		t.Fatalf("committed cursors = %v, want [c1 c2]", cursors)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}

	// Phase 2: restart on the same WAL/outbox dirs; committed receipts must not
	// replay, and new effects carry the new runtime epoch.
	w2, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open restart: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	obs2 := newObservingSpool(w2)
	src2 := mock.NewSource(testAccount)
	sink2 := newRecordingSink(8)
	box2, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         outboxDir,
		Workers:     1,
		MaxAttempts: 2,
		RetryDelay:  time.Millisecond,
		Send: func(ctx context.Context, e effect.Effect) error {
			cmd, err := codec.Encode(e)
			if err != nil {
				return err
			}
			_, err = sink2.Send(ctx, cmd)
			return err
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open restart: %v", err)
	}
	rt2, err := runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{src2},
		Codec:       codec,
		Spool:       obs2,
		Outbox:      box2,
		CloseOutbox: true,
		Handler:     eng,
		Dedup:       state.NewMemoryDedup(),
		Epoch:       7,
	})
	if err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("runtime.New restart: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("rt2.Start: %v", err)
	}
	if !src2.Push(deliveryJSON("r3", "chat-3", "/ping")) {
		t.Fatal("Push r3 failed")
	}
	third := recvWithin(t, sink2.sent, "post-restart effect")
	payload := commandPayload(t, third)
	if payload.Text != "pong:chat-3:r3" || payload.Epoch != 7 {
		t.Fatalf("post-restart effect = %+v, want pong:chat-3:r3 epoch=7", payload)
	}
	waitReceipts(t, obs2.committed, "r3")
	if sink2.count() != 1 {
		t.Fatalf("post-restart sink sends = %d, want 1 (committed receipts/effects must not replay)", sink2.count())
	}
	if err := rt2.Stop(ctx); err != nil {
		t.Fatalf("rt2.Stop: %v", err)
	}
}

// TestRuntimeReplayOrderingBeforeLiveSourceWithWAL ensures uncommitted WAL
// records replay strictly before live source deliveries and already committed
// records are skipped, using real WAL + engine + file outbox + sink.
func TestRuntimeReplayOrderingBeforeLiveSourceWithWAL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	walDir := filepath.Join(t.TempDir(), "wal")
	outboxDir := filepath.Join(t.TempDir(), "outbox")
	seed, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open seed: %v", err)
	}
	for _, receipt := range []transport.Receipt{"r-old", "r-seed"} {
		if _, err := seed.Append(ctx, deliveryJSON(string(receipt), "chat-shared", "/ping")); err != nil {
			t.Fatalf("seed Append(%s): %v", receipt, err)
		}
	}
	if err := seed.Commit(ctx, "r-old"); err != nil {
		t.Fatalf("seed Commit r-old: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	w, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)
	src := mock.NewSource(testAccount)
	if !src.Push(deliveryJSON("r-live", "chat-shared", "/ping")) {
		t.Fatal("Push live failed")
	}
	sink := newRecordingSink(8)
	codec := pipelineCodec{account: testAccount}
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         outboxDir,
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
	rt, err := runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{src},
		Codec:       codec,
		Spool:       obs,
		Outbox:      box,
		CloseOutbox: true,
		Handler:     newPingEngine(),
		ChatWorkers: 1,
	})
	if err != nil {
		_ = box.Close(ctx)
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		t.Fatalf("rt.Start: %v", err)
	}
	first := recvWithin(t, sink.sent, "replayed effect")
	second := recvWithin(t, sink.sent, "live effect")
	if got := commandPayload(t, first); got.Text != "pong:chat-shared:r-seed" {
		t.Fatalf("first effect = %+v, want replayed r-seed before live", got)
	}
	if got := commandPayload(t, second); got.Text != "pong:chat-shared:r-live" {
		t.Fatalf("second effect = %+v, want live r-live", got)
	}
	if sink.count() != 2 {
		t.Fatalf("sink sends = %d, want 2 (r-old is committed and must not replay)", sink.count())
	}
	if got := recvWithin(t, obs.committed, "first commit"); got != "r-seed" {
		t.Fatalf("first commit = %q, want r-seed before live", got)
	}
	if got := recvWithin(t, obs.committed, "second commit"); got != "r-live" {
		t.Fatalf("second commit = %q, want r-live", got)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
}

// TestRuntimeFailedHandlerRetriesFromWALWithoutDuplicateOutboxSend verifies
// commit ordering across components: effects are durable in the file outbox
// before the event handler succeeds, and after a restart the replayed event
// re-emits the same deterministic effect key which the reopened outbox
// suppresses, while the spool now commits.
func TestRuntimeFailedHandlerRetriesFromWALWithoutDuplicateOutboxSend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	walDir := filepath.Join(dir, "wal")
	outboxDir := filepath.Join(dir, "outbox")
	codec := pipelineCodec{account: testAccount}
	sink := newRecordingSink(8)
	var attempts atomic.Int32
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").
		ID("integration/retry-ping").
		Handle(func(c *engine.Context) error {
			n := attempts.Add(1)
			if err := c.Reply(event.Segment{Type: event.SegmentText, Text: "reply:" + c.Event().DedupKey}); err != nil {
				return err
			}
			if n == 1 {
				return errors.New("transient handler failure")
			}
			return nil
		})

	openOutbox := func() (*fileoutbox.Outbox, error) {
		return fileoutbox.Open(ctx, fileoutbox.Config{
			Dir:         outboxDir,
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
	}

	// First run: handler emits an effect and fails; spool stays pending.
	w, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	obs := newObservingSpool(w)
	box, err := openOutbox()
	if err != nil {
		_ = w.Close()
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	src := mock.NewSource(testAccount)
	errs := make(chan error, 4)
	rt, err := runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{src},
		Codec:       codec,
		Spool:       obs,
		Outbox:      box,
		CloseOutbox: true,
		Handler:     eng,
		OnError: func(err error) {
			select {
			case errs <- err:
			default:
			}
		},
	})
	if err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		_ = w.Close()
		t.Fatalf("rt.Start: %v", err)
	}
	if !src.Push(deliveryJSON("r-retry", "chat-r", "/ping")) {
		t.Fatal("Push r-retry failed")
	}
	recvWithin(t, sink.sent, "first attempt effect")
	if err := recvWithin(t, errs, "handler failure report"); err == nil || !strings.Contains(err.Error(), "transient handler failure") {
		t.Fatalf("handler error = %v, want transient handler failure", err)
	}
	if stats := obs.Stats(); stats.Pending != 1 || stats.Committed != 0 {
		t.Fatalf("spool stats after failed handler = %+v, want pending=1 committed=0", stats)
	}
	if sink.count() != 1 {
		t.Fatalf("sink sends after first run = %d, want 1", sink.count())
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}

	// Second run: WAL replay re-runs the handler; the reopened file outbox keeps
	// the committed effect key in its done window and must not re-send.
	w2, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open restart: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	obs2 := newObservingSpool(w2)
	box2, err := openOutbox()
	if err != nil {
		t.Fatalf("fileoutbox.Open restart: %v", err)
	}
	rt2, err := runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{mock.NewSource(testAccount)},
		Codec:       codec,
		Spool:       obs2,
		Outbox:      box2,
		CloseOutbox: true,
		Handler:     eng,
	})
	if err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("runtime.New restart: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("rt2.Start: %v", err)
	}
	if got := recvWithin(t, obs2.committed, "replayed r-retry commit"); got != "r-retry" {
		t.Fatalf("committed receipt = %q, want r-retry", got)
	}
	if stats := obs2.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("spool stats after retry = %+v, want pending=0 committed=1", stats)
	}
	if attempts.Load() != 2 {
		t.Fatalf("handler attempts = %d, want 2 (replay must re-run handler)", attempts.Load())
	}
	if sink.count() != 1 {
		t.Fatalf("sink sends after restart = %d, want 1 (outbox dedup across reopen)", sink.count())
	}
	if err := rt2.Stop(ctx); err != nil {
		t.Fatalf("rt2.Stop: %v", err)
	}
}

// TestRuntimeRedisOutboxBackendWhenConfigured exercises the runtime pipeline
// with the real Redis outbox backend and a real WAL spool when REDIS_URL is
// provided. It uses a unique key prefix/account and cleans all keys up.
func TestRuntimeRedisOutboxBackendWhenConfigured(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; skipping Redis outbox runtime integration test")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("redis Ping: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	prefix := fmt.Sprintf("it399:outbox:%d:", time.Now().UnixNano())
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: fmt.Sprintf("redis-%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		keys, _ := client.Keys(cleanCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = client.Del(cleanCtx, keys...).Err()
		}
	})

	sent := make(chan uint64, 4)
	box, err := redisoutbox.Open(ctx, redisoutbox.Config{
		Account:      account,
		Client:       client,
		KeyPrefix:    prefix,
		PollInterval: 10 * time.Millisecond,
		SendTimeout:  2 * time.Second,
		MaxAttempts:  2,
		RetryDelay:   10 * time.Millisecond,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e.Epoch
			return nil
		},
	})
	if err != nil {
		t.Fatalf("redisoutbox.Open: %v", err)
	}
	w, err := wal.Open(t.TempDir())
	if err != nil {
		_ = box.Close(ctx)
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	obs := newObservingSpool(w)
	src := mock.NewSource(account)
	codec := pipelineCodec{account: account}
	eng := engine.New()
	eng.OnCommand(event.KindGroupMessage, "ping").
		ID("redis-outbox/ping").
		Handle(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong-redis"})
		})
	rt, err := runtime.New(runtime.Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       codec,
		Spool:       obs,
		Outbox:      box,
		CloseOutbox: true,
		Handler:     eng,
		Epoch:       3,
	})
	if err != nil {
		_ = box.Close(ctx)
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		t.Fatalf("rt.Start: %v", err)
	}
	if !src.Push(deliveryJSON("r-redis", "chat-r", "/ping")) {
		t.Fatal("Push failed")
	}
	if got := recvWithin(t, sent, "redis outbox send epoch"); got != 3 {
		t.Fatalf("sent effect epoch = %d, want 3", got)
	}
	if got := recvWithin(t, obs.committed, "redis outbox commit"); got != "r-redis" {
		t.Fatalf("committed = %q, want r-redis", got)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	if stats := w.Stats(); stats.Pending != 0 {
		t.Fatalf("wal stats after redis outbox processing = %+v", stats)
	}
}
