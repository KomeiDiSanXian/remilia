// 回归 #891：workflow FSM 动作与直接 FSM 保存共享同一冲突语义——两个基于
// 同代数会话的并发动作要么串行生效（两个数据键都保留），要么其中一个返回
// 冲突且不得静默覆盖另一个已提交的数据。
package workflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// issue891LoadBarrierStore 让两个并发 FSM load 都先读到同一代原始记录，
// 再放行到各自的 Save，从而确定性复现同代数并发更新（不使用 sleep/时序断言）。
type issue891LoadBarrierStore struct {
	*state.Memory
	targetKey string
	entered   chan struct{}
	release   chan struct{}

	mu    sync.Mutex
	reads int
}

func newIssue891LoadBarrierStore(mem *state.Memory, targetKey string) *issue891LoadBarrierStore {
	return &issue891LoadBarrierStore{
		Memory:    mem,
		targetKey: targetKey,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (s *issue891LoadBarrierStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	raw, err := s.Memory.Get(ctx, namespace, key)
	if namespace != "fsm" || key != s.targetKey {
		return raw, err
	}
	s.mu.Lock()
	if s.reads < 2 {
		s.reads++
		if s.reads == 2 {
			close(s.entered)
		}
		s.mu.Unlock()
		<-s.release
		return raw, err
	}
	s.mu.Unlock()
	return raw, err
}

func TestWorkflowConcurrentFSMActionDetectsConflictOrSerializes891(t *testing.T) {
	ctx := context.Background()
	const targetKey = "onboard/12345/42"
	register := func(m *fsm.Manager) {
		if err := m.Register(fsm.Definition{
			Name: "onboard", Initial: "start", TTL: time.Minute,
			Handler: func(*engine.Context, *fsm.Session) error { return nil },
		}); err != nil {
			t.Fatalf("fsm Register: %v", err)
		}
	}

	base := state.NewMemory()
	seed := fsm.New(base)
	register(seed)
	seedEvent := executorEvent(event.KindGroupMessage, "seed", "issue891-seed")
	if _, err := seed.Begin(ctx, engine.NewContext(ctx, seedEvent, nil), "onboard"); err != nil {
		t.Fatalf("seed Begin: %v", err)
	}

	store := newIssue891LoadBarrierStore(base, targetKey)
	fsmMgr := fsm.New(store)
	register(fsmMgr)

	newDoc := func(key string) *Document {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "next"})},
			fsmRule586(map[string]any{
				"type": "fsm", "machine": "onboard", "state": "next",
				"data": map[string]any{key: "1"},
			}),
		)
		return executorDoc(t, raw)
	}
	execA := newCoreExecutor(t, newDoc("a"), &testEmitter{}, func(cfg *ExecutorConfig) { cfg.FSM = fsmMgr })
	execB := newCoreExecutor(t, newDoc("b"), &testEmitter{}, func(cfg *ExecutorConfig) { cfg.FSM = fsmMgr })

	results := make(chan error, 2)
	for i, exec := range []*Executor{execA, execB} {
		content := []string{"a", "b"}[i]
		ev := executorEvent(event.KindGroupMessage, content, "issue891-"+content)
		go func(exec *Executor) {
			results <- exec.ExecuteEvent(engine.NewContext(ctx, ev, &testEmitter{}))
		}(exec)
	}
	<-store.entered
	close(store.release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("ExecuteEvent returned error: %v", err)
		}
	}

	failures := execA.Stats().Failures["r1"] + execB.Stats().Failures["r1"]
	if failures > 1 {
		t.Fatalf("failures = %d, want 0 or 1", failures)
	}
	readEvent := executorEvent(event.KindGroupMessage, "read", "issue891-read")
	got, err := fsmMgr.Get(ctx, engine.NewContext(ctx, readEvent, nil), "onboard")
	if err != nil {
		t.Fatalf("Get after concurrent workflow FSM actions: %v", err)
	}
	if got.State != "next" {
		t.Fatalf("state = %q, want next", got.State)
	}
	_, hasA := got.Get("a")
	_, hasB := got.Get("b")
	switch failures {
	case 0:
		// 串行化：两个动作都成功，两个数据键都必须保留。
		if !hasA || !hasB {
			t.Fatalf("serialized workflow FSM actions lost data: %#v", got.Data)
		}
	case 1:
		// 冲突检测：恰好一个动作提交成功，另一个被拒绝且不得污染获胜结果。
		if hasA == hasB {
			t.Fatalf("conflicting workflow FSM actions produced invalid merge: %#v", got.Data)
		}
	default:
		t.Fatalf("unexpected failure count %d", failures)
	}
	dead := append(execA.DeadLetters(), execB.DeadLetters()...)
	if int64(len(dead)) != failures {
		t.Fatalf("dead letters = %d, want %d", len(dead), failures)
	}
	if failures == 1 && (dead[0].Status != "error" || dead[0].Error == "") {
		t.Fatalf("conflicting workflow action dead letter = %+v", dead)
	}
}
