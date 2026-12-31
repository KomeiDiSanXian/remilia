// 回归 #890：工作流执行器的五个缺陷（dry-run 重载快照、取消并发 claim 泄漏、
// 限流窗口冲突、default() 参数反转、预览脱敏截断顺序）的确定性行为测试。
package workflow

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type issue890BarrierContext struct {
	context.Context
	waitOnce    sync.Once
	releaseOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
}

func newIssue890BarrierContext(parent context.Context) *issue890BarrierContext {
	return &issue890BarrierContext{
		Context: parent,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *issue890BarrierContext) Value(key any) any {
	if key == bypassKey {
		c.waitOnce.Do(func() {
			close(c.entered)
			<-c.release
		})
	}
	return c.Context.Value(key)
}

func (c *issue890BarrierContext) releaseNow() {
	c.releaseOnce.Do(func() { close(c.release) })
}

func issue890SideEffectDoc(t *testing.T, dryRun bool, trigger map[string]any, ruleID, value string) *Document {
	t.Helper()
	return executorDoc(t, map[string]any{
		"version": 1,
		"dry_run": dryRun,
		"rules": []any{map[string]any{
			"id":      ruleID,
			"trigger": trigger,
			"actions": []any{
				map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "k", "value": value},
				map[string]any{"type": "reply", "text": "side-effect"},
				map[string]any{"type": "http", "url": "https://example.test/hook"},
			},
		}},
	})
}

func issue890TestExecutor(t *testing.T, doc *Document) (*Executor, *testEmitter, *atomic.Int32, *state.Memory) {
	t.Helper()
	store := state.NewMemory()
	emit := &testEmitter{}
	var httpCalls atomic.Int32
	cfg := ExecutorConfig{
		Store:   store,
		Engine:  engine.New(),
		Emitter: emit,
		Clock:   clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)),
		Account: identityForIssue890(),
		HTTPClient: func(string) *http.Client {
			return &http.Client{Transport: roundTripperFuncForTest(func(*http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
				}, nil
			})}
		},
	}
	exec := NewExecutor(cfg)
	if err := exec.Install(doc); err != nil {
		t.Fatalf("install doc: %v", err)
	}
	return exec, emit, &httpCalls, store
}

func identityForIssue890() identity.AccountRef {
	return identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
}

