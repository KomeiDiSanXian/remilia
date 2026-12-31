package qq

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func sendOptionsQQAdapter847(t *testing.T) *Adapter {
	t.Helper()
	a, _ := newAdapter(t, &fakeQQ{})
	a.now = func() time.Time { return time.Unix(1700000000, 0) }
	return a
}

// #847：群聊/单聊无 ReplyTo 走主动消息，有 ReplyTo 仍要求有效 ticket。
func TestQQActiveAndPassiveSend847(t *testing.T) {
	a := sendOptionsQQAdapter847(t)
	groupChat := event.Chat{ID: "g1", IsGroup: true}
	c2cChat := event.Chat{ID: "u1", IsDM: true}
	for _, tc := range []struct {
		name string
		chat event.Chat
		path string
	}{
		{"group-active", groupChat, "/v2/groups/g1/messages"},
		{"c2c-active", c2cChat, "/v2/users/u1/messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action:  effect.ActionSend,
				Chat:    tc.chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello"}}},
			})
			if err != nil {
				t.Fatalf("Encode active: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Method != http.MethodPost || call.Path != tc.path || call.Params["content"] != "hello" {
				t.Fatalf("active call = %s %s %+v", call.Method, call.Path, call.Params)
			}
			for _, key := range []string{"msg_id", "msg_seq", "event_id"} {
				if _, ok := call.Params[key]; ok {
					t.Fatalf("active message must not carry %s: %+v", key, call.Params)
				}
			}
		})
	}

	// 主动富媒体：同样不带被动标记。
	media, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   groupChat,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentImage, URL: "https://example.com/a.png"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode active media: %v", err)
	}
	mediaCall := decodeQQCommand(t, media)
	if mediaCall.Method != "send_media" || mediaCall.Params["upload_path"] != "/v2/groups/g1/files" {
		t.Fatalf("active media = %+v", mediaCall)
	}
	if _, ok := mediaCall.Params["msg_id"]; ok {
		t.Fatalf("active media carries msg_id: %+v", mediaCall.Params)
	}

	// ReplyTo 非空但 ticket 缺失/过期仍返回契约错误。
	for _, chat := range []event.Chat{groupChat, c2cChat} {
		if _, err := a.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: "missing",
			Chat:    chat,
			Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "late"}}},
		}); !errors.Is(err, effect.ErrReplyWindowExpired) {
			t.Fatalf("passive missing ticket (%+v) err = %v, want ErrReplyWindowExpired", chat, err)
		}
	}
}

