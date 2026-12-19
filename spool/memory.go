package spool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"

	deliverywire "github.com/KomeiDiSanXian/remilia/v2/delivery"
)

// ErrEmptyReceipt 表示 delivery 没有幂等键。
var ErrEmptyReceipt = errors.New("spool: empty receipt")

// ErrNotFound 表示 receipt 不存在。
var ErrNotFound = errors.New("spool: receipt not found")

type memoryEntry struct {
	delivery  deliverywire.Delivery
	committed bool
}

// Memory 是线程安全的内存 spool，仅用于测试和单机 M0。
type Memory struct {
	mu        sync.Mutex
	entries   []*memoryEntry
	byReceipt map[deliverywire.Receipt]*memoryEntry
	nextSeq   uint64
	stats     Stats
}

// NewMemory 创建内存 spool。
func NewMemory() *Memory {
	return &Memory{
		byReceipt: make(map[deliverywire.Receipt]*memoryEntry),
	}
}

// Append 按 Receipt 去重并分配单调 Seq。
func (m *Memory) Append(ctx context.Context, d deliverywire.Delivery) (Stored, error) {
	if err := ctx.Err(); err != nil {
		return Stored{}, err
	}
	if d.Receipt == "" {
		return Stored{}, ErrEmptyReceipt
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.byReceipt[d.Receipt]; ok {
		m.stats.Deduped++
		return Stored{Receipt: existing.delivery.Receipt, Seq: existing.delivery.Seq, Pos: existing.delivery.Pos}, nil
	}
	m.nextSeq++
	d.Seq = m.nextSeq
	d.Pos = deliverywire.Pos(strconv.FormatUint(d.Seq, 10))
	e := &memoryEntry{delivery: cloneDelivery(d)}
	m.entries = append(m.entries, e)
	m.byReceipt[d.Receipt] = e
	m.stats.Appended++
	return Stored{Receipt: d.Receipt, Seq: d.Seq, Pos: d.Pos}, nil
}

// Read 返回 Pos 大于 from 的记录；from 为空表示从头读。
func (m *Memory) Read(ctx context.Context, from deliverywire.Pos) ([]deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var after uint64
	if from != "" {
		v, err := strconv.ParseUint(string(from), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("spool: invalid pos %q: %w", from, err)
		}
		after = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]deliverywire.Delivery, 0, len(m.entries))
	for _, e := range m.entries {
		if e.delivery.Seq > after {
			d := cloneDelivery(e.delivery)
			d.Pos = deliverywire.Pos(strconv.FormatUint(d.Seq, 10))
			out = append(out, d)
		}
	}
	return out, nil
}

// Commit 标记 receipt 已处理。
func (m *Memory) Commit(ctx context.Context, receipt deliverywire.Receipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.byReceipt[receipt]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, receipt)
	}
	if e.committed {
		return nil
	}
	e.committed = true
	m.stats.Committed++
	return nil
}

// Replay 按 Seq 顺序返回未 commit 的记录。
func (m *Memory) Replay(ctx context.Context) (<-chan deliverywire.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	pending := make([]deliverywire.Delivery, 0, len(m.entries))
	for _, e := range m.entries {
		if !e.committed {
			pending = append(pending, cloneDelivery(e.delivery))
		}
	}
	m.mu.Unlock()

	ch := make(chan deliverywire.Delivery, len(pending))
	go func() {
		defer close(ch)
		for _, d := range pending {
			select {
			case <-ctx.Done():
				return
			case ch <- d:
			}
		}
	}()
	return ch, nil
}

// Stats 返回当前计数。
func (m *Memory) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.stats
	s.Pending = uint64(len(m.entries)) - s.Committed
	return s
}

func cloneDelivery(d deliverywire.Delivery) deliverywire.Delivery {
	c := d
	c.Raw.Payload = append([]byte(nil), d.Raw.Payload...)
	if d.Raw.Headers != nil {
		c.Raw.Headers = make(map[string]string, len(d.Raw.Headers))
		maps.Copy(c.Raw.Headers, d.Raw.Headers)
	}
	if d.Cursor != nil {
		cursor := *d.Cursor
		c.Cursor = &cursor
	}
	return c
}
