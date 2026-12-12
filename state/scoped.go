package state

import "context"

// Scoped 返回一个给所有 namespace 加固定前缀的 Store 视图。
//
// 多账号共享同一后端（如 Redis）时，用它隔离每个账号的插件状态：
//
//	store = state.Scoped(redisStore, account.Key())
func Scoped(store Store, prefix string) Store {
	if store == nil || prefix == "" {
		return store
	}
	return scopedStore{Store: store, prefix: prefix + "/"}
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
