// Package state 定义 v2 的键值状态接口。
package state

import (
	"bytes"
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
	// ErrEmptyNamespace 表示 namespace 为空；所有后端统一拒绝。
	ErrEmptyNamespace = errors.New("state: empty namespace")
	// ErrEmptyKey 表示 key 为空；所有后端统一拒绝（List 的 prefix 可以为空）。
	ErrEmptyKey = errors.New("state: empty key")
)

// ValidateNamespace 校验 namespace 非空。
func ValidateNamespace(namespace string) error {
	if namespace == "" {
		return ErrEmptyNamespace
	}
	return nil
}

// ValidateKey 校验 namespace 与 key 非空。
func ValidateKey(namespace, key string) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}
	if key == "" {
		return ErrEmptyKey
	}
	return nil
}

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
//
// 空值与 List 契约（修复 #276）：
//   - “不存在”只能用 ErrNotFound 判断；Get/List 对存在的零长度值一律返回
//     非 nil 的空切片（[]byte{}），与 Put(nil)、Put([]byte{}) 等价。Redis 无法
//     区分 nil 与空串，因此不保留 nil 语义。
//   - List 在所有后端按 key 字节序升序返回，limit > 0 时取排序后的前 limit 条
//     （前缀范围语义一致）；Redis 的 SCAN 结果必须先排序再截断。
//   - 所有方法都必须响应 ctx 取消并返回包装后的 context 错误。
type Store interface {
	Get(ctx context.Context, namespace, key string) ([]byte, error)
	Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error
	CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error)
	Delete(ctx context.Context, namespace, key string) error
	List(ctx context.Context, namespace, prefix string, limit int) ([]KV, error)
}

// TTLCAS 是 Store 的可选扩展：CAS 成功时同时刷新新值的 TTL。
//
// fsm 的代数 CAS 需要“比较 + 写入 + 刷新 TTL”原子完成（修复 #279）；普通
// CAS 无法携带 Opt，因此由后端实现该扩展。未实现时调用方应退化为普通 CAS
// （保留旧 TTL），不要用 CAS + Put 组合，否则会重新引入覆盖窗口。
type TTLCAS interface {
	CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error)
}

// CondDelete 是 Store 的可选扩展：仅当当前值等于 old 时删除 key。
//
// 返回 (false, nil) 表示值已变化或 key 不存在，调用方据此把操作视为过期。
// 未实现时 DeleteIf 退化为 Get + 比较 + Delete（窗口内仍有极小竞争）。
type CondDelete interface {
	DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error)
}

// CASWithTTL 执行带 TTL 刷新的 CAS。
//
// 后端实现 TTLCAS 时是原子的；否则退化为 CAS + Put(WithTTL)。退化路径只应
// 用于创建/覆盖语义（例如 fsm.Begin），不能用于“过期句柄不得覆盖新会话”的
// Save 路径（见 TTLCAS 注释）。
func CASWithTTL(ctx context.Context, store Store, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if ext, ok := store.(TTLCAS); ok {
		return ext.CASWithTTL(ctx, namespace, key, old, new, ttl)
	}
	ok, err := store.CAS(ctx, namespace, key, old, new)
	if !ok || err != nil || ttl <= 0 {
		return ok, err
	}
	// 退化路径不是原子的：先确认值仍是刚写入的内容，再补 TTL，缩小覆盖窗口。
	cur, err := store.Get(ctx, namespace, key)
	if err != nil || !bytes.Equal(cur, new) {
		return true, nil
	}
	return true, store.Put(ctx, namespace, key, new, WithTTL(ttl))
}

// DeleteIf 在值等于 old 时删除 key，用于不破坏新会话的条件删除。
func DeleteIf(ctx context.Context, store Store, namespace, key string, old []byte) (bool, error) {
	if ext, ok := store.(CondDelete); ok {
		return ext.DeleteIf(ctx, namespace, key, old)
	}
	cur, err := store.Get(ctx, namespace, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if !bytes.Equal(cur, old) {
		return false, nil
	}
	return true, store.Delete(ctx, namespace, key)
}

// CloneValue 复制值并把零长度值规范化为非 nil 空切片（修复 #276）。
//
// 各后端在 Get/List 返回值和写入前都应调用它，保证 Put(nil) 与 Put([]byte{})
// 在所有后端产生相同的可观察结果。
func CloneValue(v []byte) []byte {
	if len(v) == 0 {
		return []byte{}
	}
	return append([]byte(nil), v...)
}
