package qq

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func mustDecodeInteraction855(t *testing.T, payload string) event.Event {
	t.Helper()
	ev, err := parityQQAdapter().Decode(transport.Delivery{
		Receipt: "r-interaction-855",
		Raw: transport.RawEvent{
			Payload: []byte(payload),
			Headers: map[string]string{"t": "INTERACTION_CREATE", "id": "evt-interaction-855"},
		},
	})
	if err != nil {
		t.Fatalf("Decode interaction: %v", err)
	}
	return ev
}

func rawExtraString(extra map[string]jsonx.RawMessage, key string) (string, bool) {
	raw, ok := extra[key]
	if !ok {
		return "", false
	}
	var out string
	if err := jsonx.Unmarshal(raw, &out); err == nil {
		return out, true
	}
	// 数字/布尔等标量直接返回原始 JSON 文本。
	return strings.TrimSpace(string(raw)), true
}

// #855：type=11 按钮事件保留既有路由段并补充完整字段与 Refs。
func TestQQInteractionFieldsType11_855(t *testing.T) {
	ev := mustDecodeInteraction855(t, `{
		"id":"int-11","type":11,"scene":"c2c","chat_type":2,"user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":11,"resolved":{
			"button_data":"confirm:once","button_id":"allow-once",
			"message_id":"m1","user_id":"uid1"
		}}
	}`)
	if ev.Kind != event.KindInteraction || ev.NativeID != "int-11" || ev.Chat.ID != "u1" || !ev.Chat.IsDM {
		t.Fatalf("event = %+v", ev)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentText || ev.Segments[0].Text != "confirm:once" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	extra := ev.Segments[0].Extra
	for key, want := range map[string]string{
		"button_data":      "confirm:once",
		"button_id":        "allow-once",
		"message_id":       "m1",
		"user_id":          "uid1",
		"interaction_type": "11",
	} {
		got, ok := rawExtraString(extra, key)
		if !ok || got != want {
			t.Fatalf("extra[%q] = %q ok=%v, want %q (extra=%+v)", key, got, ok, want, extra)
		}
	}
	if _, ok := extra["feature_id"]; ok {
		t.Fatalf("empty feature_id should be omitted: %+v", extra)
	}
	var typ int
	if err := jsonx.Unmarshal(ev.Refs[RefInteractionType], &typ); err != nil || typ != 11 {
		t.Fatalf("Refs type = %s err=%v", ev.Refs[RefInteractionType], err)
	}
	var data struct {
		Type     int `json:"type"`
		Resolved struct {
			ButtonData string `json:"button_data"`
			ButtonID   string `json:"button_id"`
		} `json:"resolved"`
	}
	if err := jsonx.Unmarshal(ev.Refs[RefInteractionData], &data); err != nil {
		t.Fatalf("Refs data = %s: %v", ev.Refs[RefInteractionData], err)
	}
	if data.Type != 11 || data.Resolved.ButtonData != "confirm:once" || data.Resolved.ButtonID != "allow-once" {
		t.Fatalf("Refs data = %+v", data)
	}
}

// #855：type=12 快捷菜单无 button_data 时用 feature_id 作为路由 token。
func TestQQInteractionFieldsType12_855(t *testing.T) {
	ev := mustDecodeInteraction855(t, `{
		"id":"int-12","type":12,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":12,"resolved":{"feature_id":"menu-feature-1","message_id":"m2"}}
	}`)
	if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentText || ev.Segments[0].Text != "menu-feature-1" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	extra := ev.Segments[0].Extra
	if got, ok := rawExtraString(extra, "feature_id"); !ok || got != "menu-feature-1" {
		t.Fatalf("feature_id extra = %q ok=%v", got, ok)
	}
	if _, ok := extra["button_data"]; ok {
		t.Fatalf("button_data should be omitted when absent: %+v", extra)
	}
	if got, ok := rawExtraString(extra, "interaction_type"); !ok || got != "12" {
		t.Fatalf("interaction_type = %q ok=%v", got, ok)
	}

	// button_data 与 feature_id 同时存在：token 仍优先 button_data，两者都进 Extra。
	both := mustDecodeInteraction855(t, `{
		"id":"int-12b","type":12,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":12,"resolved":{"button_data":"btn-token","feature_id":"feature-token"}}
	}`)
	if len(both.Segments) != 1 || both.Segments[0].Text != "btn-token" {
		t.Fatalf("both segments = %+v", both.Segments)
	}
	if got, _ := rawExtraString(both.Segments[0].Extra, "feature_id"); got != "feature-token" {
		t.Fatalf("both feature_id extra = %q", got)
	}
}

// #855：type=13 反馈字段（含 checked=0 与 message_scene.ext）。
func TestQQInteractionFieldsType13_855(t *testing.T) {
	ev := mustDecodeInteraction855(t, `{
		"id":"int-13","type":13,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":13,"resolved":{
			"button_data":"feedback:1","message_id":"bot-msg-1",
			"feedback_opt":"LIKE","checked":1,
			"message_scene":{"ext":["disable_net_search=1"]}
		}}
	}`)
	if len(ev.Segments) != 1 || ev.Segments[0].Text != "feedback:1" {
		t.Fatalf("segments = %+v", ev.Segments)
	}
	extra := ev.Segments[0].Extra
	for key, want := range map[string]string{
		"feedback_opt": "LIKE",
		"checked":      "1",
		"message_id":   "bot-msg-1",
		"button_data":  "feedback:1",
	} {
		if got, ok := rawExtraString(extra, key); !ok || got != want {
			t.Fatalf("extra[%q] = %q ok=%v, want %q", key, got, ok, want)
		}
	}
	var exts []string
	if err := jsonx.Unmarshal(extra["message_scene_ext"], &exts); err != nil || len(exts) != 1 || exts[0] != "disable_net_search=1" {
		t.Fatalf("message_scene_ext = %s err=%v", extra["message_scene_ext"], err)
	}
	// checked=0 也写入；缺失不写。
	zero := mustDecodeInteraction855(t, `{
		"id":"int-13z","type":13,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":13,"resolved":{"button_data":"fb","feedback_opt":"UNLIKE","checked":0}}
	}`)
	if got, ok := rawExtraString(zero.Segments[0].Extra, "checked"); !ok || got != "0" {
		t.Fatalf("checked=0 extra = %q ok=%v", got, ok)
	}
	missing := mustDecodeInteraction855(t, `{
		"id":"int-13m","type":13,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":13,"resolved":{"button_data":"fb","feedback_opt":"LIKE"}}
	}`)
	if _, ok := missing.Segments[0].Extra["checked"]; ok {
		t.Fatalf("missing checked should be omitted: %+v", missing.Segments[0].Extra)
	}
}

// #855：type 14/15/16 action 与 18/19 authorize_data 通过 Refs 原始 data 暴露；
// 无路由 token 时不强造文本段。
func TestQQInteractionFieldsActionsAuthorize_855(t *testing.T) {
	for _, tc := range []struct {
		id        string
		typ       int
		resolved  string
		checkData func(t *testing.T, raw jsonx.RawMessage)
	}{
		{
			id: "int-14", typ: 14, resolved: `{}`,
			checkData: func(t *testing.T, raw jsonx.RawMessage) {
				var data struct {
					Type int `json:"type"`
				}
				if err := jsonx.Unmarshal(raw, &data); err != nil || data.Type != 14 {
					t.Fatalf("type14 refs data = %s err=%v", raw, err)
				}
			},
		},
		{
			id: "int-15", typ: 15, resolved: `{"action":"ENTER_STORY","message_id":"m15"}`,
			checkData: func(t *testing.T, raw jsonx.RawMessage) {
				var data struct {
					Resolved struct {
						Action    string `json:"action"`
						MessageID string `json:"message_id"`
					} `json:"resolved"`
				}
				if err := jsonx.Unmarshal(raw, &data); err != nil || data.Resolved.Action != "ENTER_STORY" || data.Resolved.MessageID != "m15" {
					t.Fatalf("type15 refs data = %s err=%v", raw, err)
				}
			},
		},
		{
			id: "int-16", typ: 16, resolved: `{"action":"SWITCH_MODEL"}`,
			checkData: func(t *testing.T, raw jsonx.RawMessage) {
				if !strings.Contains(string(raw), `"SWITCH_MODEL"`) {
					t.Fatalf("type16 refs data = %s", raw)
				}
			},
		},
		{
			id: "int-18", typ: 18, resolved: `{"authorize_data":{"opt_scene":"setting","scope":"c2c_push"}}`,
			checkData: func(t *testing.T, raw jsonx.RawMessage) {
				var data struct {
					Resolved struct {
						AuthorizeData struct {
							OptScene string `json:"opt_scene"`
							Scope    string `json:"scope"`
						} `json:"authorize_data"`
					} `json:"resolved"`
				}
				if err := jsonx.Unmarshal(raw, &data); err != nil ||
					data.Resolved.AuthorizeData.OptScene != "setting" || data.Resolved.AuthorizeData.Scope != "c2c_push" {
					t.Fatalf("type18 refs data = %s err=%v", raw, err)
				}
			},
		},
		{
			id: "int-19", typ: 19, resolved: `{"authorize_data":{"opt_scene":"dialog","scope":"group_push"}}`,
			checkData: func(t *testing.T, raw jsonx.RawMessage) {
				if !strings.Contains(string(raw), `"group_push"`) {
					t.Fatalf("type19 refs data = %s", raw)
				}
			},
		},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ev := mustDecodeInteraction855(t, `{
				"id":"`+tc.id+`","type":`+strconv.Itoa(tc.typ)+`,"scene":"c2c","user_openid":"u1",
				"timestamp":"2026-07-20T21:53:54+08:00",
				"data":{"type":`+strconv.Itoa(tc.typ)+`,"resolved":`+tc.resolved+`}
			}`)
			if ev.Kind != event.KindInteraction || len(ev.Segments) != 0 {
				t.Fatalf("event = %+v", ev)
			}
			var typ int
			if err := jsonx.Unmarshal(ev.Refs[RefInteractionType], &typ); err != nil || typ != tc.typ {
				t.Fatalf("Refs type = %s err=%v", ev.Refs[RefInteractionType], err)
			}
			tc.checkData(t, ev.Refs[RefInteractionData])
		})
	}

	// 有路由 token 时 action/authorize 字段也会进入段 Extra。
	withToken := mustDecodeInteraction855(t, `{
		"id":"int-18t","type":18,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"type":18,"resolved":{"button_data":"auth","action":"GRANT","authorize_data":{"opt_scene":"setting","scope":"c2c_push"}}}
	}`)
	if len(withToken.Segments) != 1 || withToken.Segments[0].Text != "auth" {
		t.Fatalf("segments = %+v", withToken.Segments)
	}
	extra := withToken.Segments[0].Extra
	for key, want := range map[string]string{
		"action":              "GRANT",
		"authorize_opt_scene": "setting",
		"authorize_scope":     "c2c_push",
	} {
		if got, ok := rawExtraString(extra, key); !ok || got != want {
			t.Fatalf("extra[%q] = %q ok=%v, want %q", key, got, ok, want)
		}
	}

	// 内层 type 缺失时回退外层 type；data 缺失/空不写 interaction_data。
	outerOnly := mustDecodeInteraction855(t, `{
		"id":"int-o","type":13,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00",
		"data":{"resolved":{"feedback_opt":"LIKE","checked":1}}
	}`)
	var typ int
	if err := jsonx.Unmarshal(outerOnly.Refs[RefInteractionType], &typ); err != nil || typ != 13 {
		t.Fatalf("outer-only type = %s err=%v", outerOnly.Refs[RefInteractionType], err)
	}
	if len(outerOnly.Segments) != 0 {
		t.Fatalf("outer-only feedback without token should not create segment: %+v", outerOnly.Segments)
	}
	noData := mustDecodeInteraction855(t, `{
		"id":"int-nodata","type":14,"scene":"c2c","user_openid":"u1",
		"timestamp":"2026-07-20T21:53:54+08:00"
	}`)
	if _, ok := noData.Refs[RefInteractionData]; ok {
		t.Fatalf("missing data should not produce interaction_data: %+v", noData.Refs)
	}
}

