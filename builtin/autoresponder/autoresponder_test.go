package autoresponder

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

func (e *emitter) reset() { e.texts = nil }

func eventFor(text string, role event.GroupRole) event.Event {
	return eventFrom(text, role, "u", "g")
}

func eventFrom(text string, role event.GroupRole, userID, chatID string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: chatID, IsGroup: true},
		Sender:   event.User{ID: userID, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func mustStore(t *testing.T) (*filestore.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	return st, dir
}

func newEngineHostWithStore(t *testing.T, st *filestore.Store, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #259：/auto 管理账号级规则，需要配置的账号级 admin。
		Config: map[string]map[string]any{"autoresponder": cfg, "permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return eng, h
}

func newEngineHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	st, _ := mustStore(t)
	return newEngineHostWithStore(t, st, cfg)
}

func pluginOf(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("autoresponder")
	if !ok || inst == nil {
		t.Fatal("autoresponder plugin missing")
	}
	return inst.(*Plugin)
}

func run(t *testing.T, eng *engine.Engine, em *emitter, ev event.Event) []string {
	t.Helper()
	em.reset()
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	return append([]string(nil), em.texts...)
}

func configRule(mode Mode, pattern, reply string) map[string]any {
	return map[string]any{"mode": string(mode), "pattern": pattern, "reply": reply}
}

func TestMatchModes(t *testing.T) {
	cfg := map[string]any{"rules": []any{
		configRule(ModeExact, "hi", "exact"),
		configRule(ModePrefix, "hello", "prefix"),
		configRule(ModeRegex, `^num:\d+$`, "regex"),
		configRule(ModeContains, "key", "contains"),
	}}
	_, h := newEngineHost(t, cfg)
	p := pluginOf(t, h)

	cases := []struct {
		text   string
		want   string
		expect bool
	}{
		{"hi", "exact", true},
		{"hi ", "exact", true}, // 事件正文已裁剪
		{"hi there", "", false},
		{"say hi", "", false},
		{"hello world", "prefix", true},
		{"hell", "", false},
		{"num:42", "regex", true},
		{"num:", "", false},
		{"the key is here", "contains", true},
		{"KEY is here", "", false},
		{"nothing", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			rule, ok := p.Match(tc.text)
			if ok != tc.expect {
				t.Fatalf("Match(%q) = %+v %v", tc.text, rule, ok)
			}
			if ok && rule.Reply != tc.want {
				t.Fatalf("Match(%q) reply = %q, want %q", tc.text, rule.Reply, tc.want)
			}
		})
	}
}

func TestOrderingIsDeterministic(t *testing.T) {
	cfg := map[string]any{"rules": []any{
		configRule(ModeContains, "hello", "short"),
		configRule(ModeContains, "hello world", "long"),
		configRule(ModeExact, "hello world", "exact"),
	}}
	_, h := newEngineHost(t, cfg)
	p := pluginOf(t, h)

	// exact 优先于 contains；同模式更长的 pattern 优先。
	if rule, ok := p.Match("hello world"); !ok || rule.Reply != "exact" {
		t.Fatalf("exact did not win: %+v %v", rule, ok)
	}
	if rule, ok := p.Match("well hello world!"); !ok || rule.Reply != "long" {
		t.Fatalf("long contains did not win: %+v %v", rule, ok)
	}
	first, _ := p.Match("well hello world!")
	for i := 0; i < 10; i++ {
		next, _ := p.Match("well hello world!")
		if next.ID != first.ID {
			t.Fatalf("ordering changed: %q != %q", next.ID, first.ID)
		}
	}
	// Rules 按优先级返回（exact -> prefix -> regex -> contains）。
	rules := p.Rules()
	if len(rules) != 3 || rules[0].Mode != ModeExact {
		t.Fatalf("rules order = %+v", rules)
	}
}

