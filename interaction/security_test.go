package interaction

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type hookStore struct {
	state.Store
	mu       sync.Mutex
	onPut    func(namespace, key string) error
	onCAS    func(namespace, key string, old, new []byte) error
	onGet    func(namespace, key string) error
	onDelete func(namespace, key string) error
	putKeys  []string
	casCnt   int
}

func (s *hookStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	hook := s.onPut
	s.mu.Unlock()
	if hook != nil {
		if err := hook(namespace, key); err != nil {
			return err
		}
	}
	if err := s.Store.Put(ctx, namespace, key, value, opts...); err != nil {
		return err
	}
	s.mu.Lock()
	s.putKeys = append(s.putKeys, namespace+"|"+key)
	s.mu.Unlock()
	return nil
}

func (s *hookStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	s.casCnt++
	hook := s.onCAS
	s.mu.Unlock()
	if hook != nil {
		if err := hook(namespace, key, old, new); err != nil {
			return false, err
		}
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *hookStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	hook := s.onGet
	s.mu.Unlock()
	if hook != nil {
		if err := hook(namespace, key); err != nil {
			return nil, err
		}
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *hookStore) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	hook := s.onDelete
	s.mu.Unlock()
	if hook != nil {
		if err := hook(namespace, key); err != nil {
			return err
		}
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *hookStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	return s.Store.List(ctx, namespace, prefix, limit)
}

func (s *hookStore) setPut(fn func(namespace, key string) error) {
	s.mu.Lock()
	s.onPut = fn
	s.mu.Unlock()
}

func (s *hookStore) setCAS(fn func(namespace, key string, old, new []byte) error) {
	s.mu.Lock()
	s.onCAS = fn
	s.mu.Unlock()
}

func (s *hookStore) setGet(fn func(namespace, key string) error) {
	s.mu.Lock()
	s.onGet = fn
	s.mu.Unlock()
}

func (s *hookStore) setDelete(fn func(namespace, key string) error) {
	s.mu.Lock()
	s.onDelete = fn
	s.mu.Unlock()
}

func (s *hookStore) tokensPut() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	prefix := Namespace + "|token:"
	for _, entry := range s.putKeys {
		if after, ok := strings.CutPrefix(entry, prefix); ok {
			out = append(out, after)
		}
	}
	return out
}

func (s *hookStore) remainingTokenRecords(t *testing.T) []state.KV {
	t.Helper()
	items, err := s.Store.List(context.Background(), Namespace, "token:", 0)
	if err != nil {
		t.Fatalf("list token records: %v", err)
	}
	return items
}

func (e *captureEmitter) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func TestRouterClosedRegistrationDoesNotPersistToken(t *testing.T) {
	ctx := context.Background()
	t.Run("already closed", func(t *testing.T) {
		store := &hookStore{Store: state.NewMemory()}
		r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
		r.Close()
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, func(*engine.Context, string) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "closed") || token != "" {
			t.Fatalf("RegisterInteraction on closed router = %q, %v", token, err)
		}
		if items := store.remainingTokenRecords(t); len(items) != 0 {
			t.Fatalf("closed router persisted tokens: %+v", items)
		}
	})

	t.Run("closed during persistence rolls back token", func(t *testing.T) {
		store := &hookStore{Store: state.NewMemory()}
		r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
		store.setPut(func(namespace, key string) error {
			if namespace == Namespace && strings.HasPrefix(key, "token:") {
				r.Close()
			}
			return nil
		})
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, func(*engine.Context, string) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "closed") || token != "" {
			t.Fatalf("RegisterInteraction racing Close = %q, %v", token, err)
		}
		putTokens := store.tokensPut()
		if len(putTokens) != 1 {
			t.Fatalf("expected one persisted token attempt, got %v", putTokens)
		}
		if items := store.remainingTokenRecords(t); len(items) != 0 {
			t.Fatalf("closed router left orphan token records: %+v", items)
		}
		res, err := r.Route(engine.NewContext(ctx, clickEvent(putTokens[0], "c1", "u1", "d-closed", "i-closed"), nil))
		if err != nil || res.Outcome != OutcomeUnknown || res.Handled {
			t.Fatalf("orphan token route = %+v, %v; want OutcomeUnknown", res, err)
		}
	})
}

