package keywordfilter

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// TestKeywordFilterNonAdminFilterPrefixScanned548 覆盖 #548：
// 非管理员（包括仅有群主/群管理身份但非账号 admin）发送 /filter <禁用词>
// 必须按普通消息扫描并触发撤回/回复，不能靠管理前缀绕过禁用词过滤。
func TestKeywordFilterNonAdminFilterPrefixScanned548(t *testing.T) {
	ctx := context.Background()
	senderEvent := func(id, text string, role event.GroupRole, sender string) event.Event {
		ev := keywordEvent(id, text, role)
		ev.Sender.ID = sender
		return ev
	}
	t.Run("delete action", func(t *testing.T) {
		eng, _ := newHost(t, map[string]any{"words": []any{"badword"}})
		em := &emitter{}
		ev := senderEvent("member-filter-delete", "/filter badword", event.GroupRoleMember, "member")
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process: %v", err)
		}
		foundDelete := false
		for _, eff := range em.effects {
			if eff.Action == effect.ActionDelete && eff.Message.MessageID == ev.NativeID {
				foundDelete = true
			}
		}
		if !foundDelete {
			t.Fatalf("non-admin /filter banned word did not emit delete: %+v", em.effects)
		}
	})

	t.Run("reply action", func(t *testing.T) {
		eng, _ := newHost(t, map[string]any{
			"words":  []any{"badword"},
			"action": "reply",
			"reply":  "blocked-548",
		})
		em := &emitter{}
		ev := senderEvent("member-filter-reply", "/filter badword", event.GroupRoleMember, "member")
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process: %v", err)
		}
		texts := replyTexts(em.effects)
		foundReply := false
		for _, text := range texts {
			if text == "blocked-548" {
				foundReply = true
			}
		}
		if !foundReply {
			t.Fatalf("non-admin /filter banned word missing configured reply: %+v", em.effects)
		}
	})

	t.Run("group admin is not account admin", func(t *testing.T) {
		eng, _ := newHost(t, map[string]any{"words": []any{"badword"}})
		em := &emitter{}
		ev := senderEvent("group-admin-filter", "/filter badword", event.GroupRoleAdmin, "gadmin")
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process: %v", err)
		}
		foundDelete := false
		for _, eff := range em.effects {
			if eff.Action == effect.ActionDelete && eff.Message.MessageID == ev.NativeID {
				foundDelete = true
			}
		}
		if !foundDelete {
			t.Fatalf("group-admin /filter banned word did not emit delete: %+v", em.effects)
		}
	})

	t.Run("non-matching non-admin still denied", func(t *testing.T) {
		eng, _ := newHost(t, map[string]any{"words": []any{"badword"}})
		em := &emitter{}
		ev := senderEvent("member-filter-compatible", "/filter harmless", event.GroupRoleMember, "member")
		if err := eng.Process(engine.WithEmitter(ctx, em), ev); err != nil {
			t.Fatalf("Process: %v", err)
		}
		texts := replyTexts(em.effects)
		if len(em.effects) != 1 || len(texts) != 1 || !strings.Contains(texts[0], "权限不足") {
			t.Fatalf("non-matching /filter reply = %+v", em.effects)
		}
	})
}

// TestKeywordFilterAdminCommandsBypassBannedCommandText548 覆盖 #548：
// 管理员有效与无效/未知子命令仍绕过禁用词扫描并得到原有命令回复，
// 不会因命令文本包含禁用词被撤回/阻断。
func TestKeywordFilterAdminCommandsBypassBannedCommandText548(t *testing.T) {
	ctx := context.Background()
	eng, h := newHost(t, map[string]any{
		"words":  []any{"bad"},
		"action": "delete",
	})
	process := func(id, text string) *emitter {
		t.Helper()
		em := &emitter{}
		if err := eng.Process(engine.WithEmitter(ctx, em), keywordEvent(id, text, event.GroupRoleAdmin)); err != nil {
			t.Fatalf("Process(%q): %v", text, err)
		}
		return em
	}

	em := process("admin-add", "/filter add badword")
	texts := replyTexts(em.effects)
	if len(em.effects) != 1 || len(texts) != 1 || !strings.Contains(texts[0], "已添加禁用词") {
		t.Fatalf("admin add reply = %+v", em.effects)
	}
	inst, _ := h.Get("keywordfilter")
	if !slices.Contains(inst.(*Plugin).Words(), "badword") {
		t.Fatalf("admin add did not persist word: %v", inst.(*Plugin).Words())
	}

	em = process("admin-unknown", "/filter unknown badword")
	texts = replyTexts(em.effects)
	if len(em.effects) != 1 || len(texts) != 1 || !strings.Contains(texts[0], "未知子命令") {
		t.Fatalf("admin unknown subcommand reply = %+v", em.effects)
	}
	if em.effects[0].Action == effect.ActionDelete {
		t.Fatalf("admin command text was filtered: %+v", em.effects)
	}
}
