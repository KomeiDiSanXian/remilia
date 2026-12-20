package verifycode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

// 本文件是 #691 / #692 的确定性回归测试基础设施：可注入故障的 state 包装、
// 可失败 emitter、日志/审计/指标捕获，以及 memory/file/sqlite(+Redis env-gated)
// 后端矩阵。所有测试都不使用 time.Sleep。

var (
	errVCBackend = errors.New("injected verifycode backend failure 691/692")
	errVCEmit    = errors.New("injected verifycode emit failure 691/692")
)

// vcFaultStore 包装任意 state.Store 并支持按操作注入确定性错误、before 钩子
// 与调用计数。它实现 CondDelete（转发到底层或回退 state.DeleteIf）。
type vcFaultStore struct {
	state.Store
	mu           sync.Mutex
	failGet      func(context.Context, string, string) error
	failPut      func(context.Context, string, string, []byte) error
	failCAS      func(context.Context, string, string, []byte, []byte) error
	beforeCAS    func(context.Context, string, string)
	failDelete   func(context.Context, string, string) error
	failDeleteIf func(context.Context, string, string, []byte) error
	getCalls     atomic.Int64
	casCalls     atomic.Int64
	deleteIf     atomic.Int64
}

func (s *vcFaultStore) setFailGet(fn func(context.Context, string, string) error) {
	s.mu.Lock()
	s.failGet = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) setFailPut(fn func(context.Context, string, string, []byte) error) {
	s.mu.Lock()
	s.failPut = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) setFailCAS(fn func(context.Context, string, string, []byte, []byte) error) {
	s.mu.Lock()
	s.failCAS = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) setBeforeCAS(fn func(context.Context, string, string)) {
	s.mu.Lock()
	s.beforeCAS = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) setFailDelete(fn func(context.Context, string, string) error) {
	s.mu.Lock()
	s.failDelete = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) setFailDeleteIf(fn func(context.Context, string, string, []byte) error) {
	s.mu.Lock()
	s.failDeleteIf = fn
	s.mu.Unlock()
}

func (s *vcFaultStore) clearFaults() {
	s.mu.Lock()
	s.failGet = nil
	s.failPut, s.failCAS, s.beforeCAS = nil, nil, nil
	s.failDelete, s.failDeleteIf = nil, nil
	s.mu.Unlock()
}

func (s *vcFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.getCalls.Add(1)
	s.mu.Lock()
	fail := s.failGet
	s.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, namespace, key); err != nil {
			return nil, err
		}
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *vcFaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	fail := s.failPut
	s.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, namespace, key, value); err != nil {
			return err
		}
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *vcFaultStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	s.casCalls.Add(1)
	s.mu.Lock()
	before, fail := s.beforeCAS, s.failCAS
	s.mu.Unlock()
	if before != nil {
		before(ctx, namespace, key)
	}
	if fail != nil {
		if err := fail(ctx, namespace, key, old, new); err != nil {
			return false, err
		}
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s *vcFaultStore) Delete(ctx context.Context, namespace, key string) error {
	s.mu.Lock()
	fail := s.failDelete
	s.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, namespace, key); err != nil {
			return err
		}
	}
	return s.Store.Delete(ctx, namespace, key)
}

func (s *vcFaultStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	return s.Store.List(ctx, namespace, prefix, limit)
}

func (s *vcFaultStore) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	s.deleteIf.Add(1)
	s.mu.Lock()
	fail := s.failDeleteIf
	s.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, namespace, key, old); err != nil {
			return false, err
		}
	}
	if cond, ok := s.Store.(state.CondDelete); ok {
		return cond.DeleteIf(ctx, namespace, key, old)
	}
	return state.DeleteIf(ctx, s.Store, namespace, key, old)
}

// vcNoCondFaultStore 只暴露基础 Store 方法（不实现 CondDelete），用于验证
// state.DeleteIf 的 Get+比较+Delete 回退路径同样传播持久化错误且不误删。
type vcNoCondFaultStore struct {
	inner *vcFaultStore
}

func (s *vcNoCondFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	return s.inner.Get(ctx, namespace, key)
}

func (s *vcNoCondFaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	return s.inner.Put(ctx, namespace, key, value, opts...)
}

