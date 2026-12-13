package keywordfilter

import (
	"context"
	"path/filepath"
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

func msgEvent(text string, role event.GroupRole) event.Event {
	return event.Event{
		ID: "e", DedupKey: "d", NativeID: "42", Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "t", Platform: "p", Account: "a",
		Chat: event.Chat{ID: "g", IsGroup: true}, Sender: event.User{ID: "u", GroupRole: role},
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
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeAccount, Account: &account, Registry: reg, Engine: eng, State: st,
		// #259：/filter 管理账号级禁用词，需要配置的账号级 admin。
		Config: map[string]map[string]any{"keywordfilter": cfg, "permission": {"admins": []any{"u"}}},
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

func TestKeywordFilterDeletes(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"words": []any{"spam"}})
	em := &emitter{}
	if err := eng.Process(engine.WithEmitter(context.Background(), em), msgEvent("buy spam now", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionDelete || em.effects[0].Message.MessageID != "42" {
		t.Fatalf("effects = %+v", em.effects)
	}
	em.effects = nil
	if err := eng.Process(engine.WithEmitter(context.Background(), em), msgEvent("hello", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process clean: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("clean effects = %+v", em.effects)
	}
}

func TestKeywordFilterReplyAndManage(t *testing.T) {
	eng, h := newHost(t, map[string]any{"action": "reply", "reply": "blocked"})
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, msgEvent("/filter add bad", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process add: %v", err)
	}
	inst, _ := h.Get("keywordfilter")
	if _, ok := inst.(*Plugin).words["bad"]; !ok {
		t.Fatal("word not added")
	}
	em.effects = nil
	if err := eng.Process(ctx, msgEvent("bad words", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process filter: %v", err)
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend || em.effects[0].Message.Segments[0].Text != "blocked" {
		t.Fatalf("effects = %+v", em.effects)
	}
	em.effects = nil
	if err := eng.Process(ctx, msgEvent("/filter off", event.GroupRoleAdmin)); err != nil {
		t.Fatalf("Process off: %v", err)
	}
	em.effects = nil
	if err := eng.Process(ctx, msgEvent("bad words", event.GroupRoleMember)); err != nil {
		t.Fatalf("Process after off: %v", err)
	}
	if len(em.effects) != 0 {
		t.Fatalf("effects after off = %+v", em.effects)
	}
}

// TestKeywordFilterDoesNotBlockWithoutMatch 对应 #314：
// 未命中关键词的消息必须继续到后续 handler；命中时才 Block。
func TestKeywordFilterDoesNotBlockWithoutMatch(t *testing.T) {
	eng, _ := newHost(t, map[string]any{"words": []any{"evil"}})
	ran := 0
	eng.On(event.KindGroupMessage).ID("later").Priority(1000).Handle(func(*engine.Context) error {
		ran++
		return nil
	})
	ctx := engine.WithEmitter(context.Background(), &emitter{})
	if err := eng.Process(ctx, msgEvent("hello", event.GroupRoleMember)); err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("later handler ran %d times, want 1 without keyword hit", ran)
	}
	if err := eng.Process(ctx, msgEvent("evil message", event.GroupRoleMember)); err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("later handler ran after keyword hit, want blocked (ran=%d)", ran)
	}
}
