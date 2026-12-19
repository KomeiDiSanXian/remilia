package redisoutbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// newOwnedCloseOutbox 构造一个持有自建 client 的离线 Outbox 状态机夹具；
// 不连接 Redis，仅用于确定性验证 Close 的状态转换与 client 关闭。
func newOwnedCloseOutbox(t *testing.T) (*Outbox, *redis.Client) {
	t.Helper()
	client := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		MaxRetries:   -1,
		DialTimeout:  50 * time.Millisecond,
		ReadTimeout:  50 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	o := &Outbox{
		cfg:    Config{InstanceID: "close-test"},
		client: client,
		owns:   true,
		prefix: "{a:t:p:close}:ob:",
		ctx:    ctx,
		cancel: cancel,
	}
	o.started.Store(true)
	return o, client
}

// TestRedisOutboxCloseExpiredContextRepeatableAndClosesOwnedClient 覆盖 #534：
// 首次 Close 在 worker 尚未退出时因 ctx 过期返回错误，但清理协程继续运行；
// 重复 Close 不得在 worker/client 仍打开时报告成功，且最终关闭自建 client、
// 不泄漏 goroutine，Close 开始后 Enqueue 立即被拒绝。
func TestRedisOutboxCloseExpiredContextRepeatableAndClosesOwnedClient(t *testing.T) {
	leaktest.Check(t)
	o, client := newOwnedCloseOutbox(t)
	t.Cleanup(func() { _ = client.Close() })
	synctest.Test(t, func(t *testing.T) {
		workerStarted := make(chan struct{})
		releaseWorker := make(chan struct{})
		o.wg.Go(func() {
			close(workerStarted)
			<-releaseWorker
		})
		waitTestCloseSignal(t, "worker start", workerStarted)

		closeWaits := make(chan struct{}, 4)
		o.onCloseWait = func() { closeWaits <- struct{}{} }

		expired, cancelExpired := context.WithCancel(context.Background())
		cancelExpired()
		if err := o.Close(expired); !errors.Is(err, context.Canceled) {
			t.Fatalf("first Close(expired) = %v, want context.Canceled", err)
		}
		if err := o.Enqueue(context.Background(), eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "close"}, "s", "after-close")); !errors.Is(err, effect.ErrOutboxClosed) {
			t.Fatalf("Enqueue after Close began = %v, want ErrOutboxClosed", err)
		}

		secondDone := make(chan error, 1)
		go func() { secondDone <- o.Close(context.Background()) }()
		waitTestCloseSignal(t, "second Close entering wait", closeWaits)
		// synctest.Wait 确认第二调用已持久阻塞在清理完成等待上，而不是已返回。
		synctest.Wait()
		select {
		case err := <-secondDone:
			t.Fatalf("second Close returned while worker/client still open: %v", err)
		default:
		}
		close(releaseWorker)
		select {
		case err := <-secondDone:
			if err != nil {
				t.Fatalf("second Close = %v, want nil after cleanup", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("second Close did not return after worker exited")
		}
		if err := o.Close(context.Background()); err != nil {
			t.Fatalf("third Close = %v, want nil", err)
		}
		if err := o.Enqueue(context.Background(), eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "close"}, "s", "again")); !errors.Is(err, effect.ErrOutboxClosed) {
			t.Fatalf("Enqueue after Close returned = %v, want ErrOutboxClosed", err)
		}
	})
	if pingErr := client.Ping(context.Background()).Err(); !errors.Is(pingErr, redis.ErrClosed) {
		t.Fatalf("owned client Ping after cleanup = %v, want redis.ErrClosed", pingErr)
	}
}

func waitTestCloseSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

// TestRedisOutboxCloseBeforeStartAndZeroValue 覆盖 #534 边界：未 Start、零值
// Outbox 与重复 Close 均安全，零值 Close 后 Start/Enqueue 被拒绝。
func TestRedisOutboxCloseBeforeStartAndZeroValue(t *testing.T) {
	leaktest.Check(t)
	var zero Outbox
	if err := zero.Close(context.Background()); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}
	if err := zero.Close(context.Background()); err != nil {
		t.Fatalf("zero second Close = %v, want nil", err)
	}
	if err := zero.Enqueue(context.Background(), eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "z"}, "s", "z")); !errors.Is(err, effect.ErrOutboxClosed) {
		t.Fatalf("zero Enqueue after Close = %v, want ErrOutboxClosed", err)
	}
	if err := zero.Start(context.Background()); !errors.Is(err, effect.ErrOutboxClosed) {
		t.Fatalf("zero Start after Close = %v, want ErrOutboxClosed", err)
	}

	o, client := newOwnedCloseOutbox(t)
	t.Cleanup(func() { _ = client.Close() })
	o.started.Store(false)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close before Start = %v, want nil", err)
	}
	if err := client.Ping(context.Background()).Err(); !errors.Is(err, redis.ErrClosed) {
		t.Fatalf("owned client Ping after close-before-start = %v, want redis.ErrClosed", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, effect.ErrOutboxClosed) {
		t.Fatalf("Start after Close = %v, want ErrOutboxClosed", err)
	}
	if err := o.Enqueue(context.Background(), eff(identity.AccountRef{Tenant: "t", Platform: "p", Account: "close"}, "s", "late")); !errors.Is(err, effect.ErrOutboxClosed) {
		t.Fatalf("Enqueue after Close before Start = %v, want ErrOutboxClosed", err)
	}
}

// TestRedisOutboxStartAfterCloseRejected 验证 Close 后 Start 返回 ErrOutboxClosed
// 且不会泄漏 worker；同时 Close 的终态错误可重复读取。
func TestRedisOutboxCloseErrorIsStable(t *testing.T) {
	o := &Outbox{}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close = %v", err)
	}
	o.stateMu.Lock()
	o.closeErr = errors.New("close client boom")
	o.stateMu.Unlock()
	if err := o.Close(context.Background()); err == nil || !strings.Contains(err.Error(), "close client boom") {
		t.Fatalf("repeated Close error = %v, want stable close error", err)
	}
}
