package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// 回归测试 #887（1）：过期 Get 的清理必须只删除它观察到的那一行，
// 不能在 SELECT 与 DELETE 之间把并发 Put 的新值删掉。
func TestGetExpiredConditionalDeletePreservesConcurrentFreshPut887(t *testing.T) {
	base := time.Unix(1_700_400_000, 0).UTC()
	now := base
	store, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.now = func() time.Time { return now }
	ctx := context.Background()

	const iterations = 32
	for i := range iterations {
		key := fmt.Sprintf("k-%d", i)
		if err := store.Put(ctx, "ns", key, []byte("stale"), state.WithTTL(time.Minute)); err != nil {
			t.Fatalf("Put stale %s: %v", key, err)
		}
	}
	now = base.Add(2 * time.Minute)

	for i := range iterations {
		key := fmt.Sprintf("k-%d", i)
		var (
			hooked bool
			putErr error
		)
		store.beforeExpiryCleanup = func() {
			hooked = true
			done := make(chan error, 1)
			go func() {
				done <- store.Put(ctx, "ns", key, []byte("fresh"), state.WithTTL(time.Hour))
			}()
			putErr = <-done
		}
		if _, err := store.Get(ctx, "ns", key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get expired %s = %v, want ErrNotFound", key, err)
		}
		store.beforeExpiryCleanup = nil
		if !hooked {
			t.Fatalf("expired cleanup hook not invoked for %s", key)
		}
		if putErr != nil {
			t.Fatalf("concurrent fresh Put %s: %v", key, putErr)
		}
		got, err := store.Get(ctx, "ns", key)
		if err != nil || string(got) != "fresh" {
			t.Fatalf("fresh Put %s lost after expired Get cleanup: value=%q err=%v", key, got, err)
		}
	}
}

// 过期边界（now == expires_at）必须判定过期，重复 Get 幂等且真正清理行。
func TestGetExpiredBoundaryAndIdempotentCleanup887(t *testing.T) {
	base := time.Unix(1_700_500_000, 0).UTC()
	now := base
	store, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.now = func() time.Time { return now }
	ctx := context.Background()

	if err := store.Put(ctx, "ns", "k", []byte("v"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = base.Add(time.Minute)
	for i := range 2 {
		if _, err := store.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get expired attempt %d = %v, want ErrNotFound", i, err)
		}
	}
	var count int
	if err := store.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM state WHERE namespace = ? AND key = ?", "ns", "k").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expired row retained after conditional cleanup: %d", count)
	}
	if err := store.Put(ctx, "ns", "k", []byte("fresh")); err != nil {
		t.Fatalf("Put fresh: %v", err)
	}
	got, err := store.Get(ctx, "ns", "k")
	if err != nil || string(got) != "fresh" {
		t.Fatalf("Get fresh = %q, %v", got, err)
	}
}

