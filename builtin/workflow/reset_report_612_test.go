package workflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func dryRunResetConfig612() map[string]any {
	cfg := buildConfig(
		map[string]any{
			"id": "r1-set", "priority": 10, "trigger": triggerCommand("plan"),
			"actions": listOf(map[string]any{
				"type": "state", "op": "set", "scope": "chat", "key": "counter", "value": "1",
			}),
		},
		map[string]any{
			"id": "r2-inc", "priority": 20, "trigger": triggerCommand("plan"),
			"actions": listOf(map[string]any{
				"type": "state", "op": "increment", "scope": "chat", "key": "counter", "delta": 2,
			}),
		},
	)
	cfg["dry_run"] = true
	return cfg
}

// 回归 #612：builtin 插件链路上 ResetReport 清空 plans/preview/claims 后，
// 同一 dry-run 事件重复预览必须产生与首次一致的计划，/workflow report 同步反映；
// 单次预览内重复事件仍被 middleware dedup 抑制。
func TestWorkflowResetReportReplaysSameDryRunEventAndReport612(t *testing.T) {
	cfg := dryRunResetConfig612()
	h := newHarness(t, harnessOptions{config: cfg})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}
	ev := eventWithDedup(eventOf(event.KindGroupMessage, "/plan"), "evt-plan-612", "dedup-plan-612")
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("first dry-run process: %v", err)
	}
	if h.emitter.count() != 0 {
		t.Fatalf("dry-run emitted effects: %v", effectTexts(h.emitter.snapshot()))
	}
	first := h.workflow.DryRunReport()
	if len(first.Plans) != 2 {
		t.Fatalf("first plans = %d, want 2: %+v", len(first.Plans), first.Plans)
	}
	for i, plan := range first.Plans {
		if plan.Status != "planned" || len(plan.Actions) == 0 || len(plan.Diffs) == 0 {
			t.Fatalf("first plan[%d] = %+v, want planned with actions/diffs", i, plan)
		}
	}
	firstPlans := append([]coreworkflow.PlanRecord(nil), first.Plans...)
	key := coreworkflow.StateKey("chat", h.account, "12345", "counter")
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("dry-run mutated base state: %v", err)
	}

	// 单次预览内重复事件不重复规划。
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("duplicate dry-run process: %v", err)
	}
	if got := len(h.workflow.DryRunReport().Plans); got != 2 {
		t.Fatalf("plans after in-run duplicate = %d, want 2", got)
	}

	h.workflow.ResetReport()
	if report := h.workflow.DryRunReport(); len(report.Plans) != 0 || len(report.ValidationErrors) != 0 {
		t.Fatalf("report after ResetReport = %+v, want cleared", report)
	}
	if got := len(h.workflow.exec.PreviewStore().Diffs()); got != 0 {
		t.Fatalf("preview diffs after ResetReport = %d, want 0", got)
	}
	if got := h.workflow.exec.PreviewStore().Mark(); got != 0 {
		t.Fatalf("preview mark after ResetReport = %d, want 0", got)
	}
	h.workflow.ResetReport()

	// 同一事件 reset 后重放，计划/动作/差异/状态与首次完全一致。
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("replay dry-run process: %v", err)
	}
	replayed := h.workflow.DryRunReport()
	if !reflect.DeepEqual(firstPlans, replayed.Plans) {
		t.Fatalf("plans after reset = %+v, want first-run plans %+v", replayed.Plans, firstPlans)
	}
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("replayed dry-run mutated base state: %v", err)
	}

	// /workflow report 输出同样包含重放后的两条计划与差异。
	reportEv := eventWithDedup(eventOf(event.KindGroupMessage, "/workflow report"), "evt-report-612", "dedup-report-612")
	if err := processEvent(h, reportEv); err != nil {
		t.Fatalf("workflow report command: %v", err)
	}
	texts := effectTexts(h.emitter.snapshot())
	if len(texts) != 1 {
		t.Fatalf("report replies = %d (%v), want 1", len(texts), texts)
	}
	var parsed coreworkflow.Report
	if err := jsonx.Unmarshal([]byte(texts[0]), &parsed); err != nil {
		t.Fatalf("unmarshal /workflow report: %v (%s)", err, texts[0])
	}
	if len(parsed.Plans) != 2 {
		t.Fatalf("command report plans = %d, want 2", len(parsed.Plans))
	}
	if !reflect.DeepEqual(firstPlans, parsed.Plans) {
		t.Fatalf("command report plans = %+v, want first-run plans %+v", parsed.Plans, firstPlans)
	}
	for i, plan := range parsed.Plans {
		if len(plan.Diffs) == 0 {
			t.Fatalf("command report plan[%d] = %+v, want non-empty diffs", i, plan)
		}
	}
	if raw, err := jsonx.Marshal(parsed); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), "duplicate event suppressed by dedup") {
		t.Fatalf("command report unexpectedly contains duplicate suppression: %s", raw)
	}

	// 插件 reload 走同一 Install 清理路径，不遗留旧文档/预览 claim。
	if err := h.workflow.ApplyConfig(cfg); err != nil {
		t.Fatalf("ApplyConfig reload: %v", err)
	}
	if got := len(h.workflow.DryRunReport().Plans); got != 0 {
		t.Fatalf("plans after reload = %d, want 0", got)
	}
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("dry-run process after reload: %v", err)
	}
	afterReload := h.workflow.DryRunReport()
	if !reflect.DeepEqual(firstPlans, afterReload.Plans) {
		t.Fatalf("plans after reload replay = %+v, want first-run plans %+v", afterReload.Plans, firstPlans)
	}
}
