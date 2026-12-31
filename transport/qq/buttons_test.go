package qq

// buttons_test.go 回归 #876：QQ 仅 Markdown 消息支持消息按钮。

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func qqTestButton876() []effect.Button {
	return []effect.Button{{ID: "b1", Label: "打开", Style: effect.ButtonLink, URL: "https://example.com"}}
}

// TestQQButtonsRequireMarkdown876 验证 text/Markdown + buttons 都编码为合法的
// Markdown 消息（msg_type=2/markdown+keyboard），text 自动升级且不再发
// msg_type=0+keyboard；不支持组合在发送前返回 typed ErrNotSupported。
func TestQQButtonsRequireMarkdown876(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	a.putTicket("r-btn", "msg-btn", "", time.Minute)
	group := event.Chat{ID: "g1", IsGroup: true}
	c2c := event.Chat{ID: "u1", IsDM: true}
	buttons := qqTestButton876()

	for _, tc := range []struct {
		name string
		chat event.Chat
		path string
	}{
		{"group", group, "/v2/groups/g1/messages"},
		{"c2c", c2c, "/v2/users/u1/messages"},
	} {
		t.Run("text-upgrades-"+tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{
				Action: effect.ActionSend, ReplyTo: "r-btn", Chat: tc.chat,
				Message: effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "hello buttons"}},
					Embeds:   []effect.Embed{{Title: "T", Description: "D"}},
					Buttons:  buttons,
				},
			})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			call := decodeQQCommand(t, cmd)
			if call.Path != tc.path || call.Params["msg_type"] != float64(2) {
				t.Fatalf("call = %+v, want POST %s msg_type=2", call, tc.path)
			}
			md, ok := call.Params["markdown"].(map[string]any)
			if !ok || !strings.Contains(md["content"].(string), "hello buttons") ||
				!strings.Contains(md["content"].(string), "T") {
				t.Fatalf("markdown = %+v", call.Params["markdown"])
			}
			if _, ok := call.Params["content"]; ok {
				t.Fatalf("must not send plain content with buttons: %+v", call.Params)
			}
			if call.Params["keyboard"] == nil {
				t.Fatalf("keyboard missing: %+v", call.Params)
			}
			if call.Params["msg_id"] != "msg-btn" || call.Params["msg_seq"] == nil {
				t.Fatalf("passive ticket missing: %+v", call.Params)
			}
		})
	}

	t.Run("markdown-keeps-msg_type2", func(t *testing.T) {
		cmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: group,
			Message: effect.Message{Markdown: "## title", Buttons: buttons},
		})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		md, _ := call.Params["markdown"].(map[string]any)
		if call.Params["msg_type"] != float64(2) || md["content"] != "## title" || call.Params["keyboard"] == nil {
			t.Fatalf("markdown+buttons call = %+v", call.Params)
		}
	})

	t.Run("channel-text-upgrades-markdown", func(t *testing.T) {
		channel := event.Chat{ID: "c1", ParentID: "g1"}
		cmd, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: channel,
			Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: "channel buttons"}},
				Buttons:  buttons,
			},
		})
		if err != nil {
			t.Fatalf("Encode channel text+buttons: %v", err)
		}
		call := decodeQQCommand(t, cmd)
		md, ok := call.Params["markdown"].(map[string]any)
		if !ok || md["content"] != "channel buttons" || call.Params["keyboard"] == nil {
			t.Fatalf("channel call = %+v", call.Params)
		}
		if _, ok := call.Params["msg_type"]; ok {
			t.Fatalf("channel message must not send msg_type: %+v", call.Params)
		}
	})

	ark := &effect.ARKCard{TemplateID: 23}
	card := &effect.LinkCard{Title: "t", Description: "d", URL: "https://e", ImageURL: "https://e/i.png"}
	unsupported := []struct {
		name string
		chat event.Chat
		msg  effect.Message
	}{
		{"card", group, effect.Message{Card: card, Buttons: buttons}},
		{"media", group, effect.Message{
			Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://e/a.png"}},
			Buttons:  buttons,
		}},
		{"ark", group, effect.Message{ARK: ark, Buttons: buttons}},
		{"stream", c2c, effect.Message{
			Stream:  &effect.StreamSpec{ID: "s1", Seq: 0, Final: true},
			Buttons: buttons,
		}},
		{"channel-media", event.Chat{ID: "c1", ParentID: "g1"}, effect.Message{
			Segments: []event.Segment{{Type: event.SegmentImage, URL: "https://e/a.png"}},
			Buttons:  buttons,
		}},
		{"channel-ark", event.Chat{ID: "c1", ParentID: "g1"}, effect.Message{ARK: ark, Buttons: buttons}},
	}
	for _, tc := range unsupported {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			cmd, err := a.Encode(effect.Effect{Action: effect.ActionSend, Chat: tc.chat, Message: tc.msg})
			if !errors.Is(err, transport.ErrNotSupported) {
				t.Fatalf("err = %v, want ErrNotSupported", err)
			}
			if len(cmd.Payload) != 0 || len(cmd.Headers) != 0 {
				t.Fatalf("rejected command must be empty: %+v", cmd)
			}
		})
	}

	t.Run("reject-oversize-text", func(t *testing.T) {
		long := strings.Repeat("长", maxMarkdownBytes)
		if _, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: group,
			Message: effect.Message{
				Segments: []event.Segment{{Type: event.SegmentText, Text: long}},
				Buttons:  buttons,
			},
		}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("oversize text+buttons err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("reject-oversize-markdown-no-plain-fallback", func(t *testing.T) {
		long := "# " + strings.Repeat("长", maxMarkdownBytes)
		if _, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: group,
			Message: effect.Message{Markdown: long, Buttons: buttons},
		}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("oversize markdown+buttons err = %v, want ErrNotSupported", err)
		}
	})

	t.Run("reject-buttons-without-content", func(t *testing.T) {
		if _, err := a.Encode(effect.Effect{
			Action: effect.ActionSend, Chat: group,
			Message: effect.Message{Buttons: buttons},
		}); !errors.Is(err, transport.ErrNotSupported) {
			t.Fatalf("buttons-only err = %v, want ErrNotSupported", err)
		}
	})
}
