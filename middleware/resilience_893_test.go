package middleware

// #893 回归测试：覆盖持久化半开 CircuitBreaker 重启恢复、handler panic 的
// 失败/在途记账，以及 RetryAttempt 扩展在 Retry 中间件退出后的恢复与删除。

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func seedCircuitSnapshot893(t *testing.T, store state.Store, key string, snap CircuitBreakerSnapshot) {
	t.Helper()
	raw, err := jsonx.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal circuit snapshot: %v", err)
	}
	if err := store.Put(context.Background(), "circuit", key, raw); err != nil {
		t.Fatalf("seed circuit snapshot %q: %v", key, err)
	}
}

func decodeStoredCircuitSnapshot893(t *testing.T, store state.Store, key string) CircuitBreakerSnapshot {
	t.Helper()
	raw, err := store.Get(context.Background(), "circuit", key)
	if err != nil {
		t.Fatalf("read circuit snapshot %q: %v", key, err)
	}
	var snap CircuitBreakerSnapshot
	if err := jsonx.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode circuit snapshot %q: %v", key, err)
	}
	return snap
}

func invokeExpectPanic893(t *testing.T, mw engine.Middleware, c *engine.Context, h engine.Handler) any {
	t.Helper()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = runWrapped710(mw, c, h)
	}()
	if recovered == nil {
		t.Fatal("expected handler panic to propagate")
	}
	return recovered
}

func TestCircuitBreakerRestoreHalfOpenAtCapacityRecovers893(t *testing.T) {
	clock := newFakeClock710()
	base := state.NewMemory()
	store := state.Scoped(base, "account")
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    1,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 1,
		HalfOpenTimeout:     0,
	}
	seeded := CircuitBreakerSnapshot{
		Version:          CircuitStateVersion,
		State:            CircuitHalfOpen,
		HalfOpenInFlight: 1,
		HalfOpenStarted:  clock.Now().Add(-2 * time.Hour),
	}
	// 旧进程崩溃留下的满容量半开快照在重复恢复时都必须清理死探测并接纳新探测。
	for i := range 2 {
		key := fmt.Sprintf("handler-%d", i)
		seedCircuitSnapshot893(t, store, key, seeded)
		persister := StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}
		cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persister))
		if err != nil {
			t.Fatalf("restore %d: %v", i, err)
		}
		if cb.State() != CircuitHalfOpen {
			t.Fatalf("restore %d state = %s, want half-open", i, cb.State())
		}
		if snap := cb.Snapshot(); snap.HalfOpenInFlight != 0 {
			t.Fatalf("restore %d in-flight = %d, want 0 after normalization", i, snap.HalfOpenInFlight)
		}
		calls := 0
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("restore"), nil), func(*engine.Context) error {
			calls++
			return nil
		})
		if err != nil || calls != 1 {
			t.Fatalf("restore %d probe err=%v calls=%d, want admitted once", i, err, calls)
		}
		if cb.State() != CircuitClosed {
			t.Fatalf("restore %d state after probe = %s, want closed", i, cb.State())
		}
		if snap := cb.Snapshot(); snap.HalfOpenInFlight != 0 || snap.Failures != 0 {
			t.Fatalf("restore %d snapshot after probe = %+v", i, snap)
		}
		stored := decodeStoredCircuitSnapshot893(t, store, key)
		if stored.State != CircuitClosed || stored.HalfOpenInFlight != 0 {
			t.Fatalf("restore %d persisted snapshot = %+v, want closed without in-flight", i, stored)
		}
	}
}

