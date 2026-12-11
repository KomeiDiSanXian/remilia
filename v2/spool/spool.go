// Package spool 定义 v2 的入口持久化队列。
package spool

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Stats 是 spool 的运行计数。
type Stats struct {
	Appended  uint64 `json:"appended"`
	Deduped   uint64 `json:"deduped"`
	Committed uint64 `json:"committed"`
	Pending   uint64 `json:"pending"`
}

// Spool 持久化入口 delivery。
//
// Append 必须在返回前 durable；Commit 表示“效果已进入 outbox”，不表示已发送。
type Spool interface {
	Append(ctx context.Context, d transport.Delivery) (transport.Receipt, error)
	Read(ctx context.Context, from transport.Cursor) ([]transport.Delivery, error)
	Commit(ctx context.Context, receipt transport.Receipt) error
	Replay(ctx context.Context) (<-chan transport.Delivery, error)
	Stats() Stats
}
