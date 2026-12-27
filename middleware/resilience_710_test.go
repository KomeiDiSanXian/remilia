package middleware

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type ctxKey710 string

func resilienceEvent710(id string) event.Event {
	return event.Event{
		ID: id, DedupKey: "dedup-" + id, Kind: event.KindGroupMessage, Seq: 1,
		Tenant: "default", Platform: "test", Account: "1", Chat: event.Chat{ID: "g1"},
		Segments: []event.Segment{{Type: event.SegmentText, Text: "/cmd"}},
	}
}

func runWrapped710(mw engine.Middleware, c *engine.Context, h engine.Handler) error {
	return mw(h)(c)
}

type captureEmitter710 struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *captureEmitter710) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func TestTimeoutMiddleware710(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hooks []TimeoutEvent
		mw, err := NewTimeout(50*time.Millisecond, WithTimeoutHook(func(ev TimeoutEvent) {
			hooks = append(hooks, ev)
		}))
		if err != nil {
			t.Fatalf("NewTimeout: %v", err)
		}
		parent := context.WithValue(context.Background(), ctxKey710("k"), "v")
		c := engine.NewContext(parent, resilienceEvent710("timeout"), nil)
		orig := c.Context()
		var deadline time.Time
		var hasDeadline bool
		start := time.Now()
		err = runWrapped710(mw, c, func(c *engine.Context) error {
			deadline, hasDeadline = c.Context().Deadline()
			if c.Context().Value(ctxKey710("k")) != "v" {
				t.Error("derived context lost value")
			}
			<-c.Context().Done()
			return c.Context().Err()
		})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout err = %v", err)
		}
		if elapsed != 50*time.Millisecond {
			t.Fatalf("virtual elapsed = %s, want 50ms", elapsed)
		}
		if !hasDeadline || deadline.IsZero() {
			t.Fatal("handler context has no deadline")
		}
		if c.Context() != orig {
			t.Fatal("original std context not restored")
		}
		if len(hooks) != 1 || hooks[0].Timeout != 50*time.Millisecond || hooks[0].HandlerID != "" {
			t.Fatalf("timeout hooks = %+v", hooks)
		}

		// handler 必须在超时前正常返回：返回 nil / 原始错误，不触发 timeout。
		for _, tc := range []struct {
			name string
			ret  error
		}{{"success", nil}, {"error", errors.New("boom")}} {
			called := 0
			hooks = nil
			err := runWrapped710(mw, c, func(*engine.Context) error {
				called++
				return tc.ret
			})
			if !errors.Is(err, tc.ret) || (tc.ret == nil && err != nil) {
				t.Fatalf("%s err = %v", tc.name, err)
			}
			if called != 1 || len(hooks) != 0 {
				t.Fatalf("%s called=%d hooks=%d", tc.name, called, len(hooks))
			}
			if c.Context() != orig {
				t.Fatalf("%s context not restored", tc.name)
			}
		}
	})
}

func TestTimeoutParentCancellation710(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hookCalled := false
		mw, err := NewTimeout(time.Hour, WithTimeoutHook(func(TimeoutEvent) { hookCalled = true }))
		if err != nil {
			t.Fatalf("NewTimeout: %v", err)
		}
		parent, cancel := context.WithCancel(context.Background())
		c := engine.NewContext(parent, resilienceEvent710("parent-cancel"), nil)
		err = runWrapped710(mw, c, func(c *engine.Context) error {
			cancel()
			<-c.Context().Done()
			return c.Context().Err()
		})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
			t.Fatalf("parent cancel err = %v", err)
		}
		if hookCalled {
			t.Fatal("timeout hook called for parent cancellation")
		}
	})
}

func TestTimeoutValidationAndHookPanic710(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		if _, err := NewTimeout(d); err == nil {
			t.Fatalf("NewTimeout(%s) succeeded", d)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		mw, err := NewTimeout(10*time.Millisecond, WithTimeoutHook(func(TimeoutEvent) { panic("hook boom") }))
		if err != nil {
			t.Fatalf("NewTimeout: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("panic-hook"), nil)
		err = runWrapped710(mw, c, func(c *engine.Context) error {
			<-c.Context().Done()
			return c.Context().Err()
		})
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("panic hook changed error: %v", err)
		}
	})
}

