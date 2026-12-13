package antispam

import (
	"context"
	"path/filepath"
	"testing"
	"time"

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
		ID: "e", DedupKey: "d", NativeID: "m1", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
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
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #259：/antispam 开关是账号级 state，需要配置的账号级 admin。
		Config: map[string]map[string]any{"antispam": {"limit": 2, "window": "1m"}, "permission": {"admins": []any{"admin"}}},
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

func TestAntispamDeletesAndWarns(t *testing.T) {
	eng, h := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	for i := 0; i < 3; i++ {
		if err := eng.Process(ctx, ev("g", "u1", "spam", event.GroupRoleMember)); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	var deletes, replies int
	for _, eff := range em.effects {
		switch eff.Action {
		case effect.ActionDelete:
			deletes++
		case effect.ActionSend:
			replies++
		}
	}
	if deletes != 1 || replies != 1 {
		t.Fatalf("effects = %+v", em.effects)
	}

	// 关闭后不再处理。
	em.effects = nil
	if err := eng.Process(ctx, ev("g", "admin", "/antispam off", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("off: %v", err)
	}
	em.effects = nil
	for i := 0; i < 3; i++ {
		if err := eng.Process(ctx, ev("g", "u2", "spam", event.GroupRoleMember)); err != nil {
			t.Fatalf("post-off %d: %v", i, err)
		}
	}
	for _, eff := range em.effects {
		if eff.Action == effect.ActionDelete {
			t.Fatalf("delete after off: %+v", em.effects)
		}
	}
	_ = h
	time.Sleep(time.Millisecond)
}

// TestAntispamDoesNotBlockNonSpamForLaterHandlers 对应 #314：
// 普通消息不能被 antispam 的 Block 吞掉；只有真正超限的消息才停止后续 handler。
func TestAntispamDoesNotBlockNonSpamForLaterHandlers(t *testing.T) {
	eng, _ := newHost(t)
	ran := 0
	eng.On(event.KindGroupMessage).ID("later").Priority(1000).Handle(func(*engine.Context) error {
		ran++
		return nil
	})
	ctx := engine.WithEmitter(context.Background(), &emitter{})
	if err := eng.Process(ctx, ev("g", "u1", "hello", event.GroupRoleMember)); err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("later handler ran %d times, want 1 for non-spam", ran)
	}
	// limit=2：hello 已占 1 条窗口；第一条 spam 仍放行，第二条才触发 gate。
	if err := eng.Process(ctx, ev("g", "u1", "spam", event.GroupRoleMember)); err != nil {
		t.Fatal(err)
	}
	if ran != 2 {
		t.Fatalf("later handler ran %d times, want 2 before limit", ran)
	}
	if err := eng.Process(ctx, ev("g", "u1", "spam", event.GroupRoleMember)); err != nil {
		t.Fatal(err)
	}
	if ran != 2 {
		t.Fatalf("later handler ran after spam limit, want blocked (ran=%d)", ran)
	}
}
