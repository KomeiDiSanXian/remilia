// Package permission_test 集中验证 #259：账号级插件状态不能被 chat-admin 修改。
//
// 六个内置插件（welcome/verifycode/keywordfilter/antispam/customcommands/
// autoresponder）仍使用账号级 state；它们的 /管理命令必须要求账号级 admin，
// 群主/群管理员的 chat-admin 只能执行当前会话内的既有效果，不能改配置。
package permission_test

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/antispam"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/keywordfilter"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/verifycode"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/welcome"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type scopeEmitter struct{ effects []effect.Effect }

func (e *scopeEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func (e *scopeEmitter) texts() []string {
	out := make([]string, 0, len(e.effects))
	for _, eff := range e.effects {
		for _, seg := range eff.Message.Segments {
			out = append(out, seg.Text)
		}
	}
	return out
}

func (e *scopeEmitter) reset() { e.effects = nil }

func (e *scopeEmitter) deleted() bool {
	for _, eff := range e.effects {
		if eff.Action == effect.ActionDelete {
			return true
		}
	}
	return false
}

func newChatScopeHost(t *testing.T) (*engine.Engine, *plugin.Host) {
	t.Helper()
	reg := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{
		permission.New,
		welcome.New,
		verifycode.New,
		keywordfilter.New,
		antispam.New,
		autoresponder.New,
		customcommands.New,
	} {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(),
		Config: map[string]map[string]any{
			"welcome":  {"message": "hello {user}"},
			"antispam": {"limit": 1, "window": "1m"},
		},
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

func groupMessage(chat, user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", NativeID: "m-" + chat, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func joinEvent(chat, user string) event.Event {
	return event.Event{
		ID: "j", DedupKey: "jd", Kind: event.KindMemberJoin, Seq: 2,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user},
	}
}

func process(t *testing.T, eng *engine.Engine, em *scopeEmitter, ev event.Event) {
	t.Helper()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

func requireDenied(t *testing.T, em *scopeEmitter) {
	t.Helper()
	texts := em.texts()
	if len(texts) != 1 || !strings.Contains(texts[0], "权限不足") {
		t.Fatalf("chat-admin reply = %v, want permission denied", texts)
	}
}

// TestChatAdminCannotChangeAccountWideWelcome 覆盖 #259。
func TestChatAdminCannotChangeAccountWideWelcome(t *testing.T) {
	eng, _ := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/welcome off", event.GroupRoleAdmin))
	requireDenied(t, em)

	em.reset()
	process(t, eng, em, joinEvent("g2", "newbie"))
	if texts := strings.Join(em.texts(), ""); !strings.Contains(texts, "hello") {
		t.Fatalf("g2 welcome changed by g1 admin: %q", texts)
	}
}

// TestChatAdminCannotChangeAccountWideVerify 覆盖 #259。
func TestChatAdminCannotChangeAccountWideVerify(t *testing.T) {
	eng, _ := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/verify off", event.GroupRoleAdmin))
	requireDenied(t, em)

	em.reset()
	process(t, eng, em, joinEvent("g2", "newbie"))
	if texts := strings.Join(em.texts(), ""); !strings.Contains(texts, "验证码") {
		t.Fatalf("g2 verify challenge disabled by g1 admin: %q", texts)
	}
}

// TestChatAdminCannotChangeAccountWideFilter 覆盖 #259。
func TestChatAdminCannotChangeAccountWideFilter(t *testing.T) {
	eng, _ := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/filter add evil", event.GroupRoleAdmin))
	requireDenied(t, em)

	em.reset()
	process(t, eng, em, groupMessage("g2", "member", "evil", event.GroupRoleMember))
	if em.deleted() {
		t.Fatalf("g2 member deleted by global filter added in g1: %+v", em.effects)
	}
}

// TestChatAdminCannotInjectGlobalCustomCommand 覆盖 #259。
func TestChatAdminCannotInjectGlobalCustomCommand(t *testing.T) {
	eng, h := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/cmd add bye see-you", event.GroupRoleAdmin))
	requireDenied(t, em)

	inst, _ := h.Get("customcommands")
	if _, ok := inst.(*customcommands.Plugin).Get("bye"); ok {
		t.Fatal("g1 chat-admin injected an account-wide custom command")
	}
	em.reset()
	process(t, eng, em, groupMessage("g2", "member", "/bye", event.GroupRoleMember))
	if texts := em.texts(); len(texts) != 0 {
		t.Fatalf("g2 replied to injected command: %v", texts)
	}
}

// TestChatAdminCannotChangeAccountWideAntispam 覆盖 #259。
func TestChatAdminCannotChangeAccountWideAntispam(t *testing.T) {
	eng, _ := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/antispam off", event.GroupRoleAdmin))
	requireDenied(t, em)

	em.reset()
	for i := 0; i < 3; i++ {
		process(t, eng, em, groupMessage("g2", "spammer", "spam", event.GroupRoleMember))
	}
	if !em.deleted() {
		t.Fatalf("g2 antispam disabled by g1 admin: %+v", em.effects)
	}
}

// TestChatAdminCannotChangeAccountWideAutoresponder 覆盖 #259。
func TestChatAdminCannotChangeAccountWideAutoresponder(t *testing.T) {
	eng, _ := newChatScopeHost(t)
	em := &scopeEmitter{}
	process(t, eng, em, groupMessage("g1", "gadmin", "/auto add hello hi", event.GroupRoleAdmin))
	requireDenied(t, em)

	em.reset()
	process(t, eng, em, groupMessage("g2", "member", "hello", event.GroupRoleMember))
	if texts := em.texts(); len(texts) != 0 {
		t.Fatalf("g2 got auto-reply injected by g1 admin: %v", texts)
	}
}
