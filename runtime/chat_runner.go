// Package runtime 提供账号运行时、per-chat 串行与账号放置。
package runtime

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/qos"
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

// ChatRunnerOptions 配置 ChatRunnerSet 的并发与 QoS 调度。
type ChatRunnerOptions struct {
	// Workers 是并行执行的 chat 数；<=0 使用 16。
	Workers int
	// QueueSize 是单个 chat 允许积压的事件数；<=0 使用 64。
	QueueSize int
	// MaxBatch 是单个 chat 一轮最多处理的事件数；<=0 使用 qos.DefaultDispatchBatch。
	//
	// 批次用尽后 chat 会重新排到对应优先级队列尾部并让出 worker，
	// 防止一个噪声 chat 长期占住 worker。
	MaxBatch int
	// InteractiveWeight/BulkWeight 是两档就绪队列的调度权重；<=0 使用 4:1。
	InteractiveWeight int
	BulkWeight        int
}

func (o ChatRunnerOptions) normalize() ChatRunnerOptions {
	if o.Workers <= 0 {
		o.Workers = 16
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 64
	}
	if o.MaxBatch <= 0 {
		o.MaxBatch = qos.DefaultDispatchBatch
	}
	if o.InteractiveWeight <= 0 {
		o.InteractiveWeight = qos.DefaultInteractiveWeight
	}
	if o.BulkWeight <= 0 {
		o.BulkWeight = qos.DefaultBulkWeight
	}
	return o
}

// ChatRunnerSet 保证同一 chat 的事件串行、不同 chat 并行。
//
// 它使用固定 worker 池 + 两档就绪 FIFO：空闲 chat 不占 goroutine，活跃 chat
// 数受 workers 限制。interactive/bulk 按权重轮转（默认 4:1），单个 chat 每轮
// 最多处理 MaxBatch 条，随后重新排队，避免一个 bulk chat 耗尽 worker。
//
// #639：queued/active 计数在锁内以 O(1) 维护，Pending/WaitIdle/完成通知不再
// 扫描 queues map；#638：SubmitWait 使用广播式 space 信号，多个 chat 的等待者
// 不会互相吞掉唤醒。
type ChatRunnerSet struct {
	ctx       context.Context
	handler   Handler
	queueSize int
	maxBatch  int
	onError   func(error)

	mu       sync.Mutex
	cond     *sync.Cond
	queues   map[string]*chatQueue
	ready    [2][]*chatQueue
	pick     *qos.PickTable
	active   int
	queued   int
	closed   bool
	space    chan struct{}
	closedCh chan struct{}
	wg       sync.WaitGroup

	// afterPop 仅用于测试在“弹出事件后、调用 invoke 前”同步（#389）；生产为 nil。
	afterPop func()
	// onSubmitWait/onWaitIdle 是包内测试观察点；生产为 nil。
	onSubmitWait func()
	onWaitIdle   func()
}

// pendingEvent 保留入队时的 context，使 trace/日志等 value 能跨 worker 传播。
type pendingEvent struct {
	ctx   context.Context
	ev    event.Event
	class qos.Class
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
	return NewChatRunnerSetWithOptions(ctx, handler, ChatRunnerOptions{
		Workers:   workers,
		QueueSize: queueSize,
	}, onError)
}

