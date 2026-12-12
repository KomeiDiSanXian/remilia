// Package redisstore 是共享（HA）场景的 state.Store 实现。
//
// 键布局：<prefix><namespace>:<key>。值按原始字节保存，TTL 使用 Redis PX。
// CAS 通过 Lua 保证原子性，并在更新时保留原 TTL。
package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Config 是 Store 配置。
type Config struct {
	Addr     string
	Username string
	Password string
	DB       int
	Client   *redis.Client
	Prefix   string
}

// Store 是 Redis 后端状态存储。
type Store struct {
	client *redis.Client
	owns   bool
	prefix string
}

var casScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
local expectMissing = ARGV[1] == '1'
if expectMissing then
  if cur then return 0 end
else
  if not cur or cur ~= ARGV[2] then return 0 end
end
local ttl = redis.call('PTTL', KEYS[1])
redis.call('SET', KEYS[1], ARGV[3])
if ttl > 0 then redis.call('PEXPIRE', KEYS[1], ttl) end
return 1
`)

// Open 连接 Redis。
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "state:"
	}
	client := cfg.Client
	owns := false
	if client == nil {
		if cfg.Addr == "" {
			cfg.Addr = "127.0.0.1:6379"
		}
		client = redis.NewClient(&redis.Options{
			Addr:     cfg.Addr,
			Username: cfg.Username,
			Password: cfg.Password,
			DB:       cfg.DB,
		})
		owns = true
	}
	if err := client.Ping(ctx).Err(); err != nil {
		if owns {
			_ = client.Close()
		}
		return nil, fmt.Errorf("redisstore: ping: %w", err)
	}
	return &Store{client: client, owns: owns, prefix: cfg.Prefix}, nil
}

// Get 实现 state.Store。
func (s *Store) Get(ctx context.Context, ns, key string) ([]byte, error) {
	if err := validate(ns, key); err != nil {
		return nil, err
	}
	raw, err := s.client.Get(ctx, s.k(ns, key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, state.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("redisstore: get: %w", err)
	}
	return raw, nil
}

// Put 实现 state.Store。
func (s *Store) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	if err := validate(ns, key); err != nil {
		return err
	}
	ttl := state.TTL(opts...)
	var err error
	if ttl > 0 {
		err = s.client.Set(ctx, s.k(ns, key), value, ttl).Err()
	} else {
		err = s.client.Set(ctx, s.k(ns, key), value, 0).Err()
	}
	if err != nil {
		return fmt.Errorf("redisstore: put: %w", err)
	}
	return nil
}

// CAS 实现 state.Store；old 为 nil 表示期望 key 不存在。
func (s *Store) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	if err := validate(ns, key); err != nil {
		return false, err
	}
	missing := "0"
	if old == nil {
		missing = "1"
	}
	res, err := casScript.Run(ctx, s.client, []string{s.k(ns, key)}, missing, old, new).Int()
	if err != nil {
		return false, fmt.Errorf("redisstore: cas: %w", err)
	}
	return res == 1, nil
}

// Delete 实现 state.Store。
func (s *Store) Delete(ctx context.Context, ns, key string) error {
	if err := validate(ns, key); err != nil {
		return err
	}
	if err := s.client.Del(ctx, s.k(ns, key)).Err(); err != nil {
		return fmt.Errorf("redisstore: delete: %w", err)
	}
	return nil
}

// List 实现 state.Store；使用 SCAN，不保证全局快照。
func (s *Store) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	if ns == "" {
		return nil, errors.New("redisstore: namespace is required")
	}
	pattern := s.k(ns, prefix) + "*"
	base := s.prefix + ns + ":"
	var out []state.KV
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, pattern, 128).Result()
		if err != nil {
			return nil, fmt.Errorf("redisstore: scan: %w", err)
		}
		for _, key := range keys {
			raw, err := s.client.Get(ctx, key).Bytes()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("redisstore: list get: %w", err)
			}
			out = append(out, state.KV{Key: strings.TrimPrefix(key, base), Value: raw})
			if limit > 0 && len(out) >= limit {
				return out, nil
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

// Close 关闭自建 client。
func (s *Store) Close() error {
	if s.owns {
		return s.client.Close()
	}
	return nil
}

func (s *Store) k(ns, key string) string {
	return s.prefix + ns + ":" + key
}

func validate(ns, key string) error {
	if ns == "" {
		return errors.New("redisstore: namespace is required")
	}
	if key == "" {
		return errors.New("redisstore: key is required")
	}
	return nil
}

// TTL 返回 key 的剩余 TTL，用于诊断。
func (s *Store) TTL(ctx context.Context, ns, key string) (time.Duration, error) {
	return s.client.PTTL(ctx, s.k(ns, key)).Result()
}
