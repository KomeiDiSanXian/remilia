package integration

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

const crashMidHandlerEnv776 = "REMILIA_CRASH_MID_HANDLER_776"

func crashMidHandlerEffect776(e event.Event) effect.Effect {
	return effect.Effect{
		ID:       "eff-" + e.DedupKey,
		DedupKey: "eff-" + e.DedupKey,
		ShardKey: "s",
		Action:   effect.ActionSend,
		Chat:     e.Chat,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "reply:" + e.DedupKey},
		}},
	}
}

// TestCrashMidHandlerHelper776 是被父进程启动的 crash helper；handler 在
// Emit 且 effect 已发送/提交后阻塞并输出 ready 标记，等待父进程 kill（#776）。
func TestCrashMidHandlerHelper776(t *testing.T) {
	if os.Getenv(crashMidHandlerEnv776) != "1" {
		t.Skip("helper process only")
	}
	ctx := context.Background()
	walDir := os.Getenv("REMILIA_CRASH_WAL_DIR")
	outboxDir := os.Getenv("REMILIA_CRASH_OUTBOX_DIR")
	if walDir == "" || outboxDir == "" {
		t.Fatal("missing crash helper directories")
	}
	w, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	sendObserved := make(chan struct{}, 1)
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:     outboxDir,
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			select {
			case sendObserved <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	src := mock.NewSource(testAccount)
	var rt *runtime.Runtime
	rt, err = runtime.New(runtime.Config{
		Account: testAccount,
		Sources: []transport.Source{src},
		Codec:   pipelineCodec{account: testAccount},
		Spool:   w,
		Outbox:  box,
		Handler: runtime.HandlerFunc(func(hctx context.Context, e event.Event) error {
			if err := rt.Emit(hctx, crashMidHandlerEffect776(e)); err != nil {
				return err
			}
			select {
			case <-sendObserved:
			case <-hctx.Done():
				return hctx.Err()
			}
			if err := box.WaitIdle(hctx); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "CRASH_MID_HANDLER_READY_776")
			// 模拟 handler 执行中途进程仍存活但尚未返回/提交 spool。
			select {}
		}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !src.Push(deliveryJSON("r-crash-776", "chat-crash-776", "/ping")) {
		t.Fatal("Push delivery failed")
	}
	select {}
}

// 回归 #776：真实子进程在 handler 执行中途被 kill（未 Stop/未提交 spool），
// 重启后 WAL 未提交事件被 replay，handler 重新执行并最终 commit；已提交
// 的 effect 由 outbox done 去重不再重复发送。
func TestCrashMidHandlerRecovery776(t *testing.T) {
	if os.Getenv(crashMidHandlerEnv776) == "1" {
		t.Skip("parent process only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	walDir := filepath.Join(root, "wal")
	outboxDir := filepath.Join(root, "outbox")

	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashMidHandlerHelper776$")
	cmd.Env = append(os.Environ(),
		crashMidHandlerEnv776+"=1",
		"REMILIA_CRASH_WAL_DIR="+walDir,
		"REMILIA_CRASH_OUTBOX_DIR="+outboxDir,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start crash helper: %v", err)
	}
	var waitOnce atomic.Bool
	killHelper := func() {
		if waitOnce.CompareAndSwap(false, true) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(killHelper)

	lines := make(chan string, 16)
	scanErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		scanErr <- scanner.Err()
		close(lines)
	}()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ready := false
	for !ready {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("crash helper exited before ready marker: stderr=%s stdout-scan=%v", stderr.String(), <-scanErr)
			}
			if strings.Contains(line, "CRASH_MID_HANDLER_READY_776") {
				ready = true
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for crash helper handler blocked marker: stderr=%s", stderr.String())
		}
	}
	// kill 子进程模拟进程崩溃（不调用 Runtime.Stop）。
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill crash helper: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("crash helper exited successfully after kill, want killed process error")
	}
	if !waitOnce.CompareAndSwap(false, true) {
		// 已由 cleanup 处理，正常不会走到这里。
		t.Fatal("crash helper wait state already finalized")
	}

	// 崩溃后 WAL 仍未提交。
	w2, err := wal.Open(walDir)
	if err != nil {
		t.Fatalf("wal.Open recovery: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	if stats := w2.Stats(); stats.Pending != 1 || stats.Committed != 0 {
		t.Fatalf("WAL stats after crash = %+v, want pending=1 committed=0", stats)
	}

	var resendSends atomic.Int32
	box2, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:     outboxDir,
		Workers: 1,
		Send: func(context.Context, effect.Effect) error {
			resendSends.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open recovery: %v", err)
	}
	obs := newObservingSpool(w2)
	src2 := mock.NewSource(testAccount)
	var handlerCalls atomic.Int32
	var rt2 *runtime.Runtime
	rt2, err = runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{src2},
		Codec:       pipelineCodec{account: testAccount},
		Spool:       obs,
		Outbox:      box2,
		CloseOutbox: true,
		Handler: runtime.HandlerFunc(func(hctx context.Context, e event.Event) error {
			handlerCalls.Add(1)
			return rt2.Emit(hctx, crashMidHandlerEffect776(e))
		}),
	})
	if err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("runtime.New recovery: %v", err)
	}
	if err := rt2.Start(ctx); err != nil {
		_ = box2.Close(ctx)
		t.Fatalf("Start recovery: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt2.Stop(stopCtx)
	})
	if got := recvWithin(t, obs.committed, "WAL replay commit"); got != "r-crash-776" {
		t.Fatalf("committed receipt = %q, want r-crash-776", got)
	}
	if err := box2.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle recovery: %v", err)
	}
	if got := handlerCalls.Load(); got != 1 {
		t.Fatalf("replayed handler calls = %d, want 1", got)
	}
	if stats := obs.Stats(); stats.Pending != 0 || stats.Committed != 1 {
		t.Fatalf("WAL stats after recovery = %+v, want pending=0 committed=1", stats)
	}
	if got := resendSends.Load(); got != 0 {
		t.Fatalf("recovery duplicate transport sends = %d, want 0 (effect already committed before crash)", got)
	}
	if err := rt2.Stop(ctx); err != nil {
		t.Fatalf("Stop recovery: %v", err)
	}
}
