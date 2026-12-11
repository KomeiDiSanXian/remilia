package effect

import "context"

// EpochSetter 由需要 lease fencing epoch 的 HA outbox 实现。
type EpochSetter interface {
	SetEpoch(epoch uint64)
}

// Starter 由两阶段打开的 outbox 实现：Open 只建立连接，拿到租约后再 Start 发送。
type Starter interface {
	Start(ctx context.Context) error
}