func TestRetrySuccessExhaustionAndBackoff710(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []RetryEvent
		mw, err := NewRetry(RetryConfig{MaxAttempts: 3, BackoffBase: 10 * time.Millisecond, BackoffMax: 100 * time.Millisecond},
			WithRetryHook(func(ev RetryEvent) {
				events = append(events, ev)
			}))
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("retry-ok"), nil)
		var attempts []int
		start := time.Now()
		err = runWrapped710(mw, c, func(c *engine.Context) error {
			attempts = append(attempts, RetryAttempt(c))
			if RetryAttempt(c) < 3 {
				return fmt.Errorf("transient %d", RetryAttempt(c))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("retry success after errors = %v", err)
		}
		if !slices.Equal(attempts, []int{1, 2, 3}) {
			t.Fatalf("attempts = %v", attempts)
		}
		if len(events) != 2 || events[0].Attempt != 1 || events[0].Delay != 10*time.Millisecond ||
			events[1].Attempt != 2 || events[1].Delay != 20*time.Millisecond {
			t.Fatalf("retry events = %+v", events)
		}
		if elapsed := time.Since(start); elapsed != 30*time.Millisecond {
			t.Fatalf("retry virtual elapsed = %s, want 30ms", elapsed)
		}

		// 次数耗尽返回最后一次错误。
		runnerUp := errors.New("permanent")
		runCount := 0
		exhaust, err := NewRetry(RetryConfig{MaxAttempts: 2, BackoffBase: 0})
		if err != nil {
			t.Fatalf("NewRetry exhaust: %v", err)
		}
		err = runWrapped710(exhaust, c, func(*engine.Context) error {
			runCount++
			return fmt.Errorf("wrapped: %w", runnerUp)
		})
		if !errors.Is(err, runnerUp) || runCount != 2 {
			t.Fatalf("exhaust err = %v runs=%d", err, runCount)
		}

		// 非可重试错误立即返回。
		nonRetry := errors.New("bad input")
		calls := 0
		predMW, err := NewRetry(RetryConfig{
			MaxAttempts: 5, BackoffBase: time.Second,
			ShouldRetry: func(err error) bool { return errors.Is(err, runnerUp) },
		})
		if err != nil {
			t.Fatalf("NewRetry predicate: %v", err)
		}
		err = runWrapped710(predMW, c, func(*engine.Context) error {
			calls++
			return nonRetry
		})
		if !errors.Is(err, nonRetry) || calls != 1 {
			t.Fatalf("non-retryable err = %v calls=%d", err, calls)
		}

		// 默认不重试 handler 返回的 context.Canceled。
		calls = 0
		err = runWrapped710(mw, c, func(*engine.Context) error {
			calls++
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("handler canceled = %v calls=%d", err, calls)
		}

		// 预取消 context 不执行 handler。
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		cc := engine.NewContext(canceled, resilienceEvent710("pre-cancel"), nil)
		calls = 0
		err = runWrapped710(mw, cc, func(*engine.Context) error {
			calls++
			return nil
		})
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("pre-canceled err = %v calls=%d", err, calls)
		}
	})
}