func TestExecutorPinsDryRunModeToDocumentSnapshotAcrossReload890(t *testing.T) {
	account := identityForIssue890()
	key := StateKey("chat", account, "12345", "k")

	t.Run("dry_run_event_remains_sandboxed_after_live_install", func(t *testing.T) {
		docDry := issue890SideEffectDoc(t, true, eventTrigger("group_message"), "r", "from-dry")
		docLive := issue890SideEffectDoc(t, false, eventTrigger("group_message"), "r", "from-live")
		exec, emit, httpCalls, store := issue890TestExecutor(t, docDry)
		barrier := newIssue890BarrierContext(context.Background())
		ev := executorEvent(event.KindGroupMessage, "hi", "dry-snapshot-1")
		c := engine.NewContext(barrier, ev, emit)
		done := make(chan error, 1)
		go func() { done <- exec.ExecuteEvent(c) }()
		<-barrier.entered
		if err := exec.Install(docLive); err != nil {
			barrier.releaseNow()
			t.Fatalf("install live doc: %v", err)
		}
		barrier.releaseNow()
		if err := <-done; err != nil {
			t.Fatalf("old dry-run event: %v", err)
		}
		if emit.count() != 0 || httpCalls.Load() != 0 {
			t.Fatalf("old dry-run event executed live actions: effects=%d http=%d", emit.count(), httpCalls.Load())
		}
		if _, err := store.Get(t.Context(), DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("old dry-run event wrote base store: %v", err)
		}
		if raw, err := exec.PreviewStore().Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-dry" {
			t.Fatalf("old dry-run event preview = %q, %v; want from-dry", raw, err)
		}

		// 新文档 live 事件按当前快照执行真实动作。
		liveEv := executorEvent(event.KindGroupMessage, "hi", "live-snapshot-1")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), liveEv, emit)); err != nil {
			t.Fatalf("live event: %v", err)
		}
		if emit.count() != 1 || httpCalls.Load() != 1 {
			t.Fatalf("live event side effects = effects:%d http:%d, want 1/1", emit.count(), httpCalls.Load())
		}
		if raw, err := store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-live" {
			t.Fatalf("live event base value = %q, %v; want from-live", raw, err)
		}

		// 恢复态：重新安装 dry_run 文档后再次无副作用。
		if err := exec.Install(docDry); err != nil {
			t.Fatalf("reinstall dry doc: %v", err)
		}
		dryEv := executorEvent(event.KindGroupMessage, "hi", "dry-snapshot-2")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), dryEv, emit)); err != nil {
			t.Fatalf("recovered dry event: %v", err)
		}
		if emit.count() != 1 || httpCalls.Load() != 1 {
			t.Fatalf("recovered dry event executed live actions: effects=%d http=%d", emit.count(), httpCalls.Load())
		}
		if raw, err := store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-live" {
			t.Fatalf("recovered dry event mutated base = %q, %v; want from-live", raw, err)
		}
		if raw, err := exec.PreviewStore().Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-dry" {
			t.Fatalf("recovered dry preview = %q, %v; want from-dry", raw, err)
		}

		// 失败重载保留旧文档与旧模式，且不遗留半安装状态。
		if err := exec.Install(&Document{}); err == nil {
			t.Fatal("Install of uncompiled document succeeded, want error")
		}
		failedEv := executorEvent(event.KindGroupMessage, "hi", "dry-snapshot-3")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), failedEv, emit)); err != nil {
			t.Fatalf("event after failed install: %v", err)
		}
		if emit.count() != 1 || httpCalls.Load() != 1 {
			t.Fatalf("failed install changed execution mode: effects=%d http=%d", emit.count(), httpCalls.Load())
		}
		if raw, err := store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-live" {
			t.Fatalf("failed install mutated base = %q, %v; want from-live", raw, err)
		}
	})

	t.Run("timer_dry_run_rule_remains_sandboxed_after_live_install", func(t *testing.T) {
		timerTrigger := func() map[string]any {
			return map[string]any{"type": "timer", "every": "1m"}
		}
		docDry := issue890SideEffectDoc(t, true, timerTrigger(), "tick", "timer-dry")
		docLive := issue890SideEffectDoc(t, false, timerTrigger(), "tick", "timer-live")
		exec, emit, httpCalls, store := issue890TestExecutor(t, docDry)
		barrier := newIssue890BarrierContext(context.Background())
		ev := executorEvent(event.KindSynthetic, "tick", "timer-snapshot-1")
		ctx := WithTimerRule(barrier, "tick")
		c := engine.NewContext(ctx, ev, emit)
		done := make(chan error, 1)
		go func() { done <- exec.ExecuteEvent(c) }()
		<-barrier.entered
		if err := exec.Install(docLive); err != nil {
			barrier.releaseNow()
			t.Fatalf("install live doc: %v", err)
		}
		barrier.releaseNow()
		if err := <-done; err != nil {
			t.Fatalf("old dry timer event: %v", err)
		}
		if emit.count() != 0 || httpCalls.Load() != 0 {
			t.Fatalf("old dry timer event executed live actions: effects=%d http=%d", emit.count(), httpCalls.Load())
		}
		if _, err := store.Get(t.Context(), DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("old dry timer event wrote base store: %v", err)
		}
		if raw, err := exec.PreviewStore().Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "timer-dry" {
			t.Fatalf("old dry timer preview = %q, %v; want timer-dry", raw, err)
		}

		liveEv := executorEvent(event.KindSynthetic, "tick", "timer-live-1")
		liveCtx := WithTimerRule(context.Background(), "tick")
		if err := exec.ExecuteEvent(engine.NewContext(liveCtx, liveEv, emit)); err != nil {
			t.Fatalf("live timer event: %v", err)
		}
		if emit.count() != 1 || httpCalls.Load() != 1 {
			t.Fatalf("live timer side effects = effects:%d http:%d, want 1/1", emit.count(), httpCalls.Load())
		}
		if raw, err := store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "timer-live" {
			t.Fatalf("live timer base value = %q, %v; want timer-live", raw, err)
		}
	})

	t.Run("same_mode_reload_mid_event_keeps_dry_run", func(t *testing.T) {
		docDry := issue890SideEffectDoc(t, true, eventTrigger("group_message"), "r", "from-dry")
		exec, emit, httpCalls, store := issue890TestExecutor(t, docDry)
		barrier := newIssue890BarrierContext(context.Background())
		ev := executorEvent(event.KindGroupMessage, "hi", "same-mode-snapshot-1")
		c := engine.NewContext(barrier, ev, emit)
		done := make(chan error, 1)
		go func() { done <- exec.ExecuteEvent(c) }()
		<-barrier.entered
		if err := exec.Install(docDry); err != nil {
			barrier.releaseNow()
			t.Fatalf("same-mode install: %v", err)
		}
		barrier.releaseNow()
		if err := <-done; err != nil {
			t.Fatalf("dry-run event during same-mode reload: %v", err)
		}
		if emit.count() != 0 || httpCalls.Load() != 0 {
			t.Fatalf("same-mode reload executed live actions: effects=%d http=%d", emit.count(), httpCalls.Load())
		}
		if _, err := store.Get(t.Context(), DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("same-mode reload wrote base store: %v", err)
		}
		if raw, err := exec.PreviewStore().Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-dry" {
			t.Fatalf("same-mode reload preview = %q, %v; want from-dry", raw, err)
		}
	})

	t.Run("live_event_remains_live_after_dry_run_install", func(t *testing.T) {
		docLive := issue890SideEffectDoc(t, false, eventTrigger("group_message"), "r", "from-live")
		docDry := issue890SideEffectDoc(t, true, eventTrigger("group_message"), "r", "from-dry")
		exec, emit, httpCalls, store := issue890TestExecutor(t, docLive)
		barrier := newIssue890BarrierContext(context.Background())
		ev := executorEvent(event.KindGroupMessage, "hi", "live-snapshot-2")
		c := engine.NewContext(barrier, ev, emit)
		done := make(chan error, 1)
		go func() { done <- exec.ExecuteEvent(c) }()
		<-barrier.entered
		if err := exec.Install(docDry); err != nil {
			barrier.releaseNow()
			t.Fatalf("install dry doc: %v", err)
		}
		barrier.releaseNow()
		if err := <-done; err != nil {
			t.Fatalf("old live event: %v", err)
		}
		if !exec.DryRun() {
			t.Fatal("executor current mode = live, want dry_run after install")
		}
		if emit.count() != 1 || httpCalls.Load() != 1 {
			t.Fatalf("old live event side effects = effects:%d http:%d, want 1/1", emit.count(), httpCalls.Load())
		}
		if raw, err := store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "from-live" {
			t.Fatalf("old live event base value = %q, %v; want from-live", raw, err)
		}
	})
}

