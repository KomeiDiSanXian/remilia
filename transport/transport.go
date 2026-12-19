// Package transport 定义 v2 的入站连接、编解码与出站发送接口。
//
// Source/Codec/Sink 是 runtime.Runtime 内部件；插件与 worker 只能看到 effect.Emitter。
package transport

import (
	"context"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// Receipt 是一次入口投递的幂等键。
type Receipt string

// Cursor 是有序流（polling/WS）的平台游标；webhook 可以为空。
type Cursor string

// Pos 是 spool 内部位置，不透明，只由 Spool 实现解释。
//
// 它和 Cursor 是两回事：Cursor 属于平台（Telegram offset 等），Pos 属于 spool
// （WAL seq、Redis Stream ID 等）。
type Pos string

// RawEvent 是平台原始事件与传输头。
type RawEvent struct {
	Payload []byte            `json:"payload"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Delivery 是 spool 持久化的入口记录。
type Delivery struct {
	Receipt Receipt  `json:"receipt"`
	Seq     uint64   `json:"seq"`
	Pos     Pos      `json:"pos,omitempty"`
	Raw     RawEvent `json:"raw"`
	Cursor  *Cursor  `json:"cursor,omitempty"`
	// ReceivedAt 是 spool 首次持久化这条记录的墙钟时间（UTC）。
	//
	// 它只用于历史回放/审计的时间窗口（#231），不参与去重或排序语义；
	// 旧版本写入的记录可能为零值。由 Append 在为零时填充。
	ReceivedAt time.Time `json:"received_at,omitzero"`
}

// RawCommand 是平台相关的出站命令。
type RawCommand struct {
	Account identity.AccountRef `json:"account"`
	ChatID  string              `json:"chat_id"`
	Payload []byte              `json:"payload"`
	Headers map[string]string   `json:"headers,omitempty"`
}

// RateLimits 是账号级配额提示。
type RateLimits struct {
	PerSecond int `json:"per_second,omitempty"`
	Burst     int `json:"burst,omitempty"`
}

// RateLimitedError 表示平台限流；After 是最早可重试时间。
type RateLimitedError struct {
	After   time.Duration
	Message string
}

// Error 实现 error。
func (e *RateLimitedError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = "rate limited"
	}
	if e.After > 0 {
		return fmt.Sprintf("%s (retry after %s)", msg, e.After)
	}
	return msg
}

// RetryAfter 返回平台建议的重试延迟，供 outbox 识别。
func (e *RateLimitedError) RetryAfter() time.Duration { return e.After }

// Source 是账号连接与入站投递接口。
type Source interface {
	Identity() identity.AccountRef
	Connect(ctx context.Context) error
	Recv(ctx context.Context) ([]Delivery, error)
	// Ack 只表示“已 durable，不会丢”，不表示“已处理”。
	Ack(ctx context.Context, receipt Receipt) error
	Nack(ctx context.Context, receipt Receipt, err error) error
	// Shard 是平台级 shard（Discord/QQ），不是 A2 的 chat 分片。
	Shard() (id, total int, ok bool)
	Close(ctx context.Context) error
}

// Codec 负责平台 wire 与 v2 Event/Effect 的转换。
type Codec interface {
	Decode(d Delivery) (event.Event, error)
	Encode(e effect.Effect) (RawCommand, error)
}

// CursorCommitter 由需要显式提交游标的 Source 实现（polling/WebSocket）。
//
// Runtime 在 spool durable append 成功后调用；Ack 只表示“事件已持久化”，
// CursorCommitter 负责推进平台游标（如 Telegram offset、Satori SN）。
type CursorCommitter interface {
	CommitCursor(ctx context.Context, cursor Cursor) error
}

// Sink 是账号级发送器；只由 gateway/runtime.Runtime 持有。
type Sink interface {
	Send(ctx context.Context, cmd RawCommand) (Receipt, error)
	Limits() RateLimits
}