func TestRetryCancellationDuringBackoffAndHookPanic710(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hookAttempts []int
		mw, err := NewRetry(RetryConfig{MaxAttempts: 5, BackoffBase: 50 * time.Millisecond},
			WithRetryHook(func(ev RetryEvent) {
				hookAttempts = append(hookAttempts, ev.Attempt)
			}))
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		c := engine.NewContext(ctx, resilienceEvent710("retry-cancel"), nil)
		go func() {
			<-time.After(10 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		calls := 0
		err = runWrapped710(mw, c, func(*engine.Context) error {
			calls++
			return errors.New("transient")
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel during backoff err = %v", err)
		}
		if calls != 1 || !slices.Equal(hookAttempts, []int{1}) {
			t.Fatalf("cancel calls=%d hooks=%v", calls, hookAttempts)
		}
		if elapsed := time.Since(start); elapsed != 10*time.Millisecond {
			t.Fatalf("cancel virtual elapsed = %s, want 10ms", elapsed)
		}

		// hook panic 被隔离，不影响重试与返回值。
		panicMW, err := NewRetry(RetryConfig{MaxAttempts: 2}, WithRetryHook(func(RetryEvent) { panic("retry hook boom") }))
		if err != nil {
			t.Fatalf("NewRetry panic hook: %v", err)
		}
		fresh := engine.NewContext(context.Background(), resilienceEvent710("retry-panic-hook"), nil)
		calls = 0
		err = runWrapped710(panicMW, fresh, func(*engine.Context) error {
			calls++
			if calls == 1 {
				return errors.New("once")
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("panic hook retry err = %v calls=%d", err, calls)
		}
	})
}

func TestRetryValidationAndBackoffCaps710(t *testing.T) {
	bad := []RetryConfig{
		{MaxAttempts: 0},
		{MaxAttempts: -1},
		{MaxAttempts: 1, BackoffBase: -time.Second},
		{MaxAttempts: 1, BackoffMax: -time.Second},
		{MaxAttempts: 1, BackoffBase: 2 * time.Second, BackoffMax: time.Second},
	}
	for _, cfg := range bad {
		if _, err := NewRetry(cfg); err == nil {
			t.Fatalf("NewRetry(%+v) succeeded", cfg)
		}
	}
	if _, err := NewRetry(RetryConfig{MaxAttempts: 1}); err != nil {
		t.Fatalf("minimal NewRetry: %v", err)
	}
	if got := retryBackoff(10*time.Millisecond, 25*time.Millisecond, 1); got != 10*time.Millisecond {
		t.Fatalf("retryBackoff attempt1 = %s", got)
	}
	if got := retryBackoff(10*time.Millisecond, 25*time.Millisecond, 2); got != 20*time.Millisecond {
		t.Fatalf("retryBackoff attempt2 = %s", got)
	}
	if got := retryBackoff(10*time.Millisecond, 25*time.Millisecond, 3); got != 25*time.Millisecond {
		t.Fatalf("retryBackoff cap = %s", got)
	}
	if got := retryBackoff(10*time.Millisecond, 25*time.Millisecond, 1000); got != 25*time.Millisecond {
		t.Fatalf("retryBackoff overflow cap = %s", got)
	}
	if got := retryBackoff(0, time.Second, 1); got != 0 {
		t.Fatalf("retryBackoff zero base = %s", got)
	}
	if got := retryBackoff(10*time.Millisecond, 0, 2); got != 20*time.Millisecond {
		t.Fatalf("retryBackoff no max = %s", got)
	}
}

func TestRetryEffectsBookkeeping710(t *testing.T) {
	emitter := &captureEmitter710{}
	eng := engine.New()
	mw, err := NewRetry(RetryConfig{MaxAttempts: 2})
	if err != nil {
		t.Fatalf("NewRetry: %v", err)
	}
	var attempts []int
	eng.OnCommand(event.KindGroupMessage, "flaky").ID("flaky").Use(mw).Handle(func(c *engine.Context) error {
		attempts = append(attempts, RetryAttempt(c))
		if err := c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("attempt-%d", RetryAttempt(c))}); err != nil {
			return err
		}
		if RetryAttempt(c) == 1 {
			return errors.New("first attempt failed after emit")
		}
		return nil
	})
	ev := resilienceEvent710("evt-retry-effects")
	ev.Segments = []event.Segment{{Type: event.SegmentText, Text: "/flaky"}}
	if err := eng.Process(engine.WithEmitter(context.Background(), emitter), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !slices.Equal(attempts, []int{1, 2}) {
		t.Fatalf("attempts = %v", attempts)
	}
	if len(emitter.effects) != 2 {
		t.Fatalf("effects = %d, want 2 (retry is at-least-once)", len(emitter.effects))
	}
	if emitter.effects[0].ID != "evt-retry-effects/flaky/0" || emitter.effects[1].ID != "evt-retry-effects/flaky/1" {
		t.Fatalf("effect IDs = %q %q", emitter.effects[0].ID, emitter.effects[1].ID)
	}
	if emitter.effects[0].DedupKey == "" || emitter.effects[1].DedupKey == "" ||
		emitter.effects[0].DedupKey == emitter.effects[1].DedupKey {
		t.Fatalf("effect dedup keys = %q %q", emitter.effects[0].DedupKey, emitter.effects[1].DedupKey)
	}
}

type fakeClock710 struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock710() *fakeClock710 {
	return &fakeClock710{now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock710) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock710) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func circuitConfig710() CircuitBreakerConfig {
	return CircuitBreakerConfig{
		FailureThreshold:    2,
		SuccessThreshold:    2,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 2,
		HalfOpenTimeout:     30 * time.Second,
	}
}

func TestCircuitBreakerTransitions710(t *testing.T) {
	clock := newFakeClock710()
	var transitions []CircuitStateChange
	var rejects []CircuitRejectEvent
	cb, err := NewCircuitBreaker(circuitConfig710(),
		WithCircuitClock(clock.Now),
		WithCircuitHooks(CircuitHooks{
			OnStateChange: func(ch CircuitStateChange) {
				transitions = append(transitions, ch)
			},
			OnReject: func(ev CircuitRejectEvent) {
				rejects = append(rejects, ev)
			},
		}))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	mw := cb.Middleware()
	run := func(err error) error {
		return runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710("cb"), nil), func(*engine.Context) error {
			return err
		})
	}
	boom := errors.New("down")

	if cb.State() != CircuitClosed {
		t.Fatalf("initial state = %s", cb.State())
	}
	if err := run(nil); err != nil {
		t.Fatalf("closed success: %v", err)
	}
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("first failure returned: %v", err)
	}
	if cb.State() != CircuitClosed || cb.Snapshot().Failures != 1 {
		t.Fatalf("after 1 failure state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	// 成功会清零连续失败计数，因此需要再连续失败两次才开路。
	if err := run(nil); err != nil {
		t.Fatalf("reset success: %v", err)
	}
	if cb.Snapshot().Failures != 0 {
		t.Fatalf("failures after success = %d", cb.Snapshot().Failures)
	}
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("failure 1: %v", err)
	}
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("failure 2: %v", err)
	}
	if cb.State() != CircuitOpen || cb.Snapshot().Failures < 2 {
		t.Fatalf("after threshold state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	if len(transitions) != 1 || transitions[0].From != CircuitClosed || transitions[0].To != CircuitOpen {
		t.Fatalf("transitions = %+v", transitions)
	}

	// Open 拒绝且 handler 不执行，返回 typed error + RetryAfter。
	called := false
	err = runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710("cb-reject"), nil), func(*engine.Context) error {
		called = true
		return nil
	})
	var openErr *CircuitOpenError
	if !called == false || !errors.Is(err, ErrCircuitOpen) || !errors.As(err, &openErr) ||
		openErr.State != CircuitOpen || openErr.RetryAfter != 10*time.Second {
		t.Fatalf("open reject err=%v called=%v as=%+v", err, called, openErr)
	}
	if len(rejects) != 1 || rejects[0].State != CircuitOpen || rejects[0].RetryAfter != 10*time.Second {
		t.Fatalf("rejects = %+v", rejects)
	}

	// 到达 ResetTimeout 后进入 HalfOpen；需要两次成功才关闭。
	clock.Advance(10 * time.Second)
	if err := run(nil); err != nil {
		t.Fatalf("half-open probe 1: %v", err)
	}
	if cb.State() != CircuitHalfOpen || cb.Snapshot().Successes != 1 {
		t.Fatalf("after probe1 state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	if err := run(nil); err != nil {
		t.Fatalf("half-open probe 2: %v", err)
	}
	if cb.State() != CircuitClosed || cb.Snapshot().Failures != 0 || cb.Snapshot().Successes != 0 {
		t.Fatalf("after close state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	wantTransitions := []CircuitStateChange{
		{From: CircuitClosed, To: CircuitOpen},
		{From: CircuitOpen, To: CircuitHalfOpen},
		{From: CircuitHalfOpen, To: CircuitClosed},
	}
	if len(transitions) != len(wantTransitions) {
		t.Fatalf("transitions = %+v", transitions)
	}
	for i, want := range wantTransitions {
		if transitions[i].From != want.From || transitions[i].To != want.To || transitions[i].At.IsZero() {
			t.Fatalf("transition[%d] = %+v, want %+v", i, transitions[i], want)
		}
	}
	if !transitions[2].At.Equal(clock.Now()) {
		t.Fatalf("close transition At = %v, want %v", transitions[2].At, clock.Now())
	}

	// HalfOpen 探测失败立即重新 Open。
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("reopen failure1: %v", err)
	}
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("reopen failure2: %v", err)
	}
	clock.Advance(10 * time.Second)
	if err := run(boom); !errors.Is(err, boom) {
		t.Fatalf("half-open failed probe: %v", err)
	}
	if cb.State() != CircuitOpen {
		t.Fatalf("half-open failure state = %s", cb.State())
	}
	if got := transitions[len(transitions)-1]; got.From != CircuitHalfOpen || got.To != CircuitOpen {
		t.Fatalf("last transition = %+v", got)
	}
}

