package integration

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type recordingLifecycle struct {
	prepares    atomic.Int32
	activates   atomic.Int32
	stops       atomic.Int32
	prepareErr  error
	activateErr error
}

func (l *recordingLifecycle) Prepare(context.Context) error {
	l.prepares.Add(1)
	return l.prepareErr
}

func (l *recordingLifecycle) Activate(context.Context) error {
	l.activates.Add(1)
	return l.activateErr
}

func (l *recordingLifecycle) Stop(context.Context) error {
	l.stops.Add(1)
	return nil
}

type countingSource struct {
	*mock.Source
	connects   atomic.Int32
	closes     atomic.Int32
	connectErr error
}

func (s *countingSource) Connect(ctx context.Context) error {
	s.connects.Add(1)
	if s.connectErr != nil {
		return s.connectErr
	}
	return s.Source.Connect(ctx)
}

func (s *countingSource) Close(ctx context.Context) error {
	s.closes.Add(1)
	return s.Source.Close(ctx)
}

type startFailOutbox struct {
	inner    *fileoutbox.Outbox
	starts   atomic.Int32
	closes   atomic.Int32
	startErr error
}

func (o *startFailOutbox) Enqueue(ctx context.Context, e effect.Effect) error {
	return o.inner.Enqueue(ctx, e)
}

func (o *startFailOutbox) Close(ctx context.Context) error {
	o.closes.Add(1)
	return o.inner.Close(ctx)
}

func (o *startFailOutbox) Start(ctx context.Context) error {
	o.starts.Add(1)
	if o.startErr != nil {
		return o.startErr
	}
	return o.inner.Start(ctx)
}

type replayFailSpool struct {
	*observingSpool
	replayErr error
	replays   atomic.Int32
}

func (s *replayFailSpool) Replay(context.Context) (<-chan transport.Delivery, error) {
	s.replays.Add(1)
	if s.replayErr != nil {
		return nil, s.replayErr
	}
	return s.Spool.Replay(context.Background())
}

type controlledReplaySpool struct {
	*observingSpool
	ch      chan transport.Delivery
	replays atomic.Int32
}

func (s *controlledReplaySpool) Replay(context.Context) (<-chan transport.Delivery, error) {
	s.replays.Add(1)
	return s.ch, nil
}

func newFileOutbox(t *testing.T, ctx context.Context, cfg fileoutbox.Config) *fileoutbox.Outbox {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = filepath.Join(t.TempDir(), "outbox")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 1
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 1
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = time.Millisecond
	}
	box, err := fileoutbox.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	return box
}

func validEffect(key string) effect.Effect {
	return effect.Effect{
		ID: key, DedupKey: key, ShardKey: "s", Action: effect.ActionSend,
		Chat:    event.Chat{ID: "chat"},
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: key}}},
	}
}

