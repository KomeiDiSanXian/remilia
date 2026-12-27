package qq

import (
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeQQInbound827(t *testing.T, a *Adapter, receipt, eventType, outerID string, payload []byte) event.Event {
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

// #827：官方 MESSAGE_REACTION_* 使用 emoji{id,type} / target{id,type} 嵌套结构。
func TestQQDecodeOfficialReactionShape827(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	payload := []byte(`{"op":0,"id":"evt-react","t":"MESSAGE_REACTION_ADD","d":{` +
		`"user_id":"u1","channel_id":"c1","guild_id":"g1",` +
		`"target":{"id":"m1","type":0},"emoji":{"id":"277","type":1}}}`)
	ev, err := a.Decode(transport.Delivery{Receipt: "r-react", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode reaction: %v", err)
	}
	if ev.Kind != event.KindReaction || ev.ReactionRemove || ev.NativeID != "m1" ||
		ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" || ev.Sender.ID != "u1" {
		t.Fatalf("reaction event = %+v", ev)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentFace || ev.Segments[0].FaceID != "277" {
		t.Fatalf("reaction segments = %+v, want face 277", ev.Segments)
	}

	removePayload := []byte(`{"op":0,"id":"evt-react","t":"MESSAGE_REACTION_REMOVE","d":{` +
		`"user_id":"u1","channel_id":"c1","guild_id":"g1",` +
		`"target":{"id":"m1","type":0},"emoji":{"id":"😀","type":2}}}`)
	removed, err := a.Decode(transport.Delivery{Receipt: "r-react-rm", Raw: transport.RawEvent{Payload: removePayload}})
	if err != nil {
		t.Fatalf("Decode reaction remove: %v", err)
	}
	if removed.Kind != event.KindReaction || !removed.ReactionRemove || removed.NativeID != "m1" ||
		len(removed.Segments) != 1 || removed.Segments[0].Type != event.SegmentText || removed.Segments[0].Text != "😀" {
		t.Fatalf("reaction remove = %+v", removed)
	}

	// 旧扁平结构保持兼容（由 conformance #369 覆盖），这里确认 base ID 优先级。
	legacy := decodeQQInbound827(t, a, "r-legacy", "MESSAGE_REACTION_ADD", "evt-legacy", []byte(`{
		"timestamp":1700000000,"user_id":"u1","channel_id":"c1","guild_id":"g1",
		"message_id":"m-legacy","emoji_id":"e1","emoji_name":"👍","type":2}`))
	if legacy.NativeID != "m-legacy" || len(legacy.Segments) != 1 || legacy.Segments[0].Text != "👍" {
		t.Fatalf("legacy reaction = %+v", legacy)
	}
}

// #827：群消息 mentions 数组驱动 Caps/DirectedAtBot，scope=all 与 <@all>
// 产生 SegmentMentionAll；正文不残留 mention token。
func TestQQGroupMentionsAndAll827(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	ev := decodeQQInbound827(t, a, "r-mentions", "GROUP_MESSAGE_CREATE", "evt-mentions", []byte(`{
		"id":"m1","content":"hi <@u2> <@u3> <@all>","timestamp":"2026-12-19T00:00:00Z",
		"group_openid":"g1","author":{"member_openid":"u1","member_nickname":"Alice","member_role":"owner"},
		"mentions":[
			{"id":"u2","member_openid":"u2","username":"Bob","member_nickname":"Bobby","member_role":"admin","scope":"single"},
			{"id":"u3","member_openid":"u3","username":"Carol","member_role":"member","is_you":true,"bot":true,"scope":"single"},
			{"scope":"all"}
		]}`))
	if !ev.Caps.MentionAware || !ev.Caps.DirectedAtBot {
		t.Fatalf("caps = %+v, want MentionAware + DirectedAtBot", ev.Caps)
	}
	if len(ev.Caps.Mentions) != 3 {
		t.Fatalf("mentions = %+v, want 3", ev.Caps.Mentions)
	}
	if ev.Caps.Mentions[0].ID != "u2" || ev.Caps.Mentions[0].DisplayName != "Bobby" ||
		ev.Caps.Mentions[0].GroupRole != event.GroupRoleAdmin || ev.Caps.Mentions[0].IsSelf {
		t.Fatalf("mention[0] = %+v", ev.Caps.Mentions[0])
	}
	if ev.Caps.Mentions[1].ID != "u3" || !ev.Caps.Mentions[1].IsSelf || !ev.Caps.Mentions[1].IsBot ||
		ev.Caps.Mentions[1].GroupRole != event.GroupRoleMember {
		t.Fatalf("mention[1] = %+v", ev.Caps.Mentions[1])
	}
	if ev.Caps.Mentions[2].ID != "all" {
		t.Fatalf("mention[2] = %+v, want all marker", ev.Caps.Mentions[2])
	}
	if !hasMentionAllSegment(ev.Segments) {
		t.Fatalf("segments = %+v, want SegmentMentionAll", ev.Segments)
	}
	if text := event.Content(ev); strings.Contains(text, "<@") {
		t.Fatalf("content still carries mention token: %q", text)
	}
}

// #827：出站 mention/@全体成员使用文档新格式。
func TestQQOutboundMentionFormat827(t *testing.T) {
	got := textOf([]event.Segment{
		{Type: event.SegmentMention, UserID: "u2"},
		{Type: event.SegmentText, Text: " hello "},
		{Type: event.SegmentMentionAll},
	})
	if got != `<qqbot-at-user id="u2" /> hello <qqbot-at-everyone />` {
		t.Fatalf("textOf = %q", got)
	}
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r", "m1", "", time.Minute)
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r",
		Chat:    event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentMention, UserID: "u2"},
			{Type: event.SegmentText, Text: " hi"},
			{Type: event.SegmentMentionAll},
		}},
	})
	if err != nil {
		t.Fatalf("Encode mention: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Params["content"] != `<qqbot-at-user id="u2" /> hi<qqbot-at-everyone />` {
		t.Fatalf("content = %v", call.Params["content"])
	}
}