func TestCircuitBreakerHalfOpenTimeoutAndCancel710(t *testing.T) {
	clock := newFakeClock710()
	cfg := CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 2, ResetTimeout: 10 * time.Second,
		HalfOpenMaxRequests: 1, HalfOpenTimeout: 5 * time.Second,
	}
	var transitions []CircuitStateChange
	cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitHooks(CircuitHooks{
		OnStateChange: func(ch CircuitStateChange) { transitions = append(transitions, ch) },
	}))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	mw := cb.Middleware()
	run := func(ret error) error {
		return runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710("cb-timeout"), nil), func(*engine.Context) error {
			return ret
		})
	}
	if err := run(errors.New("trip")); err == nil || err.Error() != "trip" {
		t.Fatalf("trip: %v", err)
	}
	clock.Advance(10 * time.Second)
	// 第一次探测成功但未达到 SuccessThreshold=2，保持 HalfOpen。
	if err := run(nil); err != nil {
		t.Fatalf("probe1: %v", err)
	}
	if cb.State() != CircuitHalfOpen {
		t.Fatalf("state after probe1 = %s", cb.State())
	}
	// 超过 HalfOpenTimeout 后必须重新 Open 并拒绝。
	clock.Advance(5 * time.Second)
	err = run(nil)
	if !errors.Is(err, ErrCircuitOpen) || cb.State() != CircuitOpen {
		t.Fatalf("half-open timeout err=%v state=%s", err, cb.State())
	}
	if got := transitions[len(transitions)-1]; got.From != CircuitHalfOpen || got.To != CircuitOpen {
		t.Fatalf("half-open timeout transition = %+v", got)
	}

	// HalfOpen 探测取消（context.Canceled 非失败）会释放探测槽。
	clock.Advance(10 * time.Second)
	if err := run(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe err = %v", err)
	}
	if cb.State() != CircuitHalfOpen || cb.Snapshot().HalfOpenInFlight != 0 {
		t.Fatalf("after canceled probe state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	if err := run(nil); err != nil {
		t.Fatalf("probe after canceled: %v", err)
	}
	if err := run(nil); err != nil {
		t.Fatalf("second probe: %v", err)
	}
	if cb.State() != CircuitClosed {
		t.Fatalf("state after 2 successes = %s", cb.State())
	}
}