// NewChatRunnerSetWithOptions 创建带 QoS 调度参数的执行器。
func NewChatRunnerSetWithOptions(ctx context.Context, handler Handler, opts ChatRunnerOptions, onError func(error)) *ChatRunnerSet {
	opts = opts.normalize()
	if ctx == nil {
		ctx = context.Background()
	}
	s := &ChatRunnerSet{
		ctx:       ctx,
		handler:   handler,
		queueSize: opts.QueueSize,
		maxBatch:  opts.MaxBatch,
		onError:   onError,
		queues:    make(map[string]*chatQueue),
		pick:      qos.NewPickTable(opts.InteractiveWeight, opts.BulkWeight),
		space:     make(chan struct{}),
		closedCh:  make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	for i := 0; i < opts.Workers; i++ {
		s.wg.Add(1)
		go s.worker()
	}
	return s
}

// Submit 尝试入队一条事件；队列满时返回 ErrQueueFull。
//
// 未指定优先级的调用方按 bulk 处理；runtime 使用 SubmitClass 传入分类结果。
func (s *ChatRunnerSet) Submit(ctx context.Context, e event.Event) error {
	return s.SubmitClass(ctx, qos.ClassBulk, e)
}

// SubmitClass 尝试按优先级入队一条事件；队列满时返回 ErrQueueFull。
func (s *ChatRunnerSet) SubmitClass(ctx context.Context, class qos.Class, e event.Event) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Chat.ID == "" {
		return ErrEmptyChat
	}
	if !class.Valid() {
		class = qos.ClassBulk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return s.submitLocked(class, ctx, e)
}

// submitLocked 在锁内完成队列准入与 O(1) 计数；调用方必须持锁。
func (s *ChatRunnerSet) submitLocked(class qos.Class, eventCtx context.Context, e event.Event) error {
	q := s.queues[e.Chat.ID]
	if q == nil {
		q = &chatQueue{chatID: e.Chat.ID}
		s.queues[e.Chat.ID] = q
	}
	if len(q.pending) >= s.queueSize {
		return ErrQueueFull
	}
	q.pending = append(q.pending, pendingEvent{ctx: eventCtx, ev: e, class: class})
	s.queued++
	if !q.running {
		q.running = true
		s.enqueueReadyLocked(q, class)
		s.cond.Signal()
	}
	return nil
}

// SubmitWait 在队列满时等待空位；关闭或 ctx 取消时返回错误。
func (s *ChatRunnerSet) SubmitWait(ctx context.Context, e event.Event) error {
	return s.SubmitWaitClass(ctx, qos.ClassBulk, e)
}

// SubmitWaitClass 是 SubmitWait 的优先级版本。
func (s *ChatRunnerSet) SubmitWaitClass(ctx context.Context, class qos.Class, e event.Event) error {
	return s.submitWaitClass(ctx, ctx, class, e)
}

// submitWaitClass 分离等待取消上下文与入队后保留的事件上下文：
// waitCtx 用于等待空位/取消，eventCtx 存入 pendingEvent 供 handler 读取 trace 等值。
// runtime 的 per-chat admission 用它把等待从 dispatchLoop 移出，同时保留原始
// handler context 的值与生命周期语义（#638）。
func (s *ChatRunnerSet) submitWaitClass(waitCtx, eventCtx context.Context, class qos.Class, e event.Event) error {
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if eventCtx == nil {
		eventCtx = waitCtx
	}
	if e.Chat.ID == "" {
		return ErrEmptyChat
	}
	if !class.Valid() {
		class = qos.ClassBulk
	}
	for {
		if err := waitCtx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return ErrClosed
		}
		if err := waitCtx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		err := s.submitLocked(class, eventCtx, e)
		if err != ErrQueueFull {
			s.mu.Unlock()
			return err
		}
		// 在持锁状态下捕获广播通道，避免释放锁与 capture 之间丢失唤醒。
		space := s.space
		s.mu.Unlock()
		if s.onSubmitWait != nil {
			s.onSubmitWait()
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-s.closedCh:
			return ErrClosed
		case <-space:
		}
	}
}

// enqueueReadyLocked 把 chat 放到对应优先级的就绪队列尾部；调用方持锁。
func (s *ChatRunnerSet) enqueueReadyLocked(q *chatQueue, class qos.Class) {
	if q.queued {
		return
	}
	q.queued = true
	if class == qos.ClassInteractive {
		s.ready[0] = append(s.ready[0], q)
		return
	}
	s.ready[1] = append(s.ready[1], q)
}

