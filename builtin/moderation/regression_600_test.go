package moderation

import (
	"context"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func cleanEventWithSegments(segments []event.Segment, caps event.Caps) event.Event {
	ev := groupEv("clean-cmd", "admin", "", event.GroupRoleAdmin)
	ev.Segments = segments
	ev.Caps = caps
	return ev
}

func trackMessages(t *testing.T, eng *engine.Engine, em *emitter, ctx context.Context, msgs ...[2]string) {
	t.Helper()
	for _, m := range msgs {
		if err := eng.Process(ctx, groupEv(m[0], m[1], "hello "+m[0], event.GroupRoleMember)); err != nil {
			t.Fatalf("track %s: %v", m[0], err)
		}
	}
	if len(em.effects) != 0 {
		t.Fatalf("tracking emitted effects: %+v", em.effects)
	}
}

// TestCleanMentionSegmentWithoutCapsDeletesOnlyTarget600 覆盖 #600：
// 适配器只提供 mention 段且 Caps.Mentions 为空时，/clean N @user 必须用
// 段内 mention ID 作为目标，只撤回该用户的消息，不得退回“所有用户”。
func TestCleanMentionSegmentWithoutCapsDeletesOnlyTarget600(t *testing.T) {
	eng, _ := newHost(t)
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	trackMessages(t, eng, em, ctx, [2]string{"m1", "u2"}, [2]string{"m2", "u3"}, [2]string{"m3", "u2"})

	ev := cleanEventWithSegments([]event.Segment{
		{Type: event.SegmentText, Text: "/clean 2 "},
		{Type: event.SegmentMention, UserID: "u3"},
	}, event.Caps{})
	if err := eng.Process(ctx, ev); err != nil {
		t.Fatalf("Process clean: %v", err)
	}
	if ids := deleteIDs(em.effects); len(ids) != 1 || ids[0] != "m2" {
		t.Fatalf("delete ids = %v, want [m2]", ids)
	}
	requireContains(t, replyText(t, em.effects), "已请求撤回 2 条", "实际发出 1 条", "仅限 u3")
}

// TestCleanCapsMentionAndLiteralTargetPreserved600 覆盖 #600 兼容性：
// Caps.Mentions 存在时仍优先使用 mention 目标；字面用户 ID 行为不变。
func TestCleanCapsMentionAndLiteralTargetPreserved600(t *testing.T) {
	t.Run("caps mentions", func(t *testing.T) {
		eng, _ := newHost(t)
		em := &emitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		trackMessages(t, eng, em, ctx, [2]string{"m1", "u2"}, [2]string{"m2", "u3"}, [2]string{"m3", "u2"})
		ev := groupEv("clean-caps", "admin", "/clean 2", event.GroupRoleAdmin, event.User{ID: "u3"})
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("Process clean: %v", err)
		}
		if ids := deleteIDs(em.effects); len(ids) != 1 || ids[0] != "m2" {
			t.Fatalf("delete ids = %v, want [m2]", ids)
		}
		requireContains(t, replyText(t, em.effects), "仅限 u3")
	})

	t.Run("literal ID", func(t *testing.T) {
		eng, _ := newHost(t)
		em := &emitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		trackMessages(t, eng, em, ctx, [2]string{"m1", "u2"}, [2]string{"m2", "u3"}, [2]string{"m3", "u2"})
		if err := eng.Process(ctx, groupEv("clean-literal", "admin", "/clean 2 u2", event.GroupRoleAdmin)); err != nil {
			t.Fatalf("Process clean: %v", err)
		}
		if ids := deleteIDs(em.effects); len(ids) != 2 || ids[0] != "m3" || ids[1] != "m1" {
			t.Fatalf("delete ids = %v, want [m3 m1]", ids)
		}
	})
}

// TestCleanMalformedOrSelfMentionDoesNotTargetAll600 覆盖 #600：
// 缺失 ID 的 mention 段或只指向机器人自身的 mention 必须返回明确错误，
// 不得静默退化为撤回所有成员的消息。
func TestCleanMalformedOrSelfMentionDoesNotTargetAll600(t *testing.T) {
	t.Run("malformed mention segment", func(t *testing.T) {
		eng, _ := newHost(t)
		em := &emitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		trackMessages(t, eng, em, ctx, [2]string{"m1", "u2"}, [2]string{"m2", "u3"})
		ev := cleanEventWithSegments([]event.Segment{
			{Type: event.SegmentText, Text: "/clean 1 "},
			{Type: event.SegmentMention, UserID: ""},
		}, event.Caps{})
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("Process clean: %v", err)
		}
		if ids := deleteIDs(em.effects); len(ids) != 0 {
			t.Fatalf("malformed mention deleted ids = %v, want none", ids)
		}
		requireContains(t, replyText(t, em.effects), "无法解析目标成员")
	})

	t.Run("self only mention", func(t *testing.T) {
		eng, _ := newHost(t)
		em := &emitter{}
		ctx := engine.WithEmitter(context.Background(), em)
		trackMessages(t, eng, em, ctx, [2]string{"m1", "u2"}, [2]string{"m2", "u3"})
		ev := groupEv("clean-self", "admin", "/clean 1", event.GroupRoleAdmin, event.User{ID: "bot", IsSelf: true})
		if err := eng.Process(ctx, ev); err != nil {
			t.Fatalf("Process clean: %v", err)
		}
		if ids := deleteIDs(em.effects); len(ids) != 0 {
			t.Fatalf("self-only mention deleted ids = %v, want none", ids)
		}
		if !strings.Contains(replyText(t, em.effects), "无法解析目标成员") {
			t.Fatalf("self-only mention reply = %q", replyText(t, em.effects))
		}
	})
}
