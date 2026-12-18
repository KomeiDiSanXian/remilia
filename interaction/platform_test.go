package interaction

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
)

// emitEventFor 构造“发送按钮时”的事件，用于绑定 token。
func emitEventFor(platform, chat, user string) event.Event {
	now := fixedInteractionTestTime
	return event.Event{
		Schema: event.SchemaVersion, ID: "emit", DedupKey: "emit",
		Tenant: "t", Platform: platform, Account: "1",
		Kind: event.KindGroupMessage, OccurredAt: now, ReceivedAt: now,
		Chat:     event.Chat{ID: chat, IsGroup: true},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "pick one"}},
	}
}

// buttonEffect 构造一条带一个回调按钮的效果。
func buttonEffect(chat string, token string) effect.Effect {
	return effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: chat, ParentID: "guild", IsGroup: true},
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "pick one"}},
			Buttons:  []effect.Button{{ID: token, Label: "选项 A"}},
		},
	}
}

func newPlatformRouter(t *testing.T) *Router {
	t.Helper()
	return NewRouter(Options{Store: state.NewMemory(), Tenant: "t", Account: "1"})
}

func registerPlatformToken(t *testing.T, r *Router, ev event.Event, value string, got *string) string {
	t.Helper()
	token, err := r.RegisterInteraction(context.Background(), ev, engine.InteractionSpec{
		Chat: ev.Chat.ID, User: ev.Sender.ID, Payload: value, TTL: time.Minute, SingleUse: true,
	}, func(_ *engine.Context, chosen string) error {
		*got = chosen
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterInteraction: %v", err)
	}
	return token
}

// TestDiscordButtonPath 覆盖 Discord custom_id：编码把 token 放进按钮，
// 解码组件交互后 Router 能还原业务值。
func TestDiscordButtonPath(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"}
	a, err := discord.New(discord.Config{Account: account, Token: "tok", Mode: "gateway"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ev := emitEventFor("discord", "c1", "u1")
	r := newPlatformRouter(t)
	var got string
	token := registerPlatformToken(t, r, ev, "discord-value", &got)

	cmd, err := a.Encode(buttonEffect("c1", token))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Message effect.Message `json:"message"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if len(call.Message.Buttons) != 1 || call.Message.Buttons[0].ID != token {
		t.Fatalf("encoded buttons = %+v", call.Message.Buttons)
	}

	payload := `{"type":"interaction_create","channel_id":"c1","guild_id":"guild",` +
		`"interaction":{"id":"i1","type":3,"channel_id":"c1","guild_id":"guild","token":"itok",` +
		`"member":{"user":{"id":"u1","username":"alice"}},"data":{"custom_id":"` + token + `","values":["v1"]}}}`
	click, err := a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte(payload)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if click.Kind != event.KindInteraction || TokenFromEvent(click) != token {
		t.Fatalf("decoded = %+v", click)
	}
	res, err := r.Route(engine.NewContext(context.Background(), click, nil))
	if err != nil || !res.Handled || got != "discord-value" {
		t.Fatalf("Route = %+v, %v, got=%q", res, err, got)
	}
}

// TestTelegramButtonPath 覆盖 Telegram callback_data。
func TestTelegramButtonPath(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"}
	a, err := telegram.New(telegram.Config{Account: account, Token: "tok"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ev := emitEventFor("telegram", "7", "5")
	r := newPlatformRouter(t)
	var got string
	token := registerPlatformToken(t, r, ev, "telegram-value", &got)

	eff := buttonEffect("7", token)
	eff.Chat = event.Chat{ID: "7", IsDM: true}
	cmd, err := a.Encode(eff)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params struct {
			ReplyMarkup struct {
				InlineKeyboard [][]struct {
					Text         string `json:"text"`
					CallbackData string `json:"callback_data"`
				} `json:"inline_keyboard"`
			} `json:"reply_markup"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if got := call.Params.ReplyMarkup.InlineKeyboard; len(got) != 1 || len(got[0]) != 1 || got[0][0].CallbackData != token {
		t.Fatalf("encoded keyboard = %+v", got)
	}

	payload := `{"update_id":9,"callback_query":{"id":"cb","from":{"id":5},` +
		`"message":{"message_id":44,"chat":{"id":7,"type":"private"}},"data":"` + token + `"}}`
	click, err := a.Decode(transport.Delivery{Receipt: "tg:9", Raw: transport.RawEvent{Payload: []byte(payload)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if click.Kind != event.KindInteraction || TokenFromEvent(click) != token {
		t.Fatalf("decoded = %+v", click)
	}
	res, err := r.Route(engine.NewContext(context.Background(), click, nil))
	if err != nil || !res.Handled || got != "telegram-value" {
		t.Fatalf("Route = %+v, %v, got=%q", res, err, got)
	}
}

// TestQQButtonPath 覆盖 QQ 官方键盘 action.data / resolved.button_data。
func TestQQButtonPath(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}
	a, err := qq.New(qq.Config{
		Account: account, AppID: "app", AppSecret: "secret",
		Mode: "webhook", ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ev := emitEventFor("qq", "g1", "u1")
	r := newPlatformRouter(t)
	var got string
	token := registerPlatformToken(t, r, ev, "qq-value", &got)

	cmd, err := a.Encode(buttonEffect("g1", token))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	keyboard, ok := call.Params["keyboard"].(map[string]any)
	if !ok {
		t.Fatalf("params = %+v", call.Params)
	}
	rows := keyboard["content"].(map[string]any)["rows"].([]any)
	button := rows[0].(map[string]any)["buttons"].([]any)[0].(map[string]any)
	if button["id"] != token {
		t.Fatalf("button id = %v, want %q", button["id"], token)
	}
	if action, ok := button["action"].(map[string]any); !ok || action["data"] != token {
		t.Fatalf("button action = %+v", button["action"])
	}

	payload := `{"id":"evt1","timestamp":1700000000,"group_openid":"g1","group_member_openid":"u1",` +
		`"data":{"type":11,"resolved":{"button_data":"` + token + `","button_id":"b1","message_id":"m1"}}}`
	click, err := a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{
		Payload: []byte(payload),
		Headers: map[string]string{"t": "INTERACTION_CREATE", "id": "evt1"},
	}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if click.Kind != event.KindInteraction || TokenFromEvent(click) != token {
		t.Fatalf("decoded = %+v", click)
	}
	res, err := r.Route(engine.NewContext(context.Background(), click, nil))
	if err != nil || !res.Handled || got != "qq-value" {
		t.Fatalf("Route = %+v, %v, got=%q", res, err, got)
	}
}

// TestSatoriButtonPath 覆盖 Satori <button id> 与 interaction/button 事件。
func TestSatoriButtonPath(t *testing.T) {
	account := identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"}
	a, err := satori.New(satori.Config{Account: account, ServerURL: "http://127.0.0.1:1", Token: "tok"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ev := emitEventFor("satori", "c1", "u1")
	r := newPlatformRouter(t)
	var got string
	token := registerPlatformToken(t, r, ev, "satori-value", &got)

	cmd, err := a.Encode(buttonEffect("c1", token))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var call struct {
		Params struct {
			Content string `json:"content"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &call); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if !strings.Contains(call.Params.Content, `id="`+token+`"`) {
		t.Fatalf("content = %q", call.Params.Content)
	}

	payload := `{"sn":17,"type":"interaction/button","timestamp":1700000000,"button":{"id":"` + token + `"},` +
		`"channel":{"id":"c1","type":0},"guild":{"id":"guild"},"operator":{"id":"u1","name":"alice"},` +
		`"login":{"platform":"test","user":{"id":"bot-1"}},"message":{"id":"m1"}}`
	click, err := a.Decode(transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte(payload)}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if click.Kind != event.KindInteraction || TokenFromEvent(click) != token {
		t.Fatalf("decoded = %+v", click)
	}
	res, err := r.Route(engine.NewContext(context.Background(), click, nil))
	if err != nil || !res.Handled || got != "satori-value" {
		t.Fatalf("Route = %+v, %v, got=%q", res, err, got)
	}
}
