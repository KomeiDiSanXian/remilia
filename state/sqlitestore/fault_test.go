package sqlitestore

import (
	"bytes"
	"context"
	"database/sql"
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

func openSQLiteStore(t *testing.T, path string, busy time.Duration) *Store {
	t.Helper()
	store, err := Open(Config{Path: path, BusyTimeout: busy})
	if err != nil {
		t.Fatalf("Open sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func assertSQLiteValue(t *testing.T, store *Store, ns, key, want string) {
	t.Helper()
	got, err := store.Get(context.Background(), ns, key)
	if err != nil {
		t.Fatalf("Get(%s/%s): %v", ns, key, err)
	}
	if string(got) != want {
		t.Fatalf("Get(%s/%s) = %q, want %q", ns, key, got, want)
	}
}

// TestSQLiteStoreWriteFailurePreservesPreviousValueAndRecovers 使用第二个连接
// 持有写事务制造真实的 SQLITE_BUSY 写失败，验证 Put/CAS/Delete 错误分类与恢复。
func TestSQLiteStoreWriteFailurePreservesPreviousValueAndRecovers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store := openSQLiteStore(t, path, 30*time.Millisecond)
	if err := store.Put(ctx, "ns", "k", []byte("old")); err != nil {
		t.Fatalf("Put old: %v", err)
	}

	blocker, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open blocker: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker.Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	locked := true
	release := func() {
		if locked {
			locked = false
			if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Fatalf("ROLLBACK: %v", err)
			}
		}
	}
	defer release()

	if err := store.Put(ctx, "ns", "k", []byte("new")); err == nil {
		t.Fatal("Put under write lock succeeded")
	}
	assertSQLiteValue(t, store, "ns", "k", "old")

	if ok, err := store.CAS(ctx, "ns", "k", []byte("old"), []byte("cas")); err == nil || ok {
		t.Fatalf("CAS under write lock = %v, %v; want error", ok, err)
	}
	assertSQLiteValue(t, store, "ns", "k", "old")

	if err := store.Delete(ctx, "ns", "k"); err == nil {
		t.Fatal("Delete under write lock succeeded")
	}
	assertSQLiteValue(t, store, "ns", "k", "old")

	release()
	if err := store.Put(ctx, "ns", "k", []byte("new")); err != nil {
		t.Fatalf("Put after lock released: %v", err)
	}
	assertSQLiteValue(t, store, "ns", "k", "new")

	reopened := openSQLiteStore(t, path, time.Second)
	assertSQLiteValue(t, reopened, "ns", "k", "new")
}

// TestSQLiteStoreTruncatedFileIsRejectedWithoutSilentLoss 覆盖截断数据库：
// Open 或读取必须返回明确错误，不能静默表现为空状态；恢复备份后可读。
func TestSQLiteStoreTruncatedFileIsRejectedWithoutSilentLoss(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	store, err := Open(Config{Path: path, BusyTimeout: time.Second})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	value := bytes.Repeat([]byte("payload-0123456789"), 1024)
	if err := store.Put(ctx, "ns", "k", value); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	if len(raw) < 8192 {
		t.Fatalf("database unexpectedly small: %d", len(raw))
	}
	backup := append([]byte(nil), raw...)
	truncated := raw[:512]
	if err := os.WriteFile(path, truncated, 0o600); err != nil {
		t.Fatalf("WriteFile truncated db: %v", err)
	}

	broken, err := Open(Config{Path: path, BusyTimeout: 200 * time.Millisecond})
	if err == nil {
		t.Cleanup(func() { _ = broken.Close() })
		_, getErr := broken.Get(ctx, "ns", "k")
		if getErr == nil || errors.Is(getErr, state.ErrNotFound) {
			t.Fatalf("truncated DB silently reported empty/missing state: %v", getErr)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after error: %v", err)
	}
	if !bytes.Equal(after, truncated) {
		t.Fatal("failed open/read rewrote truncated database")
	}
	// 清理可能的 WAL 旁路文件后再恢复主库备份。
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatalf("restore db backup: %v", err)
	}
	restored := openSQLiteStore(t, path, time.Second)
	got, err := restored.Get(ctx, "ns", "k")
	if err != nil {
		t.Fatalf("Get after restore: %v", err)
	}
	if !bytes.Equal(got, value) {
		t.Fatal("restored database value mismatch")
	}
}

// ---- 可移植子进程崩溃恢复测试 ----

func blockSQLiteForever() {
	for {
		time.Sleep(time.Hour)
	}
}

func TestSQLiteCrashHelper(t *testing.T) {
	mode := os.Getenv("REMILIA_SQLITE_CRASH_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("REMILIA_SQLITE_CRASH_DIR")
	ready := os.Getenv("REMILIA_SQLITE_CRASH_READY")
	path := filepath.Join(dir, "state.db")
	ctx := context.Background()

	store, err := Open(Config{Path: path, BusyTimeout: time.Second})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "committed", []byte("v1")); err != nil {
		t.Fatalf("Put committed: %v", err)
	}
	switch mode {
	case "uncommitted_tx":
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		conn, err := raw.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn: %v", err)
		}
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatalf("BEGIN IMMEDIATE: %v", err)
		}
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO state(namespace, key, value, expires_at) VALUES(?, ?, ?, 0)",
			"ns", "uncommitted", []byte("v2")); err != nil {
			t.Fatalf("INSERT uncommitted: %v", err)
		}
		if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
			t.Fatalf("write ready: %v", err)
		}
		blockSQLiteForever()
	case "committed":
		if err := store.Put(ctx, "ns", "second", []byte("v2")); err != nil {
			t.Fatalf("Put second: %v", err)
		}
		if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
			t.Fatalf("write ready: %v", err)
		}
		blockSQLiteForever()
	default:
		t.Fatalf("unknown sqlite crash mode %q", mode)
	}
}

type sqliteBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *sqliteBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *sqliteBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func runSQLiteCrash(t *testing.T, mode string) string {
	t.Helper()
	dir := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSQLiteCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_SQLITE_CRASH_MODE="+mode,
		"REMILIA_SQLITE_CRASH_DIR="+dir,
		"REMILIA_SQLITE_CRASH_READY="+ready,
	)
	out := &sqliteBuffer{}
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
	return filepath.Join(dir, "state.db")
}

func TestSQLitePortableCrashRollsBackUncommittedAndKeepsCommitted(t *testing.T) {
	path := runSQLiteCrash(t, "uncommitted_tx")
	store := openSQLiteStore(t, path, time.Second)
	ctx := context.Background()
	assertSQLiteValue(t, store, "ns", "committed", "v1")
	if _, err := store.Get(ctx, "ns", "uncommitted"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("uncommitted row after crash = %v, want ErrNotFound", err)
	}
	if err := store.Put(ctx, "ns", "after", []byte("v3")); err != nil {
		t.Fatalf("Put after crash recovery: %v", err)
	}
	assertSQLiteValue(t, store, "ns", "after", "v3")
}

func TestSQLitePortableCrashKeepsCommittedWrites(t *testing.T) {
	path := runSQLiteCrash(t, "committed")
	store := openSQLiteStore(t, path, time.Second)
	ctx := context.Background()
	assertSQLiteValue(t, store, "ns", "committed", "v1")
	assertSQLiteValue(t, store, "ns", "second", "v2")
	if err := store.Put(ctx, "ns", "third", []byte("v3")); err != nil {
		t.Fatalf("Put third after crash: %v", err)
	}
	reopened := openSQLiteStore(t, path, time.Second)
	assertSQLiteValue(t, reopened, "ns", "third", "v3")
	_ = strings.TrimSpace("")
}