func TestRouterDedupExpiryAndSweepAndMaxReset(t *testing.T) {
	t.Run("dedup expiry allows re-delivery after ttl", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		clock := func() time.Time { return now }
		r := NewRouter(Options{Store: state.NewMemory(), Now: clock, DedupTTL: time.Minute, Tenant: "t", Platform: "test", Account: "a"})
		r.Registry().SetClock(clock)
		var calls atomic.Int32
		token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
			Payload: "multi", TTL: time.Hour, SingleUse: false,
		}, func(*engine.Context, string) error {
			calls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("RegisterInteraction: %v", err)
		}
		ev := clickEvent(token, "c1", "u1", "d-same", "i-same")
		route := func() (Result, error) {
			return r.Route(engine.NewContext(context.Background(), ev, nil))
		}
		if res, err := route(); err != nil || !res.Handled {
			t.Fatalf("first = %+v, %v", res, err)
		}
		if res, err := route(); err != nil || res.Outcome != OutcomeDuplicate {
			t.Fatalf("duplicate = %+v, %v", res, err)
		}
		now = now.Add(30 * time.Second)
		if res, err := route(); err != nil || res.Outcome != OutcomeDuplicate {
			t.Fatalf("duplicate within ttl = %+v, %v", res, err)
		}
		now = now.Add(31 * time.Second)
		if res, err := route(); err != nil || !res.Handled {
			t.Fatalf("after dedup ttl = %+v, %v; want handled", res, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("handler calls = %d, want 2", calls.Load())
		}
	})

	t.Run("sweep removes expired handlers", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		clock := func() time.Time { return now }
		r := NewRouter(Options{Store: state.NewMemory(), Now: clock, Tenant: "t", Platform: "test", Account: "a"})
		r.Registry().SetClock(clock)
		handler := func(*engine.Context, string) error { return nil }
		expiredToken, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
			Payload: "old", TTL: 20 * time.Second, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction expired: %v", err)
		}
		liveToken, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
			Payload: "live", TTL: 10 * time.Minute, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction live: %v", err)
		}
		now = now.Add(90 * time.Second)
		freshToken, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
			Payload: "fresh", TTL: time.Minute, SingleUse: true,
		}, handler)
		if err != nil {
			t.Fatalf("RegisterInteraction fresh: %v", err)
		}
		r.mu.Lock()
		_, expiredOK := r.handlers[expiredToken]
		_, liveOK := r.handlers[liveToken]
		_, freshOK := r.handlers[freshToken]
		r.mu.Unlock()
		if expiredOK {
			t.Fatal("expired handler survived sweep")
		}
		if !liveOK || !freshOK {
			t.Fatalf("live handlers removed: live=%v fresh=%v", liveOK, freshOK)
		}
		res, err := r.Route(engine.NewContext(context.Background(), clickEvent(expiredToken, "c1", "u1", "d-exp", "i-exp"), nil))
		if err != nil || res.Outcome != OutcomeExpired || res.Handled {
			t.Fatalf("expired route = %+v, %v; want OutcomeExpired", res, err)
		}
	})

	t.Run("max dedup resets bounded table", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		clock := func() time.Time { return now }
		r := NewRouter(Options{Store: state.NewMemory(), Now: clock, DedupTTL: 10 * time.Minute, MaxDedup: 2, Tenant: "t", Platform: "test", Account: "a"})
		r.Registry().SetClock(clock)
		var calls atomic.Int32
		token, err := r.RegisterInteraction(context.Background(), groupEvent(), engine.InteractionSpec{
			Payload: "multi", TTL: time.Hour, SingleUse: false,
		}, func(*engine.Context, string) error {
			calls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("RegisterInteraction: %v", err)
		}
		routeID := func(id string) (Result, error) {
			ev := clickEvent(token, "c1", "u1", "d-"+id, "i-"+id)
			return r.Route(engine.NewContext(context.Background(), ev, nil))
		}
		for _, id := range []string{"a", "b", "c"} {
			if res, err := routeID(id); err != nil || !res.Handled {
				t.Fatalf("click %s = %+v, %v; want handled", id, res, err)
			}
		}
		// 第 3 个不同交互 ID 触发表重置：刚记录的 c 仍在窗口内，a 因重置可再次通过。
		if res, err := routeID("c"); err != nil || res.Outcome != OutcomeDuplicate {
			t.Fatalf("immediate c replay = %+v, %v; want duplicate", res, err)
		}
		if res, err := routeID("a"); err != nil || !res.Handled {
			t.Fatalf("a after max dedup reset = %+v, %v; want handled", res, err)
		}
		if calls.Load() != 4 {
			t.Fatalf("handler calls = %d, want 4", calls.Load())
		}
		r.mu.Lock()
		seenLen := len(r.seen)
		r.mu.Unlock()
		if seenLen > 2 {
			t.Fatalf("dedup table size = %d, want <= MaxDedup 2", seenLen)
		}
	})
}