func TestCircuitBreakerHalfOpenBoundedConcurrentProbes710(t *testing.T) {
	clock := newFakeClock710()
	cfg := CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 2, ResetTimeout: 10 * time.Second,
		HalfOpenMaxRequests: 2, HalfOpenTimeout: 30 * time.Second,
	}
	cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	mw := cb.Middleware()
	// 先打开熔断。
	if err := runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710("cb-open"), nil), func(*engine.Context) error {
		return errors.New("down")
	}); err == nil || err.Error() != "down" {
		t.Fatalf("open: %v", err)
	}
	clock.Advance(10 * time.Second)

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	blocking := func(c *engine.Context) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	results := make(chan error, 3)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710(fmt.Sprintf("probe-%d", i)), nil), blocking)
		}(i)
	}
	for range 2 {
		<-entered
	}
	// 两个槽位都被占用时第三个探测必须立即拒绝，不进入 handler。
	thirdErr := runWrapped710(mw, engine.NewContext(context.Background(), resilienceEvent710("probe-third"), nil), func(*engine.Context) error {
		t.Error("handler ran over half-open limit")
		return nil
	})
	if !errors.Is(thirdErr, ErrCircuitOpen) {
		t.Fatalf("third probe err = %v", thirdErr)
	}
	close(release)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("allowed probe err = %v", err)
		}
	}
	if cb.State() != CircuitClosed {
		t.Fatalf("state after successful probes = %s", cb.State())
	}
}

