package runtime

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// #729：本文件 ChatRunner 扩展测试迁移到 synctest，阻塞门控与 Close 在
// bubble 内由清理路径释放，time.After 仅作为虚拟时钟死锁保护。
// TestChatRunnerPendingCounterAndQueueCleanup639 验证 #639 的 O(1) pending
// 计数在大量 active chat、阻塞 handler、WaitIdle 取消与恢复下与队列状态一致，
// drains 后 queues map 被清理且重复 WaitIdle 稳定返回。
func TestChatRunnerPendingCounterAndQueueCleanup639(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		const chats = 128
		const queueSize = 2
		gateStarted := make(chan struct{})
		releaseGate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
		var mu sync.Mutex
		order := make(map[string][]uint64, chats)
		set := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.Chat.ID == "gate" {
				select {
				case <-gateStarted:
				default:
					close(gateStarted)
				}
				<-releaseGate
			}
			mu.Lock()
			order[e.Chat.ID] = append(order[e.Chat.ID], e.Seq)
			mu.Unlock()
			return nil
		}), ChatRunnerOptions{Workers: 1, QueueSize: queueSize}, nil)
		t.Cleanup(func() {
			release()
			_ = set.Close(context.Background())
		})

		if err := set.Submit(ctx, chatEvent("gate", 1)); err != nil {
			t.Fatalf("Submit gate: %v", err)
		}
		select {
		case <-gateStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("gate handler did not start (deadlock guard)")
		}
		expectedQueued := 0
		// gate 自己也可再排 queueSize 个事件（active 不计入队列容量）。
		if err := set.Submit(ctx, chatEvent("gate", 2)); err != nil {
			t.Fatalf("Submit gate 2: %v", err)
		}
		expectedQueued++
		for i := range chats - 1 {
			chat := "chat-" + strconv.Itoa(i)
			for seq := uint64(1); seq <= queueSize; seq++ {
				if err := set.Submit(ctx, chatEvent(chat, seq)); err != nil {
					t.Fatalf("Submit %s/%d: %v", chat, seq, err)
				}
				expectedQueued++
			}
			if err := set.Submit(ctx, chatEvent(chat, queueSize+1)); !errors.Is(err, ErrQueueFull) {
				t.Fatalf("Submit %s beyond queue size = %v, want ErrQueueFull", chat, err)
			}
		}
		if got, want := set.Pending(), 1+expectedQueued; got != want {
			t.Fatalf("Pending = %d, want %d (active + queued)", got, want)
		}
		set.mu.Lock()
		mapLen := len(set.queues)
		active, queued := set.active, set.queued
		set.mu.Unlock()
		if mapLen != chats || active != 1 || queued != expectedQueued {
			t.Fatalf("accounting = {queues:%d active:%d queued:%d}, want {%d 1 %d}",
				mapLen, active, queued, chats, expectedQueued)
		}

		// WaitIdle 取消必须返回 context.Canceled，且不改变计数器。
		waitCtx, cancelWait := context.WithCancel(ctx)
		defer cancelWait()
		waiting := make(chan struct{})
		var waitingOnce sync.Once
		set.onWaitIdle = func() { waitingOnce.Do(func() { close(waiting) }) }
		waitDone := make(chan error, 1)
		go func() { waitDone <- set.WaitIdle(waitCtx) }()
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not enter wait (deadlock guard)")
		}
		cancelWait()
		select {
		case err := <-waitDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("WaitIdle canceled = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not return after cancel (deadlock guard)")
		}
		if got, want := set.Pending(), 1+expectedQueued; got != want {
			t.Fatalf("Pending after canceled WaitIdle = %d, want %d", got, want)
		}

		release()
		waitIdleCtx, cancelIdle := context.WithTimeout(ctx, 5*time.Second)
		defer cancelIdle()
		if err := set.WaitIdle(waitIdleCtx); err != nil {
			t.Fatalf("WaitIdle after release: %v", err)
		}
		if got := set.Pending(); got != 0 {
			t.Fatalf("Pending after drain = %d, want 0", got)
		}
		set.mu.Lock()
		remaining := len(set.queues)
		set.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("queues map len after drain = %d, want 0", remaining)
		}
		if err := set.WaitIdle(ctx); err != nil {
			t.Fatalf("repeated WaitIdle = %v, want nil", err)
		}
		mu.Lock()
		if got := len(order); got != chats {
			t.Fatalf("handled chats = %d, want %d", got, chats)
		}
		for i := range chats - 1 {
			chat := "chat-" + strconv.Itoa(i)
			got := order[chat]
			if len(got) != queueSize || got[0] != 1 || got[1] != 2 {
				t.Fatalf("chat %s order = %v, want [1 2]", chat, got)
			}
		}
		if got := order["gate"]; len(got) != 2 || got[0] != 1 || got[1] != 2 {
			t.Fatalf("gate order = %v, want [1 2]", got)
		}
		mu.Unlock()

		// 清理后再次提交必须重新创建队列并正常完成。
		if err := set.Submit(ctx, chatEvent("after", 1)); err != nil {
			t.Fatalf("Submit after drain: %v", err)
		}
		if err := set.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after new event: %v", err)
		}
		if got := set.Pending(); got != 0 {
			t.Fatalf("Pending after new event drained = %d, want 0", got)
		}
	})
}

