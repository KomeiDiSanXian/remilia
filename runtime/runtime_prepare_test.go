package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type fakeLifecycle struct {
	prepares, activates, stops atomic.Int32
}

func (f *fakeLifecycle) Prepare(context.Context) error {
	f.prepares.Add(1)
	return nil
}
func (f *fakeLifecycle) Activate(context.Context) error {
	f.activates.Add(1)
	return nil
}
func (f *fakeLifecycle) Stop(context.Context) error {
	f.stops.Add(1)
	return nil
}

type countingSource struct {
	connects, recvs, closes atomic.Int32
}

func (s *countingSource) Identity() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
}
func (s *countingSource) Connect(context.Context) error {
	s.connects.Add(1)
	return nil
}
func (s *countingSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	s.recvs.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}
func (s *countingSource) Ack(context.Context, transport.Receipt) error         { return nil }
func (s *countingSource) Nack(context.Context, transport.Receipt, error) error { return nil }
func (s *countingSource) Shard() (int, int, bool)                              { return 0, 1, false }
func (s *countingSource) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

type countingSpool struct {
	*spool.Memory
	replays atomic.Int32
}

func (s *countingSpool) Replay(ctx context.Context) (<-chan transport.Delivery, error) {
	s.replays.Add(1)
	return s.Memory.Replay(ctx)
}

type countingOutbox struct {
	starts, enqueues, closes atomic.Int32
}

func (o *countingOutbox) Enqueue(context.Context, effect.Effect) error {
	o.enqueues.Add(1)
	return nil
}
func (o *countingOutbox) Start(context.Context) error {
	o.starts.Add(1)
	return nil
}
func (o *countingOutbox) SetEpoch(uint64) {}
func (o *countingOutbox) Close(context.Context) error {
	o.closes.Add(1)
	return nil
}

func TestRuntimePrepareHasNoSideEffects(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &countingSource{}
	sp := &countingSpool{Memory: spool.NewMemory()}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		Outbox:      box,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Lifecycle:   lc,
		CloseOutbox: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !rt.Prepared() || rt.Ready() {
		t.Fatalf("prepared=%v ready=%v", rt.Prepared(), rt.Ready())
	}
	if lc.prepares.Load() != 1 || lc.activates.Load() != 0 || lc.stops.Load() != 0 {
		t.Fatalf("lifecycle = %d/%d/%d", lc.prepares.Load(), lc.activates.Load(), lc.stops.Load())
	}
	if src.connects.Load() != 0 || box.starts.Load() != 0 || sp.replays.Load() != 0 || box.enqueues.Load() != 0 {
		t.Fatalf("side effects: connect=%d start=%d replay=%d enqueue=%d",
			src.connects.Load(), box.starts.Load(), sp.replays.Load(), box.enqueues.Load())
	}
	if err := rt.Emit(context.Background(), effect.Effect{DedupKey: "e", ShardKey: "s"}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("Emit before Activate = %v, want ErrNotActive", err)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop prepared: %v", err)
	}
	if lc.stops.Load() != 1 || box.closes.Load() != 1 {
		t.Fatalf("cleanup lifecycle stop=%d outbox close=%d", lc.stops.Load(), box.closes.Load())
	}
}

func TestRuntimeActivateAfterPrepare(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &countingSource{}
	sp := &countingSpool{Memory: spool.NewMemory()}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       sp,
		Outbox:      box,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Lifecycle:   lc,
		CloseOutbox: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !rt.Ready() || src.connects.Load() != 1 || box.starts.Load() != 1 || sp.replays.Load() != 1 || lc.activates.Load() != 1 {
		t.Fatalf("activate: ready=%v connect=%d start=%d replay=%d activate=%d", rt.Ready(), src.connects.Load(), box.starts.Load(), sp.replays.Load(), lc.activates.Load())
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if lc.stops.Load() != 1 || box.closes.Load() != 1 || src.closes.Load() != 1 {
		t.Fatalf("stop: lifecycle=%d outbox=%d source=%d", lc.stops.Load(), box.closes.Load(), src.closes.Load())
	}
}

func TestManagerStandbyPrepareReusesRuntime(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "prepared"}
	leases := lease.NewMemory()
	defer leases.Close()
	key := "account/" + account.Key()
	held, err := leases.Acquire(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("hold lease: %v", err)
	}
	var factoryCalls atomic.Int32
	var lc fakeLifecycle
	factory := func(account identity.AccountRef) (*Runtime, error) {
		factoryCalls.Add(1)
		return New(Config{
			Account:     account,
			Sources:     []transport.Source{&countingSource{}},
			Codec:       testCodec{},
			Spool:       spool.NewMemory(),
			Outbox:      &countingOutbox{},
			Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
			Lifecycle:   &lc,
			CloseOutbox: true,
		})
	}
	m, err := NewAccountManager(ManagerConfig{
		Leases:         leases,
		LeaseTTL:       time.Minute,
		RenewInterval:  30 * time.Second,
		StandbyPrepare: true,
		NewRuntime:     factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Prepare(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if factoryCalls.Load() != 1 || lc.prepares.Load() != 1 || lc.activates.Load() != 0 {
		t.Fatalf("prepare: factory=%d prepare=%d activate=%d", factoryCalls.Load(), lc.prepares.Load(), lc.activates.Load())
	}
	status := m.Status()
	if len(status) != 1 || !status[0].Prepared || status[0].Owned {
		t.Fatalf("status = %+v", status)
	}
	if err := leases.Release(ctx, held); err != nil {
		t.Fatalf("release held: %v", err)
	}
	if err := m.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if factoryCalls.Load() != 1 || lc.activates.Load() != 1 || len(m.Accounts()) != 1 {
		t.Fatalf("takeover: factory=%d activate=%d accounts=%d", factoryCalls.Load(), lc.activates.Load(), len(m.Accounts()))
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if lc.stops.Load() != 1 {
		t.Fatalf("lifecycle stops = %d", lc.stops.Load())
	}
}