// #847：图文卡片 msg_type=8 映射与校验。
func TestQQCardMessage847(t *testing.T) {
	a := sendOptionsQQAdapter847(t)
	a.putTicket("r-c2c", "msg-1", "", time.Minute)
	group := event.Chat{ID: "g1", IsGroup: true}
	c2c := event.Chat{ID: "u1", IsDM: true}

	card := &effect.LinkCard{
		Title:       "今日天气",
		Description: "多云转晴",
		URL:         "https://example.com/weather",
		ImageURL:    "https://example.com/weather.png",
	}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   group,
		Message: effect.Message{
			Card:     card,
			Segments: []event.Segment{{Type: event.SegmentText, Text: "fallback"}},
		},
	})
	if err != nil {
		t.Fatalf("Encode card: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	if call.Path != "/v2/groups/g1/messages" || call.Params["msg_type"] != float64(8) {
		t.Fatalf("card call = %s %+v", call.Path, call.Params)
	}
	gotCard, ok := call.Params["card"].(map[string]any)
	if !ok || gotCard["type"] != "tuwen" {
		t.Fatalf("card = %+v", call.Params["card"])
	}
	content, ok := gotCard["content"].(map[string]any)
	if !ok || content["title"] != "今日天气" || content["description"] != "多云转晴" ||
		content["url"] != "https://example.com/weather" || content["pic_url"] != "https://example.com/weather.png" {
		t.Fatalf("card content = %+v", gotCard["content"])
	}
	if _, ok := call.Params["content"]; ok {
		t.Fatalf("card message must not carry text content: %+v", call.Params)
	}
	// #876：QQ 只在 Markdown 消息上渲染按钮，卡片+按钮必须在发送前明确拒绝。
	if _, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   group,
		Message: effect.Message{
			Card:    card,
			Buttons: []effect.Button{{ID: "b1", Label: "打开", Style: effect.ButtonLink, URL: "https://example.com"}},
		},
	}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("card+buttons err = %v, want ErrNotSupported", err)
	}

	// 被动卡片仍附加 msg_id/msg_seq。
	passive, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, ReplyTo: "r-c2c",
		Chat: c2c, Message: effect.Message{Card: card},
	})
	if err != nil {
		t.Fatalf("Encode passive card: %v", err)
	}
	passiveCall := decodeQQCommand(t, passive)
	if passiveCall.Path != "/v2/users/u1/messages" || passiveCall.Params["msg_id"] != "msg-1" ||
		passiveCall.Params["msg_seq"] != float64(1) {
		t.Fatalf("passive card = %+v", passiveCall.Params)
	}

	// 边界：恰好 50/200 rune 与 1024 字节 URL 可发送。
	longURL := "https://" + strings.Repeat("a", 1024-len("https://"))
	boundary, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: c2c,
		Message: effect.Message{Card: &effect.LinkCard{
			Title:       strings.Repeat("中", 50),
			Description: strings.Repeat("文", 200),
			URL:         longURL,
			ImageURL:    longURL,
		}},
	})
	if err != nil {
		t.Fatalf("Encode boundary card: %v", err)
	}
	if got := decodeQQCommand(t, boundary).Params["msg_type"]; got != float64(8) {
		t.Fatalf("boundary msg_type = %v", got)
	}

	invalid := []struct {
		name string
		msg  effect.Message
	}{
		{"empty-title", effect.Message{Card: &effect.LinkCard{Description: "d", URL: "https://e", ImageURL: "https://i"}}},
		{"long-title", effect.Message{Card: &effect.LinkCard{Title: strings.Repeat("中", 51), Description: "d", URL: "https://e", ImageURL: "https://i"}}},
		{"empty-desc", effect.Message{Card: &effect.LinkCard{Title: "t", URL: "https://e", ImageURL: "https://i"}}},
		{"long-desc", effect.Message{Card: &effect.LinkCard{Title: "t", Description: strings.Repeat("文", 201), URL: "https://e", ImageURL: "https://i"}}},
		{"http-url", effect.Message{Card: &effect.LinkCard{Title: "t", Description: "d", URL: "http://e", ImageURL: "https://i"}}},
		{"long-url", effect.Message{Card: &effect.LinkCard{Title: "t", Description: "d", URL: "https://" + strings.Repeat("a", 1020), ImageURL: "https://i"}}},
		{"http-image", effect.Message{Card: &effect.LinkCard{Title: "t", Description: "d", URL: "https://e", ImageURL: "http://i"}}},
		{"long-image", effect.Message{Card: &effect.LinkCard{Title: "t", Description: "d", URL: "https://e", ImageURL: "https://" + strings.Repeat("a", 1020)}}},
		{"card-markdown", effect.Message{Card: card, Markdown: "# hi"}},
		{"card-ark", effect.Message{Card: card, ARK: &effect.ARKCard{TemplateID: 23}}},
		{"card-media", effect.Message{Card: card, Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://e/a.png"}}}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: group, Message: tc.msg}); err == nil {
				t.Fatalf("invalid card %s should fail", tc.name)
			}
		})
	}
	// 频道不支持图文卡片。
	if _, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		Chat:    event.Chat{ID: "c1", ParentID: "g1"},
		Message: effect.Message{Card: card},
	}); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("channel card err = %v, want ErrNotSupported", err)
	}
}