func (s *vcNoCondFaultStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	return s.inner.CAS(ctx, namespace, key, old, new)
}

func (s *vcNoCondFaultStore) Delete(ctx context.Context, namespace, key string) error {
	return s.inner.Delete(ctx, namespace, key)
}

func (s *vcNoCondFaultStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	return s.inner.List(ctx, namespace, prefix, limit)
}

// vcTestEmitter 记录尝试与成功提交的 effects，并支持按 effect 注入失败。
type vcTestEmitter struct {
	mu        sync.Mutex
	attempted []effect.Effect
	delivered []effect.Effect
	fail      func(effect.Effect) error
}

func (e *vcTestEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.attempted = append(e.attempted, eff)
	fail := e.fail
	e.mu.Unlock()
	if fail != nil {
		if err := fail(eff); err != nil {
			return err
		}
	}
	e.mu.Lock()
	e.delivered = append(e.delivered, eff)
	e.mu.Unlock()
	return nil
}

func (e *vcTestEmitter) setFail(fn func(effect.Effect) error) {
	e.mu.Lock()
	e.fail = fn
	e.mu.Unlock()
}

func (e *vcTestEmitter) attemptedSnapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.attempted...)
}

func (e *vcTestEmitter) deliveredSnapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.delivered...)
}

func (e *vcTestEmitter) takeDelivered() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]effect.Effect(nil), e.delivered...)
	e.delivered = nil
	return out
}

// vcAuditCapture 捕获插件写入的结构化审计记录。
type vcAuditCapture struct {
	mu   sync.Mutex
	recs []plugin.AuditRecord
}

func (a *vcAuditCapture) record(rec plugin.AuditRecord) {
	cp := rec
	if rec.Meta != nil {
		cp.Meta = maps.Clone(rec.Meta)
	}
	a.mu.Lock()
	a.recs = append(a.recs, cp)
	a.mu.Unlock()
}

func (a *vcAuditCapture) snapshot() []plugin.AuditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]plugin.AuditRecord, len(a.recs))
	for i, rec := range a.recs {
		cp := rec
		if rec.Meta != nil {
			cp.Meta = maps.Clone(rec.Meta)
		}
		out[i] = cp
	}
	return out
}

type vcLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *vcLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *vcLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type vcHarness struct {
	eng   *engine.Engine
	host  *plugin.Host
	p     *Plugin
	em    *vcTestEmitter
	clock *vcClock
	// base 是绕过故障注入的底层 store，用于断言真实持久化状态。
	base  state.Store
	ext   *plugin.ExtensionRegistry
	audit *vcAuditCapture
	logs  *vcLockedBuffer
	seq   atomic.Uint64
}

type vcHarnessConfig struct {
	store   state.Store
	base    state.Store
	emitter *vcTestEmitter
	clock   *vcClock
}

func newVCHarness(t *testing.T, cfg map[string]any, opts vcHarnessConfig) *vcHarness {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{}
	}
	clk := opts.clock
	if clk == nil {
		clk = newVCClock()
	}
	em := opts.emitter
	if em == nil {
		em = &vcTestEmitter{}
	}
	base := opts.base
	if base == nil {
		base = opts.store
	}
	if base == nil {
		base = state.NewMemory()
	}
	store := opts.store
	if store == nil {
		store = base
	}
	logs := &vcLockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// 去掉真实墙钟时间字段，避免审计/日志脱敏断言受时间戳数字干扰。
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	ext := plugin.NewExtensionRegistry()
	audit := &vcAuditCapture{}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register verifycode: %v", err)
	}
	eng := engine.New()
	eng.SetAuthorizer(vcAllowAll{})
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   reg,
		Engine:     eng,
		State:      store,
		Emitter:    em,
		Config:     map[string]map[string]any{"verifycode": cfg},
		Logger:     logger,
		Extensions: ext,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = host.Stop(context.Background())
	})
	inst, ok := host.Get("verifycode")
	if !ok {
		t.Fatal("verifycode plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("verifycode instance type = %T", inst)
	}
	p.now = clk.Now
	p.audit = audit.record
	return &vcHarness{
		eng: eng, host: host, p: p, em: em, clock: clk,
		base: base, ext: ext, audit: audit, logs: logs,
	}
}

