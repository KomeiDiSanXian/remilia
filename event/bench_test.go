package event

import (
	"strconv"
	"testing"
	"time"
)

// benchEvent 构造一份包含文本、@、图片和平台引用的代表性群消息事件。
func benchEvent() Event {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return Event{
		Schema:     SchemaVersion,
		ID:         "event-bench-1",
		DedupKey:   "dedup-bench-1",
		NativeID:   "msg-1",
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		Kind:       KindGroupMessage,
		OccurredAt: at,
		ReceivedAt: at,
		Chat:       Chat{ID: "20002", Name: "bench-chat", IsGroup: true},
		Sender:     User{ID: "30003", DisplayName: "alice", GroupRole: GroupRoleMember},
		Segments: []Segment{
			{Type: SegmentText, Text: "hello world from benchmark"},
			{Type: SegmentMention, UserID: "10001", Name: "bot"},
			{Type: SegmentImage, URL: "https://example.com/a.png", MIME: "image/png"},
		},
		Caps: Caps{MentionAware: true, Mentions: []User{{ID: "10001", DisplayName: "bot"}}},
	}
}

// BenchmarkEventMarshal 测量 event.Event JSON wire 编码：单个 goroutine，
// 负载为包含 3 个 segment、caps 与时间字段的代表性群消息，测量每次 Marshal
// 的延迟与分配。
func BenchmarkEventMarshal(b *testing.B) {
	ev := benchEvent()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Marshal(ev); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEventUnmarshal 测量 event.Event JSON wire 解码：单个 goroutine，
// 输入为 BenchmarkEventMarshal 生成的同一份群消息 wire 字节，测量每次 Unmarshal
// 的延迟与分配。
func BenchmarkEventUnmarshal(b *testing.B) {
	raw, err := Marshal(benchEvent())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Unmarshal(raw); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEventContentAndCommand 测量从 segment 拼接内容并解析命令开销：
// 单个 goroutine，负载为 3 个 segment 的群消息，每次迭代分别执行 Content 与
// Command，测量文本投影与首 token 解析对象。
func BenchmarkEventContentAndCommand(b *testing.B) {
	ev := benchEvent()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Content(ev)
		_ = Command(ev)
	}
}

// BenchmarkEventMakeDedupKey 测量去重键构造：单个 goroutine，固定 5 个字段
// 输入，测量拼接 + SHA-256 摘要对象，不涉及存储或 I/O。
func BenchmarkEventMakeDedupKey(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = MakeDedupKey("default", "onebot", "10001", "20002", "msg-"+strconv.Itoa(i))
	}
}
