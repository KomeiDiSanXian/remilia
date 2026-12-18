package auditlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

var fixedAuditTestNow = time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)

type emitter struct{ texts []string }

type manualRetentionTicker struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newManualRetentionTicker() *manualRetentionTicker {
	return &manualRetentionTicker{ticks: make(chan time.Time, 8), stopped: make(chan struct{})}
}

func (m *manualRetentionTicker) source(time.Duration) (<-chan time.Time, func()) {
	return m.ticks, func() { m.once.Do(func() { close(m.stopped) }) }
}

func (m *manualRetentionTicker) Tick() {
	m.ticks <- time.Time{}
}

func (m *manualRetentionTicker) Stopped() <-chan struct{} {
	return m.stopped
}

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func ev(text string, role event.GroupRole) event.Event {
	return evFrom("g", "u", text, role)
}

func evFrom(chat, user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

type testEnv struct {
	engine *engine.Engine
	host   *plugin.Host
	plugin *Plugin
}

// newTestEnv 启动 permission + auditlog 的账号 Host；cfg 是 plugins.auditlog。
//
// 未指定 dir/path 时强制使用 t.TempDir()，避免测试写入仓库内的 data/。
func newTestEnv(t *testing.T, cfg map[string]any) *testEnv {
	t.Helper()
	cfg = maps.Clone(cfg)
	if cfg == nil {
		cfg = map[string]any{}
	}
	if _, hasPath := cfg["path"]; !hasPath {
		if _, hasDir := cfg["dir"]; !hasDir {
			cfg["dir"] = t.TempDir()
		}
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
		Config: map[string]map[string]any{"auditlog": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("auditlog")
	if !ok {
		t.Fatal("auditlog instance missing")
	}
	p := inst.(*Plugin)
	p.now = func() time.Time { return fixedAuditTestNow }
	return &testEnv{engine: eng, host: h, plugin: p}
}

func (e *testEnv) process(t *testing.T, text string) *emitter {
	t.Helper()
	em := &emitter{}
	if err := e.engine.Process(engine.WithEmitter(context.Background(), em), ev(text, event.GroupRoleMember)); err != nil {
		t.Fatalf("Process %q: %v", text, err)
	}
	return em
}

func (e *testEnv) audit(t *testing.T, rec Record) {
	t.Helper()
	if err := e.plugin.Audit(rec); err != nil {
		t.Fatalf("Audit: %v", err)
	}
}

func hasText(em *emitter, sub string) bool {
	for _, text := range em.texts {
		if strings.Contains(text, sub) {
			return true
		}
	}
	return false
}

func TestAuditWritesCommands(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir})

	env.process(t, "/ping")
	recs, err := env.plugin.Recent(context.Background(), 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %+v", recs)
	}
	rec := recs[0]
	if rec.Action != ActionCommand || rec.Content != "/ping" {
		t.Fatalf("record = %+v", rec)
	}
	if rec.UserID != "u" || rec.ChatID != "g" || rec.Account != "t/p/a" {
		t.Fatalf("record identity = %+v", rec)
	}
	if rec.Meta["event_id"] != "e" {
		t.Fatalf("meta = %+v", rec.Meta)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.db")); err != nil {
		t.Fatalf("sqlite file: %v", err)
	}

	em := env.process(t, "/audit tail 5")
	if !hasText(em, "/ping") {
		t.Fatalf("tail reply = %+v", em.texts)
	}
}

func TestAuditSearchByUserActionTimeKeyword(t *testing.T) {
	env := newTestEnv(t, nil)
	now := fixedAuditTestNow.UTC().Add(-time.Hour)
	records := []Record{
		{Time: now, UserID: "u1", ChatID: "g1", Action: "permission.grant", Content: "/perm grant u2 admin"},
		{Time: now.Add(time.Hour), UserID: "u2", ChatID: "g1", Action: "command", Content: "/ping"},
		{Time: now.Add(2 * time.Hour), UserID: "u1", ChatID: "g2", Action: "acl.deny-user", Content: "/acl deny-user bad"},
	}
	for _, rec := range records {
		env.audit(t, rec)
	}
	ctx := context.Background()

	t.Run("user", func(t *testing.T) {
		got, err := env.plugin.Search(ctx, Filter{UserID: "u1"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 2 || got[0].Action != "permission.grant" || got[1].Action != "acl.deny-user" {
			t.Fatalf("user search = %+v", got)
		}
	})
	t.Run("action", func(t *testing.T) {
		got, err := env.plugin.ByAction(ctx, "command", 10)
		if err != nil {
			t.Fatalf("ByAction: %v", err)
		}
		if len(got) != 1 || got[0].UserID != "u2" {
			t.Fatalf("action search = %+v", got)
		}
		// 未显式传 Account 的记录按插件所属账号补齐。
		if got[0].Account != "t/p/a" {
			t.Fatalf("account = %q, want t/p/a", got[0].Account)
		}
	})
	t.Run("keyword", func(t *testing.T) {
		got, err := env.plugin.Search(ctx, Filter{Keyword: "DENY-USER"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 1 || got[0].Action != "acl.deny-user" {
			t.Fatalf("keyword search = %+v", got)
		}
	})
	t.Run("time-window", func(t *testing.T) {
		got, err := env.plugin.Search(ctx, Filter{
			Since: now.Add(30 * time.Minute),
			Until: now.Add(90 * time.Minute),
		})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 1 || got[0].Action != "command" {
			t.Fatalf("time search = %+v", got)
		}
	})
	t.Run("chat", func(t *testing.T) {
		got, err := env.plugin.Search(ctx, Filter{ChatID: "g2"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 1 || got[0].Action != "acl.deny-user" {
			t.Fatalf("chat search = %+v", got)
		}
	})
	t.Run("by-user", func(t *testing.T) {
		got, err := env.plugin.ByUser(ctx, "u2", 5)
		if err != nil {
			t.Fatalf("ByUser: %v", err)
		}
		if len(got) != 1 || got[0].Action != "command" {
			t.Fatalf("ByUser = %+v", got)
		}
	})
}

func TestAuditRecentLimitAndStats(t *testing.T) {
	env := newTestEnv(t, nil)
	now := fixedAuditTestNow.UTC().Add(-time.Hour)
	for i := range 5 {
		env.audit(t, Record{
			Time:    now.Add(time.Duration(i) * time.Minute),
			UserID:  "u1",
			ChatID:  "g1",
			Action:  "command",
			Content: "/ping",
		})
	}
	ctx := context.Background()
	recs, err := env.plugin.Recent(ctx, 3)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("recent = %d, want 3", len(recs))
	}
	for i := 1; i < len(recs); i++ {
		if recs[i].Time.Before(recs[i-1].Time) {
			t.Fatalf("recent not ascending: %+v", recs)
		}
	}
	st, err := env.plugin.Stats(ctx, now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.Total != 5 {
		t.Fatalf("total = %d, want 5", st.Total)
	}
	if len(st.Users) != 1 || st.Users[0].ID != "u1" || st.Users[0].Count != 5 {
		t.Fatalf("users = %+v", st.Users)
	}
	if len(st.Actions) != 1 || st.Actions[0].ID != "command" || st.Actions[0].Count != 5 {
		t.Fatalf("actions = %+v", st.Actions)
	}
	if len(st.Chats) != 1 || st.Chats[0].ID != "g1" {
		t.Fatalf("chats = %+v", st.Chats)
	}
}

func TestAuditRequiresAction(t *testing.T) {
	env := newTestEnv(t, nil)
	if err := env.plugin.Audit(Record{UserID: "u1"}); err == nil {
		t.Fatal("expected error for empty action")
	}
}

func TestAuditRetentionSQLite(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir, "retention_days": 7})
	ctx := context.Background()
	now := fixedAuditTestNow.UTC()
	env.audit(t, Record{Time: now.AddDate(0, 0, -30), UserID: "old", Action: "command", Content: "/old"})
	env.audit(t, Record{Time: now, UserID: "new", Action: "command", Content: "/new"})

	retained := make(chan struct{}, 1)
	env.plugin.onRetention = func() { retained <- struct{}{} }
	env.plugin.runRetention(ctx)
	select {
	case <-retained:
	default:
		t.Fatal("onRetention hook not called")
	}

	// 直接查全量（绕过 Filter 默认保留窗口），验证旧行已删除。
	all, err := env.plugin.store.Search(ctx, Filter{Since: now.AddDate(0, 0, -365), Limit: 10})
	if err != nil {
		t.Fatalf("store search: %v", err)
	}
	if len(all) != 1 || all[0].UserID != "new" {
		t.Fatalf("rows after retention = %+v", all)
	}
}

func TestAuditRetentionJSONL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	now := fixedAuditTestNow.UTC()
	oldLine := mustMarshalLine(t, Record{Time: now.AddDate(0, 0, -30), UserID: "old", Action: "command", Content: "/old"})
	newLine := mustMarshalLine(t, Record{Time: now, UserID: "new", Action: "command", Content: "/new"})
	if err := os.WriteFile(path, []byte(oldLine+newLine), 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}
	env := newTestEnv(t, map[string]any{"backend": "jsonl", "path": path, "retention_days": 7})

	if _, err := env.plugin.store.Cleanup(context.Background(), retentionCutoff(now, 7)); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if strings.Contains(string(raw), "/old") {
		t.Fatalf("old record not removed: %s", raw)
	}
	if !strings.Contains(string(raw), "/new") {
		t.Fatalf("new record missing: %s", raw)
	}
	// 清理后文件仍可追加。
	env.audit(t, Record{UserID: "after", Action: "command", Content: "/after"})
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after append: %v", err)
	}
	if !strings.Contains(string(raw), "/after") {
		t.Fatalf("append after cleanup failed: %s", raw)
	}
}

func TestAuditJSONLLegacyTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	legacy := fmt.Sprintf(`{"time":%q,"event_id":"e1","chat_id":"g","user_id":"u","kind":"group_message","text":"/legacy"}`,
		fixedAuditTestNow.UTC().Add(-time.Hour).Format(time.RFC3339))
	fresh := mustMarshalLine(t, Record{
		Time: fixedAuditTestNow.UTC(), UserID: "u2", ChatID: "g", Action: "permission.grant", Content: "/perm grant u3 admin",
	})
	if err := os.WriteFile(path, []byte(legacy+"\n"+fresh), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	env := newTestEnv(t, map[string]any{"backend": "jsonl", "dir": dir})

	recs, err := env.plugin.Recent(context.Background(), 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("recent = %+v", recs)
	}
	if recs[0].Action != ActionCommand || recs[0].Content != "/legacy" {
		t.Fatalf("legacy record = %+v", recs[0])
	}
	if recs[0].Meta["event_id"] != "e1" {
		t.Fatalf("legacy meta = %+v", recs[0].Meta)
	}
	if recs[1].Action != "permission.grant" {
		t.Fatalf("fresh record = %+v", recs[1])
	}
}

// TestAuditLogAdoptsExistingJSONLWhenNoBackendConfigured 覆盖 #353：未显式
// 配置 backend/path 时，若目录中已有旧版 audit.jsonl，必须自动采用 JSONL，
// 避免升级后静默创建空 audit.db 导致历史不可见。
func TestAuditLogAdoptsExistingJSONLWhenNoBackendConfigured(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	now := fixedAuditTestNow.UTC()
	legacy := fmt.Sprintf(`{"time":%q,"event_id":"e1","chat_id":"g","user_id":"u","kind":"group_message","text":"/legacy"}`,
		now.Add(-2*time.Hour).Format(time.RFC3339))
	fresh := mustMarshalLine(t, Record{
		Time: now.Add(-time.Hour), UserID: "u2", ChatID: "g", Action: "permission.grant", Content: "/perm grant u3 admin",
	})
	if err := os.WriteFile(path, []byte(legacy+"\n"+fresh), 0o600); err != nil {
		t.Fatalf("write legacy audit.jsonl: %v", err)
	}

	ctx := context.Background()
	env := newTestEnv(t, map[string]any{"dir": dir})
	if env.plugin.backend != backendJSONL {
		t.Fatalf("backend = %q, want %q", env.plugin.backend, backendJSONL)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.db")); !os.IsNotExist(err) {
		t.Fatalf("audit.db should not be created when adopting legacy JSONL: %v", err)
	}
	recs, err := env.plugin.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("legacy recent records = %+v, want 2", recs)
	}
	if recs[0].Action != ActionCommand || recs[0].Content != "/legacy" {
		t.Fatalf("legacy record = %+v", recs[0])
	}
	if recs[1].Action != "permission.grant" || recs[1].Content != "/perm grant u3 admin" {
		t.Fatalf("fresh record = %+v", recs[1])
	}
	byAction, err := env.plugin.ByAction(ctx, "permission.grant", 10)
	if err != nil || len(byAction) != 1 || byAction[0].Content != "/perm grant u3 admin" {
		t.Fatalf("ByAction = %+v, %v", byAction, err)
	}

	// 新记录继续追加到旧 JSONL，历史不被覆盖或重复。
	env.process(t, "/ping")
	recs, err = env.plugin.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("Recent after append: %v", err)
	}
	if len(recs) != 3 || recs[2].Content != "/ping" {
		t.Fatalf("records after append = %+v", recs)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	for _, want := range []string{"/legacy", "/perm grant u3 admin", "/ping"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("audit.jsonl missing %q: %s", want, raw)
		}
	}

	// 重复启动仍采用同一 JSONL，不重复导入、不生成空库。
	if err := env.host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	env2 := newTestEnv(t, map[string]any{"dir": dir})
	if env2.plugin.backend != backendJSONL {
		t.Fatalf("restart backend = %q, want %q", env2.plugin.backend, backendJSONL)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.db")); !os.IsNotExist(err) {
		t.Fatalf("restart created audit.db: %v", err)
	}
	recs, err = env2.plugin.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("restart Recent: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("restart recent count = %d, want 3 (no duplicates): %+v", len(recs), recs)
	}
}

// TestAuditExplicitSQLiteIgnoresLegacyJSONLAdoption 确认显式配置语义不变：
// 即使目录中存在旧版 audit.jsonl，显式 backend=sqlite 仍使用 audit.db。
func TestAuditExplicitSQLiteIgnoresLegacyJSONLAdoption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	line := mustMarshalLine(t, Record{
		Time: fixedAuditTestNow.UTC().Add(-time.Hour), UserID: "u", Action: ActionCommand, Content: "/legacy",
	})
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatalf("write legacy audit.jsonl: %v", err)
	}
	env := newTestEnv(t, map[string]any{"dir": dir, "backend": "sqlite"})
	if env.plugin.backend != backendSQLite {
		t.Fatalf("explicit backend = %q, want %q", env.plugin.backend, backendSQLite)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.db")); err != nil {
		t.Fatalf("explicit sqlite did not create audit.db: %v", err)
	}
	recs, err := env.plugin.Recent(context.Background(), 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("explicit sqlite unexpectedly read legacy JSONL: %+v", recs)
	}
}

