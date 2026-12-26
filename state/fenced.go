package state

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotOwned 表示写操作被 lease fencing 拒绝：调用方当前不持有所有权，
// 或上下文绑定的 lease epoch 已不是当前 epoch。
var ErrNotOwned = errors.New("state: ownership not held")

// Ownership 是 fencing 视图的最小契约；*runtime.LeaseFence 等实现满足该接口。
type Ownership interface {
	Owned() bool
	Epoch() uint64
}

type epochContextKey struct{}

// WithEpoch 把一次派发所属的 lease epoch 绑定到 context。
//
// Fenced 包装器在写操作时比较该 epoch 与当前 Ownership.Epoch；
// 旧节点在新 epoch 下重放旧 handler 的迟到写入会被拒绝（#731）。
func WithEpoch(ctx context.Context, epoch uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, epochContextKey{}, epoch)
}

// EpochFromContext 返回 context 绑定的 lease epoch；未绑定时返回 false。
func EpochFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	epoch, ok := ctx.Value(epochContextKey{}).(uint64)
	return epoch, ok
}

// Fenced 包装 store，在每次变更前检查 lease ownership/epoch。
//
// 读操作不检查 ownership（旧 handler 可以完成只读诊断），写操作
// （Put/CAS/CASWithTTL/Delete/DeleteIf）在以下情况返回 ErrNotOwned：
//   - fence 未持有所有权（自围栏/lease 丢失/收尾后）；
//   - context 绑定了旧 epoch（与 fence 当前 epoch 不一致）。
//
// context 已取消时保留底层 context 错误，便于调用方区分取消与围栏拒绝。
// 包装器根据底层 store 能力保留 TTLCAS/CondDelete 扩展，不伪装原子能力。
func Fenced(store Store, fence Ownership) Store {
	if store == nil || fence == nil {
		return store
	}
	base := fencedStore{Store: store, fence: fence}
	_, ttl := store.(TTLCAS)
	_, condDelete := store.(CondDelete)
	switch {
	case ttl && condDelete:
		return fencedTTLDelete{fencedStore: base}
	case ttl:
		return fencedTTL{fencedStore: base}
	case condDelete:
		return fencedDelete{fencedStore: base}
	default:
		return base
	}
}

type fencedStore struct {
	Store
	fence Ownership
}

func (s fencedStore) check(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.fence.Owned() {
		return fmt.Errorf("%w: lease fence not owned", ErrNotOwned)
	}
	if epoch, ok := EpochFromContext(ctx); ok && epoch != s.fence.Epoch() {
		return fmt.Errorf("%w: context lease epoch %d, current epoch %d", ErrNotOwned, epoch, s.fence.Epoch())
	}
	return nil
}

func (s fencedStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func (s fencedStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.Store.CAS(ctx, namespace, key, old, new)
}

func (s fencedStore) Delete(ctx context.Context, namespace, key string) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, key)
}

type fencedTTL struct{ fencedStore }

func (s fencedTTL) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.Store.(TTLCAS).CASWithTTL(ctx, namespace, key, old, new, ttl)
}

type fencedDelete struct{ fencedStore }

func (s fencedDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.Store.(CondDelete).DeleteIf(ctx, namespace, key, old)
}

type fencedTTLDelete struct{ fencedStore }

func (s fencedTTLDelete) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.Store.(TTLCAS).CASWithTTL(ctx, namespace, key, old, new, ttl)
}

func (s fencedTTLDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.Store.(CondDelete).DeleteIf(ctx, namespace, key, old)
}
