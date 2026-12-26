package fileoutbox

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func eff(key, shard string) effect.Effect {
	return effect.Effect{ID: key, DedupKey: key, ShardKey: shard, Action: effect.ActionSend}
}

func effectFrame(t *testing.T, seq uint64, e effect.Effect) []byte {
	t.Helper()
	payload, err := jsonx.Marshal(e)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return encodeFrame(frameEffect, append(encodeSeq(seq), payload...))
}

func writeEffectFrame(t *testing.T, dir string, seq uint64, e effect.Effect) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), effectFrame(t, seq, e), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func readLogFrames(t *testing.T, dir string) []logFrame {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "outbox.log"))
	if err != nil {
		t.Fatalf("Open log: %v", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat log: %v", err)
	}
	frames, corrupted, err := parseFrames(f, info.Size())
	if err != nil {
		t.Fatalf("parseFrames: %v", err)
	}
	if corrupted {
		t.Fatal("log is still corrupted after recovery")
	}
	return frames
}

// shortWriteFile 模拟磁盘短写：只写入 allow 字节后返回错误（#214）。
type shortWriteFile struct {
	logFile
	allow int
}

func (f *shortWriteFile) Write(p []byte) (int, error) {
	if f.allow < len(p) {
		n, _ := f.logFile.Write(p[:f.allow])
		return n, io.ErrShortWrite
	}
	return f.logFile.Write(p)
}

func waitFileSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func cleanupFileOutbox(t *testing.T, o *Outbox) {
	t.Helper()
	t.Cleanup(func() { _ = o.Close(context.Background()) })
}

func TestEnqueueDedupAndOrder(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []string
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 2,
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			got = append(got, e.DedupKey)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	for _, key := range []string{"a", "b", "a"} {
		if err := o.Enqueue(ctx, eff(key, "s1")); err != nil {
			t.Fatalf("Enqueue(%s): %v", key, err)
		}
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got = %v, want [a b]", got)
	}
}