func TestRouterInitialStorageAndCorruptRecordErrors(t *testing.T) {
	ctx := context.Background()
	backendErr := errors.New("backend down")
	store := &hookStore{Store: state.NewMemory()}
	r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
	var calls atomic.Int32
	token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
		Payload: "v", TTL: time.Minute, SingleUse: false,
	}, func(*engine.Context, string) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	click := clickEvent(token, "c1", "u1", "d-getfail", "i-getfail")
	store.setGet(func(namespace, key string) error {
		if namespace == Namespace && key == Key(token) {
			return backendErr
		}
		return nil
	})
	res, err := r.Route(engine.NewContext(ctx, click, nil))
	if !errors.Is(err, backendErr) || res.Handled || calls.Load() != 0 {
		t.Fatalf("Route with initial Get error = %+v, %v calls=%d", res, err, calls.Load())
	}
	store.setGet(nil)
	res, err = r.Route(engine.NewContext(ctx, click, nil))
	if err != nil || !res.Handled || res.Value != "v" || calls.Load() != 1 {
		t.Fatalf("Route retry after recovery = %+v, %v calls=%d", res, err, calls.Load())
	}

	// 持久化记录损坏：读取解码错误必须作为存储/协议错误返回，而不是当作未知 token。
	corruptStore := state.NewMemory()
	if err := corruptStore.Put(ctx, Namespace, Key("corrupt-token"), []byte("{bad-json")); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	corruptRouter := NewRouter(Options{Store: corruptStore, Tenant: "t", Platform: "test", Account: "a"})
	res, err = corruptRouter.Route(engine.NewContext(ctx, clickEvent("corrupt-token", "c1", "u1", "d-corrupt", "i-corrupt"), nil))
	if err == nil || !strings.Contains(err.Error(), "decode token") || res.Handled {
		t.Fatalf("corrupt record route = %+v, %v", res, err)
	}

	// Register 写入失败必须向上返回错误且不注册 handler。
	regStore := &hookStore{Store: state.NewMemory()}
	regRouter := NewRouter(Options{Store: regStore, Tenant: "t", Platform: "test", Account: "a"})
	regStore.setPut(func(namespace, key string) error {
		if namespace == Namespace && strings.HasPrefix(key, "token:") {
			return backendErr
		}
		return nil
	})
	if _, err := regRouter.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{Payload: "x", TTL: time.Minute},
		func(*engine.Context, string) error { return nil }); !errors.Is(err, backendErr) {
		t.Fatalf("RegisterInteraction Put error = %v, want backend error", err)
	}
}

type conflictStore struct {
	state.Store
	mu      sync.Mutex
	casErr  error
	casCall int
}

func (s *conflictStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.mu.Lock()
	s.casCall++
	err := s.casErr
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	return false, nil
}