func TestCircuitBreakerRestoreHalfOpenTimeoutRecovery893(t *testing.T) {
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    1,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 1,
		HalfOpenTimeout:     5 * time.Second,
	}
	t.Run("expired_timeout_transitions_open_then_admits", func(t *testing.T) {
		clock := newFakeClock710()
		base := state.NewMemory()
		store := state.Scoped(base, "account")
		key := "expired"
		seedCircuitSnapshot893(t, store, key, CircuitBreakerSnapshot{
			Version:          CircuitStateVersion,
			State:            CircuitHalfOpen,
			HalfOpenInFlight: 1,
			HalfOpenStarted:  clock.Now().Add(-2 * time.Hour),
		})
		cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now),
			WithCircuitStatePersister(StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}))
		if err != nil {
			t.Fatalf("restore expired half-open: %v", err)
		}
		calls := 0
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("expired"), nil), func(*engine.Context) error {
			calls++
			return nil
		})
		if !errors.Is(err, ErrCircuitOpen) || calls != 0 {
			t.Fatalf("expired timeout probe err=%v calls=%d, want open rejection", err, calls)
		}
		if cb.State() != CircuitOpen || cb.Snapshot().HalfOpenInFlight != 0 {
			t.Fatalf("after expired timeout state=%s snap=%+v", cb.State(), cb.Snapshot())
		}
		clock.Advance(10 * time.Second)
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("expired-retry"), nil), func(*engine.Context) error {
			calls++
			return nil
		})
		if err != nil || calls != 1 {
			t.Fatalf("post-reset probe err=%v calls=%d, want admitted once", err, calls)
		}
		if cb.State() != CircuitClosed {
			t.Fatalf("post-reset state = %s, want closed", cb.State())
		}
	})
	t.Run("recent_snapshot_at_capacity_admits_probe", func(t *testing.T) {
		clock := newFakeClock710()
		base := state.NewMemory()
		store := state.Scoped(base, "account")
		key := "recent"
		seedCircuitSnapshot893(t, store, key, CircuitBreakerSnapshot{
			Version:          CircuitStateVersion,
			State:            CircuitHalfOpen,
			HalfOpenInFlight: 1,
			HalfOpenStarted:  clock.Now(),
		})
		cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now),
			WithCircuitStatePersister(StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}))
		if err != nil {
			t.Fatalf("restore recent half-open: %v", err)
		}
		calls := 0
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("recent"), nil), func(*engine.Context) error {
			calls++
			return nil
		})
		if err != nil || calls != 1 {
			t.Fatalf("recent probe err=%v calls=%d, want admitted once", err, calls)
		}
		if cb.State() != CircuitClosed {
			t.Fatalf("recent state after probe = %s, want closed", cb.State())
		}
	})
}

func TestCircuitBreakerRestoreRejectsCorruptHalfOpen893(t *testing.T) {
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    1,
		ResetTimeout:        time.Second,
		HalfOpenMaxRequests: 1,
	}
	base := state.NewMemory()
	store := state.Scoped(base, "account")
	cases := []struct {
		name string
		raw  string
	}{
		{"in_flight_over_max", `{"version":1,"state":"half-open","half_open_in_flight":2,"half_open_started":"2026-12-27T12:00:00Z"}`},
		{"in_flight_negative", `{"version":1,"state":"half-open","half_open_in_flight":-1,"half_open_started":"2026-12-27T12:00:00Z"}`},
		{"missing_started", `{"version":1,"state":"half-open","half_open_in_flight":1}`},
	}
	for i, tc := range cases {
		key := fmt.Sprintf("corrupt-%d", i)
		if err := store.Put(context.Background(), "circuit", key, []byte(tc.raw)); err != nil {
			t.Fatalf("%s seed: %v", tc.name, err)
		}
		persister := StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}
		if _, err := NewCircuitBreaker(cfg, WithCircuitStatePersister(persister)); err == nil {
			t.Fatalf("corrupt snapshot %s accepted", tc.name)
		}
	}
}

