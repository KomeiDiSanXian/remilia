package qq

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeQQChannelDelivery825(t *testing.T, a *Adapter, receipt, eventType, outerID string, payload []byte) event.Event {
	t.Helper()
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw: transport.RawEvent{
			Payload: payload,
			Headers: map[string]string{"t": eventType, "id": outerID},
		},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

// #825：频道消息回复必须携带 msg_id 被动标记，不能再编码为主动消息。
func TestQQChannelPassiveReply825(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	ev := decodeQQChannelDelivery825(t, a, "r-channel", "AT_MESSAGE_CREATE", "evt-channel", []byte(`{
		"id":"msg-channel","content":"hi","timestamp":"2026-12-19T00:00:00Z",
		"channel_id":"c1","guild_id":"g1","author":{"id":"u1"}}`))
	if ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" {
		t.Fatalf("channel event chat = %+v", ev.Chat)
	}
	chat := event.Chat{ID: "c1", ParentID: "g1"}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r-channel",
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode channel reply: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Method != http.MethodPost || call.Path != "/channels/c1/messages" {
		t.Fatalf("channel reply call = %s %s", call.Method, call.Path)
	}
	if call.Params["msg_id"] != "msg-channel" {
		t.Fatalf("channel reply params = %+v, want msg_id=msg-channel", call.Params)
	}
	if _, ok := call.Params["event_id"]; ok {
		t.Fatalf("channel reply must not carry event_id: %+v", call.Params)
	}
	if _, ok := call.Params["msg_seq"]; ok {
		t.Fatalf("channel reply must not invent msg_seq: %+v", call.Params)
	}

	// 无 ReplyTo 的频道主动消息不需要 ticket。
	active, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "active"}}},
	})
	if err != nil {
		t.Fatalf("Encode channel active: %v", err)
	}
	activeCall := decodeQQCommand(t, active)
	if _, ok := activeCall.Params["msg_id"]; ok {
		t.Fatalf("channel active message carries msg_id: %+v", activeCall.Params)
	}

	// 过期 ticket 返回契约错误。
	now = now.Add(passiveTTL + time.Second)
	if _, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r-channel",
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "late"}}},
	}); !errors.Is(err, effect.ErrReplyWindowExpired) {
		t.Fatalf("expired channel reply err = %v, want ErrReplyWindowExpired", err)
	}
}

// #825：频道私信发送/撤回必须使用 /dms/{guild_id}/messages 接口。
func TestQQDirectMessageSendDelete825(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	ev := decodeQQChannelDelivery825(t, a, "r-dm", "DIRECT_MESSAGE_CREATE", "evt-dm", []byte(`{
		"id":"msg-dm","content":"hi","timestamp":"2026-12-19T00:00:00Z",
		"channel_id":"c2","guild_id":"g2","author":{"id":"u1"}}`))
	if !ev.Chat.IsDM || ev.Chat.ID != "c2" || ev.Chat.ParentID != "g2" {
		t.Fatalf("dm event chat = %+v", ev.Chat)
	}
	chat := event.Chat{ID: "c2", ParentID: "g2", IsDM: true}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r-dm",
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "pong"}}},
	})
	if err != nil {
		t.Fatalf("Encode dm reply: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Method != http.MethodPost || call.Path != "/dms/g2/messages" || call.Params["msg_id"] != "msg-dm" {
		t.Fatalf("dm reply call = %s %s params=%+v", call.Method, call.Path, call.Params)
	}

	active, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "active"}}},
	})
	if err != nil {
		t.Fatalf("Encode dm active: %v", err)
	}
	activeCall := decodeQQCommand(t, active)
	if activeCall.Path != "/dms/g2/messages" {
		t.Fatalf("dm active path = %q", activeCall.Path)
	}
	if _, ok := activeCall.Params["msg_id"]; ok {
		t.Fatalf("dm active carries msg_id: %+v", activeCall.Params)
	}

	del, err := a.Encode(effect.Effect{
		Action:  effect.ActionDelete,
		Chat:    chat,
		Message: effect.Message{MessageID: "msg-dm"},
	})
	if err != nil {
		t.Fatalf("Encode dm delete: %v", err)
	}
	delCall := decodeQQCommand(t, del)
	if delCall.Method != http.MethodDelete || delCall.Path != "/dms/g2/messages/msg-dm" {
		t.Fatalf("dm delete call = %s %s", delCall.Method, delCall.Path)
	}

	// 普通文字子频道仍走 /channels/{channel_id}/messages。
	channelChat := event.Chat{ID: "c1", ParentID: "g1"}
	channelDel, err := a.Encode(effect.Effect{
		Action:  effect.ActionDelete,
		Chat:    channelChat,
		Message: effect.Message{MessageID: "msg-ch"},
	})
	if err != nil {
		t.Fatalf("Encode channel delete: %v", err)
	}
	channelDelCall := decodeQQCommand(t, channelDel)
	if channelDelCall.Method != http.MethodDelete || channelDelCall.Path != "/channels/c1/messages/msg-ch" {
		t.Fatalf("channel delete call = %s %s", channelDelCall.Method, channelDelCall.Path)
	}
}