// TestRuntimeStartFailuresCleanupRealComponents covers connect, outbox Start,
// lifecycle Activate, replay failure and replay cancellation cleanup with real
// WAL spool + file outbox and observable resource closure.
func TestRuntimeStartFailuresCleanupRealComponents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("connect failure closes source spool outbox and lifecycle", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		src := &countingSource{Source: mock.NewSource(testAccount), connectErr: errors.New("connect boom")}
		lc := &recordingLifecycle{}
		connectErr := src.connectErr
		var onStop atomic.Int32
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       w,
			Outbox:      box,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
			OnStop: func(context.Context) error {
				onStop.Add(1)
				return nil
			},
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		err = rt.Start(ctx)
		if !errors.Is(err, connectErr) {
			t.Fatalf("Start error = %v, want connect boom", err)
		}
		if rt.Ready() || rt.Prepared() {
			t.Fatalf("failed runtime ready=%v prepared=%v", rt.Ready(), rt.Prepared())
		}
		if err := rt.Emit(ctx, validEffect("stale")); !errors.Is(err, runtime.ErrNotActive) {
			t.Fatalf("Emit after failed Start = %v, want ErrNotActive", err)
		}
		if src.connects.Load() != 1 || src.closes.Load() != 1 {
			t.Fatalf("source connects/closes = %d/%d, want 1/1", src.connects.Load(), src.closes.Load())
		}
		if lc.prepares.Load() != 1 || lc.activates.Load() != 0 || lc.stops.Load() != 1 {
			t.Fatalf("lifecycle prepares/activates/stops = %d/%d/%d, want 1/0/1", lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
		}
		if onStop.Load() != 1 {
			t.Fatalf("OnStop calls = %d, want 1", onStop.Load())
		}
		if err := box.Enqueue(ctx, validEffect("after-fail")); !errors.Is(err, fileoutbox.ErrClosed) {
			t.Fatalf("outbox Enqueue after connect failure = %v, want ErrClosed", err)
		}
		if stats := w.Stats(); stats.Pending != 0 {
			t.Fatalf("spool pending after failed start = %+v", stats)
		}
	})

	t.Run("outbox start failure cleans lifecycle source and skips replay/activate", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		realBox := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		boxErr := errors.New("outbox start boom")
		box := &startFailOutbox{inner: realBox, startErr: boxErr}
		src := &countingSource{Source: mock.NewSource(testAccount)}
		lc := &recordingLifecycle{}
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       obs,
			Outbox:      box,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		err = rt.Start(ctx)
		if !errors.Is(err, boxErr) {
			t.Fatalf("Start error = %v, want outbox start boom", err)
		}
		if src.closes.Load() != 1 || box.closes.Load() != 1 {
			t.Fatalf("source/outbox closes = %d/%d, want 1/1", src.closes.Load(), box.closes.Load())
		}
		if lc.prepares.Load() != 1 || lc.activates.Load() != 0 || lc.stops.Load() != 1 {
			t.Fatalf("lifecycle prepares/activates/stops = %d/%d/%d, want 1/0/1", lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
		}
		if rt.Ready() || rt.Prepared() {
			t.Fatalf("failed runtime ready=%v prepared=%v", rt.Ready(), rt.Prepared())
		}
		if err := realBox.Enqueue(ctx, validEffect("closed")); !errors.Is(err, fileoutbox.ErrClosed) {
			t.Fatalf("outbox Enqueue after Start failure = %v, want ErrClosed", err)
		}
		if stats := w.Stats(); stats.Pending != 0 {
			t.Fatalf("spool stats = %+v", stats)
		}
	})

	t.Run("lifecycle activate failure closes started outbox and source", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		src := &countingSource{Source: mock.NewSource(testAccount)}
		actErr := errors.New("activate boom")
		lc := &recordingLifecycle{activateErr: actErr}
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       obs,
			Outbox:      box,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		err = rt.Start(ctx)
		if !errors.Is(err, actErr) {
			t.Fatalf("Start error = %v, want activate boom", err)
		}
		if src.closes.Load() != 1 {
			t.Fatalf("source closes = %d, want 1", src.closes.Load())
		}
		if lc.prepares.Load() != 1 || lc.activates.Load() != 1 || lc.stops.Load() != 1 {
			t.Fatalf("lifecycle prepares/activates/stops = %d/%d/%d, want 1/1/1", lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
		}
		if err := box.Enqueue(ctx, validEffect("after-activate-fail")); !errors.Is(err, fileoutbox.ErrClosed) {
			t.Fatalf("outbox Enqueue after Activate failure = %v, want ErrClosed", err)
		}
		if rt.Ready() {
			t.Fatal("runtime Ready after failed Activate")
		}
	})

	t.Run("replay error cleanup and spool remains reusable", func(t *testing.T) {
		walDir := t.TempDir()
		w, err := wal.Open(walDir)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		replayErr := errors.New("replay boom")
		sp := &replayFailSpool{observingSpool: newObservingSpool(w), replayErr: replayErr}
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		src := &countingSource{Source: mock.NewSource(testAccount)}
		lc := &recordingLifecycle{}
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       sp,
			Outbox:      box,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		err = rt.Start(ctx)
		if !errors.Is(err, replayErr) {
			t.Fatalf("Start error = %v, want replay boom", err)
		}
		if sp.replays.Load() != 1 {
			t.Fatalf("replay calls = %d, want 1", sp.replays.Load())
		}
		if lc.prepares.Load() != 1 || lc.activates.Load() != 1 || lc.stops.Load() != 1 {
			t.Fatalf("lifecycle prepares/activates/stops = %d/%d/%d, want 1/1/1", lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
		}
		if src.closes.Load() != 1 {
			t.Fatalf("source closes = %d, want 1", src.closes.Load())
		}
		if err := box.Enqueue(ctx, validEffect("after-replay-fail")); !errors.Is(err, fileoutbox.ErrClosed) {
			t.Fatalf("outbox Enqueue after replay failure = %v, want ErrClosed", err)
		}
		if _, err := w.Append(ctx, deliveryJSON("reuse", "chat-r", "/ping")); err != nil {
			t.Fatalf("spool Append after failed Start: %v", err)
		}
	})

	t.Run("replay cancellation keeps first committed and cleans up", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		for _, receipt := range []string{"r1", "r2"} {
			if _, err := w.Append(ctx, deliveryJSON(receipt, "chat-replay", "/ping")); err != nil {
				t.Fatalf("append %s: %v", receipt, err)
			}
		}
		obs := newObservingSpool(w)
		sp := &controlledReplaySpool{observingSpool: obs, ch: make(chan transport.Delivery, 1)}
		sp.ch <- deliveryJSON("r1", "chat-replay", "/ping")
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		src := &countingSource{Source: mock.NewSource(testAccount)}
		lc := &recordingLifecycle{}
		startCtx, cancelStart := context.WithCancel(ctx)
		defer cancelStart()
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       sp,
			Outbox:      box,
			CloseOutbox: true,
			Lifecycle:   lc,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID: "eff-" + e.DedupKey, DedupKey: "eff-" + e.DedupKey, ShardKey: "s",
					Action: effect.ActionSend, Chat: e.Chat,
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
				})
			}),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		startDone := make(chan error, 1)
		go func() { startDone <- rt.Start(startCtx) }()
		if got := recvWithin(t, obs.committed, "first replay commit"); got != "r1" {
			t.Fatalf("first replay commit = %q, want r1", got)
		}
		cancelStart()
		err = recvWithin(t, startDone, "cancelled Start return")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v, want context.Canceled", err)
		}
		close(sp.ch)
		if rt.Ready() {
			t.Fatal("runtime Ready after cancelled Start")
		}
		if stats := w.Stats(); stats.Committed != 1 || stats.Pending != 1 {
			t.Fatalf("wal stats after cancelled replay = %+v, want committed=1 pending=1 (r2 still pending)", stats)
		}
		if lc.stops.Load() != 1 || src.closes.Load() != 1 {
			t.Fatalf("cleanup lifecycle stops/source closes = %d/%d, want 1/1", lc.stops.Load(), src.closes.Load())
		}
		if err := box.Enqueue(ctx, validEffect("after-cancel")); !errors.Is(err, fileoutbox.ErrClosed) {
			t.Fatalf("outbox Enqueue after cancelled Start = %v, want ErrClosed", err)
		}
	})
}

