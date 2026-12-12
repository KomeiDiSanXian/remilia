package middleware

import (
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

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
			key := c.HandlerID() + ":" + c.Event().DedupKey
			if key == ":" {
				return next(c)
			}
			if _, err := store.Get(c.Context(), cfg.namespace, key); err == nil {
				if cfg.reply != "" {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: cfg.reply})
				}
				return nil
			}
			if err := store.Put(c.Context(), cfg.namespace, key, []byte("1"), state.WithTTL(ttl)); err != nil {
				return fmt.Errorf("middleware: dedup: %w", err)
			}
			return next(c)
		}
	}
}
