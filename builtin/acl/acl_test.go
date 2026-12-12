package acl

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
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
	return newHostAt(t, filepath.Join(t.TempDir(), "s"), cfg)
}

// newHostAt 与 newHost 相同，但使用指定的 state 目录，便于验证重启后的持久化。
func newHostAt(t *testing.T, dir string, cfg map[string]any) (*engine.Engine, *plugin.Host) {
	t.Helper()
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(newAuditSink); err != nil {
		t.Fatalf("Register auditlog: %v", err)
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

// aclInstance 返回已启动的 ACL 插件实例。
func aclInstance(t *testing.T, h *plugin.Host) *Plugin {
	t.Helper()
	inst, ok := h.Get("acl")
	if !ok {
		t.Fatal("acl plugin is not started")
	}
	p, ok := inst.(*Plugin)
	if !ok {
		t.Fatalf("acl instance type = %T", inst)
	}
	return p
}

// currentMode 在锁内读取当前用户模式。
func currentMode(p *Plugin) Mode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

// storedMode 返回持久化的 acl/mode 值。
func storedMode(t *testing.T, p *Plugin) string {
	t.Helper()
	raw, err := p.store.Get(context.Background(), namespace, modeKey)
	if err != nil {
		t.Fatalf("read persisted mode: %v", err)
	}
	return string(raw)
}

// TestACLModeTransitions 覆盖 #165：disabled/blacklist/whitelist 三种用户模式
// 的拦截语义与 /acl mode 切换、持久化。
func TestACLModeTransitions(t *testing.T) {
	eng, h := newHost(t, map[string]any{"deny_users": []any{"bad"}})
	p := aclInstance(t, h)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	// 默认黑名单：既有配置无需改动即可继续拦截 deny_users。
	if got := currentMode(p); got != ModeBlacklist {
		t.Fatalf("default mode = %s, want blacklist", got)
	}
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("blacklisted user got %d pong replies", got)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "good", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("normal user got %d pong replies, want 1", got)
	}

	// disabled：用户名单不生效。
	processCommand(t, eng, ctx, "g", "admin", "/acl mode disabled", event.GroupRoleAdmin)
	if got := currentMode(p); got != ModeDisabled {
		t.Fatalf("mode after disabled = %s", got)
	}
	if got := storedMode(t, p); got != "disabled" {
		t.Fatalf("persisted mode = %q, want disabled", got)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("disabled mode blocked user: %d pong replies", got)
	}

	// 恢复黑名单。
	processCommand(t, eng, ctx, "g", "admin", "/acl mode blacklist", event.GroupRoleAdmin)
	em.effects = nil
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("blacklist restore did not block: %d pong replies", got)
	}

	// 白名单：名单内用户被允许，未列出用户被拒绝。
	processCommand(t, eng, ctx, "g", "admin", "/acl mode whitelist", event.GroupRoleAdmin)
	if got := storedMode(t, p); got != "whitelist" {
		t.Fatalf("persisted mode = %q, want whitelist", got)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("whitelisted user got %d pong replies, want 1", got)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "good", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("unlisted user got %d pong replies in whitelist mode", got)
	}

	// 自身消息永不被拦截。
	self := ev("g", "bot", "/ping", event.GroupRoleMember)
	self.Sender.IsSelf = true
	em.effects = nil
	if err := eng.Process(ctx, self); err != nil {
		t.Fatalf("Process self: %v", err)
	}
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("self message got %d pong replies, want 1", got)
	}

	// #223：未列出的管理员仍可在被拦截状态下执行 /acl。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl mode disabled", event.GroupRoleAdmin)
	if got := countText(em, "ACL 模式已设置为：disabled"); got != 1 {
		t.Fatalf("blocked admin could not change mode: %+v", em.effects)
	}
	if got := currentMode(p); got != ModeDisabled {
		t.Fatalf("mode after admin rescue = %s", got)
	}

	// 无参数查看当前模式。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl mode", event.GroupRoleAdmin)
	if got := countText(em, "当前模式：disabled"); got != 1 {
		t.Fatalf("mode query reply = %+v", em.effects)
	}
}

