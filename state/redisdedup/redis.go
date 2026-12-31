// Package redisdedup 实现共享的 worker-side DedupStore。
package redisdedup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/state"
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

// Claim 尝试占用 key；true 表示首次或失败后重试。
func (s *Store) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	result, err := s.ClaimStatus(ctx, key, ttl)
	if err != nil {
		return false, err
	}
	return result.Acquired, nil
}

// ClaimStatus 原子地尝试占用 key 并返回 claim 状态（#886）。
//
// 值格式为 in_progress/done/failed（#886）；旧版本写入的 "1" 视为
// in_progress（无法证明已完成，不得据此提交 spool）。
func (s *Store) ClaimStatus(ctx context.Context, key string, ttl time.Duration) (state.ClaimResult, error) {
	if key == "" {
		return state.ClaimResult{}, errors.New("redisdedup: empty key")
	}
	if ttl <= 0 {
		return state.ClaimResult{}, errors.New("redisdedup: ttl must be positive")
	}
	fullKey := s.prefix + key
	for {
		ok, err := s.client.SetNX(ctx, fullKey, string(state.ClaimStateInProgress), ttl).Result()
		if err != nil {
			return state.ClaimResult{}, fmt.Errorf("redisdedup: claim: %w", err)
		}
		if ok {
			return state.ClaimResult{Acquired: true, State: state.ClaimStateInProgress}, nil
		}
		raw, err := s.client.Get(ctx, fullKey).Result()
		if errors.Is(err, redis.Nil) {
			// claim 在 SetNX 与 Get 之间过期：重新竞争。
			if err := ctx.Err(); err != nil {
				return state.ClaimResult{}, err
			}
			continue
		}
		if err != nil {
			return state.ClaimResult{}, fmt.Errorf("redisdedup: claim status: %w", err)
		}
		switch raw {
		case string(state.ClaimStateDone):
			return state.ClaimResult{Acquired: false, State: state.ClaimStateDone}, nil
		case string(state.ClaimStateFailed):
			// failed 状态可重试：删除后重新竞争 in_progress。
			if err := s.client.Del(ctx, fullKey).Err(); err != nil {
				return state.ClaimResult{}, fmt.Errorf("redisdedup: reclaim failed claim: %w", err)
			}
			continue
		default:
			// in_progress 或旧版本值 "1"：视为进行中，不证明已完成。
			return state.ClaimResult{Acquired: false, State: state.ClaimStateInProgress}, nil
		}
	}
}

// MarkClaimDone 标记 handler 已成功完成并刷新 dedup 终态 TTL（#886）。
func (s *Store) MarkClaimDone(ctx context.Context, key string, ttl time.Duration) error {
	if key == "" {
		return errors.New("redisdedup: empty key")
	}
	if ttl <= 0 {
		return errors.New("redisdedup: ttl must be positive")
	}
	if err := s.client.Set(ctx, s.prefix+key, string(state.ClaimStateDone), ttl).Err(); err != nil {
		return fmt.Errorf("redisdedup: mark done: %w", err)
	}
	return nil
}

// MarkClaimFailed 释放失败 claim，使 receipt 可立即重试（#886）。
func (s *Store) MarkClaimFailed(ctx context.Context, key string, _ time.Duration) error {
	return s.Release(ctx, key)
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
