package runtime

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func chatEvent(chat string, seq uint64) event.Event {
	return event.Event{Chat: event.Chat{ID: chat}, Seq: seq}
}

// #729：本文件 ChatRunner 测试迁移到 synctest，阻塞释放与 Close 均在 bubble
// 内通过清理路径保证执行，time.After 仅作为虚拟时钟死锁保护。
func TestChatRunnerSerialPerChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		var got []event.Event
		set := NewChatRunnerSet(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
			mu.Lock()
			got = append(got, e)
			mu.Unlock()
			return nil
		}), 8, nil)
		defer func() { _ = set.Close(ctx) }()

		for i := range uint64(5) {
			if err := set.Submit(ctx, chatEvent("a", i)); err != nil {
				t.Fatalf("Submit: %v", err)
			}
		}
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 5 {
			t.Fatalf("len(got) = %d, want 5", len(got))
		}
		for i, e := range got {
			if e.Seq != uint64(i) {
				t.Fatalf("order[%d] = %d, want %d", i, e.Seq, i)
			}
		}
	})
}

func TestChatRunnerParallelAcrossChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan string, 2)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
		set := NewChatRunnerSet(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
			started <- e.Chat.ID
			<-release
			return nil
		}), 4, nil)
		defer func() {
			releaseAll()
			_ = set.Close(ctx)
		}()

		if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
			t.Fatalf("Submit a: %v", err)
		}
		if err := set.Submit(ctx, chatEvent("b", 1)); err != nil {
			t.Fatalf("Submit b: %v", err)
		}
		for range 2 {
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for both chats to start")
			}
		}
		releaseAll()
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestChatRunnerQueueFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{}, 1)
		set := NewChatRunnerSet(ctx, HandlerFunc(func(context.Context, event.Event) error {
			started <- struct{}{}
			<-release
			return nil
		}), 1, nil)
		defer func() {
			releaseAll()
			_ = set.Close(ctx)
		}()

		if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
			t.Fatalf("first Submit: %v", err)
		}
		<-started
		if err := set.Submit(ctx, chatEvent("a", 2)); err != nil {
			t.Fatalf("second Submit: %v", err)
		}
		if err := set.Submit(ctx, chatEvent("a", 3)); err != ErrQueueFull {
			t.Fatalf("third Submit = %v, want ErrQueueFull", err)
		}
		releaseAll()
		_ = set.Close(ctx)
	})
}

func TestChatRunnerSubmitWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		started := make(chan struct{}, 1)
		var mu sync.Mutex
		var order []uint64
		set := NewChatRunnerSetWithWorkers(ctx, HandlerFunc(func(_ context.Context, e event.Event) error {
			if e.Seq == 1 {
				started <- struct{}{}
				<-release
			}
			mu.Lock()
			order = append(order, e.Seq)
			mu.Unlock()
			return nil
		}), 1, 1, nil)
		t.Cleanup(func() {
			releaseHandler()
			_ = set.Close(context.Background())
		})
		waitSpace := make(chan struct{})
		var waitOnce sync.Once
		set.onSubmitWait = func() { waitOnce.Do(func() { close(waitSpace) }) }

		if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		<-started
		if err := set.Submit(ctx, chatEvent("a", 2)); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- set.SubmitWait(ctx, chatEvent("a", 3)) }()
		select {
		case <-waitSpace:
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitWait did not enter wait (deadlock guard)")
		}
		select {
		case err := <-done:
			t.Fatalf("SubmitWait returned before space: %v", err)
		default:
		}
		releaseHandler()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SubmitWait: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitWait did not return")
		}
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
			t.Fatalf("order = %v, want [1 2 3]", order)
		}
	})
}

// 修复 #389：Pending 必须覆盖从队列弹出事件到 invoke 增加 active 之间的窗口；
// WaitIdle 不能在该事件即将执行时提前返回。
func TestChatRunnerWaitIdleCoversPoppedEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		entered := make(chan struct{})
		releaseHandlerCh := make(chan struct{})
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(releaseHandlerCh) }) }
		set := NewChatRunnerSet(ctx, HandlerFunc(func(context.Context, event.Event) error {
			close(entered)
			<-releaseHandlerCh
			return nil
		}), 1, nil)
		t.Cleanup(func() {
			releaseHandler()
			_ = set.Close(context.Background())
		})

		// 在 worker 弹出事件后、调用 invoke 前确定性暂停，命中 #389 的窗口。
		popped := make(chan struct{})
		resumePop := make(chan struct{})
		var resumeOnce sync.Once
		resumePopEvent := func() { resumeOnce.Do(func() { close(resumePop) }) }
		defer resumePopEvent()
		set.afterPop = func() {
			close(popped)
			<-resumePop
		}
		waiting := make(chan struct{})
		set.onWaitIdle = func() { close(waiting) }

		if err := set.Submit(ctx, chatEvent("a", 1)); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-popped:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not pop event")
		}

		// 事件已在 pop 与 invoke 之间：Pending 必须仍为 1。
		if got := set.Pending(); got != 1 {
			t.Fatalf("Pending in popped window = %d, want 1", got)
		}

		waitDone := make(chan error, 1)
		go func() { waitDone <- set.WaitIdle(ctx) }()
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not enter wait (deadlock guard)")
		}
		select {
		case err := <-waitDone:
			t.Fatalf("WaitIdle returned during popped window: %v", err)
		default:
		}
		if got := set.Pending(); got != 1 {
			t.Fatalf("Pending after WaitIdle probe = %d, want 1", got)
		}

		resumePopEvent()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not enter")
		}
		select {
		case err := <-waitDone:
			t.Fatalf("WaitIdle returned while handler blocked: %v", err)
		default:
		}
		if got := set.Pending(); got != 1 {
			t.Fatalf("Pending while handler blocked = %d, want 1", got)
		}

		releaseHandler()
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("WaitIdle: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not return after handler finished")
		}
		if got := set.Pending(); got != 0 {
			t.Fatalf("Pending after handler finished = %d, want 0", got)
		}
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestChatRunnerCloseRejectsSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		set := NewChatRunnerSet(ctx, HandlerFunc(func(context.Context, event.Event) error { return nil }), 1, nil)
		if err := set.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := set.Submit(ctx, chatEvent("a", 1)); err != ErrClosed {
			t.Fatalf("Submit after close = %v, want ErrClosed", err)
		}
	})
}
