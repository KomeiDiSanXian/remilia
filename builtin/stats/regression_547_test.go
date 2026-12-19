package stats

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// statsFaultStore 对指定 day 键/前缀注入 Get 错误或原始记录，并记录写入次数。
type statsFaultStore struct {
	state.Store
	targetKey string
	matchAll  string
	getErr    error
	injectRaw []byte
	puts      int
}

func (s *statsFaultStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if (s.targetKey != "" && key == s.targetKey) || (s.matchAll != "" && strings.HasPrefix(key, s.matchAll)) {
		if s.getErr != nil {
			return nil, s.getErr
		}
		if s.injectRaw != nil {
			return s.injectRaw, nil
		}
	}
	return s.Store.Get(ctx, namespace, key)
}

func (s *statsFaultStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.puts++
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func newStatsFaultHost(t *testing.T, st state.Store) *plugin.Host {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register stats: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	return h
}

// TestStatsLoadPropagatesStoreErrorWithoutClobbering547 覆盖 #547：
// 非 ErrNotFound 的读取错误必须让 load/Setup 失败，不能以零计数启动并在后续
// flush 覆盖持久化当日记录；持久化原始数据保持不变且没有发生写入。
func TestStatsLoadPropagatesStoreErrorWithoutClobbering547(t *testing.T) {
	ctx := context.Background()
	fixed := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	base := state.NewMemory()
	seed := []byte(`{"day":"2026-12-17","total":7,"chats":{"g1":7},"users":{"g1":{"u1":7}}}`)
	if err := base.Put(ctx, namespace, "day:2026-12-17", seed); err != nil {
		t.Fatalf("seed day: %v", err)
	}
	down := errors.New("backend down")
	st := &statsFaultStore{Store: base, targetKey: "day:2026-12-17", getErr: down}
	p := &Plugin{
		store: st, now: func() time.Time { return fixed }, day: "2026-12-17",
		chats: make(map[string]int), users: make(map[string]map[string]int),
	}
	err := p.load(ctx)
	if !errors.Is(err, down) || !strings.Contains(err.Error(), "load day 2026-12-17") {
		t.Fatalf("load error = %v, want wrapped backend down", err)
	}
	if st.puts != 0 {
		t.Fatalf("failed load performed %d writes, want 0", st.puts)
	}
	got, err := base.Get(ctx, namespace, "day:2026-12-17")
	if err != nil || string(got) != string(seed) {
		t.Fatalf("persisted day changed: got %q err=%v", got, err)
	}

	// Setup 集成路径：任意日期键读取失败都必须让 Host.Start 返回错误且不写 state。
	hostStore := &statsFaultStore{Store: state.NewMemory(), matchAll: "day:", getErr: down}
	h := newStatsFaultHost(t, hostStore)
	if err := h.Start(ctx); err == nil || !errors.Is(err, down) {
		t.Fatalf("Start error = %v, want backend down", err)
	}
	if hostStore.puts != 0 {
		t.Fatalf("failed setup performed %d state writes, want 0", hostStore.puts)
	}
}

// TestStatsCorruptDayRecordFailsSetupWithoutOverwrite547 覆盖 #547：
// 损坏的 day JSON 不得静默从零开始并覆盖，load/Setup 返回明确解码错误且原始
// 数据保留供排查/恢复。
func TestStatsCorruptDayRecordFailsSetupWithoutOverwrite547(t *testing.T) {
	ctx := context.Background()
	fixed := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	base := state.NewMemory()
	corrupt := []byte("{broken-json-547")
	if err := base.Put(ctx, namespace, "day:2026-12-17", corrupt); err != nil {
		t.Fatalf("seed corrupt day: %v", err)
	}
	st := &statsFaultStore{Store: base}
	p := &Plugin{
		store: st, now: func() time.Time { return fixed }, day: "2026-12-17",
		chats: make(map[string]int), users: make(map[string]map[string]int),
	}
	err := p.load(ctx)
	if err == nil || !strings.Contains(err.Error(), "decode day 2026-12-17") {
		t.Fatalf("load error = %v, want decode day error", err)
	}
	if st.puts != 0 {
		t.Fatalf("corrupt record load performed %d writes, want 0", st.puts)
	}
	got, err := base.Get(ctx, namespace, "day:2026-12-17")
	if err != nil || string(got) != string(corrupt) {
		t.Fatalf("corrupt record modified: got %q err=%v", got, err)
	}

	// Setup 集成路径：解码失败使 Host.Start 失败且不覆盖原始数据。
	hostStore := &statsFaultStore{Store: base, matchAll: "day:", injectRaw: corrupt}
	h := newStatsFaultHost(t, hostStore)
	if err := h.Start(ctx); err == nil || !strings.Contains(err.Error(), "decode day") {
		t.Fatalf("Start error = %v, want decode day error", err)
	}
	if hostStore.puts != 0 {
		t.Fatalf("corrupt record setup performed %d writes, want 0", hostStore.puts)
	}
	got, err = base.Get(ctx, namespace, "day:2026-12-17")
	if err != nil || string(got) != string(corrupt) {
		t.Fatalf("setup modified corrupt record: got %q err=%v", got, err)
	}
}
