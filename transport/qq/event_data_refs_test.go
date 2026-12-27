package qq

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeQQEventData861(t *testing.T, eventType, payload string) event.Event {
	t.Helper()
	ev, err := parityQQAdapter().Decode(transport.Delivery{
		Receipt: "r-event-data-861",
		Raw: transport.RawEvent{
			Payload: []byte(payload),
			Headers: map[string]string{"t": eventType, "id": "evt-event-data-861"},
		},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

// #861：白名单事件原始字段完整保留在 Refs[qq:event_data] 中且通用字段不变。
func TestQQEventDataRefsFields861(t *testing.T) {
	cases := []struct {
		eventType string
		payload   string
		check     func(t *testing.T, ev event.Event, raw map[string]any)
	}{
		{
			eventType: "GROUP_MEMBER_ROLE_CHANGE",
			payload: `{
				"timestamp":1796119332,"group_openid":"g1","member_openid":"u1","op_member_openid":"op1",
				"member_role":"admin","previous_member_role":"member",
				"admin_permissions":[{"permission":"remove_member","group_authorized":true}]
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindMemberUpdate || ev.Chat.ID != "g1" || ev.Sender.GroupRole != event.GroupRoleAdmin ||
					ev.Sender.ID != "u1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["previous_member_role"] != "member" || raw["member_role"] != "admin" {
					t.Fatalf("raw = %+v", raw)
				}
				perms, ok := raw["admin_permissions"].([]any)
				if !ok || len(perms) != 1 {
					t.Fatalf("admin_permissions = %+v", raw["admin_permissions"])
				}
				first := perms[0].(map[string]any)
				if first["permission"] != "remove_member" || first["group_authorized"] != true {
					t.Fatalf("permission = %+v", first)
				}
			},
		},
		{
			eventType: "GROUP_JOIN_REQUEST",
			payload: `{
				"group_openid":"g1","join_request_id":"jr-1","risk_tips":"风险提示","union_openid":"un1",
				"member_openid":"u1","username":"小明","apply_at":"2026-12-01T10:00:00+08:00",
				"apply_source":"invited","invited_by":"inviter","bot":false,
				"verify_info":{"method":"review_qa","verify_message":"问题","review_qa":[{"question":"q","answer":"a"}]},
				"auto_approved":{"strategy_id":"st1"}
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindRequest || ev.Chat.ID != "g1" || ev.Sender.ID != "u1" ||
					ev.OccurredAt.Format("2006-01-02") != "2026-12-01" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["join_request_id"] != "jr-1" || raw["risk_tips"] != "风险提示" ||
					raw["apply_source"] != "invited" || raw["invited_by"] != "inviter" || raw["bot"] != false {
					t.Fatalf("raw = %+v", raw)
				}
				verify, _ := raw["verify_info"].(map[string]any)
				qa, _ := verify["review_qa"].([]any)
				if verify["method"] != "review_qa" || len(qa) != 1 || qa[0].(map[string]any)["question"] != "q" {
					t.Fatalf("verify_info = %+v", verify)
				}
				auto, _ := raw["auto_approved"].(map[string]any)
				if auto["strategy_id"] != "st1" {
					t.Fatalf("auto_approved = %+v", raw["auto_approved"])
				}
			},
		},
		{
			eventType: "FRIEND_ADD",
			payload: `{
				"openid":"u1","timestamp":1784570523,"scene":1001,"scene_param":"SECRET-SCENE-861",
				"short_code":"short1","author":{"union_openid":"un1"}
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindFriendAdded || ev.Chat.ID != "u1" || !ev.Chat.IsDM || ev.Sender.UnionID != "un1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["scene"] != float64(1001) || raw["scene_param"] != "SECRET-SCENE-861" || raw["short_code"] != "short1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "FRIEND_DEL",
			payload:   `{"openid":"u1","timestamp":1784570524,"author":{"union_openid":"un1"}}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindFriendRemoved || ev.Chat.ID != "u1" || ev.Sender.UnionID != "un1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["openid"] != "u1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "GROUP_BOT_PERMISSION_CHANGE",
			payload: `{
				"timestamp":1796119332,"group_openid":"g1","bot_openid":"b1","op_member_openid":"op1",
				"changes":[{"permission":"remove_member","enabled":true},{"permission":"at_all_members","enabled":false}]
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindMsgPermission || ev.Chat.ID != "g1" {
					t.Fatalf("event = %+v", ev)
				}
				changes, _ := raw["changes"].([]any)
				if raw["bot_openid"] != "b1" || len(changes) != 2 || changes[0].(map[string]any)["enabled"] != true {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "GROUP_BOT_PROACTIVE_MSG_CHANGE",
			payload: `{
				"timestamp":1796119332,"group_openid":"g1","bot_openid":"b1","op_member_openid":"op1",
				"allow_proactive_msg":false,"previous_allow_proactive_msg":true
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["allow_proactive_msg"] != false || raw["previous_allow_proactive_msg"] != true ||
					raw["bot_openid"] != "b1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "GROUP_BOT_RECV_SCOPE_CHANGE",
			payload: `{
				"timestamp":1796119332,"group_openid":"g1","bot_openid":"b1","op_member_openid":"op1",
				"recv_msg_setting":"all","previous_recv_msg_setting":"only_mention"
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["recv_msg_setting"] != "all" || raw["previous_recv_msg_setting"] != "only_mention" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "SUBSCRIBE_MESSAGE_STATUS",
			payload: `{
				"group_openid":"g1","openid":"u1",
				"result":[{"template_id":23,"custom_template_id":"ct1","op":1,"subscribe_id":"sub1","subscribe_ts":1784570617,"update_ts":1784570618}]
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindNotice || ev.Chat.ID != "g1" {
					t.Fatalf("event = %+v", ev)
				}
				res, _ := raw["result"].([]any)
				first, _ := res[0].(map[string]any)
				if len(res) != 1 || first["template_id"] != float64(23) || first["subscribe_id"] != "sub1" ||
					first["op"] != float64(1) {
					t.Fatalf("result = %+v", raw["result"])
				}
			},
		},
		{
			eventType: "GUILD_CREATE",
			payload: `{
				"id":"g1","name":"频道","icon":"https://e/icon.png","owner_id":"o1","member_count":10,
				"max_members":100,"description":"介绍","joined_at":"2026-01-01T00:00:00+08:00","op_user_id":"op1"
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindGuildChange || ev.Chat.ID != "g1" || ev.Chat.Name != "频道" || ev.Sender.ID != "op1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["icon"] != "https://e/icon.png" || raw["owner_id"] != "o1" ||
					raw["member_count"] != float64(10) || raw["description"] != "介绍" ||
					raw["joined_at"] != "2026-01-01T00:00:00+08:00" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "CHANNEL_UPDATE",
			payload: `{
				"id":"c1","guild_id":"g1","name":"子频道","type":0,"sub_type":1,"position":2,
				"owner_id":"o1","op_user_id":"op1"
			}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindChannelChange || ev.Chat.ID != "c1" || ev.Chat.ParentID != "g1" ||
					ev.Chat.Name != "子频道" || ev.Sender.ID != "op1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["type"] != float64(0) || raw["sub_type"] != float64(1) || raw["position"] != float64(2) ||
					raw["owner_id"] != "o1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "GUILD_DELETE",
			payload:   `{"id":"g1","name":"解散","owner_id":"o1","op_user_id":"op1"}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["owner_id"] != "o1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "CHANNEL_DELETE",
			payload:   `{"id":"c1","guild_id":"g1","name":"删","owner_id":"o1"}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["owner_id"] != "o1" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "GUILD_UPDATE",
			payload:   `{"id":"g1","name":"改","member_count":5}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["member_count"] != float64(5) {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "CHANNEL_CREATE",
			payload:   `{"id":"c1","guild_id":"g1","name":"新","type":4}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if raw["type"] != float64(4) {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "MESSAGE_AUDIT_REJECT",
			payload:   `{"audit_id":"a1","message_id":"m1","channel_id":"c1","guild_id":"g1","reason":"bad"}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.Kind != event.KindMessageAudit || ev.NativeID != "m1" || ev.Chat.ID != "c1" {
					t.Fatalf("event = %+v", ev)
				}
				if raw["audit_id"] != "a1" || raw["reason"] != "bad" {
					t.Fatalf("raw = %+v", raw)
				}
			},
		},
		{
			eventType: "MESSAGE_AUDIT_PASS",
			payload:   `{"audit_id":"a2","message_id":"m2","channel_id":"c1","guild_id":"g1"}`,
			check: func(t *testing.T, ev event.Event, raw map[string]any) {
				if ev.NativeID != "m2" || raw["audit_id"] != "a2" {
					t.Fatalf("event=%+v raw=%+v", ev, raw)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.eventType, func(t *testing.T) {
			ev := decodeQQEventData861(t, tc.eventType, tc.payload)
			rawJSON, ok := ev.Refs[RefEventData]
			if !ok {
				t.Fatalf("missing %s ref: %+v", RefEventData, ev.Refs)
			}
			var raw map[string]any
			if err := jsonx.Unmarshal(rawJSON, &raw); err != nil {
				t.Fatalf("raw data %s: %v", rawJSON, err)
			}
			tc.check(t, ev, raw)
			// 同一 payload 重复 Decode 稳定。
			ev2 := decodeQQEventData861(t, tc.eventType, tc.payload)
			if string(ev.Refs[RefEventData]) != string(ev2.Refs[RefEventData]) {
				t.Fatalf("unstable refs:\n%s\n%s", ev.Refs[RefEventData], ev2.Refs[RefEventData])
			}
		})
	}
}

// #861：消息/互动/未知事件不写 event_data；null/空 d 不写。
func TestQQEventDataRefsExcluded861(t *testing.T) {
	excluded := []struct {
		eventType string
		payload   string
	}{
		{"C2C_MESSAGE_CREATE", `{"id":"m1","author":{"user_openid":"u1"},"content":"hi","timestamp":"2026-07-21T10:00:00+08:00"}`},
		{"GROUP_AT_MESSAGE_CREATE", `{"id":"m2","group_openid":"g1","author":{"member_openid":"u1"},"content":"hi","timestamp":"2026-07-21T10:00:00+08:00"}`},
		{"AT_MESSAGE_CREATE", `{"id":"m3","channel_id":"c1","guild_id":"g1","author":{"id":"u1"},"content":"hi","timestamp":"2026-07-21T10:00:00+08:00"}`},
		{"DIRECT_MESSAGE_CREATE", `{"id":"m4","channel_id":"c2","guild_id":"g2","author":{"id":"u1"},"content":"hi","timestamp":"2026-07-21T10:00:00+08:00"}`},
		{"INTERACTION_CREATE", `{"id":"i1","type":11,"scene":"c2c","user_openid":"u1","data":{"type":11,"resolved":{"button_data":"ok"}},"timestamp":"2026-07-21T10:00:00+08:00"}`},
		{"UNKNOWN_EVENT", `{"id":"x1","foo":"bar"}`},
	}
	for _, tc := range excluded {
		t.Run(tc.eventType, func(t *testing.T) {
			ev := decodeQQEventData861(t, tc.eventType, tc.payload)
			if _, ok := ev.Refs[RefEventData]; ok {
				t.Fatalf("%s should not write %s: %+v", tc.eventType, RefEventData, ev.Refs)
			}
		})
	}
	// null/空对象 d 不写。
	adapter := parityQQAdapter()
	for _, payload := range []string{"null", `{}`} {
		ev, err := adapter.Decode(transport.Delivery{
			Receipt: "r-null-861",
			Raw: transport.RawEvent{
				Payload: []byte(payload),
				Headers: map[string]string{"t": "GUILD_UPDATE", "id": "evt-null"},
			},
		})
		if err != nil {
			t.Fatalf("Decode(%s): %v", payload, err)
		}
		if ev.Refs != nil {
			if _, ok := ev.Refs[RefEventData]; ok {
				t.Fatalf("payload %q should not write refs: %+v", payload, ev.Refs)
			}
		}
	}
}

// #861：DLQ 脱敏剥离 Refs，qq:event_data 中原文不泄漏。
func TestQQEventDataRefsDLQRedaction861(t *testing.T) {
	ev := decodeQQEventData861(t, "FRIEND_ADD", `{
		"openid":"u1","timestamp":1784570523,"scene":1001,"scene_param":"SECRET-SCENE-861"
	}`)
	if !strings.Contains(string(ev.Refs[RefEventData]), "SECRET-SCENE-861") {
		t.Fatalf("event_data = %s", ev.Refs[RefEventData])
	}
	redacted := dlq.RedactEvent(ev)
	if redacted.Refs != nil {
		t.Fatalf("redacted refs = %+v, want nil", redacted.Refs)
	}
	raw, err := jsonx.Marshal(redacted)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "SECRET-SCENE-861") {
		t.Fatalf("redacted event leaked scene_param: %s", raw)
	}
}
