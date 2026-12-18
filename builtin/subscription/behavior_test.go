package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type subEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
	fail    error
}

func (e *subEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fail != nil {
		return e.fail
	}
	e.effects = append(e.effects, eff)
	return nil
}

func (e *subEmitter) setFail(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fail = err
}

func (e *subEmitter) take() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]effect.Effect(nil), e.effects...)
	e.effects = nil
	return out
}

func (e *subEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.effects)
}

type subClock struct {
	mu sync.Mutex
	t  time.Time
}

func newSubClock() *subClock {
	return &subClock{t: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
}

func (c *subClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

type subEnv struct {
	account identity.AccountRef
	eng     *engine.Engine
	host    *plugin.Host
	sched   *scheduler.Scheduler
	em      *subEmitter
	store   state.Store
	clock   *subClock
	p       *Plugin
}

func feedConfig(name, url, chatID string, initial bool, interval string) map[string]any {
	m := map[string]any{
		"name":    name,
		"url":     url,
		"chat_id": chatID,
		"group":   true,
		"initial": initial,
	}
	if interval != "" {
		m["interval"] = interval
	}
	return m
}

func newSubEnv(t *testing.T, st state.Store, clk *subClock, feeds []any) *subEnv {
	t.Helper()
	if st == nil {
		st = state.NewMemory()
	}
	if clk == nil {
		clk = newSubClock()
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	em := &subEmitter{}
	sched := scheduler.New(scheduler.WithClock(clk.Now))
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:     plugin.ScopeAccount,
		Account:   &account,
		Registry:  reg,
		Engine:    eng,
		State:     st,
		Emitter:   em,
		Scheduler: sched,
		Config:    map[string]map[string]any{"subscription": {"feeds": feeds}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	inst, ok := host.Get("subscription")
	if !ok {
		t.Fatal("subscription plugin instance missing")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("subscription instance type = %T", inst)
	}
	return &subEnv{
		account: account, eng: eng, host: host, sched: sched,
		em: em, store: st, clock: clk, p: p,
	}
}

func (e *subEnv) stop(t *testing.T) {
	t.Helper()
	if err := e.host.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func subHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func seedSubHash(t *testing.T, st state.Store, name, hash string) {
	t.Helper()
	if err := st.Put(context.Background(), namespace, "feed:"+name, []byte(hash)); err != nil {
		t.Fatalf("seed hash %s: %v", name, err)
	}
}

func storedSubHash(t *testing.T, st state.Store, name string) string {
	t.Helper()
	raw, err := st.Get(context.Background(), namespace, "feed:"+name)
	if err != nil {
		t.Fatalf("Get stored hash %s: %v", name, err)
	}
	return string(raw)
}

// subFeedServer 是本地可控的 HTTP 测试源，避免访问外部网络。
type subFeedServer struct {
	mu     sync.Mutex
	status int
	body   string
	srv    *httptest.Server
}

func newSubFeedServer(t *testing.T, body string) *subFeedServer {
	t.Helper()
	s := &subFeedServer{status: http.StatusOK, body: body}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		status, current := s.status, s.body
		s.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, current, status)
			return
		}
		_, _ = w.Write([]byte(current))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *subFeedServer) set(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

func (s *subFeedServer) URL() string { return s.srv.URL }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type subReadErrBody struct {
	err    error
	closed bool
}

func (b *subReadErrBody) Read([]byte) (int, error) { return 0, b.err }

func (b *subReadErrBody) Close() error {
	b.closed = true
	return nil
}

func assertSubFailureState(t *testing.T, env *subEnv, wantHash string) {
	t.Helper()
	if effects := env.em.take(); len(effects) != 0 {
		t.Fatalf("effects on failed check = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != wantHash {
		t.Fatalf("stored hash after failed check = %q, want %q", got, wantHash)
	}
}

func TestSubscriptionHTTPFailuresDoNotAdvanceState(t *testing.T) {
	ctx := context.Background()

	t.Run("non-2xx", func(t *testing.T) {
		srv := newSubFeedServer(t, "ignored")
		srv.set(http.StatusServiceUnavailable, "down")
		env := newSubEnv(t, nil, nil, []any{feedConfig("news", srv.URL(), "g1", false, "1m")})
		seedSubHash(t, env.store, "news", "old-hash")
		feed, _ := env.p.feed("news")
		err := env.p.check(ctx, feed)
		if err == nil || !strings.Contains(err.Error(), "status 503") {
			t.Fatalf("check error = %v, want status 503", err)
		}
		assertSubFailureState(t, env, "old-hash")
	})

	t.Run("malformed-url", func(t *testing.T) {
		env := newSubEnv(t, nil, nil, []any{feedConfig("news", "://bad", "g1", false, "1m")})
		seedSubHash(t, env.store, "news", "old-hash")
		feed, _ := env.p.feed("news")
		err := env.p.check(ctx, feed)
		if err == nil || !strings.Contains(err.Error(), "missing protocol scheme") {
			t.Fatalf("check error = %v, want missing protocol scheme", err)
		}
		assertSubFailureState(t, env, "old-hash")
	})

	t.Run("body-read-error", func(t *testing.T) {
		env := newSubEnv(t, nil, nil, []any{feedConfig("news", "http://feed.invalid/feed", "g1", false, "1m")})
		seedSubHash(t, env.store, "news", "old-hash")
		body := &subReadErrBody{err: errors.New("body read failed")}
		env.p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header)}, nil
		})}
		feed, _ := env.p.feed("news")
		err := env.p.check(ctx, feed)
		if err == nil || !strings.Contains(err.Error(), "body read failed") {
			t.Fatalf("check error = %v, want body read failed", err)
		}
		if !body.closed {
			t.Fatal("response body not closed after read error")
		}
		assertSubFailureState(t, env, "old-hash")
	})

	t.Run("redirect-loop", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		t.Cleanup(srv.Close)
		env := newSubEnv(t, nil, nil, []any{feedConfig("news", srv.URL, "g1", false, "1m")})
		seedSubHash(t, env.store, "news", "old-hash")
		feed, _ := env.p.feed("news")
		err := env.p.check(ctx, feed)
		if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Fatalf("check error = %v, want redirect loop failure", err)
		}
		assertSubFailureState(t, env, "old-hash")
	})

	t.Run("network-error", func(t *testing.T) {
		env := newSubEnv(t, nil, nil, []any{feedConfig("news", "http://feed.invalid/feed", "g1", false, "1m")})
		seedSubHash(t, env.store, "news", "old-hash")
		env.p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		})}
		feed, _ := env.p.feed("news")
		err := env.p.check(ctx, feed)
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("check error = %v, want connection refused", err)
		}
		assertSubFailureState(t, env, "old-hash")
	})
}

