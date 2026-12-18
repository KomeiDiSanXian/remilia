package middleware

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ttlRecordingStore 记录 Put 写入的 TTL，用于验证非正 TTL 不会落成永久键（#366）。
type ttlRecordingStore struct {
	state.Store
	mu   sync.Mutex
	ttls map[string]time.Duration
}

func newTTLRecordingStore(inner state.Store) *ttlRecordingStore {
	return &ttlRecordingStore{Store: inner, ttls: make(map[string]time.Duration)}
}

func (s *ttlRecordingStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	ttl := state.TTL(opts...)
	s.mu.Lock()
	s.ttls[key] = ttl
	s.mu.Unlock()
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *ttlRecordingStore) recordedTTL(key string) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ttl, ok := s.ttls[key]
	return ttl, ok
}

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(user, text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func TestCooldownBlocksWithinWindow(t *testing.T) {
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "daily").
		ID("daily").
		Use(Cooldown(state.NewMemory(), time.Minute)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 1 {
		t.Fatalf("runs = %d", runs)
	}
	if len(em.texts) != 1 || em.texts[0] == "" {
		t.Fatalf("cooldown reply = %+v", em.texts)
	}
	// 其他用户不受影响。
	if err := eng.Process(ctx, ev("u2", "/daily")); err != nil {
		t.Fatalf("other: %v", err)
	}
	if runs != 2 {
		t.Fatalf("runs after other user = %d", runs)
	}
}

// 修复 #366：Cooldown 收到 0/负 TTL 时不得传给 state.WithTTL(0) 形成永久键，
// 必须归一化为有限默认值；0 与负数都要覆盖。
func TestCooldownRejectsNonPositiveTTL(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
	}{
		{name: "zero", ttl: 0},
		{name: "negative", ttl: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newTTLRecordingStore(state.NewMemory())
			eng := engine.New()
			var runs int
			eng.OnCommand(event.KindGroupMessage, "daily").
				ID("daily").
				Use(Cooldown(rec, tc.ttl)).
				Handle(func(*engine.Context) error {
					runs++
					return nil
				})
			em := &emitter{}
			ctx := engine.WithEmitter(context.Background(), em)
			if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
				t.Fatalf("first: %v", err)
			}
			if runs != 1 {
				t.Fatalf("first run = %d, want 1", runs)
			}
			gotTTL, ok := rec.recordedTTL("daily:u1")
			if !ok {
				t.Fatal("cooldown key was not written")
			}
			if gotTTL != defaultCooldownTTL {
				t.Fatalf("cooldown TTL = %v, want finite default %v", gotTTL, defaultCooldownTTL)
			}
			if gotTTL <= 0 {
				t.Fatalf("cooldown wrote non-positive/unbounded TTL: %v", gotTTL)
			}
			// 冷却窗口内仍应阻止同一用户重复执行，其他用户不受影响。
			if err := eng.Process(ctx, ev("u1", "/daily")); err != nil {
				t.Fatalf("second: %v", err)
			}
			if runs != 1 {
				t.Fatalf("runs after cooldown = %d, want 1", runs)
			}
			if err := eng.Process(ctx, ev("u2", "/daily")); err != nil {
				t.Fatalf("other user: %v", err)
			}
			if runs != 2 {
				t.Fatalf("runs after other user = %d, want 2", runs)
			}
		})
	}
}

func TestCooldownExpires(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryWithClock(func() time.Time { return now })
	eng := engine.New()
	var runs int
	eng.OnCommand(event.KindGroupMessage, "x").
		ID("x").
		Use(Cooldown(store, 20*time.Millisecond)).
		Handle(func(*engine.Context) error {
			runs++
			return nil
		})
	ctx := context.Background()
	if err := eng.Process(ctx, ev("u", "/x")); err != nil {
		t.Fatalf("first: %v", err)
	}
	now = now.Add(20 * time.Millisecond)
	if err := eng.Process(ctx, ev("u", "/x")); err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 2 {
		t.Fatalf("runs = %d", runs)
	}
}