func (h *vcHarness) stop(t *testing.T) {
	t.Helper()
	if err := h.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop verifycode host: %v", err)
	}
}

func (h *vcHarness) newEvent(kind event.Kind, chat, user, text string) event.Event {
	seq := h.seq.Add(1)
	ev := event.Event{
		ID:       fmt.Sprintf("vc-reg-ev-%d", seq),
		DedupKey: fmt.Sprintf("vc-reg-dedup-%d", seq),
		Kind:     kind,
		Seq:      seq,
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Chat:     event.Chat{ID: chat, IsGroup: true},
		Sender:   event.User{ID: user},
	}
	if text != "" {
		ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
	}
	return ev
}

func (h *vcHarness) processCtx(ctx context.Context, ev event.Event) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return h.eng.Process(engine.WithEmitter(ctx, h.em), ev)
}

func (h *vcHarness) process(ev event.Event) error {
	return h.processCtx(context.Background(), ev)
}

func (h *vcHarness) join(t *testing.T, chat, user string) challenge {
	t.Helper()
	if err := h.process(h.newEvent(event.KindMemberJoin, chat, user, "")); err != nil {
		t.Fatalf("join Process: %v", err)
	}
	ch, _, ok := vcStoredChallenge(t, h.base, chat, user)
	if !ok {
		t.Fatalf("join did not persist challenge for %s/%s", chat, user)
	}
	return ch
}

func (h *vcHarness) metricsValue(t *testing.T, suffix string) float64 {
	t.Helper()
	return vcMetricValue(t, h.ext, suffix)
}

func vcMetricValue(t *testing.T, ext *plugin.ExtensionRegistry, suffix string) float64 {
	t.Helper()
	for _, family := range ext.PluginMetrics() {
		if !strings.HasSuffix(family.Name, suffix) {
			continue
		}
		samples, err := family.Collect(context.Background())
		if err != nil {
			t.Fatalf("collect metric %s: %v", family.Name, err)
		}
		var total float64
		for _, sample := range samples {
			total += sample.Value
		}
		return total
	}
	t.Fatalf("metric suffix %q not registered; families=%v", suffix, ext.PluginMetrics())
	return 0
}

func vcSeedChallenge(t *testing.T, store state.Store, chat, user, code string, attempts int, expires time.Time) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(challenge{
		ChatID: chat, UserID: user, Code: code, Attempts: attempts, Expires: expires,
	})
	if err != nil {
		t.Fatalf("marshal seed challenge: %v", err)
	}
	vcPutRaw(t, store, chat, user, raw)
	return raw
}

func vcPutRaw(t *testing.T, store state.Store, chat, user string, raw []byte) {
	t.Helper()
	if err := store.Put(context.Background(), namespace, key(chat, user), raw, state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("Put raw challenge %s/%s: %v", chat, user, err)
	}
}

func vcRaw(t *testing.T, store state.Store, chat, user string) ([]byte, bool) {
	t.Helper()
	raw, err := store.Get(context.Background(), namespace, key(chat, user))
	if errors.Is(err, state.ErrNotFound) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("Get raw challenge %s/%s: %v", chat, user, err)
	}
	return append([]byte(nil), raw...), true
}

func vcStoredChallenge(t *testing.T, store state.Store, chat, user string) (challenge, []byte, bool) {
	t.Helper()
	raw, ok := vcRaw(t, store, chat, user)
	if !ok {
		return challenge{}, nil, false
	}
	var ch challenge
	if err := jsonx.Unmarshal(raw, &ch); err != nil {
		t.Fatalf("decode stored challenge %s/%s: %v (raw=%q)", chat, user, err, raw)
	}
	return ch, raw, true
}

func vcHasDownstreamMatcher(t *testing.T, h *vcHarness, id string) *atomic.Int64 {
	t.Helper()
	var runs atomic.Int64
	h.eng.On(event.KindGroupMessage).
		ID(id).
		Priority(1000).
		Handle(func(*engine.Context) error {
			runs.Add(1)
			return nil
		})
	return &runs
}

