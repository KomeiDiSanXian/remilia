package moderation

import (
	"context"
	"strconv"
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
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

type emitter struct{ effects []effect.Effect }

func (e *emitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func ev(text string, role event.GroupRole, mentions ...event.User) event.Event {
	return groupEv("", "admin", text, role, mentions...)
}

func groupEv(nativeID, sender, text string, role event.GroupRole, mentions ...event.User) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", NativeID: nativeID, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: sender, GroupRole: role},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
		Caps:     event.Caps{Mentions: mentions},
	}
}

func newHost(t *testing.T) (*engine.Engine, *plugin.Host) {
	t.Helper()
	return newHostWithStore(t, state.NewMemory())
}

func newHostWithStore(t *testing.T, st state.Store) (*engine.Engine, *plugin.Host) {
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

// replyText 返回最后一个文本回复效果。
func replyText(t *testing.T, effects []effect.Effect) string {
	t.Helper()
	for i := len(effects) - 1; i >= 0; i-- {
		e := effects[i]
		if e.Action != effect.ActionSend || len(e.Message.Segments) == 0 {
			continue
		}
		return e.Message.Segments[0].Text
	}
	t.Fatalf("no reply effect in %+v", effects)
	return ""
}

// deleteIDs 返回所有撤回效果的消息 ID（按发出顺序）。
func deleteIDs(effects []effect.Effect) []string {
	var ids []string
	for _, e := range effects {
		if e.Action == effect.ActionDelete {
			ids = append(ids, e.Message.MessageID)
		}
	}
	return ids
}

func requireContains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("reply %q does not contain %q", got, want)
		}
	}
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

// TestModerationMentionDurationParsed 覆盖 #268：`/mute @user 15m` 必须把
// mention 解析成禁言目标，并把 15m 作为时长；适配器未填充 Caps.Mentions 时
// 回退到 mention 段。
func TestModerationMentionDurationParsed(t *testing.T) {
	eng, _ := newHost(t)
	cases := []struct {
		name     string
		segments []event.Segment
		caps     event.Caps
		target   string
		duration time.Duration
	}{
		{
			name: "qq caps and segments",
			// QQ 适配器解出的官方形状：@bot 是 mention 段，目标 u2 也是
			// mention 段，文本段只剩命令与时长。
			segments: []event.Segment{
				{Type: event.SegmentMention, UserID: "bot"},
				{Type: event.SegmentText, Text: "/mute "},
				{Type: event.SegmentMention, UserID: "u2"},
				{Type: event.SegmentText, Text: " 15m"},
			},
			caps: event.Caps{
				MentionAware:  true,
				DirectedAtBot: true,
				Mentions:      []event.User{{ID: "bot", IsSelf: true}, {ID: "u2"}},
			},
			target:   "u2",
			duration: 15 * time.Minute,
		},
		{
			name: "segment fallback without caps",
			// 适配器只产出 mention 段、没有 caps 时的防御回退（#268）。
			segments: []event.Segment{
				{Type: event.SegmentText, Text: "/mute "},
				{Type: event.SegmentMention, UserID: "u2"},
				{Type: event.SegmentText, Text: " 15m"},
			},
			target:   "u2",
			duration: 15 * time.Minute,
		},
		{
			name:     "literal mention token",
			segments: []event.Segment{{Type: event.SegmentText, Text: "/mute <@u2> 15m"}},
			target:   "u2",
			duration: 15 * time.Minute,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em := &emitter{}
			ctx := engine.WithEmitter(context.Background(), em)
			ev := event.Event{
				ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
				Tenant: "t", Platform: "p", Account: "a",
				Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "admin", GroupRole: event.GroupRoleAdmin},
				Segments: tc.segments,
				Caps:     tc.caps,
			}
			if err := eng.Process(ctx, ev); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(em.effects) != 2 { // 禁言效果 + 确认回复
				t.Fatalf("effects = %+v", em.effects)
			}
			mute := em.effects[0]
			if mute.Action != effect.ActionMute || mute.Target != tc.target || mute.Message.Duration != tc.duration {
				t.Fatalf("mute = %+v, want target=%s duration=%s", mute, tc.target, tc.duration)
			}
			reply := em.effects[1]
			if len(reply.Message.Segments) == 0 || !strings.Contains(reply.Message.Segments[0].Text, tc.duration.String()) {
				t.Fatalf("reply = %+v, want duration %s", reply, tc.duration)
			}
		})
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

