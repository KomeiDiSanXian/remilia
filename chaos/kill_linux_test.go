//go:build linux

// Linux 的 kill -9 进程崩溃测试。Windows 使用 TerminateProcess 的等价
// 强制终止路径由 chaos/crash_portable_test.go 与各存储包的 *_fault_test.go
// 子进程测试覆盖；这些可移植测试不依赖 Unix 信号或 shell 命令。
package chaos

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestKill9Helper(t *testing.T) {
	if os.Getenv("REMILIA_KILL_HELPER") != "1" {
		t.Skip("helper process")
	}
	dir := os.Getenv("REMILIA_KILL_DIR")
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
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:     filepath.Join(dir, "outbox"),
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			select {}
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	if err := box.Start(ctx); err != nil {
		t.Fatalf("fileoutbox.Start: %v", err)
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
	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("1"), 0o600); err != nil {
		t.Fatalf("ready file: %v", err)
	}
	select {}
}

func TestKill9ProcessReplaysSpoolAndOutbox(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestKill9Helper")
	cmd.Env = append(os.Environ(),
		"REMILIA_KILL_HELPER=1",
		"REMILIA_KILL_DIR="+dir,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dir, "ready")); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal("helper did not become ready")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	_ = cmd.Wait()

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
		t.Fatalf("reopen outbox Start: %v", err)
	}
	defer box.Close(context.Background())
	select {
	case e := <-sent:
		if e.DedupKey != "effect:e1" {
			t.Fatalf("replayed effect = %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("outbox did not replay the effect after kill -9")
	}
}
