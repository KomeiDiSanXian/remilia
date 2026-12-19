package interaction

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Registry 在 state.Store 上持久化交互回调记录。
//
// Registry 不做绑定校验之外的业务判断：Register 负责写入与 TTL，Check 只读
// 校验，Consume 先校验再按单次使用语义做 CAS 消费。并发点击时 CAS 保证只有
// 一个调用者能消费单次 token，其余返回 ErrReplayed。
type Registry struct {
	store state.Store
	now   func() time.Time
}

// NewRegistry 创建 Registry；store 为 nil 时退化为内存后端（仅测试/单机）。
func NewRegistry(store state.Store) *Registry {
	if store == nil {
		store = state.NewMemory()
	}
	return &Registry{store: store, now: time.Now}
}

// SetClock 注入时间源（测试/离线回放用）；nil 表示保持 time.Now。
func (r *Registry) SetClock(now func() time.Time) *Registry {
	if r != nil && now != nil {
		r.now = now
	}
	return r
}

// Store 返回底层状态存储。
func (r *Registry) Store() state.Store {
	if r == nil {
		return nil
	}
	return r.store
}

// Register 持久化一条回调记录并返回补全了 Token 的记录。
//
// Token 为空时随机生成；Expires 为零时按 DefaultTTL 补齐；已过期的记录会
// 直接返回 ErrExpired，避免注册一个永远无法点击的按钮。
func (r *Registry) Register(ctx context.Context, rec Record) (Record, error) {
	if r == nil || r.store == nil {
		return Record{}, errors.New("interaction: registry is not configured")
	}
	if rec.Token == "" {
		token, err := NewToken()
		if err != nil {
			return Record{}, fmt.Errorf("interaction: generate token: %w", err)
		}
		rec.Token = token
	}
	now := r.now()
	if rec.Expires.IsZero() {
		rec.Expires = now.Add(DefaultTTL)
	}
	ttl := rec.Expires.Sub(now)
	if ttl <= 0 {
		return Record{}, ErrExpired
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return Record{}, fmt.Errorf("interaction: encode record: %w", err)
	}
	if err := r.store.Put(ctx, Namespace, Key(rec.Token), raw, state.WithTTL(ttl)); err != nil {
		return Record{}, fmt.Errorf("interaction: persist token: %w", err)
	}
	return rec, nil
}

// Get 读取一条记录；不存在返回 ErrUnknown，过期返回 ErrExpired。
func (r *Registry) Get(ctx context.Context, token string) (Record, error) {
	if token == "" {
		return Record{}, ErrUnknown
	}
	if r == nil || r.store == nil {
		return Record{}, ErrUnknown
	}
	raw, err := r.store.Get(ctx, Namespace, Key(token))
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return Record{}, ErrUnknown
		}
		return Record{}, fmt.Errorf("interaction: read token: %w", err)
	}
	var rec Record
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return Record{}, fmt.Errorf("interaction: decode token: %w", err)
	}
	if rec.Token == "" {
		rec.Token = token
	}
	if rec.Expired(r.now()) {
		return Record{}, ErrExpired
	}
	return rec, nil
}

// Check 只校验绑定与过期，不消费记录。
func (r *Registry) Check(rec Record, claim Claim) error {
	if rec.Expired(r.now()) {
		return ErrExpired
	}
	if rec.SingleUse && !rec.ConsumedAt.IsZero() {
		return ErrReplayed
	}
	if rec.User != "" && rec.User != claim.User {
		return ErrWrongUser
	}
	if rec.Chat != "" && rec.Chat != claim.Chat {
		return ErrWrongChat
	}
	return nil
}

// Consume 校验并消费一条记录。
//
// 单次使用的 token 通过 CAS 写入 ConsumedAt，只有一个调用者能成功；其它
// 并发点击或重复投递返回 ErrReplayed。多击 token 不写消费标记，但每次仍然
// 做完整的绑定/TTL 校验。
func (r *Registry) Consume(ctx context.Context, token string, claim Claim) (Record, error) {
	if r == nil || r.store == nil {
		return Record{}, ErrUnknown
	}
	now := r.now()
	for range casRetries {
		raw, err := r.store.Get(ctx, Namespace, Key(token))
		if err != nil {
			if errors.Is(err, state.ErrNotFound) {
				return Record{}, ErrUnknown
			}
			return Record{}, fmt.Errorf("interaction: read token: %w", err)
		}
		var rec Record
		if err := jsonx.Unmarshal(raw, &rec); err != nil {
			return Record{}, fmt.Errorf("interaction: decode token: %w", err)
		}
		if rec.Token == "" {
			rec.Token = token
		}
		if err := r.Check(rec, claim); err != nil {
			return Record{}, err
		}
		if !rec.SingleUse {
			return rec, nil
		}
		consumed := rec
		consumed.ConsumedAt = now
		consumed.InteractionID = claim.InteractionID
		next, err := jsonx.Marshal(consumed)
		if err != nil {
			return Record{}, fmt.Errorf("interaction: encode token: %w", err)
		}
		ok, err := r.cas(ctx, token, raw, next, consumed.Expires.Sub(now))
		if err != nil {
			return Record{}, fmt.Errorf("interaction: consume token: %w", err)
		}
		if ok {
			return consumed, nil
		}
		// CAS 失败说明记录被并发修改（通常是另一个点击先消费）：重读后按
		// Check 的结果返回 ErrReplayed/ErrExpired，而不是覆盖对方的消费标记。
	}
	return Record{}, ErrReplayed
}

// cas 以原始内容为条件写入并保留剩余 TTL。
func (r *Registry) cas(ctx context.Context, token string, old, next []byte, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, ErrExpired
	}
	return state.CASWithTTL(ctx, r.store, Namespace, Key(token), old, next, ttl)
}

// Delete 删除一条记录（管理器清理/测试用）。
func (r *Registry) Delete(ctx context.Context, token string) error {
	if r == nil || r.store == nil || token == "" {
		return nil
	}
	return r.store.Delete(ctx, Namespace, Key(token))
}

// Tokens 返回当前命名空间下所有 token（诊断/管理用）。
func (r *Registry) Tokens(ctx context.Context, limit int) ([]Record, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	items, err := r.store.List(ctx, Namespace, "token:", limit)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(items))
	for _, item := range items {
		var rec Record
		if err := jsonx.Unmarshal(item.Value, &rec); err != nil {
			continue
		}
		if rec.Token == "" {
			rec.Token = item.Key[len("token:"):]
		}
		if rec.Expired(r.now()) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}