// #855：AckInteraction 仅对 type=11/12 发 PUT，type 13–19 no-op，合成旧事件兼容。
func TestQQInteractionAckTypeGate855(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var (
		mu   sync.Mutex
		reqs []string
	)
	a := newQQInteractionAdapter828(t, now, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	ctx := context.Background()
	for _, typ := range []int{13, 14, 15, 16, 17, 18, 19} {
		ev := event.Event{
			Kind:     event.KindInteraction,
			NativeID: "int-type-" + strconv.Itoa(typ),
			Refs:     event.Refs{RefInteractionType: jsonx.RawMessage(strconv.Itoa(typ))},
		}
		if err := a.AckInteraction(ctx, ev); err != nil {
			t.Fatalf("AckInteraction(type %d): %v", typ, err)
		}
	}
	mu.Lock()
	if len(reqs) != 0 {
		t.Fatalf("non-ack types sent requests: %+v", reqs)
	}
	mu.Unlock()

	for _, typ := range []int{11, 12} {
		ev := event.Event{
			Kind:     event.KindInteraction,
			NativeID: "int-ack-" + strconv.Itoa(typ),
			Refs:     event.Refs{RefInteractionType: jsonx.RawMessage(strconv.Itoa(typ))},
		}
		for range 2 {
			if err := a.AckInteraction(ctx, ev); err != nil {
				t.Fatalf("AckInteraction(type %d): %v", typ, err)
			}
		}
	}
	// 无 type Refs 的旧合成事件保持既有 ACK 行为。
	legacy := event.Event{Kind: event.KindInteraction, NativeID: "int-legacy"}
	if err := a.AckInteraction(ctx, legacy); err != nil {
		t.Fatalf("legacy AckInteraction: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), reqs...)
	mu.Unlock()
	want := []string{
		"PUT /interactions/int-ack-11",
		"PUT /interactions/int-ack-12",
		"PUT /interactions/int-legacy",
	}
	if len(got) != len(want) {
		t.Fatalf("ACK requests = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ACK request[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
