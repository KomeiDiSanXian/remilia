package workflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// workflowDedupBarrierStore 仅在目标 Dedup 键的 Get 上同步所有投递方，确保
// 监听者并发进入 middleware.Dedup 的重复快路径；其余状态访问直接透传。
type workflowDedupBarrierStore struct {
	state.Store
	parties int
	ns      string
	key     string

	mu       sync.Mutex
	arrived  int
	released chan struct{}
}

func newWorkflowDedupBarrierStore(inner state.Store, parties int, ns, key string) *workflowDedupBarrierStore {
	return &workflowDedupBarrierStore{
		Store:    inner,
		parties:  parties,
		ns:       ns,
		key:      key,
		released: make(chan struct{}),
	}
}

func (s *workflowDedupBarrierStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	value, err := s.Store.Get(ctx, ns, key)
	if ns != s.ns || key != s.key {
		return value, err
	}
	s.mu.Lock()
	s.arrived++
	if s.arrived == s.parties {
		close(s.released)
	}
	s.mu.Unlock()
	select {
	case <-s.released:
		return value, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *workflowDedupBarrierStore) CASWithTTL(ctx context.Context, ns, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return state.CASWithTTL(ctx, s.Store, ns, key, old, new, ttl)
}

// 修复 #540：同一事件并发/重投经过 middleware.Dedup 时，工作流规则与副作用
// 只执行一次。
func TestWorkflowConcurrentDuplicateEventThroughDedupExecutesOnce(t *testing.T) {
	const workers = 8
	const dedupKey = "workflow-concurrent-dedup"
	cfg := buildConfig(
		map[string]any{
			"id": "once", "trigger": triggerEvent("group_message"),
			"actions": listOf(actionReply("once")),
		},
	)
	store := newWorkflowDedupBarrierStore(
		state.NewMemory(), workers,
		coreworkflow.DedupNamespace, "workflow/events:"+dedupKey,
	)
	h := newHarness(t, harnessOptions{config: cfg, store: store})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}

	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			ev := eventWithDedup(eventOf(event.KindGroupMessage, "hello"), "evt-concurrent", dedupKey)
			errCh <- processEvent(h, ev)
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("process concurrent event: %v", err)
		}
	}
	if got := h.emitter.count(); got != 1 {
		t.Fatalf("concurrent duplicate effects = %d, want 1", got)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "once" {
		t.Fatalf("effects = %v, want [once]", got)
	}
	if got := h.workflow.Stats().Runs["once"]; got != 1 {
		t.Fatalf("rule runs = %d, want 1", got)
	}

	// 顺序重投同样被抑制。
	dup := eventWithDedup(eventOf(event.KindGroupMessage, "hello"), "evt-dup", dedupKey)
	if err := processEvent(h, dup); err != nil {
		t.Fatalf("process duplicate: %v", err)
	}
	if got := h.emitter.count(); got != 1 {
		t.Fatalf("effects after duplicate = %d, want 1", got)
	}
	if got := h.workflow.Stats().Runs["once"]; got != 1 {
		t.Fatalf("rule runs after duplicate = %d, want 1", got)
	}
}
