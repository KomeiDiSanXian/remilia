package state

import (
	"context"
	"time"
)

// Scoped 返回一个给所有 namespace 加固定前缀的 Store 视图。
//
// 多账号共享同一后端（如 Redis）时，用它隔离每个账号的插件状态：
//
//	store = state.Scoped(redisStore, account.Key())
//
// 修复 #279：TTLCAS/CondDelete 是可选扩展。包装后的视图只在底层 Store 真正
// 实现对应扩展时才暴露它，避免上层误以为 Scoped 的结果支持原子 CAS+TTL。
func Scoped(store Store, prefix string) Store {
	if store == nil || prefix == "" {
		return store
	}
	base := scopedStore{Store: store, prefix: prefix + "/"}
	_, ttl := store.(TTLCAS)
	_, condDelete := store.(CondDelete)
	switch {
	case ttl && condDelete:
		return scopedTTLDelete{scopedStore: base}
	case ttl:
		return scopedTTL{scopedStore: base}
	case condDelete:
		return scopedDelete{scopedStore: base}
	default:
		return base
	}
}

type scopedStore struct {
	Store
	prefix string
}

func (s scopedStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	return s.Store.Get(ctx, s.prefix+namespace, key)
}

func (s scopedStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...Opt) error {
	return s.Store.Put(ctx, s.prefix+namespace, key, value, opts...)
}

func (s scopedStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	return s.Store.CAS(ctx, s.prefix+namespace, key, old, new)
}

func (s scopedStore) Delete(ctx context.Context, namespace, key string) error {
	return s.Store.Delete(ctx, s.prefix+namespace, key)
}

func (s scopedStore) List(ctx context.Context, namespace, keyPrefix string, limit int) ([]KV, error) {
	return s.Store.List(ctx, s.prefix+namespace, keyPrefix, limit)
}

// scopedTTL 只在底层 Store 实现 TTLCAS 时被返回。
type scopedTTL struct{ scopedStore }

func (s scopedTTL) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return s.Store.(TTLCAS).CASWithTTL(ctx, s.prefix+namespace, key, old, new, ttl)
}

// scopedDelete 只在底层 Store 实现 CondDelete 时被返回。
type scopedDelete struct{ scopedStore }

func (s scopedDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	return s.Store.(CondDelete).DeleteIf(ctx, s.prefix+namespace, key, old)
}

// scopedTTLDelete 在底层 Store 同时实现两个扩展时被返回。
type scopedTTLDelete struct{ scopedStore }

func (s scopedTTLDelete) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return s.Store.(TTLCAS).CASWithTTL(ctx, s.prefix+namespace, key, old, new, ttl)
}

func (s scopedTTLDelete) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	return s.Store.(CondDelete).DeleteIf(ctx, s.prefix+namespace, key, old)
}