func TestAuditRestartPersistenceSQLite(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	start := func() (*plugin.Host, *Plugin) {
		t.Helper()
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(),
			Config: map[string]map[string]any{"auditlog": {"dir": dir}},
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		inst, _ := h.Get("auditlog")
		return h, inst.(*Plugin)
	}
	h1, p1 := start()
	if err := p1.Audit(Record{UserID: "u1", ChatID: "g1", Action: "permission.grant", Content: "/perm grant u2 admin"}); err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if err := h1.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	h2, p2 := start()
	defer func() { _ = h2.Stop(ctx) }()
	recs, err := p2.ByUser(ctx, "u1", 10)
	if err != nil {
		t.Fatalf("ByUser: %v", err)
	}
	if len(recs) != 1 || recs[0].Action != "permission.grant" {
		t.Fatalf("records after restart = %+v", recs)
	}
}

func TestAuditExportFile(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir})
	now := fixedAuditTestNow.UTC().Add(-time.Minute)
	for i := range 3 {
		env.audit(t, Record{
			Time: now.Add(time.Duration(i) * time.Second), UserID: "u1", ChatID: "g1",
			Action: "command", Content: "/ping",
		})
	}
	path, count, err := env.plugin.Export(context.Background(), 2)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
	if !strings.HasPrefix(path, filepath.Join(dir, "exports")) {
		t.Fatalf("export path = %q", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("export lines = %d, want 2", len(lines))
	}
	var rec Record
	if err := jsonx.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("decode export line: %v", err)
	}
	if rec.Action != "command" || rec.Content != "/ping" {
		t.Fatalf("exported record = %+v", rec)
	}
	other, _, err := env.plugin.Export(context.Background(), 2)
	if err != nil {
		t.Fatalf("second Export: %v", err)
	}
	if other == path {
		t.Fatal("exports must not overwrite each other")
	}
}