// TestWarnPersistsAcrossRestart 覆盖 #169：警告写入 state，Host 重启后
// /warnings 仍能看到历史记录（含原因、操作人）。
func TestWarnPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	eng, h := newHostWithStore(t, store)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	target := event.User{ID: "u2"}

	if err := eng.Process(ctx, ev("/warn 刷屏", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("warn: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "累计 1 条警告", "刷屏", "u2")

	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// 重新打开同一个状态目录，验证记录来自持久化而非进程内缓存。
	restarted, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open restart: %v", err)
	}
	eng2, _ := newHostWithStore(t, restarted)
	em2 := &emitter{}
	ctx2 := engine.WithEmitter(context.Background(), em2)

	// 普通成员可以查看自己的警告记录。
	if err := eng2.Process(ctx2, groupEv("", "u2", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings self: %v", err)
	}
	requireContains(t, replyText(t, em2.effects), "共有 1 条警告", "刷屏", "admin")

	// 管理员可以查看指定成员的记录。
	em2.effects = nil
	if err := eng2.Process(ctx2, ev("/warnings @u2", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("warnings target: %v", err)
	}
	requireContains(t, replyText(t, em2.effects), "共有 1 条警告", "刷屏")
}

// TestWarningsPermissions 覆盖 /warnings 的权限边界：
// 自己的记录对所有用户开放；查询他人需要 chat-admin。
func TestWarningsPermissions(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	target := event.User{ID: "u2"}

	if err := eng.Process(ctx, ev("/warn 广告", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("warn: %v", err)
	}
	em.effects = nil

	if err := eng.Process(ctx, groupEv("", "u3", "/warnings", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings self: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "暂无警告记录")
	em.effects = nil

	if err := eng.Process(ctx, groupEv("", "u3", "/warnings u2", event.GroupRoleMember)); err != nil {
		t.Fatalf("warnings denied: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "权限不足")
	em.effects = nil

	if err := eng.Process(ctx, groupEv("", "u3", "/warn u2 再犯", event.GroupRoleMember)); err != nil {
		t.Fatalf("warn denied: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "权限不足")
	em.effects = nil

	if err := eng.Process(ctx, ev("/warnings u2", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("warnings target: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "广告", "admin")
}

// TestCleanEmitsDeletesAndFiltersUser 覆盖 /clean：按请求条数撤回最近消息，
// 支持用户过滤，并在回复中报告请求/实际发出的数量；已撤回的消息不会重复发出。
func TestCleanEmitsDeletesAndFiltersUser(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	for _, m := range []struct{ id, sender string }{
		{"m1", "u2"}, {"m2", "u3"}, {"m3", "u2"}, {"m4", "u3"}, {"m5", "u2"},
	} {
		if err := eng.Process(ctx, groupEv(m.id, m.sender, "hello "+m.id, event.GroupRoleMember)); err != nil {
			t.Fatalf("track %s: %v", m.id, err)
		}
	}
	if len(em.effects) != 0 {
		t.Fatalf("tracking must not emit effects: %+v", em.effects)
	}

	if err := eng.Process(ctx, groupEv("c1", "admin", "/clean 3 u3", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("clean user: %v", err)
	}
	ids := deleteIDs(em.effects)
	if strings.Join(ids, ",") != "m4,m2" {
		t.Fatalf("delete ids = %v, want [m4 m2]", ids)
	}
	requireContains(t, replyText(t, em.effects), "已请求撤回 3 条", "实际发出 2 条", "仅限 u3", "可用记录不足")

	em.effects = nil
	if err := eng.Process(ctx, groupEv("c2", "admin", "/clean 2", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("clean: %v", err)
	}
	ids = deleteIDs(em.effects)
	if strings.Join(ids, ",") != "m5,m3" {
		t.Fatalf("delete ids = %v, want [m5 m3]", ids)
	}
	requireContains(t, replyText(t, em.effects), "已请求撤回 2 条", "实际发出 2 条")

	em.effects = nil
	if err := eng.Process(ctx, groupEv("c3", "admin", "/clean 1", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("clean rest: %v", err)
	}
	if ids := deleteIDs(em.effects); strings.Join(ids, ",") != "m1" {
		t.Fatalf("delete ids = %v, want [m1]", ids)
	}

	em.effects = nil
	if err := eng.Process(ctx, groupEv("c4", "admin", "/clean 1", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("clean empty: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "暂无可撤回消息")
}

// TestCleanWithoutTrackedMessages 验证没有消息索引时给出明确提示，
// 以及 /clean 的 chat-admin 权限拒绝路径。
func TestCleanWithoutTrackedMessages(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)

	if err := eng.Process(ctx, groupEv("c1", "admin", "/clean 5", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("clean: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "暂无可撤回消息")
	if ids := deleteIDs(em.effects); len(ids) != 0 {
		t.Fatalf("delete ids = %v", ids)
	}

	em.effects = nil
	if err := eng.Process(ctx, groupEv("c2", "u3", "/clean 5", event.GroupRoleMember)); err != nil {
		t.Fatalf("clean denied: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "权限不足")
	if ids := deleteIDs(em.effects); len(ids) != 0 {
		t.Fatalf("denied delete ids = %v", ids)
	}
}

// TestKickBanEffect 覆盖 #169：--ban 在踢出效果上携带 Ban 语义，
// 未加 --ban 时保持普通踢出。
func TestKickBanEffect(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	target := event.User{ID: "u2"}

	if err := eng.Process(ctx, ev("/kick --ban", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("kick --ban: %v", err)
	}
	if len(em.effects) != 2 {
		t.Fatalf("effects = %+v", em.effects)
	}
	kick := em.effects[0]
	if kick.Action != effect.ActionKick || kick.Target != "u2" || !kick.Message.Ban {
		t.Fatalf("kick = %+v", kick)
	}
	requireContains(t, replyText(t, em.effects), "已移出并封禁", "u2")

	em.effects = nil
	if err := eng.Process(ctx, ev("/kick", event.GroupRoleAdmin, target)); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Message.Ban {
		t.Fatalf("kick = %+v", em.effects)
	}
	if got := replyText(t, em.effects); got != "已移出 u2。" {
		t.Fatalf("reply = %q", got)
	}

	em.effects = nil
	if err := eng.Process(ctx, groupEv("", "u3", "/kick --ban", event.GroupRoleMember, target)); err != nil {
		t.Fatalf("kick denied: %v", err)
	}
	requireContains(t, replyText(t, em.effects), "权限不足")
}

// TestWarningHistoryCap 验证每个用户只保留最近 maxWarnings 条记录。
func TestWarningHistoryCap(t *testing.T) {
	p := &Plugin{store: state.NewMemory()}
	ctx := context.Background()
	for i := 0; i < maxWarnings+5; i++ {
		if _, err := p.addWarning(ctx, "g", "u2", "admin", "r"+strconv.Itoa(i)); err != nil {
			t.Fatalf("addWarning %d: %v", i, err)
		}
	}
	records, err := p.readWarnings(ctx, "g", "u2")
	if err != nil {
		t.Fatalf("readWarnings: %v", err)
	}
	if len(records) != maxWarnings {
		t.Fatalf("len(records) = %d, want %d", len(records), maxWarnings)
	}
	if records[0].Reason != "r5" || records[maxWarnings-1].Reason != "r104" {
		t.Fatalf("records = %s .. %s, want r5 .. r104", records[0].Reason, records[maxWarnings-1].Reason)
	}
}

// TestChatRingKeepsNewest 验证消息环回绕后仍按从新到旧返回最近 trackCapacity 条。
func TestChatRingKeepsNewest(t *testing.T) {
	var ring chatRing
	for i := 0; i < trackCapacity+5; i++ {
		ring.push(trackedMessage{NativeID: strconv.Itoa(i)}, time.Unix(int64(i), 0))
	}
	got := ring.recent()
	if len(got) != trackCapacity {
		t.Fatalf("len(recent) = %d, want %d", len(got), trackCapacity)
	}
	if got[0].NativeID != strconv.Itoa(trackCapacity+4) {
		t.Fatalf("newest = %s, want %d", got[0].NativeID, trackCapacity+4)
	}
	if got[len(got)-1].NativeID != "5" {
		t.Fatalf("oldest = %s, want 5", got[len(got)-1].NativeID)
	}
}

// TestChatRingForget 验证回绕后的消息环仍能正确删除指定消息并保持顺序。
func TestChatRingForget(t *testing.T) {
	var ring chatRing
	for i := 0; i < trackCapacity+5; i++ {
		ring.push(trackedMessage{NativeID: strconv.Itoa(i)}, time.Unix(int64(i), 0))
	}
	ring.forget(map[string]bool{strconv.Itoa(trackCapacity + 4): true, "5": true})
	got := ring.recent()
	if len(got) != trackCapacity-2 {
		t.Fatalf("len(recent) = %d, want %d", len(got), trackCapacity-2)
	}
	if got[0].NativeID != strconv.Itoa(trackCapacity+3) {
		t.Fatalf("newest = %s, want %d", got[0].NativeID, trackCapacity+3)
	}
	if got[len(got)-1].NativeID != "6" {
		t.Fatalf("oldest = %s, want 6", got[len(got)-1].NativeID)
	}
}
