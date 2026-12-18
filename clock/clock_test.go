package clock

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSeededRandomIsReproducibleAndSeedSensitive(t *testing.T) {
	first := NewSeededRandom(42)
	second := NewSeededRandom(42)
	other := NewSeededRandom(43)
	for i := range 32 {
		a, b := first.Uint64(), second.Uint64()
		if a != b {
			t.Fatalf("same seed diverged at sample %d: %d != %d", i, a, b)
		}
		if i == 0 && a == other.Uint64() {
			t.Fatal("different seeds produced identical first sample")
		}
	}
}

func TestSeededRandomIntNFloatAndReadAreBoundedAndReproducible(t *testing.T) {
	a := NewSeededRandom(7)
	b := NewSeededRandom(7)
	for range 100 {
		if got := a.IntN(6); got != b.IntN(6) || got < 0 || got >= 6 {
			t.Fatalf("IntN mismatch/out of range: %d", got)
		}
		if got := a.Float64(); got != b.Float64() || got < 0 || got >= 1 {
			t.Fatalf("Float64 mismatch/out of range: %v", got)
		}
	}
	if got := a.IntN(0); got != 0 {
		t.Fatalf("IntN(0) = %d, want 0", got)
	}
	if got := a.IntN(-3); got != 0 {
		t.Fatalf("IntN(-3) = %d, want 0", got)
	}
	bufA := make([]byte, 37)
	bufB := make([]byte, 37)
	nA, errA := a.Read(bufA)
	nB, errB := b.Read(bufB)
	if errA != nil || errB != nil || nA != len(bufA) || nB != len(bufB) {
		t.Fatalf("Read = (%d,%v)/(%d,%v)", nA, errA, nB, errB)
	}
	for i := range bufA {
		if bufA[i] != bufB[i] {
			t.Fatalf("Read sample %d differ: %x != %x", i, bufA[i], bufB[i])
		}
	}
}

func TestSeededRandomConcurrentUseIsSafe(t *testing.T) {
	r := NewSeededRandom(99)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				_ = r.IntN(1000)
				_ = r.Float64()
				_ = r.Uint64()
				buf := make([]byte, 5)
				if n, err := r.Read(buf); err != nil || n != len(buf) {
					t.Errorf("Read = (%d,%v)", n, err)
				}
			}
		})
	}
	wg.Wait()
}

func TestSeededIDGeneratorIsReproducibleAndUnique(t *testing.T) {
	a := NewSeededIDGenerator(11)
	b := NewSeededIDGenerator(11)
	seen := make(map[string]bool)
	for i := range 100 {
		idA := a.NewID("evt")
		idB := b.NewID("evt")
		if idA != idB {
			t.Fatalf("sample %d: %q != %q", i, idA, idB)
		}
		if idA == "" || seen[idA] {
			t.Fatalf("sample %d: empty or duplicate id %q", i, idA)
		}
		seen[idA] = true
	}
	if got := a.NewID(""); got == "" {
		t.Fatal("empty prefix returned empty id")
	}
	other := NewSeededIDGenerator(12)
	if other.NewID("evt") == NewSeededIDGenerator(11).NewID("evt") {
		t.Fatal("different seed produced same ID")
	}
}

func TestSeededIDGeneratorConcurrentUnique(t *testing.T) {
	g := NewSeededIDGenerator(123)
	const workers, perWorker = 8, 100
	results := make(chan string, workers*perWorker)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range perWorker {
				results <- g.NewID("c")
			}
		})
	}
	wg.Wait()
	close(results)
	seen := make(map[string]bool, workers*perWorker)
	for id := range results {
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("ids = %d, want %d", len(seen), workers*perWorker)
	}
}

func TestRealDefaultsProduceUsableValues(t *testing.T) {
	src := Normalize(Source{})
	if src.Clock == nil || src.Random == nil || src.IDGenerator == nil {
		t.Fatalf("Normalize left nil: %+v", src)
	}
	if src.Now().IsZero() {
		t.Fatal("default clock returned zero time")
	}
	if id := src.NewID("p"); len(id) <= len("p-") {
		t.Fatalf("default id = %q", id)
	}
	if v := src.IntN(10); v < 0 || v >= 10 {
		t.Fatalf("default IntN out of range: %d", v)
	}
	if f := src.Float64(); f < 0 || f >= 1 {
		t.Fatalf("default Float64 out of range: %v", f)
	}
	zero := Source{}
	if zero.Now().IsZero() || zero.NewID("") == "" || zero.IntN(1) != 0 || zero.Float64() < 0 {
		t.Fatal("zero Source fallback failed")
	}
	if Func(nil).Now().IsZero() {
		t.Fatal("nil clock.Func returned zero time")
	}
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := (Func(func() time.Time { return fixed })).Now(); !got.Equal(fixed) {
		t.Fatalf("Func.Now = %v, want %v", got, fixed)
	}
	if (System{}).Now().IsZero() {
		t.Fatal("System.Now returned zero")
	}
	if Real().Now().IsZero() {
		t.Fatal("Real().Now returned zero")
	}
	det := Deterministic(5)
	if det.Random == nil || det.IDGenerator == nil || det.Clock == nil {
		t.Fatalf("Deterministic left nil: %+v", det)
	}
}