// TestACLWhitelistBlocksUnlisted 覆盖 #165：白名单模式必须拒绝未列出用户，
// 且 deny-user 在白名单模式下表示移出允许名单。
func TestACLWhitelistBlocksUnlisted(t *testing.T) {
	eng, h := newHost(t, nil)
	p := aclInstance(t, h)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	processCommand(t, eng, ctx, "g", "admin", "/acl mode whitelist", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl allow-user vip", event.GroupRoleAdmin)

	em.effects = nil
	processCommand(t, eng, ctx, "g", "vip", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("whitelisted vip got %d pong replies, want 1", got)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "stranger", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("unlisted stranger got %d pong replies, want 0", got)
	}

	// 白名单模式下 deny-user 等于移出名单。
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-user vip", event.GroupRoleAdmin)
	p.mu.RLock()
	_, listed := p.users["vip"]
	p.mu.RUnlock()
	if listed {
		t.Fatal("deny-user in whitelist mode did not remove the entry")
	}
	if keys := storedACL(t, p); keys["user:vip"] {
		t.Fatalf("deny-user in whitelist mode left persisted entry: %v", keys)
	}
	em.effects = nil
	processCommand(t, eng, ctx, "g", "vip", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("vip got %d pong replies after removal, want 0", got)
	}

	// stats 反映当前模式与条目数量。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl stats", event.GroupRoleAdmin)
	for _, want := range []string{"ACL 模式：whitelist", "用户条目：0"} {
		if got := countText(em, want); got != 1 {
			t.Fatalf("stats missing %q: %+v", want, em.effects)
		}
	}

	// 与 v1 Rule 一致：没有发送者 ID 的事件不参与用户模式判断。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("senderless event got %d pong replies in whitelist mode, want 1", got)
	}
}

// TestACLLoadsLegacyUserValue 覆盖 #165：旧版本只写 "1" 的用户条目必须
// 仍能加载，并可在设置备注后改写为 JSON。
func TestACLLoadsLegacyUserValue(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	if err := st.Put(context.Background(), namespace, "user:legacy", []byte("1")); err != nil {
		t.Fatalf("seed legacy entry: %v", err)
	}

	eng, h := newHostAt(t, dir, nil)
	p := aclInstance(t, h)
	p.mu.RLock()
	mode := p.mode
	entry, ok := p.users["legacy"]
	p.mu.RUnlock()
	if mode != ModeBlacklist {
		t.Fatalf("mode = %s, want blacklist", mode)
	}
	if !ok || entry.Remark != "" {
		t.Fatalf("legacy entry = %+v ok=%v", entry, ok)
	}

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	processCommand(t, eng, ctx, "g", "legacy", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("legacy blacklisted user got %d pong replies", got)
	}

	processCommand(t, eng, ctx, "g", "admin", "/acl remark legacy old", event.GroupRoleAdmin)
	raw, err := p.store.Get(context.Background(), namespace, "user:legacy")
	if err != nil {
		t.Fatalf("read rewritten entry: %v", err)
	}
	if !strings.Contains(string(raw), `"remark":"old"`) {
		t.Fatalf("rewritten legacy entry = %s", raw)
	}
}

// TestACLModePersistsAcrossRestart 覆盖 #165：模式、名单与备注必须跨 Host 重启保留。
func TestACLModePersistsAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	eng1, h1 := newHostAt(t, dir, nil)
	ctx1 := engine.WithEmitter(context.Background(), &emitter{})
	processCommand(t, eng1, ctx1, "g", "admin", "/acl mode whitelist", event.GroupRoleAdmin)
	processCommand(t, eng1, ctx1, "g", "admin", "/acl allow-user vip", event.GroupRoleAdmin)
	processCommand(t, eng1, ctx1, "g", "admin", "/acl remark vip trusted", event.GroupRoleAdmin)
	p1 := aclInstance(t, h1)
	if got := storedMode(t, p1); got != "whitelist" {
		t.Fatalf("mode before restart = %q", got)
	}
	if err := h1.Stop(context.Background()); err != nil {
		t.Fatalf("stop first host: %v", err)
	}

	// 新的 Host + 新的 filestore 从磁盘重新加载。
	eng2, h2 := newHostAt(t, dir, nil)
	p2 := aclInstance(t, h2)
	if got := currentMode(p2); got != ModeWhitelist {
		t.Fatalf("mode after restart = %s, want whitelist", got)
	}
	p2.mu.RLock()
	entry, ok := p2.users["vip"]
	p2.mu.RUnlock()
	if !ok {
		t.Fatal("vip entry lost after restart")
	}
	if entry.Remark != "trusted" {
		t.Fatalf("remark after restart = %q, want trusted", entry.Remark)
	}
	if entry.AddedAt.IsZero() {
		t.Fatal("added_at lost after restart")
	}

	em := &emitter{}
	ctx2 := engine.WithEmitter(context.Background(), em)
	processCommand(t, eng2, ctx2, "g", "vip", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 1 {
		t.Fatalf("vip got %d pong replies after restart, want 1", got)
	}
	em.effects = nil
	processCommand(t, eng2, ctx2, "g", "stranger", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("stranger got %d pong replies after restart, want 0", got)
	}
}

