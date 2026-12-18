package ratelimit

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

// stubAuthorizer 只授予 admin 用户 admin 权限，避免测试依赖 permission 插件。
type stubAuthorizer struct {
	admins map[string]bool
}

func (a stubAuthorizer) Authorize(_ context.Context, ev event.Event, perms ...string) bool {
	for _, perm := range perms {
		if perm == "admin" && a.admins[ev.Sender.ID] {
			return true
		}
	}
	return false
}

type emitter struct {
	mu    sync.Mutex
	texts []string
}

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *emitter) reply() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := ""
	for _, text := range e.texts {
		out += text + "\n"
	}
	return out
}

func (e *emitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.texts)
}

func (e *emitter) reset() {
	e.mu.Lock()
	e.texts = nil
	e.mu.Unlock()
}

type auditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *auditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *auditSink) find(action string) (plugin.AuditRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if rec.Action == action {
			return rec, true
		}
	}
	return plugin.AuditRecord{}, false
}

func auditFactory(sink *auditSink) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "2.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) { return sink, nil },
		}
	}
}

type manualPurgeTicker struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newManualPurgeTicker() *manualPurgeTicker {
	return &manualPurgeTicker{ticks: make(chan time.Time, 8), stopped: make(chan struct{})}
}

func (m *manualPurgeTicker) source(time.Duration) (<-chan time.Time, func()) {
	return m.ticks, func() { m.once.Do(func() { close(m.stopped) }) }
}

func (m *manualPurgeTicker) Tick() {
	m.ticks <- time.Time{}
}

func (m *manualPurgeTicker) Stopped() <-chan struct{} {
	return m.stopped
}

type hostOptions struct {
	state  state.Store
	config map[string]any
	audit  *auditSink
	admins []string
	ticker func(time.Duration) (<-chan time.Time, func())
}

