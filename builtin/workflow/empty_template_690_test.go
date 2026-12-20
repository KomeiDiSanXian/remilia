package workflow

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func emptyTemplateConfig690(dryRun bool) map[string]any {
	cfg := buildConfig(
		map[string]any{
			"id":      "flow",
			"trigger": triggerCommand("flow"),
			"conditions": listOf(map[string]any{
				"type": "text", "op": "regex", "pattern": "^$", "value": "",
			}),
			"actions": listOf(
				map[string]any{
					"type": "fsm", "machine": "onboard", "state": "asked",
					"data": map[string]any{"note": "", "who": "{{ .user.id }}"},
				},
				actionReply("flow-ok"),
			),
		},
	)
	cfg["machines"] = listOf(map[string]any{
		"name": "onboard", "initial": "start", "states": listOf("start", "asked"),
	})
	if dryRun {
		cfg["dry_run"] = true
	}
	return cfg
}

// 回归 #690：builtin 插件完整链路上，显式空 text 条件 value 必须比较空模板结果
// （不是事件正文），FSM data 显式空值必须写入空字符串并推进状态；dry-run 计划与
// 真实执行一致且不触碰 FSM 会话。
func TestWorkflowExplicitEmptyFSMDataAndTextCondition690(t *testing.T) {
	t.Run("real execution writes empty fsm data", func(t *testing.T) {
		h := newHarness(t, harnessOptions{config: emptyTemplateConfig690(false)})
		ev := eventWithDedup(eventOf(event.KindGroupMessage, "/flow"), "evt-flow-690", "dedup-flow-690")
		if err := processEvent(h, ev); err != nil {
			t.Fatalf("process workflow: %v", err)
		}
		if dead := h.workflow.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
		if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "flow-ok" {
			t.Fatalf("effects = %v, want [flow-ok]", got)
		}
		session, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), ev, h.emitter), "onboard")
		if err != nil {
			t.Fatalf("fsm Get: %v", err)
		}
		if session.State != "asked" {
			t.Fatalf("fsm state = %q, want asked", session.State)
		}
		if got, ok := session.Get("note"); !ok || got != "" {
			t.Fatalf("fsm data note = (%v, %v), want present empty string", got, ok)
		}
		if got, ok := session.Get("who"); !ok || got != "42" {
			t.Fatalf("fsm data who = (%v, %v), want 42", got, ok)
		}
		if failures := h.workflow.Stats().Failures; len(failures) != 0 {
			t.Fatalf("workflow failures = %+v, want none", failures)
		}
	})

	t.Run("dry-run plan matches real semantics without fsm side effects", func(t *testing.T) {
		h := newHarness(t, harnessOptions{config: emptyTemplateConfig690(true)})
		ev := eventWithDedup(eventOf(event.KindGroupMessage, "/flow"), "evt-flow-dry-690", "dedup-flow-dry-690")
		if err := processEvent(h, ev); err != nil {
			t.Fatalf("process dry-run: %v", err)
		}
		if h.emitter.count() != 0 {
			t.Fatalf("dry-run emitted effects: %v", effectTexts(h.emitter.snapshot()))
		}
		if dead := h.workflow.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dry-run dead letters = %+v, want none", dead)
		}
		report := h.workflow.DryRunReport()
		if len(report.Plans) != 1 {
			t.Fatalf("dry-run plans = %+v, want one plan", report.Plans)
		}
		plan := report.Plans[0]
		if plan.Status != "planned" || len(plan.Errors) != 0 || plan.RuleID != "flow" {
			t.Fatalf("dry-run plan = %+v, want planned flow without errors", plan)
		}
		if len(plan.Conditions) != 1 || plan.Conditions[0].Type != "text" || !plan.Conditions[0].Result {
			t.Fatalf("dry-run conditions = %+v, want text condition true for explicit empty value", plan.Conditions)
		}
		if len(plan.Actions) != 2 || plan.Actions[0].Type != "fsm" || plan.Actions[0].Status != "planned" ||
			plan.Actions[0].Summary != "onboard -> asked" || plan.Actions[0].Detail["data_keys"] != 2 {
			t.Fatalf("dry-run fsm action = %+v, want planned onboard -> asked with 2 data keys", plan.Actions)
		}
		if plan.Actions[1].Type != "reply" || plan.Actions[1].Status != "planned" || plan.Actions[1].Summary != "flow-ok" {
			t.Fatalf("dry-run reply action = %+v, want planned flow-ok", plan.Actions[1])
		}
		readEv := eventWithDedup(eventOf(event.KindGroupMessage, "/flow"), "evt-flow-dry-read-690", "dedup-flow-dry-read-690")
		if _, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), readEv, h.emitter), "onboard"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("dry-run touched fsm session: %v", err)
		}
	})
}