func TestCircuitBreakerPersistenceAndValidation710(t *testing.T) {
	clock := newFakeClock710()
	base := state.NewMemory()
	storeA := state.Scoped(base, "tenant/account-a")
	storeB := state.Scoped(base, "tenant/account-b")
	persisterA := StateCircuitPersister{Store: storeA, Namespace: "circuit", Key: "plugin/handler"}
	persisterB := StateCircuitPersister{Store: storeB, Namespace: "circuit", Key: "plugin/handler"}
	cfg := CircuitBreakerConfig{
		FailureThreshold: 2, SuccessThreshold: 1, ResetTimeout: time.Hour,
		HalfOpenMaxRequests: 1,
	}
	mwErr := func(cb *CircuitBreaker) error {
		return runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("persist"), nil), func(*engine.Context) error {
			return errors.New("down")
		})
	}
	cb1, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persisterA))
	if err != nil {
		t.Fatalf("cb1: %v", err)
	}
	if err := mwErr(cb1); err == nil || err.Error() != "down" {
		t.Fatalf("cb1 failure: %v", err)
	}
	if cb1.State() != CircuitClosed || cb1.Snapshot().Failures != 1 {
		t.Fatalf("cb1 snap = %+v", cb1.Snapshot())
	}
	// 模拟重启：新实例从持久化恢复失败计数，第二击开路。
	cb2, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persisterA))
	if err != nil {
		t.Fatalf("cb2: %v", err)
	}
	if cb2.Snapshot().Failures != 1 || cb2.State() != CircuitClosed {
		t.Fatalf("cb2 restored = %+v", cb2.Snapshot())
	}
	if err := mwErr(cb2); err == nil || err.Error() != "down" {
		t.Fatalf("cb2 failure: %v", err)
	}
	if cb2.State() != CircuitOpen {
		t.Fatalf("cb2 state = %s", cb2.State())
	}
	cb3, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persisterA))
	if err != nil {
		t.Fatalf("cb3: %v", err)
	}
	if cb3.State() != CircuitOpen {
		t.Fatalf("cb3 restored state = %s", cb3.State())
	}
	if err := runWrapped710(cb3.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("persist-reject"), nil), func(*engine.Context) error { return nil }); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("cb3 reject = %v", err)
	}
	// 账号作用域隔离：account B 不共享 account A 的状态。
	cbB, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persisterB))
	if err != nil {
		t.Fatalf("cbB: %v", err)
	}
	if cbB.Snapshot().Failures != 0 || cbB.State() != CircuitClosed {
		t.Fatalf("cbB leaked account A state: %+v", cbB.Snapshot())
	}
}

type failingPersister710 struct {
	saves    int
	lastData []byte
}

func (p *failingPersister710) Load(context.Context) ([]byte, error) {
	return nil, ErrCircuitStateNotFound
}

func (p *failingPersister710) Save(_ context.Context, data []byte) error {
	p.saves++
	p.lastData = append([]byte(nil), data...)
	return errors.New("disk full")
}

func TestCircuitBreakerPersistFailureAndCorruptState710(t *testing.T) {
	cfg := CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Minute,
		HalfOpenMaxRequests: 1,
	}
	var persistErrs []error
	failing := &failingPersister710{}
	cb, err := NewCircuitBreaker(cfg, WithCircuitStatePersister(failing), WithCircuitHooks(CircuitHooks{
		OnPersistError: func(err error) { persistErrs = append(persistErrs, err) },
	}))
	if err != nil {
		t.Fatalf("NewCircuitBreaker with failing save: %v", err)
	}
	handlerErr := errors.New("handler boom")
	err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("persist-fail"), nil), func(*engine.Context) error {
		return handlerErr
	})
	if !errors.Is(err, handlerErr) {
		t.Fatalf("save failure changed handler error: %v", err)
	}
	if cb.State() != CircuitOpen {
		t.Fatalf("in-memory state after save failure = %s", cb.State())
	}
	if len(persistErrs) == 0 || failing.saves == 0 {
		t.Fatalf("persist hooks=%v saves=%d", persistErrs, failing.saves)
	}
	var persisted CircuitBreakerSnapshot
	if err := jsonx.Unmarshal(failing.lastData, &persisted); err != nil {
		t.Fatalf("persisted data invalid JSON: %v (%s)", err, failing.lastData)
	}
	if persisted.Version != CircuitStateVersion || persisted.State != CircuitOpen {
		t.Fatalf("persisted snapshot = %+v", persisted)
	}

	// 损坏/未来版本状态 fail-closed，拒绝构造。
	base := state.NewMemory()
	store := state.Scoped(base, "account")
	persister := StateCircuitPersister{Store: store, Namespace: "circuit", Key: "k"}
	for name, raw := range map[string]string{
		"empty":           "",
		"corrupt":         "{bad json",
		"future":          `{"version":99,"state":"closed"}`,
		"version":         `{"version":0,"state":"closed"}`,
		"badstate":        `{"version":1,"state":"weird"}`,
		"open-no-failure": `{"version":1,"state":"open"}`,
		"half-no-start":   `{"version":1,"state":"half-open"}`,
		"negative":        `{"version":1,"state":"closed","failures":-1}`,
	} {
		if err := store.Put(context.Background(), "circuit", "k", []byte(raw)); err != nil {
			t.Fatalf("Put %s: %v", name, err)
		}
		if _, err := NewCircuitBreaker(cfg, WithCircuitStatePersister(persister)); err == nil {
			t.Fatalf("corrupt state %q accepted", name)
		}
	}
	if _, err := NewCircuitBreaker(cfg, WithCircuitStatePersister(StateCircuitPersister{})); err == nil {
		t.Fatal("invalid persister accepted")
	}
	LoadErrCB, err := NewCircuitBreaker(cfg, WithCircuitStatePersister(errorLoadPersister710{err: errors.New("store offline")}))
	if err == nil || LoadErrCB != nil || !strings.Contains(err.Error(), "store offline") {
		t.Fatalf("load error = %v cb=%v", err, LoadErrCB)
	}
}

