package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *emitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.effects)
}

func TestSubscriptionChange(t *testing.T) {
	body := "v1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	em := &emitter{}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Emitter: em,
		Config: map[string]map[string]any{"subscription": {"feeds": []any{
			map[string]any{"name": "news", "url": srv.URL, "chat_id": "g1", "group": true, "initial": false},
		}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	inst, _ := h.Get("subscription")
	p := inst.(*Plugin)
	feed, _ := p.feed("news")
	ctx := context.Background()
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("initial check: %v", err)
	}
	if em.count() != 0 {
		t.Fatalf("initial effects = %d", em.count())
	}
	body = "v2"
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("second check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("effects = %d", em.count())
	}
	em.mu.Lock()
	text := em.effects[0].Message.Segments[0].Text
	em.mu.Unlock()
	if !strings.Contains(text, "v2") || !strings.Contains(text, "news") {
		t.Fatalf("text = %q", text)
	}
	if err := p.check(ctx, feed); err != nil {
		t.Fatalf("third check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("duplicate effects = %d", em.count())
	}
}

func TestParseFeeds(t *testing.T) {
	feeds := parseFeeds([]any{map[string]any{
		"name": "n", "url": "u", "chat_id": "c", "interval": "1m", "initial": true,
	}})
	if len(feeds) != 1 || feeds[0].Name != "n" || feeds[0].Interval.String() != "1m0s" || !feeds[0].Initial {
		t.Fatalf("feeds = %+v", feeds)
	}
}

// faultStore 模拟后端瞬时错误并统计 Put 次数。
type faultStore struct {
	state.Store
	mu      sync.Mutex
	failGet bool
	puts    int
}

func (s *faultStore) setFailGet(fail bool) {
	s.mu.Lock()
	s.failGet = fail
	s.mu.Unlock()
}

func (s *faultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	s.mu.Lock()
	fail := s.failGet
	s.mu.Unlock()
	if fail {
		return nil, errors.New("backend unavailable")
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *faultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	s.puts++
	s.mu.Unlock()
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s *faultStore) putCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

// TestSubscriptionStoreErrorDoesNotMarkSeen 覆盖 #380：只有 ErrNotFound 才能
// 进入首次运行分支；后端瞬时错误必须返回给调度器重试且不得推进已见哈希。
func TestSubscriptionStoreErrorDoesNotMarkSeen(t *testing.T) {
	body := "v2-update"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	base := state.NewMemory()
	st := &faultStore{Store: base}
	ctx := context.Background()
	// 预置旧哈希，模拟一次真实更新；后端故障恢复后应补发这次更新。
	if err := base.Put(ctx, namespace, "feed:news", []byte("old-hash")); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	em := &emitter{}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: st, Emitter: em,
		Config: map[string]map[string]any{"subscription": {"feeds": []any{
			map[string]any{"name": "news", "url": srv.URL, "chat_id": "g1", "group": true, "initial": false},
			map[string]any{"name": "fresh", "url": srv.URL, "chat_id": "g1", "group": true, "initial": false},
		}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	inst, _ := h.Get("subscription")
	p := inst.(*Plugin)
	news, _ := p.feed("news")

	st.setFailGet(true)
	err = p.check(ctx, news)
	if err == nil {
		t.Fatal("check returned nil on transient store error, update was lost")
	}
	if !strings.Contains(err.Error(), "backend unavailable") {
		t.Fatalf("check error = %v, want backend unavailable", err)
	}
	if em.count() != 0 {
		t.Fatalf("effects during store failure = %d, want 0", em.count())
	}
	if st.putCount() != 0 {
		t.Fatalf("puts during store failure = %d, want 0", st.putCount())
	}

	// 故障恢复后重试同一条内容：更新应投递一次并持久化新哈希。
	st.setFailGet(false)
	if err := p.check(ctx, news); err != nil {
		t.Fatalf("retry check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("effects after retry = %d, want 1", em.count())
	}
	sum := sha256.Sum256([]byte(body))
	wantHash := hex.EncodeToString(sum[:])
	gotHash, err := base.Get(ctx, namespace, "feed:news")
	if err != nil {
		t.Fatalf("get stored hash: %v", err)
	}
	if string(gotHash) != wantHash {
		t.Fatalf("stored hash = %q, want %q", gotHash, wantHash)
	}
	if st.putCount() != 1 {
		t.Fatalf("puts after retry = %d, want 1", st.putCount())
	}
	if err := p.check(ctx, news); err != nil {
		t.Fatalf("unchanged check: %v", err)
	}
	if em.count() != 1 || st.putCount() != 1 {
		t.Fatalf("duplicate delivery: effects=%d puts=%d", em.count(), st.putCount())
	}

	// 边界：仅 ErrNotFound 在 initial:false 时进入首次运行分支（不投递，记录哈希）。
	fresh, _ := p.feed("fresh")
	if err := p.check(ctx, fresh); err != nil {
		t.Fatalf("fresh check: %v", err)
	}
	if em.count() != 1 {
		t.Fatalf("fresh first run emitted effect: effects=%d", em.count())
	}
	if st.putCount() != 2 {
		t.Fatalf("fresh first run puts = %d, want 2 total", st.putCount())
	}
	if got, err := base.Get(ctx, namespace, "feed:fresh"); err != nil || string(got) != wantHash {
		t.Fatalf("fresh stored hash = %q, %v", got, err)
	}
}
