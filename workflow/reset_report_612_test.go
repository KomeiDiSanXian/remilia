package workflow

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

func resetReportDoc612(t *testing.T, dryRun bool) *Document {
	return executorDoc(t, map[string]any{
		"version": 1,
		"dry_run": dryRun,
		"rules": []any{
			map[string]any{
				"id": "r1", "priority": 10,
				"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{
					map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "counter", "value": "1"},
				},
			},
			map[string]any{
				"id": "r2", "priority": 20,
				"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
				"actions": []any{
					map[string]any{"type": "reply", "text": "second"},
					map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "flag", "value": "on"},
				},
			},
		},
	})
}

// 回归 #612：ResetReport 必须同时清空执行器事件规则 claim 与预览层 dedup claim，
// 使同一事件 reset 后重新预览与首次运行一致；单次预览内重复事件仍被抑制。
func TestExecutorResetReportClearsEventRuleDedupClaims612(t *testing.T) {
	doc := resetReportDoc612(t, true)
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "same-event-612")

	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("first ExecuteEvent: %v", err)
	}
	first := exec.Report()
	if len(first.Plans) != 2 {
		t.Fatalf("first run plans = %d, want 2: %+v", len(first.Plans), first.Plans)
	}
	for i, plan := range first.Plans {
		if plan.Status != "planned" || len(plan.Actions) == 0 {
			t.Fatalf("first run plan[%d] = %+v, want planned with actions", i, plan)
		}
	}
	if len(first.Plans[0].Diffs) != 1 || first.Plans[0].Diffs[0].After != "1" {
		t.Fatalf("first run r1 diffs = %+v, want set counter=1", first.Plans[0].Diffs)
	}
	firstPlans := append([]PlanRecord(nil), first.Plans...)

	// 同一次预览运行内，重复事件仍被去重抑制。
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("duplicate ExecuteEvent: %v", err)
	}
	duplicate := exec.Report()
	if len(duplicate.Plans) != 4 {
		t.Fatalf("plans after in-run duplicate = %d, want 4: %+v", len(duplicate.Plans), duplicate.Plans)
	}
	for i := 2; i < 4; i++ {
		plan := duplicate.Plans[i]
		if plan.Status != "skipped" || len(plan.Actions) != 0 || len(plan.Diffs) != 0 ||
			!hasPlanError(plan, "duplicate event suppressed by dedup") {
			t.Fatalf("duplicate plan[%d] = %+v, want skipped duplicate with no actions/diffs", i, plan)
		}
	}

	exec.SetLastValidationErrors([]string{"stale validation error"})
	exec.ResetReport()
	cleared := exec.Report()
	if len(cleared.Plans) != 0 || len(cleared.ValidationErrors) != 0 {
		t.Fatalf("report after ResetReport = %+v, want no plans/errors", cleared)
	}
	if got := len(exec.PreviewStore().Diffs()); got != 0 {
		t.Fatalf("preview diffs after ResetReport = %d, want 0", got)
	}
	if got := exec.PreviewStore().Mark(); got != 0 {
		t.Fatalf("preview mark after ResetReport = %d, want 0", got)
	}
	// 重复 ResetReport 安全幂等。
	exec.ResetReport()

	for cycle := range 2 {
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("replay ExecuteEvent cycle %d: %v", cycle, err)
		}
		replayed := exec.Report()
		if !reflect.DeepEqual(firstPlans, replayed.Plans) {
			t.Fatalf("cycle %d plans after reset = %+v, want identical to first run %+v",
				cycle, replayed.Plans, firstPlans)
		}
		if len(replayed.ValidationErrors) != 0 {
			t.Fatalf("cycle %d validation errors = %v, want none", cycle, replayed.ValidationErrors)
		}
		exec.ResetReport()
	}
}

func hasPlanError(plan PlanRecord, needle string) bool {
	for _, item := range plan.Errors {
		if strings.Contains(item, needle) {
			return true
		}
	}
	return false
}

