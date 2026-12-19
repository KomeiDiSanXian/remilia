package workflow

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// 回归 #586：合法声明的 FSM machine/state/transitions 工作流正常执行并写入会话状态。
func TestWorkflowFSMDeclaredMachineRuns586(t *testing.T) {
	cfg := buildConfig(map[string]any{
		"id":      "flow",
		"trigger": triggerEvent("group_message"),
		"actions": listOf(map[string]any{
			"type": "fsm", "machine": "onboard", "state": "asked",
			"data": map[string]any{"who": "{{ .user.id }}"},
		}),
	})
	cfg["machines"] = listOf(map[string]any{
		"name": "onboard", "initial": "start",
		"states":      listOf("start", "asked", "done"),
		"transitions": listOf(map[string]any{"from": "start", "to": "asked", "event": "begin"}, map[string]any{"from": "asked", "to": "done"}),
	})
	h := newHarness(t, harnessOptions{config: cfg})
	ev := eventOf(event.KindGroupMessage, "go")
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("process valid fsm workflow: %v", err)
	}
	session, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), ev, h.emitter), "onboard")
	if err != nil {
		t.Fatalf("fsm Get: %v", err)
	}
	if session.State != "asked" {
		t.Fatalf("fsm state = %q, want asked", session.State)
	}
	if got, _ := session.Get("who"); got != "42" {
		t.Fatalf("fsm data who = %v, want 42", got)
	}
}