func TestRegistryCASExhaustion(t *testing.T) {
	ctx := context.Background()
	t.Run("persistent CAS mismatch replays after retry bound", func(t *testing.T) {
		store := &conflictStore{Store: state.NewMemory()}
		reg := NewRegistry(store)
		rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", SingleUse: true, Expires: fixedInteractionTestTime.Add(time.Minute)})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		_, err = reg.Consume(ctx, rec.Token, testClaim("c1", "u1"))
		if !errors.Is(err, ErrReplayed) {
			t.Fatalf("Consume CAS exhaustion = %v, want ErrReplayed", err)
		}
		store.mu.Lock()
		calls := store.casCall
		store.mu.Unlock()
		if calls != casRetries {
			t.Fatalf("CAS calls = %d, want %d", calls, casRetries)
		}
		got, err := reg.Get(ctx, rec.Token)
		if err != nil {
			t.Fatalf("Get after exhausted consume: %v", err)
		}
		if !got.ConsumedAt.IsZero() {
			t.Fatalf("record marked consumed despite CAS exhaustion: %+v", got)
		}
	})

	t.Run("CAS backend error propagates", func(t *testing.T) {
		casErr := errors.New("cas backend failed")
		store := &conflictStore{Store: state.NewMemory(), casErr: casErr}
		reg := NewRegistry(store)
		rec, err := reg.Register(ctx, Record{Chat: "c1", User: "u1", SingleUse: true, Expires: fixedInteractionTestTime.Add(time.Minute)})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		_, err = reg.Consume(ctx, rec.Token, testClaim("c1", "u1"))
		if !errors.Is(err, casErr) || !strings.Contains(err.Error(), "consume token") {
			t.Fatalf("Consume CAS error = %v, want wrapped backend error", err)
		}
	})

	t.Run("router maps exhausted CAS to replayed", func(t *testing.T) {
		store := &conflictStore{Store: state.NewMemory()}
		r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
		var calls atomic.Int32
		token, err := r.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
			Payload: "v", TTL: time.Minute, SingleUse: true,
		}, func(*engine.Context, string) error {
			calls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("RegisterInteraction: %v", err)
		}
		res, err := r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-cas", "i-cas"), nil))
		if err != nil || res.Handled || res.Outcome != OutcomeReplayed || calls.Load() != 0 {
			t.Fatalf("Route with exhausted CAS = %+v, %v calls=%d", res, err, calls.Load())
		}
	})
}

func TestAwaitChoiceValidation(t *testing.T) {
	ctx := context.Background()
	em := &captureEmitter{}
	c := engine.NewContext(ctx, groupEvent(), em)
	mgr := newTestManager(t)
	r := newTestRouter()
	var nilRouter *Router
	cases := []struct {
		name    string
		router  *Router
		ctx     *engine.Context
		mgr     *fsm.Manager
		machine string
		opts    AwaitChoiceOptions
		want    string
	}{
		{"nil router", nilRouter, c, mgr, "confirm", AwaitChoiceOptions{Options: []Choice{{Value: "a"}}}, "context is required"},
		{"nil context", r, nil, mgr, "confirm", AwaitChoiceOptions{Options: []Choice{{Value: "a"}}}, "context is required"},
		{"nil manager", r, c, nil, "confirm", AwaitChoiceOptions{Options: []Choice{{Value: "a"}}}, "fsm manager is required"},
		{"empty machine", r, c, mgr, "", AwaitChoiceOptions{Options: []Choice{{Value: "a"}}}, "machine name is required"},
		{"no options", r, c, mgr, "confirm", AwaitChoiceOptions{}, "at least one choice"},
		{"blank option value", r, c, mgr, "confirm", AwaitChoiceOptions{Options: []Choice{{Value: "  "}}}, "empty value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.router.AwaitChoice(tc.ctx, tc.mgr, tc.machine, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("AwaitChoice error = %v, want %q", err, tc.want)
			}
		})
	}
	if effects := em.snapshot(); len(effects) != 0 {
		t.Fatalf("validation failures emitted effects: %+v", effects)
	}
	if tokens, err := r.Registry().Tokens(ctx, 0); err != nil || len(tokens) != 0 {
		t.Fatalf("validation failures persisted tokens: %+v, %v", tokens, err)
	}
	if _, err := r.AwaitInteraction(c, mgr, "confirm", AwaitInteractionOptions{Value: " \t "}); err == nil {
		t.Fatal("AwaitInteraction accepted blank value")
	}
}

