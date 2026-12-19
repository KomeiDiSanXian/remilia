// Package delivery 定义 spool 与 transport 之间共享的中立投递 wire 类型。
//
// #627：避免 spool -> transport 与 transport 适配器 -> spool 的组级循环依赖。
// transport 包通过类型别名保持原有公共 API 不变。
package delivery

import "time"

// Receipt 是一次平台投递的幂等标识。
type Receipt string

// Cursor 是平台级（polling/WS）游标；webhook 投递时为空。
type Cursor string

// Pos 是 spool 内部位置，不透明，只由 Spool 实现解释。
type Pos string

// RawEvent 是平台原始事件负载与头。
type RawEvent struct {
	Payload []byte            `json:"payload"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Delivery 是 spool 持久化的入站记录。
type Delivery struct {
	Receipt Receipt  `json:"receipt"`
	Seq     uint64   `json:"seq"`
	Pos     Pos      `json:"pos,omitempty"`
	Raw     RawEvent `json:"raw"`
	Cursor  *Cursor  `json:"cursor,omitempty"`
	// ReceivedAt 是 spool 首次持久化或记录入站时间（UTC）。
	ReceivedAt time.Time `json:"received_at,omitzero"`
}
