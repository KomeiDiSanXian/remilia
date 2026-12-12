// Package middleware 提供 v2 的可复用 engine.Middleware。
package middleware

import (
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// CooldownOption 配置 Cooldown。
type CooldownOption func(*cooldownConfig)

type cooldownConfig struct {
	namespace string
	message   string
}

// WithCooldownMessage 自定义冷却提示。
func WithCooldownMessage(text string) CooldownOption {
	return func(c *cooldownConfig) {
		if text != "" {
			c.message = text
		}
	}
}

// WithCooldownNamespace 自定义 state namespace（默认 "cooldown"）。
func WithCooldownNamespace(ns string) CooldownOption {
	return func(c *cooldownConfig) {
		if ns != "" {
			c.namespace = ns
		}
	}
}

// Cooldown 按 handler + 发送者做冷却；同一 handler 的同一用户 d 内只执行一次。
func Cooldown(store state.Store, d time.Duration, opts ...CooldownOption) engine.Middleware {
	cfg := cooldownConfig{namespace: "cooldown", message: "操作太频繁，请稍后再试。"}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if store == nil {
		store = state.NewMemory()
	}
	return func(next engine.Handler) engine.Handler {
		return func(c *engine.Context) error {
			key := c.HandlerID() + ":" + c.Event().Sender.ID
			if _, err := store.Get(c.Context(), cfg.namespace, key); err == nil {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: cfg.message})
			}
			if err := store.Put(c.Context(), cfg.namespace, key, []byte("1"), state.WithTTL(d)); err != nil {
				return fmt.Errorf("middleware: cooldown: %w", err)
			}
			return next(c)
		}
	}
}
