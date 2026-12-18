// Package chaos 验证 v2 在进程中断、重放和接管边界上的行为。
package chaos

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type codec struct {
	account identity.AccountRef
}

func (c codec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Seq:      d.Seq,
		Chat:     event.Chat{ID: "chat"},
		Tenant:   c.account.Tenant,
		Platform: c.account.Platform,
		Account:  c.account.Account,
	}, nil
}

func (c codec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{Account: c.account, ChatID: e.Chat.ID, Payload: []byte(e.DedupKey)}, nil
}

func testAccount() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
}

func push(t *testing.T, src *mock.Source, receipt string) {
	t.Helper()
	if !src.Push(transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: []byte(receipt)}}) {
		t.Fatalf("push %s failed", receipt)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestCrashBeforeCommitReplaysAndEpochReclaims(t *testing.T) {
	ctx := context.Background()
	account := testAccount()
	dir := t.TempDir()
	dedup := state.NewMemoryDedup()

	sp1, err := wal.Open(dir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	src1 := mock.NewSource(account)
	firstRun := make(chan struct{})
	var attempts atomic.Int32
	rt1, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src1},
		Codec:   codec{account: account},
		Spool:   sp1,
		Dedup:   dedup,
		Epoch:   1,
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
			if attempts.Add(1) == 1 {
				close(firstRun)
			}
			return errors.New("simulated crash before commit")
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt1.Start(ctx); err != nil {
		t.Fatalf("rt1.Start: %v", err)
	}
	push(t, src1, "r1")
	select {
	case <-firstRun:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not run")
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt1.Stop(stopCtx); err != nil {
		t.Fatalf("rt1.Stop: %v", err)
	}
	if err := sp1.Close(); err != nil {
		t.Fatalf("sp1.Close: %v", err)
	}

	sp2, err := wal.Open(dir)
	if err != nil {
		t.Fatalf("wal.Open 2: %v", err)
	}
	defer sp2.Close()
	src2 := mock.NewSource(account)
	committed := make(chan struct{})
	rt2, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src2},
		Codec:   codec{account: account},
		Spool:   sp2,
		Dedup:   dedup,
		Epoch:   2, // 接管后 epoch 变化，旧 claim 不应阻塞重放
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
			select {
			case <-committed:
			default:
				close(committed)
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New 2: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		t.Fatalf("rt2.Start: %v", err)
	}
	select {
	case <-committed:
	case <-time.After(10 * time.Second):
		t.Fatal("replayed event was not handled")
	}
	waitFor(t, "spool committed", func() bool { return sp2.Stats().Committed >= 1 })
	if err := rt2.Stop(stopCtx); err != nil {
		t.Fatalf("rt2.Stop: %v", err)
	}

	ch, err := sp2.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	for range ch {
		t.Fatal("expected no uncommitted deliveries after replay")
	}

	// 同一 receipt 再投一次：epoch-2 claim 已存在，handler 不应再次执行。
	src3 := mock.NewSource(account)
	var calls atomic.Int32
	rt3, err := runtime.New(runtime.Config{
		Account: account,
		Sources: []transport.Source{src3},
		Codec:   codec{account: account},
		Spool:   sp2,
		Dedup:   dedup,
		Epoch:   2,
		Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
			calls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New 3: %v", err)
	}
	if err := rt3.Start(ctx); err != nil {
		t.Fatalf("rt3.Start: %v", err)
	}
	push(t, src3, "r1")
	waitFor(t, "duplicate acked", func() bool { return len(src3.Acked()) >= 1 })
	if err := rt3.Stop(stopCtx); err != nil {
		t.Fatalf("rt3.Stop: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("duplicate handler calls = %d, want 0", got)
	}
}
