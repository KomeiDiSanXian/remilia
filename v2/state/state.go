// Package state 定义 v2 的键值状态接口。
package state

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound 表示 key 不存在。
	ErrNotFound = errors.New("state: not found")
	// ErrCASMismatch 表示 CAS 期望值不匹配。
	ErrCASMismatch = errors.New("state: cas mismatch")
)

// Opt 是 Put 的可选参数。
type Opt func(*putOptions)

type putOptions struct {
	ttl time.Duration
}

// WithTTL 设置条目过期时间。
func WithTTL(ttl time.Duration) Opt {
	return func(o *putOptions) {
		o.ttl = ttl
	}
}

// TTL 返回 Opt 组合后的过期时间；<=0 表示不过期。
func TTL(opts ...Opt) time.Duration {
	var o putOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o.ttl
}

// KV 是 List 的返回项。
type KV struct {
	Key   string `json:"key"`
	Value []byte `json:"value"`
}

// Store 是带命名空间的键值状态接口。
//
// 只保证单 key 线性一致与 CAS；跨 key 事务通过 outbox + 幂等实现。
type Store interface {
	Get(ctx context.Context, namespace, key string) ([]byte, error)
	Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error
	CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error)
	Delete(ctx context.Context, namespace, key string) error
	List(ctx context.Context, namespace, prefix string, limit int) ([]KV, error)
}