// nextReadyLocked 按权重选择下一档就绪 chat；调用方持锁。
func (s *ChatRunnerSet) nextReadyLocked() *chatQueue {
	idx, ok := s.pick.Next(len(s.ready[0]) > 0, len(s.ready[1]) > 0)
	if !ok {
		return nil
	}
	queue := &s.ready[idx]
	if len(*queue) == 0 {
		// PickTable 的判定与队列非空一致；这里只做防御，避免配置变化后取空。
		queue = &s.ready[1-idx]
	}
	q := (*queue)[0]
	*queue = (*queue)[1:]
	q.queued = false
	return q
}

func (s *ChatRunnerSet) worker() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		for len(s.ready[0]) == 0 && len(s.ready[1]) == 0 && !s.closed {
			s.cond.Wait()
		}
		if len(s.ready[0]) == 0 && len(s.ready[1]) == 0 && s.closed {
			s.mu.Unlock()
			return
		}
		q := s.nextReadyLocked()
		s.mu.Unlock()
		s.drain(q)
	}
}

// notifySpaceLocked 广播空位释放；调用方持锁。
//
// 使用 close+replace 的广播通道，多个 chat 的 SubmitWait 等待者会同时被唤醒，
// 不会因为单个消费者取走 token 而丢失其他 chat 的唤醒（#638）。
func (s *ChatRunnerSet) notifySpaceLocked() {
	close(s.space)
	s.space = make(chan struct{})
}

// maybeIdleBroadcastLocked 在 active+queued 归零时唤醒 WaitIdle；调用方持锁。
func (s *ChatRunnerSet) maybeIdleBroadcastLocked() {
	if s.active+s.queued == 0 {
		s.cond.Broadcast()
	}
}

func (s *ChatRunnerSet) drain(q *chatQueue) {
	handled := 0
	for handled < s.maxBatch {
		s.mu.Lock()
		if len(q.pending) == 0 {
			s.finishLocked(q)
			s.maybeIdleBroadcastLocked()
			s.mu.Unlock()
			return
		}
		e := q.pending[0]
		q.pending[0] = pendingEvent{}
		q.pending = q.pending[1:]
		// 修复 #389：在同一临界区预占 active，覆盖 pop→invoke 窗口，
		// 使 Pending/WaitIdle 不会在 handler 即将执行时短暂读到 0。
		s.queued--
		s.active++
		s.notifySpaceLocked()
		s.mu.Unlock()
		if s.afterPop != nil {
			s.afterPop()
		}
		s.invoke(e.ctx, e.ev)
		handled++
	}
	// 本轮批次用尽：若仍有积压，按队首事件的优先级重新排队并让出 worker。
	// Close 只拒绝新事件，已入队的事件必须继续处理。
	s.mu.Lock()
	if len(q.pending) == 0 {
		s.finishLocked(q)
		s.maybeIdleBroadcastLocked()
		s.mu.Unlock()
		return
	}
	class := q.pending[0].class
	q.queued = false
	s.enqueueReadyLocked(q, class)
	s.cond.Signal()
	s.mu.Unlock()
}

// finishLocked 结束一个 chat 的当前运行状态；调用方持锁。
func (s *ChatRunnerSet) finishLocked(q *chatQueue) {
	q.running = false
	q.queued = false
	if s.queues[q.chatID] == q {
		delete(s.queues, q.chatID)
	}
}

// invoke 执行一条已由 drain 预占 active 的事件；调用方必须在弹出事件的同一
// 临界区内先递增 active（#389）。
func (s *ChatRunnerSet) invoke(ctx context.Context, e event.Event) {
	defer func() {
		s.mu.Lock()
		s.active--
		s.maybeIdleBroadcastLocked()
		s.mu.Unlock()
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
//
// #639：读取 O(1) 计数器，不扫描 active chat map。
func (s *ChatRunnerSet) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked()
}

func (s *ChatRunnerSet) pendingLocked() int {
	return s.active + s.queued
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
	notified := false
	for {
		if s.pendingLocked() == 0 && len(s.queues) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !notified && s.onWaitIdle != nil {
			notified = true
			s.onWaitIdle()
		}
		s.cond.Wait()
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
		s.notifySpaceLocked()
		s.cond.Broadcast()
	}
	s.mu.Unlock()

	s.wg.Wait()
	return ctx.Err()
}
