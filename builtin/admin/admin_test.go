package admin

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/logbuf"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ texts []string }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	for _, seg := range eff.Message.Segments {
		e.texts = append(e.texts, seg.Text)
	}
	return nil
}

// TestAdminCannotDisablePermissionPlugin 覆盖 #359：admin 路径拒绝禁用
// permission，Host 路径禁用后清除 engine Authorizer（fail closed）。
func TestAdminCannotDisablePermissionPlugin(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register admin: %v", err)
	}
	eng := engine.New()
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(),
		Config: map[string]map[string]any{
			"permission": {"owners": []any{"boss"}, "admins": []any{"u"}},
		},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = h.Stop(ctx) }()

	bossEvent := event.Event{Sender: event.User{ID: "boss"}}
	if !eng.Authorize(ctx, bossEvent, "admin") {
		t.Fatal("permission authorizer should allow owner before disable")
	}

	em := &emitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/admin disable permission"}},
	}
	if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) == 0 || !strings.Contains(em.texts[0], "不能对 permission 插件执行该操作") {
		t.Fatalf("admin disable permission reply = %+v", em.texts)
	}
	// 拒绝路径保持 permission 插件可用、授权与 /plugin 状态一致。
	if !h.Loaded("permission") {
		t.Fatal("refused disable unloaded permission")
	}
	if !eng.Authorize(ctx, bossEvent, "admin") {
		t.Fatal("refused disable broke permission authorization")
	}

	// Host 直接禁用路径：实例被移除，且 engine 不再保留 stale Authorizer。
	if err := h.DisablePlugin(ctx, "permission"); err != nil {
		t.Fatalf("DisablePlugin(permission): %v", err)
	}
	if h.Loaded("permission") {
		t.Fatal("permission should be unloaded after host disable")
	}
	if eng.Authorize(ctx, bossEvent, "admin") || eng.Authorize(ctx, bossEvent, "owner") {
		t.Fatal("stale permission authorizer still authorizes after host disable")
	}
}

func TestAdminStatus(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(permission.New); err != nil {
		t.Fatalf("Register permission: %v", err)
	}
	if err := reg.Register(New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	eng := engine.New()
	logs := logbuf.New(10)
	_, _ = logs.Write([]byte("x\n"))
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng,
		State: state.NewMemory(), Logs: logs,
		// #217：/admin 是账号级命令，群角色不再自动获得 admin。
		Config: map[string]map[string]any{"permission": {"admins": []any{"u"}}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop(context.Background())
	em := &emitter{}
	ev := event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/admin status"}},
	}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.texts) == 0 || !strings.Contains(em.texts[0], "t/p/a") || !strings.Contains(em.texts[0], "插件：") {
		t.Fatalf("texts = %+v", em.texts)
	}
}