// #847：suggest_prompt / force_verify_image_resource / is_wakeup 映射与校验。
func TestQQSendPromptWakeupVerify847(t *testing.T) {
	a := sendOptionsQQAdapter847(t)
	c2c := event.Chat{ID: "u1", IsDM: true}
	group := event.Chat{ID: "g1", IsGroup: true}

	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: c2c,
		Message: effect.Message{
			Segments:       []event.Segment{{Type: event.SegmentText, Text: "hello"}},
			SuggestPrompts: []string{" 继续 ", "换个说法", "再来一个"},
		},
	})
	if err != nil {
		t.Fatalf("Encode suggest: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	prompts, ok := call.Params["suggest_prompt"].([]any)
	if !ok || len(prompts) != 3 {
		t.Fatalf("suggest_prompt = %+v", call.Params["suggest_prompt"])
	}
	if first := prompts[0].(map[string]any); first["text"] != "继续" {
		t.Fatalf("first prompt = %+v", first)
	}

	verified, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: group,
		Message: effect.Message{
			Markdown:                 "# hi ![a](https://e/a.png)",
			ForceVerifyImageResource: true,
		},
	})
	if err != nil {
		t.Fatalf("Encode force verify: %v", err)
	}
	verCall := decodeQQCommand(t, verified)
	md, ok := verCall.Params["markdown"].(map[string]any)
	if !ok || md["force_verify_image_resource"] != true || verCall.Params["msg_type"] != float64(2) {
		t.Fatalf("markdown params = %+v", verCall.Params["markdown"])
	}

	wakeup, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: c2c,
		Message: effect.Message{
			Markdown: "回来啦",
			Wakeup:   true,
		},
	})
	if err != nil {
		t.Fatalf("Encode wakeup: %v", err)
	}
	wakeCall := decodeQQCommand(t, wakeup)
	if wakeCall.Params["is_wakeup"] != true {
		t.Fatalf("wakeup params = %+v", wakeCall.Params)
	}
	for _, key := range []string{"msg_id", "msg_seq", "event_id"} {
		if _, ok := wakeCall.Params[key]; ok {
			t.Fatalf("wakeup must not carry %s: %+v", key, wakeCall.Params)
		}
	}

	// suggest_prompt 校验与限制场景。
	for _, prompts := range [][]string{
		{"a", "b", "c", "d"},
		{"ok", " "},
		{strings.Repeat("中", 21)},
	} {
		if _, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: c2c,
			Message: effect.Message{
				Segments:       []event.Segment{{Type: event.SegmentText, Text: "hi"}},
				SuggestPrompts: prompts,
			},
		}); err == nil {
			t.Fatalf("invalid suggest_prompt %v should fail", prompts)
		}
	}
	if _, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: c2c,
		Message: effect.Message{
			Segments:       []event.Segment{{Type: event.SegmentText, Text: "hi"}},
			SuggestPrompts: []string{strings.Repeat("中", 20)},
		},
	}); err != nil {
		t.Fatalf("20 rune prompt should pass: %v", err)
	}
	for _, tc := range []struct {
		name string
		eff  effect.Effect
		want error
	}{
		{"group-prompt", effect.Effect{Action: effect.ActionSend, Chat: group, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, SuggestPrompts: []string{"a"},
		}}, transport.ErrNotSupported},
		{"channel-prompt", effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "c1", ParentID: "g1"}, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, SuggestPrompts: []string{"a"},
		}}, transport.ErrNotSupported},
		{"media-prompt", effect.Effect{Action: effect.ActionSend, Chat: c2c, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://e/a.png"}}, SuggestPrompts: []string{"a"},
		}}, transport.ErrNotSupported},
		{"ark-prompt", effect.Effect{Action: effect.ActionSend, Chat: c2c, Message: effect.Message{
			ARK: &effect.ARKCard{TemplateID: 23}, SuggestPrompts: []string{"a"},
		}}, transport.ErrNotSupported},
		{"verify-no-markdown", effect.Effect{Action: effect.ActionSend, Chat: c2c, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, ForceVerifyImageResource: true,
		}}, nil},
		{"verify-channel", effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "c1", ParentID: "g1"}, Message: effect.Message{
			Markdown: "# hi", ForceVerifyImageResource: true,
		}}, transport.ErrNotSupported},
		{"wakeup-passive", effect.Effect{Action: effect.ActionSend, ReplyTo: "r", Chat: c2c, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, Wakeup: true,
		}}, nil},
		{"wakeup-group", effect.Effect{Action: effect.ActionSend, Chat: group, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, Wakeup: true,
		}}, transport.ErrNotSupported},
		{"wakeup-channel", effect.Effect{Action: effect.ActionSend, Chat: event.Chat{ID: "c1", ParentID: "g1"}, Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}, Wakeup: true,
		}}, transport.ErrNotSupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.Encode(tc.eff)
			if err == nil {
				t.Fatalf("%s should fail", tc.name)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%s err = %v, want %v", tc.name, err, tc.want)
			}
		})
	}

	// 流式消息拒绝这些发送选项（suggest_prompt/is_wakeup 自 #867 起支持）。
	now := time.Unix(1700000000, 0)
	streamAdapter := newQQStreamAdapter829(t, &now, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	seedQQStreamTicket829(t, streamAdapter)
	for _, tc := range []struct {
		name   string
		mutate func(*effect.Message)
	}{
		{"card", func(m *effect.Message) { m.Card = &effect.LinkCard{Title: "t"} }},
		{"template", func(m *effect.Message) { m.MarkdownTemplate = &effect.MarkdownTemplate{ID: "tpl"} }},
		{"verify", func(m *effect.Message) { m.ForceVerifyImageResource = true }},
		{"ark", func(m *effect.Message) { m.ARK = &effect.ARKCard{TemplateID: 23} }},
	} {
		eff := qqStreamEffect829("stream-opt", 0, false, "# hi")
		tc.mutate(&eff.Message)
		if _, err := streamAdapter.Encode(eff); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("stream %s err = %v, want ErrNotSupported", tc.name, err)
		}
	}
}