func startHost(t *testing.T, opts hostOptions) (*engine.Engine, *plugin.Host, *emitter, *Plugin) {
	t.Helper()
	reg := plugin.NewRegistry()
	if opts.audit != nil {
		if err := reg.Register(auditFactory(opts.audit)); err != nil {
			t.Fatalf("Register auditlog: %v", err)
		}
	}
	factory := func() *plugin.Descriptor {
		d := New()
		if opts.ticker != nil {
			origSetup := d.Setup
			d.Setup = func(pctx *plugin.Context) (any, error) {
				inst, err := origSetup(pctx)
				if err != nil {
					return nil, err
				}
				inst.(*Plugin).newTicker = opts.ticker
				return inst, nil
			}
		}
		return d
	}
	if err := reg.Register(factory); err != nil {
		t.Fatalf("Register ratelimit: %v", err)
	}
	st := opts.state
	if st == nil {
		st = state.NewMemory()
	}
	eng := engine.New()
	admins := make(map[string]bool, len(opts.admins))
	for _, admin := range opts.admins {
		admins[admin] = true
	}
	eng.SetAuthorizer(stubAuthorizer{admins: admins})
	cfg := map[string]map[string]any{"ratelimit": opts.config}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st, Config: cfg,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("ratelimit")
	if !ok {
		t.Fatal("ratelimit instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("instance = %T", inst)
	}
	return eng, h, &emitter{}, p
}

func msgEvent(chat, user, text string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func process(t *testing.T, eng *engine.Engine, em *emitter, ev event.Event) {
	t.Helper()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

// countDownstream 注册一个普通 handler，用来验证 Block 是否真的阻断了后续处理。
func countDownstream(eng *engine.Engine) *atomic.Int64 {
	var handled atomic.Int64
	eng.On(event.KindGroupMessage).ID("test/downstream").Priority(0).Handle(func(*engine.Context) error {
		handled.Add(1)
		return nil
	})
	return &handled
}

func testConfig(overrides map[string]any) map[string]any {
	cfg := map[string]any{
		"per_minute":     30,
		"ban_after":      0,
		"ban_duration":   "10m",
		"warn":           true,
		"purge_interval": "1h",
	}
	maps.Copy(cfg, overrides)
	return cfg
}

func TestPerUserLimitBlocksAndWarnsOnce(t *testing.T) {
	eng, _, em, p := startHost(t, hostOptions{config: testConfig(map[string]any{"per_minute": 2})})
	handled := countDownstream(eng)

	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	if handled.Load() != 2 {
		t.Fatalf("handled = %d, want 2", handled.Load())
	}
	em.reset()
	process(t, eng, em, msgEvent("g", "u", "three"))
	if handled.Load() != 2 {
		t.Fatalf("over-limit message reached downstream: %d", handled.Load())
	}
	if !contains(em.reply(), "发送过于频繁") {
		t.Fatalf("missing warning: %q", em.reply())
	}
	warnings := em.count()
	process(t, eng, em, msgEvent("g", "u", "four"))
	if handled.Load() != 2 {
		t.Fatalf("second over-limit message reached downstream: %d", handled.Load())
	}
	if em.count() != warnings {
		t.Fatalf("warning repeated in same window: %d -> %d", warnings, em.count())
	}
	allowed, blocked, _ := p.Stats()
	if allowed != 2 || blocked != 2 {
		t.Fatalf("stats = allowed %d blocked %d", allowed, blocked)
	}
}

func TestPerCommandLimit(t *testing.T) {
	eng, _, em, p := startHost(t, hostOptions{config: testConfig(map[string]any{
		"per_minute":  100,
		"per_command": map[string]any{"ping": 1},
	})})
	handled := countDownstream(eng)

	process(t, eng, em, msgEvent("g", "u", "/ping"))
	if handled.Load() != 1 {
		t.Fatalf("first /ping handled = %d", handled.Load())
	}
	process(t, eng, em, msgEvent("g", "u", "/ping"))
	if handled.Load() != 1 {
		t.Fatalf("second /ping was not blocked: %d", handled.Load())
	}
	process(t, eng, em, msgEvent("g", "u", "hello"))
	if handled.Load() != 2 {
		t.Fatalf("ordinary message should pass command limit: %d", handled.Load())
	}
	if limit, source := p.Limit("ping"); limit != 1 || source != "配置" {
		t.Fatalf("Limit(ping) = %d %q", limit, source)
	}
	if limit, source := p.Limit("other"); limit != 0 || source != "默认" {
		t.Fatalf("Limit(other) = %d %q", limit, source)
	}
}

func TestWindowResetWithInjectedClock(t *testing.T) {
	eng, _, em, p := startHost(t, hostOptions{config: testConfig(map[string]any{
		"per_minute": 1,
		"warn":       false,
	})})
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := base
	p.setClock(func() time.Time { return now })

	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	allowed, blocked, _ := p.Stats()
	if allowed != 1 || blocked != 1 {
		t.Fatalf("before reset = allowed %d blocked %d", allowed, blocked)
	}
	now = base.Add(windowSize + time.Second)
	process(t, eng, em, msgEvent("g", "u", "three"))
	allowed, blocked, _ = p.Stats()
	if allowed != 2 || blocked != 1 {
		t.Fatalf("after window = allowed %d blocked %d", allowed, blocked)
	}
}

func TestBanThresholdDurationAndPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	cfg := testConfig(map[string]any{
		"per_minute":   1,
		"ban_after":    2,
		"ban_duration": "10m",
	})
	eng, h, em, p := startHost(t, hostOptions{state: st, config: cfg})
	base := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	p.setClock(func() time.Time { return base })

	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	if _, ok := p.Bans()["u"]; ok {
		t.Fatal("ban issued after a single violation")
	}
	process(t, eng, em, msgEvent("g", "u", "three"))
	ban, ok := p.Bans()["u"]
	if !ok {
		t.Fatal("ban not issued at threshold")
	}
	if ban.Until == nil || !ban.Until.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("ban until = %v", ban.Until)
	}
	if ban.Violations != 2 {
		t.Fatalf("ban violations = %d", ban.Violations)
	}
	if _, err := st.Get(context.Background(), namespace, "ban:u"); err != nil {
		t.Fatalf("ban not persisted: %v", err)
	}
	em.reset()
	base = base.Add(2 * time.Minute)
	process(t, eng, em, msgEvent("g", "u", "after ban"))
	if !contains(em.reply(), "限制发言") {
		t.Fatalf("banned message reply = %q", em.reply())
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	eng2, _, em2, p2 := startHost(t, hostOptions{state: st2, config: cfg, admins: []string{"admin"}})
	if _, ok := p2.Bans()["u"]; !ok {
		t.Fatal("ban did not survive restart")
	}
	handled := countDownstream(eng2)
	process(t, eng2, em2, msgEvent("g", "u", "first message after restart"))
	if handled.Load() != 0 {
		t.Fatalf("restarted ban did not block immediately: %d", handled.Load())
	}
	if !contains(em2.reply(), "限制发言") {
		t.Fatalf("restart reply = %q", em2.reply())
	}
	em2.reset()
	process(t, eng2, em2, msgEvent("g", "admin", "/rl bans"))
	if !contains(em2.reply(), "当前封禁") || !contains(em2.reply(), "u") {
		t.Fatalf("restarted bans query = %q", em2.reply())
	}
}

// TestRebanPersistsNewBanRecord 覆盖 #368：过期封禁清理不得删除同一判定中
// 新写入的封禁记录，且重启后新封禁仍然生效。
func TestRebanPersistsNewBanRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	cfg := testConfig(map[string]any{
		"per_minute":     1,
		"ban_after":      1,
		"ban_duration":   "10s",
		"warn":           false,
		"purge_interval": "1h",
	})
	eng, h, em, p := startHost(t, hostOptions{state: st, config: cfg})
	base := time.Date(2099, 1, 1, 13, 0, 0, 0, time.UTC)
	now := base
	p.setClock(func() time.Time { return now })
	ctx := context.Background()

	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	if _, ok := p.Bans()["u"]; !ok {
		t.Fatal("first ban not issued")
	}

	// 11s 后仍在 1m 窗口内：旧封禁过期并立即触发新封禁。
	now = base.Add(11 * time.Second)
	process(t, eng, em, msgEvent("g", "u", "three"))
	reban, ok := p.Bans()["u"]
	if !ok {
		t.Fatal("re-ban not issued in memory")
	}
	wantUntil := now.Add(10 * time.Second)
	if reban.Until == nil || !reban.Until.Equal(wantUntil) {
		t.Fatalf("re-ban until = %v, want %v", reban.Until, wantUntil)
	}
	raw, err := st.Get(ctx, namespace, "ban:u")
	if err != nil {
		t.Fatalf("re-ban record missing from state: %v", err)
	}
	var persisted banRecord
	if err := jsonx.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal persisted ban: %v", err)
	}
	if persisted.Until == nil || !persisted.Until.Equal(wantUntil) {
		t.Fatalf("persisted ban until = %v, want %v", persisted.Until, wantUntil)
	}

	// 重新打开状态与插件，验证新封禁在重启后仍存在并继续拦截。
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	eng2, _, em2, p2 := startHost(t, hostOptions{state: st2, config: cfg})
	restored, ok := p2.Bans()["u"]
	if !ok {
		t.Fatal("re-ban did not survive restart")
	}
	if restored.Until == nil || !restored.Until.Equal(wantUntil) {
		t.Fatalf("restored ban until = %v, want %v", restored.Until, wantUntil)
	}
	handled := countDownstream(eng2)
	process(t, eng2, em2, msgEvent("g", "u", "after restart"))
	if handled.Load() != 0 {
		t.Fatalf("restored ban did not block message: %d", handled.Load())
	}
}

func TestCommandsPermissionsAuditAndLimitPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	sink := &auditSink{}
	cfg := testConfig(map[string]any{
		"per_minute": 1,
		"ban_after":  1,
	})
	eng, h, em, p := startHost(t, hostOptions{
		state: st, config: cfg, audit: sink, admins: []string{"admin"},
	})

	// 非管理员得到明确拒绝。
	em.reset()
	process(t, eng, em, msgEvent("g", "member", "/rl stats"))
	if !contains(em.reply(), "权限不足") {
		t.Fatalf("denial reply = %q", em.reply())
	}

	// 让 u 触发一次自动封禁，供 bans/unban/status 使用。
	process(t, eng, em, msgEvent("g", "u", "one"))
	process(t, eng, em, msgEvent("g", "u", "two"))
	if _, ok := p.Bans()["u"]; !ok {
		t.Fatal("auto ban missing")
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl bans"))
	if !contains(em.reply(), "u") || !contains(em.reply(), "当前封禁") {
		t.Fatalf("/rl bans = %q", em.reply())
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl status u"))
	reply := em.reply()
	if !contains(reply, "封禁：至") || !contains(reply, "全局限额：1") {
		t.Fatalf("/rl status = %q", reply)
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl unban u"))
	if !contains(em.reply(), "已解除") {
		t.Fatalf("/rl unban = %q", em.reply())
	}
	if _, ok := p.Bans()["u"]; ok {
		t.Fatal("unban did not clear ban")
	}
	if _, err := st.Get(context.Background(), namespace, "ban:u"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("ban state still present: %v", err)
	}
	if rec, ok := sink.find("ratelimit.unban"); !ok || rec.Meta["target"] != "u" {
		t.Fatalf("unban audit = %+v, %v", rec, ok)
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl reset u"))
	if !contains(em.reply(), "已重置") {
		t.Fatalf("/rl reset = %q", em.reply())
	}
	if rec, ok := sink.find("ratelimit.reset"); !ok || rec.Meta["target"] != "u" {
		t.Fatalf("reset audit = %+v, %v", rec, ok)
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl limit ping off"))
	if !contains(em.reply(), "已关闭") {
		t.Fatalf("/rl limit off = %q", em.reply())
	}
	if limit, source := p.Limit("ping"); limit != 0 || source != "持久化" {
		t.Fatalf("Limit(ping) after off = %d %q", limit, source)
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl limit ping 2"))
	if !contains(em.reply(), "每分钟 2 条") {
		t.Fatalf("/rl limit = %q", em.reply())
	}
	if limit, source := p.Limit("ping"); limit != 2 || source != "持久化" {
		t.Fatalf("Limit(ping) = %d %q", limit, source)
	}
	if rec, ok := sink.find("ratelimit.limit"); !ok || rec.Meta["command"] != "ping" {
		t.Fatalf("limit audit = %+v, %v", rec, ok)
	}

	em.reset()
	process(t, eng, em, msgEvent("g", "admin", "/rl stats"))
	if !contains(em.reply(), "允许：") || !contains(em.reply(), "/logs recent") {
		t.Fatalf("/rl stats = %q", em.reply())
	}

	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen filestore: %v", err)
	}
	_, _, _, p2 := startHost(t, hostOptions{state: st2, config: cfg, admins: []string{"admin"}})
	if limit, source := p2.Limit("ping"); limit != 2 || source != "持久化" {
		t.Fatalf("persisted Limit(ping) = %d %q", limit, source)
	}
}

func TestExpiredBansPurged(t *testing.T) {
	past := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	raw, err := jsonx.Marshal(banRecord{Until: &past, Reason: "expired", At: past.Add(-time.Minute)})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	st := state.NewMemory()
	if err := st.Put(context.Background(), namespace, "ban:u", raw); err != nil {
		t.Fatalf("put: %v", err)
	}
	_, _, _, p := startHost(t, hostOptions{state: st, config: testConfig(nil)})
	if _, ok := p.Bans()["u"]; ok {
		t.Fatal("expired ban loaded into memory")
	}
	if _, err := st.Get(context.Background(), namespace, "ban:u"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired ban not deleted: %v", err)
	}

	// 运行期惰性/后台清理：推进时钟后 purgeExpired 必须删除 state key。
	future := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.setClock(func() time.Time { return future })
	p.mu.Lock()
	until := future.Add(time.Minute)
	p.bans["lazy"] = banRecord{Until: &until, At: future}
	p.mu.Unlock()
	future = future.Add(2 * time.Minute)
	if n := p.purgeExpired(context.Background()); n != 1 {
		t.Fatalf("purgeExpired = %d, want 1", n)
	}
	if _, ok := p.Bans()["lazy"]; ok {
		t.Fatal("expired ban not purged from memory")
	}
	if _, err := st.Get(context.Background(), namespace, "ban:lazy"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("expired ban state not deleted: %v", err)
	}
}

func TestPeriodicPurgeAndClose(t *testing.T) {
	st := state.NewMemory()
	ticker := newManualPurgeTicker()
	_, _, _, p := startHost(t, hostOptions{
		state:  st,
		config: testConfig(map[string]any{"purge_interval": "1h"}),
		ticker: ticker.source,
	})
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p.setClock(func() time.Time { return base })
	past := base.Add(-time.Minute)
	raw, err := jsonx.Marshal(banRecord{Until: &past, Reason: "expired", At: past.Add(-time.Minute)})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := st.Put(context.Background(), namespace, "ban:ticker", raw); err != nil {
		t.Fatalf("put: %v", err)
	}
	p.mu.Lock()
	p.bans["ticker"] = banRecord{Until: &past, Reason: "expired", At: past.Add(-time.Minute)}
	p.mu.Unlock()
	purged := make(chan struct{}, 1)
	p.onPurge = func() { purged <- struct{}{} }
	ticker.Tick()
	select {
	case <-purged:
	case <-time.After(5 * time.Second):
		t.Fatal("periodic purge did not run (deadlock guard)")
	}
	if _, err := st.Get(context.Background(), namespace, "ban:ticker"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("periodic purge did not delete expired ban: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("purge ticker was not stopped")
	}
	ticker.Tick()
	select {
	case <-purged:
		t.Fatal("periodic purge ran after Close")
	default:
	}
}

func TestConcurrentEnforcement(t *testing.T) {
	eng, _, em, p := startHost(t, hostOptions{config: testConfig(map[string]any{
		"per_minute": 5,
		"warn":       false,
	})})
	var wg sync.WaitGroup
	const workers, eventsPerWorker = 8, 40
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			user := "u" + strconv.Itoa(worker)
			for range eventsPerWorker {
				ev := msgEvent("g", user, "hello")
				if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
					t.Errorf("Process: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	allowed, blocked, _ := p.Stats()
	if got := int(allowed + blocked); got != workers*eventsPerWorker {
		t.Fatalf("counted = %d, want %d", got, workers*eventsPerWorker)
	}
}

func TestLoadConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		wantErr bool
	}{
		{name: "defaults", config: nil},
		{name: "per command", config: map[string]any{"per_command": map[string]any{"PING": 2}}},
		{name: "bad per minute", config: map[string]any{"per_minute": 0}, wantErr: true},
		{name: "bad per command type", config: map[string]any{"per_command": "ping=1"}, wantErr: true},
		{name: "negative command limit", config: map[string]any{"per_command": map[string]any{"ping": -1}}, wantErr: true},
		{name: "negative ban after", config: map[string]any{"ban_after": -1}, wantErr: true},
		{name: "bad ban duration", config: map[string]any{"ban_duration": "soon"}, wantErr: true},
		{name: "bad purge interval", config: map[string]any{"purge_interval": "0s"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadConfig(&plugin.Context{Config: tt.config})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("loadConfig accepted %+v: %+v", tt.config, cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.perMinute <= 0 {
				t.Fatalf("perMinute = %d", cfg.perMinute)
			}
		})
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