// TestACLConfigSeedsBlacklistMode 覆盖 #165：配置中的 deny_users 在默认
// 黑名单模式下继续生效，并显式断言模式值。
func TestACLConfigSeedsBlacklistMode(t *testing.T) {
	_, h := newHost(t, map[string]any{
		"deny_users":  []any{"bad"},
		"deny_chats":  []any{"badchat"},
		"allow_chats": []any{"okchat"},
	})
	p := aclInstance(t, h)
	p.mu.RLock()
	mode := p.mode
	_, user := p.users["bad"]
	denyChat := p.denyChats["badchat"]
	allowChat := p.allowChats["okchat"]
	p.mu.RUnlock()
	if mode != ModeBlacklist {
		t.Fatalf("config seeded mode = %s, want blacklist", mode)
	}
	if !user || !denyChat || !allowChat {
		t.Fatalf("config seeding incomplete: user=%v denyChat=%v allowChat=%v", user, denyChat, allowChat)
	}
}

// TestACLWhitelistIgnoresConfigDenyUsers 覆盖 #165：白名单模式下不能把
// 配置里的 deny_users 并入同一份名单，否则拒绝名单会被反转成允许名单。
func TestACLWhitelistIgnoresConfigDenyUsers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	if err := st.Put(context.Background(), namespace, modeKey, []byte("whitelist")); err != nil {
		t.Fatalf("seed mode: %v", err)
	}

	eng, h := newHostAt(t, dir, map[string]any{"deny_users": []any{"bad"}})
	p := aclInstance(t, h)
	p.mu.RLock()
	mode := p.mode
	_, listed := p.users["bad"]
	p.mu.RUnlock()
	if mode != ModeWhitelist {
		t.Fatalf("mode = %s, want whitelist", mode)
	}
	if listed {
		t.Fatal("config deny_users must not become whitelist entries")
	}

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	processCommand(t, eng, ctx, "g", "bad", "/ping", event.GroupRoleMember)
	if got := countText(em, "pong"); got != 0 {
		t.Fatalf("config deny user was accidentally allowed in whitelist mode: %d pong replies", got)
	}
}

// TestACLClearStatsAndRemark 覆盖 #165：/acl clear、stats、remark 的
// 行为与持久化；clear 不应删除模式。
func TestACLClearStatsAndRemark(t *testing.T) {
	eng, h := newHost(t, nil)
	p := aclInstance(t, h)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	processCommand(t, eng, ctx, "g", "admin", "/acl mode blacklist", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-user bad", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl remark bad spam", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-chat chat1", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl allow-chat chat2", event.GroupRoleAdmin)

	p.mu.RLock()
	entry := p.users["bad"]
	p.mu.RUnlock()
	if entry.Remark != "spam" {
		t.Fatalf("remark = %q, want spam", entry.Remark)
	}

	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl list", event.GroupRoleAdmin)
	for _, want := range []string{"ACL 模式：blacklist", "bad（备注：spam）", "拒绝会话：chat1", "仅允许会话：chat2"} {
		if got := countText(em, want); got != 1 {
			t.Fatalf("list missing %q: %+v", want, em.effects)
		}
	}

	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl stats", event.GroupRoleAdmin)
	for _, want := range []string{"ACL 模式：blacklist", "用户条目：1（含备注 1 条）", "拒绝会话：1", "仅允许会话：1"} {
		if got := countText(em, want); got != 1 {
			t.Fatalf("stats missing %q: %+v", want, em.effects)
		}
	}

	// clear users 只清用户名单，保留会话名单与模式。
	processCommand(t, eng, ctx, "g", "admin", "/acl clear users", event.GroupRoleAdmin)
	p.mu.RLock()
	users := len(p.users)
	_, keepDenyChat := p.denyChats["chat1"]
	_, keepAllowChat := p.allowChats["chat2"]
	p.mu.RUnlock()
	if users != 0 || !keepDenyChat || !keepAllowChat {
		t.Fatalf("clear users left state: users=%d denyChat=%v allowChat=%v", users, keepDenyChat, keepAllowChat)
	}
	if keys := storedACL(t, p); keys["user:bad"] {
		t.Fatalf("clear users left persisted entry: %v", keys)
	}
	if got := storedMode(t, p); got != "blacklist" {
		t.Fatalf("clear users changed mode: %q", got)
	}

	// clear chats 清空会话黑名单与仅允许会话。
	processCommand(t, eng, ctx, "g", "admin", "/acl clear chats", event.GroupRoleAdmin)
	p.mu.RLock()
	denyChats, allowChats := len(p.denyChats), len(p.allowChats)
	p.mu.RUnlock()
	if denyChats != 0 || allowChats != 0 {
		t.Fatalf("clear chats left state: deny=%d allow=%d", denyChats, allowChats)
	}
	if keys := storedACL(t, p); len(keys) != 1 || !keys[modeKey] {
		t.Fatalf("persisted keys after clear chats = %v, want only mode", keys)
	}

	// clear all 清空两类名单，模式 key 保留。
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-user bad", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-chat chat1", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl clear all", event.GroupRoleAdmin)
	p.mu.RLock()
	users = len(p.users)
	denyChats, allowChats = len(p.denyChats), len(p.allowChats)
	p.mu.RUnlock()
	if users != 0 || denyChats != 0 || allowChats != 0 {
		t.Fatalf("clear all left state: users=%d deny=%d allow=%d", users, denyChats, allowChats)
	}
	if keys := storedACL(t, p); len(keys) != 1 || !keys[modeKey] {
		t.Fatalf("persisted keys after clear all = %v, want only mode", keys)
	}

	// 备注只能用于已有条目。
	em.effects = nil
	processCommand(t, eng, ctx, "g", "admin", "/acl remark ghost note", event.GroupRoleAdmin)
	if got := countText(em, "不在名单中"); got != 1 {
		t.Fatalf("remark on unknown user reply = %+v", em.effects)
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

// auditSink 是测试用 auditlog 实例，记录 Host 路由过来的审计记录。
type auditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *auditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *auditSink) all() []plugin.AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]plugin.AuditRecord(nil), s.records...)
}