func TestVirtualAdvanceFiresInDeterministicOrder(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	var order []string
	done := make(chan struct{})
	var fired int
	record := func(name string) {
		order = append(order, name)
		fired++
		if fired == 4 {
			close(done)
		}
	}
	v.AfterFunc(2*time.Second, func() { record("b2") })
	v.AfterFunc(time.Second, func() { record("a1") })
	v.AfterFunc(time.Second, func() { record("a1-second") })
	v.AfterFunc(3*time.Second, func() { record("c3") })

	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance(1s): %v", err)
	}
	if got := v.Now(); !got.Equal(start.Add(time.Second)) {
		t.Fatalf("now = %v, want %v", got, start.Add(time.Second))
	}
	if len(order) != 2 || order[0] != "a1" || order[1] != "a1-second" {
		t.Fatalf("after 1s order = %v", order)
	}
	if err := v.Advance(time.Hour); err != nil {
		t.Fatalf("Advance(1h): %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatalf("not all callbacks fired: %v", order)
	}
	want := []string{"a1", "a1-second", "b2", "c3"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
	if v.Pending() != 0 {
		t.Fatalf("pending = %d, want 0", v.Pending())
	}
}

func TestVirtualTimerBoundariesAndErrors(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	if err := v.Advance(-time.Second); !errors.Is(err, ErrNegativeAdvance) {
		t.Fatalf("Advance(-1s) error = %v, want ErrNegativeAdvance", err)
	}
	if err := v.AdvanceTo(start.Add(-time.Nanosecond)); !errors.Is(err, ErrClockBackward) {
		t.Fatalf("AdvanceTo(back) error = %v, want ErrClockBackward", err)
	}

	zero := v.NewTimer(0)
	boundary := v.NewTimer(time.Second)
	stopped := v.NewTimer(time.Second)
	if !stopped.Stop() {
		t.Fatal("Stop on active timer returned false")
	}
	if stopped.Stop() {
		t.Fatal("Stop on stopped timer returned true")
	}
	if err := v.Advance(0); err != nil {
		t.Fatalf("Advance(0): %v", err)
	}
	select {
	case got := <-zero.Chan():
		if !got.Equal(start) {
			t.Fatalf("zero timer at %v, want %v", got, start)
		}
	default:
		t.Fatal("zero-duration timer did not fire on Advance(0)")
	}
	select {
	case <-boundary.Chan():
		t.Fatal("boundary timer fired before deadline")
	default:
	}
	if err := v.AdvanceTo(start.Add(time.Second)); err != nil {
		t.Fatalf("AdvanceTo(boundary): %v", err)
	}
	select {
	case got := <-boundary.Chan():
		if !got.Equal(start.Add(time.Second)) {
			t.Fatalf("boundary timer at %v", got)
		}
	default:
		t.Fatal("boundary timer did not fire at exact deadline")
	}
	// 通道只有一个值；再次推进不会重复触发。
	if err := v.Advance(time.Hour); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if v.Pending() != 0 {
		t.Fatalf("pending = %d, want 0", v.Pending())
	}

	// Reset 重新计算 deadline，旧触发点不再生效。
	tm := v.NewTimer(time.Second)
	if !tm.Reset(2 * time.Second) {
		t.Fatal("Reset active timer returned false")
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case <-tm.Chan():
		t.Fatal("reset timer fired at old deadline")
	default:
	}
	if err := v.Advance(time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case <-tm.Chan():
	default:
		t.Fatal("reset timer did not fire at new deadline")
	}
}

func TestVirtualTickerCoalescesAndStops(t *testing.T) {
	v := NewVirtual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ticker := v.NewTicker(10 * time.Second)
	if got := v.Pending(); got != 1 {
		t.Fatalf("pending = %d, want 1", got)
	}
	// 跨过 5 个周期：接收者尚未读取时只保留一个 tick，但下一次 tick 对齐边界。
	if err := v.Advance(55 * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case got := <-ticker.Chan():
		if !got.Equal(time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)) {
			t.Fatalf("tick = %v, want first deadline", got)
		}
	default:
		t.Fatal("ticker did not emit pending tick")
	}
	select {
	case <-ticker.Chan():
		t.Fatal("ticker emitted duplicate tick in one Advance")
	default:
	}
	if err := v.Advance(5 * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case got := <-ticker.Chan():
		if !got.Equal(time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)) {
			t.Fatalf("next tick = %v, want aligned boundary", got)
		}
	default:
		t.Fatal("ticker missed aligned boundary tick")
	}
	ticker.Stop()
	if got := v.Pending(); got != 0 {
		t.Fatalf("pending after stop = %d", got)
	}
	if err := v.Advance(time.Hour); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	select {
	case <-ticker.Chan():
		t.Fatal("stopped ticker fired")
	default:
	}
}

func TestVirtualConcurrentTimersWithoutSleep(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := NewVirtual(start)
	const n = 16
	results := make([]time.Time, n)
	var wg sync.WaitGroup
	ready := make(chan struct{}, n)
	for i := range n {
		wg.Go(func() {
			ch := v.After(time.Duration(i+1) * time.Second)
			ready <- struct{}{}
			results[i] = <-ch
		})
	}
	for range n {
		<-ready
	}
	if err := v.Advance(time.Duration(n) * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	wg.Wait()
	for i, got := range results {
		want := start.Add(time.Duration(i+1) * time.Second)
		if !got.Equal(want) {
			t.Fatalf("timer %d fired at %v, want %v", i, got, want)
		}
	}
	if v.Pending() != 0 {
		t.Fatalf("pending = %d", v.Pending())
	}
}

func TestVirtualAfterFuncStopPreventsCallback(t *testing.T) {
	v := NewVirtual(time.Unix(0, 0))
	called := false
	tm := v.AfterFunc(time.Second, func() { called = true })
	if !tm.Stop() {
		t.Fatal("Stop returned false")
	}
	if err := v.Advance(2 * time.Second); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if called {
		t.Fatal("stopped AfterFunc callback executed")
	}
	if v.Pending() != 0 {
		t.Fatalf("pending = %d", v.Pending())
	}
}