func TestLogsCommands(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir})
	now := fixedAuditTestNow.UTC().Add(-time.Minute)
	env.audit(t, Record{Time: now, UserID: "u1", ChatID: "g1", Action: "permission.grant", Content: "/perm grant u2 admin"})
	env.audit(t, Record{Time: now.Add(time.Second), UserID: "u2", ChatID: "g1", Action: "command", Content: "/ping"})

	t.Run("recent", func(t *testing.T) {
		em := env.process(t, "/logs recent 5")
		if !hasText(em, "permission.grant") || !hasText(em, "/ping") {
			t.Fatalf("recent reply = %+v", em.texts)
		}
	})
	t.Run("search", func(t *testing.T) {
		em := env.process(t, "/logs search user=u1 action=permission.grant kw=grant limit=5")
		if !hasText(em, "permission.grant") || hasText(em, "/ping") {
			t.Fatalf("search reply = %+v", em.texts)
		}
	})
	t.Run("user", func(t *testing.T) {
		em := env.process(t, "/logs user u2 5")
		if !hasText(em, "/ping") || hasText(em, "permission.grant") {
			t.Fatalf("user reply = %+v", em.texts)
		}
	})
	t.Run("action", func(t *testing.T) {
		em := env.process(t, "/logs action permission.grant 5")
		if !hasText(em, "permission.grant") {
			t.Fatalf("action reply = %+v", em.texts)
		}
	})
	t.Run("stats", func(t *testing.T) {
		em := env.process(t, "/logs stats")
		if !hasText(em, "总计") || !hasText(em, "用户 TOP") {
			t.Fatalf("stats reply = %+v", em.texts)
		}
	})
	t.Run("export", func(t *testing.T) {
		em := env.process(t, "/logs export limit=10")
		if !hasText(em, "已导出") {
			t.Fatalf("export reply = %+v", em.texts)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "exports"))
		if err != nil || len(entries) == 0 {
			t.Fatalf("exports dir: entries=%v err=%v", entries, err)
		}
	})
	t.Run("audit-tail", func(t *testing.T) {
		em := env.process(t, "/audit tail 5")
		if !hasText(em, "permission.grant") {
			t.Fatalf("audit tail reply = %+v", em.texts)
		}
	})
	t.Run("usage", func(t *testing.T) {
		em := env.process(t, "/logs search bogus=1")
		if !hasText(em, "未知参数") {
			t.Fatalf("usage reply = %+v", em.texts)
		}
	})
	t.Run("bare-logs-not-handled", func(t *testing.T) {
		em := env.process(t, "/logs")
		if len(em.texts) != 0 {
			t.Fatalf("bare /logs should stay with logviewer, got %+v", em.texts)
		}
	})
	t.Run("denied", func(t *testing.T) {
		em := &emitter{}
		if err := env.engine.Process(engine.WithEmitter(context.Background(), em),
			evFrom("g", "stranger", "/logs recent", event.GroupRoleMember)); err != nil {
			t.Fatalf("Process denied: %v", err)
		}
		if !hasText(em, "权限不足") {
			t.Fatalf("denied reply = %+v", em.texts)
		}
	})
}