func TestExecutorCanceledConcurrencyWaitReleasesClaimAndStats890(t *testing.T) {
	trigger := eventTrigger("group_message")
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"limits":  map[string]any{"max_concurrency": 1, "rule_timeout": "5s"},
		"rules": []any{map[string]any{
			"id":      "r",
			"trigger": trigger,
			"actions": []any{
				map[string]any{"type": "http", "url": "https://example.test/{{ .content }}"},
				map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "{{ .content }}", "value": "done"},
			},
		}},
	})
	store := state.NewMemory()
	emit := &testEmitter{}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var callsMu sync.Mutex
	calls := map[string]int{}
	transport := roundTripperFuncForTest(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		callsMu.Lock()
		calls[path]++
		callsMu.Unlock()
		if path == "/first" {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	var cancelMu sync.Mutex
	var cancelSecond context.CancelFunc
	waitCh := make(chan struct{})
	var waitOnce sync.Once
	cfg := ExecutorConfig{
		Store:   store,
		Engine:  engine.New(),
		Emitter: emit,
		Clock:   clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)),
		Account: identityForIssue890(),
		HTTPClient: func(string) *http.Client {
			return &http.Client{Transport: transport}
		},
		OnConcurrencyWait: func() {
			cancelMu.Lock()
			cancel := cancelSecond
			cancelMu.Unlock()
			if cancel != nil {
				cancel()
			}
			waitOnce.Do(func() { close(waitCh) })
		},
	}
	exec := NewExecutor(cfg)
	if err := exec.Install(doc); err != nil {
		t.Fatalf("install doc: %v", err)
	}
	account := identityForIssue890()
	firstKey := StateKey("chat", account, "12345", "first")
	secondKey := StateKey("chat", account, "12345", "second")

	firstEv := executorEvent(event.KindGroupMessage, "first", "cancel-claim-1")
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- exec.ExecuteEvent(engine.NewContext(context.Background(), firstEv, emit))
	}()
	<-started

	secondCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelMu.Lock()
	cancelSecond = cancel
	cancelMu.Unlock()
	secondEv := executorEvent(event.KindGroupMessage, "second", "cancel-claim-2")
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- exec.ExecuteEvent(engine.NewContext(secondCtx, secondEv, emit))
	}()
	<-waitCh
	if err := <-secondDone; err != nil {
		t.Fatalf("canceled waiting event: %v", err)
	}
	if got := exec.Stats().Runs["r"]; got != 1 {
		t.Fatalf("runs after canceled wait = %d, want 1 (only first event)", got)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first event: %v", err)
	}
	if raw, err := store.Get(t.Context(), DefaultNamespace, firstKey); err != nil || string(raw) != "done" {
		t.Fatalf("first state = %q, %v; want done", raw, err)
	}
	if _, err := store.Get(t.Context(), DefaultNamespace, secondKey); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("canceled event wrote state before retry: %v", err)
	}

	// 取消等待不得残留 claim：同一事件重试必须真正执行一次。
	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), secondEv, emit)); err != nil {
		t.Fatalf("retry after canceled wait: %v", err)
	}
	if raw, err := store.Get(t.Context(), DefaultNamespace, secondKey); err != nil || string(raw) != "done" {
		t.Fatalf("retry state = %q, %v; want done", raw, err)
	}
	if got := exec.Stats().Runs["r"]; got != 2 {
		t.Fatalf("runs after retry = %d, want 2", got)
	}
	callsMu.Lock()
	firstCalls := calls["/first"]
	secondCalls := calls["/second"]
	callsMu.Unlock()
	if firstCalls != 1 || secondCalls != 1 {
		t.Fatalf("http calls after retry = first:%d second:%d, want 1/1", firstCalls, secondCalls)
	}

	// 已实际执行的规则仍按 dedup claim 抑制重复事件。
	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), secondEv, emit)); err != nil {
		t.Fatalf("duplicate after executed retry: %v", err)
	}
	if got := exec.Stats().Runs["r"]; got != 2 {
		t.Fatalf("runs after duplicate = %d, want 2", got)
	}
	callsMu.Lock()
	secondCalls = calls["/second"]
	callsMu.Unlock()
	if secondCalls != 1 {
		t.Fatalf("duplicate executed retry again: second calls = %d, want 1", secondCalls)
	}
}

