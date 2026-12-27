package qq

// message_gaps_test.go 锁定 #867：流式 suggest_prompt/is_wakeup、Markdown 模板参数、
// 引用 ignore_get_message_error 与入站完整 msg_elements 原始 Refs。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/dlq"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newQQMessageGapsAdapter867(t *testing.T) *Adapter {
	t.Helper()
	a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0).UTC(), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"ok"}`))
	})
	return a
}

func TestQQStreamOptions867(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	a := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = jsonx.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, body)
		id, _ := body["stream_msg_id"].(string)
		if id == "" {
			id = "stream-srv-867"
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"` + id + `"}`))
	})
	seedQQStreamTicket829(t, a)

	t.Run("SuggestPromptsFinalState20", func(t *testing.T) {
		eff := qqStreamEffect829("prompts", 0, true, "# done")
		eff.Message.SuggestPrompts = []string{" 继续 ", "换个说法", "再试一次"}
		cmd, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		if call.Params["input_state"] != float64(20) {
			t.Fatalf("input_state = %v, want 20", call.Params["input_state"])
		}
		prompts, ok := call.Params["suggest_prompt"].([]any)
		if !ok || len(prompts) != 3 {
			t.Fatalf("suggest_prompt = %+v", call.Params["suggest_prompt"])
		}
		first, _ := prompts[0].(map[string]any)
		if first["text"] != "继续" {
			t.Fatalf("first prompt = %+v, want trimmed 继续", first)
		}
		receipt, err := a.Send(context.Background(), cmd)
		if err != nil || receipt != "stream-srv-867" {
			t.Fatalf("Send = %q %v", receipt, err)
		}
		mu.Lock()
		last := bodies[len(bodies)-1]
		mu.Unlock()
		if last["input_state"] != float64(20) || last["suggest_prompt"] == nil {
			t.Fatalf("body = %+v", last)
		}
	})

	t.Run("FinalWithoutPromptsState10", func(t *testing.T) {
		eff := qqStreamEffect829("plain-final", 0, true, "done")
		cmd, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		if call.Params["input_state"] != float64(10) {
			t.Fatalf("input_state = %v, want 10", call.Params["input_state"])
		}
		if _, ok := call.Params["suggest_prompt"]; ok {
			t.Fatalf("unexpected suggest_prompt: %+v", call.Params)
		}
	})

	t.Run("SuggestPromptValidation", func(t *testing.T) {
		cases := []struct {
			name    string
			final   bool
			prompts []string
		}{
			{"non-final", false, []string{"a"}},
			{"too-many", true, []string{"a", "b", "c", "d"}},
			{"empty", true, []string{"a", " "}},
			{"too-long-runes", true, []string{strings.Repeat("字", 21)}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				eff := qqStreamEffect829("invalid-"+tc.name, 0, tc.final, "# hi")
				eff.Message.SuggestPrompts = tc.prompts
				if _, err := a.Encode(eff); err == nil {
					t.Fatal("invalid stream suggest_prompt should fail")
				}
			})
		}
		// 恰好 3 条、每条 20 rune 通过。
		eff := qqStreamEffect829("boundary", 0, true, "# hi")
		eff.Message.SuggestPrompts = []string{
			strings.Repeat("字", 20), strings.Repeat("字", 20), strings.Repeat("字", 20),
		}
		if _, err := a.Encode(eff); err != nil {
			t.Fatalf("boundary prompts should pass: %v", err)
		}
	})

	t.Run("WakeupWithoutTicket", func(t *testing.T) {
		noTicketNow := time.Unix(1700000000, 0)
		var wakeMu sync.Mutex
		var wakeBodies []map[string]any
		wakeupAdapter := newQQStreamAdapter829(t, &noTicketNow, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = jsonx.Unmarshal(raw, &body)
			wakeMu.Lock()
			wakeBodies = append(wakeBodies, body)
			wakeMu.Unlock()
			_, _ = w.Write([]byte(`{"id":"wakeup-stream"}`))
		})
		first := effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u-wake", IsDM: true},
			Message: effect.Message{
				Markdown: "wake up",
				Wakeup:   true,
				Stream:   &effect.StreamSpec{ID: "wake", Seq: 0, Final: false},
			},
		}
		cmd, err := wakeupAdapter.Encode(first)
		if err != nil {
			t.Fatalf("Encode wakeup first: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		if call.Params["is_wakeup"] != true {
			t.Fatalf("is_wakeup = %v", call.Params["is_wakeup"])
		}
		for _, key := range []string{"msg_id", "msg_seq", "event_id"} {
			if _, ok := call.Params[key]; ok {
				t.Fatalf("wakeup must not carry %s: %+v", key, call.Params)
			}
		}
		if _, err := wakeupAdapter.Send(context.Background(), cmd); err != nil {
			t.Fatalf("Send wakeup first: %v", err)
		}
		second := effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u-wake", IsDM: true},
			Message: effect.Message{
				Markdown: "wake up done",
				Wakeup:   true,
				Stream:   &effect.StreamSpec{ID: "wake", Seq: 1, Final: true},
			},
		}
		cmd2, err := wakeupAdapter.Encode(second)
		if err != nil {
			t.Fatalf("Encode wakeup second: %v", err)
		}
		if _, err := wakeupAdapter.Send(context.Background(), cmd2); err != nil {
			t.Fatalf("Send wakeup second: %v", err)
		}
		wakeMu.Lock()
		gotWake := append([]map[string]any(nil), wakeBodies...)
		wakeMu.Unlock()
		if len(gotWake) != 2 {
			t.Fatalf("wakeup requests = %d, want 2", len(gotWake))
		}
		if gotWake[0]["is_wakeup"] != true || gotWake[1]["is_wakeup"] != true {
			t.Fatalf("wakeup bodies missing is_wakeup: %+v", gotWake)
		}
		if _, ok := gotWake[0]["stream_msg_id"]; ok {
			t.Fatalf("first wakeup chunk must not carry stream_msg_id: %+v", gotWake[0])
		}
		if gotWake[1]["stream_msg_id"] != "wakeup-stream" {
			t.Fatalf("second wakeup stream_msg_id = %v, want wakeup-stream", gotWake[1]["stream_msg_id"])
		}

		// is_wakeup 与被动回复互斥。
		passive := first
		passive.ReplyTo = "r-ticket"
		if _, err := wakeupAdapter.Encode(passive); err == nil {
			t.Fatal("wakeup with passive reply should fail")
		}
		// 非 wakeup 且无 ticket 仍返回窗口过期。
		plain := effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u-wake", IsDM: true},
			Message: effect.Message{
				Markdown: "plain",
				Stream:   &effect.StreamSpec{ID: "plain", Seq: 0, Final: false},
			},
		}
		if _, err := wakeupAdapter.Encode(plain); !errors.Is(err, effect.ErrReplyWindowExpired) {
			t.Fatalf("plain stream without ticket err = %v, want ErrReplyWindowExpired", err)
		}
	})
}

