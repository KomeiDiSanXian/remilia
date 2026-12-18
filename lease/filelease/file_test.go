package filelease

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/lease/leasetest"
)

func openTest(t *testing.T, dir, owner string) *Assigner {
	t.Helper()
	a, err := Open(Config{Dir: dir, Owner: owner, PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestAcquireRenewRelease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")

	l, err := a.Acquire(ctx, "account/t/p/a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l.Epoch != 1 || l.Owner != "node-a" {
		t.Fatalf("unexpected lease: %+v", l)
	}
	if err := a.Renew(ctx, l); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	stale := l
	stale.Epoch++
	if err := a.Renew(ctx, stale); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew stale = %v, want ErrStale", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := a.Release(ctx, l); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("second Release = %v, want ErrStale", err)
	}
}

func TestSecondOwnerHeldAndEpochAdvances(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire a: %v", err)
	}
	if _, err := b.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("Acquire b = %v, want ErrHeld", err)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release a: %v", err)
	}
	l2, err := b.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire b after release: %v", err)
	}
	if l2.Epoch != 2 {
		t.Fatalf("epoch = %d, want 2", l2.Epoch)
	}
}

func TestAcquireSameAssignerHeld(t *testing.T) {
	ctx := context.Background()
	a := openTest(t, t.TempDir(), "node-a")
	if _, err := a.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
}

func TestWatchReportsOwnerChange(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	a := openTest(t, dir, "node-a")
	b := openTest(t, dir, "node-b")

	ch, err := b.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	select {
	case got := <-ch:
		if got.Key != "k" || got.Owner != "node-a" || got.Epoch != l.Epoch {
			t.Fatalf("assignment = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for assignment")
	}
}

func TestCloseReleasesLocks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, err := Open(Config{Dir: dir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, ErrClosed) {
		t.Fatalf("Acquire after Close = %v, want ErrClosed", err)
	}
	b := openTest(t, dir, "node-b")
	if _, err := b.Acquire(ctx, "k", time.Minute); err != nil {
		t.Fatalf("Acquire by b after a.Close: %v", err)
	}
}

type fileTestBackend struct {
	mu        sync.Mutex
	now       time.Time
	dir       string
	assigners []*Assigner
}

func newFileTestBackend(t *testing.T) *fileTestBackend {
	t.Helper()
	b := &fileTestBackend{now: time.Unix(1700000000, 0), dir: t.TempDir()}
	t.Cleanup(func() {
		b.mu.Lock()
		assigners := append([]*Assigner(nil), b.assigners...)
		b.mu.Unlock()
		for _, a := range assigners {
			_ = a.Close()
		}
	})
	return b
}

func (b *fileTestBackend) Open(t *testing.T, owner string) lease.Assigner {
	t.Helper()
	a, err := openWithClock(Config{Dir: b.dir, Owner: owner, PollInterval: 2 * time.Millisecond}, b.Now)
	if err != nil {
		t.Fatalf("openWithClock: %v", err)
	}
	b.mu.Lock()
	b.assigners = append(b.assigners, a)
	b.mu.Unlock()
	return a
}

// Expire 仅为满足 Backend 接口；filelease 基于 OS 锁，TTL 不触发自动过期。
func (b *fileTestBackend) Expire(*testing.T, string) {}

func (b *fileTestBackend) Now() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now
}

func (b *fileTestBackend) Advance(d time.Duration) {
	b.mu.Lock()
	b.now = b.now.Add(d)
	b.mu.Unlock()
}

// TestFileLeaseContract 运行跨后端契约套件（#397）。
func TestFileLeaseContract(t *testing.T) {
	leasetest.Run(t, leasetest.Suite{
		New:                    func(t *testing.T) leasetest.Backend { return newFileTestBackend(t) },
		SupportsExpiryTakeover: false,
		WatchEvents:            true,
		WatchClosesOnCancel:    true,
	})
}

