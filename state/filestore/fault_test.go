package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

var storeENOSPC = errors.New("inject ENOSPC: no space left on device")

func namespaceFilePath(dir, ns string) string {
	sum := sha256.Sum256([]byte(ns))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func setStoreHook(store *Store, hook func(string) error) {
	store.mu.Lock()
	store.hook = hook
	store.mu.Unlock()
}

func tempSnapshots(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".state-*.tmp"))
	if err != nil {
		t.Fatalf("Glob temp snapshots: %v", err)
	}
	return matches
}

// TestFilestoreFaultSaveFailureRollsBackMemoryAndDisk 覆盖编码/写/sync/rename
// 失败时的原子性：失败调用必须返回错误，内存与磁盘都保持旧值，重试后恢复。
func TestFilestoreFaultSaveFailureRollsBackMemoryAndDisk(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"save.encode", "save.write", "save.sync", "save.rename"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			store, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
				t.Fatalf("Put old: %v", err)
			}
			setStoreHook(store, func(got string) error {
				if got == op {
					return storeENOSPC
				}
				return nil
			})

			if err := store.Put(ctx, "ns", "k", []byte("new")); !errors.Is(err, storeENOSPC) {
				t.Fatalf("Put error = %v, want ENOSPC", err)
			}
			assertValue(t, store, "ns", "k", "old")

			if ok, err := store.CAS(ctx, "ns", "k", []byte("old"), []byte("cas")); ok || !errors.Is(err, storeENOSPC) {
				t.Fatalf("CAS = %v, %v; want false, ENOSPC", ok, err)
			}
			assertValue(t, store, "ns", "k", "old")

			if ok, err := store.DeleteIf(ctx, "ns", "k", []byte("old")); ok || !errors.Is(err, storeENOSPC) {
				t.Fatalf("DeleteIf = %v, %v; want false, ENOSPC", ok, err)
			}
			assertValue(t, store, "ns", "k", "old")

			if err := store.Delete(ctx, "ns", "k"); !errors.Is(err, storeENOSPC) {
				t.Fatalf("Delete error = %v, want ENOSPC", err)
			}
			assertValue(t, store, "ns", "k", "old")
			if left := tempSnapshots(t, dir); len(left) != 0 {
				t.Fatalf("failed saves leaked temp snapshots: %v", left)
			}

			// 磁盘上仍是旧快照。
			reopened, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			assertValue(t, reopened, "ns", "k", "old")

			setStoreHook(store, nil)
			if err := store.Put(ctx, "ns", "k", []byte("recovered")); err != nil {
				t.Fatalf("Put after clearing fault: %v", err)
			}
			assertValue(t, store, "ns", "k", "recovered")
			reopened2, err := Open(Config{Dir: dir})
			if err != nil {
				t.Fatalf("reopen 2: %v", err)
			}
			assertValue(t, reopened2, "ns", "k", "recovered")
		})
	}
}

func assertValue(t *testing.T, store *Store, ns, key, want string) {
	t.Helper()
	got, err := store.Get(context.Background(), ns, key)
	if err != nil {
		t.Fatalf("Get(%s/%s): %v", ns, key, err)
	}
	if string(got) != want {
		t.Fatalf("Get(%s/%s) = %q, want %q", ns, key, got, want)
	}
}

// TestFilestoreFaultFilesystemFailureRecovers 覆盖真实目录不可写/CreateTemp
// 失败：返回错误且内存回滚，恢复目录后可正常写入并在重开后可读。
func TestFilestoreFaultFilesystemFailureRecovers(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
		t.Fatalf("Put old: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll dir: %v", err)
	}
	if err := os.WriteFile(dir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("new")); err == nil {
		t.Fatal("Put with state dir occupied by file succeeded")
	}
	assertValue(t, store, "ns", "k", "old")
	if err := os.Remove(dir); err != nil {
		t.Fatalf("Remove blocker: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll dir: %v", err)
	}
	// 旧磁盘文件已随目录删除；恢复后重新写入可成功。
	if err := store.Put(ctx, "ns", "k", []byte("new")); err != nil {
		t.Fatalf("Put after restoring dir: %v", err)
	}
	assertValue(t, store, "ns", "k", "new")
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	assertValue(t, reopened, "ns", "k", "new")
}

