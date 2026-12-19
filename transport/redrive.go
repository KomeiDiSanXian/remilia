package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

const (
	// HeaderDLQRedrive 标记 redrive delivery 的 RawEvent.Headers 键。
	HeaderDLQRedrive = "x-remilia-dlq-redrive"
	// DLQRedriveEventV1 是 canonical event.Event JSON payload 的版本值。
	DLQRedriveEventV1 = "event/v1"
)

// RedriveReceipt 从 handler DLQ 记录 ID 生成确定性的新 receipt/幂等键。
func RedriveReceipt(recordID string) Receipt {
	sum := sha256.Sum256([]byte("remilia-dlq-redrive\x00" + recordID))
	return Receipt("dlq-redrive:" + hex.EncodeToString(sum[:]))
}

// NewRedriveDelivery 将 handler DLQ 中的事件包装为 spool delivery。
//
// payload 使用既有 event wire schema（event.Marshal），并设置新 DedupKey=新 receipt；
// runtime 的 redrive-aware codec 解码时同样会把 DedupKey 绑定到 delivery receipt。
func NewRedriveDelivery(ev event.Event, recordID string) (Delivery, error) {
	if recordID == "" {
		return Delivery{}, fmt.Errorf("transport: redrive record id is required")
	}
	receipt := RedriveReceipt(recordID)
	ev.DedupKey = string(receipt)
	ev.Seq = 0
	payload, err := event.Marshal(ev)
	if err != nil {
		return Delivery{}, fmt.Errorf("transport: encode redrive event: %w", err)
	}
	return Delivery{
		Receipt: receipt,
		Raw: RawEvent{
			Payload: payload,
			Headers: map[string]string{
				HeaderDLQRedrive: DLQRedriveEventV1,
			},
		},
	}, nil
}

type redriveCodec struct {
	inner Codec
}

// WithRedrive 包装 Codec：识别带 HeaderDLQRedrive 标记的 spool delivery 并按
// canonical event wire 解码，其余 delivery 原样交给 inner。
func WithRedrive(inner Codec) Codec {
	if inner == nil {
		return nil
	}
	return redriveCodec{inner: inner}
}

func (c redriveCodec) Decode(d Delivery) (event.Event, error) {
	if marker := d.Raw.Headers[HeaderDLQRedrive]; marker != "" {
		if marker != DLQRedriveEventV1 {
			return event.Event{}, fmt.Errorf("transport: unsupported redrive payload version %q", marker)
		}
		ev, err := event.Unmarshal(d.Raw.Payload)
		if err != nil {
			return event.Event{}, fmt.Errorf("transport: decode redrive event: %w", err)
		}
		// 新鲜 receipt 既是 spool 幂等键，也让 handler 内部/下游去重看到新的 DedupKey。
		ev.DedupKey = string(d.Receipt)
		ev.Seq = d.Seq
		return ev, nil
	}
	return c.inner.Decode(d)
}

func (c redriveCodec) Encode(e effect.Effect) (RawCommand, error) {
	return c.inner.Encode(e)
}
