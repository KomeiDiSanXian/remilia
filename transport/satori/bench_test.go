package satori

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchSatoriAdapter(b *testing.B) *Adapter {
	b.Helper()
	a, err := New(Config{
		Account:   identity.AccountRef{Tenant: "t", Platform: "satori", Account: "1"},
		ServerURL: "http://127.0.0.1:5140",
		Token:     "tok",
	})
	if err != nil {
		b.Fatal(err)
	}
	return a
}

// BenchmarkSatoriDecode 测量 Satori 事件解码：单个 goroutine，负载为包含
// <at> 提及与 <img> 图片元素的 message-created JSON，测量 JSON 反序列化、
// 内容元素解析、mention caps 填充与 Event 构造延迟和分配。
func BenchmarkSatoriDecode(b *testing.B) {
	a := benchSatoriAdapter(b)
	d := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte(sampleEvent)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.Decode(d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSatoriEncode 测量 Satori 出站 Effect 编码：单个 goroutine，
// 分别覆盖带 mention/图片/按钮/Embed 的发送与编辑消息，测量元素内容序列化与
// JSON wire 编码成本；不执行网络 Send。
func BenchmarkSatoriEncode(b *testing.B) {
	a := benchSatoriAdapter(b)
	chat := event.Chat{ID: "c1", IsGroup: true}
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
			name: "RichContent",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   chat,
				Message: effect.Message{
					Segments: []event.Segment{
						{Type: event.SegmentText, Text: "hello <world> "},
						{Type: event.SegmentMention, UserID: "10001"},
					},
					Buttons: []effect.Button{{ID: "ok", Label: "OK", Style: effect.ButtonPrimary}},
					Embeds:  []effect.Embed{{Title: "bench", Description: "effect payload"}},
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