// TestFilestoreTruncatedSnapshotReturnsExplicitError 覆盖截断/损坏快照：
// 读取必须返回明确错误而不是静默空值，且不覆盖损坏文件；恢复备份后数据可读。
func TestFilestoreTruncatedSnapshotReturnsExplicitError(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("value")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	path := namespaceFilePath(dir, "ns")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	truncated := raw[:len(raw)/2]
	if err := os.WriteFile(path, truncated, 0o600); err != nil {
		t.Fatalf("WriteFile truncated: %v", err)
	}
	broken, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open broken: %v", err)
	}
	if _, err := broken.Get(ctx, "ns", "k"); err == nil || !strings.Contains(err.Error(), "filestore: decode") {
		t.Fatalf("Get truncated snapshot error = %v, want decode error", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after error: %v", err)
	}
	if !bytes.Equal(after, truncated) {
		t.Fatal("failed read modified the truncated file")
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("restore snapshot: %v", err)
	}
	restored, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	assertValue(t, restored, "ns", "k", "value")
}

// ---- 可移植子进程崩溃恢复测试 ----

func blockStoreForever() {
	for {
		time.Sleep(time.Hour)
	}
}

func TestFilestoreCrashHelper(t *testing.T) {
	mode := os.Getenv("REMILIA_FILESTORE_CRASH_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	if mode != "before_rename" {
		t.Fatalf("unknown filestore crash mode %q", mode)
	}
	dir := os.Getenv("REMILIA_FILESTORE_CRASH_DIR")
	ready := os.Getenv("REMILIA_FILESTORE_CRASH_READY")
	ctx := context.Background()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "k1", []byte("old1")); err != nil {
		t.Fatalf("Put k1: %v", err)
	}
	setStoreHook(store, func(op string) error {
		if op == "save.rename" {
			if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
				return err
			}
			blockStoreForever()
		}
		return nil
	})
	if err := store.Put(ctx, "ns", "k2", []byte("new2")); err == nil {
		t.Fatal("blocked Put unexpectedly returned")
	}
}

type storeBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *storeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *storeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func TestFilestorePortableCrashBeforeRenameRecovers(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestFilestoreCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_FILESTORE_CRASH_MODE=before_rename",
		"REMILIA_FILESTORE_CRASH_DIR="+dir,
		"REMILIA_FILESTORE_CRASH_READY="+ready,
	)
	out := &storeBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	waitCh := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(waitCh)
	}()
	t.Cleanup(func() {
		select {
		case <-waitCh:
		default:
			_ = cmd.Process.Kill()
			<-waitCh
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-waitCh:
			t.Fatalf("helper exited early (err=%v):\n%s", waitErr, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not reach crash point:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-waitCh:
		t.Fatalf("helper exited before kill:\n%s", out.String())
	default:
	}
	_ = cmd.Process.Kill()
	select {
	case <-waitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("helper did not exit after kill:\n%s", out.String())
	}

	if stale := tempSnapshots(t, dir); len(stale) == 0 {
		t.Fatal("expected crash to leave a stale .state-*.tmp snapshot")
	}
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	if stale := tempSnapshots(t, dir); len(stale) != 0 {
		t.Fatalf("Open did not clean stale temp snapshots: %v", stale)
	}
	ctx := context.Background()
	assertValue(t, store, "ns", "k1", "old1")
	if _, err := store.Get(ctx, "ns", "k2"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get k2 after crash = %v, want ErrNotFound (rename never happened)", err)
	}
	if err := store.Put(ctx, "ns", "k2", []byte("new2")); err != nil {
		t.Fatalf("Put k2 after recovery: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	assertValue(t, reopened, "ns", "k1", "old1")
	assertValue(t, reopened, "ns", "k2", "new2")
}