// 过期零长度值（nil / []byte{}）必须能被 Get 条件删除清理，且过期后 CAS(nil,...)
// 可以重建可读的新值（修复评审发现：绑定 nil 变成 SQL NULL 导致条件删除匹配 0 行）。
func TestExpiredEmptyValuesCleanup887(t *testing.T) {
	base := time.Unix(1_700_700_000, 0).UTC()
	now := base
	store, err := Open(Config{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.now = func() time.Time { return now }
	ctx := context.Background()

	cases := []struct {
		name  string
		value []byte
	}{
		{name: "nil", value: nil},
		{name: "empty", value: []byte{}},
	}
	for _, tc := range cases {
		for _, prefix := range []string{"get", "cas"} {
			key := prefix + "-" + tc.name
			if err := store.Put(ctx, "ns", key, tc.value, state.WithTTL(time.Minute)); err != nil {
				t.Fatalf("Put %s: %v", key, err)
			}
		}
	}
	now = base.Add(2 * time.Minute)

	for _, tc := range cases {
		t.Run("Get/"+tc.name, func(t *testing.T) {
			key := "get-" + tc.name
			for i := range 2 {
				if _, err := store.Get(ctx, "ns", key); !errors.Is(err, state.ErrNotFound) {
					t.Fatalf("Get expired attempt %d = %v, want ErrNotFound", i, err)
				}
				var count int
				if err := store.db.QueryRowContext(ctx,
					"SELECT COUNT(*) FROM state WHERE namespace = ? AND key = ?", "ns", key).Scan(&count); err != nil {
					t.Fatalf("count: %v", err)
				}
				if count != 0 {
					t.Fatalf("expired empty row retained after Get attempt %d: count=%d", i, count)
				}
			}
		})
		t.Run("CAS/"+tc.name, func(t *testing.T) {
			key := "cas-" + tc.name
			ok, err := store.CAS(ctx, "ns", key, nil, []byte("fresh"))
			if err != nil || !ok {
				t.Fatalf("CAS(nil, fresh) after expiry = %v, %v; want true, nil", ok, err)
			}
			got, err := store.Get(ctx, "ns", key)
			if err != nil || string(got) != "fresh" {
				t.Fatalf("Get after CAS recreate = %q, %v; want fresh", got, err)
			}
		})
	}
}

// 异常路径：过期清理遇到写锁/busy 必须上抛错误而不是静默成功或误删；
// 锁释放后同一过期行仍可被幂等清理并恢复写入。
func TestGetExpiredCleanupErrorPropagatesAndRecovers887(t *testing.T) {
	base := time.Unix(1_700_600_000, 0).UTC()
	now := base
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(Config{Path: path, BusyTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.now = func() time.Time { return now }
	ctx := context.Background()
	if err := store.Put(ctx, "ns", "k", []byte("stale"), state.WithTTL(time.Minute)); err != nil {
		t.Fatalf("Put stale: %v", err)
	}

	blocker, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open blocker: %v", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker.Conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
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

	now = base.Add(2 * time.Minute)
	_, getErr := store.Get(ctx, "ns", "k")
	if getErr == nil || errors.Is(getErr, state.ErrNotFound) {
		t.Fatalf("Get expired under write lock = %v, want non-ErrNotFound cleanup error", getErr)
	}
	release()
	if _, err := store.Get(ctx, "ns", "k"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Get expired after unlock = %v, want ErrNotFound", err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM state WHERE namespace = ? AND key = ?", "ns", "k").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expired row retained after recovery: %d", count)
	}
	if err := store.Put(ctx, "ns", "k", []byte("fresh")); err != nil {
		t.Fatalf("Put after recovery: %v", err)
	}
	got, err := store.Get(ctx, "ns", "k")
	if err != nil || string(got) != "fresh" {
		t.Fatalf("Get after recovery = %q, %v", got, err)
	}
}

// 回归测试 #887（2）：InspectFile 必须读取 live WAL writer 的未 checkpoint 数据，
// 不能因为 immutable=1 忽略 -wal 而报告空库/缺少 schema。
func TestInspectFileLiveWALSeesSchemaAndRows887(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	store, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const rows = 201
	for i := range rows {
		key := fmt.Sprintf("k-%03d", i)
		if err := store.Put(ctx, "ns", key, []byte(fmt.Sprintf("v-%03d", i))); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("stat live wal: %v", err)
	}
	if walInfo.Size() == 0 {
		t.Fatal("live WAL unexpectedly empty before inspect")
	}
	before := hashDirFiles(t, dir)
	info, err := InspectFile(ctx, path)
	if err != nil {
		t.Fatalf("InspectFile live WAL: %v", err)
	}
	if !info.Exists || !info.IntegrityOK || !info.SchemaOK {
		t.Fatalf("InspectFile live WAL healthy flags = %+v, want exists/integrity/schema OK", info)
	}
	if info.Rows != rows || info.LiveRows != rows || info.Namespaces != 1 {
		t.Fatalf("InspectFile live WAL counts = rows:%d live:%d namespaces:%d, want %d/%d/1",
			info.Rows, info.LiveRows, info.Namespaces, rows, rows)
	}
	after := hashDirFiles(t, dir)
	if len(before) != len(after) {
		t.Fatalf("InspectFile live changed file set: before=%v after=%v", before, after)
	}
	for name, sum := range before {
		if after[name] != sum {
			t.Fatalf("InspectFile live modified %s", name)
		}
	}

	if err := store.Put(ctx, "ns", "k-extra", []byte("fresh")); err != nil {
		t.Fatalf("Put extra while writer live: %v", err)
	}
	info, err = InspectFile(ctx, path)
	if err != nil {
		t.Fatalf("InspectFile after extra Put: %v", err)
	}
	if !info.SchemaOK || info.Rows != rows+1 || info.LiveRows != rows+1 {
		t.Fatalf("InspectFile after extra Put = %+v, want schema OK rows=%d", info, rows+1)
	}
}

// 并发 InspectFile + live 写入：成功结果必须是包含 schema 的一致快照（不能 false-empty），
// 持续变化导致快照不稳定时只能返回明确 busy 错误。
func TestInspectFileConcurrentWithWritesNeverReportsFalseEmpty887(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	store, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Put(ctx, "ns", "baseline", []byte("v")); err != nil {
		t.Fatalf("Put baseline: %v", err)
	}

	const writes = 60
	written := make(chan struct{})
	inspectErr := make(chan error, 1)
	var inspectWG sync.WaitGroup
	inspectWG.Go(func() {
		for range written {
			info, err := InspectFile(ctx, path)
			if err != nil {
				if strings.Contains(err.Error(), "busy") {
					continue
				}
				select {
				case inspectErr <- fmt.Errorf("InspectFile concurrent write: %w", err):
				default:
				}
				return
			}
			if !info.Exists || !info.IntegrityOK || !info.SchemaOK || info.Rows < 1 || info.Rows > writes+1 {
				select {
				case inspectErr <- fmt.Errorf("InspectFile false/invalid snapshot: %+v", info):
				default:
				}
				return
			}
		}
	})
	for i := range writes {
		if err := store.Put(ctx, "ns", fmt.Sprintf("k-%02d", i), []byte("v")); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		written <- struct{}{}
	}
	close(written)
	inspectWG.Wait()
	select {
	case err := <-inspectErr:
		t.Fatal(err)
	default:
	}
	info, err := InspectFile(ctx, path)
	if err != nil {
		t.Fatalf("final InspectFile: %v", err)
	}
	if !info.IntegrityOK || !info.SchemaOK || info.Rows != writes+1 || info.LiveRows != writes+1 {
		t.Fatalf("final inspect = %+v, want rows=%d", info, writes+1)
	}
}

// 快照复制期间源库发生变化必须重试并最终读取新快照；持续变化则返回明确 busy 错误。
func TestInspectFileSnapshotRetriesAndReportsBusy887(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Put(ctx, "ns", "k1", []byte("v1")); err != nil {
		t.Fatalf("Put k1: %v", err)
	}

	attempts := 0
	var hookErr error
	info, err := inspectFile(ctx, path, inspectHooks{afterCopy: func(attempt int) {
		attempts++
		if attempt == 0 {
			hookErr = store.Put(ctx, "ns", "k2", []byte("v2"))
		}
	}})
	if hookErr != nil {
		t.Fatalf("hook Put: %v", hookErr)
	}
	if err != nil {
		t.Fatalf("inspectFile retry: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("snapshot attempts = %d, want 2 (one retry after concurrent change)", attempts)
	}
	if !info.SchemaOK || !info.IntegrityOK || info.Rows != 2 {
		t.Fatalf("retried inspect = %+v, want schema/integrity OK rows=2", info)
	}

	attempts = 0
	hookErr = nil
	_, err = inspectFile(ctx, path, inspectHooks{afterCopy: func(attempt int) {
		attempts++
		if putErr := store.Put(ctx, "ns", fmt.Sprintf("churn-%d", attempt), []byte("v")); putErr != nil {
			hookErr = putErr
		}
	}})
	if hookErr != nil {
		t.Fatalf("churn Put: %v", hookErr)
	}
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("continuously changing source error = %v, want explicit busy error", err)
	}
	if attempts != inspectSnapshotAttempts {
		t.Fatalf("busy snapshot attempts = %d, want %d", attempts, inspectSnapshotAttempts)
	}
}

// 崩溃后遗留的 WAL 必须可在不修改源文件的前提下被 inspect 读出已提交行，随后仍可正常恢复打开。
func TestInspectFileAfterCrashWithWALSeesCommittedRows887(t *testing.T) {
	ctx := context.Background()
	path := runSQLiteCrash(t, "committed")
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("crash left no WAL to inspect: %v", err)
	}
	info, err := InspectFile(ctx, path)
	if err != nil {
		t.Fatalf("InspectFile crashed WAL: %v", err)
	}
	if !info.Exists || !info.IntegrityOK || !info.SchemaOK || info.Rows != 2 || info.LiveRows != 2 {
		t.Fatalf("InspectFile crashed WAL = %+v, want schema/integrity OK rows=2", info)
	}
	store := openSQLiteStore(t, path, time.Second)
	assertSQLiteValue(t, store, "ns", "committed", "v1")
	assertSQLiteValue(t, store, "ns", "second", "v2")
}

// 已取消的上下文必须返回 context.Canceled 且不修改源库/不产生旁路文件。
func TestInspectFileCanceledContext887(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	store, err := Open(Config{Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Put(ctx, "ns", "k", []byte("v")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := hashDirFiles(t, dir)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := InspectFile(canceled, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("InspectFile canceled = %v, want context.Canceled", err)
	}
	after := hashDirFiles(t, dir)
	if len(before) != len(after) {
		t.Fatalf("canceled inspect changed file set: before=%v after=%v", before, after)
	}
	for name, sum := range before {
		if after[name] != sum {
			t.Fatalf("canceled inspect modified %s", name)
		}
	}
}