func TestAwaitChoiceMalformedPendingData(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	c := engine.NewContext(ctx, groupEvent(), &captureEmitter{})
	sess, err := mgr.Begin(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	malformed := []struct {
		name string
		raw  any
	}{
		{"non-string", 123},
		{"empty string", ""},
		{"invalid json", "{bad"},
		{"empty object", "{}"},
		{"empty options", `{"options":[]}`},
		{"wrong options type", `{"options":"nope"}`},
		{"blank option value", `{"options":[{"value":"  "}]}`},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			sess.State = "idle"
			sess.Set(pendingChoiceKey, tc.raw)
			if err := mgr.Save(ctx, sess); err != nil {
				t.Fatalf("Save malformed pending: %v", err)
			}
			if choices, ok := PendingChoices(sess); ok || len(choices) != 0 {
				t.Fatalf("PendingChoices = %+v, %v; want invalid", choices, ok)
			}
			value, ok, err := ApplyTextChoice(ctx, mgr, sess, "1")
			if err != nil || ok || value != "" {
				t.Fatalf("ApplyTextChoice = %q, %v, %v; want no match", value, ok, err)
			}
			if sess.State != "idle" {
				t.Fatalf("malformed pending changed state to %q", sess.State)
			}
		})
	}
	// 未知扩展字段（向前兼容）不应破坏合法待选数据。
	sess.State = "idle"
	sess.Set(pendingChoiceKey, `{"options":[{"value":"a","label":"A"}],"future_field":true}`)
	if err := mgr.Save(ctx, sess); err != nil {
		t.Fatalf("Save pending with extra field: %v", err)
	}
	choices, ok := PendingChoices(sess)
	if !ok || len(choices) != 1 || choices[0].Value != "a" {
		t.Fatalf("PendingChoices with extra field = %+v, %v", choices, ok)
	}
	if value, ok, err := ApplyTextChoice(ctx, mgr, sess, "1"); err != nil || !ok || value != "a" {
		t.Fatalf("ApplyTextChoice with extra field = %q, %v, %v", value, ok, err)
	}
}

func TestApplyTextChoiceMatchingValidation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		text   string
		value  string
		expect bool
	}{
		{"index first", "1", "alpha", true},
		{"index second with spaces", " 2 ", "beta", true},
		{"index zero", "0", "", false},
		{"index out of range", "3", "", false},
		{"value exact", "alpha", "alpha", true},
		{"value case sensitive", "ALPHA", "", false},
		{"label case insensitive", "option a", "alpha", true},
		{"label uppercase", "OPTION B", "beta", true},
		{"value second", "beta", "beta", true},
		{"label mismatch value case", "BETA", "", false},
		{"trimmed value", " alpha ", "alpha", true},
		{"empty", "", "", false},
		{"unknown", "bogus", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter()
			mgr := newTestManager(t)
			em := &captureEmitter{}
			c := engine.NewContext(ctx, groupEvent(), em)
			if _, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
				Options: []Choice{{Value: "alpha", Label: "Option A"}, {Value: "beta", Label: "Option B"}},
				TTL:     time.Minute,
			}); err != nil {
				t.Fatalf("AwaitChoice: %v", err)
			}
			sess, err := mgr.Get(ctx, c, "confirm")
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			value, ok, err := ApplyTextChoice(ctx, mgr, sess, tc.text)
			if err != nil {
				t.Fatalf("ApplyTextChoice: %v", err)
			}
			if ok != tc.expect || value != tc.value {
				t.Fatalf("ApplyTextChoice(%q) = (%q, %v), want (%q, %v)", tc.text, value, ok, tc.value, tc.expect)
			}
			if tc.expect {
				if sess.State != tc.value {
					t.Fatalf("state = %q, want %q", sess.State, tc.value)
				}
				if _, ok := PendingChoices(sess); ok {
					t.Fatal("pending choices not cleared after match")
				}
				if _, ok, err := ApplyTextChoice(ctx, mgr, sess, tc.text); err != nil || ok {
					t.Fatalf("second ApplyTextChoice = ok=%v err=%v, want no match", ok, err)
				}
			} else {
				if sess.State != "idle" {
					t.Fatalf("state changed on non-match: %q", sess.State)
				}
				if _, ok := PendingChoices(sess); !ok {
					t.Fatal("pending choices cleared on non-match")
				}
			}
		})
	}
}

