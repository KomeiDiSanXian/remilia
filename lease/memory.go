package lease

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Memory 是线程安全的内存租约表，仅用于单机/M0。
type Memory struct {
	mu     sync.Mutex
	now    func() time.Time
	leases map[string]Lease
	epochs map[string]uint64
	owners uint64
	watch  chan Assignment
	closed bool
}

// NewMemory 创建内存租约表。
func NewMemory() *Memory {
	return newMemoryWithClock(time.Now)
}

func newMemoryWithClock(now func() time.Time) *Memory {
	return &Memory{
		now:    now,
		leases: make(map[string]Lease),
		epochs: make(map[string]uint64),
		watch:  make(chan Assignment, 64),
	}
}

// Acquire 获取 key 的租约；已被持有时返回 ErrHeld。
func (m *Memory) Acquire(ctx context.Context, key string, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if key == "" {
		return Lease{}, errors.New("lease: empty key")
	}
	if ttl <= 0 {
		return Lease{}, errors.New("lease: ttl must be positive")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if current, ok := m.leases[key]; ok && !current.Expired(now) {
		return Lease{}, fmt.Errorf("%w: %s held by %s", ErrHeld, key, current.Owner)
	}
	m.owners++
	m.epochs[key]++
	epoch := m.epochs[key]
	l := Lease{
		Key:     key,
		Owner:   fmt.Sprintf("owner-%d", m.owners),
		Epoch:   epoch,
		Expires: now.Add(ttl),
	}
	m.leases[key] = l
	m.notify(l)
	return l, nil
}

// Renew 续期；owner 或 epoch 不匹配时返回 ErrStale。
func (m *Memory) Renew(ctx context.Context, l Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.leases[l.Key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, l.Key)
	}
	now := m.now()
	if current.Owner != l.Owner || current.Epoch != l.Epoch || current.Expired(now) {
		return fmt.Errorf("%w: key=%s owner=%s epoch=%d", ErrStale, l.Key, l.Owner, l.Epoch)
	}
	if l.Expires.IsZero() || !l.Expires.After(now) {
		return errors.New("lease: renewal deadline is not in the future")
	}
	current.Expires = l.Expires
	m.leases[l.Key] = current
	return nil
}

// Release 释放租约；owner/epoch 不匹配时返回 ErrStale。
func (m *Memory) Release(ctx context.Context, l Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.leases[l.Key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, l.Key)
	}
	if current.Owner != l.Owner || current.Epoch != l.Epoch || current.Expired(m.now()) {
		return fmt.Errorf("%w: key=%s owner=%s epoch=%d", ErrStale, l.Key, l.Owner, l.Epoch)
	}
	delete(m.leases, l.Key)
	m.notify(Lease{Key: l.Key, Owner: "", Epoch: current.Epoch + 1})
	return nil
}

// Watch 返回所有权变化流；慢消费者会丢事件。
func (m *Memory) Watch(ctx context.Context) (<-chan Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.watch, nil
}

// Close 关闭 watch 通道；重复调用安全。
func (m *Memory) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	close(m.watch)
}

func (m *Memory) notify(l Lease) {
	if m.closed {
		return
	}
	select {
	case m.watch <- Assignment{Key: l.Key, Owner: l.Owner, Epoch: l.Epoch}:
	default:
	}
}
