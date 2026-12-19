package customcommands

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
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

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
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
	return eventFrom(text, role, "u", "", "g", "")
}

func eventFrom(text string, role event.GroupRole, userID, userName, chatID, chatName string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: chatID, Name: chatName, IsGroup: true},
		Sender:   event.User{ID: userID, DisplayName: userName, GroupRole: role},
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

func newEngineHost(t *testing.T, st *filestore.Store, cfg map[string]any) (*engine.Engine, *plugin.Host) {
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
		// #259：/cmd 写入账号级规则表，需要配置的账号级 admin。
		Config: map[string]map[string]any{"customcommands": cfg, "permission": {"admins": []any{"u"}}},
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

func pluginOf(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("customcommands")
	if !ok || inst == nil {
		t.Fatal("customcommands plugin missing")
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

func TestRenderDeterministic(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 13, 9, 5, 7, 0, loc)
	base := eventFrom("", event.GroupRoleMember, "u1", "小明", "g1", "测试群")

	cases := []struct {
		name string
		tmpl string
		ev   event.Event
		want string
	}{
		{
			name: "all variables",
			tmpl: "你好 {user} @ {group} {time} {date} {datetime}",
			ev:   base,
			want: "你好 小明 @ 测试群 09:05 12-13 2026-12-13T09:05:07+08:00",
		},
		{
			name: "user falls back to id",
			tmpl: "{user}",
			ev:   eventFrom("", event.GroupRoleMember, "10001", "", "g1", "群"),
			want: "10001",
		},
		{
			name: "user falls back to literal",
			tmpl: "{user}",
			ev:   eventFrom("", event.GroupRoleMember, "", "", "g1", "群"),
			want: "用户",
		},
		{
			name: "group falls back to id",
			tmpl: "{group}",
			ev:   eventFrom("", event.GroupRoleMember, "u", "名", "g1", ""),
			want: "g1",
		},
		{
			name: "chat is alias of group",
			tmpl: "{chat}",
			ev:   base,
			want: "测试群",
		},
		{
			name: "unknown placeholder is preserved",
			tmpl: "{nope} {user}",
			ev:   base,
			want: "{nope} 小明",
		},
		{
			name: "nested braces",
			tmpl: "{{user}}",
			ev:   base,
			want: "{小明}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := Render(tc.tmpl, tc.ev, now)
			second := Render(tc.tmpl, tc.ev, now)
			if first != tc.want {
				t.Fatalf("Render = %q, want %q", first, tc.want)
			}
			if first != second {
				t.Fatalf("Render is not deterministic: %q != %q", first, second)
			}
		})
	}
}

func TestConfigCommandAndRuntimeAdd(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, map[string]any{"commands": map[string]any{"hello": "world"}})
	em := &emitter{}

	if got := run(t, eng, em, eventFor("/hello", event.GroupRoleMember)); len(got) != 1 || got[0] != "world" {
		t.Fatalf("texts = %+v", got)
	}

	// #259：群管理员（即使 group admin）不能修改账号级命令表。
	if got := run(t, eng, em, eventFrom("/cmd add bye see you", event.GroupRoleAdmin, "gadmin", "", "g", "")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("denied reply = %+v", got)
	}

	if got := run(t, eng, em, eventFor("/cmd add bye see you", event.GroupRoleMember)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add reply = %+v", got)
	}
	if reply, ok := pluginOf(t, h).Get("bye"); !ok || reply != "see you" {
		t.Fatal("command not added")
	}
	if got := run(t, eng, em, eventFor("/bye", event.GroupRoleMember)); len(got) != 1 || got[0] != "see you" {
		t.Fatalf("bye texts = %+v", got)
	}
}

func TestCommandsPersist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	_, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	if err := p.Set(context.Background(), "persist", "yes"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	added, ok := p.Find("persist")
	if !ok || added.Response != "yes" {
		t.Fatalf("persisted in-memory = %+v %v", added, ok)
	}

	st2, _ := filestore.Open(filestore.Config{Dir: dir})
	reg := plugin.NewRegistry()
	_ = reg.Register(permission.New)
	_ = reg.Register(New)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h2, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: st2})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(context.Background()); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(context.Background())
	loaded, ok := pluginOf(t, h2).Find("persist")
	if !ok || loaded.Response != "yes" {
		t.Fatalf("persisted = %+v %v", loaded, ok)
	}
	if loaded.ID != added.ID {
		t.Fatalf("id changed across restart: %q -> %q", added.ID, loaded.ID)
	}
}

