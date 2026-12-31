package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type managerManualTicker struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newManagerManualTicker() *managerManualTicker {
	return &managerManualTicker{ticks: make(chan time.Time, 16), stopped: make(chan struct{})}
}

func (t *managerManualTicker) source(time.Duration) (<-chan time.Time, func()) {
	return t.ticks, func() { t.once.Do(func() { close(t.stopped) }) }
}

func (t *managerManualTicker) Tick() { t.ticks <- time.Time{} }

func (t *managerManualTicker) Stopped() <-chan struct{} { return t.stopped }

func waitManagerSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

type commandCodec struct{}

func (commandCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       "e1",
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-1"},
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Seq:      d.Seq,
		Segments: []event.Segment{{Type: event.SegmentText, Text: "ping"}},
	}, nil
}

func (commandCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{ChatID: e.Chat.ID}, nil
}

// captureCodec 记录 Encode 收到的效果，用于验证 Runtime.Emit 的入队前处理。
type captureCodec struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (c *captureCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{DedupKey: string(d.Receipt), Chat: event.Chat{ID: "c"}, Seq: d.Seq}, nil
}

func (c *captureCodec) Encode(e effect.Effect) (transport.RawCommand, error) {
	c.mu.Lock()
	c.effects = append(c.effects, e)
	c.mu.Unlock()
	return transport.RawCommand{}, nil
}

// captureSink 接受任意出站命令，供无 outbox 的 Runtime.Emit 路径使用。
type captureSink struct{}

func (captureSink) Send(context.Context, transport.RawCommand) (transport.Receipt, error) {
	return "ok", nil
}
func (captureSink) Limits() transport.RateLimits { return transport.RateLimits{} }

type testCodec struct{}

func (testCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		DedupKey: string(d.Receipt),
		Chat:     event.Chat{ID: string(d.Raw.Payload)},
		Seq:      d.Seq,
	}, nil
}

func (testCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

func testRuntime(t *testing.T, account identity.AccountRef, src transport.Source, handler Handler) (*Runtime, *spool.Memory) {
	t.Helper()
	s := spool.NewMemory()
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   s,
		Handler: handler,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rt, s
}

// TestRuntimeIngestAndCommit 迁移到 synctest（#729）：用 Wait 等待 spool 提交，
// 不再用 time.Sleep 轮询。
func TestRuntimeIngestAndCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		done := make(chan event.Event, 1)
		rt, s := testRuntime(t, account, src, HandlerFunc(func(_ context.Context, e event.Event) error {
			done <- e
			return nil
		}))
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		if !src.Push(transport.Delivery{
			Receipt: "r1",
			Raw:     transport.RawEvent{Payload: []byte("chat-1")},
		}) {
			t.Fatal("Push failed")
		}
		select {
		case e := <-done:
			if e.Chat.ID != "chat-1" || e.DedupKey != "r1" {
				t.Fatalf("unexpected event: %+v", e)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for handler")
		}
		synctest.Wait()
		stats := s.Stats()
		if stats.Committed != 1 {
			t.Fatalf("spool not committed: %+v", stats)
		}
	})
}

// TestRuntimeEngineOutbox 迁移到 synctest（#729）：用 Wait 等待 outbox 与统计
// 落定，移除真实时间轮询。
func TestRuntimeEngineOutbox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		eng := engine.New()
		eng.OnCommand(event.KindGroupMessage, "ping").ID("test/ping").Handle(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
		})
		got := make(chan effect.Effect, 1)
		outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
			Workers: 1,
			Send: func(_ context.Context, e effect.Effect) error {
				got <- e
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		defer func() { _ = outbox.Close(context.Background()) }()
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   commandCodec{},
			Spool:   spool.NewMemory(),
			Outbox:  outbox,
			Handler: eng,
			Epoch:   9,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = rt.Stop(ctx) }()
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("ping")}}) {
			t.Fatal("Push failed")
		}
		synctest.Wait()
		select {
		case e := <-got:
			if e.ReplyTo != "r1" || e.Seq != 1 {
				t.Fatalf("unexpected effect: %+v", e)
			}
			if e.Epoch != 9 {
				t.Fatalf("effect epoch = %d, want 9", e.Epoch)
			}
		default:
			t.Fatal("timed out waiting for outbox effect")
		}
		stats := rt.Stats()
		if stats.Ingested != 1 || stats.Handled != 1 || stats.Effects != 1 {
			t.Fatalf("runtime stats = %+v", stats)
		}
	})
}

type observingDedup struct {
	*state.MemoryDedup
	claims chan bool
}