// 回归 #690：省略 text value 仍回落事件正文；显式 value: "" 不再回落，
// 两者在同一事件流中必须给出不同的匹配结果。
func TestWorkflowOmittedTextConditionFallbackAndExplicitEmpty690(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id":      "explicit-empty",
			"trigger": triggerEvent("group_message"),
			"conditions": listOf(map[string]any{
				"type": "text", "op": "equals", "pattern": "hello", "value": "",
			}),
			"actions": listOf(actionReply("explicit-empty-hit")),
		},
		map[string]any{
			"id":      "omitted-fallback",
			"trigger": triggerEvent("group_message"),
			"conditions": listOf(map[string]any{
				"type": "text", "op": "equals", "pattern": "hello",
			}),
			"actions": listOf(actionReply("fallback-hit")),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg})
	ev := eventWithDedup(eventOf(event.KindGroupMessage, "hello"), "evt-text-690", "dedup-text-690")
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("process hello: %v", err)
	}
	if dead := h.workflow.DeadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters = %+v, want none", dead)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "fallback-hit" {
		t.Fatalf("effects = %v, want only [fallback-hit] (explicit empty must not match event content)", got)
	}
	ev2 := eventWithDedup(eventOf(event.KindGroupMessage, "other"), "evt-text-other-690", "dedup-text-other-690")
	if err := processEvent(h, ev2); err != nil {
		t.Fatalf("process other: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 {
		t.Fatalf("effects after non-matching content = %v, want unchanged [fallback-hit]", got)
	}
}

