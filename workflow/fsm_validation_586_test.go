package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/fsm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func machine586(name, initial string, states []any, transitions ...any) map[string]any {
	m := map[string]any{"name": name, "initial": initial, "states": states}
	if len(transitions) > 0 {
		m["transitions"] = transitions
	}
	return m
}

func transition586(from, to string) map[string]any {
	return map[string]any{"from": from, "to": to}
}

func fsmAction586(machine, state string) map[string]any {
	return map[string]any{"type": "fsm", "machine": machine, "state": state}
}

func fsmRule586(actions ...map[string]any) map[string]any {
	return mapRule(eventTrigger("group_message"), actions...)
}

func fsmDoc586(machines []any, rules ...map[string]any) map[string]any {
	doc := baseDoc(rules...)
	if machines != nil {
		doc["machines"] = machines
	}
	return doc
}

func expectValidation586(t *testing.T, raw map[string]any, wantPath string, wantSubstrings ...string) {
	t.Helper()
	_, err := ParseConfig(raw, "plugins.workflow")
	if err == nil {
		t.Fatalf("ParseConfig accepted invalid document (want path %s)", wantPath)
	}
	var validation ValidationErrors
	if !errors.As(err, &validation) || len(validation) == 0 {
		t.Fatalf("ParseConfig error = %T %v, want ValidationErrors", err, err)
	}
	found := false
	for _, item := range validation {
		if item.Path == wantPath {
			found = true
		}
	}
	if !found {
		t.Fatalf("validation paths = %+v, want path %q (err=%v)", validation, wantPath, err)
	}
	for _, want := range append([]string{wantPath}, wantSubstrings...) {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("validation error = %q, want substring %q", err.Error(), want)
		}
	}
	validateErrs := ValidateConfig(raw, "plugins.workflow")
	if len(validateErrs) == 0 {
		t.Fatal("ValidateConfig returned no errors")
	}
	if !strings.Contains(ValidationErrors(validateErrs).Error(), wantPath) {
		t.Fatalf("ValidateConfig errors = %+v, want path %q", validateErrs, wantPath)
	}
	report := ValidateReport(raw, "plugins.workflow")
	if len(report.ValidationErrors) == 0 || len(report.Plans) != 0 {
		t.Fatalf("ValidateReport = %+v, want validation errors and no plans", report)
	}
	if !strings.Contains(strings.Join(report.ValidationErrors, "; "), wantPath) {
		t.Fatalf("ValidateReport errors = %v, want path %q", report.ValidationErrors, wantPath)
	}
}