func TestKeywordReply(t *testing.T) {
	eng, _ := newEngineHost(t, map[string]any{"rules": map[string]any{"hello": "hi there", "hello world": "long first"}})
	em := &emitter{}
	if got := run(t, eng, em, eventFor("well hello world!", event.GroupRoleMember)); len(got) != 1 || got[0] != "long first" {
		t.Fatalf("texts = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hello", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("slash command replied: %+v", got)
	}
}

func TestAutoManage(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	em := &emitter{}

	// #259：群管理员不能修改账号级自动回复规则。
	if got := run(t, eng, em, eventFrom("/auto add ping pong", event.GroupRoleAdmin, "gadmin", "g")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("denied = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto add ping pong", event.GroupRoleMember)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add = %+v", got)
	}
	if rule, ok := pluginOf(t, h).Find("ping"); !ok || rule.Mode != ModeContains || rule.Reply != "pong" {
		t.Fatalf("rule = %+v %v", rule, ok)
	}
	if got := run(t, eng, em, eventFor("say ping", event.GroupRoleMember)); len(got) != 1 || got[0] != "pong" {
		t.Fatalf("texts = %+v", got)
	}
	// /ar 是 v1 兼容别名。
	if got := run(t, eng, em, eventFor("/ar list", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "ping") {
		t.Fatalf("ar list = %+v", got)
	}
}

func TestAddWithSeparatorAndModes(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	em := &emitter{}
	p := pluginOf(t, h)

	if got := run(t, eng, em, eventFor("/auto add exact 签到 => 签到成功", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add exact = %+v", got)
	}
	if got := run(t, eng, em, eventFor(`/auto add regex ^num:\\d+$ => 数字 => ok`, event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add regex = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto add prefix hello => hello there", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add prefix = %+v", got)
	}
	if rule, ok := p.Find("签到"); !ok || rule.Mode != ModeExact || rule.Reply != "签到成功" {
		t.Fatalf("exact rule = %+v %v", rule, ok)
	}
	if got := run(t, eng, em, eventFor("签到", event.GroupRoleMember)); len(got) != 1 || got[0] != "签到成功" {
		t.Fatalf("exact trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("我要签到", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("exact matched substring: %+v", got)
	}
	if got := run(t, eng, em, eventFor("num:7", event.GroupRoleMember)); len(got) != 1 || got[0] != "数字 => ok" {
		t.Fatalf("regex trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hello world", event.GroupRoleMember)); len(got) != 1 || got[0] != "hello there" {
		t.Fatalf("prefix trigger = %+v", got)
	}
	// 同一（模式, pattern）再次添加只更新回复，保留 ID。
	before, _ := p.Find("签到")
	if got := run(t, eng, em, eventFor("/auto add exact 签到 => 再次签到", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("update = %+v", got)
	}
	after, _ := p.Find("签到")
	if after.ID != before.ID || after.Reply != "再次签到" {
		t.Fatalf("update = %+v (before %+v)", after, before)
	}
}

func TestInvalidRegexRejected(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHostWithStore(t, st, nil)
	em := &emitter{}

	if got := run(t, eng, em, eventFor(`/auto add regex [ => x`, event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "正则") {
		t.Fatalf("invalid regex reply = %+v", got)
	}
	if rules := pluginOf(t, h).Rules(); len(rules) != 0 {
		t.Fatalf("invalid rule persisted: %+v", rules)
	}
	items, err := st.List(context.Background(), namespace, "rule:", 0)
	if err != nil || len(items) != 0 {
		t.Fatalf("store items = %+v err=%v", items, err)
	}
	if got := run(t, eng, em, eventFor(`/auto add regex ^hi+$ => hey`, event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("valid regex reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hiii", event.GroupRoleMember)); len(got) != 1 || got[0] != "hey" {
		t.Fatalf("regex trigger = %+v", got)
	}
}

func TestCooldownFirstAndSuppressed(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	p := pluginOf(t, h)
	base := time.Date(2026, 12, 13, 9, 5, 0, 0, time.UTC)
	p.now = func() time.Time { return base }
	em := &emitter{}

	if got := run(t, eng, em, eventFor("/auto add exact hi => yo", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	rule, _ := p.Find("hi")
	if got := run(t, eng, em, eventFor("/auto cooldown "+rule.ID+" 60", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "60s") {
		t.Fatalf("cooldown reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("first hit = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("suppressed hit replied: %+v", got)
	}
	// 冷却按（会话, 用户, 规则）计。
	if got := run(t, eng, em, eventFrom("hi", event.GroupRoleMember, "u2", "g")); len(got) != 1 {
		t.Fatalf("other user = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto cooldown "+rule.ID+" off", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "off") {
		t.Fatalf("off reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("cooldown off suppressed: %+v", got)
	}
	// 重新开启冷却会清掉旧记录的到期时间。
	if got := run(t, eng, em, eventFor("/auto cooldown "+rule.ID+" 60", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("on reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("re-enabled cooldown suppressed first hit: %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("re-enabled cooldown did not suppress: %+v", got)
	}
	base = base.Add(61 * time.Second)
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("after cooldown = %+v", got)
	}
}

func TestEnableDisable(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	p := pluginOf(t, h)
	em := &emitter{}

	if got := run(t, eng, em, eventFor("/auto add exact hi => yo --disabled", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	rule, _ := p.Find("hi")
	if rule.Enabled {
		t.Fatalf("rule should be disabled: %+v", rule)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("disabled rule replied: %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto enable "+rule.ID, event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已启用") {
		t.Fatalf("enable = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 || got[0] != "yo" {
		t.Fatalf("enabled trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto disable hi", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已停用") {
		t.Fatalf("disable = %+v", got)
	}
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("disabled again replied: %+v", got)
	}
}

func TestPersistenceAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	eng, h := newEngineHostWithStore(t, st, nil)
	em := &emitter{}

	if got := run(t, eng, em, eventFor("/auto add prefix hi => hello --cooldown=30", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	before, ok := pluginOf(t, h).Find("hi")
	if !ok {
		t.Fatal("rule missing")
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2 := newEngineHostWithStore(t, st2, nil)
	after, ok := pluginOf(t, h2).Find("hi")
	if !ok || after.ID != before.ID || after.CooldownSeconds != 30 || after.Mode != ModePrefix {
		t.Fatalf("reloaded = %+v %v (before %+v)", after, ok, before)
	}
	if got := run(t, eng2, em, eventFor("hi there", event.GroupRoleMember)); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("after restart = %+v", got)
	}
}

func TestManagePermissions(t *testing.T) {
	eng, h := newEngineHost(t, nil)
	p := pluginOf(t, h)
	em := &emitter{}

	if got := run(t, eng, em, eventFrom("/auto add hi yo", event.GroupRoleAdmin, "gadmin", "g")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("group admin add = %+v", got)
	}
	if got := run(t, eng, em, eventFrom("/auto remove hi", event.GroupRoleAdmin, "gadmin", "g")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("group admin remove = %+v", got)
	}
	if got := run(t, eng, em, eventFrom("/auto cooldown hi 10", event.GroupRoleAdmin, "gadmin", "g")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("group admin cooldown = %+v", got)
	}
	if len(p.Rules()) != 0 {
		t.Fatalf("member call mutated state: %+v", p.Rules())
	}

	run(t, eng, em, eventFor("/auto add exact hi => yo", event.GroupRoleAdmin))
	// 公开触发无需权限。
	if got := run(t, eng, em, eventFor("hi", event.GroupRoleMember)); len(got) != 1 || got[0] != "yo" {
		t.Fatalf("public trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/auto remove hi", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已删除") {
		t.Fatalf("admin remove = %+v", got)
	}
	if len(p.Rules()) != 0 {
		t.Fatalf("remove failed: %+v", p.Rules())
	}
	if got := run(t, eng, em, eventFor("/auto remove hi", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "不存在") {
		t.Fatalf("remove missing = %+v", got)
	}
}

func TestMapLegacy(t *testing.T) {
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	modes := []struct {
		raw  int
		want Mode
	}{
		{0, ModeExact},
		{1, ModeContains},
		{2, ModePrefix},
		{3, ModeRegex},
	}
	for _, tc := range modes {
		legacy := LegacyRule{
			ID: "7", Keyword: "hi", Response: "yo", Mode: tc.raw,
			CreatedAt: created, AuthorID: "42", Cooldown: 30,
		}
		rule, err := MapLegacy(legacy)
		if err != nil {
			t.Fatalf("MapLegacy mode %d: %v", tc.raw, err)
		}
		if rule.Mode != tc.want || rule.Pattern != "hi" || rule.Reply != "yo" {
			t.Fatalf("mapped = %+v", rule)
		}
		if rule.ID != legacyRuleID(tc.want, "hi") {
			t.Fatalf("id = %q", rule.ID)
		}
		if rule.CooldownSeconds != 30 || !rule.Enabled {
			t.Fatalf("cooldown/enabled = %+v", rule)
		}
		if rule.CreatedBy != "42" || !rule.CreatedAt.Equal(created) {
			t.Fatalf("metadata = %+v", rule)
		}
	}

	bad := []struct {
		name   string
		legacy LegacyRule
	}{
		{"unknown mode", LegacyRule{Keyword: "hi", Response: "yo", Mode: 4}},
		{"empty keyword", LegacyRule{Keyword: " ", Response: "yo"}},
		{"empty reply", LegacyRule{Keyword: "hi", Response: " "}},
		{"negative cooldown", LegacyRule{Keyword: "hi", Response: "yo", Cooldown: -1}},
		{"invalid regex", LegacyRule{Keyword: "[", Response: "yo", Mode: 3}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := MapLegacy(tc.legacy); err == nil || !strings.Contains(err.Error(), "不可映射") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestConfigRuleUpdatePersists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	cfg := map[string]any{"rules": map[string]any{"hi": "old"}}
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	eng, h := newEngineHostWithStore(t, st, cfg)
	em := &emitter{}

	before, ok := pluginOf(t, h).Find("hi")
	if !ok || before.ID != configID(ModeContains, "hi") || before.Reply != "old" {
		t.Fatalf("config rule = %+v %v", before, ok)
	}
	if got := run(t, eng, em, eventFor("/auto add hi => new", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2 := newEngineHostWithStore(t, st2, cfg)
	after, ok := pluginOf(t, h2).Find("hi")
	if !ok || after.ID != before.ID || after.Reply != "new" {
		t.Fatalf("persisted config override = %+v %v", after, ok)
	}
	if got := run(t, eng2, em, eventFor("say hi", event.GroupRoleMember)); len(got) != 1 || got[0] != "new" {
		t.Fatalf("trigger after restart = %+v", got)
	}
}

func TestLegacyStoreKeyIsMigrated(t *testing.T) {
	st, _ := mustStore(t)
	raw, err := jsonx.Marshal("hi there")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := st.Put(context.Background(), namespace, "rule:hello", raw); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// 旧版运行期数据优先于同名（模式 + pattern）配置声明。
	cfg := map[string]any{"rules": map[string]any{"hello": "config reply"}}
	eng, h := newEngineHostWithStore(t, st, cfg)
	rule, ok := pluginOf(t, h).Find("hello")
	if !ok || rule.Mode != ModeContains || rule.Reply != "hi there" {
		t.Fatalf("legacy rule = %+v %v", rule, ok)
	}
	if rule.ID != legacyRuleID(ModeContains, "hello") {
		t.Fatalf("legacy id = %q", rule.ID)
	}
	if _, err := st.Get(context.Background(), namespace, "rule:hello"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("legacy key still present: %v", err)
	}
	if _, err := st.Get(context.Background(), namespace, "rule:"+rule.ID); err != nil {
		t.Fatalf("migrated key missing: %v", err)
	}
	em := &emitter{}
	if got := run(t, eng, em, eventFor("say hello!", event.GroupRoleMember)); len(got) != 1 || got[0] != "hi there" {
		t.Fatalf("legacy trigger = %+v", got)
	}
}

func TestListShowsPriorityAndState(t *testing.T) {
	eng, _ := newEngineHost(t, nil)
	em := &emitter{}

	run(t, eng, em, eventFor("/auto add contains hello => short", event.GroupRoleAdmin))
	run(t, eng, em, eventFor("/auto add exact hi => exact --disabled", event.GroupRoleAdmin))
	got := run(t, eng, em, eventFor("/auto list", event.GroupRoleAdmin))
	if len(got) != 1 {
		t.Fatalf("list = %+v", got)
	}
	text := got[0]
	if !strings.Contains(text, "共 2 条") || !strings.Contains(text, "已停用") {
		t.Fatalf("list = %q", text)
	}
	if strings.Index(text, "exact") > strings.Index(text, "contains") {
		t.Fatalf("list order = %q", text)
	}
}
