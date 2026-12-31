package runtime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

// 回归 #888：Runtime.Stop 关闭仍处于重试退避中的 MemoryOutbox 时，必须完成
// 终端记账并让 Stop/WaitIdle 正常返回，不能遗留 Pending。
func TestRuntimeStopOutboxDuringRetryBackoffAccountsPending888(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "outbox-backoff-888"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		sendErr := errors.New("transient-runtime-888")
		sendStarted := make(chan struct{}, 1)
		dead := make(chan effect.Effect, 1)

		outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
			Workers:     1,
			MaxAttempts: 5,
			RetryDelay:  time.Hour,
			Send: func(context.Context, effect.Effect) error {
				sendStarted <- struct{}{}
				return sendErr
			},
			OnDeadLetter: func(e effect.Effect, _ error) {
				dead <- e
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}

		var rt *Runtime
		rt, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       drainCodec{},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID:       "eff-" + e.DedupKey,
					DedupKey: "eff-" + e.DedupKey,
					ShardKey: "s-888",
					Chat:     e.Chat,
					Action:   effect.ActionSend,
				})
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = rt.Stop(context.Background()) }()

		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("ping")}}) {
			t.Fatal("Push failed")
		}
		waitStopSignal(t, "outbox send attempt", sendStarted)
		// worker 已进入 1h 虚拟重试退避，事件已提交。
		synctest.Wait()
		if stats := sp.Stats(); stats.Committed != 1 || stats.Pending != 0 {
			t.Fatalf("spool stats = %+v, want committed=1 pending=0", stats)
		}
		if got := outbox.Pending(); got != 1 {
			t.Fatalf("Pending before Stop = %d, want 1", got)
		}

		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := outbox.Pending(); got != 0 {
			t.Fatalf("Pending after Stop = %d, want 0", got)
		}
		if err := outbox.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after Stop = %v", err)
		}
		select {
		case e := <-dead:
			if e.DedupKey != "eff-r1" {
				t.Fatalf("dead-lettered effect = %q, want eff-r1", e.DedupKey)
			}
		default:
			t.Fatal("OnDeadLetter was not called during Runtime Stop")
		}
	})
}