// TestChatRunnerSubmitWaitBroadcastCancelAndWake639 验证 #638/#639：多个
// chat 的 SubmitWait 同时被广播唤醒，取消一个等待者不消耗其他 chat 的空位、
// 不改变计数；关闭后等待者返回 ErrClosed。
func TestChatRunnerSubmitWaitBroadcastCancelAndWake639(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		gateStarted := make(chan struct{})
		releaseGate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
		var processed atomic.Int64
		set := NewChatRunnerSetWithOptions(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.Chat.ID == "gate" {
				close(gateStarted)
				<-releaseGate
			}
			processed.Add(1)
			return nil
		}), ChatRunnerOptions{Workers: 1, QueueSize: 1}, nil)
		t.Cleanup(func() {
			release()
			_ = set.Close(context.Background())
		})
		if err := set.Submit(ctx, chatEvent("gate", 1)); err != nil {
			t.Fatalf("Submit gate: %v", err)
		}
		select {
		case <-gateStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("gate handler did not start (deadlock guard)")
		}
		if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
			t.Fatalf("Submit a1: %v", err)
		}
		if err := set.Submit(ctx, chatEvent("b", 1)); err != nil {
			t.Fatalf("Submit b1: %v", err)
		}
		if err := set.Submit(ctx, chatEvent("c", 1)); err != nil {
			t.Fatalf("Submit c1: %v", err)
		}
		var waitCount atomic.Int32
		allWaiting := make(chan struct{})
		set.onSubmitWait = func() {
			if waitCount.Add(1) == 3 {
				// 每个 waiter 首次进入等待时计数；a2/b2/c2 共 3 次。
				close(allWaiting)
			}
		}
		a2Done := make(chan error, 1)
		b2Done := make(chan error, 1)
		canceledDone := make(chan error, 1)
		go func() { a2Done <- set.SubmitWait(ctx, chatEvent("a", 2)) }()
		go func() { b2Done <- set.SubmitWait(ctx, chatEvent("b", 2)) }()
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { canceledDone <- set.SubmitWait(cancelCtx, chatEvent("c", 2)) }()
		// 等待前三个 waiter 至少各进入一次等待（若 c 取消前 queue 未满？a/b/c
		// 各自 queueSize=1 已满，都会进入等待）。
		for {
			select {
			case <-allWaiting:
				goto allWaitingReached
			case <-time.After(5 * time.Second):
				t.Fatalf("waiters did not reach wait state: count=%d", waitCount.Load())
			}
		}
	allWaitingReached:
		cancel()
		select {
		case err := <-canceledDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled SubmitWait = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("canceled SubmitWait did not return (deadlock guard)")
		}
		set.onSubmitWait = nil
		release()
		for name, ch := range map[string]chan error{"a2": a2Done, "b2": b2Done} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s SubmitWait: %v", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s SubmitWait did not wake (deadlock guard)", name)
			}
		}
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := processed.Load(); got != 6 {
			t.Fatalf("processed events = %d, want 6 (gate, a1, a2, b1, b2, c1)", got)
		}
		if got := set.Pending(); got != 0 {
			t.Fatalf("Pending after close = %d, want 0", got)
		}
	})
}

// TestChatRunnerConcurrentSubmitWaitIdleClose639 在 -race 下并发提交、
// 读取 Pending、WaitIdle 与 Close，验证无丢失唤醒/错误计数。
func TestChatRunnerConcurrentSubmitWaitIdleClose639(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		const workers = 8
		const perGoroutine = 50
		var processed atomic.Int64
		set := NewChatRunnerSetWithWorkers(ctx, HandlerFunc(func(context.Context, event.Event) error {
			processed.Add(1)
			return nil
		}), workers, 16, nil)
		defer func() { _ = set.Close(ctx) }()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := range 8 {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				for i := range perGoroutine {
					chat := "chat-" + strconv.Itoa(g%4)
					if err := set.SubmitWait(ctx, chatEvent(chat, uint64(i+1))); err != nil {
						t.Errorf("SubmitWait: %v", err)
						return
					}
					_ = set.Pending()
				}
			}(g)
		}
		submitDone := make(chan struct{})
		pendingDone := make(chan struct{})
		go func() {
			defer close(pendingDone)
			<-start
			for {
				select {
				case <-submitDone:
					return
				default:
					_ = set.Pending()
				}
			}
		}()
		close(start)
		wg.Wait()
		close(submitDone)
		<-pendingDone
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := set.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := processed.Load(); got != 8*perGoroutine {
			t.Fatalf("processed = %d, want %d", got, 8*perGoroutine)
		}
		if got := set.Pending(); got != 0 {
			t.Fatalf("Pending = %d, want 0", got)
		}
	})
}
