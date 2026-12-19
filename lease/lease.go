// Package lease 定义账号/分片所有权租约。
package lease

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrHeld 表示 key 已被其他 owner 持有。
	ErrHeld = errors.New("lease: already held")
	// ErrStale 表示 owner/epoch 已过期或被替换。
	ErrStale = errors.New("lease: stale owner or epoch")
	// ErrNotFound 表示 key 没有有效租约。
	ErrNotFound = errors.New("lease: not found")
	// ErrLeaseLost 表示操作期间租约续约失败或已被其他节点抢占（#535）。
	// 续约失败、租约被接管或续约返回存储错误时，持有方必须立即取消操作。
	ErrLeaseLost = errors.New("lease: ownership lost")
)

// ReasonDrained 是计划内 handover 的释放原因（#236）。
// 后端可以忽略该字段；它主要供自定义 Assigner、审计日志和测试观察。
const ReasonDrained = "drained"

// Lease 是一次所有权声明。
type Lease struct {
	Key     string    `json:"key"`
	Owner   string    `json:"owner"`
	Epoch   uint64    `json:"epoch"`
	Expires time.Time `json:"expires"`
	// Reason 是可选的所有权变更原因；Release 时由调用方填写（如 drained）。
	// 不是所有后端都会持久化它，租约校验仍然只看 Owner/Epoch。
	Reason string `json:"reason,omitempty"`
}

// Expired 判断租约是否过期。
func (l Lease) Expired(now time.Time) bool {
	return l.Expires.IsZero() || !now.Before(l.Expires)
}

// Assignment 是 watch 推送的所有权变化。
type Assignment struct {
	Key   string `json:"key"`
	Owner string `json:"owner"`
	Epoch uint64 `json:"epoch"`
}

// Assigner 管理 key 级租约。
type Assigner interface {
	Acquire(ctx context.Context, key string, ttl time.Duration) (Lease, error)
	Renew(ctx context.Context, l Lease) error
	Release(ctx context.Context, l Lease) error
	Watch(ctx context.Context) (<-chan Assignment, error)
}