func TestWorkflowFSMActionAndMachineValidation586(t *testing.T) {
	t.Run("valid declared machine state and transitions", func(t *testing.T) {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "asked", "done"},
				transition586("start", "asked"), transition586("asked", "done"))},
			fsmRule586(fsmAction586("onboard", "asked")),
		)
		doc, err := ParseConfig(raw, "plugins.workflow")
		if err != nil {
			t.Fatalf("valid fsm workflow rejected: %v", err)
		}
		machine, ok := doc.Machine("onboard")
		if !ok || machine.Initial != "start" || len(machine.States) != 3 || len(machine.Transitions) != 2 ||
			machine.Transitions[0].From != "start" || machine.Transitions[0].To != "asked" {
			t.Fatalf("parsed machine = %+v ok=%v", machine, ok)
		}
		if errs := ValidateConfig(raw, "plugins.workflow"); len(errs) != 0 {
			t.Fatalf("ValidateConfig valid errors = %+v", errs)
		}
		if report := ValidateReport(raw, "plugins.workflow"); len(report.ValidationErrors) != 0 || report.Rules != 1 {
			t.Fatalf("ValidateReport valid = %+v", report)
		}
	})

	t.Run("undeclared machine path", func(t *testing.T) {
		raw := fsmDoc586(nil, fsmRule586(fsmAction586("ghost", "asked")))
		expectValidation586(t, raw, "plugins.workflow.rules[0].actions[0].machine", "ghost", "not declared")
		raw = fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start"})},
			fsmRule586(fsmAction586("ghost", "start")),
		)
		expectValidation586(t, raw, "plugins.workflow.rules[0].actions[0].machine", "ghost", "not declared")
	})

	t.Run("statically invalid state path", func(t *testing.T) {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "asked"})},
			fsmRule586(replyAction("noop"), fsmAction586("onboard", "missing")),
		)
		expectValidation586(t, raw, "plugins.workflow.rules[0].actions[1].state", "missing", "onboard", "not declared")
	})

	t.Run("template state allowed for declared machine", func(t *testing.T) {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "asked"})},
			fsmRule586(fsmAction586("onboard", `{{ .content }}`)),
		)
		if _, err := ParseConfig(raw, "plugins.workflow"); err != nil {
			t.Fatalf("template state rejected: %v", err)
		}
	})

	t.Run("transition reachability rejects disallowed target", func(t *testing.T) {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "asked", "done"},
				transition586("start", "asked"))},
			fsmRule586(fsmAction586("onboard", "done")),
		)
		expectValidation586(t, raw, "plugins.workflow.rules[0].actions[0].state", "done", "not reachable", "onboard")

		// 多步可达路径允许；initial 自身始终允许（无操作重置）。
		raw["machines"] = []any{machine586("onboard", "start", []any{"start", "asked", "done"},
			transition586("start", "asked"), transition586("asked", "done"))}
		if _, err := ParseConfig(raw, "plugins.workflow"); err != nil {
			t.Fatalf("reachable transition target rejected: %v", err)
		}
		raw["rules"] = []any{fsmRule586(fsmAction586("onboard", "start"))}
		if _, err := ParseConfig(raw, "plugins.workflow"); err != nil {
			t.Fatalf("initial state target rejected: %v", err)
		}
	})

	machineCases := []struct {
		name       string
		machines   []any
		wantPath   string
		wantSubstr []string
	}{
		{
			name:       "missing states",
			machines:   []any{map[string]any{"name": "m", "initial": "start"}},
			wantPath:   "plugins.workflow.machines[0].states",
			wantSubstr: []string{"states are required"},
		},
		{
			name:       "empty states",
			machines:   []any{machine586("m", "start", []any{})},
			wantPath:   "plugins.workflow.machines[0].states",
			wantSubstr: []string{"at least one"},
		},
		{
			name:       "states wrong type",
			machines:   []any{map[string]any{"name": "m", "initial": "start", "states": "start"}},
			wantPath:   "plugins.workflow.machines[0].states",
			wantSubstr: []string{"expected string list"},
		},
		{
			name:       "missing initial",
			machines:   []any{map[string]any{"name": "m", "states": []any{"start"}}},
			wantPath:   "plugins.workflow.machines[0].initial",
			wantSubstr: []string{"initial state is required"},
		},
		{
			name:       "invalid initial",
			machines:   []any{machine586("m", "bad state", []any{"start"})},
			wantPath:   "plugins.workflow.machines[0].initial",
			wantSubstr: []string{"valid state name"},
		},
		{
			name:       "initial not declared",
			machines:   []any{machine586("m", "ghost", []any{"start"})},
			wantPath:   "plugins.workflow.machines[0].initial",
			wantSubstr: []string{"ghost", "not declared"},
		},
		{
			name:       "duplicate state",
			machines:   []any{machine586("m", "start", []any{"start", "start"})},
			wantPath:   "plugins.workflow.machines[0].states[1]",
			wantSubstr: []string{"duplicate state", "start"},
		},
		{
			name:       "invalid state name",
			machines:   []any{machine586("m", "start", []any{"start", "bad state"})},
			wantPath:   "plugins.workflow.machines[0].states[1]",
			wantSubstr: []string{"invalid state name"},
		},
		{
			name: "duplicate machine",
			machines: []any{
				machine586("m", "start", []any{"start"}),
				machine586("m", "start", []any{"start"}),
			},
			wantPath:   "plugins.workflow.machines[1].name",
			wantSubstr: []string{"duplicate machine", "m"},
		},
		{
			name: "unknown machine field",
			machines: []any{map[string]any{
				"name": "m", "initial": "start", "states": []any{"start"}, "bogus": true,
			}},
			wantPath:   "plugins.workflow.machines[0].bogus",
			wantSubstr: []string{"unknown field"},
		},
		{
			name: "transitions wrong type",
			machines: []any{map[string]any{
				"name": "m", "initial": "start", "states": []any{"start"}, "transitions": "x",
			}},
			wantPath:   "plugins.workflow.machines[0].transitions",
			wantSubstr: []string{"transitions must be a list"},
		},
		{
			name: "transition wrong type",
			machines: []any{machine586("m", "start", []any{"start", "done"},
				"start->done")},
			wantPath:   "plugins.workflow.machines[0].transitions[0]",
			wantSubstr: []string{"transition must be a mapping"},
		},
		{
			name: "transition missing fields",
			machines: []any{machine586("m", "start", []any{"start", "done"},
				map[string]any{"event": "go"})},
			wantPath:   "plugins.workflow.machines[0].transitions[0].from",
			wantSubstr: []string{"from must be"},
		},
		{
			name: "transition undeclared states",
			machines: []any{machine586("m", "start", []any{"start"},
				transition586("start", "ghost"))},
			wantPath:   "plugins.workflow.machines[0].transitions[0].to",
			wantSubstr: []string{"ghost", "not declared"},
		},
		{
			name: "transition weak event",
			machines: []any{machine586("m", "start", []any{"start", "done"},
				map[string]any{"from": "start", "to": "done", "event": ""})},
			wantPath:   "plugins.workflow.machines[0].transitions[0].event",
			wantSubstr: []string{"non-empty"},
		},
	}
	for _, tc := range machineCases {
		t.Run(tc.name, func(t *testing.T) {
			// 额外放一个引用 m 的合法动作，验证声明错误优先且不产生级联误报 undeclared。
			raw := fsmDoc586(tc.machines, fsmRule586(fsmAction586("m", "start")))
			expectValidation586(t, raw, tc.wantPath, tc.wantSubstr...)
		})
	}

	t.Run("wildcard transition accepted", func(t *testing.T) {
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "done"},
				map[string]any{"from": "*", "to": "done", "event": "finish"})},
			fsmRule586(fsmAction586("onboard", "done")),
		)
		if _, err := ParseConfig(raw, "plugins.workflow"); err != nil {
			t.Fatalf("wildcard transition rejected: %v", err)
		}
	})
}

