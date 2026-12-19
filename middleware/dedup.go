package middleware

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// middlewareClaimValue 是 Dedup/Cooldown 原子占用键的固定值。
const middlewareClaimValue = "1"

// DedupOption 配置 Dedup。
type DedupOption func(*dedupConfig)

type dedupConfig struct {
	namespace string
	reply     string
}

// WithDedupNamespace 自定义 state namespace（默认 "dedup"）。
func WithDedupNamespace(ns string) DedupOption {
	return func(c *dedupConfig) {
		if ns != "" {
			c.namespace = ns
		}
	}
}

// WithDedupReply 设置重复事件的提示文本；空值表示静默跳过。
func WithDedupReply(text string) DedupOption {
	return func(c *dedupConfig) {
		c.reply = text
	}
}

// Dedup 按 handler + 事件 DedupKey 做幂等；同一事件重投只执行一次。
func Dedup(store state.Store, ttl time.Duration, opts ...DedupOption) engine.Middleware {
	cfg := dedupConfig{namespace: "dedup"}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if store == nil {
		store = state.NewMemory()
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return func(next engine.Handler) engine.Handler {
		return func(c *engine.Context) error {
			// 修复 #283：DedupKey 才是事件的幂等键。空 DedupKey 曾统一拼成
			// "handler:"，导致同一 handler 的所有无键事件（例如 Engine.Process
			// 嵌入方合成的事件）在 TTL 内互相去重；这里直接跳过 dedup。
			if c.Event().DedupKey == "" {
				return next(c)
			}
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("middleware: dedup: %w", err)
			}
			key := c.HandlerID() + ":" + c.Event().DedupKey

			// 修复 #540：Get 只作为重复事件的快路径与错误上抛；真正占用必须
			// 通过 CAS/条件写原子 claim，否则并发 Get 同时未命中后会分别在
			// Put 后执行 handler，造成重复副作用。
			if _, err := store.Get(ctx, cfg.namespace, key); err == nil {
				return skipDuplicate(c, cfg.reply)
			} else if !errors.Is(err, state.ErrNotFound) {
				return fmt.Errorf("middleware: dedup: %w", err)
			}

			claimed, err := claimOnce(ctx, store, cfg.namespace, key, ttl)
			if err != nil {
				if claimed {
					releaseClaim(ctx, store, cfg.namespace, key)
				}
				return fmt.Errorf("middleware: dedup: %w", err)
			}
			if !claimed {
				return skipDuplicate(c, cfg.reply)
			}
			if err := ctx.Err(); err != nil {
				releaseClaim(ctx, store, cfg.namespace, key)
				return fmt.Errorf("middleware: dedup: %w", err)
			}
			return next(c)
		}
	}
}

func skipDuplicate(c *engine.Context, reply string) error {
	if reply == "" {
		return nil
	}
	return c.Reply(event.Segment{Type: event.SegmentText, Text: reply})
}

// claimOnce 原子占用 middleware 幂等/冷却键（Dedup/Cooldown 共用）。
//
// 实现 state.TTLCAS 的后端走原子 CAS+TTL；未实现的自定义 Store 退化为
// CAS(old=nil) put-if-absent 加补 TTL：占用本身仍是跨实例原子的，且不会
// 像 Get+Put 那样出现两个赢家。claim 键在占用期间不会再被其他调用方改写，
// 因此成功后直接 Put 刷新 TTL，无需再做一次校验 Get。
func claimOnce(ctx context.Context, store state.Store, namespace, key string, ttl time.Duration) (bool, error) {
	value := []byte(middlewareClaimValue)
	if ext, ok := store.(state.TTLCAS); ok {
		return ext.CASWithTTL(ctx, namespace, key, nil, value, ttl)
	}
	claimed, err := store.CAS(ctx, namespace, key, nil, value)
	if err != nil || !claimed {
		return claimed, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if err := store.Put(ctx, namespace, key, value, state.WithTTL(ttl)); err != nil {
		return true, err
	}
	return true, nil
}

// releaseClaim 在 claim 成功但后续 TTL/取消失败时尽力回收本次占用，
// 避免留下不带 TTL 的陈旧键永久阻断重试。使用 WithoutCancel 保证取消路径
// 也能完成清理；清理失败只保留原始错误并等待 TTL 自然过期。
func releaseClaim(ctx context.Context, store state.Store, namespace, key string) {
	cleanupCtx := context.WithoutCancel(ctx)
	_, _ = state.DeleteIf(cleanupCtx, store, namespace, key, []byte(middlewareClaimValue))
}
