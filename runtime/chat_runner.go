// Package runtime 提供账号运行时、per-chat 串行与账号放置。
package runtime

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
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

// PanicError 是 handler panic 的包装。
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("runtime: handler panic: %v\n%s", e.Value, e.Stack)
}

// ChatRunnerSet 保证同一 chat 的事件串行、不同 chat 并行。
//
// 它使用固定 worker 池 + ready FIFO：空闲 chat 不占 goroutine，
// 活跃 chat 数受 workers 限制。
type ChatRunnerSet struct {
	ctx       context.Context
	handler   Handler
	queueSize int
	onError   func(error)

	mu       sync.Mutex
	cond     *sync.Cond
	queues   map[string]*chatQueue
	ready    []*chatQueue
	active   int
	closed   bool
	space    chan struct{}
	closedCh chan struct{}
	wg       sync.WaitGroup
}

// pendingEvent 保留入队时的 context，使 trace/日志等 value 能跨 worker 传播。
type pendingEvent struct {
	ctx context.Context
	ev  event.Event
}

type chatQueue struct {
	chatID  string
	pending []pendingEvent
	running bool
	queued  bool
}

// NewChatRunnerSet 创建默认 16 worker 的 per-chat 串行执行器。
func NewChatRunnerSet(ctx context.Context, handler Handler, queueSize int, onError func(error)) *ChatRunnerSet {
	return NewChatRunnerSetWithWorkers(ctx, handler, 16, queueSize, onError)
}

// NewChatRunnerSetWithWorkers 创建指定 worker 数的执行器。
func NewChatRunnerSetWithWorkers(ctx context.Context, handler Handler, workers, queueSize int, onError func(error)) *ChatRunnerSet {
	if workers <= 0 {
		workers = 16
	}
	if queueSize <= 0 {
		queueSize = 64
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s := &ChatRunnerSet{
		ctx:       ctx,
		handler:   handler,
		queueSize: queueSize,
		onError:   onError,
		queues:    make(map[string]*chatQueue),
		space:     make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	for i := 0; i < workers; i++ {
		s.wg.Add(1)
		go s.worker()
	}
	return s
}

// Submit 尝试入队一条事件；队列满时返回 ErrQueueFull。
func (s *ChatRunnerSet) Submit(ctx context.Context, e event.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Chat.ID == "" {
		return ErrEmptyChat
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	q := s.queues[e.Chat.ID]
	if q == nil {
		q = &chatQueue{chatID: e.Chat.ID}
		s.queues[e.Chat.ID] = q
	}
	if len(q.pending) >= s.queueSize {
		return ErrQueueFull
	}
	q.pending = append(q.pending, pendingEvent{ctx: ctx, ev: e})
	if !q.running {
		q.running = true
		q.queued = true
		s.ready = append(s.ready, q)
		s.cond.Signal()
	}
	return nil
}

// SubmitWait 在队列满时等待空位；关闭或 ctx 取消时返回错误。
func (s *ChatRunnerSet) SubmitWait(ctx context.Context, e event.Event) error {
	for {
		err := s.Submit(ctx, e)
		if err != ErrQueueFull {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.closedCh:
			return ErrClosed
		case <-s.space:
		}
	}
}

func (s *ChatRunnerSet) worker() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		for len(s.ready) == 0 && !s.closed {
			s.cond.Wait()
		}
		if len(s.ready) == 0 && s.closed {
			s.mu.Unlock()
			return
		}
		q := s.ready[0]
		s.ready = s.ready[1:]
		q.queued = false
		s.mu.Unlock()
		s.drain(q)
	}
}

func (s *ChatRunnerSet) drain(q *chatQueue) {
	for {
		s.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			if s.queues[q.chatID] == q {
				delete(s.queues, q.chatID)
			}
			s.mu.Unlock()
			s.notifySpace()
			s.notifyIdle()
			return
		}
		e := q.pending[0]
		q.pending[0] = pendingEvent{}
		q.pending = q.pending[1:]
		s.mu.Unlock()
		s.notifySpace()
		s.invoke(e.ctx, e.ev)
	}
}

func (s *ChatRunnerSet) invoke(ctx context.Context, e event.Event) {
	s.mu.Lock()
	s.active++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
		s.notifyIdle()
		if r := recover(); r != nil {
			if s.onError != nil {
				s.onError(&PanicError{Value: r, Stack: debug.Stack()})
			}
		}
	}()
	if ctx == nil {
		ctx = s.ctx
	}
	if err := s.handler.Process(ctx, e); err != nil && s.onError != nil {
		s.onError(err)
	}
}

// Pending 返回排队中与正在执行的事件总数（#236）。
func (s *ChatRunnerSet) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked()
}

func (s *ChatRunnerSet) pendingLocked() int {
	n := s.active
	for _, q := range s.queues {
		n += len(q.pending)
	}
	return n
}

// WaitIdle 等待所有 chat 队列排空且没有 handler 在途（#236）。
//
// 调用前必须保证不再 Submit；否则排队中的新事件会让等待结果失去意义。
// ctx 过期返回 ctx.Err()，不会取消已开始的 handler。
func (s *ChatRunnerSet) WaitIdle(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.pendingLocked() == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.cond.Wait()
	}
}

func (s *ChatRunnerSet) notifyIdle() {
	s.mu.Lock()
	if s.pendingLocked() == 0 {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *ChatRunnerSet) notifySpace() {
	select {
	case s.space <- struct{}{}:
	default:
	}
}

// Close 拒绝新事件并等待 ready 队列排空。
//
// #262：即使 ctx 超时也必须等 worker 真正退出后再返回——调用方在 Close 返回后
// 会禁用效果通道，提前返回会让仍在执行的 handler 丢失回复。ctx 只用于报告超时。
func (s *ChatRunnerSet) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.closedCh)
		s.cond.Broadcast()
	}
	s.mu.Unlock()

	s.wg.Wait()
	return ctx.Err()
}