// #825：频道事件（成员/表情表态等）记录外层 event_id ticket 并可被动回复；
// webhook header 与 WS 完整 envelope 路径行为一致。
func TestQQGuildEventPassiveReply825(t *testing.T) {
	eventTypes := []string{
		"GUILD_MEMBER_ADD",
		"GUILD_MEMBER_UPDATE",
		"GUILD_MEMBER_REMOVE",
		"MESSAGE_REACTION_ADD",
		"MESSAGE_REACTION_REMOVE",
		"FORUM_THREAD_CREATE",
	}
	for _, eventType := range eventTypes {
		t.Run("webhook/"+eventType, func(t *testing.T) {
			a, _ := newAdapter(t, &fakeQQ{})
			decodeQQChannelDelivery825(t, a, "r-event", eventType, "evt-outer", []byte(`{
				"id":"m1","channel_id":"c1","guild_id":"g1","user_id":"u1","timestamp":1700000000}`))
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: "r-event",
				Chat:    event.Chat{ID: "c1", ParentID: "g1"},
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ack"}}},
			})
			if err != nil {
				t.Fatalf("Encode event reply: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Method != http.MethodPost || call.Path != "/channels/c1/messages" ||
				call.Params["event_id"] != "evt-outer" {
				t.Fatalf("event reply = %s %s params=%+v", call.Method, call.Path, call.Params)
			}
			if _, ok := call.Params["msg_id"]; ok {
				t.Fatalf("event reply also carries msg_id: %+v", call.Params)
			}
		})
	}

	t.Run("ws/complete-envelope", func(t *testing.T) {
		a, _ := newAdapter(t, &fakeQQ{})
		payload := []byte(`{"op":0,"id":"evt-ws","t":"MESSAGE_REACTION_ADD","d":{` +
			`"id":"m1","channel_id":"c1","guild_id":"g1","user_id":"u1"}}`)
		if _, err := a.Decode(transport.Delivery{Receipt: "r-ws", Raw: transport.RawEvent{Payload: payload}}); err != nil {
			t.Fatalf("Decode ws event: %v", err)
		}
		cmd, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "r-ws",
			Chat:    event.Chat{ID: "c1", ParentID: "g1"},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ack"}}},
		})
		if err != nil {
			t.Fatalf("Encode ws event reply: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		if call.Params["event_id"] != "evt-ws" {
			t.Fatalf("ws event reply params = %+v, want event_id=evt-ws", call.Params)
		}
	})
}

// #825：C2C/群聊文档支持 event_id 被动回复的事件也记录外层 event_id。
func TestQQGroupC2CEventTicket825(t *testing.T) {
	t.Run("c2c", func(t *testing.T) {
		a, _ := newAdapter(t, &fakeQQ{})
		for _, eventType := range []string{"C2C_MSG_RECEIVE", "FRIEND_ADD"} {
			receipt := "r-" + eventType
			decodeQQChannelDelivery825(t, a, receipt, eventType, "evt-"+eventType, []byte(`{
				"openid":"u1","timestamp":1700000000,"author":{"union_openid":"un1"}}`))
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: receipt,
				Chat:    event.Chat{ID: "u1", IsDM: true},
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "ack"}}},
			})
			if err != nil {
				t.Fatalf("Encode %s reply: %v", eventType, err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Path != "/v2/users/u1/messages" || call.Params["event_id"] != "evt-"+eventType {
				t.Fatalf("%s reply = %s params=%+v", eventType, call.Path, call.Params)
			}
		}
	})
	t.Run("group", func(t *testing.T) {
		a, _ := newAdapter(t, &fakeQQ{})
		decodeQQChannelDelivery825(t, a, "r-group-add", "GROUP_ADD_ROBOT", "evt-group-add", []byte(`{
			"group_openid":"g1","op_member_openid":"u1","timestamp":1700000000}`))
		cmd, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "r-group-add",
			Chat:    event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "welcome"}}},
		})
		if err != nil {
			t.Fatalf("Encode group add reply: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		if call.Path != "/v2/groups/g1/messages" || call.Params["event_id"] != "evt-group-add" {
			t.Fatalf("group add reply = %s params=%+v", call.Path, call.Params)
		}
	})
}
