package fileoutbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestFileOutboxSoakBacklogAndCompactBounds 覆盖持久化 outbox 的队列背压、
// 积压恢复与压缩上界：fake clock 推进超过 DoneRetention 后，旧日志帧必须被
// 压缩删除，文件大小回落到仅保留新条目；Pending 与内存 done 表保持有界。
func TestFileOutboxSoakBacklogAndCompactBounds(t *testing.T) {
	// #729：bubble 内虚拟时钟与 WaitIdle 屏障验证积压/保留期压缩，leaktest 保留在外层。
	leaktest.Check(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		var clockNS atomic.Int64
		clockNS.Store(time.Unix(1000, 0).UTC().UnixNano())
		sendStarted := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce, startedOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		var sent atomic.Int32
		o, err := openWithHooks(ctx, Config{
			Dir:             dir,
			Workers:         1,
			QueueSize:       6,
			MaxAttempts:     2,
			DoneRetention:   time.Minute,
			CompactMinBytes: 1,
			CompactInterval: time.Nanosecond,
			Send: func(context.Context, effect.Effect) error {
				startedOnce.Do(func() { close(sendStarted) })
				<-release
				sent.Add(1)
				return nil
			},
		}, openHooks{now: func() time.Time { return time.Unix(0, clockNS.Load()).UTC() }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := o.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()

		if err := o.Enqueue(ctx, eff("inflight", "s")); err != nil {
			t.Fatalf("Enqueue inflight: %v", err)
		}
		select {
		case <-sendStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not start first send")
		}
		for i := range 6 {
			if err := o.Enqueue(ctx, eff("queued-"+string(rune('a'+i)), "s")); err != nil {
				t.Fatalf("Enqueue queued-%d: %v", i, err)
			}
		}
		if err := o.Enqueue(ctx, eff("overflow", "s")); !errors.Is(err, ErrBackpressure) {
			t.Fatalf("Enqueue overflow = %v, want ErrBackpressure", err)
		}
		o.mu.Lock()
		queueLen, pending := len(o.queues["s"].items), len(o.pending)
		o.mu.Unlock()
		if queueLen != 6 || pending != 7 {
			t.Fatalf("queue=%d pending=%d, want 6/7", queueLen, pending)
		}
		preInfo, err := os.Stat(filepath.Join(dir, "outbox.log"))
		if err != nil {
			t.Fatalf("stat pre-compact log: %v", err)
		}
		releaseSend()
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		if sent.Load() != 7 {
			t.Fatalf("sent = %d, want 7", sent.Load())
		}
		if o.Pending() != 0 {
			t.Fatalf("pending after drain = %d, want 0", o.Pending())
		}

		// 超过 DoneRetention 后追加一条：旧提交帧应按保留期裁剪，日志有界。
		clockNS.Add(int64(2 * time.Minute))
		if err := o.Enqueue(ctx, eff("after-retention", "s")); err != nil {
			t.Fatalf("Enqueue after retention: %v", err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle after retention: %v", err)
		}
		// WaitIdle 与 worker 的 compactIfNeeded 是并发路径；显式驱动一次压缩，
		// 避免依赖机器调度顺序决定压缩是否已完成。
		if err := o.compactIfNeeded(); err != nil {
			t.Fatalf("compactIfNeeded: %v", err)
		}
		if o.Pending() != 0 {
			t.Fatalf("pending after retention = %d, want 0", o.Pending())
		}
		frames := readLogFrames(t, dir)
		if len(frames) != 2 || frames[0].typ != frameEffect || frames[1].typ != frameCommit {
			t.Fatalf("compacted frames = %d types %v, want effect+commit", len(frames), frameTypes(frames))
		}
		if frames[0].effect.DedupKey != "after-retention" {
			t.Fatalf("retained effect = %q, want after-retention", frames[0].effect.DedupKey)
		}
		postInfo, err := os.Stat(filepath.Join(dir, "outbox.log"))
		if err != nil {
			t.Fatalf("stat post-compact log: %v", err)
		}
		if postInfo.Size() >= preInfo.Size() || postInfo.Size() > 4096 {
			t.Fatalf("outbox.log size post-compact = %d (pre=%d), want bounded and smaller", postInfo.Size(), preInfo.Size())
		}
		o.mu.Lock()
		doneLen, orderLen := len(o.done), len(o.doneOrder)
		o.mu.Unlock()
		if doneLen != 1 || orderLen != 1 {
			t.Fatalf("done=%d order=%d, want 1/1 after eviction", doneLen, orderLen)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

// TestFileOutboxSoakRetryDeadLetterBounded 覆盖持久化 outbox 重试/死信边界：
// 瞬态失败按 MaxAttempts 重试后成功，永久失败在 MaxAttempts 次后进入死信，
// Pending 清空且进程无 goroutine 泄漏。
func TestFileOutboxSoakRetryDeadLetterBounded(t *testing.T) {
	// #729：bubble 内同步验证重试/死信边界，leaktest 保留在外层。
	leaktest.Check(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		var mu sync.Mutex
		attempts := map[string]int{}
		var dead atomic.Int32
		o, err := Open(ctx, Config{
			Dir:           dir,
			Workers:       2,
			QueueSize:     16,
			MaxAttempts:   3,
			DoneRetention: time.Minute,
			Send: func(_ context.Context, e effect.Effect) error {
				mu.Lock()
				attempts[e.DedupKey]++
				attempt := attempts[e.DedupKey]
				mu.Unlock()
				switch {
				case e.DedupKey == "permanent":
					return errors.New("permanent")
				case e.DedupKey == "transient" && attempt < 3:
					return errors.New("transient")
				default:
					return nil
				}
			},
			OnDeadLetter: func(effect.Effect, error) { dead.Add(1) },
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := o.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = o.Close(context.Background()) }()
		for _, key := range []string{"transient", "permanent", "ok"} {
			if err := o.Enqueue(ctx, eff(key, "s")); err != nil {
				t.Fatalf("Enqueue(%s): %v", key, err)
			}
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		// 死信回调在 finish 之后执行；关闭 outbox 确保 worker 已退出后再检查计数。
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if dead.Load() != 1 {
			t.Fatalf("dead letters = %d, want 1", dead.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if attempts["transient"] != 3 || attempts["permanent"] != 3 || attempts["ok"] != 1 {
			t.Fatalf("attempts = %+v, want transient=3 permanent=3 ok=1", attempts)
		}
	})
}
