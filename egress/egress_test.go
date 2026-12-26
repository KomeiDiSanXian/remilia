package egress

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func testEvent(id string) event.Event {
	at := time.Unix(1_700_000_000, 0).UTC()
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         id,
		DedupKey:   "dedup-" + id,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       event.KindGroupMessage,
		OccurredAt: at,
		ReceivedAt: at,
		Chat:       event.Chat{ID: "chat-1"},
		Sender:     event.User{ID: "user-1"},
		Segments: []event.Segment{{
			Type: event.SegmentText,
			Text: "hello",
			Extra: map[string]jsonx.RawMessage{
				"file_path": jsonx.RawMessage(`"C:/secret/local/file.txt"`),
			},
		}, {
			Type:      event.SegmentImage,
			URL:       "https://cdn.example.com/a.png",
			MediaHash: "sha256:abc",
			MIME:      "image/png",
		}},
		Refs: event.Refs{
			"raw": jsonx.RawMessage(`{"access_token":"super-secret-token"}`),
		},
	}
}

func testIdentity() identity.AccountRef {
	return identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
}

func testEffect() effect.Effect {
	return effect.Effect{
		ID:       "eff-1",
		DedupKey: "dedup-eff-1",
		ShardKey: "shard-1",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat-1"},
		Message: effect.Message{Segments: []event.Segment{{
			Type: event.SegmentText,
			Text: "reply",
			Extra: map[string]jsonx.RawMessage{
				"file_path": jsonx.RawMessage(`"C:/secret/local/reply.txt"`),
			},
		}}},
	}
}

func testSubscription(name string) Subscription {
	return Subscription{
		Name:    name,
		URL:     "https://example.invalid/hook",
		Secret:  "current-secret",
		Timeout: time.Second,
		Retry: RetryPolicy{
			Max:        3,
			Backoff:    time.Millisecond,
			MaxBackoff: 5 * time.Millisecond,
		},
	}
}

func testConfig(t *testing.T, subs ...Subscription) Config {
	t.Helper()
	return Config{
		Enabled:       true,
		QueueSize:     8,
		Workers:       1,
		DropPolicy:    DropOldest,
		DLQDir:        t.TempDir(),
		Subscriptions: subs,
	}
}

// fakeSink 是可编程的 Sink：记录投递、可阻塞、可注入失败。
type fakeSink struct {
	mu         sync.Mutex
	attempts   int
	deliveries []Delivery
	fail       func(attempt int, d Delivery) error
	block      <-chan struct{}
	onBlock    func()
	closed     bool
}

