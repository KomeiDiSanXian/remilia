package workflow

import (
	"context"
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
