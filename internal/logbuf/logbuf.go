// Package logbuf 提供进程内日志环形缓冲，供 /logs 等运维命令读取。
package logbuf

import (
	"strings"
	"sync"
)

const (
	maxSubscribers      = 64
	maxSubscriberBuffer = 1024
)

// Buffer 是并发安全的日志环形缓冲。
type Buffer struct {
	mu      sync.Mutex
	lines   []string
	partial string
	max     int
	subs    map[uint64]chan string
	nextSub uint64
}

// New 创建最多保留 max 行的缓冲。
func New(max int) *Buffer {
	if max <= 0 {
		max = 500
	}
	return &Buffer{max: max}
}

// Write 实现 io.Writer。完整行会以非阻塞方式广播给 SSE 等订阅者，
// 慢订阅者只会丢行，绝不阻塞日志写入与核心运行时（#430）。
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := b.partial + string(p)
	parts := strings.Split(text, "\n")
	b.partial = parts[len(parts)-1]
	complete := parts[:len(parts)-1]
	if len(complete) > 0 {
		b.lines = append(b.lines, complete...)
		if len(b.lines) > b.max {
			b.lines = append([]string(nil), b.lines[len(b.lines)-b.max:]...)
		}
		for _, ch := range b.subs {
			for _, line := range complete {
				select {
				case ch <- line:
				default:
				}
			}
		}
	}
	return len(p), nil
}

// Tail 返回最后 n 行。
func (b *Buffer) Tail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > len(b.lines) {
		n = len(b.lines)
	}
	return append([]string(nil), b.lines[len(b.lines)-n:]...)
}

// Len 返回当前行数。
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.lines)
}

// Subscribe 订阅后续完整日志行，返回有界缓冲通道与幂等取消函数（#430）。
//
// 订阅者数量与单订阅缓冲都有上限；超过订阅者上限时返回 nil 通道与空操作，
// 由 SSE 层映射为 503 背压响应。
func (b *Buffer) Subscribe(buffer int) (<-chan string, func()) {
	if b == nil {
		return nil, func() {}
	}
	if buffer <= 0 {
		buffer = 64
	}
	if buffer > maxSubscriberBuffer {
		buffer = maxSubscriberBuffer
	}
	b.mu.Lock()
	if len(b.subs) >= maxSubscribers {
		b.mu.Unlock()
		return nil, func() {}
	}
	if b.subs == nil {
		b.subs = make(map[uint64]chan string)
	}
	b.nextSub++
	id := b.nextSub
	ch := make(chan string, buffer)
	b.subs[id] = ch
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if current, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(current)
			}
			b.mu.Unlock()
		})
	}
	return ch, cancel
}