func (d *observingDedup) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	ok, err := d.MemoryDedup.Claim(ctx, key, ttl)
	if err == nil {
		d.claims <- ok
	}
	return ok, err
}

func (d *observingDedup) ClaimStatus(ctx context.Context, key string, ttl time.Duration) (state.ClaimResult, error) {
	result, err := d.MemoryDedup.ClaimStatus(ctx, key, ttl)
	if err == nil {
		d.claims <- result.Acquired
	}
	return result, err
}

func TestRuntimeDedupClaim(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	s := spool.NewMemory()
	if _, err := s.Append(ctx, transport.Delivery{
		Receipt: "r1",
		Raw:     transport.RawEvent{Payload: []byte("chat-1")},
	}); err != nil {
		t.Fatalf("seed Append: %v", err)
	}
	var calls int
	var mu sync.Mutex
	handled := make(chan struct{}, 2)
	dedup := &observingDedup{MemoryDedup: state.NewMemoryDedup(), claims: make(chan bool, 4)}
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   testCodec{},
		Spool:   s,
		Handler: HandlerFunc(func(context.Context, event.Event) error {
			mu.Lock()
			calls++
			mu.Unlock()
			handled <- struct{}{}
			return nil
		}),
		Dedup:         dedup,
		Epoch:         1,
		ReplayOnStart: new(true),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(ctx)
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not run (deadlock guard)")
	}
	select {
	case ok := <-dedup.claims:
		if !ok {
			t.Fatal("first claim was rejected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first claim missing")
	}
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("duplicate Push failed")
	}
	select {
	case ok := <-dedup.claims:
		if ok {
			t.Fatal("duplicate claim unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate delivery was not claimed (deadlock guard)")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("duplicate delivery processed: calls=%d, want 1", calls)
	}
}