// vcHasHelloDownstreamMatcher 只统计内容为 "hello" 的普通消息，用于并发重复
// 答案场景：挑战被首个成功者删除后，残余同内容事件可能按“无挑战”正常流向
// 后续 handler，不应当被误判为故障绕过；发送 "hello" 验证门禁确实已解除。
func vcHasHelloDownstreamMatcher(t *testing.T, h *vcHarness, id string) *atomic.Int64 {
	t.Helper()
	var runs atomic.Int64
	h.eng.On(event.KindGroupMessage).
		ID(id).
		Priority(1000).
		Handle(func(c *engine.Context) error {
			if event.Content(c.Event()) == "hello" {
				runs.Add(1)
			}
			return nil
		})
	return &runs
}

func vcCountAction(effects []effect.Effect, action effect.Action) int {
	n := 0
	for _, eff := range effects {
		if eff.Action == action {
			n++
		}
	}
	return n
}

// vcBackend 是 #691/#692 后端矩阵条目；reopen 用于重启恢复验证（memory 复用同一
// store 模拟宿主重启，file/sqlite/redis 真正重新打开持久化目录/文件/前缀）。
type vcBackend struct {
	name     string
	newStore func(t *testing.T) (state.Store, func(*testing.T) state.Store)
}

func vcBackends(t *testing.T) []vcBackend {
	t.Helper()
	return []vcBackend{
		{
			name: "memory",
			newStore: func(t *testing.T) (state.Store, func(*testing.T) state.Store) {
				st := state.NewMemory()
				return st, func(*testing.T) state.Store { return st }
			},
		},
		{
			name: "file",
			newStore: func(t *testing.T) (state.Store, func(*testing.T) state.Store) {
				dir := filepath.Join(t.TempDir(), "state")
				open := func(t *testing.T) state.Store {
					t.Helper()
					st, err := filestore.Open(filestore.Config{Dir: dir})
					if err != nil {
						t.Fatalf("open filestore: %v", err)
					}
					return st
				}
				return open(t), func(t *testing.T) state.Store { return open(t) }
			},
		},
		{
			name: "sqlite",
			newStore: func(t *testing.T) (state.Store, func(*testing.T) state.Store) {
				path := filepath.Join(t.TempDir(), "state.db")
				var stores []*sqlitestore.Store
				open := func(t *testing.T) state.Store {
					t.Helper()
					st, err := sqlitestore.Open(sqlitestore.Config{Path: path, BusyTimeout: time.Second})
					if err != nil {
						t.Fatalf("open sqlitestore: %v", err)
					}
					stores = append(stores, st)
					return st
				}
				t.Cleanup(func() {
					for _, st := range stores {
						_ = st.Close()
					}
				})
				return open(t), func(t *testing.T) state.Store { return open(t) }
			},
		},
		{
			name: "redis",
			newStore: func(t *testing.T) (state.Store, func(*testing.T) state.Store) {
				raw := os.Getenv("REDIS_URL")
				if raw == "" {
					t.Skip("REDIS_URL not set; skipping Redis verifycode regression backend (explicit env-gated skip)")
				}
				opt, err := redis.ParseURL(raw)
				if err != nil {
					t.Fatalf("parse REDIS_URL: %v", err)
				}
				client := redis.NewClient(opt)
				prefix := "vc-reg-" + testutil.UniqueName(t, "") + ":"
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					iter := client.Scan(ctx, 0, vcEscapeGlob(prefix)+"*", 128).Iterator()
					var keys []string
					for key := range iter.Vals(ctx) {
						keys = append(keys, key)
					}
					if len(keys) > 0 {
						_ = client.Del(ctx, keys...).Err()
					}
					_ = client.Close()
				})
				open := func(t *testing.T) state.Store {
					t.Helper()
					st, err := redisstore.Open(context.Background(), redisstore.Config{Client: client, Prefix: prefix})
					if err != nil {
						t.Fatalf("open redisstore: %v", err)
					}
					return st
				}
				return open(t), func(t *testing.T) state.Store { return open(t) }
			},
		},
	}
}

func vcEscapeGlob(prefix string) string {
	var b strings.Builder
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(prefix[i])
	}
	return b.String()
}

func vcConfig(maxAttempts int) map[string]any {
	return map[string]any{
		"max_attempts":  maxAttempts,
		"action":        "mute",
		"mute_duration": "5m",
		"timeout":       "2m",
	}
}