func TestAliasesAndVariablesAtTrigger(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 12, 13, 9, 5, 0, 0, loc)
	p.now = func() time.Time { return base }
	em := &emitter{}

	got := run(t, eng, em, eventFor(`/cmd add greet "你好 {user}，现在是 {time}" --alias=hi,hey`, event.GroupRoleAdmin))
	if len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add reply = %+v", got)
	}
	rule, ok := p.Find("greet")
	if !ok {
		t.Fatal("greet missing")
	}
	if len(rule.Aliases) != 2 || rule.Aliases[0] != "hi" || rule.Aliases[1] != "hey" {
		t.Fatalf("aliases = %+v", rule.Aliases)
	}
	if got, ok := p.Find("hi"); !ok || got.ID != rule.ID {
		t.Fatalf("alias lookup = %+v %v", got, ok)
	}

	ev := eventFrom("/hi", event.GroupRoleMember, "u9", "小蓝", "g1", "测试群")
	if got := run(t, eng, em, ev); len(got) != 1 || got[0] != "你好 小蓝，现在是 09:05" {
		t.Fatalf("alias trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/greet", event.GroupRoleMember)); len(got) != 1 || !strings.Contains(got[0], "你好") {
		t.Fatalf("name trigger = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hey", event.GroupRoleMember)); len(got) != 1 || !strings.Contains(got[0], "你好") {
		t.Fatalf("second alias trigger = %+v", got)
	}
}

