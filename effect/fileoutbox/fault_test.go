package fileoutbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
)

var outboxENOSPC = errors.New("inject ENOSPC: no space left on device")

var outboxCrashBaseTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// faultFile 包装真实日志文件，按测试需要注入短写、sync 失败或崩溃阻塞。
type faultFile struct {
	logFile
	mu            sync.Mutex
	writeOverride func([]byte) (int, error)
	syncOverride  func() error
}

func (f *faultFile) setWrite(fn func([]byte) (int, error)) {
	f.mu.Lock()
	f.writeOverride = fn
	f.mu.Unlock()
}

func (f *faultFile) setSync(fn func() error) {
	f.mu.Lock()
	f.syncOverride = fn
	f.mu.Unlock()
}

func (f *faultFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	fn := f.writeOverride
	f.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	return f.logFile.Write(p)
}

func (f *faultFile) Sync() error {
	f.mu.Lock()
	fn := f.syncOverride
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return f.logFile.Sync()
}

func blockOutboxForever() {
	for {
		time.Sleep(time.Hour)
	}
}

func wrapOutboxFile(t *testing.T, o *Outbox) *faultFile {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file == nil {
		t.Fatal("outbox log file is nil")
	}
	w := &faultFile{logFile: o.file}
	o.file = w
	return w
}

func tempCompactFiles(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "outbox.log.compact-*"))
	if err != nil {
		t.Fatalf("Glob compact temps: %v", err)
	}
	return paths
}