// #827：附件按 content_type 映射 Image/Video/Audio/File；作者与群 union/
// avatar 等文档字段写入 Event。
func TestQQAttachmentTypesAndIdentityFields827(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	ev := decodeQQInbound827(t, a, "r-att", "GROUP_AT_MESSAGE_CREATE", "evt-att", []byte(`{
		"id":"m1","content":" media ","timestamp":"2026-12-19T00:00:00Z",
		"group_openid":"g1","union_group_openid":"ug1",
		"author":{"member_openid":"u1","member_nickname":"Alice","member_role":"admin","avatar":"https://avatar","union_openid":"un1"},
		"attachments":[
			{"content_type":"image/png","url":"https://img","filename":"a.png","size":10},
			{"content_type":"video/mp4","url":"https://vid","filename":"a.mp4","size":20},
			{"content_type":"voice","url":"https://voice","filename":"a.silk","size":30,"voice_wav_url":"https://wav","asr_refer_text":"hello"},
			{"content_type":"application/octet-stream","url":"https://file","filename":"a.bin","size":40}
		]}`))
	if ev.Sender.ID != "u1" || ev.Sender.DisplayName != "Alice" || ev.Sender.AvatarURL != "https://avatar" ||
		ev.Sender.UnionID != "un1" || ev.Sender.GroupRole != event.GroupRoleAdmin || ev.Chat.UnionID != "ug1" {
		t.Fatalf("identity fields = sender %+v chat %+v", ev.Sender, ev.Chat)
	}
	var media []event.Segment
	for _, seg := range ev.Segments {
		if seg.Type != event.SegmentText {
			media = append(media, seg)
		}
	}
	if len(media) != 4 ||
		media[0].Type != event.SegmentImage || media[1].Type != event.SegmentVideo ||
		media[2].Type != event.SegmentAudio || media[3].Type != event.SegmentFile {
		t.Fatalf("media segments = %+v", media)
	}
	if media[1].MIME != "video/mp4" || media[2].MIME != "voice" {
		t.Fatalf("MIME mapping = %+v", media)
	}
	var wav, asr string
	if raw := media[2].Extra["voice_wav_url"]; len(raw) > 0 {
		_ = jsonx.Unmarshal(raw, &wav)
	}
	if raw := media[2].Extra["asr_refer_text"]; len(raw) > 0 {
		_ = jsonx.Unmarshal(raw, &asr)
	}
	if wav != "https://wav" || asr != "hello" {
		t.Fatalf("audio extra = %v", media[2].Extra)
	}
}

