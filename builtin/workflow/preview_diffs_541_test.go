package workflow

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func previewStateAction541(op, key, value string) map[string]any {
	action := map[string]any{"type": "state", "op": op, "scope": "chat", "key": key}
	if value != "" {
		action["value"] = value
	}
	return action
}

func assertWorkflowDiffs541(t *testing.T, label string, got []coreworkflow.StateDiff, want ...coreworkflow.StateDiff) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %+v, want %+v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s[%d] = %+v, want %+v", label, i, got[i], want[i])
		}
	}
}

func filterPreviewDiffs541(diffs []coreworkflow.StateDiff, namespace, key string) []coreworkflow.StateDiff {
	var out []coreworkflow.StateDiff
	for _, diff := range diffs {
		if diff.Namespace == namespace && diff.Key == key {
			out = append(out, diff)
		}
	}
	return out
}

// 回归 #541：两条顺序规则写同一个 state key 时，dry-run 报告必须保留各自的
// 精确差异；随后写入不得改写更早计划；/workflow report 输出同样的逐规则差异。
func TestWorkflowDryRunReportSequentialRulesSameKeyDiffs541(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "a-first", "priority": 10, "trigger": triggerCommand("go"),
			"actions": listOf(previewStateAction541("set", "shared", "first")),
		},
		map[string]any{
			"id": "b-second", "priority": 20, "trigger": triggerCommand("go"),
			"actions": listOf(previewStateAction541("set", "shared", "second")),
		},
	)
	cfg["dry_run"] = true
	h := newHarness(t, harnessOptions{config: cfg})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
		t.Fatalf("dry-run process: %v", err)
	}
	key := coreworkflow.StateKey("chat", h.account, "12345", "shared")
	wantFirst := coreworkflow.StateDiff{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "", After: "first"}
	wantSecond := coreworkflow.StateDiff{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "first", After: "second"}

	report := h.workflow.DryRunReport()
	if len(report.Plans) != 2 {
		t.Fatalf("plans = %d, want 2: %+v", len(report.Plans), report.Plans)
	}
	if report.Plans[0].RuleID != "a-first" || report.Plans[1].RuleID != "b-second" {
		t.Fatalf("plan rule order = %q, %q", report.Plans[0].RuleID, report.Plans[1].RuleID)
	}
	assertWorkflowDiffs541(t, "first rule diff", report.Plans[0].Diffs, wantFirst)
	assertWorkflowDiffs541(t, "second rule diff", report.Plans[1].Diffs, wantSecond)
	assertWorkflowDiffs541(t, "aggregate shared diff", filterPreviewDiffs541(h.workflow.exec.PreviewStore().Diffs(), coreworkflow.DefaultNamespace, key),
		coreworkflow.StateDiff{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "", After: "second"})
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("dry-run mutated base state: %v", err)
	}

	// 通过 /workflow report 读取到的 JSON 报告也必须包含两条规则的各自差异。
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/workflow report"), "evt-report", "dedup-report")); err != nil {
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
	assertWorkflowDiffs541(t, "command report first rule diff", parsed.Plans[0].Diffs, wantFirst)
	assertWorkflowDiffs541(t, "command report second rule diff", parsed.Plans[1].Diffs, wantSecond)
	// 早期计划的差异在后续写入后仍是快照。
	assertWorkflowDiffs541(t, "original report first rule diff still stable", report.Plans[0].Diffs, wantFirst)
}

