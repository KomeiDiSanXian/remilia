package effect

import (
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// benchEffect 构造一份带按钮、Markdown 文本与 forward/stream 元数据的代表性出站效果。
func benchEffect() Effect {
	return Effect{
		ID:       "event-1/plugin/0",
		DedupKey: "effect:bench-1",
		ReplyTo:  "dedup-bench-1",
		ShardKey: "default/onebot/10001/chat/20002",
		Action:   ActionSend,
		Target:   "20002",
		Chat:     event.Chat{ID: "20002", IsGroup: true},
		Message: Message{
			Markdown: "**hello** from benchmark",
			Segments: []event.Segment{
				{Type: event.SegmentText, Text: "hello world"},
				{Type: event.SegmentImage, URL: "https://example.com/a.png", MIME: "image/png"},
			},
			Buttons: []Button{{ID: "ok", Label: "OK", Style: ButtonPrimary}},
			Embeds:  []Embed{{Title: "bench", Description: "effect wire payload"}},
		},
	}
}

// BenchmarkEffectWireMarshal 测量 effect.Effect JSON wire 编码（outbox/日志
// 帧与 gateway 共用的 jsonx 路径）：单个 goroutine，负载为带 2 个 segment、
// 1 个按钮和 1 个 embed 的发送效果，测量每次 Marshal 延迟与分配。
func BenchmarkEffectWireMarshal(b *testing.B) {
	e := benchEffect()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := jsonx.Marshal(e); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEffectWireUnmarshal 测量 effect.Effect JSON wire 解码：单个
// goroutine，输入为同一份代表性发送效果的编码字节，测量每次 Unmarshal 延迟与分配。
func BenchmarkEffectWireUnmarshal(b *testing.B) {
	raw, err := jsonx.Marshal(benchEffect())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var e Effect
		if err := jsonx.Unmarshal(raw, &e); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEffectValidate 测量 Effect.Validate：单个 goroutine，输入为合法
// 发送效果（含网络媒体 URL 与 reply target），测量字段/目标校验成本。
func BenchmarkEffectValidate(b *testing.B) {
	e := benchEffect()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := e.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEffectKeys 测量 outbox 键派生：单个 goroutine，每次迭代分别构造
// dedup key 与 shard key，测量拼接/摘要对象（含 identity guard).
func BenchmarkEffectKeys(b *testing.B) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = MakeDedupKey("dedup-"+strconv.Itoa(i), "handler", 0)
		_ = MakeShardKey(account, "20002")
	}
}