// 回归 #586：非法 machine/state 声明在 ValidateConfig/ReloadPlugin/Write 校验路径
// 被拒绝并保留旧规则；错误带精确 rule/action 路径且新配置秘密被脱敏；dry-run 报告
// 显示 validation_errors 且不执行任何规则动作；修复后可成功重载。
func TestWorkflowFSMValidationRejectsReloadRollsBackAndRedacts586(t *testing.T) {
	const secret = "SECRET586VALUE"
	baseMachine := map[string]any{
		"name": "onboard", "initial": "start", "states": listOf("start", "asked"),
	}
	initial := buildConfig(map[string]any{
		"id": "old", "trigger": triggerCommand("go"),
		"actions": listOf(actionReply("old")),
	})
	initial["machines"] = listOf(baseMachine)
	initial["secrets"] = map[string]any{"token": secret}

	h := newHarness(t, harnessOptions{config: initial})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
		t.Fatalf("process initial: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "old" {
		t.Fatalf("initial effects = %v, want [old]", got)
	}

	invalid := buildConfig(map[string]any{
		"id": "bad", "trigger": triggerCommand("go"),
		"actions": listOf(map[string]any{"type": "fsm", "machine": "onboard", "state": secret}),
	})
	invalid["machines"] = listOf(baseMachine)
	invalid["secrets"] = map[string]any{"token": secret}

	// 插件 Descriptor.ValidateConfig 路径（--check/Host 启动/重载共用）拒绝并脱敏。
	desc := New()
	if desc.ValidateConfig == nil {
		t.Fatal("workflow descriptor missing ValidateConfig")
	}
	descErr := desc.ValidateConfig(invalid)
	if descErr == nil {
		t.Fatal("ValidateConfig accepted undeclared fsm state")
	}
	for _, want := range []string{"plugins.workflow.rules[0].actions[0].state", "not declared", "onboard", "<redacted>"} {
		if !strings.Contains(descErr.Error(), want) {
			t.Fatalf("ValidateConfig error = %q, want substring %q", descErr.Error(), want)
		}
	}
	if strings.Contains(descErr.Error(), secret) {
		t.Fatalf("ValidateConfig leaked secret: %v", descErr)
	}
	var validation coreworkflow.ValidationErrors
	if !errors.As(descErr, &validation) || len(validation) == 0 {
		t.Fatalf("redacted error lost ValidationErrors type: %T %v", descErr, descErr)
	}

	// 热重载被拒绝，旧规则保留；Host 在 ValidateConfig 阶段即拒绝，错误脱敏。
	replaceConfig(h.config, invalid)
	reloadErr := h.host.ReloadPlugin(t.Context(), "workflow")
	if reloadErr == nil {
		t.Fatal("ReloadPlugin accepted invalid fsm state")
	}
	for _, want := range []string{"plugins.workflow.rules[0].actions[0].state", "not declared", "onboard"} {
		if !strings.Contains(reloadErr.Error(), want) {
			t.Fatalf("ReloadPlugin error = %q, want substring %q", reloadErr.Error(), want)
		}
	}
	if strings.Contains(reloadErr.Error(), secret) {
		t.Fatalf("ReloadPlugin leaked secret: %v", reloadErr)
	}

	// 插件实例的 ApplyConfig 路径记录脱敏后的 LastValidationErrors 与 dry-run 报告。
	applyErr := h.workflow.ApplyConfig(invalid)
	if applyErr == nil {
		t.Fatal("ApplyConfig accepted invalid fsm state")
	}
	for _, want := range []string{"plugins.workflow.rules[0].actions[0].state", "not declared", "onboard", "<redacted>"} {
		if !strings.Contains(applyErr.Error(), want) {
			t.Fatalf("ApplyConfig error = %q, want substring %q", applyErr.Error(), want)
		}
	}
	if strings.Contains(applyErr.Error(), secret) {
		t.Fatalf("ApplyConfig leaked secret: %v", applyErr)
	}
	lastErrs := h.workflow.LastValidationErrors()
	if len(lastErrs) == 0 {
		t.Fatal("last validation errors not recorded")
	}
	joinedLast := strings.Join(lastErrs, "; ")
	if !strings.Contains(joinedLast, "plugins.workflow.rules[0].actions[0].state") || strings.Contains(joinedLast, secret) {
		t.Fatalf("LastValidationErrors = %q", joinedLast)
	}
	report := h.workflow.DryRunReport()
	joinedReport := strings.Join(report.ValidationErrors, "; ")
	if len(report.ValidationErrors) == 0 || !strings.Contains(joinedReport, "plugins.workflow.rules[0].actions[0].state") ||
		strings.Contains(joinedReport, secret) {
		t.Fatalf("dry-run report validation_errors = %q", joinedReport)
	}
	if len(report.Plans) != 0 {
		t.Fatalf("invalid reload produced plans: %+v", report.Plans)
	}

	// 旧规则仍生效；非法动作未执行，也未创建 FSM 会话。
	ev2 := eventWithDedup(eventOf(event.KindGroupMessage, "/go"), "evt-2", "dedup-2")
	if err := processEvent(h, ev2); err != nil {
		t.Fatalf("process after rejected reload: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "old" {
		t.Fatalf("effects after rejected reload = %v, want old rule kept", got)
	}
	evRead := eventOf(event.KindGroupMessage, "/go")
	if _, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), evRead, h.emitter), "onboard"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("rejected reload mutated fsm session: %v", err)
	}

	// 修正为已声明状态后可成功重载，校验错误清空并执行新规则。
	fixed := buildConfig(map[string]any{
		"id": "fixed", "trigger": triggerCommand("go"),
		"actions": listOf(
			map[string]any{"type": "fsm", "machine": "onboard", "state": "asked"},
			actionReply("new"),
		),
	})
	fixed["machines"] = listOf(baseMachine)
	replaceConfig(h.config, fixed)
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("valid reload after fix: %v", err)
	}
	if errs := h.workflow.LastValidationErrors(); len(errs) != 0 {
		t.Fatalf("validation errors not cleared after fix: %v", errs)
	}
	ev3 := eventWithDedup(eventOf(event.KindGroupMessage, "/go"), "evt-3", "dedup-3")
	if err := processEvent(h, ev3); err != nil {
		t.Fatalf("process after fixed reload: %v", err)
	}
	effects := effectTexts(h.emitter.snapshot())
	if len(effects) != 3 || effects[2] != "new" {
		t.Fatalf("effects after fixed reload = %v, want new", effects)
	}
	session, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), ev3, h.emitter), "onboard")
	if err != nil || session.State != "asked" {
		t.Fatalf("fixed reload fsm session = (%+v, %v)", session, err)
	}
}
