package milky

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func benchMilkyAdapter(b *testing.B) *Adapter {
	b.Helper()
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: "http://127.0.0.1:3000",
	})
	if err != nil {
		b.Fatal(err)
	}
	return a
}

// BenchmarkMilkyDecode 测量 Milky message_receive 事件解码：单个 goroutine，
// 负载为带文本/mention/图片 3 个 segment 的群消息 JSON，测量 envelope 与消息体
// 反序列化、成员字段映射与 Event 构造延迟和分配。
func BenchmarkMilkyDecode(b *testing.B) {
	a := benchMilkyAdapter(b)
	d := transport.Delivery{Receipt: "r1", Raw: transport.RawEvent{Payload: []byte(messageEnvelope)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.Decode(d); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMilkyEncode 测量 Milky 出站 Effect 编码：单个 goroutine，分别覆盖
// 私聊文本、群文本与带表情回应（reaction）的请求，测量 segment 编码与 JSON
// wire 编码成本；不执行网络 Send。
func BenchmarkMilkyEncode(b *testing.B) {
	a := benchMilkyAdapter(b)
	group := event.Chat{ID: "20002", IsGroup: true}
	private := event.Chat{ID: "30003", IsDM: true}
	cases := []struct {
		name string
		eff  effect.Effect
	}{
		{
			name: "PrivateText",
			eff: effect.Effect{
				Action:  effect.ActionSend,
				Chat:    private,
				Message: effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hello from benchmark"}}},
			},
		},
		{
			name: "GroupTextMention",
			eff: effect.Effect{
				Action: effect.ActionSend,
				Chat:   group,
				Message: effect.Message{Segments: []event.Segment{
					{Type: event.SegmentMention, UserID: "10001"},
					{Type: event.SegmentText, Text: " hello world"},
				}},
			},
		},
		{
			name: "Reaction",
			eff: effect.Effect{
				Action:  effect.ActionReact,
				Chat:    group,
				Message: effect.Message{MessageID: "42", Segments: []event.Segment{{Type: event.SegmentText, Text: "👍"}}},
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
