package workflow

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// 回归 #567：显式空字符串状态条件不得恒真；缺失 key 时 equals: "" 不触发，
// 存在空值时 equals: "" 命中、not_equals: "" 不命中。
func TestWorkflowExplicitEmptyStringConditionSemantics567(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id":      "eq-empty",
			"trigger": triggerCommand("probe-eq"),
			"conditions": listOf(map[string]any{
				"type": "state", "key": "flag", "scope": "chat", "equals": "",
			}),
			"actions": listOf(actionReply("eq-empty-hit")),
		},
		map[string]any{
			"id":      "ne-empty",
			"trigger": triggerCommand("probe-ne"),
			"conditions": listOf(map[string]any{
				"type": "state", "key": "flag", "scope": "chat", "not_equals": "",
			}),
			"actions": listOf(actionReply("ne-empty-hit")),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg})
	key := coreworkflow.StateKey("chat", h.account, "12345", "flag")

	process := func(content, id string) {
		t.Helper()
		ev := eventWithDedup(eventOf(event.KindGroupMessage, content), id, id)
		if err := processEvent(h, ev); err != nil {
			t.Fatalf("process %s: %v", content, err)
		}
	}

	// 1. key 缺失：equals: "" 不得触发（旧实现恒真）。
	process("/probe-eq", "eq-absent")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 0 {
		t.Fatalf("equals empty matched absent key: effects=%v", got)
	}
	// 2. key 缺失：not_equals: "" 为 true（缺失不等于空值）。
	process("/probe-ne", "ne-absent")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "ne-empty-hit" {
		t.Fatalf("not_equals empty absent effects=%v, want [ne-empty-hit]", got)
	}
	// 3. 存在空值：equals: "" 命中；not_equals: "" 不命中（旧实现恒真导致误触发）。
	if err := h.state.Put(t.Context(), coreworkflow.DefaultNamespace, key, []byte{}); err != nil {
		t.Fatalf("seed empty state: %v", err)
	}
	process("/probe-eq", "eq-empty")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "eq-empty-hit" {
		t.Fatalf("equals empty existing empty effects=%v, want trailing eq-empty-hit", got)
	}
	process("/probe-ne", "ne-empty")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 {
		t.Fatalf("not_equals empty matched existing empty: effects=%v", got)
	}
	// 4. 存在非空值：equals: "" 不命中；not_equals: "" 命中。
	if err := h.state.Put(t.Context(), coreworkflow.DefaultNamespace, key, []byte("x")); err != nil {
		t.Fatalf("seed non-empty state: %v", err)
	}
	process("/probe-eq", "eq-nonempty")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 {
		t.Fatalf("equals empty matched non-empty value: effects=%v", got)
	}
	process("/probe-ne", "ne-nonempty")
	if got := effectTexts(h.emitter.snapshot()); len(got) != 3 || got[2] != "ne-empty-hit" {
		t.Fatalf("not_equals empty non-empty effects=%v, want trailing ne-empty-hit", got)
	}
}

// incrementBarrierStore 让目标 key 的前 parties 次并发 Get 同步返回同一旧值，
// 用于确定性地暴露旧 Get+Put 实现的丢失更新（不使用 time.Sleep）。
type incrementBarrierStore struct {
	state.Store
	ns      string
	key     string
	parties int

	mu       sync.Mutex
	arrived  int
	released chan struct{}
}

func newIncrementBarrierStore(inner state.Store, parties int, ns, key string) *incrementBarrierStore {
	return &incrementBarrierStore{
		Store:    inner,
		ns:       ns,
		key:      key,
		parties:  parties,
		released: make(chan struct{}),
	}
}

func (s *incrementBarrierStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	value, err := s.Store.Get(ctx, ns, key)
	if ns != s.ns || key != s.key {
		return value, err
	}
	s.mu.Lock()
	if s.arrived >= s.parties {
		s.mu.Unlock()
		return value, err
	}
	s.arrived++
	if s.arrived == s.parties {
		close(s.released)
	}
	released := s.released
	s.mu.Unlock()
	select {
	case <-released:
		return value, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *incrementBarrierStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

// 回归 #567：完整 Engine/Middleware/Workflow 链路上并发事件递增账号计数器，
// 必须得到精确总和且不丢更新。
func TestWorkflowConcurrentEventsIncrementAccountCounter567(t *testing.T) {
	const workers = 8
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	fullKey := coreworkflow.StateKey("account", account, "12345", "counter")
	cfg := buildConfig(map[string]any{
		"id":      "count",
		"trigger": triggerEvent("group_message"),
		"actions": listOf(map[string]any{
			"type": "state", "op": "increment", "scope": "account", "key": "counter", "delta": 1,
		}),
	})
	cfg["limits"] = map[string]any{"max_concurrency": workers}

	barrier := newIncrementBarrierStore(state.NewMemory(), workers, coreworkflow.DefaultNamespace, fullKey)
	h := newHarness(t, harnessOptions{config: cfg, store: barrier})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			ev := eventWithDedup(eventOf(event.KindGroupMessage, "hello"), fmt.Sprintf("evt-concurrent-%d", i), fmt.Sprintf("dedup-concurrent-%d", i))
			ev.Chat.ID = fmt.Sprintf("chat-%d", i)
			<-start
			if err := h.engine.Process(engine.WithEmitter(ctx, h.emitter), ev); err != nil {
				errCh <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent process: %v", err)
	}
	raw, err := h.state.Get(context.Background(), coreworkflow.DefaultNamespace, fullKey)
	if err != nil {
		t.Fatalf("read final counter: %v", err)
	}
	want := strconv.Itoa(workers)
	if string(raw) != want {
		t.Fatalf("concurrent account counter = %q, want %q", raw, want)
	}
	if got := h.workflow.Stats().Runs["count"]; got != workers {
		t.Fatalf("rule runs = %d, want %d", got, workers)
	}
	if got := len(h.workflow.DeadLetters()); got != 0 {
		t.Fatalf("dead letters = %v, want none", h.workflow.DeadLetters())
	}
	if got := h.workflow.Stats().Failures["count"]; got != 0 {
		t.Fatalf("rule failures = %d, want 0", got)
	}
}
