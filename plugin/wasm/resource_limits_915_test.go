package wasm

// 回归 #915：host_state 响应/列表累计字节上限与 host_scheduler 每插件定时器上限。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type fixedListStore915 struct {
	state.Store
	items     []state.KV
	listCalls int
	limitSeen int
}

func (s *fixedListStore915) List(_ context.Context, _ string, _ string, limit int) ([]state.KV, error) {
	s.listCalls++
	s.limitSeen = limit
	return s.items, nil
}

func TestHostStateListEnforcesCumulativeResponseLimit915(t *testing.T) {
	ctx := context.Background()
	path := writeFixture(t, fixtureOptions{})
	// 1000 条共享同一 64KiB value：如果先复制全部 item.Value 再检查上限，
	// 仅 string 复制就会产生约 64MiB 累计分配（再加 JSON 序列化）。
	value := bytes.Repeat([]byte("x"), 64<<10)
	items := make([]state.KV, 1000)
	for i := range items {
		items[i] = state.KV{Key: fmt.Sprintf("k%04d", i), Value: value}
	}
	store := &fixedListStore915{Store: state.NewMemory(), items: items}

	// 直接调用 handleState：超限必须在构造/序列化完整响应前返回 typed limit，
	// 且累计分配显著低于完整 materialize 的量级（确定性 TotalAlloc 断言）。
	p, err := New(ctx, path, manifestWithCapabilities("state-list-limit-915", plugin.ScopeNode, plugin.CapabilityState), Options{
		State:           store,
		ResponseSizeMax: 512,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, herr := p.handleState(ctx, []byte(`{"op":"list","namespace":"demo","limit":1000}`))
	runtime.ReadMemStats(&after)
	if herr == nil || herr.Code != HostErrLimitExceeded || !errors.Is(herr, ErrLimitExceeded) {
		t.Fatalf("handleState list error = %+v, want limit_exceeded", herr)
	}
	if after.TotalAlloc < before.TotalAlloc {
		t.Fatalf("TotalAlloc moved backwards: %d -> %d", before.TotalAlloc, after.TotalAlloc)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	const maxBoundedAlloc = 8 << 20
	if allocated > maxBoundedAlloc {
		t.Fatalf("handleState list allocated %d bytes before typed limit; want < %d bytes (pre-materialization rejection)", allocated, maxBoundedAlloc)
	}
	if store.listCalls != 1 || store.limitSeen != 1000 {
		t.Fatalf("store List calls=%d limit=%d, want 1/1000", store.listCalls, store.limitSeen)
	}

	// 精确边界：响应恰等于 ResponseSizeMax 成功，少 1 字节返回 limit。
	smallItems := []state.KV{
		{Key: "a", Value: []byte("1")},
		{Key: "b", Value: []byte("22")},
	}
	expected := hostResponse{
		OK: true,
		Result: map[string]any{"items": []stateHostItem{
			{Key: "a", Value: "1"},
			{Key: "b", Value: "22"},
		}},
	}
	expectedJSON, err := jsonx.Marshal(expected)
	if err != nil {
		t.Fatalf("marshal expected: %v", err)
	}
	for _, tc := range []struct {
		name  string
		limit uint32
		ok    bool
	}{
		{"exact", uint32(len(expectedJSON)), true},
		{"one-byte-short", uint32(len(expectedJSON) - 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &fixedListStore915{Store: state.NewMemory(), items: smallItems}
			p, err := New(ctx, path, manifestWithCapabilities("state-list-boundary-915", plugin.ScopeNode, plugin.CapabilityState), Options{
				State:           s,
				ResponseSizeMax: tc.limit,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = p.Close() })
			result, herr := p.handleState(ctx, []byte(`{"op":"list","namespace":"demo","limit":10}`))
			if tc.ok {
				if herr != nil {
					t.Fatalf("handleState list error = %+v, want success", herr)
				}
				data, err := jsonx.Marshal(hostResponse{OK: true, Result: result})
				if err != nil {
					t.Fatalf("marshal result: %v", err)
				}
				if len(data) > int(tc.limit) {
					t.Fatalf("response = %d bytes, limit %d", len(data), tc.limit)
				}
			} else if herr == nil || herr.Code != HostErrLimitExceeded {
				t.Fatalf("handleState list error = %+v, want limit_exceeded", herr)
			}
		})
	}

	// 空 state list 边界。
	emptyExpected, err := jsonx.Marshal(hostResponse{OK: true, Result: map[string]any{"items": []stateHostItem{}}})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	emptyStore := &fixedListStore915{Store: state.NewMemory()}
	pEmpty, err := New(ctx, path, manifestWithCapabilities("state-list-empty-915", plugin.ScopeNode, plugin.CapabilityState), Options{
		State:           emptyStore,
		ResponseSizeMax: uint32(len(emptyExpected)),
	})
	if err != nil {
		t.Fatalf("New empty: %v", err)
	}
	t.Cleanup(func() { _ = pEmpty.Close() })
	emptyResult, herr := pEmpty.handleState(ctx, []byte(`{"op":"list","namespace":"demo"}`))
	if herr != nil {
		t.Fatalf("empty list error = %+v", herr)
	}
	emptyJSON, err := jsonx.Marshal(hostResponse{OK: true, Result: emptyResult})
	if err != nil || !bytes.Equal(emptyJSON, emptyExpected) {
		t.Fatalf("empty list response = %s (%v), want %s", emptyJSON, err, emptyExpected)
	}

	// state get 单值响应同样在复制/序列化前受 ResponseSizeMax 约束。
	getStore := state.NewMemory()
	if err := getStore.Put(ctx, "wasm/state-get-limit-915/demo", "k", bytes.Repeat([]byte("y"), 700)); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	pGet, err := New(ctx, path, manifestWithCapabilities("state-get-limit-915", plugin.ScopeNode, plugin.CapabilityState), Options{
		State:           getStore,
		ResponseSizeMax: 128,
	})
	if err != nil {
		t.Fatalf("New get: %v", err)
	}
	t.Cleanup(func() { _ = pGet.Close() })
	_, herr = pGet.handleState(ctx, []byte(`{"op":"get","namespace":"demo","key":"k"}`))
	if herr == nil || herr.Code != HostErrLimitExceeded || !errors.Is(herr, ErrLimitExceeded) {
		t.Fatalf("handleState get error = %+v, want limit_exceeded", herr)
	}

	// 取消的 list 调用返回 canceled 且不读取 store。
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	beforeCalls := store.listCalls
	_, herr = p.handleState(canceledCtx, []byte(`{"op":"list","namespace":"demo"}`))
	if herr == nil || herr.Code != HostErrCanceled || !errors.Is(herr, context.Canceled) {
		t.Fatalf("canceled list error = %+v, want canceled", herr)
	}
	if store.listCalls != beforeCalls {
		t.Fatalf("canceled list called store: %d -> %d", beforeCalls, store.listCalls)
	}

	// 通过真实 fixture/观察者路径：超限返回精简 limit 错误，观察响应受限且不含大值。
	path2, layouts := writeHostCallFixture(t, fixtureOptions{}, hostCallSpec{
		Function: HostState,
		Request:  `{"op":"list","namespace":"demo","limit":1000}`,
	})
	store2 := &fixedListStore915{Store: state.NewMemory(), items: items}
	var observed []HostCall
	p2, err := New(ctx, path2, manifestWithCapabilities("state-list-observe-915", plugin.ScopeNode, plugin.CapabilityState), Options{
		State:           store2,
		ResponseSizeMax: 512,
		HostCallObserver: func(call HostCall) {
			observed = append(observed, call)
		},
	})
	if err != nil {
		t.Fatalf("New observe: %v", err)
	}
	t.Cleanup(func() { _ = p2.Close() })
	if _, err := p2.Handle(ctx, testEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	out := readHostCallOutcome(t, p2, layouts[0])
	requireOutcomeError(t, out, HostStatusLimit, HostErrLimitExceeded)
	if len(out.Raw) > 512 {
		t.Fatalf("guest limit response = %d bytes, want <= 512", len(out.Raw))
	}
	if len(observed) == 0 {
		t.Fatal("observer missing state call")
	}
	last := observed[len(observed)-1]
	if len(last.Response) > 512 || bytes.Contains([]byte(last.Response), []byte("xxxx")) {
		t.Fatalf("observer response not bounded: %d bytes", len(last.Response))
	}
}

func TestHostSchedulerTimerCapEnforced915(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newSched := func() *scheduler.Scheduler {
		return scheduler.New(scheduler.WithPrimitives(clock.Source{Clock: clock.NewVirtual(start)}))
	}
	path := writeFixture(t, fixtureOptions{})

	sched := newSched()
	p, err := New(ctx, path, manifestWithCapabilities("timer-cap-915", plugin.ScopeNode, plugin.CapabilityScheduler), Options{
		Scheduler: sched,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	for i := range maxTimersPerPlugin {
		req := fmt.Sprintf(`{"op":"every","id":"t%03d","interval_ms":1000}`, i)
		if _, herr := p.handleScheduler(ctx, []byte(req)); herr != nil {
			t.Fatalf("register timer %d: %+v", i, herr)
		}
	}
	_, herr := p.handleScheduler(ctx, []byte(`{"op":"every","id":"overflow","interval_ms":1000}`))
	if herr == nil || herr.Code != HostErrLimitExceeded || !errors.Is(herr, ErrLimitExceeded) {
		t.Fatalf("overflow timer error = %+v, want typed limit", herr)
	}
	p.timersMu.Lock()
	timerCount := len(p.timers)
	p.timersMu.Unlock()
	if timerCount != maxTimersPerPlugin || len(sched.Jobs()) != maxTimersPerPlugin {
		t.Fatalf("timers=%d jobs=%d, want %d", timerCount, len(sched.Jobs()), maxTimersPerPlugin)
	}
	// 重复 id 仍返回 conflict，不改变计数；失败残留不会计入上限。
	if _, herr := p.handleScheduler(ctx, []byte(`{"op":"after","id":"t000","delay_ms":10}`)); herr == nil || herr.Code != HostErrConflict {
		t.Fatalf("duplicate timer error = %+v, want conflict", herr)
	}
	if _, herr := p.handleScheduler(ctx, []byte(`{"op":"cancel","id":"t000"}`)); herr != nil {
		t.Fatalf("cancel timer: %+v", herr)
	}
	if _, herr := p.handleScheduler(ctx, []byte(`{"op":"after","id":"replacement","delay_ms":10}`)); herr != nil {
		t.Fatalf("register replacement: %+v", herr)
	}
	p.timersMu.Lock()
	timerCount = len(p.timers)
	p.timersMu.Unlock()
	if timerCount != maxTimersPerPlugin || len(sched.Jobs()) != maxTimersPerPlugin {
		t.Fatalf("after cancel/replace timers=%d jobs=%d, want %d", timerCount, len(sched.Jobs()), maxTimersPerPlugin)
	}
	if _, herr := p.handleScheduler(ctx, []byte(`{"op":"cancel","id":"missing"}`)); herr == nil || herr.Code != HostErrNotFound {
		t.Fatalf("cancel missing error = %+v, want not_found", herr)
	}

	// 调度器注册失败（同名 job 已存在）必须回滚计时器索引且不消耗上限。
	sched2 := newSched()
	collideJob := "timer-cap-fail-915/wasm-timer/collide"
	if err := sched2.Every(collideJob, time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("pre-register collide job: %v", err)
	}
	p2, err := New(ctx, path, manifestWithCapabilities("timer-cap-fail-915", plugin.ScopeNode, plugin.CapabilityScheduler), Options{
		Scheduler: sched2,
	})
	if err != nil {
		t.Fatalf("New fail: %v", err)
	}
	t.Cleanup(func() { _ = p2.Close() })
	_, herr = p2.handleScheduler(ctx, []byte(`{"op":"every","id":"collide","interval_ms":1000}`))
	if herr == nil || herr.Code != HostErrConflict {
		t.Fatalf("colliding timer error = %+v, want conflict", herr)
	}
	p2.timersMu.Lock()
	if len(p2.timers) != 0 {
		left := len(p2.timers)
		p2.timersMu.Unlock()
		t.Fatalf("failed timer registration left %d entries", left)
	}
	p2.timersMu.Unlock()
	if _, herr := p2.handleScheduler(ctx, []byte(`{"op":"every","id":"fresh","interval_ms":1000}`)); herr != nil {
		t.Fatalf("register after failed collision: %+v", herr)
	}

	// 并发注册：上限原子生效，成功数恰为 cap，无 data race。
	sched3 := newSched()
	p3, err := New(ctx, path, manifestWithCapabilities("timer-cap-concurrent-915", plugin.ScopeNode, plugin.CapabilityScheduler), Options{
		Scheduler: sched3,
	})
	if err != nil {
		t.Fatalf("New concurrent: %v", err)
	}
	t.Cleanup(func() { _ = p3.Close() })
	const total = maxTimersPerPlugin * 3
	type result struct {
		code HostErrorCode
		err  error
	}
	results := make(chan result, total)
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-startCh
			_, herr := p3.handleScheduler(ctx, []byte(fmt.Sprintf(`{"op":"every","id":"c%03d","interval_ms":1000}`, index)))
			if herr != nil {
				results <- result{code: herr.Code, err: herr}
				return
			}
			results <- result{}
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(results)
	okCount, limitCount := 0, 0
	for res := range results {
		switch {
		case res.err == nil:
			okCount++
		case res.code == HostErrLimitExceeded && errors.Is(res.err, ErrLimitExceeded):
			limitCount++
		default:
			t.Fatalf("concurrent timer unexpected error = %+v", res.err)
		}
	}
	if okCount != maxTimersPerPlugin || limitCount != total-maxTimersPerPlugin {
		t.Fatalf("concurrent results ok=%d limit=%d, want %d/%d", okCount, limitCount, maxTimersPerPlugin, total-maxTimersPerPlugin)
	}
	p3.timersMu.Lock()
	timerCount = len(p3.timers)
	p3.timersMu.Unlock()
	if timerCount != maxTimersPerPlugin || len(sched3.Jobs()) != maxTimersPerPlugin {
		t.Fatalf("concurrent timers=%d jobs=%d, want %d", timerCount, len(sched3.Jobs()), maxTimersPerPlugin)
	}
}