func TestExecutorCanceledBeforeAcquireLeavesNoClaimOrRun890(t *testing.T) {
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id":      "r",
			"trigger": eventTrigger("group_message"),
			"actions": []any{
				map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "k", "value": "done"},
			},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "canceled-before-acquire")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := exec.ExecuteEvent(engine.NewContext(canceled, ev, emit)); err != nil {
		t.Fatalf("canceled event: %v", err)
	}
	account := identityForIssue890()
	key := StateKey("chat", account, "12345", "k")
	if got := exec.Stats().Runs["r"]; got != 0 {
		t.Fatalf("runs after canceled acquire = %d, want 0", got)
	}
	if _, err := exec.cfg.Store.Get(t.Context(), DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("canceled acquire wrote state: %v", err)
	}
	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
		t.Fatalf("retry event: %v", err)
	}
	if raw, err := exec.cfg.Store.Get(t.Context(), DefaultNamespace, key); err != nil || string(raw) != "done" {
		t.Fatalf("retry state = %q, %v; want done", raw, err)
	}
	if got := exec.Stats().Runs["r"]; got != 1 {
		t.Fatalf("runs after retry = %d, want 1", got)
	}
}

func TestRateTrackerKeysByKeyAndWindowWithPerEntryExpiry890(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	t.Run("same key different windows are independent", func(t *testing.T) {
		tracker := newRateTracker(16)
		if !tracker.allow("k", 1, time.Hour, t0) {
			t.Fatal("first hour-window event rejected")
		}
		if tracker.allow("k", 1, time.Hour, t0) {
			t.Fatal("second hour-window event allowed, want limited")
		}
		if !tracker.allow("k", 1, 10*time.Millisecond, t0) {
			t.Fatal("short-window event rejected by unrelated long-window entry")
		}
		if tracker.allow("k", 1, 10*time.Millisecond, t0.Add(time.Millisecond)) {
			t.Fatal("short-window limit not enforced")
		}
		if tracker.allow("k", 1, time.Hour, t0.Add(20*time.Millisecond)) {
			t.Fatal("long-window limit reset by short-window bucket change")
		}
		if !tracker.allow("k", 1, 10*time.Millisecond, t0.Add(20*time.Millisecond)) {
			t.Fatal("short window did not reset after its own window")
		}
		if !tracker.allow("k", 1, time.Hour, t0.Add(time.Hour)) {
			t.Fatal("long window did not reset after one hour")
		}
	})

	t.Run("prune drops expired entries without removing live other windows", func(t *testing.T) {
		tracker := newRateTracker(2)
		if !tracker.allow("a", 1, 10*time.Millisecond, t0) {
			t.Fatal("entry a rejected")
		}
		if !tracker.allow("b", 1, time.Hour, t0) {
			t.Fatal("entry b rejected")
		}
		now := t0.Add(20 * time.Millisecond)
		if !tracker.allow("c", 1, 10*time.Millisecond, now) {
			t.Fatal("entry c rejected")
		}
		// b 的 1h 窗口仍未过期，不能被 c 的 10ms 窗口清理误删。
		if tracker.allow("b", 1, time.Hour, now) {
			t.Fatal("live 1h entry was pruned by another window's prune")
		}
	})

	t.Run("invalid limits and windows are no-ops", func(t *testing.T) {
		tracker := newRateTracker(4)
		if !tracker.allow("k", 0, time.Second, t0) ||
			!tracker.allow("k", -1, time.Second, t0) ||
			!tracker.allow("k", 1, 0, t0) ||
			!tracker.allow("k", 1, -time.Second, t0) {
			t.Fatal("zero/negative limits or windows must be permissive no-ops")
		}
	})

	t.Run("invalid rate config rejected at validation", func(t *testing.T) {
		for _, cond := range []map[string]any{
			{"type": "rate", "limit": 0, "window": "1m"},
			{"type": "rate", "limit": 1, "window": "1ms"},
			{"type": "rate", "limit": -1, "window": "1m"},
		} {
			rule := mapRule(eventTrigger("group_message"), replyAction("x"))
			rule["conditions"] = []any{cond}
			if _, err := ParseConfig(baseDoc(rule), "plugins.workflow"); err == nil {
				t.Fatalf("invalid rate condition %+v accepted, want validation error", cond)
			}
		}
	})
}