type errorLoadPersister710 struct{ err error }

func (p errorLoadPersister710) Load(context.Context) ([]byte, error) { return nil, p.err }
func (p errorLoadPersister710) Save(context.Context, []byte) error   { return nil }

func TestCircuitBreakerHookPanicAndCustomFailure710(t *testing.T) {
	cfg := CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Second,
		HalfOpenMaxRequests: 1,
	}
	cb, err := NewCircuitBreaker(cfg, WithCircuitHooks(CircuitHooks{
		OnStateChange: func(CircuitStateChange) { panic("state hook") },
		OnReject:      func(CircuitRejectEvent) { panic("reject hook") },
	}))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	boom := errors.New("boom")
	if err := runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("hook"), nil), func(*engine.Context) error {
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("panic state hook changed handler error: %v", err)
	}
	if cb.State() != CircuitOpen {
		t.Fatalf("state after panic hook = %s", cb.State())
	}
	if err := runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("hook-reject"), nil), func(*engine.Context) error { return nil }); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("panic reject hook changed error: %v", err)
	}

	// 自定义 IsFailure：只有指定错误计入失败。
	selectiveErr := errors.New("selective")
	selective, err := NewCircuitBreaker(CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Second, HalfOpenMaxRequests: 1,
		IsFailure: func(err error) bool { return errors.Is(err, selectiveErr) },
	})
	if err != nil {
		t.Fatalf("selective breaker: %v", err)
	}
	other := errors.New("non-trip")
	if err := runWrapped710(selective.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("selective"), nil), func(*engine.Context) error {
		return other
	}); !errors.Is(err, other) {
		t.Fatalf("non-trip error changed: %v", err)
	}
	if selective.State() != CircuitClosed {
		t.Fatalf("non-trip error opened breaker: %s", selective.State())
	}
	if err := runWrapped710(selective.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("selective-trip"), nil), func(*engine.Context) error {
		return selectiveErr
	}); !errors.Is(err, selectiveErr) {
		t.Fatalf("trip error changed: %v", err)
	}
	if selective.State() != CircuitOpen {
		t.Fatalf("trip error did not open: %s", selective.State())
	}
}

func TestCircuitBreakerValidation710(t *testing.T) {
	bad := []CircuitBreakerConfig{
		{},
		{FailureThreshold: 1},
		{FailureThreshold: 1, SuccessThreshold: 1},
		{FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Second},
		{FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Second, HalfOpenMaxRequests: 1, HalfOpenTimeout: -time.Second},
		{FailureThreshold: -1, SuccessThreshold: 1, ResetTimeout: time.Second, HalfOpenMaxRequests: 1},
	}
	for _, cfg := range bad {
		if _, err := NewCircuitBreaker(cfg); err == nil {
			t.Fatalf("NewCircuitBreaker(%+v) succeeded", cfg)
		}
	}
	if _, err := NewCircuitBreaker(CircuitBreakerConfig{
		FailureThreshold: 1, SuccessThreshold: 1, ResetTimeout: time.Second, HalfOpenMaxRequests: 1,
	}); err != nil {
		t.Fatalf("minimal circuit breaker: %v", err)
	}
}