func TestAuditCapturesInteraction(t *testing.T) {
	env := newTestEnv(t, nil)
	evt := ev("/start", event.GroupRoleMember)
	evt.Kind = event.KindInteraction
	em := &emitter{}
	if err := env.engine.Process(engine.WithEmitter(context.Background(), em), evt); err != nil {
		t.Fatalf("Process: %v", err)
	}
	recs, err := env.plugin.Recent(context.Background(), 5)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %+v", recs)
	}
	if recs[0].Action != ActionInteraction || recs[0].Content != "/start" {
		t.Fatalf("interaction record = %+v", recs[0])
	}
	if recs[0].Meta["kind"] != string(event.KindInteraction) {
		t.Fatalf("meta = %+v", recs[0].Meta)
	}
}

func TestAuditCloseIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnv(t, map[string]any{"dir": dir})
	env.audit(t, Record{UserID: "u1", Action: "command", Content: "/ping"})
	if err := env.plugin.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := env.plugin.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestAuditTailHonorsCount 覆盖 #285：/audit tail N 必须使用 N，而不是固定 20。
func TestAuditTailHonorsCount(t *testing.T) {
	env := newTestEnv(t, nil)
	now := fixedAuditTestNow.UTC().Add(-time.Minute)
	for i := range 5 {
		env.audit(t, Record{
			Time: now.Add(time.Duration(i) * time.Second), UserID: "u1", ChatID: "g1",
			Action: "command", Content: fmt.Sprintf("/cmd%d", i),
		})
	}
	em := env.process(t, "/audit tail 2")
	lines := strings.Split(strings.TrimSpace(strings.Join(em.texts, "\n")), "\n")
	if len(lines) != 2 {
		t.Fatalf("tail 2 returned %d lines: %q", len(lines), strings.Join(em.texts, "\n"))
	}
}

