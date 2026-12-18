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

// defaultCooldownTTL 是 Cooldown 收到非正 TTL 时回退的有限默认冷却时间。
//
// 修复 #366：state.WithTTL(0) 表示永不过期，直接把配置解析得到的 0 或负数
// 透传给 state.WithTTL 会写出永久存在的 handler:sender 键。这里与 Dedup 对
// ttl <= 0 的回退 guard 保持一致，将其归一化为有限默认值；调用方/配置解析
// 应显式处理 <= 0（视为未配置或非法），不要把 0 当作“禁用冷却”传给 Cooldown。
const defaultCooldownTTL = time.Minute

// Cooldown 按 handler + 发送者做冷却；同一 handler 的同一用户 d 内只执行一次。
//
// d <= 0 时不会传给 state.WithTTL(0)（那会产生永久键），而是回退到有限默认值
// defaultCooldownTTL（1 分钟，与 Dedup 的 ttl <= 0 回退模式一致）。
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
	// #366：非正 TTL 归一化为有限默认值，避免 state.WithTTL(0) 永久锁死用户。
	if d <= 0 {
		d = defaultCooldownTTL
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
