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
	// ErrCASMismatch 是旧版内存后端在 CAS 期望值不匹配时返回的错误。
	//
	// Deprecated: CAS 期望值不匹配现在统一返回 (false, nil)，仅为兼容旧调用方保留。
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
// CAS 的期望值不匹配（old != nil 但 key 不存在、old == nil 但 key 已存在、
// 当前值与 old 不等）都视为正常结果，所有后端统一返回 (false, nil)；
// 只有上下文取消或存储错误才返回 error（修复 #230）。
type Store interface {
	Get(ctx context.Context, namespace, key string) ([]byte, error)
	Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error
	CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error)
	Delete(ctx context.Context, namespace, key string) error
	List(ctx context.Context, namespace, prefix string, limit int) ([]KV, error)
}
