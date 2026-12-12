package welcome

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

const (
	testAdmin      = "root"
	testGroupAdmin = "gadmin"
	testMember     = "member"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func memberEvent(kind event.Kind, chat event.Chat, user event.User) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: kind, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: chat, Sender: user,
	}
}

func joinEvent(user string) event.Event {
	return memberEvent(event.KindMemberJoin, event.Chat{ID: "g", Name: "测试群", IsGroup: true}, event.User{ID: user})
}

func leaveEvent(user string) event.Event {
	return memberEvent(event.KindMemberLeave, event.Chat{ID: "g", Name: "测试群", IsGroup: true}, event.User{ID: user})
}

func commandEvent(chatID, text string, role event.GroupRole, userID string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: chatID, Name: "测试群", IsGroup: true},
		Sender:   event.User{ID: userID, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func startHost(t *testing.T, dir string, welcomeCfg, permCfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	if dir == "" {
		dir = filepath.Join(t.TempDir(), "s")
	}
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	cfg := map[string]map[string]any{"welcome": welcomeCfg}
	if permCfg != nil {
		cfg["permission"] = permCfg
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		Config: cfg,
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

func newHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	return startHost(t, "", cfg, nil)
}

func adminHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	return startHost(t, "", cfg, map[string]any{"admins": []any{testAdmin}})
}

func process(t *testing.T, eng *engine.Engine, em *emitter, ev event.Event) {
	t.Helper()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process %q: %v", event.Content(ev), err)
	}
}

// onlyEffect 断言只有一条出站消息，并返回它。
func onlyEffect(t *testing.T, em *emitter) effect.Effect {
	t.Helper()
	if len(em.effects) != 1 {
		t.Fatalf("effects = %d (%+v)", len(em.effects), em.effects)
	}
	return em.effects[0]
}

// effectText 断言消息是单个纯文本段，并返回文本。
func effectText(t *testing.T, eff effect.Effect) string {
	t.Helper()
	segments := eff.Message.Segments
	if len(segments) != 1 || segments[0].Type != event.SegmentText {
		t.Fatalf("segments = %+v (want one text segment)", segments)
	}
	return segments[0].Text
}

func lastText(t *testing.T, em *emitter) string {
	t.Helper()
	if len(em.effects) == 0 {
		t.Fatal("no effects")
	}
	eff := em.effects[len(em.effects)-1]
	var b strings.Builder
	for _, segment := range eff.Message.Segments {
		if segment.Type == event.SegmentText {
			b.WriteString(segment.Text)
		}
	}
	return b.String()
}

func TestWelcomeOnJoin(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"message": "欢迎 {user} 来到 {chat}!"})
	em := &emitter{}
	process(t, eng, em, joinEvent("42"))
	eff := onlyEffect(t, em)
	if got := effectText(t, eff); got != "欢迎 42 来到 测试群!" {
		t.Fatalf("text = %q", got)
	}
	// v1 语义：{user} 是显示名文本，不是 @ 提及段。
	if segs := eff.Message.Segments; len(segs) != 1 || segs[0].Type == event.SegmentMention {
		t.Fatalf("segments = %+v (want plain text, no mention)", segs)
	}
}

func TestTemplateUsesDisplayNameAndGroupFallback(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"message": "{user}@{group}:{chat} <@123>"})
	em := &emitter{}

	// 显示名优先；{group}/{chat} 在会话名为空时回退会话 ID；
	// <@id> 这类显式标记保持文本。
	process(t, eng, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "g", IsGroup: true},
		event.User{ID: "42", DisplayName: "小明"}))
	if got := effectText(t, onlyEffect(t, em)); got != "小明@g:g <@123>" {
		t.Fatalf("text = %q", got)
	}
	em.effects = nil

	// 显示名为空回退用户 ID；会话名存在时使用会话名。
	process(t, eng, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "h", Name: "二群", IsGroup: true},
		event.User{ID: "43"}))
	if got := effectText(t, onlyEffect(t, em)); got != "43@二群:二群 <@123>" {
		t.Fatalf("text = %q", got)
	}
}

