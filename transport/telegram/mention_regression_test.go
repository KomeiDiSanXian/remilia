package telegram

import (
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestTelegramUsernameMentionIsNotUserIDAndDoesNotEmitItAsTarget 回归 #373：
// Telegram 的 mention 实体只有 @username，不能暴露成 user_id，也不能把
// 非数值目标编码进 restrictChatMember/banChatMember；text_mention 与数值 ID 保持可用。
func TestTelegramUsernameMentionIsNotUserIDAndDoesNotEmitItAsTarget(t *testing.T) {
	api := &fakeAPI{}
	a, _ := newAdapter(t, api)
	a.botUsername = "bot"

	payload := []byte(`{"update_id":373,"message":{"message_id":51,"date":1700000000,"chat":{"id":-1001,"type":"supergroup"},"from":{"id":5,"first_name":"Alice"},"text":"@alice /mute 15m","entities":[{"type":"mention","offset":0,"length":6}]}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "tg:373", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode mention: %v", err)
	}
	if !ev.Caps.MentionAware || len(ev.Caps.Mentions) != 1 {
		t.Fatalf("mention caps = %+v", ev.Caps)
	}
	mention := ev.Caps.Mentions[0]
	if mention.ID == "@alice" {
		t.Fatalf("username mention exposed raw @alice as user ID: %+v", mention)
	}
	if mention.ID != "" {
		t.Fatalf("username mention ID = %q, want empty without numeric lookup", mention.ID)
	}
	if mention.DisplayName != "@alice" {
		t.Fatalf("username mention DisplayName = %q, want @alice", mention.DisplayName)
	}

	numericPayload := []byte(`{"update_id":374,"message":{"message_id":52,"date":1700000000,"chat":{"id":-1001,"type":"supergroup"},"from":{"id":5,"first_name":"Alice"},"text":"@alice hi","entities":[{"type":"text_mention","offset":0,"length":6,"user":{"id":123,"username":"alice","first_name":"Alice"}}]}}`)
	numericEv, err := a.Decode(transport.Delivery{Receipt: "tg:374", Raw: transport.RawEvent{Payload: numericPayload}})
	if err != nil {
		t.Fatalf("Decode text_mention: %v", err)
	}
	if len(numericEv.Caps.Mentions) != 1 || numericEv.Caps.Mentions[0].ID != "123" || numericEv.Caps.Mentions[0].DisplayName == "" {
		t.Fatalf("text_mention caps = %+v", numericEv.Caps.Mentions)
	}

	for _, action := range []effect.Action{effect.ActionMute, effect.ActionKick} {
		for _, target := range []string{"@alice", "alice", "0", "-5"} {
			_, err := a.Encode(effect.Effect{
				Action:  action,
				Chat:    event.Chat{ID: "-1001", IsGroup: true},
				Target:  target,
				Message: effect.Message{Duration: time.Minute},
			})
			if err == nil || !errors.Is(err, ErrInvalidTarget) {
				t.Fatalf("%s target %q err = %v, want ErrInvalidTarget", action, target, err)
			}
		}
	}

	muteCmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionMute,
		Chat:    event.Chat{ID: "-1001", IsGroup: true},
		Target:  "42",
		Message: effect.Message{Duration: time.Minute},
	})
	if err != nil {
		t.Fatalf("Encode numeric mute: %v", err)
	}
	var muteCall struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(muteCmd.Payload, &muteCall); err != nil {
		t.Fatalf("decode numeric mute: %v", err)
	}
	if muteCall.Method != "restrictChatMember" || muteCall.Params["user_id"] != "42" {
		t.Fatalf("numeric mute = %+v", muteCall)
	}

	kickCmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionKick,
		Chat:    event.Chat{ID: "-1001", IsGroup: true},
		Target:  "42",
		Message: effect.Message{Ban: true},
	})
	if err != nil {
		t.Fatalf("Encode numeric kick: %v", err)
	}
	var kickCall struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := jsonx.Unmarshal(kickCmd.Payload, &kickCall); err != nil {
		t.Fatalf("decode numeric kick: %v", err)
	}
	if kickCall.Method != "banChatMember" || kickCall.Params["user_id"] != "42" {
		t.Fatalf("numeric kick = %+v", kickCall)
	}
}
