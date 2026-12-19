package workflow

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type testEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *testEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *testEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.effects)
}

func executorDoc(t *testing.T, raw map[string]any) *Document {
	t.Helper()
	doc, err := ParseConfig(raw, "")
	if err != nil {
		t.Fatalf("parse doc: %v", err)
	}
	return doc
}

func executorEvent(kind event.Kind, content, dedup string) event.Event {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	return event.Event{
		Schema: event.SchemaVersion, ID: "evt-" + dedup, DedupKey: dedup, NativeID: "n-" + dedup,
		Tenant: "default", Platform: "onebot", Account: "10001", Kind: kind,
		OccurredAt: now, ReceivedAt: now, Seq: 1,
		Chat:     event.Chat{ID: "12345", IsGroup: kind == event.KindGroupMessage},
		Sender:   event.User{ID: "42", GroupRole: event.GroupRoleMember},
		Segments: []event.Segment{{Type: event.SegmentText, Text: content}},
	}
}

func newCoreExecutor(t *testing.T, doc *Document, emit *testEmitter, opts ...func(*ExecutorConfig)) *Executor {
	t.Helper()
	cfg := ExecutorConfig{
		Store:   state.NewMemory(),
		Engine:  engine.New(),
		Emitter: emit,
		Clock:   clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)),
		Account: identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	exec := NewExecutor(cfg)
	if err := exec.Install(doc); err != nil {
		t.Fatalf("install doc: %v", err)
	}
	return exec
}

func TestExecutorConcurrentDuplicateEventExecutesRuleOnce(t *testing.T) {
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id": "r", "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{map[string]any{"type": "reply", "text": "once"}},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "same-event")
	c := engine.NewContext(context.Background(), ev, emit)
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			if err := exec.ExecuteEvent(c); err != nil {
				t.Errorf("ExecuteEvent: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := emit.count(); got != 1 {
		t.Fatalf("concurrent duplicate effects = %d, want 1", got)
	}
	if runs := exec.Stats().Runs["r"]; runs != 1 {
		t.Fatalf("runs = %d, want 1", runs)
	}
}

func TestExecutorRecursionLoopAndBypassGuards(t *testing.T) {
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"limits":  map[string]any{"max_depth": 2},
		"rules": []any{map[string]any{
			"id": "r", "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{map[string]any{"type": "reply", "text": "hit"}},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "depth-1")
	deepCtx := withWorkflowDepth(context.Background(), 2, nil)
	if err := exec.ExecuteEvent(engine.NewContext(deepCtx, ev, emit)); err != nil {
		t.Fatalf("depth execute: %v", err)
	}
	if emit.count() != 0 {
		t.Fatalf("depth guard did not block: effects=%d", emit.count())
	}
	if got := exec.Stats().Limits["recursion"]; got != 1 {
		t.Fatalf("recursion limit count = %d, want 1", got)
	}
	ev2 := executorEvent(event.KindGroupMessage, "hi", "loop-1")
	loopCtx := withWorkflowDepth(context.Background(), 0, []string{"r"})
	if err := exec.ExecuteEvent(engine.NewContext(loopCtx, ev2, emit)); err != nil {
		t.Fatalf("loop execute: %v", err)
	}
	if emit.count() != 0 {
		t.Fatalf("loop guard did not block: effects=%d", emit.count())
	}
	if got := exec.Stats().Limits["loop"]; got != 1 {
		t.Fatalf("loop limit count = %d, want 1", got)
	}
	ev3 := executorEvent(event.KindGroupMessage, "hi", "bypass-1")
	bypassCtx := WithInvocationBypass(context.Background())
	if err := exec.ExecuteEvent(engine.NewContext(bypassCtx, ev3, emit)); err != nil {
		t.Fatalf("bypass execute: %v", err)
	}
	if emit.count() != 0 {
		t.Fatalf("command bypass did not block workflow re-entry: effects=%d", emit.count())
	}
}

func TestExecutorSemaphoreBoundsConcurrentRuleExecutions(t *testing.T) {
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"limits":  map[string]any{"max_concurrency": 1, "rule_timeout": "5s"},
		"rules": []any{map[string]any{
			"id": "r", "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{map[string]any{"type": "http", "url": "https://example.test/x"}},
		}},
	})
	emit := &testEmitter{}
	started := make(chan struct{})
	release := make(chan struct{})
	waitCh := make(chan struct{})
	var startOnce sync.Once
	var waitOnce sync.Once
	var active, maxActive atomic.Int32
	transport := roundTripperFuncForTest(func(req *http.Request) (*http.Response, error) {
		current := active.Add(1)
		for {
			prev := maxActive.Load()
			if current <= prev || maxActive.CompareAndSwap(prev, current) {
				break
			}
		}
		defer active.Add(-1)
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	cfg := ExecutorConfig{
		Store:   state.NewMemory(),
		Engine:  engine.New(),
		Emitter: emit,
		Clock:   clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)),
		Account: identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"},
		HTTPClient: func(string) *http.Client {
			return &http.Client{Transport: transport}
		},
		OnConcurrencyWait: func() { waitOnce.Do(func() { close(waitCh) }) },
	}
	exec := NewExecutor(cfg)
	if err := exec.Install(doc); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	run := func(dedup string) {
		defer wg.Done()
		ev := executorEvent(event.KindGroupMessage, "hi", dedup)
		c := engine.NewContext(context.Background(), ev, emit)
		if err := exec.ExecuteEvent(c); err != nil {
			t.Errorf("ExecuteEvent: %v", err)
		}
	}
	wg.Add(1)
	go run("ev1")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first HTTP action did not start")
	}
	wg.Add(1)
	go run("ev2")
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("second rule did not wait for concurrency slot")
	}
	close(release)
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent HTTP actions = %d, want 1", got)
	}
	if got := exec.Stats().Limits["concurrency"]; got != 1 {
		t.Fatalf("concurrency wait count = %d, want 1", got)
	}
}

