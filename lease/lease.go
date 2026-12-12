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
)

// Lease 是一次所有权声明。
type Lease struct {
	Key     string    `json:"key"`
	Owner   string    `json:"owner"`
	Epoch   uint64    `json:"epoch"`
	Expires time.Time `json:"expires"`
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
