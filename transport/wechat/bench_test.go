package wechat

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchWechatAdapter(b *testing.B) *Adapter {
	b.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:   "bot",
		Mode:    ModeWS,
		Secret:  "bench-secret",
	})
	if err != nil {
		b.Fatal(err)
	}
	a.putReplyTicket("reply-1", &replyTicket{url: "https://example.com/reply", expires: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)})
	return a
}

// BenchmarkWechatDecode 测量企业微信回调消息解码：单个 goroutine，负载为
// 带引用文本与图片的群文本 JSON，测量 JSON 反序列化、媒体/引用/会话字段映射与
// Event 构造延迟和分配。
func BenchmarkWechatDecode(b *testing.B) {
	a := benchWechatAdapter(b)
	payload := []byte(`{"msgid":"m1","msgtype":"text","chattype":"group","chatid":"g1","from":{"userid":"u1"},"createtime":1700000000,"text":{"content":"hello from benchmark"},"quote":{"type":"text","text":{"content":"quoted"}}}`)
	d := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: payload}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.Decode(d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWechatEncode 测量企业微信出站 Effect 编码（ws 主动推送路径）：
// 单个 goroutine，分别覆盖 Markdown 文本、带按钮模板卡片与带图片媒体的发送，
// 测量头部/正文构造与 JSON wire 编码成本；不执行网络 Send。
func BenchmarkWechatEncode(b *testing.B) {
	a := benchWechatAdapter(b)
	chat := event.Chat{ID: "g1", IsGroup: true}
	cases := []struct {
		name string
		eff  effect.Effect
	}{
		{
			name: "Markdown",
			eff: effect.Effect{
				Action:  effect.ActionSend,
				Chat:    chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}}},
			},
		},
		{
			name: "TemplateCard",
			eff: effect.Effect{
				Action: effect.ActionSend,
				ID:     "effect-1",
				Chat:   chat,
				Message: effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}},
					Buttons:  []effect.Button{{ID: "ok", Label: "OK", Style: effect.ButtonPrimary}},
				},
			},
		},
		{
			name: "Image",
			eff: effect.Effect{
				Action:  effect.ActionSend,
				ReplyTo: "reply-1",
				Chat:    event.Chat{ID: "u1", IsDM: true},
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentText, Text: "caption"},
					{Type: event.SegmentImage, URL: "https://example.com/a.png", Name: "a.png", MIME: "image/png"},
				}},
			},
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := a.Encode(tc.eff); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