func TestOpenValidationAndDefaults(t *testing.T) {
	if _, err := Open(Config{Owner: "node"}); err == nil {
		t.Fatal("Open with empty dir should fail")
	}
	if _, err := Open(Config{Dir: t.TempDir()}); err == nil {
		t.Fatal("Open with empty owner should fail")
	}
	dir := t.TempDir()
	a, err := Open(Config{Dir: dir, Owner: "node"})
	if err != nil {
		t.Fatalf("Open defaults: %v", err)
	}
	if a.cfg.PollInterval != time.Second {
		t.Fatalf("default PollInterval = %v, want 1s", a.cfg.PollInterval)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	a, err = Open(Config{Dir: dir, Owner: "node", PollInterval: 25 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open explicit poll: %v", err)
	}
	if a.cfg.PollInterval != 25*time.Millisecond {
		t.Fatalf("explicit PollInterval = %v", a.cfg.PollInterval)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close explicit: %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := Open(Config{Dir: blocker, Owner: "node"}); err == nil {
		t.Fatal("Open with file as dir should fail")
	}
}

func TestCorruptEpochAndMeta(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	id := hashKey("k")
	epochPath := filepath.Join(dir, id+".epoch")
	metaPath := filepath.Join(dir, id+".meta")
	if err := os.WriteFile(epochPath, []byte("not-a-number"), 0o600); err != nil {
		t.Fatalf("write corrupt epoch: %v", err)
	}
	a := openTest(t, dir, "node-a")
	if _, err := a.Acquire(ctx, "k", time.Minute); err == nil || !strings.Contains(err.Error(), "invalid epoch") {
		t.Fatalf("Acquire with corrupt epoch = %v, want invalid epoch error", err)
	}
	if _, err := os.Stat(metaPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt epoch acquire left meta file: %v", err)
	}
	if len(a.held) != 0 {
		t.Fatalf("corrupt epoch acquire leaked held entry: %+v", a.held)
	}
	// 损坏的 epoch 不得长期占锁；修复后可正常获取。
	if err := os.WriteFile(epochPath, []byte("0"), 0o600); err != nil {
		t.Fatalf("repair epoch: %v", err)
	}
	b := openTest(t, dir, "node-b")
	l, err := b.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after epoch repair: %v", err)
	}
	if l.Epoch != 1 {
		t.Fatalf("epoch after repair = %d, want 1", l.Epoch)
	}
	if err := b.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// 损坏的 .meta 被 Watch 跳过；Acquire 会用有效内容覆盖它并产生事件。
	metaDir := t.TempDir()
	corruptID := hashKey("corrupt")
	if err := os.WriteFile(filepath.Join(metaDir, corruptID+".meta"), []byte("{bad-json"), 0o600); err != nil {
		t.Fatalf("write corrupt meta: %v", err)
	}
	watcher := openTest(t, metaDir, "node-watch")
	watchCtx, cancel := context.WithCancel(ctx)
	ch, err := watcher.Watch(watchCtx)
	if err != nil {
		cancel()
		t.Fatalf("Watch: %v", err)
	}
	holder := openTest(t, metaDir, "node-a")
	l, err = holder.Acquire(ctx, "corrupt", time.Minute)
	if err != nil {
		cancel()
		t.Fatalf("Acquire overwriting corrupt meta: %v", err)
	}
	got := waitAssignment(t, ch)
	if got.Key != "corrupt" || got.Owner != "node-a" || got.Epoch != l.Epoch {
		cancel()
		t.Fatalf("assignment after corrupt meta = %+v", got)
	}
	cancel()
	waitClosed(t, ch)
}

func TestAcquireWriteFailureRollsBackLock(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	id := hashKey("k")
	// 用同名目录阻塞 rename，确保 nextEpoch 已写入但 meta 写入失败。
	metaBlocker := filepath.Join(dir, id+".meta")
	if err := os.Mkdir(metaBlocker, 0o755); err != nil {
		t.Fatalf("mkdir meta blocker: %v", err)
	}
	a := openTest(t, dir, "node-a")
	if _, err := a.Acquire(ctx, "k", time.Minute); err == nil {
		t.Fatal("Acquire with meta rename failure should fail")
	}
	if len(a.held) != 0 {
		t.Fatalf("failed Acquire leaked held entry: %+v", a.held)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".meta.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed Acquire left temp meta: %v", err)
	}
	if err := os.Remove(metaBlocker); err != nil {
		t.Fatalf("remove meta blocker: %v", err)
	}
	b := openTest(t, dir, "node-b")
	l, err := b.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after failed write: %v", err)
	}
	// 失败路径已持久化 epoch=1，下一次单调递增到 2，不出现重复 epoch。
	if l.Epoch != 2 {
		t.Fatalf("epoch after failed write = %d, want 2", l.Epoch)
	}
	if err := b.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestRenewWriteFailureRollsBackExpiry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	a, err := openWithClock(Config{Dir: dir, Owner: "node-a", PollInterval: time.Millisecond}, func() time.Time { return now })
	if err != nil {
		t.Fatalf("openWithClock: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !l.Expires.Equal(now.Add(time.Minute)) {
		t.Fatalf("Expires = %v, want %v", l.Expires, now.Add(time.Minute))
	}
	blocker := filepath.Join(dir, hashKey("k")+".meta.tmp")
	if err := os.Mkdir(blocker, 0o755); err != nil {
		t.Fatalf("mkdir temp blocker: %v", err)
	}
	failed := l
	failed.Expires = now.Add(3 * time.Minute)
	if err := a.Renew(ctx, failed); err == nil {
		t.Fatal("Renew with write failure should fail")
	}
	if got := readMeta(t, dir, "k"); !got.Expires.Equal(l.Expires) {
		t.Fatalf("failed Renew changed persisted expiry to %v, want %v", got.Expires, l.Expires)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("remove temp blocker: %v", err)
	}
	// 若失败路径提前改了内存 Expires，本次较短的合法延长会被当作“不延长”
	// 而把失败请求的 3m 写盘；正确行为应写入本次的 2m（#397）。
	good := l
	good.Expires = now.Add(2 * time.Minute)
	if err := a.Renew(ctx, good); err != nil {
		t.Fatalf("Renew after failed write: %v", err)
	}
	if got := readMeta(t, dir, "k"); !got.Expires.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("persisted expiry after recovery = %v, want %v", got.Expires, now.Add(2*time.Minute))
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestLockLossRenewAndReleaseFenced(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, err := Open(Config{Dir: dir, Owner: "node-a"})
	if err != nil {
		t.Fatalf("Open a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	l1, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire a: %v", err)
	}
	h := a.held["k"]
	if h == nil {
		t.Fatal("held lease missing")
	}
	// 直接释放底层 OS 锁模拟锁丢失（崩溃/文件锁异常释放无法通过公开 API 注入）。
	if err := h.lock.Unlock(); err != nil {
		t.Fatalf("simulate lock loss: %v", err)
	}
	if err := a.Renew(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Renew after lock loss = %v, want ErrStale", err)
	}
	b := openTest(t, dir, "node-b")
	l2, err := b.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire b after lock loss: %v", err)
	}
	if l2.Epoch != 2 {
		t.Fatalf("b epoch = %d, want 2", l2.Epoch)
	}
	if err := a.Release(ctx, l1); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale Release after lock loss = %v, want ErrStale", err)
	}
	// 旧 assigner 的 Release/Close 都不能删除新 owner 的 meta。
	if got := readMeta(t, dir, "k"); got.Owner != "node-b" || got.Epoch != 2 {
		t.Fatalf("meta after stale Release = %+v", got)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close a: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, hashKey("k")+".meta")); err != nil {
		t.Fatalf("stale Close removed new owner meta: %v", err)
	}
	renewed := l2
	renewed.Expires = l2.Expires.Add(time.Minute)
	if err := b.Renew(ctx, renewed); err != nil {
		t.Fatalf("new owner Renew: %v", err)
	}
	if got := readMeta(t, dir, "k"); !got.Expires.Equal(renewed.Expires) {
		t.Fatalf("new owner meta expiry = %v, want %v", got.Expires, renewed.Expires)
	}
	if err := b.Release(ctx, l2); err != nil {
		t.Fatalf("Release b: %v", err)
	}
}

