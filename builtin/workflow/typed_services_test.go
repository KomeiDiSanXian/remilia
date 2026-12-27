package workflow

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// TestWorkflowAIDependencyRefreshesAcrossReloadDisableEnable 验证工作流 AI 动作通过
// WatchDependency 实时解析可选 ai 依赖：reload 换新实例、disable 不再调用旧实例、
// enable 后调用新实例。
func TestWorkflowAIDependencyRefreshesAcrossReloadDisableEnable(t *testing.T) {
	var mu sync.Mutex
	var instances []*fakeAI
	aiFactory := func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion:  "v2",
				Name:        "ai",
				Version:     "1.0.0",
				Description: "test ai service",
				Scope:       plugin.ScopeAccount,
				Source:      plugin.SourceBuiltin,
				Isolation:   plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) {
				mu.Lock()
				ai := &fakeAI{reply: fmt.Sprintf("reply-%d", len(instances)+1)}
				instances = append(instances, ai)
				mu.Unlock()
				return ai, nil
			},
		}
	}
	cfg := buildConfig(map[string]any{
		"id":      "ask",
		"trigger": triggerCommand("ask"),
		"actions": listOf(map[string]any{"type": "ai", "prompt": "hi", "permission": "ai.use"}),
	})
	h := newHarness(t, harnessOptions{config: cfg, extraFactories: []plugin.Factory{aiFactory}})
	instanceAt := func(index int) *fakeAI {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(instances) <= index {
			t.Fatalf("instances len = %d, want > %d", len(instances), index)
		}
		return instances[index]
	}
	fire := func(id string) {
		t.Helper()
		ev := eventWithDedup(eventOf(event.KindGroupMessage, "/ask"), id, id)
		if err := processEvent(h, ev); err != nil {
			t.Fatalf("process %s: %v", id, err)
		}
	}

	fire("ai-dep-1")
	if got := len(instanceAt(0).requests()); got != 1 {
		t.Fatalf("first ai instance requests = %d, want 1", got)
	}

	if err := h.host.ReloadPlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("ReloadPlugin ai: %v", err)
	}
	fire("ai-dep-2")
	if got := len(instanceAt(0).requests()); got != 1 {
		t.Fatalf("old ai instance requests after reload = %d, want 1", got)
	}
	if got := len(instanceAt(1).requests()); got != 1 {
		t.Fatalf("reloaded ai instance requests = %d, want 1", got)
	}

	if err := h.host.DisablePlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("DisablePlugin ai: %v", err)
	}
	fire("ai-dep-3")
	if got := len(instanceAt(0).requests()); got != 1 {
		t.Fatalf("first ai instance requests after disable = %d, want 1", got)
	}
	if got := len(instanceAt(1).requests()); got != 1 {
		t.Fatalf("second ai instance requests after disable = %d, want 1", got)
	}

	if err := h.host.EnablePlugin(context.Background(), "ai"); err != nil {
		t.Fatalf("EnablePlugin ai: %v", err)
	}
	before := len(instanceAt(lenInstances(&mu, &instances) - 1).requests())
	fire("ai-dep-4")
	latest := instanceAt(lenInstances(&mu, &instances) - 1)
	if got := len(latest.requests()); got != before+1 {
		t.Fatalf("re-enabled ai instance requests = %d, want %d", got, before+1)
	}
}

func lenInstances(mu *sync.Mutex, instances *[]*fakeAI) int {
	mu.Lock()
	defer mu.Unlock()
	return len(*instances)
}
