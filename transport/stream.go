package transport

import (
	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

// CapabilitiesOf 返回 v 声明的平台能力。
//
// v 可以是 Codec、Sink 或任何适配器句柄；未实现 CapabilityReporter 时返回
// 零值（即不支持流式等可选能力）。
func CapabilitiesOf(v any) Capabilities {
	if reporter, ok := v.(CapabilityReporter); ok {
		return reporter.Capabilities()
	}
	return Capabilities{}
}

// StreamFallback 应用“适配器不支持流式消息”时的统一降级策略（#184）。
//
// 流式分片的正文是累计快照，因此：
//
//   - 适配器声明 Capabilities.Stream 时原样通过；
//   - 未声明时丢弃非 Final 分片，返回 ok=false，调用方必须把它当作已成功
//     处理（不重试、不进 DLQ）；
//   - 未声明时 Final 分片清除 Message.Stream 后作为普通消息发送，正文就是
//     完整快照，其他平台无需实现流式也能收到一条完整消息。
//
// 如果 handler 没有产出 Final 分片，整条流不会发送任何内容；这是刻意选择，
// 避免把每个增量都当普通消息刷屏。handler 必须保证最终发出 Final（可以带
// 与上一分片相同的快照）。
func StreamFallback(caps Capabilities, e effect.Effect) (effect.Effect, bool) {
	if e.Message.Stream == nil || caps.Stream {
		return e, true
	}
	if !e.Message.Stream.Final {
		return effect.Effect{}, false
	}
	e.Message.Stream = nil
	return e, true
}