// 回归 #541：跨规则的 Delete/Put 循环与重复写同值按每次写入记录；最终聚合
// 差异仍表示每个 key 相对原始状态的净结果。
func TestWorkflowDryRunReportDeletePutAndRepeatedEqualRules541(t *testing.T) {
	rules := []map[string]any{
		{
			"id": "r1-set", "priority": 1, "trigger": triggerCommand("cycle"),
			"actions": listOf(previewStateAction541("set", "shared", "one")),
		},
		{
			"id": "r2-delete", "priority": 2, "trigger": triggerCommand("cycle"),
			"actions": listOf(previewStateAction541("delete", "shared", "")),
		},
		{
			"id": "r3-recreate", "priority": 3, "trigger": triggerCommand("cycle"),
			"actions": listOf(previewStateAction541("set", "shared", "two")),
		},
		{
			"id": "r4-repeat", "priority": 4, "trigger": triggerCommand("cycle"),
			"actions": listOf(previewStateAction541("set", "shared", "two")),
		},
		{
			"id": "r5-final", "priority": 5, "trigger": triggerCommand("cycle"),
			"actions": listOf(previewStateAction541("set", "shared", "three")),
		},
	}
	cfg := buildConfig(rules...)
	cfg["dry_run"] = true
	h := newHarness(t, harnessOptions{config: cfg})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/cycle")); err != nil {
		t.Fatalf("dry-run process: %v", err)
	}
	key := coreworkflow.StateKey("chat", h.account, "12345", "shared")
	report := h.workflow.DryRunReport()
	if len(report.Plans) != 5 {
		t.Fatalf("plans = %d, want 5: %+v", len(report.Plans), report.Plans)
	}
	want := [][]coreworkflow.StateDiff{
		{{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "", After: "one"}},
		{{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "delete", Before: "one", After: ""}},
		{{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "", After: "two"}},
		{{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "two", After: "two"}},
		{{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "two", After: "three"}},
	}
	for i := range want {
		assertWorkflowDiffs541(t, "plan "+report.Plans[i].RuleID, report.Plans[i].Diffs, want[i]...)
	}
	assertWorkflowDiffs541(t, "aggregate cycle diff", filterPreviewDiffs541(h.workflow.exec.PreviewStore().Diffs(), coreworkflow.DefaultNamespace, key),
		coreworkflow.StateDiff{Namespace: coreworkflow.DefaultNamespace, Key: key, Op: "set", Before: "", After: "three"})
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("dry-run mutated base state: %v", err)
	}
	h.workflow.ResetReport()
	if got := len(h.workflow.exec.PreviewStore().Diffs()); got != 0 {
		t.Fatalf("aggregate diffs after ResetReport = %d, want 0", got)
	}
	if got := h.workflow.exec.PreviewStore().Mark(); got != 0 {
		t.Fatalf("preview mark after ResetReport = %d, want 0", got)
	}
}

// 回归 #541：重复写同 key 的逐规则差异仍应用秘密脱敏与长度截断。
func TestWorkflowDryRunReportPerRuleDiffsRedactAndTruncate541(t *testing.T) {
	secret := "preview-secret-541-sentinel"
	longContent := secret + " " + strings.Repeat("x", 240)
	cfg := buildConfig(
		map[string]any{
			"id": "a-redact", "priority": 1, "trigger": triggerCommand("redact"),
			"actions": listOf(previewStateAction541("set", "shared", "{{ .content }}")),
		},
		map[string]any{
			"id": "b-repeat", "priority": 2, "trigger": triggerCommand("redact"),
			"actions": listOf(previewStateAction541("set", "shared", "{{ .content }}")),
		},
	)
	cfg["dry_run"] = true
	cfg["secrets"] = map[string]any{"token": secret}
	h := newHarness(t, harnessOptions{config: cfg})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/redact "+longContent)); err != nil {
		t.Fatalf("dry-run process: %v", err)
	}
	report := h.workflow.DryRunReport()
	if len(report.Plans) != 2 {
		t.Fatalf("plans = %d, want 2: %+v", len(report.Plans), report.Plans)
	}
	first := report.Plans[0].Diffs
	second := report.Plans[1].Diffs
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("per-rule diffs = %+v / %+v, want one each", first, second)
	}
	if !strings.Contains(first[0].After, "<redacted>") || !strings.HasSuffix(first[0].After, "…") {
		t.Fatalf("diff After = %q, want redacted and truncated", first[0].After)
	}
	if strings.Contains(first[0].After, secret) || second[0].Before != first[0].After || second[0].After != first[0].After {
		t.Fatalf("repeated diff values = %q / %+v, want same redacted/truncated value", first[0].After, second[0])
	}
	raw, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("dry-run report leaked secret: %s", raw)
	}
}
