package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestMediaStoreWriteFailureLeavesNoPartialEntryAndRecovers 覆盖分片目录不可写
// 导致的写入失败：不得产生半成品索引/内存条目，修复后可写入且重启可读。
func TestMediaStoreWriteFailureLeavesNoPartialEntryAndRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	data := []byte("media-object-that-fails-once")
	hash := HashBytes(data)
	shardDir := filepath.Join(dir, hash[:2], hash[2:4])
	if err := os.MkdirAll(filepath.Dir(shardDir), 0o700); err != nil {
		t.Fatalf("MkdirAll shard parent: %v", err)
	}
	// 用普通文件占据分片目录路径，使 MkdirAll/CreateTemp 失败（跨平台）。
	if err := os.WriteFile(shardDir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile shard blocker: %v", err)
	}
	if _, err := store.Put(ctx, data, Meta{MIME: "text/plain"}); err == nil {
		t.Fatal("Put with blocked shard directory succeeded")
	}
	ref := Ref{Hash: hash, Size: int64(len(data))}
	if _, err := store.Get(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after failed Put = %v, want ErrNotFound", err)
	}
	if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("stats after failed Put = %+v, want empty", stats)
	}
	if err := os.Remove(shardDir); err != nil {
		t.Fatalf("Remove shard blocker: %v", err)
	}
	got, err := store.Put(ctx, data, Meta{MIME: "text/plain"})
	if err != nil {
		t.Fatalf("Put after removing blocker: %v", err)
	}
	if got.Hash != hash {
		t.Fatalf("Put hash = %q, want %q", got.Hash, hash)
	}
	read, err := store.Get(ctx, ref)
	if err != nil || !bytes.Equal(read, data) {
		t.Fatalf("Get after recovery = %q, %v; want original bytes", read, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	read, err = reopened.Get(ctx, ref)
	if err != nil || !bytes.Equal(read, data) {
		t.Fatalf("Get after reopen = %q, %v; want original bytes", read, err)
	}
	if stats := reopened.Stats(); stats.Entries != 1 {
		t.Fatalf("stats after reopen = %+v, want 1 entry", stats)
	}
}

// TestMediaStoreGCAfterFailedPutRemovesStaleTemps 覆盖写入/索引失败后残留的
// 临时文件可由 GC 清理，且不会误删已提交对象。
func TestMediaStoreGCAfterFailedPutRemovesStaleTemps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	keep := []byte("keep-object")
	ref, err := store.Put(ctx, keep, Meta{})
	if err != nil {
		t.Fatalf("Put keep: %v", err)
	}
	// 模拟崩溃遗留的索引/对象临时文件。
	for _, name := range []string{".tmp-stale", ".index-stale"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stale"), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}
	res, err := store.GC(ctx, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if res.Orphans < 2 {
		t.Fatalf("GC orphans = %d, want >=2 (stale temp files)", res.Orphans)
	}
	for _, name := range []string{".tmp-stale", ".index-stale"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale temp %s not removed: %v", name, err)
		}
	}
	got, err := store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, keep) {
		t.Fatalf("GC removed committed object: %q, %v", got, err)
	}
}

// ---- 可移植子进程崩溃恢复测试 ----

func blockMediaForever() {
	for {
		time.Sleep(time.Hour)
	}
}

func TestMediaCrashHelper(t *testing.T) {
	mode := os.Getenv("REMILIA_MEDIA_CRASH_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	if mode != "after_put" {
		t.Fatalf("unknown media crash mode %q", mode)
	}
	dir := os.Getenv("REMILIA_MEDIA_CRASH_DIR")
	ready := os.Getenv("REMILIA_MEDIA_CRASH_READY")
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(context.Background(), []byte("durable-media"), Meta{MIME: "text/plain"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	blockMediaForever()
}

type mediaBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *mediaBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *mediaBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func TestMediaPortableCrashAfterPutRecoversAndServes(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMediaCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_MEDIA_CRASH_MODE=after_put",
		"REMILIA_MEDIA_CRASH_DIR="+dir,
		"REMILIA_MEDIA_CRASH_READY="+ready,
	)
	out := &mediaBuffer{}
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
	_ = cmd.Process.Kill()
	select {
	case <-waitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("helper did not die:\n%s", out.String())
	}

	ctx := context.Background()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	data := []byte("durable-media")
	ref := Ref{Hash: HashBytes(data), Size: int64(len(data))}
	read, err := store.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get after crash: %v", err)
	}
	if !bytes.Equal(read, data) {
		t.Fatalf("Get after crash = %q, want %q", read, data)
	}
	if stats := store.Stats(); stats.Entries != 1 {
		t.Fatalf("stats after crash = %+v, want 1 entry", stats)
	}
	if _, err := store.Put(ctx, []byte("second"), Meta{}); err != nil {
		t.Fatalf("Put after crash recovery: %v", err)
	}
}