// #847：按钮高级字段映射、render style 与 modal/permission 校验。
func TestQQKeyboardAdvanced847(t *testing.T) {
	a := sendOptionsQQAdapter847(t)
	c2c := event.Chat{ID: "u1", IsDM: true}
	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend, Chat: c2c,
		Message: effect.Message{
			Markdown: "# buttons",
			Buttons: []effect.Button{
				{
					ID: "cmd", Label: "签到", Command: "/checkin", Style: effect.ButtonDanger,
					VisitedLabel: "已签到", Enter: true, Reply: true, Anchor: 1,
					Modal:      &effect.ButtonModal{Content: "确认签到？", ConfirmText: "确定", CancelText: "取消"},
					Permission: &effect.ButtonPermission{Type: 0, UserIDs: []string{"u1", "u2"}},
				},
				{
					ID: "cb", Label: "回调", Style: effect.ButtonSecondary, GroupID: "grp",
					Permission: &effect.ButtonPermission{Type: 3, RoleIDs: []string{"r1"}},
				},
				{
					ID: "link", Label: "链接", Style: effect.ButtonLink, URL: "https://example.com",
				},
				{
					ID: "primary", Label: "主要", Style: effect.ButtonPrimary,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode keyboard: %v", err)
	}
	call := decodeQQCommand(t, cmd)
	kb, ok := call.Params["keyboard"].(map[string]any)
	if !ok {
		t.Fatalf("keyboard = %+v", call.Params["keyboard"])
	}
	rows := kb["content"].(map[string]any)["rows"].([]any)
	if len(rows) != 4 {
		t.Fatalf("rows = %+v", rows)
	}
	btn := func(row int) map[string]any {
		return rows[row].(map[string]any)["buttons"].([]any)[0].(map[string]any)
	}
	cmdBtn := btn(0)
	render := cmdBtn["render_data"].(map[string]any)
	action := cmdBtn["action"].(map[string]any)
	modal := action["modal"].(map[string]any)
	perm := action["permission"].(map[string]any)
	if render["label"] != "签到" || render["visited_label"] != "已签到" || render["style"] != float64(3) {
		t.Fatalf("cmd render = %+v", render)
	}
	if action["type"] != float64(2) || action["data"] != "/checkin" || action["enter"] != true ||
		action["reply"] != true || action["anchor"] != float64(1) {
		t.Fatalf("cmd action = %+v", action)
	}
	if modal["content"] != "确认签到？" || modal["confirm_text"] != "确定" || modal["cancel_text"] != "取消" {
		t.Fatalf("cmd modal = %+v", modal)
	}
	if perm["type"] != float64(0) || len(perm["specify_user_ids"].([]any)) != 2 {
		t.Fatalf("cmd permission = %+v", perm)
	}
	cbBtn := btn(1)
	cbRender := cbBtn["render_data"].(map[string]any)
	cbAction := cbBtn["action"].(map[string]any)
	cbPerm := cbAction["permission"].(map[string]any)
	if cbRender["visited_label"] != "回调" || cbRender["style"] != float64(0) ||
		cbAction["type"] != float64(1) || cbAction["group_id"] != "grp" ||
		cbPerm["type"] != float64(3) || len(cbPerm["specify_role_ids"].([]any)) != 1 {
		t.Fatalf("callback button = %+v", cbBtn)
	}
	linkBtn := btn(2)
	linkAction := linkBtn["action"].(map[string]any)
	if linkAction["type"] != float64(0) || linkAction["data"] != "https://example.com" ||
		linkAction["permission"].(map[string]any)["type"] != float64(2) {
		t.Fatalf("link button = %+v", linkBtn)
	}
	if style := btn(3)["render_data"].(map[string]any)["style"]; style != float64(1) {
		t.Fatalf("primary style = %v, want 1", style)
	}

	badButtons := []struct {
		name string
		btn  effect.Button
	}{
		{"modal-empty", effect.Button{ID: "b", Label: "x", Command: "/x", Modal: &effect.ButtonModal{}}},
		{"modal-long", effect.Button{ID: "b", Label: "x", Command: "/x", Modal: &effect.ButtonModal{Content: strings.Repeat("中", 41)}}},
		{"modal-url", effect.Button{ID: "b", Label: "x", Command: "/x", Modal: &effect.ButtonModal{Content: "访问 https://example.com"}}},
		{"modal-confirm", effect.Button{ID: "b", Label: "x", Command: "/x", Modal: &effect.ButtonModal{Content: "ok", ConfirmText: "五个字符啊"}}},
		{"modal-cancel", effect.Button{ID: "b", Label: "x", Command: "/x", Modal: &effect.ButtonModal{Content: "ok", CancelText: "五个字符啊"}}},
		{"perm-type", effect.Button{ID: "b", Label: "x", Permission: &effect.ButtonPermission{Type: 4}}},
		{"perm-users-missing", effect.Button{ID: "b", Label: "x", Permission: &effect.ButtonPermission{Type: 0}}},
		{"perm-roles-missing", effect.Button{ID: "b", Label: "x", Permission: &effect.ButtonPermission{Type: 3}}},
		{"enter-non-command", effect.Button{ID: "b", Label: "x", Enter: true}},
		{"reply-non-command", effect.Button{ID: "b", Label: "x", Reply: true}},
		{"anchor-non-command", effect.Button{ID: "b", Label: "x", Anchor: 1}},
		{"anchor-negative", effect.Button{ID: "b", Label: "x", Command: "/x", Anchor: -1}},
	}
	for _, tc := range badButtons {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := a.Encode(effect.Effect{
				Action: effect.ActionSend, Chat: c2c,
				Message: effect.Message{
					Markdown: "# b",
					Buttons:  []effect.Button{tc.btn},
				},
			}); err == nil {
				t.Fatalf("invalid button %s should fail", tc.name)
			}
		})
	}
}

