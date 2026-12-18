package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestRuntimeStartConnectFailureLeavesNoGoroutines 验证 Start 失败（source
// Connect 错误）清理 dispatch/chat/source/lifecycle/outbox 后无 goroutine 泄漏。
func TestRuntimeStartConnectFailureLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &failingConnectSource{ref: account, err: errors.New("connect boom")}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       spool.NewMemory(),
		Outbox:      box,
		Lifecycle:   lc,
		CloseOutbox: true,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = rt.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "connect boom") {
		t.Fatalf("Start error = %v, want connect boom", err)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
}

type commitSignalSpool struct {
	*spool.Memory
	committed chan struct{}
	once      sync.Once
}

func (s *commitSignalSpool) Commit(ctx context.Context, receipt transport.Receipt) error {
	if err := s.Memory.Commit(ctx, receipt); err != nil {
		return err
	}
	s.once.Do(func() { close(s.committed) })
	return nil
}

type blockingWaitOutbox struct {
	*effect.MemoryOutbox
	waitStarted chan struct{}
	waitOnce    sync.Once
}

func (o *blockingWaitOutbox) WaitIdle(ctx context.Context) error {
	o.waitOnce.Do(func() { close(o.waitStarted) })
	return o.MemoryOutbox.WaitIdle(ctx)
}

// TestRuntimeDrainCancellationCleansUpGoroutines 覆盖 Drain 在 outbox 阶段
// 被 ctx 取消的失败路径：返回 DrainIncompleteError，释放阻塞发送后 Stop 清理
// 全部 goroutine（source/dispatch/chat/outbox/Drain wait 协程）。
func TestRuntimeDrainCancellationCleansUpGoroutines(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &countingSource{}
	sp := &commitSignalSpool{Memory: spool.NewMemory(), committed: make(chan struct{})}
	if _, err := sp.Append(ctx, transport.Delivery{
		Receipt: "r1",
		Raw:     transport.RawEvent{Payload: []byte("r1")},
	}); err != nil {
		t.Fatalf("seed Append: %v", err)
	}

	sendStarted := make(chan struct{})
	releaseSend := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSend) }) }
	t.Cleanup(release)
	var sendOnce sync.Once
	outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
		Workers:   1,
		QueueSize: 4,
		Send: func(context.Context, effect.Effect) error {
			sendOnce.Do(func() { close(sendStarted) })
			<-releaseSend
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMemoryOutbox: %v", err)
	}
	wrapped := &blockingWaitOutbox{MemoryOutbox: outbox, waitStarted: make(chan struct{})}
	handlerDone := make(chan struct{})
	var rt *Runtime
	rt, err = New(Config{
		Account:           account,
		Sources:           []transport.Source{src},
		Codec:             testCodec{},
		Spool:             sp,
		Outbox:            wrapped,
		CloseOutbox:       true,
		ChatWorkers:       1,
		ChatQueueSize:     4,
		DispatchQueueSize: 4,
		Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
			if err := rt.Emit(ctx, effect.Effect{
				ID:       "eff-" + e.DedupKey,
				DedupKey: "eff-" + e.DedupKey,
				ShardKey: "s",
				Action:   effect.ActionSend,
			}); err != nil {
				return err
			}
			close(handlerDone)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitSignal := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	waitSignal("handler completion", handlerDone)
	waitSignal("spool commit", sp.committed)
	waitSignal("outbox send start", sendStarted)

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	type drainOutcome struct {
		res DrainResult
		err error
	}
	drainDone := make(chan drainOutcome, 1)
	go func() {
		res, err := rt.Drain(drainCtx)
		drainDone <- drainOutcome{res: res, err: err}
	}()
	waitSignal("drain reach outbox wait", wrapped.waitStarted)
	cancelDrain()
	var outcome drainOutcome
	select {
	case outcome = <-drainDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return after cancellation")
	}
	if !errors.Is(outcome.err, ErrDrainIncomplete) || !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("Drain error = %v, want ErrDrainIncomplete + context.Canceled", outcome.err)
	}
	var incomplete *DrainIncompleteError
	if !errors.As(outcome.err, &incomplete) || incomplete.Stage != DrainStageOutbox {
		t.Fatalf("Drain incomplete = %+v, want stage outbox", outcome.err)
	}
	release()
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
