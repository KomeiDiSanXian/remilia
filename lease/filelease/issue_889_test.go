package filelease

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// TestReleaseRemovesMetaBeforeUnlockHandoff889 回归 #889：Release 必须在仍持有
// 文件锁时删除自己的 .meta；若先解锁再删除，接任者可能在窗口内已获取锁并写入
// 新 meta，随后被旧 owner 的延迟删除误删。afterUnlock 钩子紧贴 Unlock（早于
// Close 与一切 meta 删除）让新 owner 并发接管写 meta，确定性验证新 meta 保留。
func TestReleaseRemovesMetaBeforeUnlockHandoff889(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	l1, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire a: %v", err)
	}
	type acquireResult struct {
		lease lease.Lease
		err   error
	}
	handoffCh := make(chan acquireResult, 1)
	var handoff lease.Lease
	var handoffErr error
	hookCalls := 0
	a.afterUnlock = func(key string) {
		if key != "k" {
			return
		}
		hookCalls++
		// 在解锁窗口内让新 owner 在独立 goroutine 并发接管写 meta。
		go func() {
			l, err := b.Acquire(ctx, key, time.Minute)
			handoffCh <- acquireResult{lease: l, err: err}
		}()
		res := <-handoffCh
		handoff, handoffErr = res.lease, res.err
	}
	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release a: %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("afterUnlock hook calls = %d, want 1", hookCalls)
	}
	if handoffErr != nil {
		t.Fatalf("handoff Acquire b in unlock window: %v", handoffErr)
	}
	if handoff.Owner != "node-b" || handoff.Epoch != l1.Epoch+1 {
		t.Fatalf("handoff lease = %+v, want owner node-b epoch %d", handoff, l1.Epoch+1)
	}
	if got := readMeta(t, dir, "k"); got.Owner != "node-b" || got.Epoch != handoff.Epoch {
		t.Fatalf("meta after handoff = %+v, want new owner node-b epoch %d", got, handoff.Epoch)
	}
	if err := b.Release(ctx, handoff); err != nil {
		t.Fatalf("Release b: %v", err)
	}
}

// TestCloseRemovesMetaBeforeUnlockHandoff889 回归 #889：Close 同样必须先删除
// meta 再解锁；afterUnlock 在 Unlock 后、Close 前让新 owner 写入 meta，确保
// 后续 Close/清理不会删除新 owner 的 meta。
func TestCloseRemovesMetaBeforeUnlockHandoff889(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	l1, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire a: %v", err)
	}
	var handoff lease.Lease
	var handoffErr error
	hookCalls := 0
	a.afterUnlock = func(key string) {
		if key != "k" {
			return
		}
		hookCalls++
		handoff, handoffErr = b.Acquire(ctx, key, time.Minute)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close a: %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("afterUnlock hook calls = %d, want 1", hookCalls)
	}
	if handoffErr != nil {
		t.Fatalf("handoff Acquire b after Close unlock: %v", handoffErr)
	}
	if handoff.Owner != "node-b" || handoff.Epoch != l1.Epoch+1 {
		t.Fatalf("handoff lease = %+v, want owner node-b epoch %d", handoff, l1.Epoch+1)
	}
	if got := readMeta(t, dir, "k"); got.Owner != "node-b" || got.Epoch != handoff.Epoch {
		t.Fatalf("meta after Close handoff = %+v, want new owner node-b epoch %d", got, handoff.Epoch)
	}
	if err := b.Release(ctx, handoff); err != nil {
		t.Fatalf("Release b: %v", err)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release after Close = %v, want ErrStale", err)
	}
}