// 回归 #586：模板化 state 在执行期与 dry-run 计划中按声明状态/迁移表校验，
// 非法目标不改写会话、新会话不会在失败前被创建；dry-run 报告包含错误且不写 FSM。
func TestWorkflowFSMRuntimeStateAndTransitionValidation586(t *testing.T) {
	raw := fsmDoc586(
		[]any{machine586("onboard", "start", []any{"start", "asked", "done"},
			transition586("start", "asked"), transition586("asked", "done"))},
		fsmRule586(fsmAction586("onboard", `{{ .content }}`)),
	)
	doc := executorDoc(t, raw)
	store := state.NewMemory()
	fsmMgr := fsm.New(store)
	if err := fsmMgr.Register(fsm.Definition{
		Name: "onboard", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("fsm Register: %v", err)
	}
	emit := &testEmitter{}
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.FSM = fsmMgr })
	ctx := context.Background()
	run := func(content, dedup string) {
		t.Helper()
		ev := executorEvent(event.KindGroupMessage, content, dedup)
		if err := exec.ExecuteEvent(engine.NewContext(ctx, ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent(%q): %v", content, err)
		}
	}
	getSession := func(t *testing.T, content string) (*fsm.Session, error) {
		t.Helper()
		ev := executorEvent(event.KindGroupMessage, content, "read")
		return fsmMgr.Get(ctx, engine.NewContext(ctx, ev, emit), "onboard")
	}

	run("asked", "e1")
	session, err := getSession(t, "asked")
	if err != nil || session.State != "asked" {
		t.Fatalf("session after start->asked = (%+v, %v)", session, err)
	}
	// 非法声明状态：返回动作错误，不改写会话（也不覆盖 Data）。
	run("ghost", "e2")
	session, err = getSession(t, "ghost")
	if err != nil || session.State != "asked" {
		t.Fatalf("invalid state mutated session = (%+v, %v)", session, err)
	}
	// 未声明迁移 asked -> start：拒绝且保持 asked。
	run("start", "e3")
	session, err = getSession(t, "start")
	if err != nil || session.State != "asked" {
		t.Fatalf("disallowed transition mutated session = (%+v, %v)", session, err)
	}
	// asked -> done 允许。
	run("done", "e4")
	session, err = getSession(t, "done")
	if err != nil || session.State != "done" {
		t.Fatalf("session after asked->done = (%+v, %v)", session, err)
	}
	// done -> done 视为无操作允许（不要求自环声明）。
	run("done", "e5")
	session, err = getSession(t, "done")
	if err != nil || session.State != "done" {
		t.Fatalf("self transition should be no-op: (%+v, %v)", session, err)
	}

	// 无会话时非法目标必须在 Begin 前拒绝，不能留下半创建会话。
	freshMgr := fsm.New(state.NewMemory())
	if err := freshMgr.Register(fsm.Definition{
		Name: "onboard", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("fresh fsm Register: %v", err)
	}
	freshExec := newCoreExecutor(t, doc, &testEmitter{}, func(cfg *ExecutorConfig) { cfg.FSM = freshMgr })
	evBad := executorEvent(event.KindGroupMessage, "ghost", "fresh-bad")
	if err := freshExec.ExecuteEvent(engine.NewContext(ctx, evBad, &testEmitter{})); err != nil {
		t.Fatalf("fresh ExecuteEvent: %v", err)
	}
	evRead := executorEvent(event.KindGroupMessage, "ghost", "fresh-read")
	if _, err := freshMgr.Get(ctx, engine.NewContext(ctx, evRead, &testEmitter{}), "onboard"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("invalid state created session before validation: %v", err)
	}
	// 非法迁移（start -> done 未声明）同样不得创建新会话。
	evBadTransition := executorEvent(event.KindGroupMessage, "done", "fresh-done")
	if err := freshExec.ExecuteEvent(engine.NewContext(ctx, evBadTransition, &testEmitter{})); err != nil {
		t.Fatalf("fresh transition ExecuteEvent: %v", err)
	}
	evRead2 := executorEvent(event.KindGroupMessage, "done", "fresh-read-2")
	if _, err := freshMgr.Get(ctx, engine.NewContext(ctx, evRead2, &testEmitter{}), "onboard"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("disallowed transition created session before validation: %v", err)
	}

	// dry-run：模板渲染出未声明状态时计划记录 invalid 错误且不创建会话。
	dryRaw := fsmDoc586(
		[]any{machine586("onboard", "start", []any{"start", "asked"})},
		fsmRule586(fsmAction586("onboard", `{{ .content }}`)),
	)
	dryRaw["dry_run"] = true
	dryMgr := fsm.New(state.NewMemory())
	if err := dryMgr.Register(fsm.Definition{
		Name: "onboard", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("dry fsm Register: %v", err)
	}
	dryExec := newCoreExecutor(t, executorDoc(t, dryRaw), &testEmitter{}, func(cfg *ExecutorConfig) { cfg.FSM = dryMgr })
	evDry := executorEvent(event.KindGroupMessage, "ghost", "dry-bad")
	if err := dryExec.ExecuteEvent(engine.NewContext(ctx, evDry, &testEmitter{})); err != nil {
		t.Fatalf("dry ExecuteEvent: %v", err)
	}
	report := dryExec.Report()
	if len(report.Plans) != 1 || len(report.Plans[0].Actions) != 1 {
		t.Fatalf("dry report = %+v, want one plan/action", report)
	}
	action := report.Plans[0].Actions[0]
	if action.Status != "invalid" || !strings.Contains(action.Error, "not declared") || !strings.Contains(action.Error, "ghost") {
		t.Fatalf("dry invalid action = %+v", action)
	}
	if len(report.Plans[0].Errors) == 0 || !strings.Contains(strings.Join(report.Plans[0].Errors, ";"), "not declared") {
		t.Fatalf("dry plan errors = %+v", report.Plans[0].Errors)
	}
	evDryRead := executorEvent(event.KindGroupMessage, "ghost", "dry-read")
	if _, err := dryMgr.Get(ctx, engine.NewContext(ctx, evDryRead, &testEmitter{}), "onboard"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("dry-run invalid fsm state touched session: %v", err)
	}
}
