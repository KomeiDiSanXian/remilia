package qq

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func decodeQQRefs849(t *testing.T, eventType, payload string) event.Event {
	t.Helper()
	ev, err := parityQQAdapter().Decode(transport.Delivery{
		Receipt: "r-refs-849",
		Raw: transport.RawEvent{
			Payload: []byte(payload),
			Headers: map[string]string{"t": eventType, "id": "evt-refs-849"},
		},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

// #849：ARK 卡片入站字段写入 Refs，正文/事件分类不变。
func TestQQInboundRefsARK849(t *testing.T) {
	ev := decodeQQRefs849(t, "C2C_MESSAGE_CREATE", `{
		"id":"msg-ark",
		"author":{"user_openid":"u1","username":"小华"},
		"content":"[卡片消息] 小程序",
		"message_type":3,
		"ark_data":{
			"prompt":"摘要",
			"ark_type":"miniapp",
			"ark_name":"小程序",
			"fields":{"title":"每日打卡","source":"学习助手"}
		},
		"message_scene":{"source":"default","ext":["msg_idx=REFIDX_ARK","auth_token=tok=a=b"]},
		"timestamp":"2026-07-21T10:01:00+08:00"
	}`)
	if ev.Kind != event.KindPrivateMessage || ev.Chat.ID != "u1" {
		t.Fatalf("event = %+v", ev)
	}
	var mt int
	if err := jsonx.Unmarshal(ev.Refs[RefMessageType], &mt); err != nil || mt != 3 {
		t.Fatalf("message_type ref = %s err=%v", ev.Refs[RefMessageType], err)
	}
	var ark struct {
		Prompt  string            `json:"prompt"`
		ARKType string            `json:"ark_type"`
		ARKName string            `json:"ark_name"`
		Fields  map[string]string `json:"fields"`
	}
	if err := jsonx.Unmarshal(ev.Refs[RefARKData], &ark); err != nil {
		t.Fatalf("ark_data ref %s: %v", ev.Refs[RefARKData], err)
	}
	if ark.Prompt != "摘要" || ark.ARKType != "miniapp" || ark.ARKName != "小程序" ||
		ark.Fields["title"] != "每日打卡" || ark.Fields["source"] != "学习助手" {
		t.Fatalf("ark = %+v", ark)
	}
	var source, msgIdx, auth string
	if err := jsonx.Unmarshal(ev.Refs[RefMessageSceneSource], &source); err != nil || source != "default" {
		t.Fatalf("scene source = %s err=%v", ev.Refs[RefMessageSceneSource], err)
	}
	if err := jsonx.Unmarshal(ev.Refs[RefMessageIdx], &msgIdx); err != nil || msgIdx != "REFIDX_ARK" {
		t.Fatalf("msg_idx = %s err=%v", ev.Refs[RefMessageIdx], err)
	}
	if err := jsonx.Unmarshal(ev.Refs[RefAuthToken], &auth); err != nil || auth != "tok=a=b" {
		t.Fatalf("auth_token = %s err=%v", ev.Refs[RefAuthToken], err)
	}
	if _, ok := ev.Refs[RefNudge]; ok {
		t.Fatalf("ark event should not carry nudge ref: %+v", ev.Refs)
	}
	if event.Content(ev) != "[卡片消息] 小程序" {
		t.Fatalf("content changed: %q", event.Content(ev))
	}
}

// #849：戳一戳 nudge 与 group nudge 字段保留。
func TestQQInboundRefsNudge849(t *testing.T) {
	ev := decodeQQRefs849(t, "GROUP_MESSAGE_CREATE", `{
		"id":"msg-nudge",
		"group_openid":"g1",
		"author":{"member_openid":"u1","member_nickname":"小华"},
		"content":"小华戳了戳你",
		"message_type":104,
		"nudge":{
			"from":{"id":"u1","member_openid":"u1","member_nickname":"小华","union_openid":"un1"},
			"to":{"id":"bot1","member_openid":"bot1","member_nickname":"机器人","is_you":true},
			"action":"戳一戳"
		},
		"timestamp":"2026-12-24T21:50:16+08:00"
	}`)
	var mt int
	if err := jsonx.Unmarshal(ev.Refs[RefMessageType], &mt); err != nil || mt != 104 {
		t.Fatalf("message_type = %s err=%v", ev.Refs[RefMessageType], err)
	}
	var nudge struct {
		From struct {
			ID             string `json:"id"`
			MemberOpenID   string `json:"member_openid"`
			MemberNickname string `json:"member_nickname"`
			UnionOpenID    string `json:"union_openid"`
		} `json:"from"`
		To struct {
			ID           string `json:"id"`
			MemberOpenID string `json:"member_openid"`
			IsYou        bool   `json:"is_you"`
		} `json:"to"`
		Action string `json:"action"`
	}
	if err := jsonx.Unmarshal(ev.Refs[RefNudge], &nudge); err != nil {
		t.Fatalf("nudge ref %s: %v", ev.Refs[RefNudge], err)
	}
	if nudge.From.ID != "u1" || nudge.From.MemberOpenID != "u1" || nudge.From.MemberNickname != "小华" ||
		nudge.From.UnionOpenID != "un1" || nudge.To.ID != "bot1" || nudge.To.MemberOpenID != "bot1" ||
		!nudge.To.IsYou || nudge.Action != "戳一戳" {
		t.Fatalf("nudge = %+v", nudge)
	}
	if event.Content(ev) != "小华戳了戳你" {
		t.Fatalf("nudge content = %q", event.Content(ev))
	}
}

// #849：message_scene ext 解析、首值/空值规则及当前消息元素隔离保持不变。
func TestQQInboundRefsSceneExt849(t *testing.T) {
	ev := decodeQQRefs849(t, "GROUP_AT_MESSAGE_CREATE", `{
		"id":"msg-quote",
		"group_openid":"g1",
		"author":{"member_openid":"u1"},
		"content":"",
		"message_type":103,
		"msg_elements":[
			{"msg_idx":"REF","content":"quoted","attachments":[{"url":"https://e/ref.png","content_type":"image/png"}]},
			{"msg_idx":"CUR","content":"current","attachments":[{"url":"https://e/cur.png","content_type":"image/png"}]}
		],
		"message_scene":{"source":"default","ext":[
			"ref_msg_idx=",
			"ref_msg_idx=REF",
			"ref_msg_idx=OTHER",
			"msg_idx=CUR",
			"auth_token=",
			"auth_token=token-849"
		]},
		"timestamp":"2026-07-21T10:02:00+08:00"
	}`)
	var ref, msgIdx, auth string
	_ = jsonx.Unmarshal(ev.Refs[RefRefMsgIdx], &ref)
	_ = jsonx.Unmarshal(ev.Refs[RefMessageIdx], &msgIdx)
	_ = jsonx.Unmarshal(ev.Refs[RefAuthToken], &auth)
	if ref != "REF" || msgIdx != "CUR" || auth != "token-849" {
		t.Fatalf("scene refs = ref:%q msg:%q auth:%q (%+v)", ref, msgIdx, auth, ev.Refs)
	}
	var texts []string
	var images []string
	for _, seg := range ev.Segments {
		switch seg.Type {
		case event.SegmentText:
			texts = append(texts, seg.Text)
		case event.SegmentImage:
			images = append(images, seg.URL)
		}
	}
	if strings.Join(texts, "") != "current" || len(images) != 1 || images[0] != "https://e/cur.png" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
}

// #849：无扩展字段时 Refs 保持 nil；null/空值/空 ext 不生成 key。
func TestQQInboundRefsEmpty849(t *testing.T) {
	plain := decodeQQRefs849(t, "GROUP_AT_MESSAGE_CREATE", `{
		"id":"msg-plain","group_openid":"g1","author":{"member_openid":"u1"},
		"content":"hi","timestamp":"2026-07-21T10:00:00+08:00"
	}`)
	if plain.Refs != nil {
		t.Fatalf("plain Refs = %+v, want nil", plain.Refs)
	}
	empty := decodeQQRefs849(t, "C2C_MESSAGE_CREATE", `{
		"id":"msg-empty","author":{"user_openid":"u1"},"content":"hi",
		"message_type":0,"ark_data":null,"nudge":null,
		"message_scene":{"source":"","ext":["msg_idx=","ref_msg_idx=","auth_token=","unknown=x"]},
		"timestamp":"2026-07-21T10:00:00+08:00"
	}`)
	if empty.Refs != nil {
		t.Fatalf("empty Refs = %+v, want nil", empty.Refs)
	}
	// 空对象 ark_data/nudge 仍是显式字段，保留原始 JSON。
	objects := decodeQQRefs849(t, "C2C_MESSAGE_CREATE", `{
		"id":"msg-obj","author":{"user_openid":"u1"},"content":"hi",
		"message_type":3,"ark_data":{},"nudge":{},	
		"timestamp":"2026-07-21T10:00:00+08:00"
	}`)
	if string(objects.Refs[RefARKData]) != "{}" || string(objects.Refs[RefNudge]) != "{}" {
		t.Fatalf("object refs = ark:%s nudge:%s", objects.Refs[RefARKData], objects.Refs[RefNudge])
	}
}

// #849：DLQ 脱敏剥离 Refs，auth_token 不泄漏到脱敏事件中。
func TestQQInboundRefsRedaction849(t *testing.T) {
	ev := decodeQQRefs849(t, "C2C_MESSAGE_CREATE", `{
		"id":"msg-secret","author":{"user_openid":"u1"},"content":"hi",
		"message_scene":{"source":"default","ext":["msg_idx=M1","auth_token=SECRET-AUTH-849"]},
		"timestamp":"2026-07-21T10:00:00+08:00"
	}`)
	if len(ev.Refs) == 0 {
		t.Fatal("expected refs before redaction")
	}
	redacted := dlq.RedactEvent(ev)
	if redacted.Refs != nil {
		t.Fatalf("redacted Refs = %+v, want nil", redacted.Refs)
	}
	raw, err := jsonx.Marshal(redacted)
	if err != nil {
		t.Fatalf("Marshal redacted: %v", err)
	}
	if strings.Contains(string(raw), "SECRET-AUTH-849") {
		t.Fatalf("redacted event leaked auth token: %s", raw)
	}
}
