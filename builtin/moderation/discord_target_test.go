package moderation

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
)

// decodeDiscordModerationEvent 通过真实 Discord Decode 产出事件，确保
// moderation 依赖的是适配器实际填充的 MentionAware/Mentions/IsSelf。
func decodeDiscordModerationEvent(t *testing.T, content string, mentions []*discordgo.User) event.Event {
	t.Helper()
	adapter, err := discord.New(discord.Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:      "tok",
		Mode:       "gateway",
		BotUserID:  "bot-discord",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("discord.New: %v", err)
	}
	wire := map[string]any{
		"type":        "message_create",
		"channel_id":  "c1",
		"guild_id":    "g1",
		"occurred_at": "2023-11-14T22:13:20Z",
		"message": map[string]any{
			"id":         "m1",
			"channel_id": "c1",
			"guild_id":   "g1",
			"content":    content,
			"author":     map[string]any{"id": "u1", "username": "alice"},
			"mentions":   mentions,
		},
	}
	raw, err := jsonx.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire: %v", err)
	}
	ev, err := adapter.Decode(transport.Delivery{Receipt: "discord:mod-596", Raw: transport.RawEvent{Payload: raw}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	// 与 moderation 测试 Host 的测试账号/管理员角色对齐；保留 Decode 的 Caps。
	ev.Tenant = "t"
	ev.Platform = "p"
	ev.Account = "a"
	ev.Sender.GroupRole = event.GroupRoleAdmin
	return ev
}

// TestDiscordMentionCapsModerationTarget596 回归 #596：Discord
// `<@bot> /mute <@u2>` 的 bot mention 不能被选为处罚目标；只 @ 机器人
// 时不产生处罚效果；无 mention 的普通消息目标解析保持不变。
func TestDiscordMentionCapsModerationTarget596(t *testing.T) {
	eng, _ := newHost(t)
	bot := &discordgo.User{ID: "bot-discord", Username: "Remilia", Bot: true}
	u2 := &discordgo.User{ID: "u2", Username: "alice"}

	decoded := decodeDiscordModerationEvent(t, "<@bot-discord> /mute <@u2> 15m", []*discordgo.User{bot, u2})
	if !decoded.Caps.MentionAware || !decoded.Caps.DirectedAtBot ||
		len(decoded.Caps.Mentions) != 2 || !decoded.Caps.Mentions[0].IsSelf || decoded.Caps.Mentions[1].IsSelf {
		t.Fatalf("decoded Discord caps = %+v", decoded.Caps)
	}
	decoded.Segments = []event.Segment{{Type: event.SegmentText, Text: "/mute 15m"}}
	em := &emitter{}
	ctx := engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, decoded); err != nil {
		t.Fatalf("Process bot+target mute: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionMute ||
		em.effects[0].Target != "u2" || em.effects[0].Message.Duration != 15*time.Minute {
		t.Fatalf("bot+target effects = %+v, want mute u2 for 15m (not bot)", em.effects)
	}

	onlyBot := decodeDiscordModerationEvent(t, "<@bot-discord> /mute", []*discordgo.User{bot})
	if !onlyBot.Caps.MentionAware || !onlyBot.Caps.DirectedAtBot || len(onlyBot.Caps.Mentions) != 1 ||
		!onlyBot.Caps.Mentions[0].IsSelf {
		t.Fatalf("only-bot caps = %+v", onlyBot.Caps)
	}
	onlyBot.Segments = []event.Segment{{Type: event.SegmentText, Text: "/mute"}}
	em = &emitter{}
	ctx = engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, onlyBot); err != nil {
		t.Fatalf("Process only-bot mute: %v", err)
	}
	for _, eff := range em.effects {
		if eff.Action == effect.ActionMute {
			t.Fatalf("only-bot mention produced mute effect: %+v", eff)
		}
	}
	if len(em.effects) != 1 || em.effects[0].Action != effect.ActionSend {
		t.Fatalf("only-bot effects = %+v, want single refusal reply", em.effects)
	}

	noMentions := decodeDiscordModerationEvent(t, "/mute u2 10m", nil)
	if !noMentions.Caps.MentionAware || noMentions.Caps.DirectedAtBot || len(noMentions.Caps.Mentions) != 0 {
		t.Fatalf("mention-less caps = %+v", noMentions.Caps)
	}
	noMentions.Segments = []event.Segment{{Type: event.SegmentText, Text: "/mute u2 10m"}}
	em = &emitter{}
	ctx = engine.WithEmitter(context.Background(), em)
	if err := eng.Process(ctx, noMentions); err != nil {
		t.Fatalf("Process mention-less mute: %v", err)
	}
	if len(em.effects) != 2 || em.effects[0].Action != effect.ActionMute ||
		em.effects[0].Target != "u2" || em.effects[0].Message.Duration != 10*time.Minute {
		t.Fatalf("mention-less effects = %+v", em.effects)
	}
}