func TestExecutorRateLimitSameKeyMultipleWindowsEnforced890(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	virtual := clock.NewVirtual(t0)
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id":      "r",
			"trigger": eventTrigger("group_message"),
			"conditions": []any{
				map[string]any{"type": "rate", "limit": 1, "window": "1h", "rate_key": "rule"},
				map[string]any{"type": "rate", "limit": 1, "window": "10ms", "rate_key": "rule"},
			},
			"actions": []any{replyAction("hit")},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Clock = virtual })
	send := func(dedup string) {
		t.Helper()
		ev := executorEvent(event.KindGroupMessage, "hi", dedup)
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
			t.Fatalf("event %s: %v", dedup, err)
		}
	}
	send("rate-window-1")
	if emit.count() != 1 {
		t.Fatalf("effects after first event = %d, want 1", emit.count())
	}
	send("rate-window-2")
	if emit.count() != 1 {
		t.Fatalf("effects after second event = %d, want 1 (1h limit)", emit.count())
	}
	if err := virtual.Advance(20 * time.Millisecond); err != nil {
		t.Fatalf("advance 20ms: %v", err)
	}
	send("rate-window-3")
	if emit.count() != 1 {
		t.Fatalf("effects after short-window reset = %d, want 1 (1h limit still active)", emit.count())
	}
	if got := exec.Stats().Limits["rate"]; got != 2 {
		t.Fatalf("rate limit counts = %d, want 2", got)
	}
	if err := virtual.Advance(time.Hour); err != nil {
		t.Fatalf("advance 1h: %v", err)
	}
	send("rate-window-4")
	if emit.count() != 2 {
		t.Fatalf("effects after both windows reset = %d, want 2", emit.count())
	}
}

func TestExecutorConcurrentEventsSameRateKeyEnforceLimit890(t *testing.T) {
	virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id":      "r",
			"trigger": eventTrigger("group_message"),
			"conditions": []any{
				map[string]any{"type": "rate", "limit": 1, "window": "1m", "rate_key": "rule"},
			},
			"actions": []any{replyAction("hit")},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Clock = virtual })
	const workers = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			ev := executorEvent(event.KindGroupMessage, "hi", "rate-concurrent-"+string(rune('a'+n)))
			if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
				t.Errorf("event %d: %v", n, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := emit.count(); got != 1 {
		t.Fatalf("effects under concurrent rate limit = %d, want 1", got)
	}
	if got := exec.Stats().Limits["rate"]; got != workers-1 {
		t.Fatalf("rate limit counts = %d, want %d", got, workers-1)
	}
}

