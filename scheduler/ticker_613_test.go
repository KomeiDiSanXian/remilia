package scheduler

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type recordedTicker struct {
	period  time.Duration
	ch      chan time.Time
	stopped atomic.Bool
	once    sync.Once
}

func (t *recordedTicker) stop() {
	t.once.Do(func() { t.stopped.Store(true) })
}

type recordingTickSource struct {
	mu      sync.Mutex
	tickers []*recordedTicker
}

func (s *recordingTickSource) newTicker(d time.Duration) (<-chan time.Time, func()) {
	t := &recordedTicker{period: d, ch: make(chan time.Time, 16)}
	s.mu.Lock()
	s.tickers = append(s.tickers, t)
	s.mu.Unlock()
	return t.ch, t.stop
}

func (s *recordingTickSource) all() []*recordedTicker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*recordedTicker(nil), s.tickers...)
}

func (s *recordingTickSource) active() []*recordedTicker {
	out := make([]*recordedTicker, 0, 1)
	for _, t := range s.all() {
		if !t.stopped.Load() {
			out = append(out, t)
		}
	}
	return out
}

func onlyActiveTicker(t *testing.T, src *recordingTickSource, want time.Duration) *recordedTicker {
	t.Helper()
	active := src.active()
	if len(active) != 1 {
		t.Fatalf("active tickers = %d, want 1", len(active))
	}
	if active[0].period != want {
		t.Fatalf("active ticker period = %s, want %s", active[0].period, want)
	}
	return active[0]
}

// 回归 #613：Start 后迟到的短周期任务必须触发 ticker 重建；移除任务后周期
// 拉长；AddCron 后切换到 250ms；Stop/Start 循环不泄漏 ticker。
func TestSchedulerLateJobReschedulesTicker613(t *testing.T) {
	// #729：使用手动 ticker 源与注入时钟，在 synctest 气泡内验证迟到任务重建 ticker。
	synctest.Test(t, func(t *testing.T) {
		clock := newFakeClock(at(0, 0, 0))
		src := &recordingTickSource{}
		s := New(WithClock(clock.Now), withTickSource(src.newTicker))
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer stopScheduler(t, s)
		initial := onlyActiveTicker(t, src, time.Second)

		ran := make(chan struct{}, 4)
		if err := s.Every("fast", 10*time.Millisecond, func(context.Context) error {
			ran <- struct{}{}
			return nil
		}); err != nil {
			t.Fatalf("Every fast: %v", err)
		}
		fastTicker := onlyActiveTicker(t, src, 10*time.Millisecond)
		if !initial.stopped.Load() {
			t.Fatal("initial 1s ticker was not stopped after reschedule")
		}
		if fastTicker == initial {
			t.Fatal("ticker was not recreated for 10ms job")
		}

		// 驱动新 ticker：clock 推进到任务到期时间，任务应按新周期触发。
		clock.Set(at(0, 0, 0).Add(10 * time.Millisecond))
		fastTicker.ch <- clock.Now()
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatal("late fast job did not run on rescheduled ticker (deadlock guard)")
		}
		s.jobsWG.Wait()

		// 移除最快的任务后周期拉长回 1s（无活动短任务），旧 ticker 被停止。
		s.Remove("fast")
		onlyActiveTicker(t, src, time.Second)
		if !fastTicker.stopped.Load() {
			t.Fatal("fast ticker was not stopped after removal")
		}

		// 迟到注册的 cron 任务使用 250ms 轮询。
		if err := s.AddCron("cron", "* * * * *", func(context.Context) error { return nil }); err != nil {
			t.Fatalf("AddCron: %v", err)
		}
		cronTicker := onlyActiveTicker(t, src, 250*time.Millisecond)

		stopScheduler(t, s)
		if active := src.active(); len(active) != 0 {
			t.Fatalf("active tickers after Stop = %d, want 0", len(active))
		}
		if !cronTicker.stopped.Load() {
			t.Fatal("cron ticker not stopped by Stop")
		}

		// Stop 后再次 Start：重新登记 ticker，再次 Stop 仍无泄漏。
		if err := s.Start(); err != nil {
			t.Fatalf("second Start: %v", err)
		}
		second := onlyActiveTicker(t, src, 250*time.Millisecond)
		if second == cronTicker {
			t.Fatal("second Start reused stopped ticker")
		}
		stopScheduler(t, s)
		if active := src.active(); len(active) != 0 {
			t.Fatalf("active tickers after second Stop = %d, want 0", len(active))
		}
	})
}