func TestApplyTextChoiceSaveFailureRollsBackSessionView(t *testing.T) {
	ctx := context.Background()
	store := &hookStore{Store: state.NewMemory()}
	r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
	mgr := fsm.New(store)
	if err := mgr.Register(fsm.Definition{
		Name: "confirm", Initial: "idle", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	em := &captureEmitter{}
	c := engine.NewContext(ctx, groupEvent(), em)
	if _, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "yes", Label: "Yes"}}, TTL: time.Minute,
	}); err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	injected := errors.New("session save failed")
	store.setCAS(func(namespace, key string, _, _ []byte) error {
		if namespace == "fsm" && strings.HasPrefix(key, "confirm/") {
			return injected
		}
		return nil
	})
	value, ok, err := ApplyTextChoice(ctx, mgr, sess, "1")
	if !errors.Is(err, injected) || ok || value != "" {
		t.Fatalf("ApplyTextChoice save failure = (%q, %v, %v)", value, ok, err)
	}
	if sess.State != "idle" {
		t.Fatalf("in-memory session state changed on failed save: %q", sess.State)
	}
	if choices, ok := PendingChoices(sess); !ok || len(choices) != 1 {
		t.Fatalf("pending choices lost on failed save: %+v, %v", choices, ok)
	}
	store.setCAS(nil)
	reloaded, err := mgr.Get(ctx, c, "confirm")
	if err != nil {
		t.Fatalf("Get reloaded: %v", err)
	}
	if reloaded.State != "idle" {
		t.Fatalf("persisted state changed on failed save: %q", reloaded.State)
	}
	if _, ok := PendingChoices(reloaded); !ok {
		t.Fatal("persisted pending choices lost on failed save")
	}
	if value, ok, err := ApplyTextChoice(ctx, mgr, reloaded, "1"); err != nil || !ok || value != "yes" {
		t.Fatalf("ApplyTextChoice retry = (%q, %v, %v)", value, ok, err)
	}
}

type failingEmitter struct {
	err error
}

func (e *failingEmitter) Emit(context.Context, effect.Effect) error {
	return e.err
}

