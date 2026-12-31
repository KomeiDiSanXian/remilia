package qq

// inline_face_test.go 回归 #879：QQ 入站内联系统表情标记解析为 SegmentFace。

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const face178Ext = "eyJ0ZXh0Ijoi5pac55y856yRIn0=" // base64({"text":"斜眼笑"})

func decodeQQFace879(t *testing.T, a *Adapter, receipt, eventType, content string, extra map[string]any) event.Event {
	t.Helper()
	data := map[string]any{
		"id":           "msg-" + receipt,
		"content":      content,
		"timestamp":    "2026-12-31T00:00:00Z",
		"author":       map[string]any{"user_openid": "u1", "member_openid": "u1"},
		"group_openid": "g1",
	}
	for k, v := range extra {
		data[k] = v
	}
	payload, err := jsonx.Marshal(map[string]any{
		"op": 0, "id": "evt-" + receipt, "t": eventType, "d": data,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	ev, err := a.Decode(transport.Delivery{
		Receipt: transport.Receipt(receipt),
		Raw:     transport.RawEvent{Payload: payload},
	})
	if err != nil {
		t.Fatalf("Decode(%s): %v", eventType, err)
	}
	return ev
}

// TestQQInlineFaceDecode879 覆盖现场 live payload（face 178 + 外部 emoji），
// 要求文本中不泄漏 <faceType=...> 与 base64 元数据，并保留外部 emoji 文本。
func TestQQInlineFaceDecode879(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	content := `<faceType=1,faceId="178",ext="` + face178Ext + `">😴😴😴🐖🐖🐖🐽🐽🐽<faceType=1,faceId="178",ext="` + face178Ext + `">`
	ev := decodeQQFace879(t, a, "r-face-live", "GROUP_AT_MESSAGE_CREATE", content, nil)
	want := []event.Segment{
		{Type: event.SegmentFace, FaceID: "178", Text: "斜眼笑"},
		{Type: event.SegmentText, Text: "😴😴😴🐖🐖🐖🐽🐽🐽"},
		{Type: event.SegmentFace, FaceID: "178", Text: "斜眼笑"},
	}
	if len(ev.Segments) != len(want) {
		t.Fatalf("segments = %+v, want %+v", ev.Segments, want)
	}
	for i := range want {
		if ev.Segments[i].Type != want[i].Type || ev.Segments[i].FaceID != want[i].FaceID ||
			ev.Segments[i].Text != want[i].Text {
			t.Fatalf("segment[%d] = %+v, want %+v", i, ev.Segments[i], want[i])
		}
	}
	if got := event.Content(ev); got != "😴😴😴🐖🐖🐖🐽🐽🐽" {
		t.Fatalf("event.Content = %q", got)
	}
	for _, seg := range ev.Segments {
		if strings.Contains(seg.Text, "<faceType=") || strings.Contains(seg.Text, face178Ext) {
			t.Fatalf("face markup leaked into segment: %+v", seg)
		}
	}
}

// TestQQInlineFaceMixedMentions879 覆盖文本/mention/face 交错顺序与 C2C、群、
// quoted msg_elements 正文路径。
func TestQQInlineFaceMixedMentions879(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	content := `<@!bot> hi <faceType=1,faceId="178",ext="` + face178Ext + `"> there <@u2>`
	ev := decodeQQFace879(t, a, "r-face-mixed", "GROUP_AT_MESSAGE_CREATE", content, map[string]any{
		"mentions": []any{map[string]any{"member_openid": "u2", "scope": "single"}},
	})
	if len(ev.Segments) != 5 ||
		ev.Segments[0].Type != event.SegmentMention ||
		ev.Segments[1].Type != event.SegmentText || strings.TrimSpace(ev.Segments[1].Text) != "hi" ||
		ev.Segments[2].Type != event.SegmentFace || ev.Segments[2].FaceID != "178" || ev.Segments[2].Text != "斜眼笑" ||
		ev.Segments[3].Type != event.SegmentText || strings.TrimSpace(ev.Segments[3].Text) != "there" ||
		ev.Segments[4].Type != event.SegmentMention || ev.Segments[4].UserID != "u2" {
		t.Fatalf("mixed segments = %+v", ev.Segments)
	}
	if strings.Contains(event.Content(ev), "<faceType=") {
		t.Fatalf("content leaked face markup: %q", event.Content(ev))
	}

	// 103 引用消息正文从当前 msg_elements 元素回退时同样解析 face。
	quotedContent := `pre <faceType=1,faceId="178",ext="` + face178Ext + `"> post`
	c2c := decodeQQFace879(t, a, "r-face-quote", "C2C_MESSAGE_CREATE", "", map[string]any{
		"message_type":  103,
		"message_scene": map[string]any{"ext": []string{"msg_idx=CUR"}},
		"msg_elements": []any{map[string]any{
			"msg_idx": "CUR", "message_type": 0, "content": quotedContent,
		}},
	})
	var texts []string
	var faces []event.Segment
	for _, seg := range c2c.Segments {
		if seg.Type == event.SegmentText {
			texts = append(texts, seg.Text)
		}
		if seg.Type == event.SegmentFace {
			faces = append(faces, seg)
		}
	}
	if strings.Join(texts, "") != "pre  post" || len(faces) != 1 || faces[0].FaceID != "178" || faces[0].Text != "斜眼笑" {
		t.Fatalf("quoted element face segments = %+v", c2c.Segments)
	}
}

// TestQQInlineFaceMalformed879 覆盖空/非法 base64、非法 JSON、未闭合标记：
// 不 panic、不丢失周围文本。
func TestQQInlineFaceMalformed879(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	cases := []struct {
		name     string
		token    string
		wantText string
	}{
		{"empty-ext", `<faceType=1,faceId="9",ext="">`, ""},
		{"invalid-base64", `<faceType=1,faceId="9",ext="%%%notbase64">`, ""},
		{"invalid-json", `<faceType=1,faceId="9",ext="bm90LWpzb24=">`, ""},        // "not-json"
		{"non-string-text", `<faceType=1,faceId="9",ext="eyJ0ZXh0IjoxfQ==">`, ""}, // {"text":1}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := "before " + tc.token + " after"
			ev := decodeQQFace879(t, a, "r-face-"+tc.name, "C2C_MESSAGE_CREATE", content, nil)
			if len(ev.Segments) != 3 ||
				ev.Segments[0].Type != event.SegmentText || ev.Segments[0].Text != "before " ||
				ev.Segments[1].Type != event.SegmentFace || ev.Segments[1].FaceID != "9" || ev.Segments[1].Text != tc.wantText ||
				ev.Segments[2].Type != event.SegmentText || ev.Segments[2].Text != " after" {
				t.Fatalf("segments = %+v", ev.Segments)
			}
			if strings.Contains(event.Content(ev), "<faceType=") {
				t.Fatalf("content leaked malformed face: %q", event.Content(ev))
			}
		})
	}

	t.Run("unclosed-kept-as-text", func(t *testing.T) {
		content := `x <faceType=1,faceId="9",ext="abc" y`
		ev := decodeQQFace879(t, a, "r-face-unclosed", "C2C_MESSAGE_CREATE", content, nil)
		if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentText ||
			ev.Segments[0].Text != content {
			t.Fatalf("unclosed face segments = %+v", ev.Segments)
		}
	})
}
