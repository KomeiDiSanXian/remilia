package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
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

type interactionCodec struct {
	kind event.Kind
}

func (c interactionCodec) Decode(d transport.Delivery) (event.Event, error) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	return event.Event{
		Schema: event.SchemaVersion, ID: "e1", DedupKey: string(d.Receipt), NativeID: "i1",
		Tenant: "t", Platform: "p", Account: "a",
		Kind: c.kind, OccurredAt: now, ReceivedAt: now,
		Chat:     event.Chat{ID: "c1"},
		Sender:   event.User{ID: "u1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "token"}},
	}, nil
}

func (c interactionCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

type recordingAcker struct {
	mu        sync.Mutex
	events    []event.Event
	calls     int
	block     <-chan struct{}
	started   chan<- struct{}
	ignoreCtx bool
	err       error
	acked     chan struct{}
	once      sync.Once
}

func newRecordingAcker() *recordingAcker {
	return &recordingAcker{acked: make(chan struct{})}
}

func (a *recordingAcker) AckInteraction(ctx context.Context, ev event.Event) error {
	if a.started != nil {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	if a.block != nil {
		if a.ignoreCtx {
			<-a.block
		} else {
			select {
			case <-a.block:
			case <-ctx.Done():
				a.mu.Lock()
				a.calls++
				a.mu.Unlock()
				a.once.Do(func() { close(a.acked) })
				return ctx.Err()
			}
		}
	}
	a.mu.Lock()
	a.calls++
	a.events = append(a.events, ev)
	err := a.err
	a.mu.Unlock()
	a.once.Do(func() { close(a.acked) })
	return err
}

func (a *recordingAcker) snapshot() (int, []event.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls, append([]event.Event(nil), a.events...)
}

func newAckRuntime(t *testing.T, account identity.AccountRef, src transport.Source, codec transport.Codec, handler Handler, acker transport.InteractionAcker, timeout time.Duration, onError func(error)) *Runtime {
	t.Helper()
	return newAckRuntimeWithHooks(t, account, src, codec, handler, acker, timeout, onError, runtimeHooks{})
}

func newAckRuntimeWithHooks(t *testing.T, account identity.AccountRef, src transport.Source, codec transport.Codec, handler Handler, acker transport.InteractionAcker, timeout time.Duration, onError func(error), hooks runtimeHooks) *Runtime {
	t.Helper()
	rt, err := newRuntimeWithHooks(Config{
		Account:           account,
		Sources:           []transport.Source{src},
		Codec:             codec,
		Spool:             spool.NewMemory(),
		Handler:           handler,
		InteractionAcker:  acker,
		AckTimeout:        timeout,
		ChatWorkers:       1,
		ChatQueueSize:     4,
		DispatchQueueSize: 4,
		OnError:           onError,
	}, hooks)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rt
}

// TestRuntimeAcksInteractionBeforeHandler 验证 ACK 先于业务处理完成：
// handler 只有在看到 ACK 之后才会返回。#729 迁移到 synctest。
func TestRuntimeAcksInteractionBeforeHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		acker := newRecordingAcker()
		handled := make(chan struct{})
		var ackSeen bool
		var mu sync.Mutex
		rt := newAckRuntime(t, account, src, interactionCodec{kind: event.KindInteraction},
			HandlerFunc(func(context.Context, event.Event) error {
				select {
				case <-acker.acked:
					mu.Lock()
					ackSeen = true
					mu.Unlock()
				case <-time.After(2 * time.Second):
					return errors.New("handler ran before platform ack")
				}
				close(handled)
				return nil
			}), acker, time.Second, nil)
		ctx := context.Background()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		select {
		case <-handled:
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not run")
		}
		calls, events := acker.snapshot()
		if calls != 1 || len(events) != 1 || events[0].Kind != event.KindInteraction {
			t.Fatalf("acker calls=%d events=%+v", calls, events)
		}
		mu.Lock()
		defer mu.Unlock()
		if !ackSeen {
			t.Fatal("handler ran without observing the platform ack")
		}
	})
}

// TestRuntimeAckTimeoutDoesNotBlockHandler 验证 ACK 超时只上报错误：
// 业务处理不会被拖过 AckTimeout。#729 迁移到 synctest。
func TestRuntimeAckTimeoutDoesNotBlockHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		block := make(chan struct{})
		var blockOnce sync.Once
		closeBlock := func() { blockOnce.Do(func() { close(block) }) }
		defer closeBlock()
		ackStarted := make(chan struct{}, 1)
		acker := newRecordingAcker()
		acker.block = block
		acker.started = ackStarted
		acker.ignoreCtx = true
		errs := make(chan error, 4)
		handled := make(chan struct{})
		timeoutCtxs := make(chan context.CancelFunc, 2)
		hooks := runtimeHooks{
			ackTimeoutCtx: func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(parent)
				timeoutCtxs <- cancel
				return ctx, cancel
			},
		}
		rt := newAckRuntimeWithHooks(t, account, src, interactionCodec{kind: event.KindInteraction},
			HandlerFunc(func(context.Context, event.Event) error {
				close(handled)
				return nil
			}), acker, 30*time.Millisecond, func(err error) {
				select {
				case errs <- err:
				default:
				}
			}, hooks)
		ctx := context.Background()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			closeBlock()
			_ = rt.Stop(ctx)
		}()
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		select {
		case cancel := <-timeoutCtxs:
			select {
			case <-ackStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("ack did not start (deadlock guard)")
			}
			cancel()
		case <-time.After(5 * time.Second):
			t.Fatal("ack timeout context was not created (deadlock guard)")
		}
		// ack 仍阻塞且忽略 ctx；超时取消后 handler 必须立即继续执行。
		select {
		case <-handled:
		case <-time.After(5 * time.Second):
			t.Fatal("handler blocked by slow ack")
		}
		select {
		case err := <-errs:
			if err == nil || !strings.Contains(err.Error(), "ack interaction") {
				t.Fatalf("reported error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ack timeout was not reported")
		}
		closeBlock()
	})
}

// TestRuntimeDoesNotAckOtherKinds 验证只有 KindInteraction 走 ACK 阶段。
// #729 迁移到 synctest。
func TestRuntimeDoesNotAckOtherKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		acker := newRecordingAcker()
		handled := make(chan struct{})
		rt := newAckRuntime(t, account, src, interactionCodec{kind: event.KindGroupMessage},
			HandlerFunc(func(context.Context, event.Event) error {
				close(handled)
				return nil
			}), acker, time.Second, nil)
		ctx := context.Background()
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("x")}}) {
			t.Fatal("Push failed")
		}
		select {
		case <-handled:
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not run")
		}
		if calls, _ := acker.snapshot(); calls != 0 {
			t.Fatalf("non-interaction event acked %d times", calls)
		}
	})
}

// TestResolveInteractionAckerFromSource 验证未显式配置时从 Source 发现 ACK 实现。
func TestResolveInteractionAckerFromSource(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	acker := newRecordingAcker()
	src := &ackSource{Source: mock.NewSource(account), acker: acker}
	rt := newAckRuntime(t, account, src, interactionCodec{kind: event.KindInteraction},
		HandlerFunc(func(context.Context, event.Event) error { return nil }), nil, 0, nil)
	discovered, ok := rt.acker.(*ackSource)
	if !ok || discovered != src || discovered.acker != acker {
		t.Fatalf("acker = %#v, want source acker", rt.acker)
	}
}

type ackSource struct {
	transport.Source
	acker *recordingAcker
}

func (s *ackSource) AckInteraction(ctx context.Context, ev event.Event) error {
	return s.acker.AckInteraction(ctx, ev)
}