func (s *fakeSink) Deliver(ctx context.Context, d Delivery) error {
	if s.block != nil {
		if s.onBlock != nil {
			s.onBlock()
		}
		select {
		case <-s.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	s.attempts++
	attempt := s.attempts
	s.deliveries = append(s.deliveries, d)
	fail := s.fail
	s.mu.Unlock()
	if fail != nil {
		return fail(attempt, d)
	}
	return nil
}

func (s *fakeSink) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *fakeSink) snapshot() (int, []Delivery, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts, append([]Delivery(nil), s.deliveries...), s.closed
}

func newTestDispatcher(t *testing.T, cfg Config, table map[string]*fakeSink) *Dispatcher {
	t.Helper()
	d, err := New(cfg, WithSinkFactory(func(sub Subscription) (Sink, error) {
		sink, ok := table[sub.Name]
		if !ok {
			sink = &fakeSink{}
			table[sub.Name] = sink
		}
		return sink, nil
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	return d
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func statsFor(d *Dispatcher, name string) SubscriptionStats {
	for _, st := range d.Stats() {
		if st.Name == name {
			return st
		}
	}
	return SubscriptionStats{}
}

func TestEnvelopeEventRedactionAndSchema(t *testing.T) {
	env := EnvelopeForEvent(testEvent("e1"))
	if env.Schema != SchemaVersion {
		t.Fatalf("schema = %d, want %d", env.Schema, SchemaVersion)
	}
	if env.Type != TypeEvent || env.Kind != string(event.KindGroupMessage) {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.ID != "e1" || env.Tenant != "t" || env.Platform != "p" || env.Account != "a" {
		t.Fatalf("identity fields = %+v", env)
	}
	if env.Event == nil || env.Event.Refs != nil {
		t.Fatal("event refs must be stripped from egress envelopes")
	}
	for _, seg := range env.Event.Segments {
		if len(seg.Extra) != 0 {
			t.Fatalf("segment extra must be stripped: %+v", seg)
		}
	}
	if env.Event.Segments[1].MediaHash != "sha256:abc" || env.Event.Segments[1].URL == "" {
		t.Fatalf("media refs must be preserved: %+v", env.Event.Segments[1])
	}
	raw, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, leaked := range []string{"super-secret-token", "C:/secret/local/file.txt", "access_token"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("redacted envelope leaked %q: %s", leaked, raw)
		}
	}
	if !strings.Contains(string(raw), `"media_hash":"sha256:abc"`) {
		t.Fatalf("media hash missing from wire: %s", raw)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	var decoded Envelope
	if err := jsonx.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("decoded Validate: %v", err)
	}
}

func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"":                              "",
		"https://cdn.example.com/a.png": "https://cdn.example.com/a.png",
		"https://user:pass@cdn.example.com/a.png": "https://cdn.example.com/a.png",
		"https://cdn.example.com/a.png?token=x":   "https://cdn.example.com/a.png?token=x",
		"not a url":                               "not a url",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Fatalf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnvelopeEffectRedaction(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	env := EnvelopeForEffect(account, testEffect())
	if env.Type != TypeEffect || env.Kind != string(effect.ActionSend) || env.OccurredAt.IsZero() {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.Effect == nil || env.Effect.Message.Segments[0].Extra != nil {
		t.Fatal("effect segment extra must be stripped")
	}
	raw, err := jsonx.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "C:/secret/local/reply.txt") {
		t.Fatalf("effect envelope leaked local path: %s", raw)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestEnvelopeValidateRejectsUnknownSchema(t *testing.T) {
	env := EnvelopeForEvent(testEvent("e1"))
	env.Schema = SchemaVersion + 1
	if err := env.Validate(); err == nil {
		t.Fatal("expected future schema to be rejected")
	}
	env = EnvelopeForEvent(testEvent("e1"))
	env.Event = nil
	if err := env.Validate(); err == nil {
		t.Fatal("expected missing event payload to be rejected")
	}
}

func TestFiltersMatch(t *testing.T) {
	env := EnvelopeForEvent(testEvent("e1"))
	cases := []struct {
		name   string
		filter Filters
		want   bool
	}{
		{"empty", Filters{}, true},
		{"tenant-ok", Filters{Tenants: []string{"t"}}, true},
		{"tenant-miss", Filters{Tenants: []string{"other"}}, false},
		{"platform-miss", Filters{Platforms: []string{"telegram"}}, false},
		{"account-ok", Filters{Accounts: []string{"t/p/a"}}, true},
		{"account-miss", Filters{Accounts: []string{"t/p/b"}}, false},
		{"kind-ok", Filters{Kinds: []string{string(event.KindGroupMessage)}}, true},
		{"kind-miss", Filters{Kinds: []string{string(event.KindPrivateMessage)}}, false},
		{"type-ok", Filters{Types: []Type{TypeEvent}}, true},
		{"type-miss", Filters{Types: []Type{TypeEffect}}, false},
		{"combined", Filters{Tenants: []string{"t"}, Platforms: []string{"p"}, Accounts: []string{"t/p/a"},
			Kinds: []string{string(event.KindGroupMessage)}, Types: []Type{TypeEvent}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := newFilterSet(tc.filter).Match(env); got != tc.want {
				t.Fatalf("Match = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestQueueDropOldest(t *testing.T) {
	q := newEnvelopeQueue(2, DropOldest)
	for i := range 3 {
		dropped, ok := q.push(Delivery{Envelope: Envelope{ID: string(rune('a' + i))}})
		if want := i == 2; dropped != want {
			t.Fatalf("push %d dropped=%v want %v", i, dropped, want)
		}
		if !ok {
			t.Fatalf("push %d not enqueued", i)
		}
	}
	for _, want := range []string{"b", "c"} {
		item, ok := q.pop(context.Background())
		if !ok || item.Envelope.ID != want {
			t.Fatalf("pop = %q/%v, want %q", item.Envelope.ID, ok, want)
		}
	}
	q.close()
	if _, ok := q.pop(context.Background()); ok {
		t.Fatal("closed empty queue must return false")
	}
}

func TestQueueCloseWakesAllWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newEnvelopeQueue(8, DropOldest)
		defer q.close() // 失败路径也唤醒等待 worker，避免 bubble 内 goroutine 悬挂
		const workers = 4
		waiting := make(chan struct{}, workers)
		q.onPopWait = func() { waiting <- struct{}{} }
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				if _, ok := q.pop(context.Background()); ok {
					t.Error("empty closed queue must not return an item")
				}
			})
		}
		for range workers {
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not enter pop wait (deadlock guard)")
			}
		}
		synctest.Wait()
		q.close()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("close did not wake all workers")
		}
	})
}

func TestQueueDropNewest(t *testing.T) {
	q := newEnvelopeQueue(2, DropNewest)
	q.push(Delivery{Envelope: Envelope{ID: "a"}})
	q.push(Delivery{Envelope: Envelope{ID: "b"}})
	if dropped, ok := q.push(Delivery{Envelope: Envelope{ID: "c"}}); !dropped || ok {
		t.Fatalf("third push dropped=%v ok=%v, want dropped and not enqueued", dropped, ok)
	}
	for _, want := range []string{"a", "b"} {
		item, ok := q.pop(context.Background())
		if !ok || item.Envelope.ID != want {
			t.Fatalf("pop = %q/%v, want %q", item.Envelope.ID, ok, want)
		}
	}
}

func TestDispatcherFiltersAndStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		table := map[string]*fakeSink{}
		onlyEvents := testSubscription("events")
		onlyEvents.Filters = Filters{Types: []Type{TypeEvent}}
		effects := testSubscription("effects")
		effects.Filters = Filters{Types: []Type{TypeEffect}}
		d := newTestDispatcher(t, testConfig(t, onlyEvents, effects), table)

		d.PublishEvent(context.Background(), testEvent("e1"))
		d.PublishEffect(context.Background(), identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, testEffect())

		// #729：fake sink 非阻塞，worker 处理完队列后会持久阻塞在空队列 pop 上；
		// synctest.Wait 等待全部 goroutine 持久阻塞，从而无需真实时间轮询。
		synctest.Wait()
		if got := statsFor(d, "events").Delivered; got != 1 {
			t.Fatalf("events delivered = %d, want 1", got)
		}
		if got := statsFor(d, "effects").Delivered; got != 1 {
			t.Fatalf("effects delivered = %d, want 1", got)
		}
		if attempts, deliveries, _ := table["events"].snapshot(); attempts != 1 || deliveries[0].Envelope.Type != TypeEvent {
			t.Fatalf("events sink got %d deliveries: %+v", attempts, deliveries)
		}
		if attempts, deliveries, _ := table["effects"].snapshot(); attempts != 1 || deliveries[0].Envelope.Type != TypeEffect {
			t.Fatalf("effects sink got %d deliveries: %+v", attempts, deliveries)
		}
	})
}

func TestDispatcherSlowSinkDoesNotBlockPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		var startedOnce sync.Once
		var releaseOnce sync.Once
		releaseSink := func() { releaseOnce.Do(func() { close(release) }) }
		table := map[string]*fakeSink{
			"slow": {
				block:   release,
				onBlock: func() { startedOnce.Do(func() { close(started) }) },
			},
		}
		d := newTestDispatcher(t, testConfig(t, testSubscription("slow")), table)
		defer releaseSink()
		d.PublishEvent(context.Background(), testEvent("e0"))
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("slow sink did not block worker (deadlock guard)")
		}
		synctest.Wait()
		published := make(chan struct{})
		go func() {
			for i := range 200 {
				d.PublishEvent(context.Background(), testEvent("e"+string(rune('0'+i%10))))
			}
			close(published)
		}()
		select {
		case <-published:
		case <-time.After(5 * time.Second):
			t.Fatal("publishing blocked on slow sink (deadlock guard)")
		}
		if got := statsFor(d, "slow").Dropped; got == 0 {
			t.Fatal("expected queue drops with blocked sink, got none")
		}
		releaseSink()
	})
}