// TestOutboxFaultEffectAppendShortWriteRollsBackAndRecovers 覆盖 ENOSPC/短写：
// Enqueue 失败必须回滚临时撕裂帧，后续 Enqueue 与重开恢复不受影响。
func TestOutboxFaultEffectAppendShortWriteRollsBackAndRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sent := make(chan effect.Effect, 4)
	o, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })
	w := wrapOutboxFile(t, o)
	w.setWrite(func(p []byte) (int, error) {
		n, _ := w.logFile.Write(p[:len(p)/2])
		return n, outboxENOSPC
	})
	if err := o.Enqueue(ctx, eff("torn", "s")); !errors.Is(err, outboxENOSPC) {
		t.Fatalf("Enqueue torn error = %v, want ENOSPC", err)
	}
	info, err := w.Stat()
	if err != nil {
		t.Fatalf("Stat log: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("log size after failed Enqueue = %d, want 0 (rolled back)", info.Size())
	}
	w.setWrite(nil)
	if err := o.Enqueue(ctx, eff("ok", "s")); err != nil {
		t.Fatalf("Enqueue after rollback: %v", err)
	}
	select {
	case e := <-sent:
		if e.DedupKey != "ok" {
			t.Fatalf("sent = %q, want ok", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("effect after rollback was not sent")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	frames := readLogFrames(t, dir)
	if len(frames) != 2 || frames[0].effect.DedupKey != "ok" || frames[1].typ != frameCommit {
		t.Fatalf("log frames after recovery = %+v, want ok effect+commit", frames)
	}
	reopened, err := Open(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close(ctx) }()
	if got := reopened.Pending(); got != 0 {
		t.Fatalf("pending after reopen = %d, want 0", got)
	}
}

// TestOutboxFaultSyncFailureRollsBackOrPoisons 覆盖写后 fsync 失败与回滚失败：
// 一次性失败可回滚并继续使用；回滚也失败时 poison，拒绝后续入队且重开可恢复。
func TestOutboxFaultSyncFailureRollsBackOrPoisons(t *testing.T) {
	t.Run("one-shot sync failure rolls back", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		o, err := OpenAndStart(ctx, Config{
			Dir:  dir,
			Send: func(context.Context, effect.Effect) error { return nil },
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		t.Cleanup(func() { _ = o.Close(context.Background()) })
		w := wrapOutboxFile(t, o)
		var syncCalls atomic.Int32
		w.setSync(func() error {
			if syncCalls.Add(1) == 1 {
				return outboxENOSPC
			}
			return w.logFile.Sync()
		})
		if err := o.Enqueue(ctx, eff("syncfail", "s")); !errors.Is(err, outboxENOSPC) {
			t.Fatalf("Enqueue sync failure = %v, want ENOSPC", err)
		}
		info, err := w.Stat()
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if info.Size() != 0 {
			t.Fatalf("log size after sync failure = %d, want 0", info.Size())
		}
		if o.failed != nil {
			t.Fatalf("outbox poisoned despite successful rollback: %v", o.failed)
		}
		if err := o.Enqueue(ctx, eff("after", "s")); err != nil {
			t.Fatalf("Enqueue after one-shot sync failure: %v", err)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if frames := readLogFrames(t, dir); len(frames) != 2 || frames[0].effect.DedupKey != "after" {
			t.Fatalf("frames = %+v, want only after effect+commit", frames)
		}
	})

	t.Run("failed rollback poisons until reopen", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		o, err := OpenAndStart(ctx, Config{
			Dir:  dir,
			Send: func(context.Context, effect.Effect) error { return nil },
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		t.Cleanup(func() { _ = o.Close(context.Background()) })
		w := wrapOutboxFile(t, o)
		w.setSync(func() error { return outboxENOSPC })
		if err := o.Enqueue(ctx, eff("poison", "s")); err == nil {
			t.Fatal("Enqueue with permanent sync failure succeeded")
		}
		if err := o.Enqueue(ctx, eff("next", "s")); !errors.Is(err, ErrPoisoned) {
			t.Fatalf("Enqueue on poisoned outbox = %v, want ErrPoisoned", err)
		}
		closeErr := o.Close(ctx)
		if closeErr == nil {
			t.Fatal("Close on poisoned outbox returned nil")
		}
		reopened, err := Open(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }})
		if err != nil {
			t.Fatalf("reopen after poison: %v", err)
		}
		if got := reopened.Pending(); got != 0 {
			t.Fatalf("reopened pending = %d, want 0 (failed frame rolled back)", got)
		}
		if err := reopened.Close(ctx); err != nil {
			t.Fatalf("Close reopened: %v", err)
		}
	})
}

// TestOutboxFaultCommitWriteFailurePoisonsAndReplays 覆盖 commit 帧短写：
// 不能标记 done；进入 poison；重开后未提交效果必须重放。
func TestOutboxFaultCommitWriteFailurePoisonsAndReplays(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sent := make(chan effect.Effect, 4)
	releaseSend := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSend) }) }
	t.Cleanup(release)
	errs := make(chan error, 4)
	o, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			<-releaseSend
			return nil
		},
		OnError: func(_ effect.Effect, err error) {
			select {
			case errs <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart: %v", err)
	}
	t.Cleanup(func() { _ = o.Close(context.Background()) })
	if err := o.Enqueue(ctx, eff("replay", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case e := <-sent:
		if e.DedupKey != "replay" {
			t.Fatalf("sent = %q, want replay", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initial send did not run")
	}
	// 在 send 返回前替换日志文件；只短写接下来的 commit 帧。
	w := wrapOutboxFile(t, o)
	w.setWrite(func(p []byte) (int, error) {
		n, _ := w.logFile.Write(p[:3])
		return n, outboxENOSPC
	})
	release()
	select {
	case err := <-errs:
		if !errors.Is(err, outboxENOSPC) {
			t.Fatalf("OnError = %v, want commit ENOSPC", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("commit failure was not reported")
	}
	// 等待 poison 生效后再断言。
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := o.Enqueue(ctx, eff("blocked", "s")); errors.Is(err, ErrPoisoned) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("outbox did not become poisoned after commit write failure")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close after poison = %v, want nil (existing contract closes log)", err)
	}

	replayed := make(chan effect.Effect, 1)
	o2, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			replayed <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	select {
	case e := <-replayed:
		if e.DedupKey != "replay" {
			t.Fatalf("replayed = %q, want replay", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("uncommitted effect was not replayed after reopen")
	}
	if err := o2.Close(ctx); err != nil {
		t.Fatalf("Close o2: %v", err)
	}
	if frames := readLogFrames(t, dir); len(frames) != 2 || frames[1].typ != frameCommit {
		t.Fatalf("recovered frames = %+v, want effect+commit", frames)
	}
	o3, err := Open(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }})
	if err != nil {
		t.Fatalf("reopen 3: %v", err)
	}
	defer func() { _ = o3.Close(ctx) }()
	if got := o3.Pending(); got != 0 {
		t.Fatalf("pending after committed recovery = %d, want 0", got)
	}
}

// TestOutboxFaultCompactionFailuresPreserveLogAndRetry 覆盖日志压缩各阶段失败：
// 旧日志保持完整可读、临时文件被清理，移除故障后重试压缩成功。
func TestOutboxFaultCompactionFailuresPreserveLogAndRetry(t *testing.T) {
	for _, op := range []string{"compact.write", "compact.sync", "compact.replace"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
			var clockMu sync.Mutex
			clock := base
			now := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clock
			}
			var hookMu sync.Mutex
			var failOp string
			hook := func(got string) error {
				hookMu.Lock()
				defer hookMu.Unlock()
				if failOp != "" && got == failOp {
					return outboxENOSPC
				}
				return nil
			}
			o, err := openWithHooks(ctx, Config{
				Dir:             dir,
				Workers:         1,
				DoneRetention:   time.Hour,
				CompactMinBytes: 1,
				CompactInterval: time.Millisecond,
				Send:            func(context.Context, effect.Effect) error { return nil },
			}, openHooks{now: now, hook: hook})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = o.Close(context.Background()) })
			if err := o.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := o.Enqueue(ctx, eff("old", "s")); err != nil {
				t.Fatalf("Enqueue old: %v", err)
			}
			if err := o.WaitIdle(ctx); err != nil {
				t.Fatalf("WaitIdle old: %v", err)
			}
			clockMu.Lock()
			clock = base.Add(2 * time.Hour)
			clockMu.Unlock()

			hookMu.Lock()
			failOp = op
			hookMu.Unlock()
			if err := o.compactIfNeeded(); !errors.Is(err, outboxENOSPC) {
				t.Fatalf("compactIfNeeded error = %v, want ENOSPC via %s", err, op)
			}
			if files := tempCompactFiles(t, dir); len(files) != 0 {
				t.Fatalf("failed compaction leaked temp files: %v", files)
			}
			frames := readLogFrames(t, dir)
			if len(frames) != 2 || frames[0].effect.DedupKey != "old" || frames[1].typ != frameCommit {
				t.Fatalf("old log corrupted after %s: %+v", op, frames)
			}

			hookMu.Lock()
			failOp = ""
			hookMu.Unlock()
			if err := o.Enqueue(ctx, eff("new", "s")); err != nil {
				t.Fatalf("Enqueue new after compaction failure: %v", err)
			}
			if err := o.WaitIdle(ctx); err != nil {
				t.Fatalf("WaitIdle new: %v", err)
			}
			if err := o.compactIfNeeded(); err != nil {
				t.Fatalf("compact retry: %v", err)
			}
			frames = readLogFrames(t, dir)
			if len(frames) != 2 || frames[0].effect.DedupKey != "new" {
				t.Fatalf("compacted frames = %+v, want only new effect+commit", frames)
			}
		})
	}
}

