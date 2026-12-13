package moderation

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func identityGroupEv(account, sender, text string, role event.GroupRole, mentions ...event.User) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", NativeID: "m" + sender, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: account,
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: sender, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Caps:     event.Caps{Mentions: mentions},
	}
}

// newModerationIdentityHost 启动 permission + moderation，并按需注入身份解析器。
func newModerationIdentityHost(t *testing.T, resolver identity.Resolver, st state.Store) (*engine.Engine, *Plugin) {
	t.Helper()
	return newModerationInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, resolver, st)
}

func newModerationInstance(t *testing.T, account identity.AccountRef, resolver identity.Resolver, st state.Store) (*engine.Engine, *Plugin) {
	t.Helper()
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register moderation: %v", err)
	}
	if st == nil {
		st = state.NewMemory()
	}
	services := map[string]any{}
	if resolver != nil {
		services["identity"] = resolver
	}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
		State:    st,
		Services: services,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	inst, ok := h.Get("moderation")
	if !ok {
		t.Fatal("moderation instance missing")
	}
	return eng, inst.(*Plugin)
}

func newLinkedHub(t *testing.T) (*identity.Hub, identity.User) {
	t.Helper()
	hub := identity.NewHub(state.NewMemory())
	graph := hub.Graph("t")
	user, err := graph.Link(context.Background(), "t", "", identity.Link{Platform: "p", Account: "a", UID: "u1"})
	if err != nil {
		t.Fatalf("Link u1: %v", err)
	}
	if _, err := graph.Link(context.Background(), "t", user.ID, identity.Link{Platform: "p", Account: "b", UID: "u2"}); err != nil {
		t.Fatalf("Link u2: %v", err)
	}
	return hub, user
}

func TestModerationLinkedAccountsShareWarnings(t *testing.T) {
	hub, user := newLinkedHub(t)
	eng, _ := newModerationIdentityHost(t, hub, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	warn := identityGroupEv("a", "admin", "/warn @u1 刷屏", event.GroupRoleAdmin, event.User{ID: "u1"})
	if err := eng.Process(ctx, warn); err != nil {
		t.Fatalf("warn: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "已警告")

	// 同一主体的另一个账号在同一个会话里看到警告；警告仍按 chat 隔离。
	em.effects = nil
	other := identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)
	if err := eng.Process(ctx, other); err != nil {
		t.Fatalf("warnings(u2): %v", err)
	}
	requireContains(t, replyText(t, em.effects), "刷屏")

	em.effects = nil
	first := identityGroupEv("a", "u1", "/warnings", event.GroupRoleMember)
	if err := eng.Process(ctx, first); err != nil {
		t.Fatalf("warnings(u1): %v", err)
	}
	requireContains(t, replyText(t, em.effects), "刷屏")

	// 主体的警告以 usr_ ID 存储，而不是某个平台 UID。
	graph := hub.Graph("t")
	if _, ok, err := graph.Get(context.Background(), "t", user.ID); err != nil || !ok {
		t.Fatalf("Get linked user = (%v, %v)", ok, err)
	}
}

func TestModerationWithoutResolverDoesNotShare(t *testing.T) {
	_, _ = newLinkedHub(t)
	eng, _ := newModerationIdentityHost(t, nil, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	if err := eng.Process(ctx, identityGroupEv("a", "admin", "/warn @u1 刷屏", event.GroupRoleAdmin, event.User{ID: "u1"})); err != nil {
		t.Fatalf("warn: %v", err)
	}
	em.effects = nil
	if err := eng.Process(ctx, identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings: %v", err)
	}
	text := replyText(t, em.effects)
	if strings.Contains(text, "刷屏") {
		t.Fatalf("without resolver u2 must not see u1 warnings: %q", text)
	}
	if !strings.Contains(text, "暂无警告") {
		t.Fatalf("unexpected reply: %q", text)
	}
}

func TestModerationUnlinkKeepsPlatformLocalWarnings(t *testing.T) {
	ctx := context.Background()
	st := state.NewMemory()
	hub, user := newLinkedHub(t)
	eng, p := newModerationIdentityHost(t, hub, st)
	// 启用 identity 之前的平台本地警告（原始 UID 键）。
	if _, err := p.addWarning(ctx, "g", "u1", "admin", "历史警告"); err != nil {
		t.Fatalf("addWarning: %v", err)
	}

	em := &emitter{}
	ectx := engine.WithEmitter(ctx, em)
	if err := eng.Process(ectx, identityGroupEv("a", "admin", "/warn @u1 新警告", event.GroupRoleAdmin, event.User{ID: "u1"})); err != nil {
		t.Fatalf("warn: %v", err)
	}
	em.effects = nil
	if err := eng.Process(ectx, identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings(u2): %v", err)
	}
	requireContains(t, replyText(t, em.effects), "新警告")

	// 解除关联：跨账号的新警告不再共享，但原始 UID 的历史警告仍在。
	if err := hub.Graph("t").Erase(ctx, "t", user.ID); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	em.effects = nil
	if err := eng.Process(ectx, identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings(u2) after erase: %v", err)
	}
	if strings.Contains(replyText(t, em.effects), "新警告") {
		t.Fatalf("cross-account warning must disappear after erase: %q", replyText(t, em.effects))
	}
	em.effects = nil
	if err := eng.Process(ectx, identityGroupEv("a", "u1", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings(u1) after erase: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "历史警告")
	if raw, err := st.Get(ctx, warnNamespace, warnKey("g", "u1")); err != nil || len(raw) == 0 {
		t.Fatalf("platform-local warning was deleted: %q, %v", raw, err)
	}
}

// TestModerationSharedSubjectWarningsAcrossAccounts 验证两个账号插件实例通过
// 租户共享存储看到同一主体的警告，同时保持 chat 作用域。
func TestModerationSharedSubjectWarningsAcrossAccounts(t *testing.T) {
	hub, _ := newLinkedHub(t)
	engA, _ := newModerationInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, hub, state.NewMemory())
	engB, _ := newModerationInstance(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, hub, state.NewMemory())

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := engA.Process(ctx, identityGroupEv("a", "admin", "/warn @u1 跨账号警告", event.GroupRoleAdmin, event.User{ID: "u1"})); err != nil {
		t.Fatalf("warn on account a: %v", err)
	}
	em.effects = nil
	if err := engB.Process(ctx, identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings on account b: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "跨账号警告")

	// 不同会话仍然看不到该警告。
	em.effects = nil
	otherChat := identityGroupEv("b", "u2", "/warnings", event.GroupRoleMember)
	otherChat.Chat.ID = "g2"
	if err := engB.Process(ctx, otherChat); err != nil {
		t.Fatalf("warnings in other chat: %v", err)
	}
	if strings.Contains(replyText(t, em.effects), "跨账号警告") {
		t.Fatalf("warnings leaked across chats: %q", replyText(t, em.effects))
	}
}