func TestQQMarkdownTemplate867(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	t.Run("C2CAndGroupEncodeSend", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"id":"msg-ok"}`))
		})
		for _, tc := range []struct {
			name string
			chat event.Chat
			path string
		}{
			{"c2c", event.Chat{ID: "u1", IsDM: true}, "/v2/users/u1/messages"},
			{"group", event.Chat{ID: "g1", IsGroup: true}, "/v2/groups/g1/messages"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eff := effect.Effect{
					Action: effect.ActionSend,
					Chat:   tc.chat,
					Message: effect.Message{
						MarkdownTemplate: &effect.MarkdownTemplate{
							ID: "tpl-1",
							Params: []effect.MarkdownParam{
								{Key: "title", Values: []string{"标题"}},
								{Key: "items", Values: []string{"a", "b"}},
							},
						},
					},
				}
				cmd, err := a.Encode(eff)
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				call := decodeQQCommand(t, cmd)
				if call.Method != http.MethodPost || call.Path != tc.path {
					t.Fatalf("call = %s %s", call.Method, call.Path)
				}
				if call.Params["msg_type"] != float64(2) {
					t.Fatalf("msg_type = %v", call.Params["msg_type"])
				}
				md, ok := call.Params["markdown"].(map[string]any)
				if !ok || md["custom_template_id"] != "tpl-1" || md["content"] != nil {
					t.Fatalf("markdown = %+v", call.Params["markdown"])
				}
				params, ok := md["params"].([]any)
				if !ok || len(params) != 2 {
					t.Fatalf("params = %+v", md["params"])
				}
				first, _ := params[0].(map[string]any)
				second, _ := params[1].(map[string]any)
				if first["key"] != "title" || second["key"] != "items" {
					t.Fatalf("param order = %+v", params)
				}
				firstVals, _ := first["values"].([]any)
				secondVals, _ := second["values"].([]any)
				if len(firstVals) != 1 || firstVals[0] != "标题" || len(secondVals) != 2 ||
					secondVals[0] != "a" || secondVals[1] != "b" {
					t.Fatalf("param values = %+v", params)
				}
				if _, err := a.Send(ctx, cmd); err != nil {
					t.Fatalf("Send: %v", err)
				}
				got := qqRequests830(reqs)
				last := got[len(got)-1]
				if last.Path != tc.path {
					t.Fatalf("request path = %s, want %s", last.Path, tc.path)
				}
				body := decodeBodyRetry867(t, last.Body)
				if body["msg_type"] != float64(2) {
					t.Fatalf("body = %+v", body)
				}
				sentMD, _ := body["markdown"].(map[string]any)
				if sentMD["custom_template_id"] != "tpl-1" {
					t.Fatalf("body markdown = %+v", sentMD)
				}
			})
		}
	})

	t.Run("ChannelTemplateAndForceVerify", func(t *testing.T) {
		a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"id":"chan-ok"}`))
		})
		cmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c1", ParentID: "g1"},
			Message: effect.Message{
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "tpl-c"},
			},
		})
		if err != nil {
			t.Fatalf("channel template Encode: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		md, _ := call.Params["markdown"].(map[string]any)
		if md["custom_template_id"] != "tpl-c" {
			t.Fatalf("channel markdown = %+v", md)
		}
		if _, ok := call.Params["msg_type"]; ok {
			t.Fatalf("channel must not send msg_type: %+v", call.Params)
		}
		if _, err := a.Send(ctx, cmd); err != nil {
			t.Fatalf("Send channel template: %v", err)
		}
		got := qqRequests830(reqs)
		if last := got[len(got)-1]; last.Path != "/channels/c1/messages" {
			t.Fatalf("channel path = %s", last.Path)
		}

		verifyCmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u1", IsDM: true},
			Message: effect.Message{
				MarkdownTemplate:         &effect.MarkdownTemplate{ID: "tpl-v"},
				ForceVerifyImageResource: true,
			},
		})
		if err != nil {
			t.Fatalf("verify template Encode: %v", err)
		}
		vcall := decodeQQCommand(t, verifyCmd)
		vmd, _ := vcall.Params["markdown"].(map[string]any)
		if vmd["force_verify_image_resource"] != true {
			t.Fatalf("verify template markdown = %+v", vmd)
		}
		if _, err := a.Encode(effect.Effect{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "c1", ParentID: "g1"},
			Message: effect.Message{
				MarkdownTemplate:         &effect.MarkdownTemplate{ID: "tpl-vc"},
				ForceVerifyImageResource: true,
			},
		}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("channel verify template err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("ValidationAndConflicts", func(t *testing.T) {
		a := newQQMessageGapsAdapter867(t)
		// 校验失败不发请求（newQQMessageGapsAdapter867 仅用于 Encode 纯函数检查）。
		cases := []struct {
			name string
			msg  effect.Message
			want error
			text string
		}{
			{"empty-id", effect.Message{MarkdownTemplate: &effect.MarkdownTemplate{ID: " "}}, nil, "id"},
			{"empty-param-key", effect.Message{MarkdownTemplate: &effect.MarkdownTemplate{
				ID: "tpl", Params: []effect.MarkdownParam{{Key: " ", Values: []string{"v"}}},
			}}, nil, "key"},
			{"empty-param-values", effect.Message{MarkdownTemplate: &effect.MarkdownTemplate{
				ID: "tpl", Params: []effect.MarkdownParam{{Key: "k"}},
			}}, nil, "values"},
			{"content-conflict", effect.Message{
				Markdown:         "# content",
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "tpl"},
			}, nil, "combined with markdown content"},
			{"image-conflict", effect.Message{
				Segments:         []event.Segment{{Type: event.SegmentImage, URL: "https://e/a.png"}},
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "tpl"},
			}, transport.ErrNotSupported, ""},
			{"card-conflict", effect.Message{
				Card:             &effect.LinkCard{Title: "t"},
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "tpl"},
			}, transport.ErrNotSupported, ""},
			{"ark-conflict", effect.Message{
				ARK:              &effect.ARKCard{TemplateID: 23},
				MarkdownTemplate: &effect.MarkdownTemplate{ID: "tpl"},
			}, transport.ErrNotSupported, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := a.Encode(effect.Effect{
					Action:  effect.ActionSend,
					Chat:    event.Chat{ID: "u1", IsDM: true},
					Message: tc.msg,
				})
				if err == nil {
					t.Fatal("expected error")
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if tc.text != "" && !strings.Contains(err.Error(), tc.text) {
					t.Fatalf("err = %v, want containing %q", err, tc.text)
				}
			})
		}
		// 流式拒绝模板。
		stream := newQQStreamAdapter829(t, new(time.Unix(1700000000, 0)), func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		})
		eff := qqStreamEffect829("template", 0, true, "# hi")
		eff.Message.MarkdownTemplate = &effect.MarkdownTemplate{ID: "tpl"}
		if _, err := stream.Encode(eff); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("stream template err = %v, want ErrNotSupported", err)
		}
	})
}

