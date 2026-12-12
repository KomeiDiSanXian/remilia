package effect

import (
	"context"
	"time"
)

// SentStore 记录已经成功发送的效果，用于抑制重放/接管产生的用户可见重复。
//
// Mark 必须在 Send 成功之后调用；反向顺序会在崩溃时丢消息。
type SentStore interface {
	Seen(ctx context.Context, key string) (bool, error)
	Mark(ctx context.Context, key string, ttl time.Duration) error
}

// DedupSend 包装 SendFunc：已发送过的 DedupKey 直接视为成功（由 outbox commit），
// 发送成功后再 Mark。Send 失败不会 Mark，保证可重试。
func DedupSend(store SentStore, next SendFunc, ttl time.Duration) SendFunc {
	if store == nil || ttl <= 0 {
		return next
	}
	return func(ctx context.Context, e Effect) error {
		key := e.DedupKey
		if key == "" {
			return next(ctx, e)
		}
		seen, err := store.Seen(ctx, key)
		if err != nil {
			return err
		}
		if seen {
			return nil
		}
		if err := next(ctx, e); err != nil {
			return err
		}
		// Mark 失败时消息已经发出；返回 nil 让 outbox commit，避免重发。
		_ = store.Mark(ctx, key, ttl)
		return nil
	}
}