// #847：主动消息、卡片、suggest_prompt、is_wakeup 经 httptest 发送的请求体。
func TestQQSendOptionsIntegration847(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sent-847"}`))
	})
	ctx := context.Background()

	steps := []effect.Effect{
		{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u1", IsDM: true},
			Message: effect.Message{
				Segments:       []event.Segment{{Type: event.SegmentText, Text: "active text"}},
				SuggestPrompts: []string{"继续"},
			},
		},
		{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{
				Card: &effect.LinkCard{
					Title: "T", Description: "D",
					URL: "https://example.com", ImageURL: "https://example.com/a.png",
				},
			},
		},
		{
			Action: effect.ActionSend,
			Chat:   event.Chat{ID: "u1", IsDM: true},
			Message: effect.Message{
				Markdown:                 "# recall",
				Wakeup:                   true,
				ForceVerifyImageResource: true,
			},
		},
	}
	for i, eff := range steps {
		cmd, err := a.Encode(eff)
		if err != nil {
			t.Fatalf("Encode step %d: %v", i, err)
		}
		if _, err := a.Send(ctx, cmd); err != nil {
			t.Fatalf("Send step %d: %v", i, err)
		}
	}
	got := qqRequests830(reqs)
	if len(got) != 3 {
		t.Fatalf("requests = %d, want 3: %+v", len(got), got)
	}
	if got[0].Path != "/v2/users/u1/messages" || got[1].Path != "/v2/groups/g1/messages" || got[2].Path != "/v2/users/u1/messages" {
		t.Fatalf("paths = %+v", got)
	}
	var textBody map[string]any
	if err := jsonx.Unmarshal(got[0].Body, &textBody); err != nil {
		t.Fatalf("decode text body: %v", err)
	}
	if textBody["content"] != "active text" || textBody["suggest_prompt"] == nil {
		t.Fatalf("text body = %+v", textBody)
	}
	var cardBody map[string]any
	if err := jsonx.Unmarshal(got[1].Body, &cardBody); err != nil {
		t.Fatalf("decode card body: %v", err)
	}
	if cardBody["msg_type"] != float64(8) || cardBody["card"] == nil {
		t.Fatalf("card body = %+v", cardBody)
	}
	var wakeBody map[string]any
	if err := jsonx.Unmarshal(got[2].Body, &wakeBody); err != nil {
		t.Fatalf("decode wake body: %v", err)
	}
	md := wakeBody["markdown"].(map[string]any)
	if wakeBody["is_wakeup"] != true || md["force_verify_image_resource"] != true {
		t.Fatalf("wake body = %+v", wakeBody)
	}
	for i, body := range []map[string]any{textBody, cardBody, wakeBody} {
		for _, key := range []string{"msg_id", "msg_seq", "event_id"} {
			if _, ok := body[key]; ok {
				t.Fatalf("active body[%d] carries %s: %+v", i, key, body)
			}
		}
	}
}
