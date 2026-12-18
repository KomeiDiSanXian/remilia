package discord

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchDiscordAdapter(b *testing.B) *Adapter {
	b.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "discord", Account: "1"},
		Token:   "tok",
	})
	if err != nil {
		b.Fatal(err)
	}
	return a
}

// BenchmarkDiscordDecode 测量 Discord gateway wireEvent 解码：单个 goroutine，
// 负载为带 1 个图片附件的 message_create JSON，测量 JSON 反序列化、附件类型
// 映射与 Event 构造延迟和分配。
func BenchmarkDiscordDecode(b *testing.B) {
	a := benchDiscordAdapter(b)
	payload := []byte(`{"type":"message_create","message":{"id":"m1","channel_id":"c1","guild_id":"g1","content":"hello","author":{"id":"u1","username":"alice"},"attachments":[{"id":"a1","url":"https://example.com/a.png","filename":"a.png","content_type":"image/png","size":1024}]},"channel_id":"c1","guild_id":"g1"}`)
	d := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: payload}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.Decode(d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDiscordEncode 测量 Discord 出站 Effect 编码：单个 goroutine，
// 分别覆盖文本发送、带按钮/Embed 的消息与编辑消息，测量参数 map 构造及 JSON
// wire 编码成本；不执行网络 Send。
func BenchmarkDiscordEncode(b *testing.B) {
	a := benchDiscordAdapter(b)
	chat := event.Chat{ID: "c1", ParentID: "g1", IsGroup: true}
	cases := []struct {
		name string
		eff  effect.Effect
	}{
		{
			name: "Text",
			eff: effect.Effect{
				Action:  effect.ActionSend,
				Chat:    chat,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}}},
			},
		},
		{
			name: "ButtonsEmbeds",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   chat,
				Message: effect.Message{
					Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}},
					Buttons:  []effect.Button{{ID: "ok", Label: "OK", Style: effect.ButtonPrimary}},
					Embeds:   []effect.Embed{{Title: "bench", Description: "effect payload"}},
				},
			},
		},
		{
			name: "Edit",
			eff: effect.Effect{
				Action:  effect.ActionEdit,
				Chat:    chat,
				Message: effect.Message{MessageID: "m1", Segments: []event.Segment{{Type: event.SegmentText, Text: "edited"}}},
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