type roundTripperFuncForTest func(*http.Request) (*http.Response, error)

func (f roundTripperFuncForTest) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestExecutorTimerEventDeterministicAndScoped(t *testing.T) {
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id":      "tick",
			"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "chat-{{ .account.account }}"},
			"actions": []any{map[string]any{"type": "send", "text": "tick"}},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	at := time.Date(2026, 12, 19, 9, 1, 0, 0, time.UTC)
	ev1, err := exec.NewTimerEvent("tick", at)
	if err != nil {
		t.Fatalf("timer event: %v", err)
	}
	ev2, err := exec.NewTimerEvent("tick", at)
	if err != nil {
		t.Fatal(err)
	}
	if ev1.ID == "" || ev1.ID != ev2.ID || ev1.DedupKey != ev2.DedupKey {
		t.Fatalf("timer event not deterministic: %+v vs %+v", ev1, ev2)
	}
	if ev1.Kind != event.KindSynthetic || ev1.Chat.ID != "chat-10001" || !ev1.OccurredAt.Equal(at) {
		t.Fatalf("timer event fields = %+v", ev1)
	}
	ev3, err := exec.NewTimerEvent("tick", at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if ev3.DedupKey == ev1.DedupKey {
		t.Fatal("different timer fire time produced same dedup key")
	}
	if _, err := exec.NewTimerEvent("missing", at); err == nil {
		t.Fatal("unknown timer rule accepted")
	}
}

// 回归 #541：多条规则在同一次 dry-run 中写入同一个 key 时，每条规则的计划
// 差异必须精确描述自己这次写入；Delete/Put 循环、重复写同值与后续事件都不得
// 改写更早的计划快照，最终聚合差异仍按 key 保留。
func TestExecutorDryRunPerRuleSameKeyDeletePutAndRepeatedDiffs541(t *testing.T) {
	stateAction := func(op, key, value string) map[string]any {
		action := map[string]any{"type": "state", "op": op, "scope": "chat", "key": key}
		if value != "" {
			action["value"] = value
		}
		return action
	}
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"dry_run": true,
		"rules": []any{
			map[string]any{
				"id": "r1-set", "priority": 1, "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{stateAction("set", "shared", "one")},
			},
			map[string]any{
				"id": "r2-update", "priority": 2, "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{stateAction("set", "shared", "two")},
			},
			map[string]any{
				"id": "r3-delete", "priority": 3, "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{stateAction("delete", "shared", "")},
			},
			map[string]any{
				"id": "r4-recreate", "priority": 4, "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{stateAction("set", "shared", "three")},
			},
			map[string]any{
				"id": "r5-repeat", "priority": 5, "trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{stateAction("set", "shared", "three")},
			},
		},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	key := StateKey("chat", account, "12345", "shared")

	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), executorEvent(event.KindGroupMessage, "hi", "same-key-1"), emit)); err != nil {
		t.Fatalf("first ExecuteEvent: %v", err)
	}
	report := exec.Report()
	if len(report.Plans) != 5 {
		t.Fatalf("plans = %d, want 5: %+v", len(report.Plans), report.Plans)
	}
	wantRules := []string{"r1-set", "r2-update", "r3-delete", "r4-recreate", "r5-repeat"}
	wantDiffs := [][]StateDiff{
		{{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "", After: "one"}},
		{{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "one", After: "two"}},
		{{Namespace: DefaultNamespace, Key: key, Op: "delete", Before: "two", After: ""}},
		{{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "", After: "three"}},
		{{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "three", After: "three"}},
	}
	for i, ruleID := range wantRules {
		if report.Plans[i].RuleID != ruleID {
			t.Fatalf("plan[%d].RuleID = %q, want %q", i, report.Plans[i].RuleID, ruleID)
		}
		assertPreviewStateDiffs541(t, "plan "+ruleID, report.Plans[i].Diffs, wantDiffs[i]...)
	}
	firstPlanDiffs := append([]StateDiff(nil), report.Plans[0].Diffs...)
	assertPreviewStateDiffs541(t, "preview aggregate", exec.PreviewStore().Diffs(),
		StateDiff{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "", After: "three"})
	assertPreviewStateDiffs541(t, "preview change log", exec.PreviewStore().DiffsFrom(0),
		wantDiffs[0][0], wantDiffs[1][0], wantDiffs[2][0], wantDiffs[3][0], wantDiffs[4][0])
	if _, err := exec.cfg.Store.Get(context.Background(), DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("dry-run mutated base store: %v", err)
	}
	if raw, err := exec.PreviewStore().Get(context.Background(), DefaultNamespace, key); err != nil || string(raw) != "three" {
		t.Fatalf("preview final value = %q, %v", raw, err)
	}

	// 第二个事件继续写同一 key：旧计划快照不变，新计划仍显示各自增量。
	if err := exec.ExecuteEvent(engine.NewContext(context.Background(), executorEvent(event.KindGroupMessage, "hi", "same-key-2"), emit)); err != nil {
		t.Fatalf("second ExecuteEvent: %v", err)
	}
	second := exec.Report()
	if len(second.Plans) != 10 {
		t.Fatalf("plans after second event = %d, want 10", len(second.Plans))
	}
	assertPreviewStateDiffs541(t, "earlier plan snapshot after second event", second.Plans[0].Diffs, firstPlanDiffs...)
	assertPreviewStateDiffs541(t, "first rule of second event", second.Plans[5].Diffs,
		StateDiff{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "three", After: "one"})
	assertPreviewStateDiffs541(t, "second rule of second event", second.Plans[6].Diffs,
		StateDiff{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "one", After: "two"})
	assertPreviewStateDiffs541(t, "aggregate after second event", exec.PreviewStore().Diffs(),
		StateDiff{Namespace: DefaultNamespace, Key: key, Op: "set", Before: "", After: "three"})
	if got := len(exec.PreviewStore().DiffsFrom(0)); got != 10 {
		t.Fatalf("change log entries after second event = %d, want 10", got)
	}

	exec.ResetReport()
	if got := len(exec.PreviewStore().Diffs()); got != 0 {
		t.Fatalf("aggregate diffs after ResetReport = %d, want 0", got)
	}
	if got := exec.PreviewStore().Mark(); got != 0 {
		t.Fatalf("mark after ResetReport = %d, want 0", got)
	}
}
