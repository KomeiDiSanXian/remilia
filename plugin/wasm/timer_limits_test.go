package wasm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func collectLoggedRequests(t *testing.T, logs []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(string(logs)), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := jsonx.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		msg, _ := entry["msg"].(string)
		if !strings.HasPrefix(msg, "{") {
			continue
		}
		var req map[string]any
		if err := jsonx.Unmarshal([]byte(msg), &req); err != nil {
			t.Fatalf("decode request %q: %v", msg, err)
		}
		out = append(out, req)
	}
	return out
}

func TestSchedulerCapabilityTimersFireAndStopOnReload(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	primitives := clock.Source{Clock: virtual}
	sched := scheduler.New(scheduler.WithPrimitives(primitives))
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "timer-acct"}

	response := `{"schema":1,"effects":[{"action":"send","proactive":true,"chat":{"id":"timer-chat","is_group":true},` +
		`"message":{"segments":[{"type":"text","text":"tick"}]}}]}`
	path, layouts := writeHostCallFixture(t, fixtureOptions{response: response, logRequest: true, hostCallsOnce: true}, []hostCallSpec{
		{Function: HostScheduler, Request: `{"op":"every","id":"tick","interval_ms":1000}`},
		{Function: HostScheduler, Request: `{"op":"after","id":"once","delay_ms":500}`},
	}...)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	factory, err := Factory(path, manifestWithCapabilities("timer-plugin", plugin.ScopeAccount, plugin.CapabilityScheduler), Options{Logger: logger})
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(factory); err != nil {
		t.Fatalf("Register: %v", err)
	}
	em := &bridgeEmitter{}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope:      plugin.ScopeAccount,
		Account:    &account,
		Registry:   registry,
		Scheduler:  sched,
		Emitter:    em,
		Primitives: primitives,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	ctx := context.Background()
	if err := host.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	inst, ok := host.Get("timer-plugin")
	if !ok {
		t.Fatal("plugin instance missing")
	}
	p := inst.(*Plugin)
	if _, err := p.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	for i, layout := range layouts {
		if out := readHostCallOutcome(t, p, layout); out.Status != HostStatusOK || !out.OK {
			t.Fatalf("timer registration[%d] failed: %+v raw=%s", i, out, out.Raw)
		}
	}
	if got := sched.Jobs(); len(got) != 2 {
		t.Fatalf("jobs = %v, want 2 timers", got)
	}

	runDue := func(advance time.Duration) {
		t.Helper()
		if err := virtual.Advance(advance); err != nil {
			t.Fatalf("Advance(%v): %v", advance, err)
		}
		if err := sched.RunDue(ctx); err != nil {
			t.Fatalf("RunDue: %v", err)
		}
	}
	runDue(500 * time.Millisecond)
	effects := em.snapshot()
	if len(effects) != 1 {
		t.Fatalf("effects after once = %d, want 1: %+v", len(effects), effects)
	}
	if effects[0].Chat.ID != "timer-chat" || effects[0].DedupKey == "" || effects[0].ShardKey != effect.MakeShardKey(account, "timer-chat") {
		t.Fatalf("once effect = %+v", effects[0])
	}
	if got := sched.Jobs(); len(got) != 1 || got[0] != "timer-plugin/wasm-timer/tick" {
		t.Fatalf("jobs after once = %v, want only tick", got)
	}

	runDue(500 * time.Millisecond)
	runDue(1000 * time.Millisecond)
	effects = em.snapshot()
	if len(effects) != 3 {
		t.Fatalf("effects after recurring ticks = %d, want 3: %+v", len(effects), effects)
	}
	seenDedup := make(map[string]bool)
	for i, eff := range effects {
		if seenDedup[eff.DedupKey] {
			t.Fatalf("effect[%d] reused dedup key %q across timer fires", i, eff.DedupKey)
		}
		seenDedup[eff.DedupKey] = true
		if err := eff.Validate(); err != nil {
			t.Fatalf("effect[%d] invalid: %v", i, err)
		}
	}
	if p.Stats().TimerFires != 3 {
		t.Fatalf("timer fires = %d, want 3", p.Stats().TimerFires)
	}
	foundTimerRequest := false
	for _, req := range collectLoggedRequests(t, logs.Bytes()) {
		if req["op"] != "timer" {
			continue
		}
		timer, _ := req["timer"].(map[string]any)
		if timer["id"] == "tick" && timer["kind"] == "every" {
			foundTimerRequest = true
		}
	}
	if !foundTimerRequest {
		t.Fatalf("timer request log missing; logs=%s", logs.String())
	}

	if err := host.ReloadPlugin(ctx, "timer-plugin"); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if _, err := p.Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("old instance Handle after reload = %v, want ErrClosed", err)
	}
	if got := sched.Jobs(); len(got) != 0 {
		t.Fatalf("jobs after reload = %v, want none (timer must stop)", got)
	}
	newInst, ok := host.Get("timer-plugin")
	if !ok || newInst == p {
		t.Fatalf("new instance = %v/%v", newInst, ok)
	}
	if err := host.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := newInst.(*Plugin).Handle(ctx, testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("new instance Handle after stop = %v, want ErrClosed", err)
	}
}

type gatePutStore struct {
	state.Store
	mu       sync.Mutex
	used     bool
	started  chan struct{}
	release  chan struct{}
	deadline bool
}

func (s *gatePutStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	s.mu.Lock()
	first := !s.used
	s.used = true
	if first {
		_, hasDeadline := ctx.Deadline()
		s.deadline = hasDeadline
		close(s.started)
	}
	s.mu.Unlock()
	if first {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.release:
		}
	}
	return s.Store.Put(ctx, namespace, key, value, opts...)
}