func TestRenderUserFallback(t *testing.T) {
	// 显示名与用户 ID 都为空时回退“新成员”。
	segments := render("{user}", event.Event{})
	if len(segments) != 1 || segments[0].Type != event.SegmentText || segments[0].Text != "新成员" {
		t.Fatalf("segments = %+v", segments)
	}
}

func TestFarewellOnLeave(t *testing.T) {
	eng, _ := newHost(t, map[string]any{
		"farewell_enabled": true,
		"farewell_message": "{user} 离开了 {group}",
	})
	em := &emitter{}
	process(t, eng, em, leaveEvent("42"))
	if got := effectText(t, onlyEffect(t, em)); got != "42 离开了 测试群" {
		t.Fatalf("text = %q", got)
	}
}

func TestFarewellDisabledByDefault(t *testing.T) {
	eng, _ := newHost(t, nil)
	em := &emitter{}
	process(t, eng, em, leaveEvent("42"))
	if len(em.effects) != 0 {
		t.Fatalf("effects = %+v (farewell must be opt-in)", em.effects)
	}
}

func TestPerChatOverridesGlobalFallback(t *testing.T) {
	eng, _ := newHost(t, map[string]any{
		"message":          "全局欢迎 {user}",
		"enabled":          true,
		"farewell_message": "全局告别 {user}",
		"farewell_enabled": true,
	})
	em := &emitter{}

	// 未覆盖的会话使用全局默认。
	process(t, eng, em, joinEvent("1"))
	if got := effectText(t, onlyEffect(t, em)); got != "全局欢迎 1" {
		t.Fatalf("global welcome = %q", got)
	}
	em.effects = nil

	// 会话级模板覆盖全局模板，并对该会话生效。
	process(t, eng, em, commandEvent("g", "/welcome set 本群欢迎 {user}", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng, em, joinEvent("2"))
	if got := effectText(t, onlyEffect(t, em)); got != "本群欢迎 2" {
		t.Fatalf("chat welcome = %q", got)
	}
	em.effects = nil

	// 另一个会话仍回退全局模板。
	process(t, eng, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "h", Name: "二群", IsGroup: true}, event.User{ID: "3"}))
	if got := effectText(t, onlyEffect(t, em)); got != "全局欢迎 3" {
		t.Fatalf("fallback welcome = %q", got)
	}
	em.effects = nil

	// 会话级 off 只影响本群。
	process(t, eng, em, commandEvent("g", "/welcome off", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng, em, joinEvent("4"))
	if len(em.effects) != 0 {
		t.Fatalf("welcome after chat off = %+v", em.effects)
	}
	process(t, eng, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "h", Name: "二群", IsGroup: true}, event.User{ID: "5"}))
	if got := effectText(t, onlyEffect(t, em)); got != "全局欢迎 5" {
		t.Fatalf("global welcome after chat off = %q", got)
	}
	em.effects = nil

	// 告别同样按会话覆盖：g 关闭，h 回退全局。
	process(t, eng, em, commandEvent("g", "/farewell off", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng, em, leaveEvent("6"))
	if len(em.effects) != 0 {
		t.Fatalf("farewell after chat off = %+v", em.effects)
	}
	process(t, eng, em, memberEvent(event.KindMemberLeave,
		event.Chat{ID: "h", Name: "二群", IsGroup: true}, event.User{ID: "7"}))
	if got := effectText(t, onlyEffect(t, em)); got != "全局告别 7" {
		t.Fatalf("global farewell = %q", got)
	}
	em.effects = nil

	// 会话级 on 未设置模板时回退全局模板。
	process(t, eng, em, commandEvent("g", "/farewell on", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng, em, leaveEvent("8"))
	if got := effectText(t, onlyEffect(t, em)); got != "全局告别 8" {
		t.Fatalf("farewell template fallback = %q", got)
	}
}

func TestSettingsPersistAcrossHostRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	permCfg := map[string]any{"admins": []any{testAdmin}}
	em := &emitter{}

	eng1, h1 := startHost(t, dir, nil, permCfg)
	// 全局模板 + 本群关闭 + 本群告别模板，全部写入 filestore。
	process(t, eng1, em, commandEvent("g", "/welcome global set 全局欢迎 {user}", event.GroupRoleMember, testAdmin))
	em.effects = nil
	process(t, eng1, em, commandEvent("g", "/welcome off", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng1, em, commandEvent("g", "/farewell set 再见 {user}", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	if err := h1.Stop(context.Background()); err != nil {
		t.Fatalf("Stop host1: %v", err)
	}

	eng2, _ := startHost(t, dir, nil, permCfg)
	// 本群 off 持久化，重启后仍然不发欢迎。
	process(t, eng2, em, joinEvent("1"))
	if len(em.effects) != 0 {
		t.Fatalf("welcome after restart = %+v", em.effects)
	}
	// 未覆盖的会话使用持久化的全局模板。
	process(t, eng2, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "h", Name: "二群", IsGroup: true}, event.User{ID: "2"}))
	if got := effectText(t, onlyEffect(t, em)); got != "全局欢迎 2" {
		t.Fatalf("persisted global welcome = %q", got)
	}
	em.effects = nil
	// 本群告别模板持久化，重启后仍然发送。
	process(t, eng2, em, leaveEvent("3"))
	if got := effectText(t, onlyEffect(t, em)); got != "再见 3" {
		t.Fatalf("persisted farewell = %q", got)
	}
	em.effects = nil
	// status 能反映持久化后的来源。
	process(t, eng2, em, commandEvent("g", "/welcome status", event.GroupRoleAdmin, testGroupAdmin))
	if got := lastText(t, em); !strings.Contains(got, "欢迎消息：已关闭（来源：本群）") {
		t.Fatalf("status after restart = %q", got)
	}
}

func TestWelcomeToggleAndTemplatePersist(t *testing.T) {
	eng, h := newHost(t, nil)
	em := &emitter{}

	process(t, eng, em, commandEvent("g", "/welcome off", event.GroupRoleAdmin, testGroupAdmin))
	if len(em.effects) != 1 {
		t.Fatalf("effects after off = %d", len(em.effects))
	}
	em.effects = nil
	process(t, eng, em, joinEvent("42"))
	if len(em.effects) != 0 {
		t.Fatalf("welcome after off = %+v", em.effects)
	}

	// 旧的公开接口只改全局层；已显式关闭的会话保持关闭。
	inst, _ := h.Get("welcome")
	p := inst.(*Plugin)
	if err := p.SetTemplate(context.Background(), "hi {user}"); err != nil {
		t.Fatalf("SetTemplate: %v", err)
	}
	if err := p.SetEnabled(context.Background(), true); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	process(t, eng, em, joinEvent("7"))
	if len(em.effects) != 0 {
		t.Fatalf("welcome after global on = %+v", em.effects)
	}

	// 没有会话覆盖的会话使用新的全局模板。
	process(t, eng, em, memberEvent(event.KindMemberJoin,
		event.Chat{ID: "h", Name: "二群", IsGroup: true}, event.User{ID: "8"}))
	if got := effectText(t, onlyEffect(t, em)); got != "hi 8" {
		t.Fatalf("global template = %q", got)
	}
}

func TestStatusShowsEffectiveSource(t *testing.T) {
	eng, _ := adminHost(t, map[string]any{"message": "全局欢迎 {user}"})
	em := &emitter{}

	process(t, eng, em, commandEvent("g", "/welcome status", event.GroupRoleAdmin, testGroupAdmin))
	status := lastText(t, em)
	if !strings.Contains(status, "欢迎消息：已开启（来源：配置默认）") {
		t.Fatalf("default status = %q", status)
	}
	em.effects = nil

	// 会话级 set 同时开启本群并覆盖模板。
	process(t, eng, em, commandEvent("g", "/welcome set 本群欢迎 {user}", event.GroupRoleAdmin, testGroupAdmin))
	em.effects = nil
	process(t, eng, em, commandEvent("g", "/welcome status", event.GroupRoleAdmin, testGroupAdmin))
	status = lastText(t, em)
	if !strings.Contains(status, "欢迎消息：已开启（来源：本群）") ||
		!strings.Contains(status, "模板：本群欢迎 {user}（来源：本群）") {
		t.Fatalf("chat status = %q", status)
	}
	em.effects = nil

	// 全局 set 同时开启全局开关；没有会话覆盖的会话来源是全局。
	process(t, eng, em, commandEvent("h", "/welcome global set 全局二 {user}", event.GroupRoleMember, testAdmin))
	em.effects = nil
	process(t, eng, em, commandEvent("h", "/welcome status", event.GroupRoleAdmin, testGroupAdmin))
	status = lastText(t, em)
	if !strings.Contains(status, "欢迎消息：已开启（来源：全局）") ||
		!strings.Contains(status, "模板：全局二 {user}（来源：全局）") {
		t.Fatalf("global status = %q", status)
	}
	em.effects = nil

	process(t, eng, em, commandEvent("h", "/welcome global status", event.GroupRoleMember, testAdmin))
	status = lastText(t, em)
	if !strings.Contains(status, "全局欢迎消息：已开启（来源：全局）") {
		t.Fatalf("global scope status = %q", status)
	}
}

func TestGlobalCommandsRequireAdmin(t *testing.T) {
	eng, _ := adminHost(t, nil)
	em := &emitter{}

	// 群管理员只有 chat-admin，不能改全局配置。
	process(t, eng, em, commandEvent("g", "/welcome global off", event.GroupRoleAdmin, testGroupAdmin))
	if got := lastText(t, em); !strings.Contains(got, "需要 admin 权限") {
		t.Fatalf("group admin global reply = %q", got)
	}
	em.effects = nil

	// 普通成员同样被拒绝，且不会落到会话级 matcher。
	process(t, eng, em, commandEvent("g", "/farewell global status", event.GroupRoleMember, testMember))
	if got := lastText(t, em); !strings.Contains(got, "需要 admin 权限") {
		t.Fatalf("member global reply = %q", got)
	}
	em.effects = nil

	// 账号级 admin 可以修改全局配置。
	process(t, eng, em, commandEvent("g", "/welcome global off", event.GroupRoleMember, testAdmin))
	if got := lastText(t, em); !strings.Contains(got, "已关闭全局欢迎消息") {
		t.Fatalf("admin global reply = %q", got)
	}
}

func TestPerChatCommandsRequireChatAdmin(t *testing.T) {
	eng, _ := newHost(t, nil)
	em := &emitter{}

	process(t, eng, em, commandEvent("g", "/welcome off", event.GroupRoleMember, testMember))
	if got := lastText(t, em); !strings.Contains(got, "需要 chat-admin 权限") {
		t.Fatalf("member chat reply = %q", got)
	}
	em.effects = nil

	process(t, eng, em, commandEvent("g", "/farewell set 再见", event.GroupRoleMember, testMember))
	if got := lastText(t, em); !strings.Contains(got, "需要 chat-admin 权限") {
		t.Fatalf("member farewell reply = %q", got)
	}
	em.effects = nil

	process(t, eng, em, commandEvent("g", "/welcome off", event.GroupRoleAdmin, testGroupAdmin))
	if got := lastText(t, em); !strings.Contains(got, "已关闭本群欢迎消息") {
		t.Fatalf("group admin chat reply = %q", got)
	}
}