func TestFileExpiredObservationKeepsLock(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	clock := func() time.Time { return now }
	a, err := openWithClock(Config{Dir: dir, Owner: "node-a"}, clock)
	if err != nil {
		t.Fatalf("openWithClock a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	l, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !l.Expires.Equal(now.Add(time.Minute)) {
		t.Fatalf("Expires = %v, want %v", l.Expires, now.Add(time.Minute))
	}
	now = now.Add(2 * time.Minute)
	if !l.Expired(now) {
		t.Fatalf("lease should be observationally expired at %v", now)
	}
	b := openTest(t, dir, "node-b")
	if _, err := b.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("Acquire after observation TTL = %v, want ErrHeld (OS lock still held)", err)
	}
	renewed := l
	renewed.Expires = now.Add(time.Minute)
	if err := a.Renew(ctx, renewed); err != nil {
		t.Fatalf("Renew while lock held after observation TTL: %v", err)
	}
	if got := readMeta(t, dir, "k"); !got.Expires.Equal(renewed.Expires) {
		t.Fatalf("renewed meta expiry = %v, want %v", got.Expires, renewed.Expires)
	}
	if err := a.Release(ctx, l); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestWatchCancelDeleteAndClose(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	watcher := openTest(t, dir, "node-b")
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := watcher.Watch(watchCtx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	a := openTest(t, dir, "node-a")
	l1, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire l1: %v", err)
	}
	got := waitAssignment(t, ch)
	if got.Key != "k" || got.Owner != "node-a" || got.Epoch != l1.Epoch {
		t.Fatalf("first assignment = %+v", got)
	}
	// 删除 meta（Release）后重新创建（Acquire）：watcher 必须报告新 epoch。
	if err := a.Release(ctx, l1); err != nil {
		t.Fatalf("Release l1: %v", err)
	}
	l2, err := a.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire l2: %v", err)
	}
	if l2.Epoch != l1.Epoch+1 {
		t.Fatalf("epoch after delete/recreate = %d, want %d", l2.Epoch, l1.Epoch+1)
	}
	got = waitAssignment(t, ch)
	if got.Key != "k" || got.Owner != "node-a" || got.Epoch != l2.Epoch {
		t.Fatalf("assignment after delete/recreate = %+v", got)
	}
	cancel()
	waitClosed(t, ch)
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("Acquire while held = %v, want ErrHeld", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close a: %v", err)
	}
	if _, err := a.Acquire(ctx, "k", time.Minute); !errors.Is(err, ErrClosed) {
		t.Fatalf("Acquire after Close = %v, want ErrClosed", err)
	}
	if err := a.Release(ctx, l2); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("Release after Close = %v, want ErrStale", err)
	}
	// Close 释放锁并移除 meta，watcher assigner 可接管并拿到下一个 epoch。
	l3, err := watcher.Acquire(ctx, "k", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after Close: %v", err)
	}
	if l3.Epoch != l2.Epoch+1 {
		t.Fatalf("epoch after Close takeover = %d, want %d", l3.Epoch, l2.Epoch+1)
	}
	if err := watcher.Release(ctx, l3); err != nil {
		t.Fatalf("Release l3: %v", err)
	}
}

