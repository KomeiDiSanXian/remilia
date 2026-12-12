package acl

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

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func ev(chat, user, text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newHost(t *testing.T, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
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
	eng := engine.New()
	// 一个会被 ACL 阻止的普通 handler。
	var reached int
	eng.OnCommand(event.KindGroupMessage, "ping").ID("ping").Handle(func(c *engine.Context) error {
		reached++
		return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
	})
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #217：/acl 修改账号级名单，需要配置的账号级 admin。
		Config: map[string]map[string]any{"acl": cfg, "permission": {"admins": []any{"admin"}}},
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

func TestACLBlocksUserAndChat(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"deny_users": []any{"bad"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("g", "bad", "/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process bad: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("blocked user effects = %+v", em.effects)
	}
	if err := eng.Process(ctx, ev("g", "good", "/ping", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process good: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Message.Segments[0].Text != "pong" {
		t.Fatalf("good effects = %+v", em.effects)
	}
}

func TestACLManageAndAllowList(t *testing.T) {
	eng, h := newHost(t, map[string]any{"allow_chats": []any{"allowed"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("other", "u", "hi", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process other: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("non-allowed chat effects = %+v", em.effects)
	}
	if err := eng.Process(ctx, ev("allowed", "admin", "/acl deny-chat bad", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process acl: %v", err)
	}
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	if _, ok := p.denyChats["bad"]; !ok {
		t.Fatal("deny-chat not applied")
	}
	if err := eng.Process(ctx, ev("allowed", "admin", "/acl allow-chat other", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process allow-chat: %v", err)
	}
	if !p.allowChats["other"] {
		t.Fatal("allow-chat did not add to allowChats")
	}
	if err := eng.Process(ctx, ev("other", "u", "hi", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process other after allow: %v", err)
	}
	if len(em.effects) == 0 {
		t.Fatal("allowed chat was still blocked")
	}
}

// processCommand 以指定角色处理一条消息。
func processCommand(t *testing.T, eng *engine.Engine, ctx context.Context, chat, user, text string, role event.GroupRole) {
	t.Helper()
	if err := eng.Process(ctx, ev(chat, user, text, role)); err != nil {
		t.Fatalf("Process %q: %v", text, err)
	}
}

// countText 统计 emitter 中正文包含 text 的效果数量。
func countText(em *emitter, text string) int {
	n := 0
	for _, eff := range em.effects {
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText && strings.Contains(seg.Text, text) {
				n++
			}
		}
	}
	return n
}

// storedACL 返回持久化层中 acl 命名空间下的 key 集合。
func storedACL(t *testing.T, p *Plugin) map[string]bool {
	t.Helper()
	items, err := p.store.List(context.Background(), namespace, "", 0)
	if err != nil {
		t.Fatalf("state list: %v", err)
	}
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item.Key] = true
	}
	return out
}

// TestACLRemoveAllowEntryUnblocks 覆盖 #223：allow-chat 加入的条目必须可撤销，
// 且管理员能在已被拦截的会话里执行 /acl remove-chat 完成自救。
func TestACLRemoveAllowEntryUnblocks(t *testing.T) {
	eng, h := newHost(t, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	// 把 other 加入白名单后，当前会话 g 也立即不在白名单内。
	processCommand(t, eng, ctx, "g", "admin", "/acl allow-chat other", event.GroupRoleAdmin)
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	p.mu.RLock()
	allowed := p.allowChats["other"]
	p.mu.RUnlock()
	if !allowed {
		t.Fatal("allow-chat did not add other to allowChats")
	}

	// #223：被拦截会话 g 中的 /acl 仍然可达 admin，用来删除白名单条目。
	processCommand(t, eng, ctx, "g", "admin", "/acl remove-chat other", event.GroupRoleAdmin)
	p.mu.RLock()
	_, stillAllowed := p.allowChats["other"]
	_, stillDenied := p.denyChats["other"]
	p.mu.RUnlock()
	if stillAllowed || stillDenied {
		t.Fatalf("remove-chat left state: allow=%v deny=%v", stillAllowed, stillDenied)
	}
	if keys := storedACL(t, p); keys["allow:other"] || keys["chat:other"] {
		t.Fatalf("persisted keys after remove-chat = %v", keys)
	}

	// 白名单清空后，普通命令重新可达。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "u", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("pong replies after remove-chat = %d, want 1", got)
	}
}

// TestACLClearAllowDisablesAllowlist 覆盖 #223：clear-allow 清空白名单并关闭
// allowlist 模式，被拦截的会话恢复可用。
func TestACLClearAllowDisablesAllowlist(t *testing.T) {
	eng, h := newHost(t, map[string]any{"allow_chats": []any{"allowed"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	// 未列入白名单的会话被拦截：普通命令没有回应。
	processCommand(t, eng, ctx, "other", "u", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("blocked chat got %d pong replies", got)
	}

	// #223：管理员在被拦截会话里执行 clear-allow。
	processCommand(t, eng, ctx, "other", "admin", "/acl clear-allow", event.GroupRoleAdmin)
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	p.mu.RLock()
	remaining := len(p.allowChats)
	p.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("allowChats after clear-allow = %d, want 0", remaining)
	}
	if keys := storedACL(t, p); len(keys) != 0 {
		t.Fatalf("persisted acl keys after clear-allow = %v, want none", keys)
	}

	em.effects = nil
	processCommand(t, eng, ctx, "other", "u", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("pong replies after clear-allow = %d, want 1", got)
	}
}

// TestACLRemoveUserEntry 覆盖 #223 新增的 remove-user：用户拒绝项可显式撤销。
func TestACLRemoveUserEntry(t *testing.T) {
	eng, h := newHost(t, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	processCommand(t, eng, ctx, "g", "admin", "/acl deny-user bad", event.GroupRoleAdmin)
	em.effects = nil
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("denied user got %d pong replies", got)
	}

	processCommand(t, eng, ctx, "g", "admin", "/acl remove-user bad", event.GroupRoleAdmin)
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	if keys := storedACL(t, p); keys["user:bad"] {
		t.Fatalf("persisted user deny entry after remove-user: %v", keys)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("pong replies after remove-user = %d, want 1", got)
	}
}

// TestACLAdminCanUnlockBlockedChat 覆盖 #223：allowlist 拦截会话后，
// 管理员仍可通过 /acl 解锁自己的会话；非管理员仍受权限检查约束。
func TestACLAdminCanUnlockBlockedChat(t *testing.T) {
	eng, h := newHost(t, map[string]any{"allow_chats": []any{"allowed"}})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	// 非管理员在拦截会话中执行 /acl：被权限检查拒绝，且不产生噪音回复。
	processCommand(t, eng, ctx, "other", "u", "/acl allow-chat other", event.GroupRoleMember)
	if len(em.effects) != 0 {
		t.Fatalf("non-admin in blocked chat got replies: %+v", em.effects)
	}

	// 管理员在同一个被拦截会话里把自己所在的会话加入白名单。
	processCommand(t, eng, ctx, "other", "admin", "/acl allow-chat other", event.GroupRoleAdmin)
	inst, _ := h.Get("acl")
	p := inst.(*Plugin)
	p.mu.RLock()
	allowed := p.allowChats["other"]
	p.mu.RUnlock()
	if !allowed {
		t.Fatal("admin could not add own chat to allowlist")
	}

	em.effects = nil
	processCommand(t, eng, ctx, "other", "u", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("pong replies after admin unlock = %d, want 1", got)
	}
}