func TestAccountManagerLifecycle(t *testing.T) {
	ctx := context.Background()
	leases := lease.NewMemory()
	defer leases.Close()
	accounts := []identity.AccountRef{
		{Tenant: "t", Platform: "p", Account: "a"},
		{Tenant: "t", Platform: "p", Account: "b"},
	}
	factory := func(account identity.AccountRef) (*Runtime, error) {
		src := mock.NewSource(account)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
		return rt, err
	}
	m, err := NewAccountManager(ManagerConfig{Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Start(ctx, accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := len(m.Accounts()); got != 2 {
		t.Fatalf("Accounts = %d, want 2", got)
	}
	statuses := m.Status()
	if len(statuses) != 2 || statuses[0].Account.Account != "a" || statuses[0].Epoch == 0 || statuses[0].Owner == "" {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
	if !statuses[0].Owned {
		t.Fatalf("owned account should be marked owned: %+v", statuses[0])
	}
	if statuses[0].LeaseExpires.IsZero() {
		t.Fatalf("missing lease expiry: %+v", statuses[0])
	}
	if !statuses[0].Ready {
		t.Fatalf("account should be ready: %+v", statuses[0])
	}

	m2, err := NewAccountManager(ManagerConfig{Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("NewAccountManager 2: %v", err)
	}
	if err := m2.Start(ctx, accounts); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	if got := len(m2.Accounts()); got != 0 {
		t.Fatalf("second manager accounts = %d, want 0", got)
	}
	standby := m2.Status()
	if len(standby) != 2 || standby[0].Owned || standby[0].Ready {
		t.Fatalf("standby status = %+v", standby)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := m2.Start(ctx, accounts); err != nil {
		t.Fatalf("Start 2 after release: %v", err)
	}
	if got := len(m2.Accounts()); got != 2 {
		t.Fatalf("second manager accounts after release = %d, want 2", got)
	}
	if err := m2.Stop(ctx); err != nil {
		t.Fatalf("Stop 2: %v", err)
	}
}

type failRenewLease struct {
	renewCalls chan struct{}
}

func (failRenewLease) Acquire(_ context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	return lease.Lease{Key: key, Owner: "o", Epoch: 1, Expires: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Add(ttl)}, nil
}
func (l failRenewLease) Renew(context.Context, lease.Lease) error {
	if l.renewCalls != nil {
		select {
		case l.renewCalls <- struct{}{}:
		default:
		}
	}
	return lease.ErrStale
}
func (failRenewLease) Release(context.Context, lease.Lease) error { return nil }
func (failRenewLease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

func TestAccountManagerSelfFenceOnRenewFailure(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	factory := func(account identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	errCh := make(chan error, 1)
	renewCalls := make(chan struct{}, 4)
	renewProcessed := make(chan struct{}, 4)
	ticker := newManagerManualTicker()
	var clockNS atomic.Int64
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clockNS.Store(base.UnixNano())
	now := func() time.Time { return time.Unix(0, clockNS.Load()).UTC() }
	m, err := newAccountManagerWithHooks(ManagerConfig{
		Leases:         failRenewLease{renewCalls: renewCalls},
		LeaseTTL:       30 * time.Millisecond,
		RenewInterval:  5 * time.Millisecond,
		SelfFenceGrace: 10 * time.Millisecond,
		NewRuntime:     factory,
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	}, managerHooks{
		now: now,
		newTicker: func(time.Duration) (<-chan time.Time, func()) {
			return ticker.source(time.Second)
		},
		afterRenewFailure: func() { renewProcessed <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ticker.Tick()
	waitManagerSignal(t, "first renew failure", renewCalls)
	waitManagerSignal(t, "first renew failure processed", renewProcessed)
	ticker.Tick()
	waitManagerSignal(t, "second renew failure", renewCalls)
	waitManagerSignal(t, "second renew failure processed", renewProcessed)
	if got := len(m.Accounts()); got != 1 {
		t.Fatalf("account fenced before grace elapsed: %d", got)
	}
	clockNS.Add(int64(10 * time.Millisecond))
	ticker.Tick()
	waitManagerSignal(t, "renew failure after grace", renewCalls)
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for self-fence (deadlock guard)")
	}
	if got := len(m.Accounts()); got != 0 {
		t.Fatalf("account still owned after self-fence: %d", got)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitManagerSignal(t, "renew ticker stop", ticker.Stopped())
}

type heldOnceLease struct {
	mu  sync.Mutex
	hit bool
}

func (h *heldOnceLease) Acquire(_ context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.hit {
		h.hit = true
		return lease.Lease{}, lease.ErrHeld
	}
	return lease.Lease{Key: key, Owner: "o", Epoch: 1, Expires: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)}, nil
}
func (*heldOnceLease) Renew(context.Context, lease.Lease) error   { return nil }
func (*heldOnceLease) Release(context.Context, lease.Lease) error { return nil }
func (*heldOnceLease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

func TestAccountManagerReconcileTakesHeldAccount(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	factory := func(account identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	m, err := NewAccountManager(ManagerConfig{
		Leases: &heldOnceLease{}, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory,
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := len(m.Accounts()); got != 0 {
		t.Fatalf("Accounts after held = %d, want 0", got)
	}
	if err := m.Reconcile(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := len(m.Accounts()); got != 1 {
		t.Fatalf("Accounts after reconcile = %d, want 1", got)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerRestartAfterStartFailure(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	var calls int
	factory := func(account identity.AccountRef) (*Runtime, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("boom")
		}
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	m, err := NewAccountManager(ManagerConfig{Leases: lease.NewMemory(), LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err == nil {
		t.Fatal("expected first Start to fail")
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if got := len(m.Accounts()); got != 1 {
		t.Fatalf("Accounts = %d, want 1", got)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestRuntimeEpoch(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{mock.NewSource(account)},
		Codec:   testCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Epoch:   3,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if rt.Epoch() != 3 {
		t.Fatalf("Epoch = %d, want 3", rt.Epoch())
	}
	rt.SetEpoch(9)
	if rt.Epoch() != 9 {
		t.Fatalf("Epoch after Set = %d, want 9", rt.Epoch())
	}
}

func TestRuntimeStopIdempotent(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	rt, _ := testRuntime(t, account, src, HandlerFunc(func(context.Context, event.Event) error { return nil }))
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop before Start: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

type starterOutbox struct {
	mu       sync.Mutex
	started  bool
	closed   bool
	epoch    uint64
	startCtx context.Context
}

func (s *starterOutbox) Enqueue(context.Context, effect.Effect) error { return nil }
func (s *starterOutbox) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	s.startCtx = ctx
	return nil
}
func (s *starterOutbox) SetEpoch(epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch = epoch
}
func (s *starterOutbox) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func TestRuntimeStartsAndClosesStarterOutbox(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	outbox := &starterOutbox{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{mock.NewSource(account)},
		Codec:       testCodec{},
		Spool:       spool.NewMemory(),
		Outbox:      outbox,
		Handler:     HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Epoch:       7,
		CloseOutbox: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	outbox.mu.Lock()
	started, epoch := outbox.started, outbox.epoch
	outbox.mu.Unlock()
	if !started || epoch != 7 {
		t.Fatalf("outbox started=%v epoch=%d, want true/7", started, epoch)
	}
	rt.SetEpoch(8)
	outbox.mu.Lock()
	epoch = outbox.epoch
	outbox.mu.Unlock()
	if epoch != 8 {
		t.Fatalf("epoch after SetEpoch = %d, want 8", epoch)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	outbox.mu.Lock()
	closed := outbox.closed
	outbox.mu.Unlock()
	if !closed {
		t.Fatal("outbox was not closed")
	}
}

type transientRenewLease struct {
	failures   atomic.Int32
	renewCalls chan struct{}
}

func (*transientRenewLease) Acquire(_ context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	return lease.Lease{Key: key, Owner: "o", Epoch: 1, Expires: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Add(ttl)}, nil
}
func (l *transientRenewLease) Renew(context.Context, lease.Lease) error {
	if l.renewCalls != nil {
		select {
		case l.renewCalls <- struct{}{}:
		default:
		}
	}
	if l.failures.Add(-1) >= 0 {
		return lease.ErrStale
	}
	return nil
}
func (*transientRenewLease) Release(context.Context, lease.Lease) error { return nil }
func (*transientRenewLease) Watch(context.Context) (<-chan lease.Assignment, error) {
	ch := make(chan lease.Assignment)
	close(ch)
	return ch, nil
}

func TestAccountManagerRenewRecoversWithinGrace(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	renewCalls := make(chan struct{}, 4)
	leases := &transientRenewLease{renewCalls: renewCalls}
	leases.failures.Store(2)
	factory := func(account identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	ticker := newManagerManualTicker()
	var clockNS atomic.Int64
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clockNS.Store(base.UnixNano())
	m, err := newAccountManagerWithHooks(ManagerConfig{
		Leases:         leases,
		LeaseTTL:       time.Second,
		RenewInterval:  10 * time.Millisecond,
		SelfFenceGrace: 500 * time.Millisecond,
		NewRuntime:     factory,
	}, managerHooks{
		now: func() time.Time { return time.Unix(0, clockNS.Load()).UTC() },
		newTicker: func(time.Duration) (<-chan time.Time, func()) {
			return ticker.source(time.Second)
		},
	})
	if err != nil {
		t.Fatalf("NewAccountManager: %v", err)
	}
	if err := m.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i := range 3 {
		if i > 0 {
			clockNS.Add(int64(10 * time.Millisecond))
		}
		ticker.Tick()
		waitManagerSignal(t, "renew attempt", renewCalls)
	}
	if got := len(m.Accounts()); got != 1 {
		t.Fatalf("account was fenced despite grace: %d", got)
	}
	status := m.Status()
	if len(status) != 1 || !status[0].Owned || !status[0].Ready {
		t.Fatalf("status = %+v", status)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestPlannedHandoverCompletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "handover"}
	leases := lease.NewMemory()
	defer leases.Close()
	factory := func(account identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: account,
			Sources: []transport.Source{mock.NewSource(account)},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	m1, err := NewAccountManager(ManagerConfig{Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("m1: %v", err)
	}
	if err := m1.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start m1: %v", err)
	}
	if err := m1.Stop(ctx); err != nil {
		t.Fatalf("Stop m1: %v", err)
	}
	m2, err := NewAccountManager(ManagerConfig{Leases: leases, LeaseTTL: time.Minute, RenewInterval: 30 * time.Second, NewRuntime: factory})
	if err != nil {
		t.Fatalf("m2: %v", err)
	}
	if err := m2.Start(ctx, []identity.AccountRef{account}); err != nil {
		t.Fatalf("Start m2: %v", err)
	}
	if got := len(m2.Accounts()); got != 1 {
		t.Fatalf("m2 owns %d accounts, want 1", got)
	}
	if err := m2.Stop(ctx); err != nil {
		t.Fatalf("Stop m2: %v", err)
	}
}

// TestRuntimeStopDrainsChatsWithEffectsEnabled 覆盖 #262：Stop 必须先排空 chat
// 队列再禁用效果通道；关闭期间 handler 的 Emit 不能返回 ErrNotActive，
// 更不能出现“事件已提交但回复被丢弃”。#729 迁移到 synctest。
func TestRuntimeStopDrainsChatsWithEffectsEnabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := mock.NewSource(account)
		sp := spool.NewMemory()
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		var (
			effectsMu sync.Mutex
			effects   []effect.Effect
		)
		outbox, err := effect.NewMemoryOutbox(ctx, effect.OutboxConfig{
			Workers: 1,
			Send: func(_ context.Context, e effect.Effect) error {
				effectsMu.Lock()
				effects = append(effects, e)
				effectsMu.Unlock()
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewMemoryOutbox: %v", err)
		}
		var rt *Runtime
		rt, err = New(Config{
			Account:     account,
			Sources:     []transport.Source{src},
			Codec:       testCodec{},
			Spool:       sp,
			Outbox:      outbox,
			CloseOutbox: true,
			Handler: HandlerFunc(func(ctx context.Context, e event.Event) error {
				if e.Seq == 1 {
					started <- struct{}{}
					<-release
				}
				// 模拟忽略 Emit 错误的 handler：旧代码会提交事件但丢失回复。
				_ = rt.Emit(ctx, effect.Effect{
					ID:       fmt.Sprintf("eff-%d", e.Seq),
					DedupKey: fmt.Sprintf("eff-%d", e.Seq),
					ShardKey: "s",
					Seq:      e.Seq,
					Chat:     e.Chat,
					Action:   effect.ActionSend,
				})
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			releaseHandler()
			_ = rt.Stop(context.Background())
		}()
		if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push r1 failed")
		}
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("first handler did not start")
		}
		// 第二个事件进入同一 chat 的队列，等待 Stop 期间被排空。
		if !src.Push(transport.Delivery{Receipt: "r2", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
			t.Fatal("Push r2 failed")
		}
		synctest.Wait()
		if got := rt.Stats().Dispatched; got != 2 {
			t.Fatalf("events not dispatched: %+v", rt.Stats())
		}

		stopDone := make(chan error, 1)
		go func() { stopDone <- rt.Stop(context.Background()) }()
		synctest.Wait()
		if rt.Ready() {
			t.Fatal("runtime still reports ready while stopping")
		}
		// Stop 已经进入关闭流程，此时才释放阻塞的 handler。
		releaseHandler()
		select {
		case err := <-stopDone:
			if err != nil {
				t.Fatalf("Stop: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Stop did not finish")
		}

		if stats := sp.Stats(); stats.Committed != 2 || stats.Pending != 0 {
			t.Fatalf("spool stats = %+v, want committed=2 pending=0", stats)
		}
		effectsMu.Lock()
		got := append([]effect.Effect(nil), effects...)
		effectsMu.Unlock()
		if len(got) != 2 {
			t.Fatalf("outbox effects = %d, want 2 (both queued events must reply)", len(got))
		}
		if got[0].Seq != 1 || got[1].Seq != 2 {
			t.Fatalf("effect seqs = %d/%d, want 1/2", got[0].Seq, got[1].Seq)
		}
		if stats := rt.Stats(); stats.Effects != 2 {
			t.Fatalf("runtime effects = %d, want 2", stats.Effects)
		}
	})
}

// failingOutbox 模拟效果入队失败。
type failingOutbox struct {
	err   error
	calls atomic.Int32
}

func (o *failingOutbox) Enqueue(context.Context, effect.Effect) error {
	o.calls.Add(1)
	return o.err
}
func (o *failingOutbox) Close(context.Context) error { return nil }

// emitFailCodec 把 delivery 解码成可被 engine 匹配的群消息。
type emitFailCodec struct{}

func (emitFailCodec) Decode(d transport.Delivery) (event.Event, error) {
	return event.Event{
		ID:       "e1",
		DedupKey: string(d.Receipt),
		Kind:     event.KindGroupMessage,
		Chat:     event.Chat{ID: "chat-1"},
		Seq:      d.Seq,
	}, nil
}

func (emitFailCodec) Encode(effect.Effect) (transport.RawCommand, error) {
	return transport.RawCommand{}, nil
}

// TestRuntimeEmitFailureDoesNotCommit 覆盖 #262：handler 忽略 Emit 错误时，
// 事件也不能提交，必须按 handler 失败重放/进 DLQ。
func TestRuntimeEmitFailureDoesNotCommit(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	sp := spool.NewMemory()
	outbox := &failingOutbox{err: errors.New("outbox down")}
	dead := make(chan error, 1)
	eng := engine.New()
	eng.On(event.KindGroupMessage).ID("fail/emit").Handle(func(c *engine.Context) error {
		_ = c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
		return nil
	})
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   emitFailCodec{},
		Spool:   sp,
		Outbox:  outbox,
		Handler: eng,
		DeadLetter: func(_ context.Context, _ event.Event, err error) error {
			dead <- err
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(context.Background())
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push failed")
	}
	select {
	case err := <-dead:
		if !strings.Contains(err.Error(), "emit") {
			t.Fatalf("dead-letter error = %v, want emit failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("emit failure was not reported as a handler failure")
	}
	if stats := sp.Stats(); stats.Committed != 0 || stats.Pending != 1 {
		t.Fatalf("spool stats = %+v, want committed=0 pending=1", stats)
	}
	if outbox.calls.Load() != 1 {
		t.Fatalf("outbox calls = %d, want 1", outbox.calls.Load())
	}
}

// TestRuntimeCommitsSpoolAfterCaptureFailure 覆盖 #346：观测型插件的归档/
// 捕获 handler 遇到存储故障时已记录错误并返回 nil，runtime 必须提交 spool，
// 不能把事件送入 DLQ 或阻止命令执行。
func TestRuntimeCommitsSpoolAfterCaptureFailure(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	dir := filepath.Join(t.TempDir(), "messages")
	reg := plugin.NewRegistry()
	if err := reg.Register(messagelog.New); err != nil {
		t.Fatalf("Register messagelog: %v", err)
	}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State:  state.NewMemory(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config: map[string]map[string]any{"messagelog": {"dir": dir}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start host: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	src := mock.NewSource(account)
	sp := spool.NewMemory()
	dead := make(chan error, 1)
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   emitFailCodec{},
		Spool:   sp,
		Handler: eng,
		DeadLetter: func(_ context.Context, _ event.Event, err error) error {
			select {
			case dead <- err:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start runtime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	// 让 JSONL 归档目录在运行期失效，模拟磁盘/挂载故障导致 capture 写入失败。
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove messages dir: %v", err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("replace dir with file: %v", err)
	}
	if !src.Push(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte("chat-1")}}) {
		t.Fatal("Push failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-dead:
			t.Fatalf("capture failure routed to DLQ: %v", err)
		default:
		}
		stats := sp.Stats()
		if stats.Committed == 1 && stats.Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("spool not committed after capture failure: spool=%+v runtime=%+v", stats, rt.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := rt.Stats(); got.Handled != 1 || got.HandlerErrors != 0 {
		t.Fatalf("runtime stats = %+v, want handled=1 handler_errors=0", got)
	}
	select {
	case err := <-dead:
		t.Fatalf("capture failure routed to DLQ: %v", err)
	default:
	}
}

// TestRuntimeEmitAddsMarkdownTextFallback 覆盖 #183：Runtime.Emit 在入队前
// 把 Markdown 投影为纯文本段，不认识 Markdown 的适配器不会收到空正文。
func TestRuntimeEmitAddsMarkdownTextFallback(t *testing.T) {
	ctx := context.Background()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	codec := &captureCodec{}
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{src},
		Codec:   codec,
		Sink:    captureSink{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rt.Stop(context.Background())
	if err := rt.Emit(ctx, effect.Effect{
		DedupKey: "d1",
		ShardKey: "s1",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat-1"},
		Message:  effect.Message{Markdown: "# 标题\n**正文**"},
	}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	codec.mu.Lock()
	defer codec.mu.Unlock()
	if len(codec.effects) != 1 {
		t.Fatalf("encoded effects = %d, want 1", len(codec.effects))
	}
	segs := codec.effects[0].Message.Segments
	if len(segs) != 1 || segs[0].Type != event.SegmentText || segs[0].Text != "标题\n正文" {
		t.Fatalf("fallback segments = %+v", segs)
	}
}

// errorSource 在 Recv 时返回固定错误，用于模拟 source 死亡。
type errorSource struct {
	ref identity.AccountRef
	err error
}

func (s *errorSource) Identity() identity.AccountRef                      { return s.ref }
func (s *errorSource) Connect(context.Context) error                      { return nil }
func (s *errorSource) Recv(context.Context) ([]transport.Delivery, error) { return nil, s.err }
func (s *errorSource) Ack(context.Context, transport.Receipt) error       { return nil }
func (s *errorSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *errorSource) Shard() (int, int, bool)     { return 0, 1, false }
func (s *errorSource) Close(context.Context) error { return nil }

// TestRuntimeSourceRecvErrorMarksNotReady 覆盖 #267：source 因 Recv 错误退出后，
// Ready()/readyz 必须变为 false，并暴露最后一次错误。#729 迁移到 synctest。
func TestRuntimeSourceRecvErrorMarksNotReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
		src := &errorSource{ref: account, err: errors.New("source boom")}
		errCh := make(chan error, 1)
		rt, err := New(Config{
			Account: account,
			Sources: []transport.Source{src},
			Codec:   testCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
			OnError: func(err error) {
				select {
				case errCh <- err:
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
		defer func() { _ = rt.Stop(context.Background()) }()
		synctest.Wait()
		select {
		case <-errCh:
		default:
			t.Fatal("source recv error was not reported")
		}
		if rt.Ready() {
			t.Fatal("runtime still reports ready after source death")
		}
		health := rt.Health()
		if health.Ready || health.Reason == "" || !strings.Contains(health.LastError, "source boom") {
			t.Fatalf("health = %+v, want unready with source boom", health)
		}
		if health.SourceErrors == 0 {
			t.Fatalf("source errors = %d, want >= 1", health.SourceErrors)
		}
	})
}

type activateCtxLifecycle struct {
	fakeLifecycle
	mu          sync.Mutex
	activateCtx context.Context
}

func (l *activateCtxLifecycle) Activate(ctx context.Context) error {
	l.mu.Lock()
	l.activateCtx = ctx
	l.mu.Unlock()
	return l.fakeLifecycle.Activate(ctx)
}

func (l *activateCtxLifecycle) context() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.activateCtx
}

// TestRuntimeStartContextCancelDoesNotStopIngestion 覆盖 #267/#534：Start 调用方
// ctx 只在启动阶段生效；运行开始后取消调用方 ctx 不能停止 source/dispatch/chat、
// Starter outbox 或 lifecycle，事件仍必须被接收并处理，只有显式 Stop/Drain 才
// 取消运行期 lifetime 并让 Ready() 变为 false。
// 旧实现把 sourceCtx/chatCtx 直接派生自调用方 ctx，且把原始 ctx 传给 outbox
// Starter 与 Lifecycle.Activate，取消后入口/outbox worker 静默停止而 Ready 仍为 true。
func TestRuntimeStartContextCancelDoesNotStopIngestion(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := mock.NewSource(account)
	outbox := &starterOutbox{}
	lifecycle := &activateCtxLifecycle{}
	handled := make(chan event.Event, 1)
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
		Spool:       spool.NewMemory(),
		Outbox:      outbox,
		Lifecycle:   lifecycle,
		CloseOutbox: true,
		Handler: HandlerFunc(func(_ context.Context, e event.Event) error {
			handled <- e
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startCtx, cancel := context.WithCancel(context.Background())
	if err := rt.Start(startCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})
	outbox.mu.Lock()
	outboxStartCtx := outbox.startCtx
	outbox.mu.Unlock()
	lifecycleCtx := lifecycle.context()
	if outboxStartCtx == nil || lifecycleCtx == nil {
		t.Fatalf("start contexts not captured: outbox=%v lifecycle=%v", outboxStartCtx, lifecycleCtx)
	}
	if !rt.Ready() {
		t.Fatal("runtime should be ready after Start")
	}
	cancel()
	if err := outboxStartCtx.Err(); err != nil {
		t.Fatalf("outbox Start ctx canceled by caller startup ctx: %v", err)
	}
	if err := lifecycleCtx.Err(); err != nil {
		t.Fatalf("Lifecycle.Activate ctx canceled by caller startup ctx: %v", err)
	}
	if !src.Push(transport.Delivery{
		Receipt: "r-after-start-cancel",
		Raw:     transport.RawEvent{Payload: []byte("chat-after-cancel")},
	}) {
		t.Fatal("Push failed after Start ctx cancellation")
	}
	select {
	case e := <-handled:
		if e.Chat.ID != "chat-after-cancel" || e.DedupKey != "r-after-start-cancel" {
			t.Fatalf("handled event = %+v, want event after Start ctx cancellation", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event was not handled after Start ctx cancellation")
	}
	if got := rt.Stats().Ingested; got != 1 {
		t.Fatalf("ingested = %d, want 1 after Start ctx cancellation", got)
	}
	if !rt.Ready() {
		t.Fatalf("runtime unready after Start ctx cancellation: %+v", rt.Health())
	}
	health := rt.Health()
	if !health.Ready || health.Reason != "" || health.LastError != "" {
		t.Fatalf("health after Start ctx cancellation = %+v, want ready without error", health)
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := outboxStartCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("outbox Start ctx error after Stop = %v, want context.Canceled", err)
	}
	if err := lifecycleCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lifecycle.Activate ctx error after Stop = %v, want context.Canceled", err)
	}
	outbox.mu.Lock()
	closed := outbox.closed
	outbox.mu.Unlock()
	if !closed {
		t.Fatal("outbox was not closed by Stop")
	}
	if rt.Ready() {
		t.Fatal("runtime still reports ready after explicit Stop")
	}
}

// failingConnectSource 在 Connect 时返回固定错误，用于验证启动失败清理（#267）。
type failingConnectSource struct {
	ref    identity.AccountRef
	err    error
	closes atomic.Int32
}

func (s *failingConnectSource) Identity() identity.AccountRef { return s.ref }
func (s *failingConnectSource) Connect(context.Context) error { return s.err }
func (s *failingConnectSource) Recv(context.Context) ([]transport.Delivery, error) {
	return nil, errors.New("recv should not be called after failed connect")
}
func (s *failingConnectSource) Ack(context.Context, transport.Receipt) error { return nil }
func (s *failingConnectSource) Nack(context.Context, transport.Receipt, error) error {
	return nil
}
func (s *failingConnectSource) Shard() (int, int, bool) { return 0, 1, false }
func (s *failingConnectSource) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

// TestRuntimeStartConnectFailureCleansUp 覆盖 #267：启动期 Connect 失败仍由
// 调用方 ctx 中止，并完成 source/outbox/lifecycle 清理，不留下半启动状态。
func TestRuntimeStartConnectFailureCleansUp(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &failingConnectSource{ref: account, err: errors.New("connect boom")}
	sp := &countingSpool{Memory: spool.NewMemory()}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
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
	if err == nil || !strings.Contains(err.Error(), "connect boom") {
		t.Fatalf("Start error = %v, want connect boom", err)
	}
	if rt.Ready() {
		t.Fatal("runtime ready after failed Connect")
	}
	health := rt.Health()
	if health.Ready || health.Reason == "" || !strings.Contains(health.LastError, "connect boom") {
		t.Fatalf("health after failed Connect = %+v, want unready with connect error", health)
	}
	if src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("cleanup counts: source=%d outbox=%d lifecycle=%d, want 1/1/1",
			src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
	if sp.replays.Load() != 0 || box.starts.Load() != 0 || lc.activates.Load() != 0 {
		t.Fatalf("post-connect side effects: replay=%d start=%d activate=%d, want 0",
			sp.replays.Load(), box.starts.Load(), lc.activates.Load())
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
}

// replayFailSpool 在 Replay 时返回固定错误，用于验证启动 replay 失败清理（#267）。
type replayFailSpool struct {
	*spool.Memory
	err error
}

func (s *replayFailSpool) Replay(context.Context) (<-chan transport.Delivery, error) {
	return nil, s.err
}

// TestRuntimeStartReplayFailureCleansUp 覆盖 #267：启动期 replay 失败必须
// 取消已建立的 source、关闭 outbox/lifecycle，且不能把 runtime 留在半启动态。
func TestRuntimeStartReplayFailureCleansUp(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &countingSource{}
	sp := &replayFailSpool{Memory: spool.NewMemory(), err: errors.New("replay boom")}
	box := &countingOutbox{}
	lc := &fakeLifecycle{}
	rt, err := New(Config{
		Account:     account,
		Sources:     []transport.Source{src},
		Codec:       testCodec{},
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
	if err == nil || !strings.Contains(err.Error(), "replay boom") {
		t.Fatalf("Start error = %v, want replay boom", err)
	}
	if rt.Ready() {
		t.Fatal("runtime ready after failed replay")
	}
	if src.connects.Load() != 1 || src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("cleanup counts: connect=%d source_close=%d outbox_close=%d lifecycle_stop=%d, want 1/1/1/1",
			src.connects.Load(), src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
}

// TestRuntimeStartCanceledContextFails 覆盖 #267：启动调用方 ctx 已取消时
// Start 必须以 ctx 错误失败并清理资源，而不是创建一个不可取消的运行期。
func TestRuntimeStartCanceledContextFails(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	src := &countingSource{}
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
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rt.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled ctx = %v, want context.Canceled", err)
	}
	if rt.Ready() {
		t.Fatal("runtime ready after canceled Start")
	}
	if src.closes.Load() != 1 || box.closes.Load() != 1 || lc.stops.Load() != 1 {
		t.Fatalf("cleanup counts: source=%d outbox=%d lifecycle=%d, want 1/1/1",
			src.closes.Load(), box.closes.Load(), lc.stops.Load())
	}
}

func TestRuntimeDependencyStaleness(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	rt, err := New(Config{
		Account: account,
		Sources: []transport.Source{mock.NewSource(account)},
		Codec:   testCodec{},
		Spool:   spool.NewMemory(),
		Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		Dependencies: func() []DependencyStatus {
			return []DependencyStatus{{Plugin: "feature", Name: "base", Scope: "node", Stale: true}}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !rt.Stale() {
		t.Fatal("runtime should report stale dependencies")
	}
	if got := rt.Dependencies(); len(got) != 1 || got[0].Name != "base" {
		t.Fatalf("dependencies = %+v", got)
	}
}
