package redisstore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Namespaces 实现 state.Exporter。
//
// Redis 键布局为 <prefix><encoded-namespace>:<key>；namespace 中的 '%' 与 ':'
// 分别编码为 %25/%3A，因此可以无损还原 connector:<name> 等 namespace（#535）。
// 空 namespace/key、无分隔符或非法转义的键返回 state.ErrUnsupportedKey，绝不静默忽略。
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	keys, err := s.scanKeys(ctx, escapeGlob(s.prefix)+"*")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for _, full := range keys {
		ns, _, err := s.parseKey(full)
		if err != nil {
			return nil, err
		}
		seen[ns] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for ns := range seen {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out, nil
}

// ExportNamespace 实现 state.Exporter。
func (s *Store) ExportNamespace(ctx context.Context, namespace string) ([]state.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := state.ValidateNamespace(namespace); err != nil {
		return nil, ErrInvalidNamespace(namespace)
	}
	base := s.prefix + encodeNamespace(namespace) + ":"
	keys, err := s.scanKeys(ctx, escapeGlob(base)+"*")
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	fullKeys := make([]string, 0, len(keys))
	relKeys := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	sort.Strings(keys)
	for _, key := range keys {
		if !strings.HasPrefix(key, base) {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		fullKeys = append(fullKeys, key)
		relKeys = append(relKeys, strings.TrimPrefix(key, base))
	}
	if len(fullKeys) == 0 {
		return nil, nil
	}
	values, err := s.client.MGet(ctx, fullKeys...).Result()
	if err != nil {
		return nil, fmt.Errorf("redisstore: export mget: %w", err)
	}
	pipe := s.client.Pipeline()
	ttlCmds := make([]*redis.DurationCmd, len(fullKeys))
	for i, key := range fullKeys {
		ttlCmds[i] = pipe.PTTL(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, fmt.Errorf("redisstore: export pttl: %w", err)
	}
	now := time.Now()
	out := make([]state.Entry, 0, len(fullKeys))
	for i, key := range relKeys {
		raw, ok := values[i].(string)
		if !ok {
			continue
		}
		ttl := ttlCmds[i].Val()
		if ttl == -2 {
			continue
		}
		item := state.Entry{
			Namespace: namespace,
			Key:       key,
			Value:     state.CloneValue([]byte(raw)),
		}
		switch {
		case ttl == -1:
		case ttl <= 0:
			continue
		default:
			t := now.Add(ttl).UTC()
			item.ExpiresAt = &t
		}
		out = append(out, item)
	}
	return out, nil
}

// ReplaceScope 实现 state.Replacer：通过 MULTI/EXEC 原子删除 scope 内旧键并写入新键。
//
// 注意：Redis 事务要求所有键位于同一实例/槽位；redisstore 默认键布局不使用
// hash tag，Redis Cluster 跨槽事务会返回错误且不会留下部分写入。
func (s *Store) ReplaceScope(ctx context.Context, prefix string, entries []state.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	items, err := state.ValidateEntries(prefix, entries)
	if err != nil {
		return err
	}
	pattern := escapeGlob(s.prefix+encodeNamespace(prefix)) + "*"
	oldKeys, err := s.scanKeys(ctx, pattern)
	if err != nil {
		return err
	}
	for _, key := range oldKeys {
		if _, _, err := s.parseKey(key); err != nil {
			return err
		}
	}
	now := time.Now()
	type kv struct {
		key   string
		value []byte
		ttl   time.Duration
	}
	desired := make(map[string]struct{}, len(items))
	writes := make([]kv, 0, len(items))
	for _, item := range items {
		if prefix != "" && !strings.HasPrefix(item.Namespace, prefix) {
			continue
		}
		if item.Expired(now) {
			continue
		}
		full := s.k(item.Namespace, item.Key)
		if _, dup := desired[full]; dup {
			return fmt.Errorf("redisstore: key layout collision for %q", full)
		}
		desired[full] = struct{}{}
		var ttl time.Duration
		if item.ExpiresAt != nil {
			ttl = item.ExpiresAt.Sub(now)
			if ttl <= 0 {
				continue
			}
			if ttl < time.Millisecond {
				ttl = time.Millisecond
			}
		}
		writes = append(writes, kv{key: full, value: state.CloneValue(item.Value), ttl: ttl})
	}
	if len(oldKeys) == 0 && len(writes) == 0 {
		return nil
	}
	_, err = s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		if len(oldKeys) > 0 {
			pipe.Del(ctx, oldKeys...)
		}
		for _, w := range writes {
			pipe.Set(ctx, w.key, w.value, w.ttl)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("redisstore: replace scope: %w", err)
	}
	return nil
}

func (s *Store) scanKeys(ctx context.Context, pattern string) ([]string, error) {
	var keys []string
	var cursor uint64
	for {
		batch, next, err := s.client.Scan(ctx, cursor, pattern, 128).Result()
		if err != nil {
			return nil, fmt.Errorf("redisstore: scan: %w", err)
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return keys, nil
}

func (s *Store) parseKey(full string) (namespace, key string, err error) {
	if !strings.HasPrefix(full, s.prefix) {
		return "", "", &state.UnsupportedKeyError{Key: full}
	}
	rest := strings.TrimPrefix(full, s.prefix)
	idx := strings.IndexByte(rest, ':')
	if idx <= 0 || idx >= len(rest)-1 {
		return "", "", &state.UnsupportedKeyError{Key: full}
	}
	ns, ok := decodeNamespace(rest[:idx])
	if !ok || ns == "" {
		return "", "", &state.UnsupportedKeyError{Key: full}
	}
	return ns, rest[idx+1:], nil
}

// ErrInvalidNamespace 包装 namespace 校验错误并保持与其它后端一致的错误类型。
func ErrInvalidNamespace(string) error {
	return fmt.Errorf("redisstore: namespace is required: %w", state.ErrEmptyNamespace)
}

var (
	_ state.Exporter = (*Store)(nil)
	_ state.Replacer = (*Store)(nil)
)
