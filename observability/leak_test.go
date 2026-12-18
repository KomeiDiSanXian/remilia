package observability

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

// TestDumpOnSignalStopLeavesNoGoroutines 验证 DumpOnSignal 的 dump 循环在
// stop 回调后被回收，不残留后台 goroutine。
func TestDumpOnSignalStopLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	stop, err := DumpOnSignal(context.Background(), DumpConfig{Dir: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatalf("DumpOnSignal: %v", err)
	}
	stop()
	stop()
}

// TestDumpOnSignalContextCancelLeavesNoGoroutines 验证调用方 context 取消后
// dump 循环退出且无 goroutine 泄漏。
func TestDumpOnSignalContextCancelLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	ctx, cancel := context.WithCancel(context.Background())
	stop, err := DumpOnSignal(ctx, DumpConfig{Dir: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatalf("DumpOnSignal: %v", err)
	}
	cancel()
	stop()
}

// TestRunDumpLoopStopIsDeterministicAndLeavesNoGoroutines 直接驱动内部 dump
// 循环，使用可控信号 channel 与 done 屏障验证 stop 关闭后 goroutine 退出。
func TestRunDumpLoopStopIsDeterministicAndLeavesNoGoroutines(t *testing.T) {
	leaktest.Check(t)
	ctx := t.Context()
	signals := make(chan os.Signal, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDumpLoop(ctx, t.TempDir(), signals, stop, nil, nil)
	}()
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runDumpLoop did not exit after stop closed")
	}
}
