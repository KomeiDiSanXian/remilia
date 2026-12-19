package interaction

// 回归/增强 #559：可恢复持久化交互描述符、跨重启 Router/Host 重建、损坏/未知
// 描述符安全拒绝、TTL 清理、并发单次消费语义，以及 memory/file/sqlite/Redis
// 后端上的 AwaitChoice 重启恢复。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func TestInteractionHandlerDescriptorValidation559(t *testing.T) {
	valid := HandlerDescriptor{
		Version: HandlerDescriptorVersion,
		Kind:    "custom.kind-1",
		Params:  map[string]string{"machine": "确认"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}
	cases := []struct {
		name string
		desc HandlerDescriptor
		want error
	}{
		{"zero version", HandlerDescriptor{Kind: "k"}, ErrUnsupportedHandlerDescriptor},
		{"future version", HandlerDescriptor{Version: 99, Kind: "k"}, ErrUnsupportedHandlerDescriptor},
		{"empty kind", HandlerDescriptor{Version: 1}, ErrInvalidHandlerDescriptor},
		{"bad kind chars", HandlerDescriptor{Version: 1, Kind: "bad kind"}, ErrInvalidHandlerDescriptor},
		{"long kind", HandlerDescriptor{Version: 1, Kind: strings.Repeat("a", 65)}, ErrInvalidHandlerDescriptor},
		{"empty param key", HandlerDescriptor{Version: 1, Kind: "k", Params: map[string]string{"": "v"}}, ErrInvalidHandlerDescriptor},
		{"bad param key", HandlerDescriptor{Version: 1, Kind: "k", Params: map[string]string{"bad key": "v"}}, ErrInvalidHandlerDescriptor},
		{"nul param value", HandlerDescriptor{Version: 1, Kind: "k", Params: map[string]string{"v": "a\x00b"}}, ErrInvalidHandlerDescriptor},
		{"invalid utf8", HandlerDescriptor{Version: 1, Kind: "k", Params: map[string]string{"v": string([]byte{0xff})}}, ErrInvalidHandlerDescriptor},
		{"long value", HandlerDescriptor{Version: 1, Kind: "k", Params: map[string]string{"v": strings.Repeat("x", 4097)}}, ErrInvalidHandlerDescriptor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.desc.Validate()
			if !errors.Is(err, tc.want) {
				t.Fatalf("Validate() = %v, want %v", err, tc.want)
			}
		})
	}
	tooMany := HandlerDescriptor{Version: 1, Kind: "k", Params: make(map[string]string)}
	for i := range 33 {
		tooMany.Params[fmt.Sprintf("p%d", i)] = "v"
	}
	if err := tooMany.Validate(); !errors.Is(err, ErrInvalidHandlerDescriptor) {
		t.Fatalf("too many params error = %v", err)
	}

	// Engine 注册表拒绝非法 kind，并支持注册/替换/移除。
	eng := engine.New()
	if err := eng.RegisterResumableInteractionHandler("bad kind", nil); !errors.Is(err, engine.ErrInteractionDescriptorInvalid) {
		t.Fatalf("invalid kind register = %v", err)
	}
	factory := func(context.Context, engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
		return func(*engine.Context, string) error { return nil }, nil
	}
	if err := eng.RegisterResumableInteractionHandler("custom.kind-1", factory); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got, ok := eng.ResumableInteractionHandler("custom.kind-1"); !ok || got == nil {
		t.Fatal("registered factory missing")
	}
	if err := eng.RegisterResumableInteractionHandler("custom.kind-1", nil); err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if _, ok := eng.ResumableInteractionHandler("custom.kind-1"); ok {
		t.Fatal("unregistered factory still present")
	}
}

