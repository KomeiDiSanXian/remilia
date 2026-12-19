package replay

import (
	"bytes"
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/workflow"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type workflowReplayState struct {
	state.Store
	writes atomic.Int64
}

func (s *workflowReplayState) touch() { s.writes.Add(1) }

func (s *workflowReplayState) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	s.touch()
	return s.Store.Put(ctx, ns, key, value, opts...)
}

func (s *workflowReplayState) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	ok, err := s.Store.CAS(ctx, ns, key, old, new)
	if ok {
		s.touch()
	}
	return ok, err
}

func (s *workflowReplayState) Delete(ctx context.Context, ns, key string) error {
	s.touch()
	return s.Store.Delete(ctx, ns, key)
}

func (s *workflowReplayState) DeleteIf(ctx context.Context, ns, key string, old []byte) (bool, error) {
	if ext, ok := s.Store.(state.CondDelete); ok {
		removed, err := ext.DeleteIf(ctx, ns, key, old)
		if removed {
			s.touch()
		}
		return removed, err
	}
	return state.DeleteIf(ctx, s.Store, ns, key, old)
}

type failingHTTPClient struct{ calls *atomic.Int64 }

func (c failingHTTPClient) Client(string) *http.Client {
	return &http.Client{Transport: roundTripperCounter(c)}
}

type roundTripperCounter struct{ calls *atomic.Int64 }

func (r roundTripperCounter) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, http.ErrAbortHandler
}

func workflowReplayOptions(t *testing.T, start time.Time) (Options, *workflowReplayState, *atomic.Int64) {
	t.Helper()
	opts := testOptions(t)
	cfg := opts.Config
	cfg.Plugins = map[string]map[string]any{
		"workflow": {
			"version": 1,
			"secrets": map[string]any{"api": "replay-secret-440"},
			"rules": []any{
				map[string]any{
					"id":      "event-rule",
					"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
					"actions": []any{
						map[string]any{"type": "reply", "text": "replay {{ .content }}"},
						map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "seen", "value": "1"},
						map[string]any{"type": "http", "url": "https://example.invalid/hook", "headers": map[string]any{"Authorization": "Bearer secret://api"}},
						map[string]any{"type": "egress", "text": "egress {{ .content }}"},
					},
				},
				map[string]any{
					"id":      "timer-rule",
					"trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": "scheduled"},
					"actions": []any{map[string]any{"type": "send", "text": "tick"}},
				},
			},
		},
	}
	registry := plugin.NewRegistry()
	if err := registry.Register(workflow.New); err != nil {
		t.Fatalf("register workflow: %v", err)
	}
	var httpCalls atomic.Int64
	opts.Deps = app.Deps{
		Registry:   registry,
		HTTPClient: failingHTTPClient{calls: &httpCalls},
	}
	st := &workflowReplayState{Store: state.NewMemory()}
	opts.State = st
	opts.From = start
	opts.To = start.Add(2 * time.Minute)
	opts.Historian = testHistorian{
		{Receipt: "r-1", Seq: 1, Raw: transport.RawEvent{Payload: []byte("hello")}, ReceivedAt: start},
	}
	opts.Deterministic = true
	opts.Seed = 440
	opts.VirtualStart = start
	opts.VirtualEnd = start.Add(2 * time.Minute)
	return opts, st, &httpCalls
}

func TestRunWorkflowOfflineDryRunReportsPlansWithoutSideEffects(t *testing.T) {
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	time.Local = time.FixedZone("A", 8*3600)
	opts, st, httpCalls := workflowReplayOptions(t, start)
	first, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run first: %v", err)
	}
	if st.writes.Load() != 0 {
		t.Fatalf("offline dry-run mutated base state: writes=%d", st.writes.Load())
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("offline dry-run performed HTTP calls: %d", httpCalls.Load())
	}
	if first.Summary.Effects != 0 || len(first.Events) != 1 || len(first.Events[0].Effects) != 0 {
		t.Fatalf("offline dry-run emitted effects: summary=%+v events=%+v", first.Summary, first.Events)
	}
	if first.Workflow == nil || !first.Workflow.Offline || !first.Workflow.DryRun {
		t.Fatalf("workflow report missing offline metadata: %+v", first.Workflow)
	}
	if len(first.Workflow.Plans) != 3 {
		t.Fatalf("workflow plans = %d (%+v), want event + two deterministic timer plans", len(first.Workflow.Plans), first.Workflow.Plans)
	}
	eventPlan := first.Workflow.Plans[0]
	if eventPlan.RuleID != "event-rule" || eventPlan.Status != "planned" || len(eventPlan.Actions) != 4 {
		t.Fatalf("event plan = %+v", eventPlan)
	}
	if len(eventPlan.Diffs) != 1 || eventPlan.Diffs[0].After != "1" {
		t.Fatalf("event plan state diffs = %+v", eventPlan.Diffs)
	}
	for _, plan := range first.Workflow.Plans[1:] {
		if plan.RuleID != "timer-rule" || plan.Status != "planned" || len(plan.Actions) != 1 {
			t.Fatalf("timer plan = %+v", plan)
		}
	}
	if first.Workflow.Plans[1].At.Equal(first.Workflow.Plans[2].At) {
		t.Fatalf("timer plans share timestamp: %+v", first.Workflow.Plans[1:])
	}

	// 跨时区确定性：相同历史/seed/虚拟时间产生字节一致的报告（含 workflow 计划）。
	time.Local = time.FixedZone("B", -5*3600)
	opts2, st2, httpCalls2 := workflowReplayOptions(t, start)
	second, err := Run(context.Background(), opts2)
	if err != nil {
		t.Fatalf("Run second: %v", err)
	}
	if st2.writes.Load() != 0 || httpCalls2.Load() != 0 {
		t.Fatalf("second run side effects: state=%d http=%d", st2.writes.Load(), httpCalls2.Load())
	}
	rawFirst, err := MarshalReport(first)
	if err != nil {
		t.Fatal(err)
	}
	rawSecond, err := MarshalReport(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rawFirst, rawSecond) {
		t.Fatalf("deterministic workflow replay reports differ:\n%s\n%s", rawFirst, rawSecond)
	}
	if bytes.Contains(rawFirst, []byte("replay-secret-440")) {
		t.Fatalf("workflow replay report leaked secret: %s", rawFirst)
	}
}
