// Package runtime 提供账号运行时、per-chat 串行与账号放置。
package runtime

import (
	"context"
	"errors"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

var (
	// ErrQueueFull 表示某个 chat 的待处理队列已满。
	ErrQueueFull = errors.New("runtime: chat queue full")
	// ErrClosed 表示 ChatRunnerSet 已关闭。
	ErrClosed = errors.New("runtime: closed")
	// ErrEmptyChat 表示事件没有 chat id。
	ErrEmptyChat = errors.New("runtime: empty chat id")
)

// Handler 处理一个已经按 chat 串行化的事件。
type Handler interface {
	Process(ctx context.Context, e event.Event) error
}

// HandlerFunc 把函数适配为 Handler。
type HandlerFunc func(ctx context.Context, e event.Event) error

// Process 实现 Handler。
func (f HandlerFunc) Process(ctx context.Context, e event.Event) error { return f(ctx, e) }

// ChatRunnerSet 保证同一 chat 的事件串行、不同 chat 并行。
type ChatRunnerSet struct {
	ctx       context.Context
	handler   Handler
	queueSize int
	onError   func(error)

	mu     sync.Mutex
	queues map[string]*chatQueue
	closed bool
	wg     sync.WaitGroup
}

type chatQueue struct {
	chatID  string
	events  []event.Event
	running bool
}

// NewChatRunnerSet 创建 per-chat 串行执行器。
func NewChatRunnerSet(ctx context.Context, handler Handler, queueSize int, onError func(error)) *ChatRunnerSet {
	if queueSize <= 0 {
		queueSize = 64
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &ChatRunnerSet{
		ctx:       ctx,
		handler:   handler,
		queueSize: queueSize,
		onError:   onError,
		queues:    make(map[string]*chatQueue),
	}
}

// Submit 入队一条事件；同一 chat 串行，跨 chat 并行。
func (s *ChatRunnerSet) Submit(ctx context.Context, e event.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Chat.ID == "" {
		return ErrEmptyChat
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	q := s.queues[e.Chat.ID]
	if q == nil {
		q = &chatQueue{chatID: e.Chat.ID}
		s.queues[e.Chat.ID] = q
	}
	if len(q.events) >= s.queueSize {
		s.mu.Unlock()
		return ErrQueueFull
	}
	q.events = append(q.events, e)
	start := !q.running
	q.running = true
	if start {
		s.wg.Add(1)
	}
	s.mu.Unlock()
	if start {
		go s.run(q)
	}
	return nil
}

func (s *ChatRunnerSet) run(q *chatQueue) {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		if len(q.events) == 0 {
			q.running = false
			if s.queues[q.chatID] == q {
				delete(s.queues, q.chatID)
			}
			s.mu.Unlock()
			return
		}
		e := q.events[0]
		q.events[0] = event.Event{}
		q.events = q.events[1:]
		s.mu.Unlock()

		if err := s.handler.Process(s.ctx, e); err != nil && s.onError != nil {
			s.onError(err)
		}
	}
}

// Close 拒绝新事件并等待已入队事件处理完。
func (s *ChatRunnerSet) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
