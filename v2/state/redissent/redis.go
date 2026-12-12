// Package redissent 提供跨进程的 SentStore，用于抑制 HA 接管后的重复发送。
package redissent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Config 是 Redis SentStore 配置。
type Config struct {
	Addr     string
	Username string
	Password string
	DB       int
	Client   *redis.Client
	Prefix   string
}

// Store 是 Redis SentStore。
type Store struct {
	client *redis.Client
	owns   bool
	prefix string
}

// Open 连接 Redis。
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "sent:"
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
		return nil, fmt.Errorf("redissent: ping: %w", err)
	}
	return &Store{client: client, owns: owns, prefix: cfg.Prefix}, nil
}

// Seen 报告 key 是否存在。
func (s *Store) Seen(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, errors.New("redissent: empty key")
	}
	n, err := s.client.Exists(ctx, s.prefix+key).Result()
	if err != nil {
		return false, fmt.Errorf("redissent: seen: %w", err)
	}
	return n > 0, nil
}

// Mark 写入 key，TTL 必须为正。
func (s *Store) Mark(ctx context.Context, key string, ttl time.Duration) error {
	if key == "" {
		return errors.New("redissent: empty key")
	}
	if ttl <= 0 {
		return errors.New("redissent: ttl must be positive")
	}
	if err := s.client.Set(ctx, s.prefix+key, "1", ttl).Err(); err != nil {
		return fmt.Errorf("redissent: mark: %w", err)
	}
	return nil
}

// Close 关闭自建 client。
func (s *Store) Close() error {
	if s.owns {
		return s.client.Close()
	}
	return nil
}
