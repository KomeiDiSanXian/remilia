package moderation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func ev(text string, role event.GroupRole, mentions ...event.User) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "admin", GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Caps:     event.Caps{Mentions: mentions},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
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
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: state.NewMemory(),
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

func TestMuteAndKick(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	target := event.User{ID: "u2"}

	// 群管理员通过 chat-admin 执行禁言/踢人（#217）。
	if err := eng.Process(ctx, ev("/mute 5m", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("mute: %v", err)
	}
	if len(em.effects) != 2 { // 效果 + 确认回复
		t.Fatalf("effects = %+v", em.effects)
	}
	mute := em.effects[0]
	if mute.Action != effect.ActionMute || mute.Target != "u2" || mute.Message.Duration != 5*time.Minute {
		t.Fatalf("mute = %+v", mute)
	}

	em.effects = nil
	if err := eng.Process(ctx, ev("/kick", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionKick || em.effects[0].Target != "u2" {
		t.Fatalf("kick = %+v", em.effects)
	}

	em.effects = nil
	if err := eng.Process(ctx, ev("/mute 5m", event.GroupRoleMember, target)); err != nil {
		t.Fatalf("denied: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend {
		t.Fatalf("denied effects = %+v", em.effects)
	}
}

// TestGroupAdminCanModerateButNotAccountWide 覆盖 #217：
// 群管理员能执行禁言，但不能执行账号级 admin 命令。
func TestGroupAdminCanModerateButNotAccountWide(t *testing.T) {
	eng, _ := newHost(t)
	hit := false
	eng.OnCommand(event.KindGroupMessage, "account-wide").
		ID("test/account-wide").
		Permissions("admin").
		OnDenied(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
		}).
		Handle(func(c *engine.Context) error {
			hit = true
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "account-wide ok"})
		})

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, ev("/account-wide", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("account-wide: %v", err)
	}
	if hit {
		t.Fatal("group admin must not run account-wide command")
	}
	if len(em.effects) != 1 || !strings.Contains(em.effects[0].Message.Segments[0].Text, "权限不足") {
		t.Fatalf("account-wide effects = %+v", em.effects)
	}

	em.effects = nil
	if err := eng.Process(ctx, ev("/mute 5m", event.GroupRoleAdmin, event.User{ID: "u2"})); err != nil {
		t.Fatalf("mute: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionMute || em.effects[0].Target != "u2" {
		t.Fatalf("mute effects = %+v", em.effects)
	}
}

// TestMentionTargetAndDuration 覆盖 #204：跳过机器人 mention、剥离 mention
// token，确保 `/mute <@u2> 30m` 使用 30m 而不是默认时长。
func TestMentionTargetAndDuration(t *testing.T) {
	eng, _ := newHost(t)
	cases := []struct {
		name     string
		text     string
		mentions []event.User
		target   string
		duration time.Duration
	}{
		{
			name:     "bot mention first",
			text:     "/mute @bot @u2 15m",
			mentions: []event.User{{ID: "bot", IsSelf: true}, {ID: "u2"}},
			target:   "u2",
			duration: 15 * time.Minute,
		},
		{
			name:     "mention with duration",
			text:     "/mute <@u2> 30m",
			mentions: []event.User{{ID: "u2"}},
			target:   "u2",
			duration: 30 * time.Minute,
		},
		{
			name:     "target first without mention",
			text:     "/mute u2 20m",
			target:   "u2",
			duration: 20 * time.Minute,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em := &emitter{}
			ctx := engine.WithEmitter(context.Background(), em)
			if err := eng.Process(ctx, ev(tc.text, event.GroupRoleAdmin, tc.mentions...)); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(em.effects) != 2 { // 禁言效果 + 确认回复
				t.Fatalf("effects = %+v", em.effects)
			}
			mute := em.effects[0]
			if mute.Action != effect.ActionMute || mute.Target != tc.target || mute.Message.Duration != tc.duration {
				t.Fatalf("mute = %+v, want target=%s duration=%s", mute, tc.target, tc.duration)
			}
		})
	}
}