func TestSubscriptionInitialRunBehavior(t *testing.T) {
	srv := newSubFeedServer(t, "v1")
	env := newSubEnv(t, nil, nil, []any{
		feedConfig("news", srv.URL(), "g1", false, "1m"),
		feedConfig("boot", srv.URL(), "g2", true, "1m"),
	})
	ctx := context.Background()
	news, _ := env.p.feed("news")
	boot, _ := env.p.feed("boot")

	// initial=false：首次运行仅记录当前哈希，不推送。
	if err := env.p.check(ctx, news); err != nil {
		t.Fatalf("initial false check: %v", err)
	}
	if env.em.count() != 0 {
		t.Fatalf("initial false effects = %+v", env.em.take())
	}
	h1 := subHash("v1")
	if got := storedSubHash(t, env.store, "news"); got != h1 {
		t.Fatalf("initial false stored hash = %q, want %q", got, h1)
	}
	if err := env.p.check(ctx, news); err != nil {
		t.Fatalf("initial false second check: %v", err)
	}
	if env.em.count() != 0 {
		t.Fatalf("initial false second effects = %+v", env.em.take())
	}

	// initial=true：首次运行即推送一次，并保存哈希避免下次重复。
	if err := env.p.check(ctx, boot); err != nil {
		t.Fatalf("initial true check: %v", err)
	}
	effects := env.em.take()
	if len(effects) != 1 {
		t.Fatalf("initial true effects = %+v", effects)
	}
	eff := effects[0]
	if eff.ID != "subscription:boot:"+h1[:12] {
		t.Fatalf("effect ID = %q, want %q", eff.ID, "subscription:boot:"+h1[:12])
	}
	if want := effect.MakeDedupKey("subscription:boot:"+h1, "subscription/boot", 0); eff.DedupKey != want {
		t.Fatalf("effect DedupKey = %q, want %q", eff.DedupKey, want)
	}
	if want := effect.MakeShardKey(env.account, "g2"); eff.ShardKey != want {
		t.Fatalf("effect ShardKey = %q, want %q", eff.ShardKey, want)
	}
	if eff.Action != effect.ActionSend || eff.Chat.ID != "g2" || !eff.Chat.IsGroup {
		t.Fatalf("effect = %+v", eff)
	}
	if len(eff.Message.Segments) != 1 || eff.Message.Segments[0].Text != "【boot】更新：\nv1" {
		t.Fatalf("effect message = %+v", eff.Message.Segments)
	}
	if got := storedSubHash(t, env.store, "boot"); got != h1 {
		t.Fatalf("initial true stored hash = %q, want %q", got, h1)
	}
	if err := env.p.check(ctx, boot); err != nil {
		t.Fatalf("initial true second check: %v", err)
	}
	if env.em.count() != 0 {
		t.Fatalf("initial true duplicate effects = %+v", env.em.take())
	}

	srv.set(http.StatusOK, "v2")
	if err := env.p.check(ctx, boot); err != nil {
		t.Fatalf("initial true changed check: %v", err)
	}
	effects = env.em.take()
	h2 := subHash("v2")
	if len(effects) != 1 || effects[0].ID != "subscription:boot:"+h2[:12] || !strings.Contains(effects[0].Message.Segments[0].Text, "v2") {
		t.Fatalf("changed effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "boot"); got != h2 {
		t.Fatalf("stored hash after change = %q, want %q", got, h2)
	}
}

func TestSubscriptionSchedulerRunAndFailureRecovery(t *testing.T) {
	clk := newSubClock()
	t0 := clk.Now()
	srv := newSubFeedServer(t, "v1")
	env := newSubEnv(t, nil, clk, []any{feedConfig("news", srv.URL(), "g1", false, "1m")})

	status, ok := env.sched.Status("subscription/news")
	if !ok {
		t.Fatalf("scheduler jobs = %v, missing subscription/news", env.sched.Jobs())
	}
	if status.Kind != "every" || status.Interval != time.Minute || !status.Next.Equal(t0.Add(time.Minute)) {
		t.Fatalf("subscription/news status = %+v", status)
	}

	ctx := context.Background()
	if err := env.sched.RunNow(ctx, "subscription/news"); err != nil {
		t.Fatalf("RunNow initial: %v", err)
	}
	if effects := env.em.take(); len(effects) != 0 {
		t.Fatalf("initial run effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != subHash("v1") {
		t.Fatalf("initial stored hash = %q", got)
	}

	srv.set(http.StatusOK, "v2")
	if err := env.sched.RunNow(ctx, "subscription/news"); err != nil {
		t.Fatalf("RunNow changed: %v", err)
	}
	effects := env.em.take()
	h2 := subHash("v2")
	if len(effects) != 1 {
		t.Fatalf("changed run effects = %+v", effects)
	}
	eff := effects[0]
	if eff.ID != "subscription:news:"+h2[:12] || eff.Chat.ID != "g1" || !eff.Chat.IsGroup || !strings.Contains(eff.Message.Segments[0].Text, "v2") {
		t.Fatalf("changed effect = %+v", eff)
	}

	if err := env.sched.RunNow(ctx, "subscription/news"); err != nil {
		t.Fatalf("RunNow unchanged: %v", err)
	}
	if effects = env.em.take(); len(effects) != 0 {
		t.Fatalf("unchanged run effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != h2 {
		t.Fatalf("stored hash after unchanged = %q, want %q", got, h2)
	}

	// HTTP 失败通过调度器返回错误，不推进哈希也不产生效果；恢复后补发更新。
	srv.set(http.StatusInternalServerError, "boom")
	err := env.sched.RunNow(ctx, "subscription/news")
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("RunNow HTTP failure = %v, want status 500", err)
	}
	if effects = env.em.take(); len(effects) != 0 {
		t.Fatalf("HTTP failure effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != h2 {
		t.Fatalf("stored hash after HTTP failure = %q, want %q", got, h2)
	}
	status, _ = env.sched.Status("subscription/news")
	if status.Runs != 4 || status.Failures != 1 || status.LastSuccess || !strings.Contains(status.LastError, "status 500") {
		t.Fatalf("scheduler status after failure = %+v", status)
	}

	srv.set(http.StatusOK, "v3")
	if err := env.sched.RunNow(ctx, "subscription/news"); err != nil {
		t.Fatalf("RunNow after recovery: %v", err)
	}
	effects = env.em.take()
	if len(effects) != 1 || !strings.Contains(effects[0].Message.Segments[0].Text, "v3") {
		t.Fatalf("recovery effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != subHash("v3") {
		t.Fatalf("stored hash after recovery = %q", got)
	}
	status, _ = env.sched.Status("subscription/news")
	if status.Runs != 5 || status.Failures != 1 || !status.LastSuccess || status.LastError != "" {
		t.Fatalf("scheduler status after recovery = %+v", status)
	}
}

func TestSubscriptionEmitterFailureKeepsHashForRetry(t *testing.T) {
	srv := newSubFeedServer(t, "v2")
	env := newSubEnv(t, nil, nil, []any{feedConfig("news", srv.URL(), "g1", false, "1m")})
	seedSubHash(t, env.store, "news", "old-hash")
	feed, _ := env.p.feed("news")
	ctx := context.Background()

	boom := errors.New("emit unavailable")
	env.em.setFail(boom)
	if err := env.p.check(ctx, feed); !errors.Is(err, boom) {
		t.Fatalf("check error = %v, want %v", err, boom)
	}
	if effects := env.em.take(); len(effects) != 0 {
		t.Fatalf("effects on emit failure = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != "old-hash" {
		t.Fatalf("stored hash after emit failure = %q, want old-hash", got)
	}

	env.em.setFail(nil)
	if err := env.p.check(ctx, feed); err != nil {
		t.Fatalf("retry check: %v", err)
	}
	effects := env.em.take()
	if len(effects) != 1 || !strings.Contains(effects[0].Message.Segments[0].Text, "v2") {
		t.Fatalf("retry effects = %+v", effects)
	}
	if got := storedSubHash(t, env.store, "news"); got != subHash("v2") {
		t.Fatalf("stored hash after retry = %q, want %q", got, subHash("v2"))
	}
	if err := env.p.check(ctx, feed); err != nil {
		t.Fatalf("unchanged retry check: %v", err)
	}
	if effects = env.em.take(); len(effects) != 0 {
		t.Fatalf("duplicate effects after retry = %+v", effects)
	}
}

func TestSubscriptionSetupSkipsMalformedFeeds(t *testing.T) {
	env := newSubEnv(t, nil, nil, []any{
		"not-a-map",
		map[string]any{"name": "missing-url", "chat_id": "g1"},
		map[string]any{"name": "missing-chat", "url": "http://feed.invalid/feed"},
		map[string]any{"name": "", "url": "http://feed.invalid/feed", "chat_id": "g1"},
		map[string]any{"name": "valid", "url": "http://feed.invalid/feed", "chat_id": "g9", "interval": "bad"},
	})
	if names := env.p.names(); len(names) != 1 || names[0] != "valid" {
		t.Fatalf("feeds = %v, want only valid", names)
	}
	jobs := env.sched.Jobs()
	if len(jobs) != 1 || jobs[0] != "subscription/valid" {
		t.Fatalf("scheduler jobs = %v, want only subscription/valid", jobs)
	}
	feed, ok := env.p.feed("valid")
	if !ok {
		t.Fatal("valid feed missing")
	}
	if feed.Interval != 5*time.Minute {
		t.Fatalf("default interval = %v, want 5m", feed.Interval)
	}
	if !feed.Group || feed.Initial {
		t.Fatalf("defaults group=%v initial=%v, want true/false", feed.Group, feed.Initial)
	}
	if feed.Template != "【{name}】更新：\n{body}" {
		t.Fatalf("default template = %q", feed.Template)
	}
	status, ok := env.sched.Status("subscription/valid")
	if !ok || status.Interval != 5*time.Minute || !status.Next.Equal(env.clock.Now().Add(5*time.Minute)) {
		t.Fatalf("valid job status = %+v, ok=%v", status, ok)
	}
}

func TestSubscriptionPersistenceAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	srv := newSubFeedServer(t, "v1")
	feeds := func() []any { return []any{feedConfig("news", srv.URL(), "g1", false, "1m")} }
	clk := newSubClock()
	ctx := context.Background()

	st1, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open first: %v", err)
	}
	env1 := newSubEnv(t, st1, clk, feeds())
	news1, _ := env1.p.feed("news")
	if err := env1.p.check(ctx, news1); err != nil {
		t.Fatalf("first check: %v", err)
	}
	if env1.em.count() != 0 {
		t.Fatalf("first check effects = %+v", env1.em.take())
	}
	if got := storedSubHash(t, st1, "news"); got != subHash("v1") {
		t.Fatalf("first stored hash = %q", got)
	}
	env1.stop(t)

	// 重开同一状态目录：未变化内容不应在重启后重发。
	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open second: %v", err)
	}
	env2 := newSubEnv(t, st2, clk, feeds())
	news2, _ := env2.p.feed("news")
	if err := env2.p.check(ctx, news2); err != nil {
		t.Fatalf("check after first reopen: %v", err)
	}
	if env2.em.count() != 0 {
		t.Fatalf("restart re-emitted unchanged feed: %+v", env2.em.take())
	}

	srv.set(http.StatusOK, "v2")
	if err := env2.p.check(ctx, news2); err != nil {
		t.Fatalf("changed check after reopen: %v", err)
	}
	effects := env2.em.take()
	if len(effects) != 1 || !strings.Contains(effects[0].Message.Segments[0].Text, "v2") {
		t.Fatalf("changed effects after reopen = %+v", effects)
	}
	if got := storedSubHash(t, st2, "news"); got != subHash("v2") {
		t.Fatalf("stored hash after change = %q, want %q", got, subHash("v2"))
	}
	env2.stop(t)

	// 再次重开：更新后的哈希已持久化，v2 不重发；v3 变更正常推送。
	st3, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open third: %v", err)
	}
	env3 := newSubEnv(t, st3, clk, feeds())
	news3, _ := env3.p.feed("news")
	if err := env3.p.check(ctx, news3); err != nil {
		t.Fatalf("check after second reopen: %v", err)
	}
	if env3.em.count() != 0 {
		t.Fatalf("second reopen re-emitted v2: %+v", env3.em.take())
	}
	srv.set(http.StatusOK, "v3")
	if err := env3.p.check(ctx, news3); err != nil {
		t.Fatalf("v3 check: %v", err)
	}
	effects = env3.em.take()
	if len(effects) != 1 || !strings.Contains(effects[0].Message.Segments[0].Text, "v3") {
		t.Fatalf("v3 effects = %+v", effects)
	}
	if got := storedSubHash(t, st3, "news"); got != subHash("v3") {
		t.Fatalf("stored hash after v3 = %q, want %q", got, subHash("v3"))
	}
	env3.stop(t)
}