func decodeBodyRetry867(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %s: %v", raw, err)
	}
	return out
}

func TestQQReplyIgnoreGetMessageError867(t *testing.T) {
	a := newQQMessageGapsAdapter867(t)
	cases := []struct {
		name string
		chat event.Chat
	}{
		{"c2c", event.Chat{ID: "u1", IsDM: true}},
		{"group", event.Chat{ID: "g1", IsGroup: true}},
		{"channel", event.Chat{ID: "c1", ParentID: "g1"}},
		{"channel-dm", event.Chat{ID: "g1", ParentID: "g1", IsDM: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eff := effect.Effect{
				Action: effect.ActionSend,
				Chat:   tc.chat,
				Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentReply, ReplyToID: "m-ref", ReplyIgnoreGetMessageError: true},
						{Type: event.SegmentText, Text: "hi"},
					},
				},
			}
			cmd, err := a.Encode(eff)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			ref, ok := call.Params["message_reference"].(map[string]any)
			if !ok || ref["message_id"] != "m-ref" || ref["ignore_get_message_error"] != true {
				t.Fatalf("message_reference = %+v", call.Params["message_reference"])
			}

			eff.Message.Segments[0].ReplyIgnoreGetMessageError = false
			cmd2, err := a.Encode(eff)
			if err != nil {
				t.Fatalf("Encode false: %v", err)
			}
			call2 := decodeQQCommand(t, cmd2)
			ref2, ok := call2.Params["message_reference"].(map[string]any)
			if !ok || ref2["message_id"] != "m-ref" {
				t.Fatalf("message_reference false = %+v", call2.Params["message_reference"])
			}
			if _, exists := ref2["ignore_get_message_error"]; exists {
				t.Fatalf("false ignore flag must be omitted: %+v", ref2)
			}
		})
	}

	// 富媒体路径（send_media）同样携带 message_reference。
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "u1", IsDM: true},
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentReply, ReplyToID: "m-media", ReplyIgnoreGetMessageError: true},
			{Type: event.SegmentImage, URL: "https://e/a.png"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode media: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Method != "send_media" {
		t.Fatalf("method = %s, want send_media", call.Method)
	}
	ref, ok := call.Params["message_reference"].(map[string]any)
	if !ok || ref["message_id"] != "m-media" || ref["ignore_get_message_error"] != true {
		t.Fatalf("media message_reference = %+v", call.Params["message_reference"])
	}

	// JSON roundtrip of the new segment field.
	var seg event.Segment
	raw, err := jsonx.Marshal(event.Segment{
		Type: event.SegmentReply, ReplyToID: "m1", ReplyIgnoreGetMessageError: true,
	})
	if err != nil {
		t.Fatalf("marshal segment: %v", err)
	}
	if !strings.Contains(string(raw), `"reply_ignore_get_message_error":true`) {
		t.Fatalf("segment JSON = %s", raw)
	}
	if err := jsonx.Unmarshal(raw, &seg); err != nil || !seg.ReplyIgnoreGetMessageError {
		t.Fatalf("unmarshal segment = %+v %v", seg, err)
	}
	falseRaw, _ := jsonx.Marshal(event.Segment{Type: event.SegmentReply, ReplyToID: "m1"})
	if strings.Contains(string(falseRaw), "reply_ignore_get_message_error") {
		t.Fatalf("false ignore flag should be omitted: %s", falseRaw)
	}
}