// newAuditSink 注册一个名为 auditlog 的假实现，供 ACL 变更审计测试注入。
func newAuditSink() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
			Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
		},
		Setup: func(*plugin.Context) (any, error) { return &auditSink{}, nil },
	}
}

// TestACLChangesAreAudited 覆盖 #168 + #165：条目、模式、备注与清空操作
// 必须产生结构化审计记录，只读的 list/stats 不写审计。
func TestACLChangesAreAudited(t *testing.T) {
	eng, h := newHost(t, nil)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	inst, ok := h.Get("auditlog")
	if !ok {
		t.Fatal("auditlog instance missing")
	}
	sink := inst.(*auditSink)

	processCommand(t, eng, ctx, "g", "admin", "/acl mode whitelist", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl allow-user vip", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl remark vip trusted", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl deny-chat bad", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl clear-allow", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl clear users", event.GroupRoleAdmin)
	// 只读命令不写审计。
	processCommand(t, eng, ctx, "g", "admin", "/acl list", event.GroupRoleAdmin)
	processCommand(t, eng, ctx, "g", "admin", "/acl stats", event.GroupRoleAdmin)

	recs := sink.all()
	wantActions := []string{
		"acl.mode", "acl.allow-user", "acl.remark",
		"acl.deny-chat", "acl.clear-allow", "acl.clear",
	}
	if len(recs) != len(wantActions) {
		t.Fatalf("records = %+v", recs)
	}
	for i, want := range wantActions {
		if recs[i].Action != want {
			t.Fatalf("record %d action = %q, want %q", i, recs[i].Action, want)
		}
		if recs[i].UserID != "admin" || recs[i].ChatID != "g" {
			t.Fatalf("record %d identity = %+v", i, recs[i])
		}
	}
	if recs[0].Meta["mode"] != "whitelist" || recs[0].Meta["previous"] != "blacklist" {
		t.Fatalf("mode meta = %+v", recs[0].Meta)
	}
	if recs[1].Meta["id"] != "vip" || recs[1].Meta["op"] != "allow-user" {
		t.Fatalf("allow-user meta = %+v", recs[1].Meta)
	}
	if recs[2].Meta["id"] != "vip" || recs[2].Meta["remark"] != "trusted" {
		t.Fatalf("remark meta = %+v", recs[2].Meta)
	}
	if recs[3].Meta["id"] != "bad" || recs[3].Meta["op"] != "deny-chat" {
		t.Fatalf("deny-chat meta = %+v", recs[3].Meta)
	}
	if recs[4].Meta["op"] != "clear-allow" {
		t.Fatalf("clear-allow meta = %+v", recs[4].Meta)
	}
	if recs[5].Meta["target"] != "users" || recs[5].Meta["users"] != 1 {
		t.Fatalf("clear meta = %+v", recs[5].Meta)
	}
}
