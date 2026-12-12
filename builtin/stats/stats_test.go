package stats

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

type captureEmitter struct{ effects []effect.Effect }

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.effects = append(e.effects, eff)
	return nil
}

func (e *captureEmitter) texts() []string {
	out := make([]string, 0, len(e.effects))
	for _, eff := range e.effects {
		for _, seg := range eff.Message.Segments {
			out = append(out, seg.Text)
		}
	}
	return out
}

func ev(chat, user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: chat, IsGroup: true}, Sender: event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
	}
}

func newHost(t *testing.T, st *filestore.Store) (*engine.Engine, *plugin.Host) {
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
		// #260：账号级 /stats 全景视图只对配置的 admin 开放。
		Config: map[string]map[string]any{"permission": {"admins": []any{"boss"}}},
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

func evAt(kind event.Kind, chat, user string) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", Kind: kind, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat:     event.Chat{ID: chat, IsGroup: kind == event.KindGroupMessage, IsDM: kind == event.KindPrivateMessage},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}},
	}
}

func commandEv(kind event.Kind, chat, user, text string, role event.GroupRole) event.Event {
	ev := evAt(kind, chat, user)
	ev.Sender.GroupRole = role
	ev.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
	return ev
}

// TestStatsReportScopesToCurrentChat 覆盖 #260：群管理员只能看到当前会话，
// 账号级全景（含其它群/私聊 ID 与总数）只对账号 admin 开放。
func TestStatsReportScopesToCurrentChat(t *testing.T) {
	st, err := filestore.Open(filestore.Config{Dir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, _ := newHost(t, st)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := eng.Process(ctx, evAt(event.KindGroupMessage, "g1", "u1")); err != nil {
			t.Fatalf("seed g1: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := eng.Process(ctx, evAt(event.KindGroupMessage, "g2", "u2")); err != nil {
			t.Fatalf("seed g2: %v", err)
		}
	}
	if err := eng.Process(ctx, evAt(event.KindPrivateMessage, "dm1", "u3")); err != nil {
		t.Fatalf("seed dm1: %v", err)
	}

	em := &captureEmitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em),
		commandEv(event.KindGroupMessage, "g1", "gadmin", "/stats", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("stats group admin: %v", err)
	}
	texts := em.texts()
	if len(texts) != 1 {
		t.Fatalf("group admin replies = %v", texts)
	}
	current := texts[0]
	if strings.HasPrefix(current, "今日消息：") {
		t.Fatalf("chat-admin received account-wide totals: %q", current)
	}
	if !strings.Contains(current, "本会话今日消息：3") {
		t.Fatalf("current chat stats = %q", current)
	}
	for _, leaked := range []string{"g2", "dm1", "u2"} {
		if strings.Contains(current, leaked) {
			t.Fatalf("chat-admin stats leaked %q: %q", leaked, current)
		}
	}

	em = &captureEmitter{}
	if err := eng.Process(engine.WithEmitter(ctx, em),
		commandEv(event.KindPrivateMessage, "dm1", "boss", "/stats", event.GroupRoleMember)); err != nil {
		t.Fatalf("stats account admin: %v", err)
	}
	texts = em.texts()
	if len(texts) != 1 {
		t.Fatalf("admin replies = %v", texts)
	}
	global := texts[0]
	if !strings.HasPrefix(global, "今日消息：") {
		t.Fatalf("account admin missing global totals: %q", global)
	}
	// 第一条 /stats 命令本身也被计数（g1 从 3 变 4），全局视图应包含它。
	for _, want := range []string{"g1: 4", "g2: 2", "dm1: 1"} {
		if !strings.Contains(global, want) {
			t.Fatalf("global stats %q missing %q", global, want)
		}
	}
}

func TestStatsCountFlushAndReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	st, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore: %v", err)
	}
	eng, h := newHost(t, st)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := eng.Process(ctx, ev("g1", "u1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	if err := eng.Process(ctx, ev("g2", "u2")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	inst, _ := h.Get("stats")
	p := inst.(*Plugin)
	if p.Total() != 4 {
		t.Fatalf("total = %d", p.Total())
	}
	snap := p.Snapshot()
	if snap.Chats["g1"] != 3 || snap.Users["g1"]["u1"] != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if err := p.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	st2, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reg := plugin.NewRegistry()
	_ = reg.Register(New)
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h2, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: engine.New(), State: st2})
	if err != nil {
		t.Fatalf("NewHost2: %v", err)
	}
	if err := h2.Start(ctx); err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer h2.Stop(ctx)
	inst2, _ := h2.Get("stats")
	if got := inst2.(*Plugin).Total(); got != 4 {
		t.Fatalf("reloaded total = %d", got)
	}
}
