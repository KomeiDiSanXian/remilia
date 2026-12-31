package clock

import (
	"sync"
	"testing"
	"time"
)

// 回归 #888：Virtual.AfterFunc 返回的 Timer 在 Reset 后必须保留原回调。
func TestVirtualAfterFuncResetPreservesCallback888(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	calls := 0
	tm := v.AfterFunc(2*time.Second, func() { calls++ })
	if !tm.Reset(5 * time.Second) {
		t.Fatal("Reset on active AfterFunc timer returned false")
	}
	if err := v.Advance(2 * time.Second); err != nil {
		t.Fatalf("Advance(2s): %v", err)
	}
	if calls != 0 {
		t.Fatalf("callback fired at old deadline: calls=%d", calls)
	}
	if err := v.Advance(2 * time.Second); err != nil {
		t.Fatalf("Advance(2s): %v", err)
	}
	if calls != 0 {
		t.Fatalf("callback fired before reset deadline: calls=%d", calls)
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance(1s): %v", err)
	}
	if calls != 1 {
		t.Fatalf("reset callback calls = %d, want 1", calls)
	}
	if got := v.Pending(); got != 0 {
		t.Fatalf("Pending after callback = %d, want 0", got)
	}
	if err := v.Advance(time.Hour); err != nil {
		t.Fatalf("Advance(1h): %v", err)
	}
	if calls != 1 {
		t.Fatalf("callback fired more than once: calls=%d", calls)
	}
}

// 回归 #888：AfterFunc 在 Stop 后或触发后 Reset 仍必须保留回调，负时长按零处理。
func TestVirtualAfterFuncResetAfterStopAndFire888(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	calls := 0
	tm := v.AfterFunc(time.Second, func() { calls++ })
	if !tm.Stop() {
		t.Fatal("Stop on active AfterFunc returned false")
	}
	if tm.Reset(time.Second) {
		t.Fatal("Reset after Stop returned true, want false")
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if calls != 1 {
		t.Fatalf("callback after stop+reset = %d, want 1", calls)
	}
	// 触发后 timer 已不活跃，Reset 重新调度且仍调用原回调。
	if tm.Reset(2 * time.Second) {
		t.Fatal("Reset after fire returned true, want false")
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if calls != 1 {
		t.Fatalf("callback fired early after reset: calls=%d", calls)
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if calls != 2 {
		t.Fatalf("callback after fire+reset = %d, want 2", calls)
	}

	// 负时长按 0 处理，下次 Advance(0) 触发且保留回调。
	zeroCalls := 0
	zero := v.AfterFunc(time.Hour, func() { zeroCalls++ })
	if !zero.Reset(-time.Second) {
		t.Fatal("Reset with negative duration on active timer returned false")
	}
	if err := v.Advance(0); err != nil {
		t.Fatalf("Advance(0): %v", err)
	}
	if zeroCalls != 1 {
		t.Fatalf("negative reset callback calls = %d, want 1", zeroCalls)
	}
	if got := v.Pending(); got != 0 {
		t.Fatalf("Pending after resets = %d, want 0", got)
	}
}

// 回归 #888：并发 Reset 后所有 AfterFunc 回调仍被保留且只按其新 deadline 触发。
func TestVirtualAfterFuncConcurrentResetPreservesCallbacks888(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	const n = 16
	calls := make([]int, n)
	timers := make([]Timer, n)
	for i := range n {
		timers[i] = v.AfterFunc(10*time.Second, func() { calls[i]++ })
	}
	startCh := make(chan struct{})
	resetActive := make([]bool, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-startCh
			resetActive[i] = timers[i].Reset(time.Second)
		})
	}
	close(startCh)
	wg.Wait()
	for i := range n {
		if !resetActive[i] {
			t.Fatalf("Reset(timer %d) on active timer returned false", i)
		}
	}
	if err := v.Advance(10 * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	for i := range n {
		if calls[i] != 1 {
			t.Fatalf("timer %d callback calls = %d, want 1", i, calls[i])
		}
	}
	if got := v.Pending(); got != 0 {
		t.Fatalf("Pending = %d, want 0", got)
	}
}