type blockingCancelSource struct {
	ref         identity.AccountRef
	recvStarted chan struct{}
	cancelSeen  chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	cancelOnce  sync.Once
	closes      atomic.Int32
}

func newBlockingCancelSource(ref identity.AccountRef) *blockingCancelSource {
	return &blockingCancelSource{
		ref: ref, recvStarted: make(chan struct{}), cancelSeen: make(chan struct{}), release: make(chan struct{}),
	}
}

func (s *blockingCancelSource) Identity() identity.AccountRef                        { return s.ref }
func (s *blockingCancelSource) Connect(context.Context) error                        { return nil }
func (s *blockingCancelSource) Ack(context.Context, transport.Receipt) error         { return nil }
func (s *blockingCancelSource) Nack(context.Context, transport.Receipt, error) error { return nil }
func (s *blockingCancelSource) Shard() (int, int, bool)                              { return 0, 1, false }
func (s *blockingCancelSource) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}
func (s *blockingCancelSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	s.startOnce.Do(func() { close(s.recvStarted) })
	<-ctx.Done()
	s.cancelOnce.Do(func() { close(s.cancelSeen) })
	<-s.release
	return nil, ctx.Err()
}

type signalStatsSpool struct {
	*observingSpool
	armed        atomic.Bool
	statsPending chan struct{}
	once         sync.Once
}