func TestResumableInteractionRehydratesAcrossRouterRestart559(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	now := base
	nowFn := func() time.Time { return now }

	var oldCalls, newCalls atomic.Int32
	eng1 := engine.New()
	r1 := NewRouter(Options{Store: store, Engine: eng1, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
	token, err := r1.RegisterInteraction(ctx, groupEvent(), engine.InteractionSpec{
		Payload:   "work-value",
		TTL:       time.Hour,
		SingleUse: true,
		HandlerDescriptor: &engine.InteractionHandlerDescriptor{
			Version: HandlerDescriptorVersion,
			Kind:    "custom.work",
			Params:  map[string]string{"k": "v"},
		},
	}, func(*engine.Context, string) error {
		oldCalls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	raw, err := store.Get(ctx, Namespace, Key(token))
	if err != nil {
		t.Fatalf("persisted token: %v", err)
	}
	var persisted Record
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode persisted record: %v", err)
	}
	if persisted.HandlerDescriptor == nil || persisted.HandlerDescriptor.Version != 1 ||
		persisted.HandlerDescriptor.Kind != "custom.work" || persisted.HandlerDescriptor.Params["k"] != "v" {
		t.Fatalf("persisted descriptor = %+v", persisted.HandlerDescriptor)
	}

	// 新进程：新 Engine + 新 Router 共享状态后端，工厂重建 handler。
	eng2 := engine.New()
	var sawDesc atomic.Value
	if err := eng2.RegisterResumableInteractionHandler("custom.work",
		func(_ context.Context, desc engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
			sawDesc.Store(desc)
			return func(ic *engine.Context, value string) error {
				newCalls.Add(1)
				return ic.Reply(event.Segment{Type: event.SegmentText, Text: "resumed:" + value})
			}, nil
		}); err != nil {
		t.Fatalf("register factory: %v", err)
	}
	r2 := NewRouter(Options{Store: store, Engine: eng2, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
	em := &captureEmitter{}
	res, err := r2.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-resume", "i-resume"), em))
	if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "work-value" {
		t.Fatalf("resumed route = %+v, %v", res, err)
	}
	if oldCalls.Load() != 0 || newCalls.Load() != 1 {
		t.Fatalf("handler calls old=%d new=%d, want 0/1", oldCalls.Load(), newCalls.Load())
	}
	eff, ok := em.last()
	if !ok || eff.Message.Segments[0].Text != "resumed:work-value" {
		t.Fatalf("resumed reply = %+v", em.effects)
	}
	desc, _ := sawDesc.Load().(engine.InteractionHandlerDescriptor)
	if desc.Kind != "custom.work" || desc.Params["k"] != "v" {
		t.Fatalf("factory descriptor = %+v", desc)
	}

	// 重放：单次 token 消费标记跨重启有效，不再执行。
	em2 := &captureEmitter{}
	res, err = r2.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-replay", "i-replay"), em2))
	if err != nil || res.Handled || res.Outcome != OutcomeReplayed {
		t.Fatalf("replay after restart = %+v, %v", res, err)
	}
	if newCalls.Load() != 1 || len(em2.effects) != 0 {
		t.Fatalf("replay executed handler: calls=%d effects=%d", newCalls.Load(), len(em2.effects))
	}
}

func TestResumableInteractionRejectsUnknownCorruptAndLegacyDescriptors559(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := state.NewMemory()
	var calls atomic.Int32
	eng := engine.New()
	if err := eng.RegisterResumableInteractionHandler("known.kind",
		func(context.Context, engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
			return func(*engine.Context, string) error {
				calls.Add(1)
				return nil
			}, nil
		}); err != nil {
		t.Fatalf("register: %v", err)
	}
	r := NewRouter(Options{Store: store, Engine: eng, Now: func() time.Time { return now }})
	reg := r.Registry()

	register := func(desc *HandlerDescriptor) string {
		t.Helper()
		rec, err := reg.Register(ctx, Record{
			Chat: "c1", User: "u1", Payload: "v", SingleUse: true,
			Expires: now.Add(time.Hour), HandlerDescriptor: desc,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		return rec.Token
	}
	route := func(token, dedup string) (Result, error) {
		t.Helper()
		return r.Route(engine.NewContext(ctx, clickEvent(token, "c1", "u1", "d-"+dedup, "i-"+dedup), nil))
	}

	// 旧记录（无描述符）保持 ErrNoHandler。
	legacy := register(nil)
	res, err := route(legacy, "legacy")
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler || !errors.Is(res.Err, ErrNoHandler) {
		t.Fatalf("legacy descriptor = %+v, %v", res, err)
	}
	// 未知 kind -> no_handler + typed ErrHandlerKindUnregistered。
	unknown := register(&HandlerDescriptor{Version: 1, Kind: "missing.kind"})
	res, err = route(unknown, "unknown")
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler ||
		!errors.Is(res.Err, ErrNoHandler) || !errors.Is(res.Err, ErrHandlerKindUnregistered) {
		t.Fatalf("unknown kind = %+v, %v", res, err)
	}
	// 版本不支持/字段非法 -> no_handler + typed 错误。
	for i, desc := range []*HandlerDescriptor{
		{Version: 99, Kind: "known.kind"},
		{Version: 1, Kind: "bad kind"},
		{Version: 1, Kind: "known.kind", Params: map[string]string{"bad key": "v"}},
	} {
		token := register(desc)
		res, err = route(token, fmt.Sprintf("invalid-%d", i))
		if err != nil || res.Handled || res.Outcome != OutcomeNoHandler || !errors.Is(res.Err, ErrNoHandler) {
			t.Fatalf("invalid descriptor %d = %+v, %v", i, res, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("handler executed %d times for invalid descriptors", calls.Load())
	}
	// 被拒绝的记录不得被消费：消费标记仍为空。
	for _, token := range []string{legacy, unknown} {
		rec, err := reg.Get(ctx, token)
		if err != nil || !rec.ConsumedAt.IsZero() {
			t.Fatalf("record %s consumed by rejection: %+v, %v", token, rec, err)
		}
	}

	// 存储中的描述符字段为错误 JSON 类型：记录其余部分仍可解码，但按 typed no_handler 拒绝。
	badField := register(&HandlerDescriptor{Version: 1, Kind: "known.kind"})
	badRaw := []byte(fmt.Sprintf(
		`{"token":%q,"chat":"c1","user":"u1","payload":"v","single_use":true,"expires":%q,"handler_descriptor":"not-an-object"}`,
		badField, now.Add(time.Hour).Format(time.RFC3339Nano)))
	if err := store.Put(ctx, Namespace, Key(badField), badRaw); err != nil {
		t.Fatalf("Put malformed descriptor field: %v", err)
	}
	res, err = route(badField, "bad-field")
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler ||
		!errors.Is(res.Err, ErrNoHandler) || !errors.Is(res.Err, ErrInvalidHandlerDescriptor) {
		t.Fatalf("malformed descriptor field = %+v, %v", res, err)
	}
	// 未知未来字段仍按 schema 只增不改读取。
	future := register(&HandlerDescriptor{Version: 1, Kind: "known.kind"})
	futureRaw, err := store.Get(ctx, Namespace, Key(future))
	if err != nil {
		t.Fatalf("get future record: %v", err)
	}
	var m map[string]any
	if err := jsonx.Unmarshal(futureRaw, &m); err != nil {
		t.Fatalf("decode future record: %v", err)
	}
	m["future_field"] = map[string]any{"x": 1}
	rawFuture, err := jsonx.Marshal(m)
	if err != nil {
		t.Fatalf("encode future record: %v", err)
	}
	if err := store.Put(ctx, Namespace, Key(future), rawFuture); err != nil {
		t.Fatalf("put future record: %v", err)
	}
	res, err = route(future, "future")
	if err != nil || !res.Handled || calls.Load() != 1 {
		t.Fatalf("future-compatible record = %+v, %v (calls=%d)", res, err, calls.Load())
	}
}

func TestResumableInteractionFactoryStoreErrorPropagatesAndRetries559(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	eng := engine.New()
	var fail atomic.Bool
	fail.Store(true)
	backendErr := errors.New("backend down")
	if err := eng.RegisterResumableInteractionHandler("store.kind",
		func(context.Context, engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
			if fail.Load() {
				return nil, backendErr
			}
			return func(ic *engine.Context, value string) error {
				return ic.Reply(event.Segment{Type: event.SegmentText, Text: "ok:" + value})
			}, nil
		}); err != nil {
		t.Fatalf("register: %v", err)
	}
	r := NewRouter(Options{Store: store, Engine: eng, Now: func() time.Time { return now }})
	rec, err := r.Registry().Register(ctx, Record{
		Chat: "c1", User: "u1", Payload: "v", SingleUse: true,
		Expires:           now.Add(time.Hour),
		HandlerDescriptor: &HandlerDescriptor{Version: 1, Kind: "store.kind"},
	})
	if err != nil {
		t.Fatalf("Registry.Register: %v", err)
	}
	// 首次点击：工厂存储错误作为 Route error 返回，并释放 InteractionID claim。
	ev := clickEvent(rec.Token, "c1", "u1", "d-retry", "i-retry")
	res, err := r.Route(engine.NewContext(ctx, ev, nil))
	if !errors.Is(err, backendErr) || res.Handled {
		t.Fatalf("factory error route = %+v, %v; want backendErr", res, err)
	}
	// 后端恢复后同一交互 ID 重试可以执行（claim 已释放），且只消费一次。
	fail.Store(false)
	em := &captureEmitter{}
	res, err = r.Route(engine.NewContext(ctx, clickEvent(rec.Token, "c1", "u1", "d-retry", "i-retry"), em))
	if err != nil || !res.Handled {
		t.Fatalf("retry after recovery = %+v, %v", res, err)
	}
	if eff, ok := em.last(); !ok || eff.Message.Segments[0].Text != "ok:v" {
		t.Fatalf("retry reply = %+v", em.effects)
	}
	// 重试成功后同一交互 ID 重复投递按 duplicate 拒绝。
	before := len(em.effects)
	res, err = r.Route(engine.NewContext(ctx, clickEvent(rec.Token, "c1", "u1", "d-retry", "i-retry"), em))
	if err != nil || res.Handled || res.Outcome != OutcomeDuplicate || len(em.effects) != before {
		t.Fatalf("duplicate after retry = %+v, %v", res, err)
	}
}

func TestResumableInteractionTTLCleanupAndRejection559(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	store := state.NewMemoryWithClock(nowFn)
	var calls atomic.Int32
	eng := engine.New()
	if err := eng.RegisterResumableInteractionHandler("ttl.kind",
		func(context.Context, engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
			return func(*engine.Context, string) error {
				calls.Add(1)
				return nil
			}, nil
		}); err != nil {
		t.Fatalf("register: %v", err)
	}
	r := NewRouter(Options{Store: store, Engine: eng, Now: nowFn})
	rec, err := r.Registry().Register(ctx, Record{
		Chat: "c1", User: "u1", Payload: "v", SingleUse: true,
		Expires:           now.Add(time.Minute),
		HandlerDescriptor: &HandlerDescriptor{Version: 1, Kind: "ttl.kind"},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	now = now.Add(2 * time.Minute)
	res, err := r.Route(engine.NewContext(ctx, clickEvent(rec.Token, "c1", "u1", "d-exp", "i-exp"), nil))
	if err != nil || res.Handled || calls.Load() != 0 {
		t.Fatalf("expired resumable route = %+v, %v calls=%d", res, err, calls.Load())
	}
	if res.Outcome != OutcomeExpired && res.Outcome != OutcomeUnknown {
		t.Fatalf("expired outcome = %q, want expired/unknown", res.Outcome)
	}
	items, err := store.List(ctx, Namespace, "token:", 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expired token records retained past TTL: %+v", items)
	}
}

func TestResumableInteractionConcurrentClicksAcrossRestartSingleWinner559(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	eng := engine.New()
	var calls atomic.Int32
	if err := eng.RegisterResumableInteractionHandler("concurrent.kind",
		func(context.Context, engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
			return func(ic *engine.Context, _ string) error {
				calls.Add(1)
				return ic.Reply(event.Segment{Type: event.SegmentText, Text: "done"})
			}, nil
		}); err != nil {
		t.Fatalf("register: %v", err)
	}
	r1 := NewRouter(Options{Store: store, Now: func() time.Time { return now }})
	registered, err := r1.Registry().Register(ctx, Record{
		Chat: "c1", User: "u1", Payload: "v", SingleUse: true,
		Expires:           now.Add(time.Hour),
		HandlerDescriptor: &HandlerDescriptor{Version: 1, Kind: "concurrent.kind"},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	token := registered.Token
	// 新 Router 重启后并发点击：barrier 强制同时进入 Route，CAS 只允许一个赢家。
	r2 := NewRouter(Options{Store: store, Engine: eng, Now: func() time.Time { return now }})
	const workers = 8
	start := make(chan struct{})
	results := make([]Result, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ev := clickEvent(token, "c1", "u1", fmt.Sprintf("d-conc-%d", i), fmt.Sprintf("i-conc-%d", i))
			results[i], errs[i] = r2.Route(engine.NewContext(ctx, ev, &captureEmitter{}))
		}(i)
	}
	close(start)
	wg.Wait()
	handled, replayed := 0, 0
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d err = %v", i, errs[i])
		}
		switch results[i].Outcome {
		case OutcomeHandled:
			handled++
		case OutcomeReplayed:
			replayed++
		default:
			t.Fatalf("worker %d outcome = %+v", i, results[i])
		}
	}
	if handled != 1 || replayed != workers-1 || calls.Load() != 1 {
		t.Fatalf("concurrent winners handled=%d replayed=%d calls=%d, want 1/%d/1", handled, replayed, calls.Load(), workers-1)
	}
}

type resumableChoiceBackend559 struct {
	name string
	open func(t *testing.T) (state.Store, func() state.Store)
}

func resumableChoiceBackends559() []resumableChoiceBackend559 {
	return []resumableChoiceBackend559{
		{
			name: "memory",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				st := state.NewMemory()
				return st, func() state.Store { return st }
			},
		},
		{
			name: "file",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				dir := t.TempDir()
				st, err := filestore.Open(filestore.Config{Dir: dir})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return st, func() state.Store {
					st2, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("filestore.Open reopen: %v", err)
					}
					return st2
				}
			},
		},
		{
			name: "sqlite",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				path := filepath.Join(t.TempDir(), "interaction-559.db")
				st, err := sqlitestore.Open(sqlitestore.Config{Path: path})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				return st, func() state.Store {
					if err := st.Close(); err != nil {
						t.Fatalf("sqlitestore.Close: %v", err)
					}
					st2, err := sqlitestore.Open(sqlitestore.Config{Path: path})
					if err != nil {
						t.Fatalf("sqlitestore.Open reopen: %v", err)
					}
					t.Cleanup(func() { _ = st2.Close() })
					return st2
				}
			},
		},
		{
			name: "redis",
			open: func(t *testing.T) (state.Store, func() state.Store) {
				raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
				if raw == "" {
					t.Skip("REDIS_URL not set; Redis interaction state integration skipped (CI service runs it)")
				}
				opt, err := redis.ParseURL(raw)
				if err != nil {
					t.Fatalf("redis.ParseURL: %v", err)
				}
				client := redis.NewClient(opt)
				pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.Ping(pingCtx).Err(); err != nil {
					_ = client.Close()
					t.Fatalf("redis ping: %v", err)
				}
				prefix := testutil.UniqueName(t, "testinteraction559:") + ":"
				openStore := func() state.Store {
					st, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
					if err != nil {
						t.Fatalf("redisstore.Open: %v", err)
					}
					return st
				}
				st := openStore()
				t.Cleanup(func() {
					cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cleanupCancel()
					iter := client.Scan(cleanupCtx, 0, escapeRedisTestGlob(prefix)+"*", 128).Iterator()
					var keys []string
					for key := range iter.Vals(cleanupCtx) {
						keys = append(keys, key)
					}
					if len(keys) > 0 {
						_ = client.Del(cleanupCtx, keys...).Err()
					}
					_ = client.Close()
				})
				return st, openStore
			},
		},
	}
}

func escapeRedisTestGlob(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestAwaitChoiceResumableRestartBackends559(t *testing.T) {
	for _, backend := range resumableChoiceBackends559() {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
			var nowMu sync.Mutex
			now := base
			nowFn := func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}
			store1, reopen := backend.open(t)
			mgr1 := fsm.New(store1).SetClock(nowFn)
			if err := mgr1.Register(fsm.Definition{
				Name: "confirm", Initial: "idle", TTL: 2 * time.Hour,
				Handler: func(*engine.Context, *fsm.Session) error { return nil },
			}); err != nil {
				t.Fatalf("fsm Register: %v", err)
			}
			r1 := NewRouter(Options{Store: store1, FSM: mgr1, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
			em1 := &captureEmitter{}
			c1 := engine.NewContext(ctx, groupEvent(), em1)
			tokens, err := r1.AwaitChoice(c1, mgr1, "confirm", AwaitChoiceOptions{
				Prompt:  "选择操作",
				Options: []Choice{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}},
				TTL:     time.Hour,
				Buttons: true,
			})
			if err != nil {
				t.Fatalf("AwaitChoice: %v", err)
			}
			rec, err := r1.Registry().Get(ctx, tokens[1])
			if err != nil {
				t.Fatalf("Get token: %v", err)
			}
			if rec.HandlerDescriptor == nil || rec.HandlerDescriptor.Version != 1 ||
				rec.HandlerDescriptor.Kind != HandlerKindChoice ||
				rec.HandlerDescriptor.Params["machine"] != "confirm" ||
				rec.ChoiceLabel != "B" || rec.ChoiceGeneration == "" {
				t.Fatalf("choice record descriptor = %+v descriptor=%+v", rec, rec.HandlerDescriptor)
			}

			// 模拟进程重启：重新打开后端并重建 FSM Manager 与 Router。
			store2 := reopen()
			mgr2 := fsm.New(store2).SetClock(nowFn)
			if err := mgr2.Register(fsm.Definition{
				Name: "confirm", Initial: "idle", TTL: 2 * time.Hour,
				Handler: func(*engine.Context, *fsm.Session) error { return nil },
			}); err != nil {
				t.Fatalf("fsm Register after restart: %v", err)
			}
			r2 := NewRouter(Options{Store: store2, FSM: mgr2, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
			em2 := &captureEmitter{}

			// 错误用户/会话仍被拒绝且不推进状态。
			for _, tc := range []struct {
				chat, user string
				want       Outcome
			}{
				{"c1", "intruder", OutcomeWrongUser},
				{"other-chat", "u1", OutcomeWrongChat},
			} {
				res, err := routeChoiceClick(t, r2, em2, tokens[1], tc.chat, tc.user, "restart-wrong-"+string(tc.want))
				if err != nil || res.Handled || res.Outcome != tc.want {
					t.Fatalf("rebind %s = %+v, %v; want %s", tc.want, res, err, tc.want)
				}
			}
			// 正确点击：应用一次状态推进并回复。
			res, err := routeChoiceClick(t, r2, em2, tokens[1], "c1", "u1", "restart-ok")
			if err != nil || !res.Handled || res.Outcome != OutcomeHandled || res.Value != "b" {
				t.Fatalf("resumed choice click = %+v, %v", res, err)
			}
			if eff, ok := em2.last(); !ok || !strings.Contains(eff.Message.Segments[0].Text, "已选择：B") {
				t.Fatalf("resumed choice reply = %+v", em2.effects)
			}
			c2 := engine.NewContext(ctx, groupEvent(), em2)
			sess, err := mgr2.Get(ctx, c2, "confirm")
			if err != nil || sess.State != "b" || len(sess.Data) != 0 {
				t.Fatalf("session after resumed click = %+v, %v", sess, err)
			}
			// 重放已消费 token：不再次推进/回复。
			beforeEffects := len(em2.effects)
			res, err = routeChoiceClick(t, r2, em2, tokens[1], "c1", "u1", "restart-replay")
			if err != nil || res.Handled || res.Outcome != OutcomeReplayed || len(em2.effects) != beforeEffects {
				t.Fatalf("replay resumed choice = %+v, %v effects=%d", res, err, len(em2.effects))
			}
			// 另一 token 对应的待选已清除：返回 stale 且不改状态。
			res, err = routeChoiceClick(t, r2, em2, tokens[0], "c1", "u1", "restart-stale")
			if err != nil || res.Handled || res.Outcome != OutcomeStale {
				t.Fatalf("stale sibling choice = %+v, %v", res, err)
			}
			sess, err = mgr2.Get(ctx, c2, "confirm")
			if err != nil || sess.State != "b" {
				t.Fatalf("state mutated by stale sibling = %+v, %v", sess, err)
			}
		})
	}
}

func TestAwaitChoiceResumableCorruptDescriptorAndTTLExpiry559(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	mgr := fsm.New(store).SetClock(nowFn)
	if err := mgr.Register(fsm.Definition{
		Name: "confirm", Initial: "idle", TTL: 2 * time.Hour,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r := NewRouter(Options{Store: store, FSM: mgr, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
	em := &captureEmitter{}
	c := engine.NewContext(ctx, groupEvent(), em)
	tokens, err := r.AwaitChoice(c, mgr, "confirm", AwaitChoiceOptions{
		Options: []Choice{{Value: "a", Label: "A"}},
		TTL:     time.Minute,
		Buttons: true,
	})
	if err != nil {
		t.Fatalf("AwaitChoice: %v", err)
	}
	// 篡改持久化 token 的描述符版本为不支持：点击安全拒绝且不改状态。
	raw, err := store.Get(ctx, Namespace, Key(tokens[0]))
	if err != nil {
		t.Fatalf("Get token record: %v", err)
	}
	var rec Record
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	rec.HandlerDescriptor.Version = 77
	tampered, err := jsonx.Marshal(rec)
	if err != nil {
		t.Fatalf("encode tampered: %v", err)
	}
	if err := store.Put(ctx, Namespace, Key(tokens[0]), tampered); err != nil {
		t.Fatalf("Put tampered: %v", err)
	}
	// 新 Router 模拟重启，强制从持久化描述符恢复，不能使用旧闭包。
	r2 := NewRouter(Options{Store: store, FSM: mgr, Now: nowFn, Tenant: "t", Platform: "test", Account: "a"})
	res, err := routeChoiceClick(t, r2, em, tokens[0], "c1", "u1", "corrupt-descriptor")
	if err != nil || res.Handled || res.Outcome != OutcomeNoHandler ||
		!errors.Is(res.Err, ErrNoHandler) || !errors.Is(res.Err, ErrUnsupportedHandlerDescriptor) {
		t.Fatalf("corrupt descriptor click = %+v, %v", res, err)
	}
	sess, err := mgr.Get(ctx, c, "confirm")
	if err != nil || sess.State != "idle" || len(pendingChoicesMust(t, sess)) != 1 {
		t.Fatalf("session mutated by corrupt descriptor click: %+v, %v", sess, err)
	}
	now = now.Add(2 * time.Minute)
	res, err = routeChoiceClick(t, r2, em, tokens[0], "c1", "u1", "expired-descriptor")
	if err != nil || res.Handled || res.Outcome != OutcomeExpired {
		t.Fatalf("expired descriptor click = %+v, %v", res, err)
	}
}

func pendingChoicesMust(t *testing.T, sess *fsm.Session) []Choice {
	t.Helper()
	choices, ok := PendingChoices(sess)
	if !ok {
		t.Fatal("pending choices missing")
	}
	return choices
}
