package runtime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type startFailOutbox struct {
	countingOutbox
	startErr error
}

func (o *startFailOutbox) Start(context.Context) error {
	o.starts.Add(1)
	return o.startErr
}

type activateFailLifecycle struct {
	fakeLifecycle
	activateErr error
}

func (l *activateFailLifecycle) Activate(context.Context) error {
	l.activates.Add(1)
	return l.activateErr
}

// TestRuntimeStartOutboxFailureCleansUp 覆盖 outbox.Start 失败：source/outbox/
// lifecycle 全部清理，不 replay/activate，runtime 不留半启动状态。
func TestRuntimeStartOutboxFailureCleansUp(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "start-outbox-fail"}
	src := &countingSource{}
	sp := &countingSpool{Memory: spool.NewMemory()}
	boxErr := errors.New("outbox start boom")
	box := &startFailOutbox{startErr: boxErr}
	lc := &fakeLifecycle{}
	var onStop atomic.Int32
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       drainCodec{},
		Spool:       sp,
		Outbox:      box,
		Lifecycle:   lc,
		CloseOutbox: true,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		OnStop: func(context.Context) error {
			onStop.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = rt.Start(context.Background())
	if !errors.Is(err, boxErr) {
		t.Fatalf("Start error = %v, want %v", err, boxErr)
	}
	if rt.Ready() || rt.Prepared() {
		t.Fatalf("runtime state after failed Start: ready=%v prepared=%v", rt.Ready(), rt.Prepared())
	}
	if got := rt.Stats(); got.Ingested != 0 || got.Handled != 0 {
		t.Fatalf("runtime stats after failed Start = %+v", got)
	}
	if err := rt.Emit(context.Background(), effect.Effect{DedupKey: "x", ShardKey: "s"}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("Emit after failed Start = %v, want ErrNotActive", err)
	}
	if src.connects.Load() != 1 || src.closes.Load() != 1 {
		t.Fatalf("source counts connect=%d close=%d, want 1/1", src.connects.Load(), src.closes.Load())
	}
	if box.starts.Load() != 1 || box.closes.Load() != 1 {
		t.Fatalf("outbox counts start=%d close=%d, want 1/1", box.starts.Load(), box.closes.Load())
	}
	if lc.prepares.Load() != 1 || lc.activates.Load() != 0 || lc.stops.Load() != 1 {
		t.Fatalf("lifecycle counts prepare=%d activate=%d stop=%d, want 1/0/1",
			lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
	}
	if sp.replays.Load() != 0 || onStop.Load() != 1 {
		t.Fatalf("replay=%d onStop=%d, want 0/1", sp.replays.Load(), onStop.Load())
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
	if src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("Stop after failed Start repeated cleanup: close=%d/%d lifecycle=%d",
			src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
}

// TestRuntimeStartLifecycleActivateFailureCleansUp 覆盖 lifecycle.Activate 失败：
// 已连接的 source、已启动的 outbox 与 lifecycle 均清理，replay 不执行。
func TestRuntimeStartLifecycleActivateFailureCleansUp(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "start-activate-fail"}
	src := &countingSource{}
	sp := &countingSpool{Memory: spool.NewMemory()}
	box := &countingOutbox{}
	actErr := errors.New("activate boom")
	lc := &activateFailLifecycle{activateErr: actErr}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       drainCodec{},
		Spool:       sp,
		Outbox:      box,
		Lifecycle:   lc,
		CloseOutbox: true,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = rt.Start(context.Background())
	if !errors.Is(err, actErr) {
		t.Fatalf("Start error = %v, want %v", err, actErr)
	}
	if rt.Ready() || rt.Prepared() {
		t.Fatalf("runtime state after failed Activate: ready=%v prepared=%v", rt.Ready(), rt.Prepared())
	}
	if src.connects.Load() != 1 || src.closes.Load() != 1 {
		t.Fatalf("source counts connect=%d close=%d, want 1/1", src.connects.Load(), src.closes.Load())
	}
	if box.starts.Load() != 1 || box.closes.Load() != 1 {
		t.Fatalf("outbox counts start=%d close=%d, want 1/1", box.starts.Load(), box.closes.Load())
	}
	if lc.prepares.Load() != 1 || lc.activates.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("lifecycle counts prepare=%d activate=%d stop=%d, want 1/1/1",
			lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
	}
	if sp.replays.Load() != 0 {
		t.Fatalf("replay calls = %d, want 0 before Activate failure", sp.replays.Load())
	}
	if err := rt.Emit(context.Background(), effect.Effect{DedupKey: "x", ShardKey: "s"}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("Emit after failed Activate = %v, want ErrNotActive", err)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
	if src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("Stop repeated cleanup: source=%d outbox=%d lifecycle=%d",
			src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
}

// controlledReplaySpool 让测试控制 Replay 返回的 channel，验证 replay 的
// 顺序、取消与清理行为。
type controlledReplaySpool struct {
	*spool.Memory
	replayCalls atomic.Int32
	ch          chan transport.Delivery
}

func (s *controlledReplaySpool) Replay(context.Context) (<-chan transport.Delivery, error) {
	s.replayCalls.Add(1)
	return s.ch, nil
}

type liveCountingSource struct {
	*mock.Source
	connects, recvs, closes atomic.Int32
}

func (s *liveCountingSource) Connect(ctx context.Context) error {
	s.connects.Add(1)
	return s.Source.Connect(ctx)
}

func (s *liveCountingSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	s.recvs.Add(1)
	return s.Source.Recv(ctx)
}

func (s *liveCountingSource) Close(ctx context.Context) error {
	s.closes.Add(1)
	return s.Source.Close(ctx)
}

type orderedCodec struct{}

func (orderedCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       string(d.Receipt),
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: string(d.Raw.Payload)},
		Seq:      d.Seq,
	}, nil
}

func (orderedCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

func sendReplayDelivery(t *testing.T, ch chan<- transport.Delivery, d transport.Delivery) {
	t.Helper()
	select {
	case ch <- d:
	case <-time.After(5 * time.Second):
		t.Fatal("replay channel send blocked (deadlock guard)")
	}
}

func recvHandled(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run (deadlock guard)")
		return ""
	}
}

// TestRuntimeStartReplayBeforeLiveSources 验证 Start 顺序：replay 全部完成后
// 才启动 source 消费，重放事件严格先于实时事件进入处理。
func TestRuntimeStartReplayBeforeLiveSources(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "replay-order"}
	mem := spool.NewMemory()
	for _, r := range []string{"r1", "r2"} {
		if _, err := mem.Append(ctx, transport.Delivery{Receipt: transport.Receipt(r), Raw: transport.RawEvent{Payload: []byte("chat-replay")}}); err != nil {
			t.Fatalf("seed %s: %v", r, err)
		}
	}
	sp := &controlledReplaySpool{Memory: mem, ch: make(chan transport.Delivery)}
	src := &liveCountingSource{Source: mock.NewSource(account)}
	if !src.Push(transport.Delivery{Receipt: "live", Raw: transport.RawEvent{Payload: []byte("chat-live")}}) {
		t.Fatal("Push live failed")
	}
	handled := make(chan string, 4)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   orderedCodec{},
		Spool:   sp,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handled <- e.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- rt.Start(ctx) }()
	// 等待 runtime 进入 Replay（并发 goroutine；用 replayCalls + 发送屏障）。
	waitRuntimeCond(t, "Replay called", func() bool { return sp.replayCalls.Load() == 1 })
	sendReplayDelivery(t, sp.ch, transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-replay")}})
	if got := recvHandled(t, handled); got != "r1" {
		t.Fatalf("first handled = %q, want r1", got)
	}
	if got := src.recvs.Load(); got != 0 {
		t.Fatalf("source Recv started before replay finished: %d", got)
	}
	sendReplayDelivery(t, sp.ch, transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: []byte("chat-replay")}})
	if got := recvHandled(t, handled); got != "r2" {
		t.Fatalf("second handled = %q, want r2", got)
	}
	if got := src.recvs.Load(); got != 0 {
		t.Fatalf("source Recv started during replay: %d", got)
	}
	close(sp.ch)
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after replay channel closed")
	}
	if got := recvHandled(t, handled); got != "live" {
		t.Fatalf("live handled = %q, want live", got)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// TestRuntimeStartReplayCancellationCleansUp 覆盖 replay 阶段 ctx 取消：
// 已重放记录处理并提交，取消后不再派发后续记录，Start 返回取消错误并清理资源。
func TestRuntimeStartReplayCancellationCleansUp(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "replay-cancel"}
	mem := spool.NewMemory()
	for _, r := range []string{"r1", "r2"} {
		if _, err := mem.Append(ctx, transport.Delivery{Receipt: transport.Receipt(r), Raw: transport.RawEvent{Payload: []byte("chat-replay")}}); err != nil {
			t.Fatalf("seed %s: %v", r, err)
		}
	}
	sp := &controlledReplaySpool{Memory: mem, ch: make(chan transport.Delivery)}
	src := &liveCountingSource{Source: mock.NewSource(account)}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	handled := make(chan string, 4)
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       orderedCodec{},
		Spool:       sp,
		Outbox:      box,
		Lifecycle:   lc,
		CloseOutbox: true,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handled <- e.DedupKey
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startCtx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() { startDone <- rt.Start(startCtx) }()
	waitRuntimeCond(t, "Replay called", func() bool { return sp.replayCalls.Load() == 1 })
	sendReplayDelivery(t, sp.ch, transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-replay")}})
	if got := recvHandled(t, handled); got != "r1" {
		t.Fatalf("handled = %q, want r1", got)
	}
	waitRuntimeCond(t, "r1 committed", func() bool { return mem.Stats().Committed == 1 })
	cancel()
	select {
	case err := <-startDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after replay cancellation")
	}
	if got := mem.Stats(); got.Committed != 1 || got.Pending != 1 {
		t.Fatalf("spool stats after replay cancel = %+v, want committed=1 pending=1", got)
	}
	select {
	case extra := <-handled:
		t.Fatalf("r2 handled after cancel: %q", extra)
	default:
	}
	if src.connects.Load() != 1 || src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("cleanup counts connect=%d close=%d outbox=%d lifecycle=%d, want 1/1/1/1",
			src.connects.Load(), src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
	if rt.Ready() {
		t.Fatal("runtime ready after replay cancellation")
	}
	close(sp.ch)
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

type decodeErrCodec struct {
	decodes atomic.Int32
}

func (c *decodeErrCodec) Decode(transport.Delivery) (event.Event, error) {
	c.decodes.Add(1)
	return event.Event{}, errors.New("decode boom")
}

func (*decodeErrCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// TestRuntimeDecodeErrorCommitsSpoolAndSuppressesHandler 覆盖 decode 错误：
// 上报错误但不调用 handler，并显式 commit spool 以避免 poison 记录无限重放。
func TestRuntimeDecodeErrorCommitsSpoolAndSuppressesHandler(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "decode-error"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	codec := &decodeErrCodec{}
	var handlerCalls atomic.Int32
	errs := make(chan error, 4)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   codec,
		Spool:   sp,
		Handler: HandlerFunc(func(context.Context, event.Event) error {
			handlerCalls.Add(1)
			return nil
		}),
		OnError: func(err error) {
			select {
			case errs <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "bad", Raw: transport.RawEvent{Payload: []byte("x")}}) {
		t.Fatal("Push failed")
	}
	select {
	case err := <-errs:
		if !strings.Contains(err.Error(), "decode boom") {
			t.Fatalf("OnError = %v, want decode boom", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decode error was not reported")
	}
	waitRuntimeCond(t, "spool commit after decode error", func() bool {
		got := sp.Stats()
		return got.Committed == 1 && got.Pending == 0
	})
	if handlerCalls.Load() != 0 || codec.decodes.Load() != 1 {
		t.Fatalf("handler calls=%d decodes=%d, want 0/1", handlerCalls.Load(), codec.decodes.Load())
	}
	if got := rt.Stats(); got.Handled != 0 || got.Dispatched != 0 {
		t.Fatalf("runtime stats = %+v, want no handled/dispatched", got)
	}
}

// TestRuntimeHandlerPanicSuppressesCommitAndKeepsWorkerAlive 覆盖 handler panic：
// panic 被恢复并上报 PanicError；该事件不得提交，后续其他 chat 事件仍可处理。
func TestRuntimeHandlerPanicSuppressesCommitAndKeepsWorkerAlive(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "handler-panic"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	errs := make(chan error, 4)
	handled := make(chan string, 2)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   orderedCodec{},
		Spool:   sp,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.DedupKey == "panic" {
				panic("handler boom")
			}
			handled <- e.DedupKey
			return nil
		}),
		OnError: func(err error) {
			select {
			case errs <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	if !src.Push(transport.Delivery{Receipt: "panic", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push panic failed")
	}
	select {
	case err := <-errs:
		var panicErr *PanicError
		if !errors.As(err, &panicErr) || !strings.Contains(panicErr.Error(), "handler boom") {
			t.Fatalf("OnError = %v, want *PanicError handler boom", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler panic was not reported")
	}
	if got := sp.Stats(); got.Committed != 0 || got.Pending != 1 {
		t.Fatalf("spool stats after panic = %+v, want committed=0 pending=1", got)
	}
	if !rt.Ready() {
		t.Fatalf("runtime unready after handler panic: %+v", rt.Health())
	}
	if !src.Push(transport.Delivery{Receipt: "after-panic", Raw: transport.RawEvent{Payload: []byte("chat-2")}}) {
		t.Fatal("Push after panic failed")
	}
	if got := recvHandled(t, handled); got != "after-panic" {
		t.Fatalf("handled after panic = %q, want after-panic", got)
	}
	waitRuntimeCond(t, "second event commit", func() bool {
		got := sp.Stats()
		return got.Committed == 1 && got.Pending == 1
	})
}
