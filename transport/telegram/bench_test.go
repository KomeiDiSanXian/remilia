package telegram

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchTelegramAdapter(b *testing.B) *Adapter {
	b.Helper()
	a, err := New(Config{
		Account:     identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:       "TOKEN",
		BaseURL:     "http://127.0.0.1:1",
		PollTimeout: time.Second,
	})
	if err != nil {
		b.Fatal(err)
	}
	return a
}

// BenchmarkTelegramDecode 测量 Telegram Update 解码：单个 goroutine，负载为
// 带 mention 实体与 photo 的群消息 JSON，测量 JSON 反序列化、实体/媒体映射与
// Event 构造延迟和分配。
func BenchmarkTelegramDecode(b *testing.B) {
	a := benchTelegramAdapter(b)
	payload := []byte(`{"update_id":7,"message":{"message_id":42,"date":1700000000,"chat":{"id":-1001,"type":"supergroup","title":"g"},"from":{"id":5,"first_name":"Alice","username":"alice"},"text":"@bot hello","entities":[{"type":"mention","offset":0,"length":4}],"photo":[{"file_id":"small"},{"file_id":"big"}]}}`)
	d := transport.Delivery{Receipt: "tg:7", Raw: transport.RawEvent{Payload: payload}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.Decode(d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTelegramEncode 测量出站 Effect 编码为 Telegram API 调用：
// 单个 goroutine，分别覆盖纯文本发送与带 Markdown/按钮的发送，测量参数构造与
// JSON wire 编码成本；不执行网络 Send。
func BenchmarkTelegramEncode(b *testing.B) {
	a := benchTelegramAdapter(b)
	chat := event.Chat{ID: "-1001", IsGroup: true}
	cases := []struct {
		name string
		eff  effect.Effect
	}{
		{
			name: "Text",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   chat,
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentText, Text: "hello from benchmark"},
				}},
			},
		},
		{
			name: "MarkdownButtons",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   chat,
				Message: effect.Message{
					Markdown: "**hello**",
					Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}},
					Buttons:  []effect.Button{{ID: "ok", Label: "OK", Style: effect.ButtonPrimary}},
				},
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
