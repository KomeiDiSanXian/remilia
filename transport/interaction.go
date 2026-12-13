package transport

import (
	"context"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// InteractionAcker 由需要在平台截止时间内先行 ACK 交互事件的适配器实现。
//
// Runtime 在把 KindInteraction 事件交给 engine 之前调用它（带短超时兜底），
// 业务 handler 继续在 chat worker 中异步执行；因此慢 handler 不会拖过平台
// 的 3 秒（Discord）/5 秒（企业微信）截止时间。AckInteraction 只负责“平台
// 侧已经收到交互”，不返回业务结果。
//
// 已经在入站路径完成 ACK 的适配器（Discord deferred 响应、企业微信 webhook
// HTTP 200）实现为空操作即可：重复 ACK 会被平台拒绝，Runtime 只要求调用是
// 幂等的。未实现该接口的平台不受影响，事件直接进入 engine。
type InteractionAcker interface {
	AckInteraction(ctx context.Context, ev event.Event) error
}