func TestCircuitBreakerPanicAccounting893(t *testing.T) {
	t.Run("closed_panic_increments_and_opens", func(t *testing.T) {
		clock := newFakeClock710()
		cfg := CircuitBreakerConfig{
			FailureThreshold:    2,
			SuccessThreshold:    1,
			ResetTimeout:        10 * time.Second,
			HalfOpenMaxRequests: 1,
		}
		cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now))
		if err != nil {
			t.Fatalf("NewCircuitBreaker: %v", err)
		}
		firstPanic := &struct{ message string }{"first-panic"}
		recovered := invokeExpectPanic893(t, cb.Middleware(),
			engine.NewContext(context.Background(), resilienceEvent710("panic-1"), nil),
			func(*engine.Context) error { panic(firstPanic) })
		if recovered != firstPanic {
			t.Fatalf("recovered panic = %#v, want original value", recovered)
		}
		if cb.State() != CircuitClosed || cb.Snapshot().Failures != 1 {
			t.Fatalf("after first panic state=%s snap=%+v", cb.State(), cb.Snapshot())
		}
		secondPanic := &struct{ message string }{"second-panic"}
		recovered = invokeExpectPanic893(t, cb.Middleware(),
			engine.NewContext(context.Background(), resilienceEvent710("panic-2"), nil),
			func(*engine.Context) error { panic(secondPanic) })
		if recovered != secondPanic {
			t.Fatalf("recovered panic = %#v, want second panic value", recovered)
		}
		if cb.State() != CircuitOpen {
			t.Fatalf("state after second panic = %s, want open", cb.State())
		}
		if snap := cb.Snapshot(); snap.Failures < 2 || snap.HalfOpenInFlight != 0 {
			t.Fatalf("snapshot after open = %+v", snap)
		}
		called := false
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("panic-open"), nil), func(*engine.Context) error {
			called = true
			return nil
		})
		if !errors.Is(err, ErrCircuitOpen) || called {
			t.Fatalf("open breaker err=%v called=%v, want rejection", err, called)
		}
	})

	t.Run("half_open_panic_decrements_and_reopens_persisted", func(t *testing.T) {
		clock := newFakeClock710()
		base := state.NewMemory()
		store := state.Scoped(base, "account")
		key := "half-open-panic"
		cfg := CircuitBreakerConfig{
			FailureThreshold:    1,
			SuccessThreshold:    2,
			ResetTimeout:        10 * time.Second,
			HalfOpenMaxRequests: 1,
			HalfOpenTimeout:     30 * time.Second,
		}
		var transitions []CircuitStateChange
		cb, err := NewCircuitBreaker(cfg,
			WithCircuitClock(clock.Now),
			WithCircuitStatePersister(StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}),
			WithCircuitHooks(CircuitHooks{OnStateChange: func(ch CircuitStateChange) {
				transitions = append(transitions, ch)
			}}))
		if err != nil {
			t.Fatalf("NewCircuitBreaker: %v", err)
		}
		tripErr := errors.New("trip")
		if err := runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("trip"), nil), func(*engine.Context) error {
			return tripErr
		}); !errors.Is(err, tripErr) {
			t.Fatalf("trip err = %v", err)
		}
		clock.Advance(10 * time.Second)
		panicValue := &struct{ message string }{"half-open-panic"}
		insideInFlight := -1
		recovered := invokeExpectPanic893(t, cb.Middleware(),
			engine.NewContext(context.Background(), resilienceEvent710("half-open-panic"), nil),
			func(*engine.Context) error {
				insideInFlight = cb.Snapshot().HalfOpenInFlight
				panic(panicValue)
			})
		if recovered != panicValue {
			t.Fatalf("recovered panic = %#v, want original value", recovered)
		}
		if insideInFlight != 1 {
			t.Fatalf("in-flight during probe = %d, want 1", insideInFlight)
		}
		if cb.State() != CircuitOpen {
			t.Fatalf("state after half-open panic = %s, want open", cb.State())
		}
		snap := cb.Snapshot()
		if snap.HalfOpenInFlight != 0 || snap.Failures < cfg.FailureThreshold {
			t.Fatalf("snapshot after half-open panic = %+v", snap)
		}
		if len(transitions) < 3 || transitions[len(transitions)-1].From != CircuitHalfOpen || transitions[len(transitions)-1].To != CircuitOpen {
			t.Fatalf("transitions = %+v", transitions)
		}
		stored := decodeStoredCircuitSnapshot893(t, store, key)
		if stored.State != CircuitOpen || stored.HalfOpenInFlight != 0 {
			t.Fatalf("persisted snapshot after panic = %+v, want open without in-flight", stored)
		}
	})

	t.Run("custom_is_failure_does_not_exclude_panic", func(t *testing.T) {
		cfg := CircuitBreakerConfig{
			FailureThreshold:    1,
			SuccessThreshold:    1,
			ResetTimeout:        time.Second,
			HalfOpenMaxRequests: 1,
			IsFailure:           func(error) bool { return false },
		}
		cb, err := NewCircuitBreaker(cfg)
		if err != nil {
			t.Fatalf("NewCircuitBreaker: %v", err)
		}
		panicValue := errors.New("panic-forced")
		recovered := invokeExpectPanic893(t, cb.Middleware(),
			engine.NewContext(context.Background(), resilienceEvent710("custom-panic"), nil),
			func(*engine.Context) error { panic(panicValue) })
		if recovered != panicValue {
			t.Fatalf("recovered panic = %v", recovered)
		}
		if cb.State() != CircuitOpen || cb.Snapshot().Failures < 1 {
			t.Fatalf("panic with custom IsFailure state=%s snap=%+v", cb.State(), cb.Snapshot())
		}
	})

	t.Run("closed_canceled_not_failure", func(t *testing.T) {
		cfg := CircuitBreakerConfig{
			FailureThreshold:    1,
			SuccessThreshold:    1,
			ResetTimeout:        time.Second,
			HalfOpenMaxRequests: 1,
		}
		cb, err := NewCircuitBreaker(cfg)
		if err != nil {
			t.Fatalf("NewCircuitBreaker: %v", err)
		}
		err = runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("canceled"), nil), func(*engine.Context) error {
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v", err)
		}
		if cb.State() != CircuitClosed || cb.Snapshot().Failures != 0 {
			t.Fatalf("canceled handler state=%s snap=%+v", cb.State(), cb.Snapshot())
		}
	})
}