func TestDispatcherPermanentErrorGoesToDLQ(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		table := map[string]*fakeSink{
			"sub": {fail: func(int, Delivery) error {
				return &PermanentError{Err: errors.New("receiver rejected payload")}
			}},
		}
		d := newTestDispatcher(t, testConfig(t, testSubscription("sub")), table)
		d.PublishEvent(context.Background(), testEvent("e1"))
		// worker 完成死信落盘后会持久阻塞在空队列 pop；Wait 返回即表示处理完成。
		synctest.Wait()
		if got := statsFor(d, "sub").DLQ; got != 1 {
			t.Fatalf("DLQ count = %d, want 1: %+v", got, statsFor(d, "sub"))
		}
		st := statsFor(d, "sub")
		if st.Failed != 1 || st.Delivered != 0 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		records, err := d.DLQ().List(context.Background(), "sub")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(records) != 1 || records[0].DeliveryID != "e1" || records[0].BodyHash == "" {
			t.Fatalf("unexpected dlq records: %+v", records)
		}
		if records[0].BodyHash != BodyHash(records[0].Body) {
			t.Fatal("dlq body hash does not match body")
		}
	})
}

func TestDispatcherCloseDrainsQueued(t *testing.T) {
	table := map[string]*fakeSink{"sub": {}}
	cfg := testConfig(t, testSubscription("sub"))
	cfg.QueueSize = 64
	cfg.Workers = 3
	d := newTestDispatcher(t, cfg, table)
	for i := range 20 {
		d.PublishEvent(context.Background(), testEvent("e"+string(rune('a'+i))))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if attempts, _, _ := table["sub"].snapshot(); attempts != 20 {
		t.Fatalf("close delivered %d of 20", attempts)
	}
	if !table["sub"].closed {
		t.Fatal("sink should be closed")
	}
}

func TestDispatcherImportsRequeued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		store, err := OpenDLQ(dir)
		if err != nil {
			t.Fatalf("OpenDLQ: %v", err)
		}
		env := EnvelopeForEvent(testEvent("e-requeue"))
		body, err := jsonx.Marshal(env)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if err := store.Append(DLQRecord{
			Subscription: "sub",
			DeliveryID:   "e-requeue",
			Type:         TypeEvent,
			Kind:         env.Kind,
			Attempts:     3,
			Reason:       "receiver unavailable",
			BodyHash:     BodyHash(body),
			Body:         body,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if _, err := store.Requeue(context.Background(), "sub", "e-requeue"); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		table := map[string]*fakeSink{}
		cfg := testConfig(t, testSubscription("sub"))
		cfg.DLQDir = dir
		d := newTestDispatcher(t, cfg, table)
		// New 已同步导入 requeue；worker 投递后会持久阻塞在空队列 pop。
		synctest.Wait()
		if got := statsFor(d, "sub").Delivered; got != 1 {
			t.Fatalf("delivered = %d, want 1", got)
		}
		attempts, deliveries, _ := table["sub"].snapshot()
		if attempts != 1 || deliveries[0].Envelope.ID != "e-requeue" {
			t.Fatalf("unexpected requeue delivery: %d %+v", attempts, deliveries)
		}
		if envelopes, err := store.Requeued("sub"); err != nil || len(envelopes) != 0 {
			t.Fatalf("requeue file not cleared: %v %+v", err, envelopes)
		}
	})
}

// TestDispatcherRetriesThenSucceeds 覆盖“flaky receiver”：前两次 5xx，第三次成功。
func TestDispatcherRetriesThenSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		delivered := make(chan struct{})
		var deliveredOnce sync.Once
		table := map[string]*fakeSink{
			"flaky": {fail: func(int, Delivery) error {
				if attempts.Add(1) < 3 {
					return &StatusError{Code: 503, Status: "503 Service Unavailable"}
				}
				deliveredOnce.Do(func() { close(delivered) })
				return nil
			}},
		}
		d := newTestDispatcher(t, testConfig(t, testSubscription("flaky")), table)
		d.PublishEvent(context.Background(), testEvent("e1"))
		// 退避计时器使用 synctest 虚拟时钟，三次尝试与重试在 bubble 内确定性完成。
		select {
		case <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatalf("retry success did not complete: attempts=%d stats=%+v", attempts.Load(), statsFor(d, "flaky"))
		}
		synctest.Wait()
		st := statsFor(d, "flaky")
		if st.Failed != 2 || st.DLQ != 0 || st.Delivered != 1 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
	})
}