func newStoreBackedChoice(t *testing.T, store state.Store) (*Router, *fsm.Manager, *engine.Context) {
	t.Helper()
	r := NewRouter(Options{Store: store, Tenant: "t", Platform: "test", Account: "a"})
	mgr := fsm.New(store)
	if err := mgr.Register(fsm.Definition{
		Name: "confirm", Initial: "idle", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	c := engine.NewContext(context.Background(), groupEvent(), &captureEmitter{})
	if _, err := mgr.Begin(context.Background(), c, "confirm"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	return r, mgr, c
}

func TestAwaitChoiceRollbackOnFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("save failure rolls back tokens", func(t *testing.T) {
		injected := errors.New("session save failed")
		store := &hookStore{Store: state.NewMemory()}
		r, mgr, c := newStoreBackedChoice(t, store)
		em := &captureEmitter{}
		c = engine.NewContext(ctx, c.Event(), em)
		store.setCAS(func(namespace, key string, _, _ []byte) error {
			if namespace == "fsm" && strings.HasPrefix(key, "confirm/") {
				return injected
			}
			return nil
		})
		tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if !errors.Is(err, injected) || tokens != nil {
			t.Fatalf("AwaitChoice save failure = (%v, %v)", tokens, err)
		}
		if len(em.snapshot()) != 0 {
			t.Fatalf("effects emitted despite save failure: %+v", em.snapshot())
		}
		putTokens := store.tokensPut()
		if len(putTokens) != 2 {
			t.Fatalf("expected 2 registered tokens before failure, got %v", putTokens)
		}
		if items := store.remainingTokenRecords(t); len(items) != 0 {
			t.Fatalf("save failure left orphan token records: %+v", items)
		}
		store.setCAS(nil)
		for _, token := range putTokens {
			res, err := r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-"+token, "i-"+token), em))
			if err != nil || res.Outcome != OutcomeUnknown || res.Handled {
				t.Fatalf("orphan token after save failure route = %+v, %v", res, err)
			}
		}
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get session: %v", err)
		}
		if sess.State != "idle" || len(sess.Data) != 0 {
			t.Fatalf("session changed despite save failure: %+v", sess)
		}
	})

	t.Run("emit failure rolls back tokens and restores pending state", func(t *testing.T) {
		injected := errors.New("emit failed")
		store := &hookStore{Store: state.NewMemory()}
		r, mgr, c := newStoreBackedChoice(t, store)
		em := &failingEmitter{err: injected}
		c = engine.NewContext(ctx, c.Event(), em)

		// 预先写入一个旧待选项，验证 emit 失败后恢复旧状态而不是残留新选项。
		previous := `{"options":[{"value":"prev","label":"Prev"}],"tokens":["old-token"]}`
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		sess.Set(pendingChoiceKey, previous)
		if err := mgr.Save(ctx, sess); err != nil {
			t.Fatalf("Save previous pending: %v", err)
		}

		tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if !errors.Is(err, injected) || tokens != nil {
			t.Fatalf("AwaitChoice emit failure = (%v, %v)", tokens, err)
		}
		putTokens := store.tokensPut()
		if len(putTokens) != 2 {
			t.Fatalf("expected 2 tokens registered before emit failure, got %v", putTokens)
		}
		if items := store.remainingTokenRecords(t); len(items) != 0 {
			t.Fatalf("emit failure left orphan token records: %+v", items)
		}
		for _, token := range putTokens {
			res, err := r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-"+token, "i-"+token), em))
			if err != nil || res.Outcome != OutcomeUnknown || res.Handled {
				t.Fatalf("orphan token after emit failure route = %+v, %v", res, err)
			}
		}
		reloaded, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get after emit failure: %v", err)
		}
		if reloaded.State != "idle" {
			t.Fatalf("state changed on emit failure: %q", reloaded.State)
		}
		choices, ok := PendingChoices(reloaded)
		if !ok || len(choices) != 1 || choices[0].Value != "prev" {
			t.Fatalf("previous pending choices not restored: %+v, %v", choices, ok)
		}
	})

	t.Run("partial registration failure rolls back earlier tokens", func(t *testing.T) {
		injected := errors.New("second token put failed")
		store := &hookStore{Store: state.NewMemory()}
		r, mgr, c := newStoreBackedChoice(t, store)
		em := &captureEmitter{}
		c = engine.NewContext(ctx, c.Event(), em)
		var tokenPuts atomic.Int32
		store.setPut(func(namespace, key string) error {
			if namespace == Namespace && strings.HasPrefix(key, "token:") {
				if tokenPuts.Add(1) == 2 {
					return injected
				}
			}
			return nil
		})
		tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
			Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
			TTL:     time.Minute,
			Buttons: true,
		})
		if !errors.Is(err, injected) || tokens != nil {
			t.Fatalf("AwaitChoice partial registration = (%v, %v)", tokens, err)
		}
		if len(em.snapshot()) != 0 {
			t.Fatalf("effects emitted despite registration failure: %+v", em.snapshot())
		}
		putTokens := store.tokensPut()
		if len(putTokens) != 1 {
			t.Fatalf("expected first token persisted before failure, got %v", putTokens)
		}
		if items := store.remainingTokenRecords(t); len(items) != 0 {
			t.Fatalf("partial registration left orphan token records: %+v", items)
		}
		res, err := r.Route(engine.NewContext(ctx, clickEvent(putTokens[0], "c1", "u1", "d-partial", "i-partial"), em))
		if err != nil || res.Outcome != OutcomeUnknown || res.Handled {
			t.Fatalf("orphan first token route = %+v, %v", res, err)
		}
		sess, err := mgr.Get(ctx, c, "confirm")
		if err != nil {
			t.Fatalf("Get session: %v", err)
		}
		if _, ok := PendingChoices(sess); ok {
			t.Fatal("pending choices persisted despite registration failure")
		}
	})
}

func TestTokenFromEventMalformedExtraFallback(t *testing.T) {
	ev := clickEvent("text-token", "c1", "u1", "d-mal", "i-mal")
	ev.Segments = []event.Segment{
		{Type: event.SegmentText, Text: "text-token", Extra: map[string]jsonx.RawMessage{
			"callback_data": jsonx.RawMessage(`{bad`),
			"custom_id":     jsonx.RawMessage(`""`),
			"button_id":     jsonx.RawMessage(`123`),
		}},
	}
	if got := TokenFromEvent(ev); got != "text-token" {
		t.Fatalf("TokenFromEvent malformed extra = %q, want text-token", got)
	}
}
