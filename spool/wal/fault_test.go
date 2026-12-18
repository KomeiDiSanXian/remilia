package wal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// enospcErr 模拟磁盘写满；测试只校验错误链与状态不变量，不依赖真实文件系统配额。
var enospcErr = errors.New("inject ENOSPC: no space left on device")

func replayReceipts(t *testing.T, w *WAL) []string {
	t.Helper()
	ch, err := w.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []string
	for d := range ch {
		got = append(got, string(d.Receipt))
	}
	return got
}

func setWALHook(t *testing.T, w *WAL, hook func(op string, off int64) error) {
	t.Helper()
	w.mu.Lock()
	w.hook = hook
	w.mu.Unlock()
}

func blockWALForever() {
	for {
		time.Sleep(time.Hour)
	}
}

// TestWALFaultAppendWriteFailureIsStickyAndRecoverable 覆盖 ENOSPC/写失败：
// Append 失败后 WAL 进入不可用状态，之前的记录不丢，重开后仍能继续追加。
func TestWALFaultAppendWriteFailureIsStickyAndRecoverable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("r1")); err != nil {
		t.Fatalf("Append r1: %v", err)
	}
	setWALHook(t, w, func(op string, _ int64) error {
		if op == "append.write" {
			return enospcErr
		}
		return nil
	})
	if _, err := w.Append(ctx, delivery("r2")); !errors.Is(err, enospcErr) {
		t.Fatalf("Append r2 error = %v, want ENOSPC", err)
	}
	if _, err := w.Append(ctx, delivery("r3")); !errors.Is(err, enospcErr) {
		t.Fatalf("Append after failure = %v, want sticky ENOSPC", err)
	}
	if err := w.Sync(); !errors.Is(err, enospcErr) {
		t.Fatalf("Sync after failure = %v, want sticky ENOSPC", err)
	}
	if got := w.Stats(); got.Pending != 1 || got.Appended != 1 || got.Deduped != 0 {
		t.Fatalf("stats after failed append = %+v, want pending=1 appended=1", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := replayReceipts(t, reopened); len(got) != 1 || got[0] != "r1" {
		t.Fatalf("replay after failed write = %v, want [r1]", got)
	}
	stored, err := reopened.Append(ctx, delivery("r4"))
	if err != nil || stored.Seq != 2 {
		t.Fatalf("Append after reopen = %+v, %v; want seq 2", stored, err)
	}
	if err := reopened.Commit(ctx, "r4"); err != nil {
		t.Fatalf("Commit r4: %v", err)
	}
	if got := replayReceipts(t, reopened); len(got) != 1 || got[0] != "r1" {
		t.Fatalf("replay after commit = %v, want [r1]", got)
	}
}

// TestWALFaultAppendSyncFailureDoesNotCorruptLog 覆盖 fsync/落盘失败：
// 失败调用不能留下撕裂帧；已写完整帧重启后按未提交记录重放，符合 at-least-once。
func TestWALFaultAppendSyncFailureDoesNotCorruptLog(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("r1")); err != nil {
		t.Fatalf("Append r1: %v", err)
	}
	setWALHook(t, w, func(op string, _ int64) error {
		if op == "append.sync" {
			return enospcErr
		}
		return nil
	})
	if _, err := w.Append(ctx, delivery("r2")); !errors.Is(err, enospcErr) {
		t.Fatalf("Append r2 error = %v, want sync ENOSPC", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after sync failure: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got := replayReceipts(t, reopened)
	if len(got) != 2 || got[0] != "r1" || got[1] != "r2" {
		t.Fatalf("replay after sync failure = %v, want complete [r1 r2]", got)
	}
	// 同一 receipt 重试必须命中已有记录，不能追加第二个 Seq。
	stored, err := reopened.Append(ctx, delivery("r2"))
	if err != nil || stored.Seq != 2 {
		t.Fatalf("dedup retry = %+v, %v; want seq 2", stored, err)
	}
	if err := reopened.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit r1: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened: %v", err)
	}

	again, err := Open(dir)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if got := replayReceipts(t, again); len(got) != 1 || got[0] != "r2" {
		t.Fatalf("replay = %v, want [r2]", got)
	}
}

// TestWALFaultCommitFailuresDoNotAdvanceWatermark 覆盖提交各阶段的写/sync/
// rename 失败：错误必须返回且水位不前进，重开后记录仍需重放；重试提交成功。
func TestWALFaultCommitFailuresDoNotAdvanceWatermark(t *testing.T) {
	for _, op := range []string{"commit.open", "commit.write", "commit.sync", "commit.rename"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			w, err := Open(dir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			for _, r := range []string{"r1", "r2"} {
				if _, err := w.Append(ctx, delivery(r)); err != nil {
					t.Fatalf("Append %s: %v", r, err)
				}
			}
			setWALHook(t, w, func(got string, _ int64) error {
				if got == op {
					return enospcErr
				}
				return nil
			})
			if err := w.Commit(ctx, "r1"); !errors.Is(err, enospcErr) {
				t.Fatalf("Commit r1 error = %v, want ENOSPC from %s", err, op)
			}
			if got := w.Stats(); got.Committed != 0 || got.Pending != 2 {
				t.Fatalf("stats after failed commit = %+v, want committed=0 pending=2", got)
			}
			if got := replayReceipts(t, w); len(got) != 2 {
				t.Fatalf("in-memory replay after failed commit = %v, want 2 items", got)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened, err := Open(dir)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if got := replayReceipts(t, reopened); len(got) != 2 || got[0] != "r1" || got[1] != "r2" {
				t.Fatalf("replay after failed commit = %v, want [r1 r2]", got)
			}
			if err := reopened.Commit(ctx, "r1"); err != nil {
				t.Fatalf("Commit retry: %v", err)
			}
			if got := replayReceipts(t, reopened); len(got) != 1 || got[0] != "r2" {
				t.Fatalf("replay immediately after successful commit = %v, want [r2]", got)
			}
		})
	}
}

// TestWALFaultCommitFilesystemErrorRecovers 覆盖真实文件系统冲突（commit.json
// 路径被目录占用）导致的提交失败与移除冲突后的恢复。
func TestWALFaultCommitFilesystemErrorRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(ctx, delivery("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	commitDir := filepath.Join(dir, "commit.json")
	if err := os.MkdirAll(commitDir, 0o700); err != nil {
		t.Fatalf("MkdirAll commit blocker: %v", err)
	}
	if err := w.Commit(ctx, "r1"); err == nil {
		t.Fatal("Commit with commit.json occupied by directory succeeded")
	}
	if got := w.Stats(); got.Committed != 0 || got.Pending != 1 {
		t.Fatalf("stats after fs commit failure = %+v", got)
	}
	if got := replayReceipts(t, w); len(got) != 1 || got[0] != "r1" {
		t.Fatalf("replay after failed commit = %v, want [r1]", got)
	}
	if err := os.Remove(commitDir); err != nil {
		t.Fatalf("Remove commit blocker: %v", err)
	}
	if err := w.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit retry: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := replayReceipts(t, reopened); len(got) != 0 {
		t.Fatalf("replay after recovered commit = %v, want empty", got)
	}
}

// TestWALFaultCompactionFailureKeepsDurabilityAndLogReadable 覆盖压缩换入失败：
// 提交水位已持久化，压缩错误不能回滚提交，也不能让重开失败或丢未提交记录。
func TestWALFaultCompactionFailureKeepsDurabilityAndLogReadable(t *testing.T) {
	for _, op := range []string{"compact.tmp", "compact.rename_old", "compact.rename_new"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			w, err := Open(dir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := w.Append(ctx, largeDelivery("r1", 4<<10)); err != nil {
				t.Fatalf("Append r1: %v", err)
			}
			if _, err := w.Append(ctx, delivery("r2")); err != nil {
				t.Fatalf("Append r2: %v", err)
			}
			w.mu.Lock()
			w.compactBytes = 1
			w.mu.Unlock()
			setWALHook(t, w, func(got string, _ int64) error {
				if got == op {
					return enospcErr
				}
				return nil
			})
			// r1 已提交且占主要字节，压缩会在 Commit(r1) 内触发；压缩失败
			// 只上报，不能把已经持久化的提交变失败。
			if err := w.Commit(ctx, "r1"); err != nil {
				t.Fatalf("Commit r1 with compaction failure = %v, want nil", err)
			}
			if got := w.Stats(); got.Committed != 1 {
				t.Fatalf("stats after failed compaction = %+v, want committed=1", got)
			}
			if got := replayReceipts(t, w); len(got) != 1 || got[0] != "r2" {
				t.Fatalf("replay = %v, want [r2]", got)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened, err := Open(dir)
			if err != nil {
				t.Fatalf("reopen after failed compaction: %v", err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if got := replayReceipts(t, reopened); len(got) != 1 || got[0] != "r2" {
				t.Fatalf("replay after reopen = %v, want [r2]", got)
			}
			if got := reopened.Stats(); got.Committed < 1 {
				t.Fatalf("committed counter after reopen = %+v, want >=1", got)
			}
			stored, err := reopened.Append(ctx, delivery("r3"))
			if err != nil || stored.Seq != 3 {
				t.Fatalf("Append after recovery = %+v, %v; want seq 3", stored, err)
			}
		})
	}
}

// TestWALFaultHistoryArchiveFailureAbortsCompaction 覆盖归档失败：
// 压缩必须中止并保留 wal.log 记录，提交水位不回退，恢复后历史仍完整。
func TestWALFaultHistoryArchiveFailureAbortsCompaction(t *testing.T) {
	for _, op := range []string{"compact.archive", "history.open", "history.write", "history.sync"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			w := openTestWAL(t, dir, now)
			at := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
			if _, err := w.Append(ctx, fixedDelivery("r1", at)); err != nil {
				t.Fatalf("Append r1: %v", err)
			}
			w.mu.Lock()
			w.compactBytes = 1
			w.mu.Unlock()
			setWALHook(t, w, func(got string, _ int64) error {
				if got == op {
					return enospcErr
				}
				return nil
			})
			if err := w.Commit(ctx, "r1"); err != nil {
				t.Fatalf("Commit r1 with archive failure = %v, want nil", err)
			}
			w.mu.Lock()
			entries := len(w.entries)
			w.mu.Unlock()
			if entries != 1 {
				t.Fatalf("compaction was not aborted on %s: entries=%d, want 1", op, entries)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened, err := OpenConfig(Config{Dir: dir, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = reopened.Close() }()
			if got := replayReceipts(t, reopened); len(got) != 0 {
				t.Fatalf("replay after archive failure = %v, want empty", got)
			}
			items, err := reopened.History(ctx, at.Add(-time.Hour), at.Add(time.Hour))
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			if len(items) != 1 || items[0].Receipt != "r1" {
				t.Fatalf("History after abort = %+v, want r1", items)
			}

			// 归档恢复后压缩可以回收日志，且历史仍恰好一条。
			reopened.mu.Lock()
			reopened.compactBytes = 1
			reopened.mu.Unlock()
			if _, err := reopened.Append(ctx, fixedDelivery("r2", at.Add(time.Minute))); err != nil {
				t.Fatalf("Append r2: %v", err)
			}
			if err := reopened.Commit(ctx, "r2"); err != nil {
				t.Fatalf("Commit r2: %v", err)
			}
			items, err = reopened.History(ctx, at.Add(-time.Hour), at.Add(time.Hour))
			if err != nil {
				t.Fatalf("History after recovery: %v", err)
			}
			if len(items) != 2 || items[0].Receipt != "r1" || items[1].Receipt != "r2" {
				t.Fatalf("History after recovery = %+v, want [r1 r2]", items)
			}
		})
	}
}

// TestWALRepairsTornHistoryTailBeforeAppend 是回归测试：崩溃留下的归档残行
// 不能在下次追加时与完整行拼接，否则后续历史读取会永久报损坏。
func TestWALRepairsTornHistoryTailBeforeAppend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	day := "2026-12-09"
	historyDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll history: %v", err)
	}
	at := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	archive := filepath.Join(historyDir, day+".jsonl")
	torn := `{"receipt":"torn","raw":{"payload":"dG9ybg=="},"seq":99` // 缺少闭合与换行
	if err := os.WriteFile(archive, []byte(torn), 0o600); err != nil {
		t.Fatalf("WriteFile torn archive: %v", err)
	}

	w, err := OpenConfig(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	defer func() { _ = w.Close() }()
	w.mu.Lock()
	w.compactBytes = 1
	w.mu.Unlock()
	if _, err := w.Append(ctx, fixedDelivery("r1", at)); err != nil {
		t.Fatalf("Append r1: %v", err)
	}
	if err := w.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit r1: %v", err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("ReadFile archive: %v", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Contains(raw, []byte(`"torn"`)) {
		t.Fatalf("archive tail was not repaired/truncated: %q", raw)
	}
	if _, err := w.Append(ctx, fixedDelivery("r2", at.Add(time.Minute))); err != nil {
		t.Fatalf("Append r2: %v", err)
	}
	if err := w.Commit(ctx, "r2"); err != nil {
		t.Fatalf("Commit r2: %v", err)
	}
	items, err := w.History(ctx, at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil {
		t.Fatalf("History after repaired archive append: %v", err)
	}
	if len(items) != 2 || items[0].Receipt != "r1" || items[1].Receipt != "r2" {
		t.Fatalf("History = %+v, want exactly r1+r2", items)
	}
}

// ---- 可移植子进程崩溃测试（Windows 使用 TerminateProcess，Linux 使用 SIGKILL）----

func signalCrashReady(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
		t.Fatalf("write ready marker: %v", err)
	}
}

// TestWALCrashHelper 只在父测试以环境变量启动时运行；它执行到故障/崩溃
// 注入点后阻塞，等待父进程强制终止。
func TestWALCrashHelper(t *testing.T) {
	mode := os.Getenv("REMILIA_WAL_CRASH_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("REMILIA_WAL_CRASH_DIR")
	ready := os.Getenv("REMILIA_WAL_CRASH_READY")
	ctx := context.Background()

	switch mode {
	case "append_sync":
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(ctx, delivery("r1")); err != nil {
			t.Fatalf("Append r1: %v", err)
		}
		setWALHook(t, w, func(op string, _ int64) error {
			if op == "append.sync" {
				signalCrashReady(t, ready)
				blockWALForever()
			}
			return nil
		})
		if _, err := w.Append(ctx, delivery("r2")); err == nil {
			t.Fatal("blocked Append unexpectedly returned")
		}
	case "compact_rename_old":
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, r := range []string{"r1", "r2"} {
			if _, err := w.Append(ctx, delivery(r)); err != nil {
				t.Fatalf("Append %s: %v", r, err)
			}
		}
		w.mu.Lock()
		w.compactBytes = w.logBytes
		w.mu.Unlock()
		if err := w.Commit(ctx, "r1"); err != nil {
			t.Fatalf("Commit r1: %v", err)
		}
		setWALHook(t, w, func(op string, _ int64) error {
			if op == "compact.rename_old" {
				signalCrashReady(t, ready)
				blockWALForever()
			}
			return nil
		})
		if err := w.Commit(ctx, "r2"); err == nil {
			t.Fatal("blocked Commit unexpectedly returned")
		}
	case "compact_rename_new":
		w, err := Open(dir)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(ctx, largeDelivery("r1", 4<<10)); err != nil {
			t.Fatalf("Append r1: %v", err)
		}
		if _, err := w.Append(ctx, delivery("r2")); err != nil {
			t.Fatalf("Append r2: %v", err)
		}
		w.mu.Lock()
		w.compactBytes = 1
		w.mu.Unlock()
		setWALHook(t, w, func(op string, _ int64) error {
			if op == "compact.rename_new" {
				signalCrashReady(t, ready)
				blockWALForever()
			}
			return nil
		})
		if err := w.Commit(ctx, "r1"); err == nil {
			t.Fatal("blocked Commit unexpectedly returned")
		}
	case "history_archive":
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		w, err := OpenConfig(Config{Dir: dir, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("OpenConfig: %v", err)
		}
		if _, err := w.Append(ctx, largeDelivery("r1", 4<<10)); err != nil {
			t.Fatalf("Append r1: %v", err)
		}
		if _, err := w.Append(ctx, delivery("r2")); err != nil {
			t.Fatalf("Append r2: %v", err)
		}
		w.mu.Lock()
		w.compactBytes = 1
		w.mu.Unlock()
		setWALHook(t, w, func(op string, _ int64) error {
			if op == "history.sync" {
				signalCrashReady(t, ready)
				blockWALForever()
			}
			return nil
		})
		if err := w.Commit(ctx, "r1"); err == nil {
			t.Fatal("blocked Commit unexpectedly returned")
		}
	default:
		t.Fatalf("unknown crash mode %q", mode)
	}
}

type crashProcess struct {
	cmd    *exec.Cmd
	output *lockedBuffer
	waitCh chan struct{}
	err    error
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startWALCrashHelper(t *testing.T, mode, dir, ready string) *crashProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWALCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_WAL_CRASH_MODE="+mode,
		"REMILIA_WAL_CRASH_DIR="+dir,
		"REMILIA_WAL_CRASH_READY="+ready,
	)
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	p := &crashProcess{cmd: cmd, output: out, waitCh: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.waitCh)
	}()
	t.Cleanup(func() { p.kill(t) })
	return p
}

func (p *crashProcess) kill(t *testing.T) {
	t.Helper()
	select {
	case <-p.waitCh:
		return
	default:
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.waitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("helper process did not exit after Kill; output:\n%s", p.output.String())
	}
}

func (p *crashProcess) waitReady(t *testing.T, ready string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			return
		}
		select {
		case <-p.waitCh:
			t.Fatalf("helper exited before reaching crash point (err=%v):\n%s", p.err, p.output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not reach crash point; output:\n%s", p.output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runWALCrash(t *testing.T, mode, dir string) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	p := startWALCrashHelper(t, mode, dir, ready)
	p.waitReady(t, ready)
	p.kill(t)
}

func TestWALPortableCrashDuringAppendFlushRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runWALCrash(t, "append_sync", dir)

	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	got := replayReceipts(t, w)
	if len(got) != 2 || got[0] != "r1" || got[1] != "r2" {
		t.Fatalf("replay after crash = %v, want [r1 r2]", got)
	}
	if err := w.Commit(ctx, "r1"); err != nil {
		t.Fatalf("Commit r1: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := replayReceipts(t, reopened); len(got) != 1 || got[0] != "r2" {
		t.Fatalf("replay after recovery commit = %v, want [r2]", got)
	}
	stored, err := reopened.Append(ctx, delivery("r3"))
	if err != nil || stored.Seq != 3 {
		t.Fatalf("Append r3 after recovery = %+v, %v; want seq 3", stored, err)
	}
}

func TestWALPortableCrashDuringCompactionRenameOldRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runWALCrash(t, "compact_rename_old", dir)

	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if got := replayReceipts(t, w); len(got) != 0 {
		t.Fatalf("replay after crash = %v, want empty (both committed)", got)
	}
	if got := w.Stats(); got.Committed < 2 {
		t.Fatalf("committed after crash = %+v, want >=2", got)
	}
	stored, err := w.Append(ctx, delivery("r3"))
	if err != nil || stored.Seq != 3 {
		t.Fatalf("Append after crash = %+v, %v; want seq 3", stored, err)
	}
	if err := w.Commit(ctx, "r3"); err != nil {
		t.Fatalf("Commit r3: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if got := replayReceipts(t, again); len(got) != 0 {
		t.Fatalf("replay after reopen = %v, want empty", got)
	}
}

func TestWALPortableCrashBetweenCompactionRenamesRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runWALCrash(t, "compact_rename_new", dir)

	// 崩溃在 wal.log -> bak 之后、tmp -> wal.log 之前：Open 必须从 bak 恢复
	// 原日志，保留已提交水位（r1）并重放未提交的 r2。
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if got := replayReceipts(t, w); len(got) != 1 || got[0] != "r2" {
		t.Fatalf("replay after crash = %v, want [r2]", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal.log.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale wal.log.tmp not cleaned: %v", err)
	}
	stored, err := w.Append(ctx, delivery("r3"))
	if err != nil || stored.Seq != 3 {
		t.Fatalf("Append after recovery = %+v, %v; want seq 3", stored, err)
	}
	if err := w.Commit(ctx, "r2"); err != nil {
		t.Fatalf("Commit r2: %v", err)
	}
	if err := w.Commit(ctx, "r3"); err != nil {
		t.Fatalf("Commit r3: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if got := replayReceipts(t, again); len(got) != 0 {
		t.Fatalf("replay after recovery = %v, want empty", got)
	}
}

func TestWALPortableCrashDuringHistoryArchiveRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runWALCrash(t, "history_archive", dir)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w, err := OpenConfig(Config{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if got := replayReceipts(t, w); len(got) != 1 || got[0] != "r2" {
		t.Fatalf("replay after crash = %v, want [r2]", got)
	}
	// 归档已写入但压缩未换入；日志与归档重复由 History 去重。
	items, err := w.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History after crash: %v", err)
	}
	if len(items) != 2 || items[0].Receipt != "r1" || items[1].Receipt != "r2" {
		t.Fatalf("History after crash = %+v, want r1+r2 once", items)
	}
	archive, err := os.ReadFile(filepath.Join(dir, "history", "2026-12-10.jsonl"))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if !strings.HasSuffix(string(archive), "\n") {
		t.Fatalf("archive lacks newline: %q", archive)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(archive)), "\n") {
		var d transport.Delivery
		if err := jsonx.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("archive line corrupt %q: %v", line, err)
		}
	}
	// 恢复后继续提交触发压缩，日志与归档可读且不重复。
	w.mu.Lock()
	w.compactBytes = 1
	w.mu.Unlock()
	if err := w.Commit(ctx, "r2"); err != nil {
		t.Fatalf("Commit r2: %v", err)
	}
	if _, err := w.Append(ctx, delivery("r3")); err != nil {
		t.Fatalf("Append r3: %v", err)
	}
	if err := w.Commit(ctx, "r3"); err != nil {
		t.Fatalf("Commit r3: %v", err)
	}
	items, err = w.History(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("History after recovery compaction: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("History after recovery = %d items, want 3: %+v", len(items), items)
	}
}