// #827：新增/变更事件分类与字段映射。
func TestQQNewEventClassification827(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	cases := []struct {
		name      string
		eventType string
		payload   string
		wantKind  event.Kind
		wantChat  string
		check     func(*testing.T, event.Event)
	}{
		{
			name: "C2C_MSG_RECEIVE", eventType: "C2C_MSG_RECEIVE",
			payload: `{"openid":"u1","timestamp":1700000000}`, wantKind: event.KindMsgPermission, wantChat: "u1",
			check: func(t *testing.T, ev event.Event) {
				if !ev.Chat.IsDM || ev.Sender.ID != "u1" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "GROUP_BOT_PROACTIVE_MSG_CHANGE", eventType: "GROUP_BOT_PROACTIVE_MSG_CHANGE",
			payload:  `{"timestamp":1700000000,"group_openid":"g1","op_member_openid":"u1","allow_proactive_msg":false,"previous_allow_proactive_msg":true}`,
			wantKind: event.KindMsgPermission, wantChat: "g1",
			check: func(t *testing.T, ev event.Event) {
				if !ev.Chat.IsGroup || ev.Sender.ID != "u1" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "GROUP_BOT_RECV_SCOPE_CHANGE", eventType: "GROUP_BOT_RECV_SCOPE_CHANGE",
			payload:  `{"timestamp":1700000000,"group_openid":"g1","op_member_openid":"u1","recv_msg_setting":"all"}`,
			wantKind: event.KindMsgPermission, wantChat: "g1",
		},
		{
			name: "GROUP_BOT_PERMISSION_CHANGE", eventType: "GROUP_BOT_PERMISSION_CHANGE",
			payload:  `{"timestamp":1700000000,"group_openid":"g1","op_member_openid":"u1","changes":[{"permission":"at_all_members","enabled":true}]}`,
			wantKind: event.KindMsgPermission, wantChat: "g1",
		},
		{
			name: "GROUP_MEMBER_ROLE_CHANGE", eventType: "GROUP_MEMBER_ROLE_CHANGE",
			payload:  `{"timestamp":1700000000,"group_openid":"g1","member_openid":"u2","op_member_openid":"u1","member_role":"admin","previous_member_role":"member"}`,
			wantKind: event.KindMemberUpdate, wantChat: "g1",
			check: func(t *testing.T, ev event.Event) {
				if ev.Sender.ID != "u2" || ev.Sender.GroupRole != event.GroupRoleAdmin || ev.OccurredAt.Unix() != 1700000000 {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "GROUP_JOIN_REQUEST", eventType: "GROUP_JOIN_REQUEST",
			payload:  `{"group_openid":"g1","join_request_id":"req-1","member_openid":"u3","username":"Alice","union_openid":"un3","apply_at":"2026-08-05T14:19:09+08:00"}`,
			wantKind: event.KindRequest, wantChat: "g1",
			check: func(t *testing.T, ev event.Event) {
				if ev.Sender.ID != "u3" || ev.Sender.DisplayName != "Alice" || ev.Sender.UnionID != "un3" ||
					ev.OccurredAt.Format(time.RFC3339) != "2026-08-05T14:19:09+08:00" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "GUILD_CREATE", eventType: "GUILD_CREATE",
			payload:  `{"id":"guild-1","name":"Guild","owner_id":"owner-1","timestamp":1700000000}`,
			wantKind: event.KindGuildChange, wantChat: "guild-1",
			check: func(t *testing.T, ev event.Event) {
				if ev.Chat.Name != "Guild" || ev.Sender.ID != "owner-1" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "CHANNEL_CREATE", eventType: "CHANNEL_CREATE",
			payload:  `{"id":"chan-1","guild_id":"guild-1","name":"general","type":0,"timestamp":1700000000}`,
			wantKind: event.KindChannelChange, wantChat: "chan-1",
			check: func(t *testing.T, ev event.Event) {
				if ev.Chat.ParentID != "guild-1" || ev.Chat.Name != "general" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name: "MESSAGE_AUDIT_PASS", eventType: "MESSAGE_AUDIT_PASS",
			payload:  `{"audit_id":"a1","message_id":"m1","channel_id":"c1","guild_id":"g1","timestamp":1700000000}`,
			wantKind: event.KindMessageAudit, wantChat: "c1",
			check: func(t *testing.T, ev event.Event) {
				if ev.NativeID != "m1" || ev.Chat.ParentID != "g1" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := decodeQQInbound827(t, a, "r-"+tc.name, tc.eventType, "evt-"+tc.name, []byte(tc.payload))
			if ev.Kind != tc.wantKind || ev.Chat.ID != tc.wantChat {
				t.Fatalf("kind/chat = %s/%q, want %s/%q (event=%+v)", ev.Kind, ev.Chat.ID, tc.wantKind, tc.wantChat, ev)
			}
			if tc.check != nil {
				tc.check(t, ev)
			}
		})
	}
}
