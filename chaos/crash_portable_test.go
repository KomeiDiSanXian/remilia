package chaos

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func blockPortableCrashForever() {
	for {
		time.Sleep(time.Hour)
	}
}

// TestPortableCrashHelper 是跨平台子进程被强制终止的 helper：
// 它完成 WAL Append 与 fileoutbox Enqueue 的持久化后阻塞，等待父进程强杀。
func TestPortableCrashHelper(t *testing.T) {
	if os.Getenv("REMILIA_PORTABLE_CRASH_HELPER") != "1" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("REMILIA_PORTABLE_CRASH_DIR")
	ready := os.Getenv("REMILIA_PORTABLE_CRASH_READY")
	ctx := context.Background()
	sp, err := wal.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	if _, err := sp.Append(ctx, transport.Delivery{
		Receipt: "r1",
		Raw:     transport.RawEvent{Payload: []byte("ping")},
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	block := make(chan struct{})
	box, err := fileoutbox.OpenAndStart(ctx, fileoutbox.Config{
		Dir:     filepath.Join(dir, "outbox"),
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			<-block
			return nil
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.OpenAndStart: %v", err)
	}
	if err := box.Enqueue(ctx, effect.Effect{
		ID:       "e1",
		DedupKey: "effect:e1",
		ShardKey: "chat",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "chat"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	blockPortableCrashForever()
}

// TestPortableProcessKillReplaysSpoolAndOutbox 在 Windows 使用 TerminateProcess、
// 在 Unix 使用 SIGKILL 模拟进程突然退出（不执行任何 Close/清理），重启后
// WAL spool 与 fileoutbox 必须恢复崩溃前的持久记录。
func TestPortableProcessKillReplaysSpoolAndOutbox(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestPortableCrashHelper$")
	cmd.Env = append(os.Environ(),
		"REMILIA_PORTABLE_CRASH_HELPER=1",
		"REMILIA_PORTABLE_CRASH_DIR="+dir,
		"REMILIA_PORTABLE_CRASH_READY="+ready,
	)
	out := &portableCrashOutput{}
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
			t.Fatalf("helper exited before becoming ready (err=%v):\n%s", waitErr, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not become ready:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-waitCh:
		t.Fatalf("helper exited before kill:\n%s", out.String())
	default:
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	select {
	case <-waitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("helper did not terminate after Kill:\n%s", out.String())
	}

	ctx := context.Background()
	sp, err := wal.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatalf("reopen wal: %v", err)
	}
	defer sp.Close()
	ch, err := sp.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var receipts []transport.Receipt
	for d := range ch {
		receipts = append(receipts, d.Receipt)
	}
	if len(receipts) != 1 || receipts[0] != "r1" {
		t.Fatalf("spool replay = %v, want [r1]", receipts)
	}

	sent := make(chan effect.Effect, 1)
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:     filepath.Join(dir, "outbox"),
		Workers: 1,
		Send: func(_ context.Context, e effect.Effect) error {
			sent <- e
			return nil
		},
	})
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	if err := box.Start(ctx); err != nil {
		t.Fatalf("outbox Start: %v", err)
	}
	defer func() { _ = box.Close(context.Background()) }()
	select {
	case e := <-sent:
		if e.DedupKey != "effect:e1" {
			t.Fatalf("replayed effect = %+v, want effect:e1", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("outbox did not replay the effect after process kill")
	}
}

type portableCrashOutput struct {
	mu  sync.Mutex
	buf []byte
}

func (b *portableCrashOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *portableCrashOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