func TestQQMsgElementsRefs867(t *testing.T) {
	adapter := parityQQAdapter()
	decode := func(t *testing.T, payload string) event.Event {
		t.Helper()
		ev, err := adapter.Decode(transport.Delivery{
			Receipt: "r-msg-elements-867",
			Raw: transport.RawEvent{
				Payload: []byte(payload),
				Headers: map[string]string{"t": "C2C_MESSAGE_CREATE", "id": "evt-msg-elements-867"},
			},
		})
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		return ev
	}

	payload := `{
		"id": "m-current",
		"author": {"user_openid": "u1"},
		"content": "",
		"message_type": 103,
		"message_scene": {"ext": ["msg_idx=IDX_CURRENT", "ref_msg_idx=IDX_REF"]},
		"msg_elements": [
			{
				"msg_idx": "IDX_REF",
				"message_type": 3,
				"content": "quoted text",
				"ark_data": {"ark_type": "tuwen", "prompt": "引用卡片"},
				"attachments": [{"url": "https://e/ref.png", "content_type": "image/png"}]
			},
			{
				"msg_idx": "IDX_CURRENT",
				"message_type": 0,
				"content": "current text",
				"attachments": [{"url": "https://e/current.png", "content_type": "image/png"}],
				"msg_elements": [
					{"msg_idx": "IDX_NESTED", "message_type": 3, "ark_data": {"ark_type": "picture"}}
				]
			}
		]
	}`
	ev := decode(t, payload)
	if ev.Refs == nil {
		t.Fatal("Refs = nil")
	}
	raw, ok := ev.Refs[RefMsgElements]
	if !ok {
		t.Fatalf("missing %s ref: %+v", RefMsgElements, ev.Refs)
	}
	var parsed []map[string]any
	if err := jsonx.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("msg_elements raw JSON: %v (%s)", err, raw)
	}
	if len(parsed) != 2 {
		t.Fatalf("parsed msg_elements = %d, want 2", len(parsed))
	}
	current := parsed[1]
	if current["content"] != "current text" {
		t.Fatalf("current element = %+v", current)
	}
	nested, _ := current["msg_elements"].([]any)
	if len(nested) != 1 {
		t.Fatalf("nested elements = %+v", current["msg_elements"])
	}
	nestedFirst, _ := nested[0].(map[string]any)
	nestedARK, _ := nestedFirst["ark_data"].(map[string]any)
	if nestedARK["ark_type"] != "picture" {
		t.Fatalf("nested ark_data = %+v", nestedFirst["ark_data"])
	}
	refARK, _ := parsed[0]["ark_data"].(map[string]any)
	if refARK["ark_type"] != "tuwen" || refARK["prompt"] != "引用卡片" {
		t.Fatalf("quoted ark_data = %+v", parsed[0]["ark_data"])
	}
	// 当前消息元素附件/正文提取保持既有行为（不混入被引用元素）。
	if len(ev.Segments) == 0 {
		t.Fatal("missing segments")
	}
	var texts, images []string
	for _, seg := range ev.Segments {
		switch seg.Type {
		case event.SegmentText:
			texts = append(texts, seg.Text)
		case event.SegmentImage:
			images = append(images, seg.URL)
		}
	}
	if strings.Join(texts, "") != "current text" {
		t.Fatalf("texts = %v, want current element content only", texts)
	}
	if len(images) != 1 || images[0] != "https://e/current.png" {
		t.Fatalf("images = %v, want current element attachment only", images)
	}
	// 重复 Decode 稳定。
	ev2 := decode(t, payload)
	if string(ev2.Refs[RefMsgElements]) != string(raw) {
		t.Fatalf("unstable refs:\n%s\n%s", ev2.Refs[RefMsgElements], raw)
	}

	// 空/缺失 msg_elements 不写 Refs 键。
	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing", `{"id":"m1","author":{"user_openid":"u1"},"content":"hi","message_type":0}`},
		{"null", `{"id":"m1","author":{"user_openid":"u1"},"content":"hi","message_type":0,"msg_elements":null}`},
		{"empty-array", `{"id":"m1","author":{"user_openid":"u1"},"content":"hi","message_type":0,"msg_elements":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := decode(t, tc.body)
			if _, ok := ev.Refs[RefMsgElements]; ok {
				t.Fatalf("empty msg_elements must be omitted: %+v", ev.Refs)
			}
		})
	}

	// DLQ 脱敏剥离 Refs，不泄漏嵌套原始字段。
	secretPayload := strings.Replace(payload, "引用卡片", "SECRET-MSG-ELEMENTS-867", 1)
	ev = decode(t, secretPayload)
	redacted := dlq.RedactEvent(ev)
	if redacted.Refs != nil {
		t.Fatalf("redacted refs = %+v", redacted.Refs)
	}
	out, _ := jsonx.Marshal(redacted)
	if strings.Contains(string(out), "SECRET-MSG-ELEMENTS-867") {
		t.Fatalf("redacted event leaked nested msg_elements: %s", out)
	}
}