// 回归 #612：同一预览运行内多事件/多规则分别记录 claim，reset 后每个事件都可重放，
// 且其他事件在 run 内不因另一事件已 claim 而被误判重复。
func TestExecutorResetReportClearsMultipleEventAndRuleClaims612(t *testing.T) {
	doc := resetReportDoc612(t, true)
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev1 := executorEvent(event.KindGroupMessage, "hi", "event-1")
	ev2 := executorEvent(event.KindGroupMessage, "hi", "event-2")

	for _, ev := range []event.Event{ev1, ev2} {
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent %s: %v", ev.DedupKey, err)
		}
	}
	if got := len(exec.Report().Plans); got != 4 {
		t.Fatalf("plans for two events = %d, want 4", got)
	}
	exec.ResetReport()
	for _, ev := range []event.Event{ev1, ev2} {
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("replay ExecuteEvent %s: %v", ev.DedupKey, err)
		}
	}
	plans := exec.Report().Plans
	if len(plans) != 4 {
		t.Fatalf("replayed plans = %d, want 4", len(plans))
	}
	for i, plan := range plans {
		if plan.Status != "planned" || len(plan.Actions) == 0 || len(plan.Diffs) == 0 {
			t.Fatalf("replayed plan[%d] = %+v, want planned with actions/diffs", i, plan)
		}
	}
}

// 回归 #612：reload（Install）同样不得遗留旧文档/旧预览的 claim。
func TestExecutorInstallResetsDryRunClaimsOnReload612(t *testing.T) {
	doc := resetReportDoc612(t, true)
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "reload-event")

	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("first ExecuteEvent: %v", err)
	}
	if got := len(exec.Report().Plans); got != 2 {
		t.Fatalf("initial plans = %d, want 2", got)
	}
	if err := exec.Install(doc); err != nil {
		t.Fatalf("Install reload: %v", err)
	}
	if got := len(exec.Report().Plans); got != 0 {
		t.Fatalf("plans after Install = %d, want 0", got)
	}
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("ExecuteEvent after reload: %v", err)
	}
	plans := exec.Report().Plans
	if len(plans) != 2 {
		t.Fatalf("plans after reload replay = %d, want 2", len(plans))
	}
	for i, plan := range plans {
		if plan.Status != "planned" || len(plan.Diffs) == 0 {
			t.Fatalf("reload replay plan[%d] = %+v, want planned with diffs", i, plan)
		}
	}
}

// 回归 #612：取消的预览 run 经过 reset 后不残留 claim，下一次运行正常处理。
func TestExecutorResetReportClearsCanceledRunClaims612(t *testing.T) {
	doc := resetReportDoc612(t, true)
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit)
	ev := executorEvent(event.KindGroupMessage, "hi", "canceled-event")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := exec.ExecuteEvent(engine.NewContext(canceled, ev, emit)); err != nil {
		t.Fatalf("canceled ExecuteEvent: %v", err)
	}
	exec.ResetReport()
	if got := len(exec.Report().Plans); got != 0 {
		t.Fatalf("plans after reset = %d, want 0", got)
	}
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("replay after canceled run: %v", err)
	}
	plans := exec.Report().Plans
	if len(plans) != 2 {
		t.Fatalf("plans after canceled run reset = %d, want 2", len(plans))
	}
	for i, plan := range plans {
		if plan.Status != "planned" || len(plan.Diffs) == 0 {
			t.Fatalf("plan[%d] after canceled reset = %+v, want planned with diffs", i, plan)
		}
	}
}

// 回归 #612 兼容性：非 dry-run 的事件规则 claim 与 TTL 窗口保持原语义。
func TestExecutorLiveDedupClaimsAndTTLRemainUnchanged612(t *testing.T) {
	virtual := clock.NewVirtual(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
	doc := executorDoc(t, map[string]any{
		"version": 1,
		"rules": []any{map[string]any{
			"id":      "r",
			"trigger": map[string]any{"type": "event", "kinds": []any{"group_message"}},
			"actions": []any{map[string]any{"type": "reply", "text": "hit"}},
		}},
	})
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Clock = virtual })
	ev := executorEvent(event.KindGroupMessage, "hi", "live-event")

	for i := range 2 {
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent %d: %v", i, err)
		}
	}
	if got := emit.count(); got != 1 {
		t.Fatalf("effects within dedup TTL = %d, want 1", got)
	}
	if err := virtual.Advance(time.Hour); err != nil {
		t.Fatalf("advance clock: %v", err)
	}
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("ExecuteEvent before TTL expiry: %v", err)
	}
	if got := emit.count(); got != 1 {
		t.Fatalf("effects before dedup TTL expiry = %d, want 1", got)
	}
	if err := virtual.Advance(24 * time.Hour); err != nil {
		t.Fatalf("advance clock past TTL: %v", err)
	}
	if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
		t.Fatalf("ExecuteEvent after TTL expiry: %v", err)
	}
	if got := emit.count(); got != 2 {
		t.Fatalf("effects after dedup TTL expiry = %d, want 2", got)
	}
}