// 回归 #690：其他模板字段的显式空值与省略语义在真实插件执行路径中保持不变：
// AI system 空/省略均为空、HTTP 空 body/header 正常请求、egress 显式空目标不回落
// 事件会话/用户、state 空 value 仍可执行、send 目标选择保持原语义、timer 空 chat_id 可触发。
func TestWorkflowOptionalEmptyTemplatesExecute690(t *testing.T) {
	t.Run("ai system explicit empty and omitted", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "ai-empty", "trigger": triggerCommand("aiempty"),
				"actions": listOf(map[string]any{
					"type": "ai", "prompt": "p {{ .user.id }}", "system": "", "permission": "ai.use",
				}),
			},
			map[string]any{
				"id": "ai-omitted", "trigger": triggerCommand("aiomitted"),
				"actions": listOf(map[string]any{
					"type": "ai", "prompt": "q", "permission": "ai.use",
				}),
			},
		)
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/aiempty"), "ai-empty-690", "ai-empty-690")); err != nil {
			t.Fatalf("process /aiempty: %v", err)
		}
		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/aiomitted"), "ai-omitted-690", "ai-omitted-690")); err != nil {
			t.Fatalf("process /aiomitted: %v", err)
		}
		reqs := h.ai.requests()
		if len(reqs) != 2 {
			t.Fatalf("ai requests = %d, want 2 (%+v)", len(reqs), reqs)
		}
		if reqs[0].Prompt != "p 42" || reqs[0].System != "" {
			t.Fatalf("explicit empty system request = %+v, want prompt p 42 and empty system", reqs[0])
		}
		if reqs[1].Prompt != "q" || reqs[1].System != "" {
			t.Fatalf("omitted system request = %+v, want prompt q and empty system", reqs[1])
		}
		if dead := h.workflow.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
	})

	t.Run("http body and header explicit empty", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "http-empty", "trigger": triggerCommand("fetchempty"),
				"actions": listOf(map[string]any{
					"type": "http", "url": "https://example.test/empty", "method": "POST",
					"body": "", "headers": map[string]any{"X-Empty": "", "X-Template": "v-{{ .user.id }}"},
				}),
			},
			map[string]any{
				"id": "http-omitted", "trigger": triggerCommand("fetchomit"),
				"actions": listOf(map[string]any{
					"type": "http", "url": "https://example.test/omit",
				}),
			},
		)
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fetchempty"), "http-empty-690", "http-empty-690")); err != nil {
			t.Fatalf("process /fetchempty: %v", err)
		}
		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fetchomit"), "http-omit-690", "http-omit-690")); err != nil {
			t.Fatalf("process /fetchomit: %v", err)
		}
		reqs := h.http.requests()
		if len(reqs) != 2 {
			t.Fatalf("http requests = %d, want 2", len(reqs))
		}
		emptyReq := reqs[0]
		if emptyReq.Method != "POST" || emptyReq.Body != "" {
			t.Fatalf("explicit empty http request = %+v, want POST with empty body", emptyReq)
		}
		if vals := emptyReq.Header.Values("X-Empty"); len(vals) != 1 || vals[0] != "" {
			t.Fatalf("X-Empty header = %#v, want one empty value", vals)
		}
		if got := emptyReq.Header.Get("X-Template"); got != "v-42" {
			t.Fatalf("X-Template header = %q, want v-42", got)
		}
		omitReq := reqs[1]
		if omitReq.Method != "GET" || omitReq.Body != "" {
			t.Fatalf("omitted http request = %+v, want GET with no body", omitReq)
		}
		if vals := omitReq.Header.Values("X-Empty"); len(vals) != 0 {
			t.Fatalf("omitted http headers = %#v, want no X-Empty", omitReq.Header)
		}
		if dead := h.workflow.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
	})

	t.Run("egress explicit empty targets do not fall back", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "egress-chat-empty", "trigger": triggerCommand("egresschat"),
				"actions": listOf(map[string]any{
					"type": "egress", "kind": "notice", "text": "x", "chat_id": "",
				}),
			},
			map[string]any{
				"id": "egress-user-empty", "trigger": triggerCommand("egressuser"),
				"actions": listOf(map[string]any{
					"type": "egress", "kind": "notice", "text": "y", "user_id": "",
				}),
			},
		)
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/egresschat"), "egress-chat-690", "egress-chat-690")); err != nil {
			t.Fatalf("process /egresschat: %v", err)
		}
		if events := h.egress.snapshot(); len(events) != 0 {
			t.Fatalf("egress with explicit empty chat_id published events: %+v", events)
		}
		dead := h.workflow.DeadLetters()
		if len(dead) != 1 || dead[0].ActionType != "egress" || !strings.Contains(dead[0].Error, "chat_id is empty") {
			t.Fatalf("egress empty chat_id dead letters = %+v, want one chat_id is empty egress error", dead)
		}

		if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/egressuser"), "egress-user-690", "egress-user-690")); err != nil {
			t.Fatalf("process /egressuser: %v", err)
		}
		events := h.egress.snapshot()
		if len(events) != 1 {
			t.Fatalf("egress with explicit empty user_id events = %d, want 1", len(events))
		}
		got := events[0]
		if got.Chat.ID != "12345" || got.Sender.ID != "" || got.Kind != event.KindNotice {
			t.Fatalf("egress event = %+v, want fallback chat 12345 with explicit empty sender", got)
		}
		if text := got.Segments[0].Text; text != "y" {
			t.Fatalf("egress text = %q, want y", text)
		}
	})

	t.Run("state empty value executes and send target semantics preserved", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "state-delete-empty", "trigger": triggerCommand("del"),
				"actions": listOf(map[string]any{"type": "state", "op": "delete", "key": "k", "value": ""}),
			},
			map[string]any{
				"id": "state-increment-empty", "trigger": triggerCommand("inc"),
				"actions": listOf(map[string]any{"type": "state", "op": "increment", "key": "n", "value": "", "delta": 2}),
			},
			map[string]any{
				"id": "send-default", "trigger": triggerCommand("senddef"),
				"actions": listOf(map[string]any{"type": "send", "text": "default"}),
			},
			map[string]any{
				"id": "send-target", "trigger": triggerCommand("sendto"),
				"actions": listOf(map[string]any{"type": "send", "text": "target", "chat_id": "999"}),
			},
		)
		h := newHarness(t, harnessOptions{config: cfg})
		for _, cmd := range []string{"/del", "/inc", "/senddef", "/sendto"} {
			ev := eventWithDedup(eventOf(event.KindGroupMessage, cmd), "opt-"+cmd+"-690", "opt-"+cmd+"-690")
			if err := processEvent(h, ev); err != nil {
				t.Fatalf("process %s: %v", cmd, err)
			}
		}
		if dead := h.workflow.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
		stateKey := coreworkflow.StateKey("chat", h.account, "12345", "n")
		raw, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, stateKey)
		if err != nil || string(raw) != "2" {
			t.Fatalf("incremented state = (%q, %v), want 2", raw, err)
		}
		effects := h.emitter.snapshot()
		if len(effects) != 2 {
			t.Fatalf("send effects = %+v, want 2", effects)
		}
		if got := effectTexts(effects); got[0] != "default" || got[1] != "target" {
			t.Fatalf("send texts = %v, want [default target]", got)
		}
		if effects[0].Chat.ID != "12345" || effects[1].Chat.ID != "999" {
			t.Fatalf("send targets = %q/%q, want 12345/999", effects[0].Chat.ID, effects[1].Chat.ID)
		}
	})

	t.Run("timer chat_id explicit empty fires without error", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "timer-empty", "trigger": map[string]any{"type": "timer", "every": "1m", "chat_id": ""},
				"actions": listOf(actionReply("tick")),
			},
		)
		h := newHarness(t, harnessOptions{config: cfg})
		at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
		ev, err := h.workflow.exec.NewTimerEvent("timer-empty", at)
		if err != nil {
			t.Fatalf("NewTimerEvent: %v", err)
		}
		if ev.Kind != event.KindSynthetic || ev.Chat.ID != "" {
			t.Fatalf("timer event = %+v, want synthetic event with empty chat id", ev)
		}
	})
}