// ---- 可移植子进程崩溃恢复测试 ----

func signalOutboxReady(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
		t.Fatalf("write ready: %v", err)
	}
}

type partialWriteFile struct {
	logFile
	readyPath string
	once      sync.Once
}

func (f *partialWriteFile) Write(p []byte) (int, error) {
	n, err := f.logFile.Write(p[:max(len(p)/2, 1)])
	if err != nil {
		return n, err
	}
	f.once.Do(func() {
		if err := os.WriteFile(f.readyPath, []byte("1"), 0o600); err != nil {
			panic(err)
		}
	})
	blockOutboxForever()
	panic("unreachable")
}

func TestOutboxCrashHelper(t *testing.T) {
	mode := os.Getenv("REMILIA_OUTBOX_CRASH_MODE")
	if mode == "" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("REMILIA_OUTBOX_CRASH_DIR")
	ready := os.Getenv("REMILIA_OUTBOX_CRASH_READY")
	ctx := context.Background()

	switch mode {
	case "enqueue_durable":
		block := make(chan struct{})
		o, err := OpenAndStart(ctx, Config{
			Dir:     dir,
			Workers: 1,
			Send: func(context.Context, effect.Effect) error {
				<-block
				return nil
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		if err := o.Enqueue(ctx, eff("durable", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		signalOutboxReady(t, ready)
		blockOutboxForever()
	case "commit_partial":
		sendStarted := make(chan struct{})
		releaseSend := make(chan struct{})
		var once sync.Once
		o, err := OpenAndStart(ctx, Config{
			Dir:     dir,
			Workers: 1,
			Send: func(context.Context, effect.Effect) error {
				once.Do(func() { close(sendStarted) })
				<-releaseSend
				return nil
			},
		})
		if err != nil {
			t.Fatalf("OpenAndStart: %v", err)
		}
		if err := o.Enqueue(ctx, eff("partial", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-sendStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("send did not start")
		}
		o.mu.Lock()
		o.file = &partialWriteFile{logFile: o.file, readyPath: ready}
		o.mu.Unlock()
		close(releaseSend)
		blockOutboxForever()
	case "compact_replace":
		var clockMu sync.Mutex
		base := outboxCrashBaseTime
		clock := base
		o, err := openWithHooks(ctx, Config{
			Dir:             dir,
			Workers:         1,
			DoneRetention:   time.Hour,
			CompactMinBytes: 1,
			CompactInterval: time.Millisecond,
			Send:            func(context.Context, effect.Effect) error { return nil },
		}, openHooks{
			now: func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clock
			},
			hook: func(op string) error {
				if op == "compact.replace" {
					signalOutboxReady(t, ready)
					blockOutboxForever()
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := o.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := o.Enqueue(ctx, eff("kept", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := o.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		clockMu.Lock()
		clock = base.Add(2 * time.Hour)
		clockMu.Unlock()
		if err := o.compactIfNeeded(); err == nil {
			t.Fatal("blocked compaction unexpectedly returned nil")
		}
	default:
		t.Fatalf("unknown outbox crash mode %q", mode)
	}
}

type outboxCrashProc struct {
	cmd    *exec.Cmd
	output *syncBuffer
	waitCh chan struct{}
	err    error
}

type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func startOutboxCrashHelper(t *testing.T, mode, dir, ready string) *outboxCrashProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutboxCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_OUTBOX_CRASH_MODE="+mode,
		"REMILIA_OUTBOX_CRASH_DIR="+dir,
		"REMILIA_OUTBOX_CRASH_READY="+ready,
	)
	out := &syncBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	p := &outboxCrashProc{cmd: cmd, output: out, waitCh: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.waitCh)
	}()
	t.Cleanup(func() {
		select {
		case <-p.waitCh:
		default:
			_ = p.cmd.Process.Kill()
			select {
			case <-p.waitCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("helper did not exit after Kill:\n%s", p.output.String())
			}
		}
	})
	return p
}

func runOutboxCrash(t *testing.T, mode, dir string) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	p := startOutboxCrashHelper(t, mode, dir, ready)
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-p.waitCh:
			t.Fatalf("helper exited before crash point (err=%v):\n%s", p.err, p.output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not reach crash point:\n%s", p.output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-p.waitCh:
		t.Fatalf("helper exited at crash point instead of blocking:\n%s", p.output.String())
	default:
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.waitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("helper did not die after Kill:\n%s", p.output.String())
	}
}

func TestOutboxPortableCrashAfterEnqueueReplays(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runOutboxCrash(t, "enqueue_durable", dir)

	sent := make(chan effect.Effect, 1)
	o, err := Open(ctx, Config{
		Dir: dir,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	if got := o.Pending(); got != 1 {
		t.Fatalf("pending after crash = %d, want 1", got)
	}
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case e := <-sent:
		if e.DedupKey != "durable" {
			t.Fatalf("replayed = %q, want durable", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("durable effect was not replayed after crash")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if frames := readLogFrames(t, dir); len(frames) != 2 || frames[1].typ != frameCommit {
		t.Fatalf("frames after replay = %+v, want effect+commit", frames)
	}
}

func TestOutboxPortableCrashDuringCommitTornTailRecovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runOutboxCrash(t, "commit_partial", dir)

	sent := make(chan effect.Effect, 1)
	o, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenAndStart after crash: %v", err)
	}
	select {
	case e := <-sent:
		if e.DedupKey != "partial" {
			t.Fatalf("replayed = %q, want partial", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("effect with torn commit frame was not replayed")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Open 已重写损坏尾部；最终日志必须是完整 effect+commit，且再次重开不重放。
	frames := readLogFrames(t, dir)
	if len(frames) != 2 || frames[0].effect.DedupKey != "partial" || frames[1].typ != frameCommit {
		t.Fatalf("recovered frames = %+v, want clean effect+commit", frames)
	}
	again, err := Open(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }})
	if err != nil {
		t.Fatalf("reopen after recovery: %v", err)
	}
	defer func() { _ = again.Close(ctx) }()
	if got := again.Pending(); got != 0 {
		t.Fatalf("pending after committed recovery = %d, want 0", got)
	}
}

func TestOutboxPortableCrashDuringCompactionPreservesLog(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runOutboxCrash(t, "compact_replace", dir)

	if files := tempCompactFiles(t, dir); len(files) == 0 {
		t.Fatal("expected stale compact temp to exist before Open cleanup")
	}
	o, err := openWithHooks(ctx, Config{Dir: dir, Send: func(context.Context, effect.Effect) error { return nil }}, openHooks{
		now: func() time.Time { return outboxCrashBaseTime },
	})
	if err != nil {
		t.Fatalf("Open after compaction crash: %v", err)
	}
	defer func() { _ = o.Close(ctx) }()
	if files := tempCompactFiles(t, dir); len(files) != 0 {
		t.Fatalf("Open did not clean stale compact temps: %v", files)
	}
	if got := o.Pending(); got != 0 {
		t.Fatalf("pending after crash = %d, want 0 (committed effect retained)", got)
	}
	if frames := readLogFrames(t, dir); len(frames) != 2 || frames[0].effect.DedupKey != "kept" {
		t.Fatalf("log frames after crash = %+v, want effect+commit intact", frames)
	}
	// 崩溃不能破坏后续入队/发送。
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start after crash: %v", err)
	}
	if err := o.Enqueue(ctx, eff("after-crash", "s2")); err != nil {
		t.Fatalf("Enqueue after crash: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if frames := readLogFrames(t, dir); len(frames) != 4 || frames[2].effect.DedupKey != "after-crash" {
		t.Fatalf("frames after post-crash enqueue = %+v, want 4 frames", frames)
	}
}
