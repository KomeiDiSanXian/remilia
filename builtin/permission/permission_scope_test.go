package permission

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func newPermissionHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	reg := plugin.NewRegistry()
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	hostCfg := plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
	}
	if cfg != nil {
		hostCfg.Config = map[string]map[string]any{"permission": cfg}
	}
	h, err := plugin.NewHost(hostCfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if err := eng.Validate(); err != nil {
		t.Fatalf("engine definitions: %v", err)
	}
	return eng, h
}

func makePrivateEvent(user, text string) event.Event {
	return event.Event{
		ID: "ev-2", DedupKey: "dd-2", Kind: event.KindPrivateMessage, Seq: 2,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: "dm", IsDM: true},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func replyTexts(em *captureEmitter) []string {
	out := make([]string, 0, len(em.effects))
	for _, eff := range em.effects {
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				out = append(out, seg.Text)
			}
		}
	}
	return out
}

func processText(t *testing.T, eng *engine.Engine, ev event.Event) string {
	t.Helper()
	em := &captureEmitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	texts := replyTexts(em)
	if len(texts) != 1 {
		t.Fatalf("effects = %+v texts = %v", em.effects, texts)
	}
	return texts[0]
}

// TestEffectiveReportsChatAdminForGroupRoles 覆盖 #217：
// 群主/群管理员只能看到 chat-admin，账号级 admin/owner 只来自配置与授权。
func TestEffectiveReportsChatAdminForGroupRoles(t *testing.T) {
	p := &Plugin{
		owners:  map[string]bool{"boss": true},
		admins:  map[string]bool{"mod": true},
		trusted: map[string]bool{"friend": true},
		grants:  map[string]map[string]bool{"granted": {permChatAdmin: true}},
	}
	cases := []struct {
		name string
		ev   event.Event
		want string
	}{
		{"group admin", makeEvent("gadmin", event.GroupRoleAdmin, ""), "chat-admin"},
		{"group owner", makeEvent("gowner", event.GroupRoleOwner, ""), "chat-admin"},
		{"member", makeEvent("member", event.GroupRoleMember, ""), ""},
		{"configured admin", makeEvent("mod", event.GroupRoleMember, ""), "admin"},
		{"configured admin and group admin", makeEvent("mod", event.GroupRoleAdmin, ""), "admin, chat-admin"},
		{"explicit chat-admin grant", makeEvent("granted", event.GroupRoleMember, ""), "chat-admin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(p.effective(tc.ev), ", "); got != tc.want {
				t.Fatalf("effective = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWhoamiRepliesForAdminAndStranger 覆盖 #206：
// 管理员与普通用户都必须收到 whoami 回复，不能出现管理员无回复、
// 未授权用户反而由开放 matcher 回复的倒置行为。
func TestWhoamiRepliesForAdminAndStranger(t *testing.T) {
	eng, _ := newPermissionHost(t, map[string]any{"admins": []any{"mod"}})
	cases := []struct {
		name string
		user string
		role event.GroupRole
		want string
	}{
		{"configured admin", "mod", event.GroupRoleMember, "你的权限：admin"},
		{"group admin", "gadmin", event.GroupRoleAdmin, "你的权限：chat-admin"},
		{"group owner", "gowner", event.GroupRoleOwner, "你的权限：chat-admin"},
		{"member", "member", event.GroupRoleMember, "你的权限："},
		{"stranger", "stranger", event.GroupRoleUnknown, "你的权限："},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := processText(t, eng, makeEvent(tc.user, tc.role, "/perm whoami"))
			if got != tc.want {
				t.Fatalf("whoami = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWhoamiPrivateReplies 覆盖 #206 的私聊路径：whoami 对所有人开放。
func TestWhoamiPrivateReplies(t *testing.T) {
	eng, _ := newPermissionHost(t, map[string]any{"admins": []any{"mod"}})
	for _, tc := range []struct {
		name, user, want string
	}{
		{"admin", "mod", "你的权限：admin"},
		{"stranger", "stranger", "你的权限："},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := processText(t, eng, makePrivateEvent(tc.user, "/perm whoami"))
			if got != tc.want {
				t.Fatalf("whoami = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPermListWithoutUser 覆盖 #225：/perm list 缺省列出全部授权，
// 带 user 时只列出该用户。
func TestPermListWithoutUser(t *testing.T) {
	eng, h := newPermissionHost(t, map[string]any{"admins": []any{"mod"}})
	inst, _ := h.Get("permission")
	p := inst.(*Plugin)
	ctx := context.Background()
	if err := p.Grant(ctx, "u1", "admin"); err != nil {
		t.Fatalf("Grant u1: %v", err)
	}
	if err := p.Grant(ctx, "u2", "chat-admin"); err != nil {
		t.Fatalf("Grant u2: %v", err)
	}

	all := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm list"))
	if !strings.Contains(all, "u1: admin") || !strings.Contains(all, "u2: chat-admin") {
		t.Fatalf("list all = %q", all)
	}
	one := processText(t, eng, makeEvent("mod", event.GroupRoleMember, "/perm list u1"))
	if one != "u1: admin" {
		t.Fatalf("list u1 = %q", one)
	}
}

// TestGroupAdminCannotListGrants 证明 #217：群管理员不能执行账号级 /perm。
func TestGroupAdminCannotListGrants(t *testing.T) {
	eng, _ := newPermissionHost(t, nil)
	got := processText(t, eng, makeEvent("gadmin", event.GroupRoleAdmin, "/perm list"))
	if !strings.Contains(got, "权限不足") {
		t.Fatalf("group admin reply = %q", got)
	}
}