func TestCircuitBreakerEngineProcessPanicAndSubsequentMatcher893(t *testing.T) {
	clock := newFakeClock710()
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    1,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 1,
	}
	cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	eng := engine.New()
	breakerCalls := 0
	laterCalls := 0
	eng.On(event.KindGroupMessage).ID("panic-handler").Use(cb.Middleware()).Handle(func(*engine.Context) error {
		breakerCalls++
		panic("boom-panic")
	})
	eng.On(event.KindGroupMessage).ID("subsequent").Handle(func(*engine.Context) error {
		laterCalls++
		return nil
	})
	ev := resilienceEvent710("cb-panic-engine")
	err = eng.Process(context.Background(), ev)
	if err == nil || !strings.Contains(err.Error(), "panic: boom-panic") {
		t.Fatalf("Process panic err = %v, want panic handler error", err)
	}
	if breakerCalls != 1 || laterCalls != 1 {
		t.Fatalf("calls after panic breaker=%d later=%d, want 1/1", breakerCalls, laterCalls)
	}
	if cb.State() != CircuitOpen || cb.Snapshot().Failures < 1 {
		t.Fatalf("breaker after Process panic state=%s snap=%+v", cb.State(), cb.Snapshot())
	}
	err = eng.Process(context.Background(), ev)
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("second Process err = %v, want ErrCircuitOpen", err)
	}
	if breakerCalls != 1 || laterCalls != 2 {
		t.Fatalf("calls after rejection breaker=%d later=%d, want 1/2", breakerCalls, laterCalls)
	}
}

func TestCircuitBreakerPanicHalfOpenConcurrent893(t *testing.T) {
	clock := newFakeClock710()
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    2,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 2,
		HalfOpenTimeout:     30 * time.Second,
	}
	cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now))
	if err != nil {
		t.Fatalf("NewCircuitBreaker: %v", err)
	}
	if err := runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("open"), nil), func(*engine.Context) error {
		return errors.New("down")
	}); err == nil {
		t.Fatal("expected trip error")
	}
	clock.Advance(10 * time.Second)

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	panics := []*struct{ id int }{{1}, {2}}
	results := make(chan any, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			panicValue := panics[i]
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				_ = runWrapped710(cb.Middleware(),
					engine.NewContext(context.Background(), resilienceEvent710(fmt.Sprintf("panic-probe-%d", i)), nil),
					func(*engine.Context) error {
						entered <- struct{}{}
						<-release
						panic(panicValue)
					})
			}()
			results <- recovered
		}(i)
	}
	<-entered
	<-entered
	thirdErr := runWrapped710(cb.Middleware(), engine.NewContext(context.Background(), resilienceEvent710("panic-third"), nil), func(*engine.Context) error {
		t.Error("handler ran over half-open limit")
		return nil
	})
	if !errors.Is(thirdErr, ErrCircuitOpen) {
		t.Fatalf("third probe err = %v, want ErrCircuitOpen", thirdErr)
	}
	close(release)
	wg.Wait()
	close(results)
	seen := 0
	for recovered := range results {
		if recovered != panics[0] && recovered != panics[1] {
			t.Fatalf("recovered panic = %#v, want one of original values", recovered)
		}
		seen++
	}
	if seen != 2 {
		t.Fatalf("recovered panics = %d, want 2", seen)
	}
	if cb.State() != CircuitOpen {
		t.Fatalf("state after concurrent half-open panics = %s, want open", cb.State())
	}
	if snap := cb.Snapshot(); snap.HalfOpenInFlight != 0 {
		t.Fatalf("in-flight after concurrent half-open panics = %d, want 0", snap.HalfOpenInFlight)
	}
}