// 回归 #613：最小周期地板、无效注册不改 ticker、较慢任务不触发无意义重建。
func TestSchedulerTickerFloorInvalidRegistrationAndLengthening613(t *testing.T) {
	clock := newFakeClock(at(0, 0, 0))
	src := &recordingTickSource{}
	s := New(WithClock(clock.Now), withTickSource(src.newTicker))
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stopScheduler(t, s)
	onlyActiveTicker(t, src, time.Second)

	if err := s.Every("tiny", time.Millisecond, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Every tiny: %v", err)
	}
	tiny := onlyActiveTicker(t, src, 10*time.Millisecond)
	countAfterTiny := len(src.all())

	// 非法 cron/interval 不创建或替换 ticker。
	if err := s.AddCron("bad-cron", "not a cron", func(context.Context) error { return nil }); err == nil {
		t.Fatal("invalid cron accepted")
	}
	if err := s.Every("bad-interval", 0, func(context.Context) error { return nil }); err == nil {
		t.Fatal("zero interval accepted")
	}
	if err := s.Every("too-long", 0, func(context.Context) error { return nil }); err == nil {
		t.Fatal("invalid interval accepted")
	}
	if len(src.all()) != countAfterTiny {
		t.Fatalf("invalid registration recreated ticker: before=%d after=%d", countAfterTiny, len(src.all()))
	}
	onlyActiveTicker(t, src, 10*time.Millisecond)

	// 添加更慢任务不改变当前最短周期，也不重建 ticker。
	if err := s.Every("slow", time.Hour, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Every slow: %v", err)
	}
	if len(src.all()) != countAfterTiny {
		t.Fatalf("slower job recreated ticker: before=%d after=%d", countAfterTiny, len(src.all()))
	}
	if active := src.active(); len(active) != 1 || active[0] != tiny {
		t.Fatal("active ticker changed for slower job")
	}

	// 移除短任务后仅剩 1h 任务 -> 周期拉长到默认 1s。
	s.Remove("tiny")
	slow := onlyActiveTicker(t, src, time.Second)
	if !tiny.stopped.Load() {
		t.Fatal("short ticker not stopped after removing shortest job")
	}
	if slow == tiny {
		t.Fatal("ticker not recreated when lengthening")
	}
}

// 回归 #613：durable scheduler 在 Start 后迟到注册的短任务同样触发 ticker 更新，
// 且重启/持久化加载后的任务按配置周期启动。
func TestSchedulerDurableLateRegistrationReschedulesTicker613(t *testing.T) {
	store := state.NewMemory()
	clock := newFakeClock(at(0, 0, 0))
	src := &recordingTickSource{}
	s := New(WithClock(clock.Now), WithState(store), withTickSource(src.newTicker))
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	onlyActiveTicker(t, src, time.Second)
	fn := func(context.Context) error { return nil }
	if err := s.Every("durable-fast", 20*time.Millisecond, fn); err != nil {
		t.Fatalf("Every durable-fast: %v", err)
	}
	onlyActiveTicker(t, src, 10*time.Millisecond) // 20ms/4=5ms -> floor 10ms
	stopScheduler(t, s)
	if active := src.active(); len(active) != 0 {
		t.Fatalf("active tickers after durable Stop = %d", len(active))
	}

	// 重启后（新 scheduler 共享 state）Start 先加载 orphan，迟到重新注册回调
	// 必须激活任务并重建 ticker。
	src2 := &recordingTickSource{}
	s2 := New(WithClock(clock.Now), WithState(store), withTickSource(src2.newTicker))
	if err := s2.Start(); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	defer stopScheduler(t, s2)
	onlyActiveTicker(t, src2, time.Second)
	if err := s2.Every("durable-fast", 20*time.Millisecond, fn); err != nil {
		t.Fatalf("re-register durable-fast: %v", err)
	}
	onlyActiveTicker(t, src2, 10*time.Millisecond)
}

// 回归 #613：并发注册/移除/Stop 安全且不遗留活动 ticker。
func TestSchedulerConcurrentLateRegistrationAndStop613(t *testing.T) {
	clock := newFakeClock(at(0, 0, 0))
	src := &recordingTickSource{}
	s := New(WithClock(clock.Now), withTickSource(src.newTicker))
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			<-start
			for j := range 16 {
				name := fmt.Sprintf("concurrent-%d-%d", w, j)
				_ = s.Every(name, time.Duration(10+(j%4)*5)*time.Millisecond, func(context.Context) error { return nil })
				s.Remove(name)
			}
		})
	}
	close(start)
	wg.Wait()
	onlyActiveTicker(t, src, time.Second)
	stopScheduler(t, s)
	if active := src.active(); len(active) != 0 {
		t.Fatalf("active tickers after concurrent Stop = %d, want 0", len(active))
	}
}
