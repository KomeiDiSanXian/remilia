package conformance_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/connector/conformance"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// fakeSource 是 conformance 套件自身的假连接器：不依赖任何平台适配器，
// 通过内存队列触发确定性入站事件，并把游标写入 Env.State。
type fakeSource struct {
	account identity.AccountRef
	name    string
	store   state.Store
	now     time.Time

	mu        sync.Mutex
	connected bool
	closed    bool
	lastErr   string
	lastErrAt time.Time
	lastOK    time.Time

	closeCh   chan struct{}
	closeOnce sync.Once
	events    chan transport.Delivery

	intake   atomic.Uint64
	accepted atomic.Uint64
}

func newFakeSource(env conformance.Env) *fakeSource {
	return &fakeSource{
		account: env.Account,
		name:    env.Name,
		store:   env.State,
		now:     time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
		closeCh: make(chan struct{}),
		events:  make(chan transport.Delivery, 8),
	}
}

func (s *fakeSource) Identity() identity.AccountRef { return s.account }
func (s *fakeSource) Name() string                  { return s.name }
func (s *fakeSource) Type() connector.Type          { return connector.TypePoll }

func (s *fakeSource) Connect(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return connector.ErrClosed
	}
	if s.connected {
		return connector.ErrAlreadyConnected
	}
	s.connected = true
	return nil
}

func (s *fakeSource) Recv(ctx context.Context) ([]transport.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, connector.ErrClosed
	}
	if !s.connected {
		s.mu.Unlock()
		return nil, connector.ErrNotConnected
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closeCh:
		return nil, connector.ErrClosed
	case d := <-s.events:
		return []transport.Delivery{d}, nil
	}
}

func (s *fakeSource) Ack(context.Context, transport.Receipt) error {
	s.accepted.Add(1)
	return nil
}

func (s *fakeSource) Nack(context.Context, transport.Receipt, error) error { return nil }

func (s *fakeSource) CommitCursor(ctx context.Context, cursor transport.Cursor) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return connector.ErrClosed
	}
	if len(cursor) <= len("poll:") || string(cursor[:len("poll:")]) != "poll:" {
		return connector.ErrInvalidCursor
	}
	return s.store.Put(context.WithoutCancel(ctx), "connector:"+s.name, "cursor", []byte(cursor))
}

func (s *fakeSource) Shard() (int, int, bool) { return 0, 1, false }

func (s *fakeSource) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.connected = false
	s.mu.Unlock()
	s.closeOnce.Do(func() { close(s.closeCh) })
	return nil
}

func (s *fakeSource) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.closed
}

func (s *fakeSource) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastErr == "" {
		return nil
	}
	return errors.New(s.lastErr)
}

func (s *fakeSource) LastErrorAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErrAt
}

func (s *fakeSource) Status() connector.Stats {
	s.mu.Lock()
	ready := s.connected && !s.closed
	health := connector.Health{
		Ready:       ready,
		LastError:   s.lastErr,
		LastErrorAt: s.lastErrAt,
		LastSuccess: s.lastOK,
	}
	s.mu.Unlock()
	return connector.Stats{
		Name:     s.name,
		Type:     connector.TypePoll,
		Account:  s.account,
		Health:   health,
		Intake:   s.intake.Load(),
		Accepted: s.accepted.Load(),
	}
}

type fakeDriver struct{ src *fakeSource }

func (d *fakeDriver) Trigger(ctx context.Context, _ bool) error {
	mapper, err := connector.NewMapper(d.src.account, d.src.name, connector.TypePoll, connector.Mapping{
		Kind:       "notice",
		ChatID:     "fake-chat",
		UserID:     "fake-user",
		UserName:   "fake-user",
		NativeID:   "item-1",
		Text:       "hello",
		OccurredAt: `{{ .occurred }}`,
	}, connector.DefaultPollMapping(), func() time.Time { return d.src.now })
	if err != nil {
		return err
	}
	ev, err := mapper.Render(connector.Input{
		Payload: map[string]any{"message": "hello", "occurred": ""},
		Raw:     []byte("item-1"),
	})
	if err != nil {
		return err
	}
	cursor := transport.Cursor("poll:" + connector.MakeDedupKey(ev.AccountRef(), d.src.name, ev.Chat.ID, "item-1"))
	delivery, err := connector.NewDelivery(d.src.name, ev, &cursor)
	if err != nil {
		return err
	}
	d.src.intake.Add(1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.src.closeCh:
		return connector.ErrClosed
	case d.src.events <- delivery:
		return nil
	}
}