// 回归 #690：重载/ValidateConfig/ApplyConfig 对显式空模板配置校验一致；
// 非法空模板配置被原子拒绝并保留旧规则，修正后成功热重载并执行空 data/text 条件。
func TestWorkflowExplicitEmptyTemplateReloadValidation690(t *testing.T) {
	initial := buildConfig(
		map[string]any{"id": "old", "trigger": triggerCommand("go"), "actions": listOf(actionReply("old"))},
	)
	h := newHarness(t, harnessOptions{config: initial})
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/go"), "reload-old-690", "reload-old-690")); err != nil {
		t.Fatalf("process initial: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 1 || got[0] != "old" {
		t.Fatalf("initial effects = %v, want [old]", got)
	}

	invalid := buildConfig(
		map[string]any{
			"id":      "bad",
			"trigger": triggerCommand("go"),
			"conditions": listOf(map[string]any{
				"type": "text", "op": "equals", "pattern": "x", "value": 123,
			}),
			"actions": listOf(actionReply("bad")),
		},
	)
	const wantPath = "plugins.workflow.rules[0].conditions[0].value"
	desc := New()
	if desc.ValidateConfig == nil {
		t.Fatal("workflow descriptor missing ValidateConfig")
	}
	descErr := desc.ValidateConfig(invalid)
	if descErr == nil || !strings.Contains(descErr.Error(), wantPath) {
		t.Fatalf("ValidateConfig error = %v, want path %q", descErr, wantPath)
	}
	var validation coreworkflow.ValidationErrors
	if !errors.As(descErr, &validation) || len(validation) == 0 {
		t.Fatalf("ValidateConfig error lost ValidationErrors type: %T %v", descErr, descErr)
	}

	replaceConfig(h.config, invalid)
	reloadErr := h.host.ReloadPlugin(t.Context(), "workflow")
	if reloadErr == nil || !strings.Contains(reloadErr.Error(), wantPath) {
		t.Fatalf("ReloadPlugin error = %v, want path %q", reloadErr, wantPath)
	}
	applyErr := h.workflow.ApplyConfig(invalid)
	if applyErr == nil || !strings.Contains(applyErr.Error(), wantPath) {
		t.Fatalf("ApplyConfig error = %v, want path %q", applyErr, wantPath)
	}
	if last := h.workflow.LastValidationErrors(); len(last) == 0 || !strings.Contains(strings.Join(last, "; "), wantPath) {
		t.Fatalf("LastValidationErrors = %v, want path %q", last, wantPath)
	}
	report := h.workflow.DryRunReport()
	if len(report.ValidationErrors) == 0 || !strings.Contains(strings.Join(report.ValidationErrors, "; "), wantPath) || len(report.Plans) != 0 {
		t.Fatalf("DryRunReport after rejected reload = %+v, want path %q and no plans", report, wantPath)
	}
	rules := h.workflow.Rules()
	if len(rules) != 1 || rules[0].ID != "old" {
		t.Fatalf("Rules after rejected reload = %+v, want old rule retained", rules)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/go"), "reload-old-2-690", "reload-old-2-690")); err != nil {
		t.Fatalf("process after rejected reload: %v", err)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 2 || got[1] != "old" {
		t.Fatalf("effects after rejected reload = %v, want trailing old", got)
	}

	// 修正为合法的显式空模板配置后可成功热重载并执行。
	fixed := emptyTemplateConfig690(false)
	fixedRule := map[string]any{
		"id":      "fixed",
		"trigger": triggerCommand("go"),
		"conditions": listOf(map[string]any{
			"type": "text", "op": "regex", "pattern": "^$", "value": "",
		}),
		"actions": listOf(
			map[string]any{
				"type": "fsm", "machine": "onboard", "state": "asked",
				"data": map[string]any{"note": "", "who": "{{ .user.id }}"},
			},
			actionReply("new"),
		),
	}
	fixed["rules"] = listOf(fixedRule)
	replaceConfig(h.config, fixed)
	if err := h.host.ReloadPlugin(t.Context(), "workflow"); err != nil {
		t.Fatalf("valid reload after fix: %v", err)
	}
	if errs := h.workflow.LastValidationErrors(); len(errs) != 0 {
		t.Fatalf("validation errors after fixed reload = %v, want cleared", errs)
	}
	ev := eventWithDedup(eventOf(event.KindGroupMessage, "/go"), "reload-new-690", "reload-new-690")
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("process after fixed reload: %v", err)
	}
	if dead := h.workflow.DeadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters after fixed reload = %+v, want none", dead)
	}
	if got := effectTexts(h.emitter.snapshot()); len(got) != 3 || got[2] != "new" {
		t.Fatalf("effects after fixed reload = %v, want trailing new", got)
	}
	session, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), ev, h.emitter), "onboard")
	if err != nil {
		t.Fatalf("fsm Get after fixed reload: %v", err)
	}
	if session.State != "asked" {
		t.Fatalf("fsm state after fixed reload = %q, want asked", session.State)
	}
	if got, ok := session.Get("note"); !ok || got != "" {
		t.Fatalf("fsm note after fixed reload = (%v, %v), want present empty string", got, ok)
	}
}
