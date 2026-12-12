// Package redisdedup 实现共享的 worker-side DedupStore。
package redisdedup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Config 是 Redis DedupStore 配置。
type Config struct {
	Addr     string
	Username string
	Password string
	DB       int
	Client   *redis.Client
	Prefix   string
}

// Store 是 Redis DedupStore。
type Store struct {
	client *redis.Client
	owns   bool
	prefix string
}

// Open 连接 Redis。
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "dedup:"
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
		return nil, fmt.Errorf("redisdedup: ping: %w", err)
	}
	return &Store{client: client, owns: owns, prefix: cfg.Prefix}, nil
}

// Claim 尝试占用 key；true 表示首次。
func (s *Store) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if key == "" {
		return false, errors.New("redisdedup: empty key")
	}
	if ttl <= 0 {
		return false, errors.New("redisdedup: ttl must be positive")
	}
	ok, err := s.client.SetNX(ctx, s.prefix+key, "1", ttl).Result()
	if err != nil {
		return false, fmt.Errorf("redisdedup: claim: %w", err)
	}
	return ok, nil
}

// Release 释放 key。
func (s *Store) Release(ctx context.Context, key string) error {
	return s.client.Del(ctx, s.prefix+key).Err()
}

// Close 关闭自建 client。
func (s *Store) Close() error {
	if s.owns {
		return s.client.Close()
	}
	return nil
}