func TestConcurrencyLimitRejectsOnlyExcessCallAndKeepsInstance(t *testing.T) {
	base := state.NewMemory()
	gate := &gatePutStore{Store: base, started: make(chan struct{}), release: make(chan struct{})}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	path, _ := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostState,
		Request:  `{"op":"put","namespace":"demo","key":"k","value":"v"}`,
	})
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := New(context.Background(), path, manifestWithCapabilities("concurrent-plugin", plugin.ScopeAccount, plugin.CapabilityState), Options{
		State:          gate,
		Account:        &account,
		MaxConcurrency: 1,
		CallTimeout:    2 * time.Second,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	ctx := context.Background()
	firstDone := make(chan error, 1)
	go func() {
		_, err := p.Handle(ctx, testEvent())
		firstDone <- err
	}()
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not reach state store (deadlock guard)")
	}
	if !gate.deadline {
		t.Fatal("state host call context missing deadline")
	}
	_, err = p.Handle(ctx, testEvent())
	if !errors.Is(err, ErrConcurrencyLimit) || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("second concurrent Handle = %v, want ErrConcurrencyLimit/ErrLimitExceeded", err)
	}
	close(gate.release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Handle: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Handle did not finish (deadlock guard)")
	}
	if _, err := p.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle after slot release = %v, want success (instance must not close)", err)
	}
	if p.Stats().LimitBreaches == 0 || !strings.Contains(logs.String(), "limit") {
		t.Fatalf("limit metric/log missing: stats=%+v logs=%s", p.Stats(), logs.String())
	}
	value, err := base.Get(ctx, "wasm/t/p/a/concurrent-plugin/demo", "k")
	if err != nil || string(value) != "v" {
		t.Fatalf("state value = %q, %v; want v", value, err)
	}
}

func TestTimeoutIsolatesOnlyAffectedInstance(t *testing.T) {
	spinPath := writeFixture(t, fixtureOptions{loop: true})
	echoPath := writeFixture(t, fixtureOptions{})
	spin, err := New(context.Background(), spinPath, testManifest("spin-limit"), Options{CallTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("New spin: %v", err)
	}
	defer func() { _ = spin.Close() }()
	echo, err := New(context.Background(), echoPath, testManifest("echo-ok"), Options{})
	if err != nil {
		t.Fatalf("New echo: %v", err)
	}
	defer func() { _ = echo.Close() }()
	if _, err := spin.Handle(context.Background(), testEvent()); !errors.Is(err, ErrCallTimeout) {
		t.Fatalf("spin Handle = %v, want ErrCallTimeout", err)
	}
	if _, err := spin.Handle(context.Background(), testEvent()); !errors.Is(err, ErrClosed) {
		t.Fatalf("spin after timeout = %v, want ErrClosed", err)
	}
	effects, err := echo.Handle(context.Background(), testEvent())
	if err != nil || len(effects) != 1 {
		t.Fatalf("other plugin Handle = (%+v, %v), must be unaffected", effects, err)
	}
	if spin.Stats().Timeouts == 0 {
		t.Fatalf("spin timeout metric = %+v", spin.Stats())
	}
}

func TestLimitErrorsAreTypedAndConfigValidated(t *testing.T) {
	path := writeFixture(t, fixtureOptions{})
	artifactLen := int64(len(buildModule(t, fixtureOptions{})))
	if _, err := New(context.Background(), path, testManifest("too-big"), Options{MaxModuleBytes: artifactLen - 1}); !errors.Is(err, ErrModuleTooLarge) || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("module limit error = %v, want ErrModuleTooLarge+ErrLimitExceeded", err)
	}
	if _, err := New(context.Background(), path, testManifest("bad-concurrency"), Options{MaxConcurrency: MaxConcurrencyLimit + 1}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("invalid max concurrency error = %v, want ErrInvalidOptions", err)
	}
	p, err := New(context.Background(), path, testManifest("loud-limit"), Options{ResponseSizeMax: 8})
	if err != nil {
		t.Fatalf("New response limit: %v", err)
	}
	defer func() { _ = p.Close() }()
	_, err = p.Handle(context.Background(), testEvent())
	if !errors.Is(err, ErrResponseTooLarge) || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("response limit error = %v, want ErrResponseTooLarge+ErrLimitExceeded", err)
	}
	if p.Stats().LimitBreaches == 0 {
		t.Fatalf("response limit metric = %+v", p.Stats())
	}
	// 响应超限不关闭实例；下一次同样返回 typed limit error 而不是 ErrClosed。
	if _, err := p.Handle(context.Background(), testEvent()); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("second oversized response error = %v, want ErrResponseTooLarge", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestTimerCloseLeavesNoGoroutines(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	virtual := clock.NewVirtual(start)
	primitives := clock.Source{Clock: virtual}
	sched := scheduler.New(scheduler.WithPrimitives(primitives))
	path, _ := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostScheduler,
		Request:  `{"op":"every","id":"leak","interval_ms":1000}`,
	})
	p, err := New(context.Background(), path, manifestWithCapabilities("timer-leak", plugin.ScopeNode, plugin.CapabilityScheduler), Options{
		Scheduler: sched,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Handle(context.Background(), testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sched.Jobs()) != 1 {
		t.Fatalf("jobs = %v", sched.Jobs())
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(sched.Jobs()) != 0 {
		t.Fatalf("jobs after Close = %v, want none", sched.Jobs())
	}
}