func (s *signalStatsSpool) Stats() spool.Stats {
	st := s.observingSpool.Stats()
	if s.armed.Load() && st.Pending > 0 {
		s.once.Do(func() { close(s.statsPending) })
	}
	return st
}

type blockingDecodeCodec struct {
	base    pipelineCodec
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingDecodeCodec) Decode(d transport.Delivery) (event.Event, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return c.base.Decode(d)
}

func (c *blockingDecodeCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return c.base.Encode(e)
}

type observingOutbox struct {
	*fileoutbox.Outbox
	waitStarted chan struct{}
	waitOnce    sync.Once
}

func (o *observingOutbox) WaitIdle(ctx context.Context) error {
	o.waitOnce.Do(func() { close(o.waitStarted) })
	return o.Outbox.WaitIdle(ctx)
}

type noIdleOutbox struct {
	inner  effect.Outbox
	closed atomic.Bool
}

func (o *noIdleOutbox) Enqueue(ctx context.Context, e effect.Effect) error {
	return o.inner.Enqueue(ctx, e)
}

func (o *noIdleOutbox) Close(ctx context.Context) error {
	o.closed.Store(true)
	return o.inner.Close(ctx)
}

// TestRuntimeDrainStagesRealWALOutbox covers Sources/Dispatch/Chats/Spool/
// Outbox incomplete stages plus outbox lacking IdleWaiter using real WAL spool
// and file outbox (or memory outbox) and retry semantics.
func TestRuntimeDrainStagesRealWALOutbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("sources incomplete and retry", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		src := newBlockingCancelSource(testAccount)
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       w,
			Outbox:      box,
			CloseOutbox: true,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		recvWithin(t, src.recvStarted, "source Recv start")
		drainCtx, cancelDrain := context.WithCancel(ctx)
		done := make(chan struct {
			res runtime.DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res runtime.DrainResult
				err error
			}{res, err}
		}()
		recvWithin(t, src.cancelSeen, "source cancel observed")
		cancelDrain()
		out := recvWithin(t, done, "sources drain incomplete")
		var incomplete *runtime.DrainIncompleteError
		if !errors.As(out.err, &incomplete) || incomplete.Stage != runtime.DrainStageSources ||
			!errors.Is(out.err, runtime.ErrDrainIncomplete) || !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete stage=sources", out.err)
		}
		if out.res.Phase != runtime.DrainPhaseDraining || rt.DrainPhase() != runtime.DrainPhaseDraining {
			t.Fatalf("phase = %s/%s, want draining", out.res.Phase, rt.DrainPhase())
		}
		close(src.release)
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		res, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("retry Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained {
			t.Fatalf("retry phase = %s, want drained", res.Phase)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if src.closes.Load() != 1 {
			t.Fatalf("source closes = %d, want 1", src.closes.Load())
		}
	})

	t.Run("dispatch incomplete and retry with real WAL commit", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		if _, err := w.Append(ctx, deliveryJSON("r-dispatch", "chat-dispatch", "/ping")); err != nil {
			t.Fatalf("seed Append: %v", err)
		}
		obs := newObservingSpool(w)
		sp := &controlledReplaySpool{observingSpool: obs, ch: make(chan transport.Delivery, 1)}
		sp.ch <- deliveryJSON("r-dispatch", "chat-dispatch", "/ping")
		close(sp.ch)
		codec := &blockingDecodeCodec{
			base: pipelineCodec{account: testAccount}, started: make(chan struct{}), release: make(chan struct{}),
		}
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Codec:       codec,
			Spool:       sp,
			Outbox:      box,
			CloseOutbox: true,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		recvWithin(t, codec.started, "dispatch Decode blocked")
		drainCtx, cancelDrain := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancelDrain()
		res, err := rt.Drain(drainCtx)
		var incomplete *runtime.DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != runtime.DrainStageDispatch ||
			!errors.Is(err, runtime.ErrDrainIncomplete) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Drain result=%+v error=%v, want ErrDrainIncomplete stage=dispatch deadline", res, err)
		}
		close(codec.release)
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		res, err = rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("retry Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.SpoolPending != 0 {
			t.Fatalf("retry result = %+v, want drained spool=0", res)
		}
		if stats := w.Stats(); stats.Pending != 0 || stats.Committed != 1 {
			t.Fatalf("wal stats after retry = %+v, want pending=0 committed=1", stats)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("chats incomplete and retry", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		src := mock.NewSource(testAccount)
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		handlerStarted := make(chan struct{})
		releaseHandler := make(chan struct{})
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       obs,
			Outbox:      box,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
				close(handlerStarted)
				<-releaseHandler
				return nil
			}),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(deliveryJSON("r-chat", "chat-block", "/ping")) {
			t.Fatal("Push failed")
		}
		recvWithin(t, handlerStarted, "handler start")
		drainCtx, cancelDrain := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelDrain()
		res, err := rt.Drain(drainCtx)
		var incomplete *runtime.DrainIncompleteError
		if !errors.As(err, &incomplete) || incomplete.Stage != runtime.DrainStageChats ||
			!errors.Is(err, runtime.ErrDrainIncomplete) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Drain result=%+v error=%v, want ErrDrainIncomplete stage=chats deadline", res, err)
		}
		close(releaseHandler)
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		res, err = rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("retry Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.SpoolPending != 0 {
			t.Fatalf("retry result = %+v, want drained spool=0", res)
		}
		if stats := w.Stats(); stats.Pending != 0 || stats.Committed != 1 {
			t.Fatalf("wal stats = %+v, want pending=0 committed=1", stats)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("spool incomplete signaled deterministically and retry", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		sp := &signalStatsSpool{observingSpool: obs, statsPending: make(chan struct{})}
		src := mock.NewSource(testAccount)
		onError := make(chan error, 2)
		rt, err := runtime.New(runtime.Config{
			Account: testAccount,
			Sources: []transport.Source{src},
			Codec:   pipelineCodec{account: testAccount},
			Spool:   sp,
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
				return errors.New("handler failed permanently")
			}),
			OnError: func(err error) {
				select {
				case onError <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(deliveryJSON("r-spool", "chat-s", "/ping")) {
			t.Fatal("Push failed")
		}
		// Wait until the handler error is reported and the uncommitted record
		// remains pending in real WAL.
		_ = recvWithin(t, onError, "handler failure")
		sp.armed.Store(true)
		drainCtx, cancelDrain := context.WithCancel(ctx)
		done := make(chan struct {
			res runtime.DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res runtime.DrainResult
				err error
			}{res, err}
		}()
		recvWithin(t, sp.statsPending, "spool stage stats poll")
		cancelDrain()
		out := recvWithin(t, done, "spool drain incomplete")
		var incomplete *runtime.DrainIncompleteError
		if !errors.As(out.err, &incomplete) || incomplete.Stage != runtime.DrainStageSpool ||
			!errors.Is(out.err, runtime.ErrDrainIncomplete) || !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete stage=spool", out.err)
		}
		if out.res.SpoolPending != 1 {
			t.Fatalf("incomplete spool pending = %d, want 1", out.res.SpoolPending)
		}
		if err := w.Commit(ctx, "r-spool"); err != nil {
			t.Fatalf("Commit pending receipt: %v", err)
		}
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		res, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("retry Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.SpoolPending != 0 {
			t.Fatalf("retry result = %+v, want drained spool=0", res)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("outbox incomplete and retry", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		sendStarted := make(chan struct{})
		releaseSend := make(chan struct{})
		box := newFileOutbox(t, ctx, fileoutbox.Config{
			Send: func(context.Context, effect.Effect) error {
				close(sendStarted)
				<-releaseSend
				return nil
			},
		})
		ob := &observingOutbox{Outbox: box, waitStarted: make(chan struct{})}
		src := mock.NewSource(testAccount)
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       obs,
			Outbox:      ob,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID: "eff-" + e.DedupKey, DedupKey: "eff-" + e.DedupKey, ShardKey: "s",
					Action: effect.ActionSend, Chat: e.Chat,
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "reply"}}},
				})
			}),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(deliveryJSON("r-outbox", "chat-o", "/ping")) {
			t.Fatal("Push failed")
		}
		recvWithin(t, sendStarted, "outbox send blocked")
		if got := recvWithin(t, obs.committed, "spool commit"); got != "r-outbox" {
			t.Fatalf("committed = %q, want r-outbox", got)
		}
		drainCtx, cancelDrain := context.WithCancel(ctx)
		done := make(chan struct {
			res runtime.DrainResult
			err error
		}, 1)
		go func() {
			res, err := rt.Drain(drainCtx)
			done <- struct {
				res runtime.DrainResult
				err error
			}{res, err}
		}()
		recvWithin(t, ob.waitStarted, "outbox WaitIdle reached")
		cancelDrain()
		out := recvWithin(t, done, "outbox drain incomplete")
		var incomplete *runtime.DrainIncompleteError
		if !errors.As(out.err, &incomplete) || incomplete.Stage != runtime.DrainStageOutbox ||
			!errors.Is(out.err, runtime.ErrDrainIncomplete) || !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Drain error = %v, want ErrDrainIncomplete stage=outbox", out.err)
		}
		if out.res.OutboxPending != 1 {
			t.Fatalf("incomplete outbox pending = %d, want 1", out.res.OutboxPending)
		}
		close(releaseSend)
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		res, err := rt.Drain(retryCtx)
		if err != nil {
			t.Fatalf("retry Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.OutboxPending != 0 {
			t.Fatalf("retry result = %+v, want drained outbox=0", res)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("outbox without IdleWaiter completes", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		inner, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
			Workers: 1,
			Send:    func(context.Context, effect.Effect) error { return nil },
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		noIdle := &noIdleOutbox{inner: inner}
		src := mock.NewSource(testAccount)
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       pipelineCodec{account: testAccount},
			Spool:       obs,
			Outbox:      noIdle,
			CloseOutbox: true,
			Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(deliveryJSON("r-noidle", "chat-n", "/ping")) {
			t.Fatal("Push failed")
		}
		recvWithin(t, obs.committed, "no-idle commit")
		res, err := rt.Drain(ctx)
		if err != nil {
			t.Fatalf("Drain without IdleWaiter: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.SpoolPending != 0 || res.OutboxPending != 0 {
			t.Fatalf("Drain result = %+v, want drained with zero pending", res)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if !noIdle.closed.Load() {
			t.Fatal("Stop must close outbox wrapper")
		}
		if err := inner.Enqueue(ctx, validEffect("after-close")); !errors.Is(err, effect.ErrOutboxClosed) {
			t.Fatalf("inner outbox Enqueue after Stop = %v, want ErrOutboxClosed", err)
		}
	})
}

type ackSource struct {
	*mock.Source
	acker *testAcker
}

func (s *ackSource) AckInteraction(ctx context.Context, ev event.Event) error {
	return s.acker.ack(ctx, ev)
}

type testAcker struct {
	acked     chan struct{}
	started   chan struct{}
	release   chan struct{}
	closeOnce sync.Once
	seen      atomic.Int32
	ignoreCtx bool
}

func newTestAcker() *testAcker {
	return &testAcker{
		acked:   make(chan struct{}),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (a *testAcker) ack(ctx context.Context, _ event.Event) error {
	a.startedOnce()
	a.seen.Add(1)
	if a.ignoreCtx {
		<-a.release
	} else {
		select {
		case <-a.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	a.closeOnce.Do(func() { close(a.acked) })
	return nil
}

func (a *testAcker) startedOnce() {
	select {
	case <-a.started:
	default:
		close(a.started)
	}
}

type nackSignalSource struct {
	*mock.Source
	nacked chan transport.Receipt
}

func (s *nackSignalSource) Nack(ctx context.Context, receipt transport.Receipt, err error) error {
	err = s.Source.Nack(ctx, receipt, err)
	select {
	case s.nacked <- receipt:
	default:
	}
	return err
}

type interactionPayload struct {
	Chat string `json:"chat"`
	Text string `json:"text"`
	Kind string `json:"kind"`
}

type interactionCodec struct {
	account identity.AccountRef
}

func (c interactionCodec) Decode(d transport.Delivery) (event.Event, error) {
	var p interactionPayload
	if err := jsonx.Unmarshal(d.Raw.Payload, &p); err != nil {
		return event.Event{}, err
	}
	kind := event.KindGroupMessage
	if p.Kind != "" {
		kind = event.Kind(p.Kind)
	}
	return event.Event{
		Schema: event.SchemaVersion, ID: string(d.Receipt), DedupKey: string(d.Receipt),
		Kind: kind, Tenant: c.account.Tenant, Platform: c.account.Platform, Account: c.account.Account,
		OccurredAt: testNow, ReceivedAt: testNow,
		Chat: event.Chat{ID: p.Chat}, Sender: event.User{ID: "u"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: p.Text}},
	}, nil
}

func (c interactionCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	raw, err := jsonx.Marshal(map[string]string{"text": e.Message.Segments[0].Text})
	if err != nil {
		return transport.RawCommand{}, err
	}
	return transport.RawCommand{Account: c.account, ChatID: e.Chat.ID, Payload: raw, Headers: map[string]string{"dedup_key": e.DedupKey}}, nil
}

func interactionDelivery(receipt, chat, kind, text string) transport.Delivery {
	raw, _ := jsonx.Marshal(interactionPayload{Chat: chat, Text: text, Kind: kind})
	return transport.Delivery{Receipt: transport.Receipt(receipt), Raw: transport.RawEvent{Payload: raw}, ReceivedAt: testNow}
}

// TestRuntimeInteractionAckQoSAndDrainOrdering verifies interaction ACK before
// handler, ACK timeout non-blocking behavior, daily-quota reject QoS, and
// deterministic Drain effect ordering with real WAL/file outbox components.
func TestRuntimeInteractionAckQoSAndDrainOrdering(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("interaction ACK before handler and drain ordering", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		acker := newTestAcker()
		close(acker.release) // ACK succeeds immediately after release closed
		src := &ackSource{Source: mock.NewSource(testAccount), acker: acker}
		sink := newRecordingSink(8)
		codec := interactionCodec{account: testAccount}
		box := newFileOutbox(t, ctx, fileoutbox.Config{
			Send: func(ctx context.Context, e effect.Effect) error {
				cmd, err := codec.Encode(e)
				if err != nil {
					return err
				}
				_, err = sink.Send(ctx, cmd)
				return err
			},
		})
		handled := make(chan event.Event, 4)
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       codec,
			Spool:       obs,
			Outbox:      box,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				if e.Kind == event.KindInteraction {
					select {
					case <-acker.acked:
					default:
						return errors.New("interaction handler ran before ACK")
					}
				}
				handled <- e
				return rt.Emit(ctx, effect.Effect{
					ID: "eff-" + e.DedupKey, DedupKey: "eff-" + e.DedupKey, ShardKey: "order",
					Action: effect.ActionSend, Chat: e.Chat,
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "reply:" + e.DedupKey}}},
				})
			}),
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		for i := range 3 {
			kind := event.KindGroupMessage
			if i == 0 {
				kind = event.KindInteraction
			}
			if !src.Push(interactionDelivery(string(rune('a'+i)), "chat-order", string(kind), "x")) {
				t.Fatalf("Push %d failed", i)
			}
		}
		for i := range 3 {
			got := recvWithin(t, handled, "handler event")
			_ = got
			cmd := recvWithin(t, sink.sent, "ordered effect")
			if payload := commandPayload(t, cmd); payload.Text != "reply:"+string(rune('a'+i)) {
				t.Fatalf("effect[%d] = %+v, want reply:%c", i, payload, 'a'+i)
			}
		}
		if acker.seen.Load() != 1 {
			t.Fatalf("acker calls = %d, want 1 (only interaction kind)", acker.seen.Load())
		}
		res, err := rt.Drain(ctx)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if res.Phase != runtime.DrainPhaseDrained || res.SpoolPending != 0 || res.OutboxPending != 0 {
			t.Fatalf("Drain result = %+v", res)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("ACK timeout does not block handler", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		acker := newTestAcker()
		acker.ignoreCtx = true
		src := &ackSource{Source: mock.NewSource(testAccount), acker: acker}
		errs := make(chan error, 4)
		handled := make(chan struct{})
		box := newFileOutbox(t, ctx, fileoutbox.Config{Send: func(context.Context, effect.Effect) error { return nil }})
		rt, err := runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       interactionCodec{account: testAccount},
			Spool:       w,
			Outbox:      box,
			CloseOutbox: true,
			AckTimeout:  30 * time.Millisecond,
			Handler: runtime.HandlerFunc(func(context.Context, event.Event) error {
				close(handled)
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
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(interactionDelivery("ack-timeout", "chat-ack", string(event.KindInteraction), "x")) {
			t.Fatal("Push failed")
		}
		recvWithin(t, handled, "handler runs despite slow ACK")
		recvWithin(t, errs, "ACK timeout error")
		close(acker.release)
		recvWithin(t, acker.acked, "slow ACK completed")
		if _, err := rt.Drain(ctx); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("QoS daily quota reject deterministic", func(t *testing.T) {
		w, err := wal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		t.Cleanup(func() { _ = w.Close() })
		obs := newObservingSpool(w)
		fixedNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		limiter, err := qos.NewLimiter(qos.Config{DailyQuota: 1}, qos.WithClock(func() time.Time { return fixedNow }))
		if err != nil {
			t.Fatalf("qos.NewLimiter: %v", err)
		}
		src := &nackSignalSource{Source: mock.NewSource(testAccount), nacked: make(chan transport.Receipt, 4)}
		sink := newRecordingSink(4)
		codec := pipelineCodec{account: testAccount}
		box := newFileOutbox(t, ctx, fileoutbox.Config{
			Send: func(ctx context.Context, e effect.Effect) error {
				cmd, err := codec.Encode(e)
				if err != nil {
					return err
				}
				_, err = sink.Send(ctx, cmd)
				return err
			},
		})
		quotaErrs := make(chan error, 4)
		var rt *runtime.Runtime
		rt, err = runtime.New(runtime.Config{
			Account:     testAccount,
			Sources:     []transport.Source{src},
			Codec:       codec,
			Spool:       obs,
			Outbox:      box,
			CloseOutbox: true,
			Handler: runtime.HandlerFunc(func(ctx context.Context, e event.Event) error {
				return rt.Emit(ctx, effect.Effect{
					ID: "eff-" + e.DedupKey, DedupKey: "eff-" + e.DedupKey, ShardKey: "s",
					Action: effect.ActionSend, Chat: e.Chat,
					Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ok"}}},
				})
			}),
			Quota:     limiter,
			QuotaMode: qos.OverQuotaReject,
			OnError: func(err error) {
				if errors.Is(err, qos.ErrQuotaExceeded) {
					quotaErrs <- err
				}
			},
		})
		if err != nil {
			_ = box.Close(ctx)
			t.Fatalf("runtime.New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			_ = box.Close(ctx)
			t.Fatalf("Start: %v", err)
		}
		if !src.Push(deliveryJSON("q1", "chat-q", "/ping")) || !src.Push(deliveryJSON("q2", "chat-q", "/ping")) {
			t.Fatal("Push failed")
		}
		cmd := recvWithin(t, sink.sent, "first allowed effect")
		if payload := commandPayload(t, cmd); payload.Text != "ok" {
			t.Fatalf("effect = %+v", payload)
		}
		if got := recvWithin(t, obs.committed, "q1 commit"); got != "q1" {
			t.Fatalf("committed = %q, want q1", got)
		}
		if got := recvWithin(t, src.nacked, "quota Nack"); got != "q2" {
			t.Fatalf("nacked receipt = %q, want q2", got)
		}
		if err := recvWithin(t, quotaErrs, "quota error"); !errors.Is(err, qos.ErrQuotaExceeded) {
			t.Fatalf("quota error = %v, want ErrQuotaExceeded", err)
		}
		status := rt.QoSStatus()
		if !status.QuotaEnabled || status.DailyQuota != 1 || status.DailyUsed != 1 ||
			status.Throttled != 1 || status.ThrottledByReason["daily_quota"] != 1 {
			t.Fatalf("QoS status = %+v", status)
		}
		if sink.count() != 1 {
			t.Fatalf("sink sends = %d, want 1", sink.count())
		}
		if stats := w.Stats(); stats.Pending != 0 || stats.Committed != 1 {
			t.Fatalf("wal stats = %+v, want q1 committed and q2 rejected before append (pending=0)", stats)
		}
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}
