// Package mock 提供内存 Source，用于 M0/M2 的运行时测试。
package mock

import (
	"context"
	"errors"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// Source 是 channel 驱动的测试 Source。
type Source struct {
	ref identity.AccountRef

	mu      sync.Mutex
	ch      chan transport.Delivery
	closed  bool
	acked   []transport.Receipt
	nacked  []transport.Receipt
	cursors []transport.Cursor
}

// NewSource 创建 mock source。
func NewSource(ref identity.AccountRef) *Source {
	return &Source{
		ref: ref,
		ch:  make(chan transport.Delivery, 64),
	}
}

// Identity 返回账号标识。
func (s *Source) Identity() identity.AccountRef { return s.ref }

// Connect 是 no-op。
func (s *Source) Connect(context.Context) error { return nil }

// Push 注入一条 delivery；关闭后返回 false。
func (s *Source) Push(d transport.Delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.ch <- d:
		return true
	default:
		return false
	}
}

// Recv 读取当前可用的一批 delivery。
func (s *Source) Recv(ctx context.Context) ([]transport.Delivery, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case d, ok := <-s.ch:
		if !ok {
			return nil, errors.New("mock source: closed")
		}
		return []transport.Delivery{d}, nil
	}
}

// Ack 记录确认。
func (s *Source) Ack(_ context.Context, receipt transport.Receipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acked = append(s.acked, receipt)
	return nil
}

// Nack 记录拒绝。
func (s *Source) Nack(_ context.Context, receipt transport.Receipt, _ error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nacked = append(s.nacked, receipt)
	return nil
}

// CommitCursor 记录游标提交。
func (s *Source) CommitCursor(_ context.Context, cursor transport.Cursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = append(s.cursors, cursor)
	return nil
}

// Cursors 返回已提交游标。
func (s *Source) Cursors() []transport.Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]transport.Cursor(nil), s.cursors...)
}

// Shard 表示 mock 不支持平台分片。
func (s *Source) Shard() (int, int, bool) { return 0, 1, false }

// Close 关闭 channel。
func (s *Source) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	return nil
}

// Acked 返回已确认 receipt 的快照。
func (s *Source) Acked() []transport.Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]transport.Receipt(nil), s.acked...)
}

// Nacked 返回已拒绝 receipt 的快照。
func (s *Source) Nacked() []transport.Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]transport.Receipt(nil), s.nacked...)
}
