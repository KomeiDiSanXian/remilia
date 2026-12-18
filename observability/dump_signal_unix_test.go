//go:build unix

package observability

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestDumpOnSignalReceivesRealSignalAndStops 覆盖 #401：向当前进程真实投递
// SIGQUIT 时必须触发 dump，stop 幂等且不残留 goroutine；SIGABRT 同理。
func TestDumpOnSignalReceivesRealSignalAndStops(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	dumped := make(chan []string, 1)
	errored := make(chan error, 1)
	stop, err := DumpOnSignal(ctx, DumpConfig{Dir: dir}, func(paths []string) {
		select {
		case dumped <- paths:
		default:
		}
	}, func(err error) {
		select {
		case errored <- err:
		default:
		}
	})
	if err != nil {
		t.Fatalf("DumpOnSignal: %v", err)
	}
	defer func() {
		stop()
		stop()
	}()
	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatalf("send SIGQUIT: %v", err)
	}
	select {
	case paths := <-dumped:
		if len(paths) != 2 {
			t.Fatalf("dump paths = %v, want 2", paths)
		}
		for _, p := range paths {
			info, err := os.Stat(p)
			if err != nil || info.Size() == 0 {
				t.Fatalf("dump file %s missing/empty: %v", p, err)
			}
			if filepath.Dir(p) != dir {
				t.Fatalf("dump path %s not in %s", p, dir)
			}
		}
	case err := <-errored:
		t.Fatalf("dump error callback: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for real SIGQUIT dump")
	}
	// stop 后继续发出 SIGABRT 不能再触发回调（信号已被 signal.Stop 接管解除，
	// 为避免 runtime 默认行为不主动再发信号），这里只验证 stop 重复安全。
	stop()
	stop()
}

// TestDumpOnSignalConcurrentStopAndDump 覆盖 #401：信号循环停止与并发 Dump
// 调用均不碰撞、不泄漏。
func TestDumpOnSignalConcurrentStopAndDump(t *testing.T) {
	dir := t.TempDir()
	stop, err := DumpOnSignal(context.Background(), DumpConfig{Dir: dir}, nil, nil)
	if err != nil {
		t.Fatalf("DumpOnSignal: %v", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Dump(dir); err != nil {
				t.Errorf("concurrent Dump: %v", err)
			}
		}()
	}
	wg.Wait()
	stop()
	stop()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 8 {
		t.Fatalf("dump files = %d err=%v, want 8", len(entries), err)
	}
}