// TestAuditRetentionRunsPeriodically 覆盖 #285：retention 必须由后台周期任务执行，
// 不能只在 Setup 时清理一次。
func TestAuditRetentionRunsPeriodically(t *testing.T) {
	dir := t.TempDir()
	store, err := newJSONLStore(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("newJSONLStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for _, rec := range []Record{
		{Time: now.AddDate(0, 0, -10), UserID: "u1", Action: "command", Content: "old"},
		{Time: now, UserID: "u1", Action: "command", Content: "keep"},
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	ticker := newManualRetentionTicker()
	p := &Plugin{
		backend:           backendJSONL,
		dir:               dir,
		retention:         1,
		retentionInterval: time.Hour,
		now:               func() time.Time { return now },
		logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:             store,
		newTicker:         ticker.source,
	}
	ran := make(chan struct{}, 1)
	p.onRetention = func() { ran <- struct{}{} }
	p.startRetention(ctx)
	t.Cleanup(func() { _ = p.Close() })

	ticker.Tick()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("periodic retention did not run (deadlock guard)")
	}
	recs, err := store.Recent(ctx, 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 1 || recs[0].Content != "keep" {
		t.Fatalf("records after periodic retention = %+v", recs)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-ticker.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("retention ticker was not stopped")
	}
	ticker.Tick()
	select {
	case <-ran:
		t.Fatal("retention loop ran after Close")
	default:
	}
}

// TestAuditRetentionDaysBound 覆盖 #285：retention_days 转 int 前必须限制上限。
func TestAuditRetentionDaysBound(t *testing.T) {
	cfg, err := loadConfig(&plugin.Context{Config: map[string]any{"retention_days": int64(7)}})
	if err != nil || cfg.retentionDays != 7 {
		t.Fatalf("loadConfig retention_days=7 = %+v, %v", cfg, err)
	}
	if _, err := loadConfig(&plugin.Context{Config: map[string]any{
		"retention_days": int64(maxRetentionDays + 1),
	}}); err == nil {
		t.Fatal("loadConfig should reject retention_days above maxRetentionDays")
	}
}

func mustMarshalLine(t *testing.T, rec Record) string {
	t.Helper()
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw) + "\n"
}

type captureFailStore struct {
	err     error
	appends int
}

func (s *captureFailStore) Append(context.Context, Record) error {
	s.appends++
	return s.err
}
func (s *captureFailStore) Search(context.Context, Filter) ([]Record, error) { return nil, nil }
func (s *captureFailStore) Recent(context.Context, int) ([]Record, error)    { return nil, nil }
func (s *captureFailStore) Stats(context.Context, time.Time) (Stats, error)  { return Stats{}, nil }
func (s *captureFailStore) Cleanup(context.Context, time.Time) (int, error)  { return 0, nil }
func (s *captureFailStore) Close() error                                     { return nil }

// TestAuditCaptureStoreFailureDoesNotFailEvent 覆盖 #346：审计存储失败只上报
// 一次，capture handler 返回 nil，不得让业务事件失败。
func TestAuditCaptureStoreFailureDoesNotFailEvent(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"disk full", errors.New("disk full")},
		{"sqlite busy", errors.New("SQLITE_BUSY")},
		{"read-only", errors.New("read-only file system")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			store := &captureFailStore{err: tc.err}
			eng := engine.New()
			p := &Plugin{
				backend:   backendSQLite,
				dir:       t.TempDir(),
				retention: defaultRetentionDays,
				now:       func() time.Time { return fixedAuditTestNow },
				logger:    logger,
				store:     store,
				engine:    eng,
			}
			eng.On(event.KindGroupMessage, p.captureRule).
				ID("auditlog/test").
				Priority(3000).
				Handle(p.capture)
			em := &emitter{}
			if err := eng.Process(engine.WithEmitter(context.Background(), em),
				ev("/ping", event.GroupRoleMember)); err != nil {
				t.Fatalf("capture store failure failed event: %v", err)
			}
			if store.appends != 1 {
				t.Fatalf("store appends = %d, want 1", store.appends)
			}
			if got := strings.Count(logs.String(), "auditlog: capture failed"); got != 1 {
				t.Fatalf("capture failure log count = %d, want 1: %s", got, logs.String())
			}
		})
	}
}