func TestCircuitBreakerRestoreHalfOpenConcurrentRecovery893(t *testing.T) {
	clock := newFakeClock710()
	base := state.NewMemory()
	store := state.Scoped(base, "account")
	cfg := CircuitBreakerConfig{
		FailureThreshold:    1,
		SuccessThreshold:    1,
		ResetTimeout:        10 * time.Second,
		HalfOpenMaxRequests: 1,
		HalfOpenTimeout:     0,
	}
	const workers = 8
	seeded := CircuitBreakerSnapshot{
		Version:          CircuitStateVersion,
		State:            CircuitHalfOpen,
		HalfOpenInFlight: 1,
		HalfOpenStarted:  clock.Now().Add(-2 * time.Hour),
	}
	for i := range workers {
		seedCircuitSnapshot893(t, store, fmt.Sprintf("concurrent-%d", i), seeded)
	}
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			key := fmt.Sprintf("concurrent-%d", i)
			persister := StateCircuitPersister{Store: store, Namespace: "circuit", Key: key}
			cb, err := NewCircuitBreaker(cfg, WithCircuitClock(clock.Now), WithCircuitStatePersister(persister))
			if err != nil {
				errs <- fmt.Errorf("worker %d restore: %w", i, err)
				return
			}
			calls := 0
			err = runWrapped710(cb.Middleware(),
				engine.NewContext(context.Background(), resilienceEvent710(fmt.Sprintf("concurrent-%d", i)), nil),
				func(*engine.Context) error {
					calls++
					return nil
				})
			if err != nil || calls != 1 {
				errs <- fmt.Errorf("worker %d probe err=%v calls=%d", i, err, calls)
				return
			}
			if cb.State() != CircuitClosed || cb.Snapshot().HalfOpenInFlight != 0 {
				errs <- fmt.Errorf("worker %d final state=%s snap=%+v", i, cb.State(), cb.Snapshot())
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func assertRetryAttemptMatches893(t *testing.T, c *engine.Context, want int) {
	t.Helper()
	if got := RetryAttempt(c); got != want {
		t.Fatalf("RetryAttempt = %d, want %d", got, want)
	}
	value, ok := c.Ext().GetTyped[retryAttemptValue]()
	if !ok {
		t.Fatalf("retryAttemptValue extension missing, want %d", want)
	}
	if value.Attempt != want {
		t.Fatalf("retryAttemptValue = %+v, want %d", value, want)
	}
}

func assertRetryAttemptAbsent893(t *testing.T, c *engine.Context) {
	t.Helper()
	if got := RetryAttempt(c); got != 0 {
		t.Fatalf("RetryAttempt = %d, want 0", got)
	}
	if _, ok := c.Ext().GetTyped[retryAttemptValue](); ok {
		t.Fatal("retryAttemptValue extension still present after Retry exit")
	}
}

func TestRetryAttemptRestoredAfterExit893(t *testing.T) {
	t.Run("max_attempts_one_resets_to_zero", func(t *testing.T) {
		mw, err := NewRetry(RetryConfig{MaxAttempts: 1})
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("retry-one"), nil)
		for invocation := range 2 {
			inside := 0
			if err := runWrapped710(mw, c, func(c *engine.Context) error {
				inside = RetryAttempt(c)
				return nil
			}); err != nil {
				t.Fatalf("invocation %d err = %v", invocation, err)
			}
			if inside != 1 {
				t.Fatalf("invocation %d inside RetryAttempt = %d, want 1", invocation, inside)
			}
			assertRetryAttemptAbsent893(t, c)
		}
	})

	t.Run("previous_value_restored_success_and_error", func(t *testing.T) {
		mw, err := NewRetry(RetryConfig{MaxAttempts: 2})
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("retry-previous"), nil)
		c.Ext().SetTyped(retryAttemptValue{Attempt: 7})
		var attempts []int
		if err := runWrapped710(mw, c, func(c *engine.Context) error {
			attempts = append(attempts, RetryAttempt(c))
			if RetryAttempt(c) == 1 {
				return errors.New("transient")
			}
			return nil
		}); err != nil {
			t.Fatalf("retry success err = %v", err)
		}
		if !slices.Equal(attempts, []int{1, 2}) {
			t.Fatalf("attempts = %v, want [1 2]", attempts)
		}
		assertRetryAttemptMatches893(t, c, 7)

		nonRetryMW, err := NewRetry(RetryConfig{MaxAttempts: 3, ShouldRetry: func(error) bool { return false }})
		if err != nil {
			t.Fatalf("NewRetry non-retry: %v", err)
		}
		permanent := errors.New("permanent")
		if err := runWrapped710(nonRetryMW, c, func(*engine.Context) error {
			return permanent
		}); !errors.Is(err, permanent) {
			t.Fatalf("non-retry err = %v", err)
		}
		assertRetryAttemptMatches893(t, c, 7)
	})

	t.Run("canceled_during_backoff_restores_previous", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mw, err := NewRetry(RetryConfig{MaxAttempts: 3, BackoffBase: time.Hour}, WithRetryHook(func(RetryEvent) {
			cancel()
		}))
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		c := engine.NewContext(ctx, resilienceEvent710("retry-cancel"), nil)
		c.Ext().SetTyped(retryAttemptValue{Attempt: 9})
		calls := 0
		err = runWrapped710(mw, c, func(c *engine.Context) error {
			calls++
			if RetryAttempt(c) != 1 {
				t.Fatalf("inside RetryAttempt = %d, want 1", RetryAttempt(c))
			}
			return errors.New("transient")
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("canceled retry err=%v calls=%d, want context.Canceled after 1 attempt", err, calls)
		}
		assertRetryAttemptMatches893(t, c, 9)
	})

	t.Run("panic_exit_restores_previous", func(t *testing.T) {
		mw, err := NewRetry(RetryConfig{MaxAttempts: 1})
		if err != nil {
			t.Fatalf("NewRetry: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("retry-panic"), nil)
		c.Ext().SetTyped(retryAttemptValue{Attempt: 5})
		panicValue := &struct{ message string }{"retry-panic"}
		recovered := invokeExpectPanic893(t, mw, c, func(*engine.Context) error {
			panic(panicValue)
		})
		if recovered != panicValue {
			t.Fatalf("recovered panic = %#v, want original value", recovered)
		}
		assertRetryAttemptMatches893(t, c, 5)
	})

	t.Run("nested_retry_restores_outer_attempt", func(t *testing.T) {
		outer, err := NewRetry(RetryConfig{MaxAttempts: 2})
		if err != nil {
			t.Fatalf("NewRetry outer: %v", err)
		}
		inner, err := NewRetry(RetryConfig{MaxAttempts: 1})
		if err != nil {
			t.Fatalf("NewRetry inner: %v", err)
		}
		c := engine.NewContext(context.Background(), resilienceEvent710("retry-nested"), nil)
		var trace []int
		outerHandler := outer(func(c *engine.Context) error {
			outerAttempt := RetryAttempt(c)
			trace = append(trace, outerAttempt)
			if innerErr := runWrapped710(inner, c, func(c *engine.Context) error {
				trace = append(trace, 100+RetryAttempt(c))
				return nil
			}); innerErr != nil {
				return innerErr
			}
			trace = append(trace, 10+RetryAttempt(c))
			if outerAttempt == 1 {
				return errors.New("outer retry")
			}
			return nil
		})
		if err := outerHandler(c); err != nil {
			t.Fatalf("nested retry err = %v", err)
		}
		if want := []int{1, 101, 11, 2, 101, 12}; !slices.Equal(trace, want) {
			t.Fatalf("nested retry trace = %v, want %v", trace, want)
		}
		assertRetryAttemptAbsent893(t, c)
	})
}

func TestRetryAttemptDoesNotLeakToSubsequentMatcher893(t *testing.T) {
	mw, err := NewRetry(RetryConfig{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("NewRetry: %v", err)
	}
	eng := engine.New()
	inside := 0
	after := -1
	eng.On(event.KindGroupMessage).ID("retry-handler").Use(mw).Handle(func(c *engine.Context) error {
		inside = RetryAttempt(c)
		return nil
	})
	eng.On(event.KindGroupMessage).ID("after-handler").Handle(func(c *engine.Context) error {
		after = RetryAttempt(c)
		return nil
	})
	if err := eng.Process(context.Background(), resilienceEvent710("retry-leak")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if inside != 1 || after != 0 {
		t.Fatalf("RetryAttempt inside=%d after=%d, want 1 and 0", inside, after)
	}
}