func TestExpressionDefaultReturnsTruthyActualValueElseFallback890(t *testing.T) {
	limits := EvalLimits{MaxSteps: 100, MaxOutputBytes: 256}
	cases := []struct {
		name     string
		value    any
		want     any
		wantText string
	}{
		{name: "truthy string", value: "actual", want: "actual"},
		{name: "empty string", value: "", want: "fallback"},
		{name: "truthy bool", value: true, want: true},
		{name: "false bool", value: false, want: "fallback"},
		{name: "truthy number", value: 5, want: 5},
		{name: "zero number", value: 0, want: "fallback"},
		{name: "nil", value: nil, want: "fallback"},
		{name: "empty list", value: []any{}, want: "fallback"},
		{name: "non-empty list", value: []any{"x"}, want: []any{"x"}, wantText: "[x]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evalFunction("default", []any{"fallback", tc.value})
			if err != nil {
				t.Fatalf("default(%v): %v", tc.value, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("default(fallback, %#v) = %#v, want %#v", tc.value, got, tc.want)
			}
			tmpl, err := RenderTemplate(`{{ default "fallback" .value }}`, map[string]any{"value": tc.value}, limits)
			if err != nil {
				t.Fatalf("RenderTemplate(%v): %v", tc.value, err)
			}
			wantText := tc.wantText
			if wantText == "" {
				wantText = stringify(tc.want)
			}
			if tmpl != wantText {
				t.Fatalf("RenderTemplate default = %q, want %q", tmpl, wantText)
			}
		})
	}

	data := map[string]any{"value": "actual", "empty": ""}
	piped, err := RenderTemplate(`{{ .value | default "fallback" }}|{{ .empty | default "fallback" }}`, data, limits)
	if err != nil {
		t.Fatalf("pipeline default template: %v", err)
	}
	if piped != "actual|fallback" {
		t.Fatalf("pipeline default = %q, want %q", piped, "actual|fallback")
	}
	result, err := EvalExpression(`default("fallback", .value) == "actual" and default("fallback", .empty) == "fallback"`, data, limits)
	if err != nil || result != true {
		t.Fatalf("expression default result = %v, err = %v; want true", result, err)
	}
}

func TestPreviewStoreRedactedDiffsRedactsBeforeTruncating890(t *testing.T) {
	ctx := t.Context()
	secret := strings.Repeat("Zx9", 70) // 210-byte secret crossing the 128-byte preview boundary
	prefix100 := strings.Repeat("p", 100)
	prefix200 := strings.Repeat("x", 200)
	base := state.NewMemory()
	preview := NewPreviewStore(base)
	if err := base.Put(ctx, "ns", "before-key", []byte(prefix100+secret)); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "ns", "before-key", []byte("small-after")); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "ns", "after-key", []byte(prefix100+secret)); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "ns", "long-prefix", []byte(prefix200+secret)); err != nil {
		t.Fatal(err)
	}
	redactor := NewRedactor(secret)
	diffs := preview.RedactedDiffs(redactor)
	if len(diffs) != 3 {
		t.Fatalf("redacted diffs = %d, want 3: %+v", len(diffs), diffs)
	}
	wantBefore := prefix100 + redactedPlaceholder
	if diffs[0].Before != wantBefore {
		t.Fatalf("Before = %q, want %q", diffs[0].Before, wantBefore)
	}
	if diffs[0].After != "small-after" {
		t.Fatalf("After = %q, want small-after", diffs[0].After)
	}
	if diffs[1].After != wantBefore {
		t.Fatalf("After = %q, want %q", diffs[1].After, wantBefore)
	}
	wantLong := strings.Repeat("x", 128) + "…"
	if diffs[2].After != wantLong {
		t.Fatalf("long prefix After = %q (len=%d), want redacted-then-truncated", diffs[2].After, len(diffs[2].After))
	}
	for _, diff := range diffs {
		for _, value := range []string{diff.Before, diff.After} {
			if strings.Contains(value, secret) || strings.Contains(value, secret[:8]) {
				t.Fatalf("redacted diff leaked secret fragment: %q", value)
			}
		}
	}
	again := preview.RedactedDiffs(redactor)
	if !reflect.DeepEqual(diffs, again) {
		t.Fatalf("RedactedDiffs is not deterministic: %+v vs %+v", diffs, again)
	}
}
