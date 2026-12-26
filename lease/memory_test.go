package lease

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestAcquireRenewRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	m := newMemoryWithClock(func() time.Time { return now })
	defer m.Close()

	l1, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l1.Epoch != 1 || l1.Owner == "" {
		t.Fatalf("unexpected lease: %+v", l1)
	}
	if _, err := m.Acquire(ctx, "account/a", time.Minute); !errors.Is(err, ErrHeld) {
		t.Fatalf("expected ErrHeld, got %v", err)
	}

	l1.Expires = now.Add(2 * time.Minute)
	if err := m.Renew(ctx, l1); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := m.Release(ctx, l1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch after release = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
}

func TestExpireAndFencing(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	m := newMemoryWithClock(func() time.Time { return now })
	defer m.Close()

	l1, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	now = now.Add(2 * time.Minute)
	l2, err := m.Acquire(ctx, "account/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	if err := m.Renew(ctx, l1); !errors.Is(err, ErrStale) {
		t.Fatalf("old lease renew: expected ErrStale, got %v", err)
	}
	if err := m.Release(ctx, l1); !errors.Is(err, ErrStale) {
		t.Fatalf("old lease release: expected ErrStale, got %v", err)
	}
}

// TestWatch 迁移到 synctest（#729），time.After 成为虚拟时钟死锁保护。
func TestWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		m := newMemoryWithClock(time.Now)
		defer m.Close()

		ch, err := m.Watch(ctx)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		l, err := m.Acquire(ctx, "account/a", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		select {
		case a := <-ch:
			if a.Key != l.Key || a.Owner != l.Owner || a.Epoch != l.Epoch {
				t.Fatalf("unexpected assignment: %+v", a)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for assignment")
		}
	})
}

// TestMemoryValidationUnknownKeysAndRenewDeadline 覆盖 #397：空 key、非正 TTL、
// 取消上下文、未知 key 的 ErrNotFound，以及零值/过去续约截止时间校验。
func TestMemoryValidationUnknownKeysAndRenewDeadline(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	m := newMemoryWithClock(func() time.Time { return now })
	defer m.Close()

	if _, err := m.Acquire(ctx, "", time.Minute); err == nil {
		t.Fatal("Acquire empty key should fail")
	}
	if _, err := m.Acquire(ctx, "k", 0); err == nil {
		t.Fatal("Acquire zero ttl should fail")
	}
	if _, err := m.Acquire(ctx, "k", -time.Second); err == nil {
		t.Fatal("Acquire negative ttl should fail")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Acquire(canceled, "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire canceled = %v, want context.Canceled", err)
	}

	missing := Lease{Key: "missing", Owner: "owner", Epoch: 1, Expires: now.Add(time.Minute)}
	if err := m.Renew(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Renew unknown key = %v, want ErrNotFound", err)
	}
	if err := m.Release(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Release unknown key = %v, want ErrNotFound", err)
	}

	l, err := m.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	zero := l
	zero.Expires = time.Time{}
	if err := m.Renew(ctx, zero); err == nil {
		t.Fatal("Renew with zero deadline should fail")
	}
	past := l
	past.Expires = now.Add(-time.Second)
	if err := m.Renew(ctx, past); err == nil {
		t.Fatal("Renew with past deadline should fail")
	}
	// 失败的续约不能改变原租约过期时间或所有权。
	renewed := l
	renewed.Expires = now.Add(2 * time.Minute)
	if err := m.Renew(ctx, renewed); err != nil {
		t.Fatalf("valid Renew after rejected renewals: %v", err)
	}
	// 超过原截止时间但未超过续约时间：必须仍未过期，证明续约生效。
	if m.leases["k"].Expired(now.Add(time.Minute + time.Second)) {
		t.Fatalf("valid renewal was not applied: %+v", m.leases["k"])
	}
	now = now.Add(2*time.Minute + time.Second)
	if !m.leases["k"].Expired(now) {
		t.Fatalf("renewed lease should expire at boundary: %+v", m.leases["k"])
	}
	if err := m.Release(ctx, l); !errors.Is(err, ErrStale) {
		t.Fatalf("Release expired lease = %v, want ErrStale", err)
	}
}

// TestMemoryWatchCloseSlowConsumerAndCanceledContext 覆盖 #397：
// 取消的 ctx 被拒绝、Close 关闭 channel 且重复 Close 安全、慢消费者不阻塞写入。
// #729 迁移到 synctest。
func TestMemoryWatchCloseSlowConsumerAndCanceledContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		m := newMemoryWithClock(time.Now)

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if ch, err := m.Watch(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("Watch canceled ctx = %v (ch=%v), want context.Canceled", err, ch != nil)
		}

		ch, err := m.Watch(ctx)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		capacity := cap(ch)
		if capacity == 0 {
			t.Fatal("watch channel should be buffered")
		}
		// 不读取 channel，写入超过缓冲容量的事件：Acquire 不能被慢消费者阻塞，
		// 多余通知按后端契约丢弃。
		for i := range capacity + 10 {
			key := fmt.Sprintf("slow/%d", i)
			if _, err := m.Acquire(ctx, key, time.Minute); err != nil {
				t.Fatalf("Acquire %s with full watch buffer: %v", key, err)
			}
		}
		if got := len(ch); got != capacity {
			t.Fatalf("buffered watch events = %d, want %d", got, capacity)
		}
		// 慢消费者仍能排空已缓冲事件，channel 保持打开。
		for range capacity {
			select {
			case _, ok := <-ch:
				if !ok {
					t.Fatal("watch channel closed unexpectedly")
				}
			default:
				t.Fatal("buffered watch events drained too early")
			}
		}
		m.Close()
		m.Close() // 重复 Close 必须安全。
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("watch channel delivered event after Close")
			}
		case <-time.After(time.Second):
			t.Fatal("Close did not close watch channel")
		}
		// Close 后通知被丢弃且不能向已关闭 channel 发送而 panic。
		if _, err := m.Acquire(ctx, "after/close", time.Minute); err != nil {
			t.Fatalf("Acquire after Close: %v", err)
		}
	})
}

// TestMemoryWatchReleaseOwnershipEvent 验证 Release 发布 owner 清空、epoch 递增的
// 所有权变更事件（#397）。#729 迁移到 synctest。
func TestMemoryWatchReleaseOwnershipEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		m := newMemoryWithClock(time.Now)
		defer m.Close()
		ch, err := m.Watch(ctx)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		l, err := m.Acquire(ctx, "account/release-watch", time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if got := <-ch; got.Owner != l.Owner || got.Epoch != l.Epoch {
			t.Fatalf("acquire event = %+v, want owner=%s epoch=%d", got, l.Owner, l.Epoch)
		}
		if err := m.Release(ctx, l); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if got := <-ch; got.Key != l.Key || got.Owner != "" || got.Epoch != l.Epoch+1 {
			t.Fatalf("release event = %+v, want key=%s owner empty epoch=%d", got, l.Key, l.Epoch+1)
		}
	})
}