func TestReplayUncommittedFromFile(t *testing.T) {
	dir := t.TempDir()
	writeEffectFrame(t, dir, 1, eff("replay", "s"))
	var got atomic.Int32
	sent := make(chan struct{}, 1)
	o, err := OpenAndStart(context.Background(), Config{
		Dir: dir,
		Send: func(context.Context, effect.Effect) error {
			got.Add(1)
			sent <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	waitFileSignal(t, "replayed effect", sent)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// committed effect must not replay after reopen
	var again atomic.Int32
	o2, err := OpenAndStart(context.Background(), Config{
		Dir: dir,
		Send: func(context.Context, effect.Effect) error {
			again.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	cleanupFileOutbox(t, o2)
	if err := o2.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle after reopen: %v", err)
	}
	if again.Load() != 0 {
		t.Fatalf("committed effect replayed %d times", again.Load())
	}
	if err := o2.Close(context.Background()); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
}

func TestRetryDeadLetter(t *testing.T) {
	var dead atomic.Int32
	o, err := OpenAndStart(context.Background(), Config{
		Dir:         t.TempDir(),
		Workers:     1,
		MaxAttempts: 2,
		Send:        func(context.Context, effect.Effect) error { return errors.New("permanent") },
		OnDeadLetter: func(effect.Effect, error) {
			dead.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if dead.Load() != 1 {
		t.Fatalf("dead letters = %d, want 1", dead.Load())
	}
}

func TestBackpressure(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	o, err := OpenAndStart(context.Background(), Config{
		Dir:       t.TempDir(),
		Workers:   1,
		QueueSize: 1,
		Send: func(context.Context, effect.Effect) error {
			started <- struct{}{}
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	var releaseOnce sync.Once
	releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSend)
	if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	<-started
	if err := o.Enqueue(context.Background(), eff("b", "s")); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("c", "s")); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("third Enqueue = %v, want ErrBackpressure", err)
	}
	releaseSend()
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestClosedRejectsEnqueue(t *testing.T) {
	o, err := OpenAndStart(context.Background(), Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Enqueue(context.Background(), eff("a", "s")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Enqueue after close = %v, want ErrClosed", err)
	}
}

func TestOpenDefersWorkers(t *testing.T) {
	sent := make(chan struct{}, 1)
	dir := t.TempDir()
	o, err := Open(context.Background(), Config{
		Dir:     dir,
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			sent <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if o.started {
		t.Fatal("Open must defer worker startup until Start")
	}
	if err := o.Enqueue(context.Background(), effect.Effect{
		ID: "e1", DedupKey: "d1", ShardKey: "s", Action: effect.ActionSend, Chat: event.Chat{ID: "c"},
	}); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Enqueue before Start = %v, want ErrNotStarted", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-sent:
		t.Fatal("Open sent an effect without Start")
	default:
	}
}

func TestStartOnceAndAfterClose(t *testing.T) {
	o, err := Open(context.Background(), Config{
		Dir:  t.TempDir(),
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if err := o.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrAlreadyStarted", err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := o.Start(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v, want ErrClosed", err)
	}
}

// TestAppendRollsBackShortWrite 覆盖 #214：帧写入失败时必须回滚到帧起始位置，
// 不能在日志尾部留下撕裂帧导致下次 Open 永久失败。
func TestAppendRollsBackShortWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	o, err := OpenAndStart(ctx, Config{
		Dir:     dir,
		Workers: 1,
		Send:    func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)

	o.mu.Lock()
	base := o.file
	o.file = &shortWriteFile{logFile: base, allow: 10}
	o.mu.Unlock()

	if err := o.Enqueue(ctx, eff("torn", "s")); err == nil {
		t.Fatal("Enqueue with short write succeeded")
	}

	o.mu.Lock()
	o.file = base
	logBytes := o.logBytes
	o.mu.Unlock()
	info, err := base.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size() != 0 || logBytes != 0 {
		t.Fatalf("after rollback size=%d logBytes=%d, want 0", info.Size(), logBytes)
	}
	if err := o.Enqueue(ctx, eff("ok", "s")); err != nil {
		t.Fatalf("Enqueue after rollback: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, fr := range readLogFrames(t, dir) {
		if fr.typ == frameEffect && fr.effect.DedupKey == "torn" {
			t.Fatal("torn effect leaked into the log")
		}
	}
}

// TestLoadRecoversTornTail 覆盖 #214：重启时应截断尾部撕裂帧并保留之前的完整效果。
func TestLoadRecoversTornTail(t *testing.T) {
	dir := t.TempDir()
	first := effectFrame(t, 1, eff("one", "s"))
	second := effectFrame(t, 2, eff("two", "s"))
	data := append(append([]byte{}, first...), second...)
	data = data[:len(data)-5] // 模拟写入第二帧时断电
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sent := make(chan effect.Effect, 4)
	o, err := OpenAndStart(context.Background(), Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open after torn tail: %v", err)
	}
	cleanupFileOutbox(t, o)
	select {
	case e := <-sent:
		if e.DedupKey != "one" {
			t.Fatalf("replayed %q, want one", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first effect was not replayed")
	}
	if err := o.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	select {
	case e := <-sent:
		t.Fatalf("torn effect replayed: %q", e.DedupKey)
	default:
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, fr := range readLogFrames(t, dir) {
		if fr.typ == frameEffect && fr.effect.DedupKey == "two" {
			t.Fatal("torn tail was not removed")
		}
	}
}

// TestLoadSkipsCorruptedFrameAndKeepsLaterEffects 覆盖 #214：旧版本已经写入的
// 撕裂帧不应让整个 outbox 永久无法启动；损坏帧被跳过，后续完整帧继续重放。
func TestLoadSkipsCorruptedFrameAndKeepsLaterEffects(t *testing.T) {
	dir := t.TempDir()
	first := effectFrame(t, 1, eff("lost", "s"))
	second := effectFrame(t, 2, eff("kept", "s"))
	data := append(append([]byte{}, first...), second...)
	data[headerSize+8+2] ^= 0xff // 破坏第一个 effect 的 JSON，CRC 失配
	if err := os.WriteFile(filepath.Join(dir, "outbox.log"), data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sent := make(chan effect.Effect, 4)
	o, err := OpenAndStart(context.Background(), Config{
		Dir:     dir,
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open with corrupted frame: %v", err)
	}
	cleanupFileOutbox(t, o)
	select {
	case e := <-sent:
		if e.DedupKey != "kept" {
			t.Fatalf("replayed %q, want kept", e.DedupKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("valid frame after corruption was not replayed")
	}
	if err := o.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	select {
	case e := <-sent:
		t.Fatalf("corrupted effect replayed: %q", e.DedupKey)
	default:
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, fr := range readLogFrames(t, dir) {
		if fr.typ == frameEffect && fr.effect.DedupKey == "lost" {
			t.Fatal("corrupted frame was not dropped on compaction")
		}
	}
}

// TestCommitAppendFailureDoesNotMarkDurable 覆盖 #214：commit 帧写失败时不能
// 静默标记 done；outbox 应进入 poison 状态、上报 OnError，并在重启后重放该效果。
func TestCommitAppendFailureDoesNotMarkDurable(t *testing.T) {
	// #729：在 file-backed barrier 中启用 synctest 虚拟时钟，关闭与错误同步
	// 全部使用通道屏障与 Wait 断言，5s 定时器仅作 bubble 内死锁保护。
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		errCh := make(chan error, 4)
		o, err := openAndStartWithHooks(context.Background(), Config{
			Dir:     dir,
			Workers: 1,
			Send: func(context.Context, effect.Effect) error {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				return nil
			},
			OnError: func(_ effect.Effect, err error) { errCh <- err },
		}, openHooks{
			appendFault: func(typ uint16) error {
				if typ == frameCommit {
					return errors.New("injected commit failure")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()

		if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("send did not start")
		}
		releaseSend()
		select {
		case err := <-errCh:
			if !strings.Contains(err.Error(), "commit") {
				t.Fatalf("OnError = %v, want commit error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("commit error was not reported")
		}

		o.mu.Lock()
		_, done := o.done["a"]
		seq, pending := o.pending["a"]
		_, retained := o.effects[seq]
		failed := o.failed != nil
		o.mu.Unlock()
		if done {
			t.Fatal("effect marked done without a durable commit frame")
		}
		if !pending || !retained {
			t.Fatalf("pending=%v retained=%v, want true/true", pending, retained)
		}
		if !failed {
			t.Fatal("outbox did not enter poison state")
		}
		if err := o.Enqueue(context.Background(), eff("b", "s")); !errors.Is(err, ErrPoisoned) {
			t.Fatalf("Enqueue after commit failure = %v, want ErrPoisoned", err)
		}
		if err := o.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}

		replayed := make(chan effect.Effect, 1)
		o2, err := OpenAndStart(context.Background(), Config{
			Dir:     dir,
			Workers: 1,
			Send: func(_ context.Context, e effect.Effect) error {
				replayed <- e
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = o2.Close(context.Background()) }()
		select {
		case e := <-replayed:
			if e.DedupKey != "a" {
				t.Fatalf("replayed %q, want a", e.DedupKey)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("uncommitted effect was not replayed after restart")
		}
		if err := o2.Close(context.Background()); err != nil {
			t.Fatalf("Close 2: %v", err)
		}
	})
}

// TestDoneRetentionCompactsLog 覆盖 #228：commit 记录超过保留窗口后，日志压缩
// 必须删除旧的 effect/commit 对，同时窗口内的新记录仍保留。
//
// #247：这里注入时钟并显式调用 compactIfNeeded，不依赖 wall-clock sleep；
// 断言的是压缩不变量（旧帧被删除、当前帧保留），而不是等待某个时间点。
func TestDoneRetentionCompactsLog(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sent := make(chan effect.Effect, 4)
	const retention = 30 * time.Minute
	var clockMu sync.Mutex
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := base
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
	}
	o, err := openWithHooks(ctx, Config{
		Dir:             dir,
		Workers:         1,
		DoneRetention:   retention,
		CompactMinBytes: 1,
		CompactInterval: time.Millisecond,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	}, openHooks{now: now})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if err := o.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := o.Enqueue(ctx, effect.Effect{ID: "e1", DedupKey: "same", ShardKey: "s", Action: effect.ActionSend}); err != nil {
		t.Fatalf("Enqueue e1: %v", err)
	}
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("e1 was not sent")
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle e1: %v", err)
	}
	// 窗口内重复入队应被去重。
	if err := o.Enqueue(ctx, effect.Effect{ID: "dup", DedupKey: "same", ShardKey: "s", Action: effect.ActionSend}); err != nil {
		t.Fatalf("duplicate Enqueue: %v", err)
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle duplicate: %v", err)
	}
	select {
	case e := <-sent:
		t.Fatalf("unexpected duplicate send: %q", e.ID)
	default:
	}

	advance(2 * retention)
	if err := o.Enqueue(ctx, effect.Effect{ID: "e2", DedupKey: "same", ShardKey: "s", Action: effect.ActionSend}); err != nil {
		t.Fatalf("Enqueue e2: %v", err)
	}
	select {
	case e := <-sent:
		if e.ID != "e2" {
			t.Fatalf("sent %q, want e2", e.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("e2 was not sent after retention expired")
	}
	if err := o.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle e2: %v", err)
	}
	// 显式触发压缩：旧 commit 已超出保留窗口。产品路径也可能已在 worker
	// 内触发过压缩；这里保证在断言前压缩一定完成（#247）。
	if err := o.compactIfNeeded(); err != nil {
		t.Fatalf("compactIfNeeded: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	frames := readLogFrames(t, dir)
	if len(frames) != 2 || frames[0].typ != frameEffect || frames[1].typ != frameCommit {
		t.Fatalf("compacted frames = %d types %v, want effect+commit", len(frames), frameTypes(frames))
	}
	if frames[0].effect.ID != "e2" {
		t.Fatalf("retained effect = %q, want e2", frames[0].effect.ID)
	}
}

// TestFileOutboxRemovesStaleCompactTemps 覆盖 #228 的后续项：Open 必须清理
// 崩溃/压缩失败遗留的 outbox.log.compact-*，避免每次崩溃循环都泄漏一份完整日志。
func TestFileOutboxRemovesStaleCompactTemps(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "outbox.log.compact-1700000000")
	if err := os.WriteFile(stale, []byte("stale log copy"), 0o600); err != nil {
		t.Fatalf("WriteFile stale: %v", err)
	}
	unrelated := filepath.Join(dir, "keep.tmp")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile unrelated: %v", err)
	}
	o, err := OpenAndStart(context.Background(), Config{
		Dir:  dir,
		Send: func(context.Context, effect.Effect) error { return nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	if err := o.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale compact temp not removed: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file was removed: %v", err)
	}
}

// TestFileOutboxCloseCanceledContextStillTerminal 覆盖 #271：即使 Close 的 ctx
// 已取消，也必须等待在途/排队的发送结束、sync+close 日志，且第二次 Close 安全。
func TestFileOutboxCloseCanceledContextStillTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		var closeWaitOnce sync.Once
		closeWaiting := make(chan struct{})
		var sends, inFlight atomic.Int32
		o, err := openAndStartWithHooks(context.Background(), Config{
			Dir:       dir,
			Workers:   1,
			QueueSize: 4,
			Send: func(context.Context, effect.Effect) error {
				sends.Add(1)
				inFlight.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				inFlight.Add(-1)
				return nil
			},
		}, openHooks{onCloseWait: func() { closeWaitOnce.Do(func() { close(closeWaiting) }) }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()
		if err := o.Enqueue(context.Background(), eff("a", "s")); err != nil {
			t.Fatalf("Enqueue a: %v", err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("send did not start")
		}
		// b 排在同一个 shard 上；Close 必须把它和在途的 a 一起排空。
		if err := o.Enqueue(context.Background(), eff("b", "s")); err != nil {
			t.Fatalf("Enqueue b: %v", err)
		}

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		closeDone := make(chan error, 1)
		go func() { closeDone <- o.Close(canceled) }()
		waitFileSignal(t, "Close reaching in-flight wait", closeWaiting)
		synctest.Wait()
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned before in-flight send finished: %v", err)
		default:
		}
		releaseSend()
		select {
		case err := <-closeDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Close error = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not return after queued sends finished")
		}
		if got := inFlight.Load(); got != 0 {
			t.Fatalf("in-flight sends = %d after Close, want 0", got)
		}
		sent := sends.Load()
		if sent != 2 {
			t.Fatalf("sends during Close = %d, want 2 (in-flight + queued)", sent)
		}
		o.mu.Lock()
		fileOpen := o.file != nil
		terminalErr := o.closeErr
		o.mu.Unlock()
		if fileOpen {
			t.Fatal("log file is still open after Close")
		}
		if terminalErr != nil {
			t.Fatalf("terminal close error = %v, want nil", terminalErr)
		}
		if err := o.Enqueue(context.Background(), eff("c", "s")); !errors.Is(err, ErrClosed) {
			t.Fatalf("Enqueue after Close = %v, want ErrClosed", err)
		}
		if err := o.Close(context.Background()); err != nil {
			t.Fatalf("second Close = %v, want terminal nil", err)
		}
		if got := sends.Load(); got != sent {
			t.Fatalf("sends after Close = %d, want %d", got, sent)
		}
		// 日志已关闭：Windows 上可以直接删除目录（句柄泄漏时这里会失败）。
		if err := os.RemoveAll(dir); err != nil {
			t.Fatalf("RemoveAll after Close: %v", err)
		}
	})
}

func frameTypes(frames []logFrame) []uint16 {
	types := make([]uint16, len(frames))
	for i, fr := range frames {
		types[i] = fr.typ
	}
	return types
}

// streamEffect 构造一个流式分片效果；DedupKey 与引擎生成的流式键一致（#184）。
func streamEffect(chat event.Chat, streamID string, seq int, final bool) effect.Effect {
	shard := effect.MakeShardKey(identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, chat.ID)
	return effect.Effect{
		ID:       "stream/" + strconv.Itoa(seq),
		DedupKey: effect.MakeStreamDedupKey("event-1", "handler", streamID, seq),
		ShardKey: shard,
		Action:   effect.ActionSend,
		Chat:     chat,
		Message: effect.Message{
			Segments: []event.Segment{{Type: event.SegmentText, Text: "chunk-" + strconv.Itoa(seq)}},
			Stream:   &effect.StreamSpec{ID: streamID, Seq: seq, Final: final},
		},
	}
}

// TestOutboxStreamOrderingAndDedup 对应 #184：同一会话的流式分片按入队顺序
// 发送；同一 (stream, seq) 重复入队被 DedupKey 去重。
func TestOutboxStreamOrderingAndDedup(t *testing.T) {
	ctx := context.Background()
	chat := event.Chat{ID: "chat-1"}
	var mu sync.Mutex
	var seqs []int
	o, err := OpenAndStart(ctx, Config{
		Dir:     t.TempDir(),
		Workers: 2,
		Send: func(_ context.Context, e effect.Effect) error {
			mu.Lock()
			seqs = append(seqs, e.Message.Stream.Seq)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	for seq := 0; seq <= 2; seq++ {
		if err := o.Enqueue(ctx, streamEffect(chat, "answer", seq, seq == 2)); err != nil {
			t.Fatalf("Enqueue(%d): %v", seq, err)
		}
	}
	// 重复分片：相同 DedupKey，必须被去重。
	if err := o.Enqueue(ctx, streamEffect(chat, "answer", 1, false)); err != nil {
		t.Fatalf("Enqueue duplicate: %v", err)
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seqs) != 3 || seqs[0] != 0 || seqs[1] != 1 || seqs[2] != 2 {
		t.Fatalf("stream send order = %v, want [0 1 2]", seqs)
	}
}

// TestOutboxStreamFinalAfterMiddleFailure 对应 #184：中间分片永久失败（进 DLQ）
// 不阻塞后续分片，Final 仍然会送达。
func TestOutboxStreamFinalAfterMiddleFailure(t *testing.T) {
	ctx := context.Background()
	chat := event.Chat{ID: "chat-1"}
	var mu sync.Mutex
	var seqs []int
	var dead []int
	o, err := OpenAndStart(ctx, Config{
		Dir:         t.TempDir(),
		Workers:     1,
		MaxAttempts: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			if e.Message.Stream.Seq == 1 {
				return errors.New("middle chunk failed")
			}
			mu.Lock()
			seqs = append(seqs, e.Message.Stream.Seq)
			mu.Unlock()
			return nil
		},
		OnDeadLetter: func(e effect.Effect, _ error) {
			dead = append(dead, e.Message.Stream.Seq)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanupFileOutbox(t, o)
	for seq := 0; seq <= 2; seq++ {
		if err := o.Enqueue(ctx, streamEffect(chat, "answer", seq, seq == 2)); err != nil {
			t.Fatalf("Enqueue(%d): %v", seq, err)
		}
	}
	if err := o.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seqs) != 2 || seqs[0] != 0 || seqs[1] != 2 {
		t.Fatalf("sent seqs = %v, want [0 2]", seqs)
	}
	if len(dead) != 1 || dead[0] != 1 {
		t.Fatalf("dead letters = %v, want [1]", dead)
	}
}

// TestWaitIdleWaitsForCommit 覆盖 drain 依赖的本地 outbox idle 等待（#236）。
func TestWaitIdleWaitsForCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var releaseOnce sync.Once
		releaseSend := func() { releaseOnce.Do(func() { close(release) }) }
		waiting := make(chan struct{})
		o, err := openAndStartWithHooks(ctx, Config{
			Dir:     t.TempDir(),
			Workers: 1,
			Send: func(context.Context, effect.Effect) error {
				once.Do(func() { close(started) })
				<-release
				return nil
			},
		}, openHooks{onWaitIdle: func() { close(waiting) }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() {
			releaseSend()
			_ = o.Close(context.Background())
		}()
		if err := o.Enqueue(ctx, eff("a", "s")); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		waitFileSignal(t, "send start", started)
		done := make(chan error, 1)
		go func() { done <- o.WaitIdle(context.Background()) }()
		waitFileSignal(t, "WaitIdle entering wait", waiting)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("WaitIdle returned before commit: %v", err)
		default:
		}
		releaseSend()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("WaitIdle: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitIdle did not observe idle outbox")
		}
		if got := o.Pending(); got != 0 {
			t.Fatalf("Pending = %d, want 0", got)
		}
		if err := o.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}
