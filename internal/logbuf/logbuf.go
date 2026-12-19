// Package logbuf 提供进程内日志环形缓冲，供 /logs 等运维命令读取。
//
// 缓冲支持按账号隔离的只读视图：进程级装配把账号日志写入带账号标记的条目，
// 账号级插件 Host 拿到的是仅包含本账号条目的视图，避免跨账号日志泄漏（#563）。
package logbuf

import (
	"strings"
	"sync"
)

const (
	maxSubscribers      = 64
	maxSubscriberBuffer = 1024
)

type entry struct {
	line    string
	account string
}

type subscription struct {
	ch      chan string
	account string
}

// Buffer 是并发安全的日志环形缓冲。
//
// 根缓冲保存全部进程级日志；AccountView 返回的视图共享根缓冲存储与上限，
// 但读写与订阅只针对指定账号的条目（未标记账号的全局日志不会出现在账号视图）。
type Buffer struct {
	mu       sync.Mutex
	entries  []entry
	partials map[string]string
	max      int
	subs     map[uint64]subscription
	nextSub  uint64

	// 账号视图字段：parent 为根缓冲；denyAll 用于空账号键的 fail-closed 视图。
	parent  *Buffer
	account string
	denyAll bool
}

// New 创建最多保留 max 行的缓冲。
func New(max int) *Buffer {
	if max <= 0 {
		max = 500
	}
	return &Buffer{max: max}
}

// AccountView 返回只包含指定账号条目的有界视图。
//
// 视图共享根缓冲的容量上限与写入锁：通过视图 Write（或根缓冲 WriteAccount）
// 写入的完整行带账号标记；未标记账号的全局日志不会出现在账号视图中。空账号
// 键返回不可见任何条目的 fail-closed 视图。
func (b *Buffer) AccountView(account string) *Buffer {
	if b == nil {
		return nil
	}
	root := b
	if root.parent != nil {
		root = root.parent
	}
	account = strings.TrimSpace(account)
	return &Buffer{
		parent:  root,
		max:     root.max,
		account: account,
		denyAll: account == "",
	}
}

// Write 实现 io.Writer。对根缓冲写入不带账号标记的全局日志；对账号视图写入
// 带该视图账号标记的日志。
func (b *Buffer) Write(p []byte) (int, error) {
	if b == nil {
		return 0, nil
	}
	if b.parent != nil {
		if b.denyAll {
			return len(p), nil
		}
		return b.parent.writeScoped(b.account, p)
	}
	return b.writeScoped("", p)
}

// WriteAccount 向根缓冲写入带账号标记的日志行。空账号等价于全局 Write。
func (b *Buffer) WriteAccount(account string, p []byte) (int, error) {
	if b == nil {
		return 0, nil
	}
	root := b
	if root.parent != nil {
		root = root.parent
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return root.writeScoped("", p)
	}
	return root.writeScoped(account, p)
}

func (b *Buffer) writeScoped(account string, p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.partials == nil {
		b.partials = make(map[string]string)
	}
	text := b.partials[account] + string(p)
	parts := strings.Split(text, "\n")
	last := parts[len(parts)-1]
	if last == "" {
		delete(b.partials, account)
	} else {
		b.partials[account] = last
	}
	complete := parts[:len(parts)-1]
	if len(complete) > 0 {
		for _, line := range complete {
			b.entries = append(b.entries, entry{line: line, account: account})
		}
		if len(b.entries) > b.max {
			b.entries = append([]entry(nil), b.entries[len(b.entries)-b.max:]...)
		}
		for _, sub := range b.subs {
			if sub.account != "" && sub.account != account {
				continue
			}
			for _, line := range complete {
				select {
				case sub.ch <- line:
				default:
				}
			}
		}
	}
	return len(p), nil
}

// Tail 返回最后 n 行；账号视图只返回本账号的行。
func (b *Buffer) Tail(n int) []string {
	if b == nil {
		return nil
	}
	if b.parent != nil {
		if b.denyAll {
			return nil
		}
		b.parent.mu.Lock()
		defer b.parent.mu.Unlock()
		return b.parent.tailAccountLocked(b.account, n)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tailAllLocked(n)
}

func (b *Buffer) tailAllLocked(n int) []string {
	if n <= 0 || n > len(b.entries) {
		n = len(b.entries)
	}
	out := make([]string, n)
	for i, item := range b.entries[len(b.entries)-n:] {
		out[i] = item.line
	}
	return out
}

func (b *Buffer) tailAccountLocked(account string, n int) []string {
	if n <= 0 {
		n = 0
	}
	out := make([]string, 0, min(n, len(b.entries)))
	for i := len(b.entries) - 1; i >= 0 && len(out) < n; i-- {
		if b.entries[i].account == account {
			out = append(out, b.entries[i].line)
		}
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}

// Len 返回当前行数；账号视图只统计本账号的行。
func (b *Buffer) Len() int {
	if b == nil {
		return 0
	}
	if b.parent != nil {
		if b.denyAll {
			return 0
		}
		b.parent.mu.Lock()
		defer b.parent.mu.Unlock()
		count := 0
		for _, item := range b.parent.entries {
			if item.account == b.account {
				count++
			}
		}
		return count
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

// Cap 返回根缓冲的最大保留行数。
func (b *Buffer) Cap() int {
	if b == nil {
		return 0
	}
	return b.max
}

// Subscribe 订阅后续完整日志行，返回有界缓冲通道与幂等取消函数（#430）。
//
// 账号视图只接收本账号的新行；订阅者数量与单订阅缓冲都有上限；超过订阅者
// 上限时返回 nil 通道与空操作，由 SSE 层映射为 503 背压响应。
func (b *Buffer) Subscribe(buffer int) (<-chan string, func()) {
	if b == nil {
		return nil, func() {}
	}
	if b.parent != nil {
		if b.denyAll {
			return nil, func() {}
		}
		return b.parent.subscribe(b.account, buffer)
	}
	return b.subscribe("", buffer)
}

func (b *Buffer) subscribe(account string, buffer int) (<-chan string, func()) {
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
		b.subs = make(map[uint64]subscription)
	}
	b.nextSub++
	id := b.nextSub
	ch := make(chan string, buffer)
	b.subs[id] = subscription{ch: ch, account: account}
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if current, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(current.ch)
			}
			b.mu.Unlock()
		})
	}
	return ch, cancel
}
