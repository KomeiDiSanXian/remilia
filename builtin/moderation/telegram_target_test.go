package moderation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// TestTelegramUsernameMentionIsNotUserIDAndDoesNotEmitItAsTarget 回归 #373：
// Telegram 的 @username mention 没有数值 ID，moderation 必须给出明确拒绝回复，
// 不能发出目标为非数值字符串的禁言/踢出效果；数值目标仍正常生效。
func TestTelegramUsernameMentionIsNotUserIDAndDoesNotEmitItAsTarget(t *testing.T) {
	eng, _ := newHost(t)
	telegramEv := func(text string, mentions ...event.User) event.Event {
		return event.Event{
			ID: "e", DedupKey: "d", NativeID: "m1", Kind: event.KindGroupMessage, Seq: 1,
			Tenant: "t", Platform: "telegram", Account: "a",
			Chat:     event.Chat{ID: "-1001", IsGroup: true},
			Sender:   event.User{ID: "5", GroupRole: event.GroupRoleAdmin},
			Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
			Caps:     event.Caps{MentionAware: true, Mentions: mentions},
		}
	}
	mention := event.User{DisplayName: "@alice"}

	for _, tc := range []struct {
		name string
		text string
	}{
		{name: "mute", text: "/mute @alice 15m"},
		{name: "kick", text: "/kick @alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			em := &emitter{}
			ctx := engine.WithEmitter(context.Background(), em)
			if err := eng.Process(ctx, telegramEv(tc.text, mention)); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend {
				t.Fatalf("effects = %+v, want only clear refusal reply", em.effects)
			}
			got := replyText(t, em.effects)
			if !strings.Contains(got, "Telegram") || !strings.Contains(got, "数字用户 ID") {
				t.Fatalf("refusal reply = %q, want clear Telegram numeric ID guidance", got)
			}
		})
	}

	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, telegramEv("/mute 123 5m")); err != nil {
		t.Fatalf("Process numeric mute: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionMute || em.effects[0].Target != "123" || em.effects[0].Message.Duration != 5*time.Minute {
		t.Fatalf("numeric mute effects = %+v", em.effects)
	}
}