func TestCooldownFirstAndSuppressed(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	base := time.Date(2026, 12, 13, 9, 5, 0, 0, time.UTC)
	p.now = func() time.Time { return base }
	em := &emitter{}

	if got := run(t, eng, em, eventFor("/cmd add hi 你好 --cooldown=30", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add reply = %+v", got)
	}

	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("first hit = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("suppressed hit replied: %+v", got)
	}
	// 冷却按（会话, 用户, 规则）计，其他用户不受影响。
	other := eventFrom("/hi", event.GroupRoleMember, "u2", "", "g", "")
	if got := run(t, eng, em, other); len(got) != 1 {
		t.Fatalf("other user = %+v", got)
	}

	if got := run(t, eng, em, eventFor("/cmd cooldown hi off", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "off") {
		t.Fatalf("cooldown off reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("cooldown off did not reply: %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("cooldown off suppressed: %+v", got)
	}
	// 重新开启冷却会清掉旧记录的到期时间。
	if got := run(t, eng, em, eventFor("/cmd cooldown hi 30", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("cooldown on reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("re-enabled cooldown suppressed first hit: %+v", got)
	}
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("re-enabled cooldown did not suppress: %+v", got)
	}
	base = base.Add(31 * time.Second)
	if got := run(t, eng, em, eventFor("/hi", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("after cooldown = %+v", got)
	}
}

func TestStableIDsAcrossDeleteAndReadd(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	em := &emitter{}

	first, err := p.Add(context.Background(), RuleSpec{Name: "temp", Response: "one", Aliases: []string{"t1"}})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got := run(t, eng, em, eventFor("/cmd remove temp", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已删除") {
		t.Fatalf("remove reply = %+v", got)
	}
	if _, ok := p.Find("temp"); ok {
		t.Fatal("temp still present")
	}
	second, err := p.Add(context.Background(), RuleSpec{Name: "temp", Response: "two"})
	if err != nil {
		t.Fatalf("Add again: %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("id reused after delete: %q", first.ID)
	}
	// 旧别名不应再指向新规则。
	if _, ok := p.Find("t1"); ok {
		t.Fatal("stale alias still resolves")
	}
	// 旧 matcher 已注册，但按当前索引找不到规则时应静默。
	if got := run(t, eng, em, eventFor("/t1", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("stale alias replied: %+v", got)
	}
	// 按 ID 删除。
	if got := run(t, eng, em, eventFor("/cmd remove "+second.ID, event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "已删除") {
		t.Fatalf("remove by id reply = %+v", got)
	}
	if _, ok := p.Find(second.ID); ok {
		t.Fatal("remove by id failed")
	}
}

func TestRulesPersistWithAliasesAndCooldown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}

	if got := run(t, eng, em, eventFor(`/cmd add greet "你好 {user}" --alias=hi --cooldown=30`, event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add reply = %+v", got)
	}
	before, ok := pluginOf(t, h).Find("greet")
	if !ok {
		t.Fatal("greet missing")
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	eng2, h2 := newEngineHost(t, st2, nil)
	after, ok := pluginOf(t, h2).Find("greet")
	if !ok || after.ID != before.ID || after.CooldownSeconds != 30 {
		t.Fatalf("reloaded = %+v %v (before %+v)", after, ok, before)
	}
	if len(after.Aliases) != 1 || after.Aliases[0] != "hi" {
		t.Fatalf("aliases after restart = %+v", after.Aliases)
	}
	if got := run(t, eng2, &emitter{}, eventFrom("/hi", event.GroupRoleMember, "u1", "小明", "g", "")); len(got) != 1 || got[0] != "你好 小明" {
		t.Fatalf("alias after restart = %+v", got)
	}
}

func TestManagePermissionsAndInvalidNames(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	em := &emitter{}

	if got := run(t, eng, em, eventFrom("/cmd remove nope", event.GroupRoleAdmin, "gadmin", "", "g", "")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("group admin remove = %+v", got)
	}
	if got := run(t, eng, em, eventFrom("/cmd cooldown nope 30", event.GroupRoleAdmin, "gadmin", "", "g", "")); len(got) != 1 || !strings.Contains(got[0], "权限不足") {
		t.Fatalf("group admin cooldown = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/cmd add bad/name hi", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "只能包含") {
		t.Fatalf("invalid name reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/cmd add help hi", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "保留名") {
		t.Fatalf("reserved name reply = %+v", got)
	}
	if len(p.Rules()) != 0 {
		t.Fatalf("invalid rules persisted: %+v", p.Rules())
	}

	if got := run(t, eng, em, eventFor("/cmd add greet hi", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/cmd add greet2 hi --alias=greet", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "占用") {
		t.Fatalf("alias conflict = %+v", got)
	}
	// 公开触发无需权限。
	if got := run(t, eng, em, eventFor("/greet", event.GroupRoleMember)); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("public trigger = %+v", got)
	}
}

func TestListAndShow(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}

	run(t, eng, em, eventFor("/cmd add zebra Z", event.GroupRoleAdmin))
	run(t, eng, em, eventFor("/cmd add alpha A --alias=a", event.GroupRoleAdmin))
	got := run(t, eng, em, eventFor("/cmd list", event.GroupRoleAdmin))
	if len(got) != 1 {
		t.Fatalf("list = %+v", got)
	}
	if strings.Index(got[0], "/alpha") > strings.Index(got[0], "/zebra") {
		t.Fatalf("list is not sorted: %q", got[0])
	}
	got = run(t, eng, em, eventFor("/cmd show a", event.GroupRoleAdmin))
	if len(got) != 1 || !strings.Contains(got[0], "命令 /alpha") || !strings.Contains(got[0], "响应：A") {
		t.Fatalf("show = %+v rules=%+v", got, pluginOf(t, h).Rules())
	}
	if got := run(t, eng, em, eventFor("/cmd show missing", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "不存在") {
		t.Fatalf("show missing = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/cmd remove missing", event.GroupRoleAdmin)); len(got) != 1 || !strings.Contains(got[0], "不存在") {
		t.Fatalf("remove missing = %+v", got)
	}
}

func TestConfigRuleUpdatePersists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	cfg := map[string]any{"commands": map[string]any{"greet": "old"}}
	st, _ := filestore.Open(filestore.Config{Dir: dir})
	eng, h := newEngineHost(t, st, cfg)
	em := &emitter{}

	before, ok := pluginOf(t, h).Find("greet")
	if !ok || before.ID != configID("greet") || before.Response != "old" {
		t.Fatalf("config rule = %+v %v", before, ok)
	}
	if got := run(t, eng, em, eventFor("/cmd add greet new", event.GroupRoleAdmin)); len(got) != 1 {
		t.Fatalf("add = %+v", got)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng2, h2 := newEngineHost(t, st2, cfg)
	after, ok := pluginOf(t, h2).Find("greet")
	if !ok || after.ID != before.ID || after.Response != "new" {
		t.Fatalf("persisted config override = %+v %v", after, ok)
	}
	if got := run(t, eng2, em, eventFor("/greet", event.GroupRoleMember)); len(got) != 1 || got[0] != "new" {
		t.Fatalf("trigger after restart = %+v", got)
	}
}

// TestPluginOffRemovesRuntimeCustomCommands 覆盖 #280：
// /cmd add 注册的 matcher 必须挂在插件分组下，停用后不再回复。
func TestPluginOffRemovesRuntimeCustomCommands(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}
	if got := run(t, eng, em, eventFor("/cmd add tmp hello", event.GroupRoleMember)); len(got) != 1 || !strings.Contains(got[0], "已保存") {
		t.Fatalf("add reply = %+v", got)
	}
	if got := run(t, eng, em, eventFor("/tmp", event.GroupRoleMember)); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("tmp reply = %+v", got)
	}

	if err := h.DisablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got := run(t, eng, em, eventFor("/tmp", event.GroupRoleMember)); len(got) != 0 {
		t.Fatalf("disabled plugin still replied: %+v", got)
	}

	if err := h.EnablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if got := run(t, eng, em, eventFor("/tmp", event.GroupRoleMember)); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("enabled reply = %+v", got)
	}
}

// TestReloadCustomCommandsDoesNotDuplicate 覆盖 #280：reload 后不能注册两份
// 同名 matcher；事件级去重也应保证只回复一次。
func TestReloadCustomCommandsDoesNotDuplicate(t *testing.T) {
	st, _ := mustStore(t)
	eng, h := newEngineHost(t, st, nil)
	em := &emitter{}
	if got := run(t, eng, em, eventFor("/cmd add tmp hello", event.GroupRoleMember)); len(got) != 1 {
		t.Fatalf("add reply = %+v", got)
	}
	if err := h.ReloadPlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := run(t, eng, em, eventFor("/tmp", event.GroupRoleMember)); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("reload duplicated reply: %+v", got)
	}
}

func eventForAccount(account, text string) event.Event {
	ev := eventFor(text, event.GroupRoleMember)
	ev.Account = account
	return ev
}

func newSharedCustomCommandsHost(t *testing.T, eng *engine.Engine, account, reply string) *plugin.Host {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register customcommands: %v", err)
	}
	acc := identity.AccountRef{Tenant: "t", Platform: "p", Account: account}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &acc, Registry: reg, Engine: eng,
		State:  state.NewMemory(),
		Config: map[string]map[string]any{"customcommands": {"commands": map[string]any{"greet": reply}}},
	})
	if err != nil {
		t.Fatalf("NewHost %s: %v", account, err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return h
}

// TestSharedEngineCustomCommandsHostIsolation531 覆盖 #531：两个账号 Host
// 共享一个 Engine 并加载同名 customcommands 时，显式分组不能逃逸 Host
// 命名空间；事件只由所属账号规则回复，Disable/Reload/Stop 互不影响。
func TestSharedEngineCustomCommandsHostIsolation531(t *testing.T) {
	eng := engine.New()
	hA := newSharedCustomCommandsHost(t, eng, "a", "hi A")
	hB := newSharedCustomCommandsHost(t, eng, "b", "hi B")
	if err := hA.Start(context.Background()); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	if err := hB.Start(context.Background()); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	em := &emitter{}
	reply := func(account string) string {
		return strings.Join(run(t, eng, em, eventForAccount(account, "/greet")), "|")
	}

	// 公开 MatcherGroup 标签仍为插件名（可观测性/向后兼容）。
	var groups []string
	ctx := engine.WithMatchObserver(engine.WithEmitter(context.Background(), em), func(info engine.MatchInfo) {
		groups = append(groups, info.Group)
	})
	em.reset()
	if err := eng.Process(ctx, eventForAccount("b", "/greet")); err != nil {
		t.Fatalf("Process B with observer: %v", err)
	}
	if len(groups) == 0 {
		t.Fatal("no matcher matched /greet")
	}
	for _, group := range groups {
		if group != pluginName {
			t.Fatalf("MatcherGroup = %q, want %q", group, pluginName)
		}
	}
	if got := strings.Join(em.texts, "|"); got != "hi B" {
		t.Fatalf("account B reply = %q, want hi B", got)
	}
	if got := reply("a"); got != "hi A" {
		t.Fatalf("account A reply = %q, want hi A", got)
	}

	// 边界：只修改账号 B 的规则，不应影响 A。
	if err := pluginOf(t, hB).Set(context.Background(), "greet", "hi B2"); err != nil {
		t.Fatalf("update B greet: %v", err)
	}
	if got := reply("b"); got != "hi B2" {
		t.Fatalf("account B updated reply = %q, want hi B2", got)
	}
	if got := reply("a"); got != "hi A" {
		t.Fatalf("account A reply after B update = %q, want hi A", got)
	}

	// 停用 A：只移除 A 的 matcher；重复停用幂等，B 不受影响。
	if err := hA.DisablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("DisablePlugin A: %v", err)
	}
	if err := hA.DisablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("DisablePlugin A second: %v", err)
	}
	if got := reply("a"); got != "" {
		t.Fatalf("disabled A replied: %q", got)
	}
	if got := reply("b"); got != "hi B2" {
		t.Fatalf("disable A affected B: reply = %q, want hi B2", got)
	}

	// 恢复 A：A 的规则恢复且不重复回复，B 保持不变。
	if err := hA.EnablePlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("EnablePlugin A: %v", err)
	}
	if got := reply("a"); got != "hi A" {
		t.Fatalf("re-enabled A reply = %q, want hi A", got)
	}
	if got := reply("b"); got != "hi B2" {
		t.Fatalf("enable A affected B: reply = %q, want hi B2", got)
	}

	// 重载 A：只重建 A 的 matcher，不重复、不影响 B。
	if err := hA.ReloadPlugin(context.Background(), "customcommands"); err != nil {
		t.Fatalf("ReloadPlugin A: %v", err)
	}
	if got := reply("a"); got != "hi A" {
		t.Fatalf("reloaded A reply = %q, want hi A", got)
	}
	if got := reply("b"); got != "hi B2" {
		t.Fatalf("reload A affected B: reply = %q, want hi B2", got)
	}

	// 停止 A（teardown）：只清 A；B 继续工作。
	if err := hA.Stop(context.Background()); err != nil {
		t.Fatalf("Stop A: %v", err)
	}
	if got := reply("a"); got != "" {
		t.Fatalf("stopped A replied: %q", got)
	}
	if got := reply("b"); got != "hi B2" {
		t.Fatalf("stop A affected B: reply = %q, want hi B2", got)
	}
	if err := hB.Stop(context.Background()); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
	if got := reply("b"); got != "" {
		t.Fatalf("stopped B replied: %q", got)
	}
}

// TestSharedEngineCustomCommandsConcurrentReloadAndDisableIsolation531 覆盖
// #531 并发矩阵：共享 Engine 上两个账号 Host 并发 Setup、Reload、Disable/
// Enable，不得串组、误删或产生重复回复（配合 -race 运行）。
func TestSharedEngineCustomCommandsConcurrentReloadAndDisableIsolation531(t *testing.T) {
	ctx := context.Background()
	eng := engine.New()
	hA := newSharedCustomCommandsHost(t, eng, "a", "hi A")
	hB := newSharedCustomCommandsHost(t, eng, "b", "hi B")

	startBarrier := make(chan struct{})
	startErrs := make(chan error, 2)
	var startWG sync.WaitGroup
	for _, host := range []*plugin.Host{hA, hB} {
		startWG.Go(func() {
			<-startBarrier
			startErrs <- host.Start(ctx)
		})
	}
	close(startBarrier)
	startWG.Wait()
	close(startErrs)
	for err := range startErrs {
		if err != nil {
			t.Fatalf("concurrent Start: %v", err)
		}
	}

	barrier := make(chan struct{})
	const rounds = 20
	errs := make(chan error, rounds*3)
	var wg sync.WaitGroup
	wg.Go(func() {
		<-barrier
		for range rounds {
			if err := hA.ReloadPlugin(ctx, "customcommands"); err != nil {
				errs <- err
			}
		}
	})
	wg.Go(func() {
		<-barrier
		for range rounds {
			if err := hB.DisablePlugin(ctx, "customcommands"); err != nil {
				errs <- err
			}
			if err := hB.EnablePlugin(ctx, "customcommands"); err != nil {
				errs <- err
			}
		}
	})
	close(barrier)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lifecycle: %v", err)
	}
	if hB.Disabled("customcommands") {
		if err := hB.EnablePlugin(ctx, "customcommands"); err != nil {
			t.Fatalf("final EnablePlugin B: %v", err)
		}
	}
	em := &emitter{}
	if got := strings.Join(run(t, eng, em, eventForAccount("a", "/greet")), "|"); got != "hi A" {
		t.Fatalf("account A after concurrent lifecycle = %q, want hi A", got)
	}
	if got := strings.Join(run(t, eng, em, eventForAccount("b", "/greet")), "|"); got != "hi B" {
		t.Fatalf("account B after concurrent lifecycle = %q, want hi B", got)
	}
}

// TestConcurrentCustomCommandSetIsRaceFree 覆盖 #280：并发 /cmd add 不能
// 读写 registered 竞态，也不能丢命令（配合 -race 运行）。
func TestConcurrentCustomCommandSetIsRaceFree(t *testing.T) {
	st, _ := mustStore(t)
	_, h := newEngineHost(t, st, nil)
	p := pluginOf(t, h)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := p.Set(context.Background(), fmt.Sprintf("c%d", i), "ok"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Set: %v", err)
	}
	for i := range n {
		if _, ok := p.Find(fmt.Sprintf("c%d", i)); !ok {
			t.Fatalf("command c%d lost", i)
		}
	}
}

func TestMapLegacy(t *testing.T) {
	created := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name    string
		legacy  LegacyCommand
		wantErr string
	}{
		{
			name:   "valid",
			legacy: LegacyCommand{Name: "greet", Response: "你好 {user}", AuthorID: "42", Created: created},
		},
		{
			name:    "leading slash is trimmed",
			legacy:  LegacyCommand{Name: "/greet", Response: "hi"},
			wantErr: "",
		},
		{
			name:    "invalid name",
			legacy:  LegacyCommand{Name: "hello!", Response: "hi"},
			wantErr: "不可映射",
		},
		{
			name:    "reserved name",
			legacy:  LegacyCommand{Name: "help", Response: "hi"},
			wantErr: "不可映射",
		},
		{
			name:    "empty response",
			legacy:  LegacyCommand{Name: "greet", Response: "  "},
			wantErr: "不可映射",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule, err := MapLegacy(tc.legacy)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("MapLegacy: %v", err)
			}
			if rule.ID != legacyID(rule.Name) {
				t.Fatalf("id = %q, want legacy id", rule.ID)
			}
			if rule.CreatedBy != tc.legacy.AuthorID || !rule.CreatedAt.Equal(tc.legacy.Created) {
				t.Fatalf("metadata = %+v", rule)
			}
			if rule.CooldownSeconds != 0 || len(rule.Aliases) != 0 {
				t.Fatalf("v1 has no cooldown/aliases: %+v", rule)
			}
		})
	}
}

func TestLegacyStoreKeyIsMigrated(t *testing.T) {
	st, _ := mustStore(t)
	raw, err := jsonx.Marshal("old reply")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := st.Put(context.Background(), namespace, "cmd:old", raw); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// 旧版运行期数据优先于同名配置声明。
	eng, h := newEngineHost(t, st, map[string]any{"commands": map[string]any{"old": "config reply"}})
	p := pluginOf(t, h)
	rule, ok := p.Find("old")
	if !ok || rule.Response != "old reply" {
		t.Fatalf("legacy rule = %+v %v", rule, ok)
	}
	if rule.ID != legacyID("old") {
		t.Fatalf("legacy id = %q", rule.ID)
	}
	if got := run(t, eng, &emitter{}, eventFor("/old", event.GroupRoleMember)); len(got) != 1 || got[0] != "old reply" {
		t.Fatalf("trigger = %+v", got)
	}
	if _, err := st.Get(context.Background(), namespace, "cmd:old"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("legacy key still present: %v", err)
	}
	if _, err := st.Get(context.Background(), namespace, "rule:"+rule.ID); err != nil {
		t.Fatalf("migrated rule missing: %v", err)
	}
}