func readMeta(t *testing.T, dir, key string) lease.Lease {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, hashKey(key)+".meta"))
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	var l lease.Lease
	if err := jsonx.Unmarshal(raw, &l); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	return l
}

func waitAssignment(t *testing.T, ch <-chan lease.Assignment) lease.Assignment {
	t.Helper()
	select {
	case got, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed before assignment")
		}
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for watch assignment")
		return lease.Assignment{}
	}
}

func waitClosed(t *testing.T, ch <-chan lease.Assignment) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline.C:
			t.Fatal("watch channel did not close")
		}
	}
}

func TestReplaceFileRetriesTransientRename(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "x.meta")
	tmp := dst + ".tmp"
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	if err := os.WriteFile(tmp, []byte("new"), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	calls := 0
	err := replaceFileWithRename(tmp, dst, func(oldPath, newPath string) error {
		calls++
		if calls == 1 {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: os.ErrPermission}
		}
		return os.Rename(oldPath, newPath)
	}, 0)
	if err != nil {
		t.Fatalf("replaceFileWithRename: %v", err)
	}
	if calls != 2 {
		t.Fatalf("rename calls = %d, want 2", calls)
	}
	raw, err := os.ReadFile(dst)
	if err != nil || string(raw) != "new" {
		t.Fatalf("dst content = %q, %v; want new", raw, err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tmp still exists: %v", err)
	}
}

func TestReplaceFilePersistentRenameErrorBounded(t *testing.T) {
	calls := 0
	err := replaceFileWithRename("x.tmp", "x.meta", func(oldPath, newPath string) error {
		calls++
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: os.ErrPermission}
	}, 0)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("persistent rename err = %v, want permission", err)
	}
	if calls != 11 {
		t.Fatalf("rename calls = %d, want 11 (1 + 10 retries)", calls)
	}
}