// TestFakeSourceConformance 对应 #439：一致性套件在无平台适配器的假 source 上
// 验证生命周期/就绪、spool append/ack、游标、确定性去重身份、取消/关闭与错误分类。
func TestFakeSourceConformance(t *testing.T) {
	conformance.Run(t, conformance.Subject{
		Name:    "fake",
		Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"},
		New: func(tb testing.TB, env conformance.Env) (connector.Source, conformance.Driver, error) {
			src := newFakeSource(env)
			return src, &fakeDriver{src: src}, nil
		},
	})
}

func TestFakeSourceDeliveryContractAndStateKey(t *testing.T) {
	env := conformance.Env{
		State:   state.Scoped(state.NewMemory(), "t/onebot/a"),
		Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"},
		Name:    "fake",
	}
	src := newFakeSource(env)
	ctx := context.Background()
	if err := src.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = src.Close(ctx) }()
	driver := &fakeDriver{src: src}
	done := make(chan error, 1)
	go func() { done <- driver.Trigger(ctx, false) }()
	if err := <-done; err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	deliveries, err := src.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(deliveries))
	}
	d := deliveries[0]
	raw, err := jsonx.Marshal(src.Status())
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("empty status JSON")
	}
	ev, err := connector.NewCodec(nil).Decode(d)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	wantKey := ev.DedupKey
	if string(d.Receipt) != wantKey || wantKey == "" {
		t.Fatalf("receipt = %q, dedup = %q", d.Receipt, wantKey)
	}
	if ev.Kind != event.KindNotice && ev.Kind == "" {
		t.Fatalf("unexpected kind %q", ev.Kind)
	}
	if d.Cursor == nil {
		t.Fatal("fake delivery missing cursor")
	}
	if err := src.Ack(ctx, d.Receipt); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if err := src.CommitCursor(ctx, *d.Cursor); err != nil {
		t.Fatalf("CommitCursor: %v", err)
	}
	got, err := env.State.Get(ctx, "connector:"+env.Name, "cursor")
	if err != nil {
		t.Fatalf("cursor state missing: %v", err)
	}
	if string(got) != string(*d.Cursor) {
		t.Fatalf("cursor state = %q, want %q", got, *d.Cursor)
	}
}

// TestFakeDriverDeterministicIdentity 确认 fake driver 的 duplicate 重放产生完全
// 相同的确定性身份，供套件作为请求身份基准。
func TestFakeDriverDeterministicIdentity(t *testing.T) {
	env := conformance.Env{State: state.NewMemory(), Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, Name: "fake"}
	a := newFakeSource(env)
	b := newFakeSource(env)
	ctx := context.Background()
	_ = a.Connect(ctx)
	_ = b.Connect(ctx)
	defer a.Close(ctx)
	defer b.Close(ctx)
	go func() { _ = (&fakeDriver{src: a}).Trigger(ctx, false) }()
	da, err := a.Recv(ctx)
	if err != nil {
		t.Fatalf("a.Recv: %v", err)
	}
	go func() { _ = (&fakeDriver{src: b}).Trigger(ctx, true) }()
	db, err := b.Recv(ctx)
	if err != nil {
		t.Fatalf("b.Recv: %v", err)
	}
	if da[0].Receipt != db[0].Receipt {
		t.Fatalf("identities differ: %q vs %q", da[0].Receipt, db[0].Receipt)
	}
	if fmt.Sprint(da[0].Receipt) == "" {
		t.Fatal("empty receipt")
	}
}
