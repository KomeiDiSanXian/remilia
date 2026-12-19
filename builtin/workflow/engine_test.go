package workflow

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	coreworkflow "github.com/KomeiDiSanXian/remilia/v2/workflow"
)

func listOf(items ...any) []any { return items }

func toAny[T any](in []T) []any {
	out := make([]any, len(in))
	for i := range in {
		out[i] = in[i]
	}
	return out
}

func triggerEvent(kinds ...string) map[string]any {
	return map[string]any{"type": "event", "kinds": listOf(toAny(kinds)...)}
}

func triggerCommand(name string) map[string]any {
	return map[string]any{"type": "command", "name": name}
}

func actionReply(text string) map[string]any {
	return map[string]any{"type": "reply", "text": text}
}

func buildConfig(rules ...map[string]any) map[string]any {
	list := make([]any, len(rules))
	for i := range rules {
		list[i] = rules[i]
	}
	return map[string]any{"version": 1, "rules": list}
}

func effectTexts(effects []effect.Effect) []string {
	out := make([]string, 0, len(effects))
	for _, eff := range effects {
		if eff.Message.Markdown != "" {
			out = append(out, eff.Message.Markdown)
			continue
		}
		var b strings.Builder
		for _, seg := range eff.Message.Segments {
			b.WriteString(seg.Text)
		}
		out = append(out, b.String())
	}
	return out
}

func TestWorkflowEventRulesOrderedThroughEngineDedupAudit(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "second", "priority": 20, "trigger": triggerEvent("group_message"),
			"actions": listOf(actionReply("second")),
		},
		map[string]any{
			"id": "first", "priority": 10, "trigger": triggerEvent("group_message"),
			"actions": listOf(actionReply("first {{ .user.id }}"), actionReply("followup")),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg})
	if h.workflow == nil {
		t.Fatal("workflow plugin not loaded")
	}
	if err := processEvent(h, eventOf(event.KindGroupMessage, "hello")); err != nil {
		t.Fatalf("process: %v", err)
	}
	effects := h.emitter.snapshot()
	if len(effects) != 3 {
		t.Fatalf("effects = %d (%v), want 3", len(effects), effectTexts(effects))
	}
	got := effectTexts(effects)
	want := []string{"first 42", "followup", "second"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("effect[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
	for _, eff := range effects {
		if eff.Action != effect.ActionSend || eff.Chat.ID != "12345" {
			t.Fatalf("effect not emitted through standard context: %+v", eff)
		}
		if eff.DedupKey == "" || !strings.HasPrefix(eff.DedupKey, "effect:") {
			t.Fatalf("effect missing standard dedup key: %+v", eff)
		}
	}
	// 重复同一事件（同 DedupKey）通过 engine/middleware/dedup 路径不重复执行。
	if err := processEvent(h, eventOf(event.KindGroupMessage, "hello")); err != nil {
		t.Fatalf("duplicate process: %v", err)
	}
	if got := h.emitter.count(); got != 3 {
		t.Fatalf("duplicate event produced %d effects, want 3", got)
	}
	stats := h.workflow.Stats()
	if stats.Runs["first"] != 1 || stats.Runs["second"] != 1 {
		t.Fatalf("runs = %+v, want one run per rule", stats.Runs)
	}
	records := h.audit.snapshot()
	if len(records) == 0 {
		t.Fatal("no audit records")
	}
	seenRule := map[string]bool{}
	seenAction := map[string]bool{}
	for _, rec := range records {
		switch rec.Action {
		case "workflow.rule":
			seenRule[rec.Meta["rule_id"].(string)] = true
			if rec.Content != "" {
				t.Fatalf("audit content must be empty: %+v", rec)
			}
		case "workflow.action":
			seenAction[rec.Meta["action_type"].(string)] = true
			if rec.Meta["status"] != "ok" {
				t.Fatalf("unexpected action status: %+v", rec)
			}
		}
	}
	if !seenRule["first"] || !seenRule["second"] || !seenAction["reply"] {
		t.Fatalf("missing audit coverage: rules=%v actions=%v", seenRule, seenAction)
	}
}

func TestWorkflowConditionsStateRateAndTimeAreDeterministic(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id":      "conditional",
			"trigger": triggerCommand("check"),
			"conditions": listOf(
				map[string]any{"type": "platform", "values": listOf("onebot")},
				map[string]any{"type": "chat", "ids": listOf("12345"), "is_group": true},
				map[string]any{"type": "user", "ids": listOf("42")},
				map[string]any{"type": "role", "values": listOf("member")},
				map[string]any{"type": "permission", "any_of": listOf("admin")},
				map[string]any{"type": "text", "op": "contains", "pattern": "check"},
				map[string]any{"type": "expression", "expr": `len(.args) >= 1 and .args[0] == "go"`},
				map[string]any{"type": "time", "after": "08:30", "before": "10:00"},
				map[string]any{"type": "rate", "limit": 1, "window": "1m", "rate_key": "chat_user"},
			),
			"actions": listOf(
				map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "last", "value": "{{ .content }}"},
				map[string]any{"type": "state", "op": "increment", "scope": "account", "key": "count", "delta": 1},
				actionReply("ok {{ .rule.id }}"),
			),
		},
	)
	// expression path `.args[0]` is not supported by the dot-only path grammar;
	// use a supported expression that checks args length/join.
	rule := cfg["rules"].([]any)[0].(map[string]any)
	conds := rule["conditions"].([]any)
	conds[6] = map[string]any{"type": "expression", "expr": `len(.args) == 1 and join(.args, ",") == "go"`}
	h := newHarness(t, harnessOptions{config: cfg})

	ev := eventOf(event.KindGroupMessage, "/check go")
	if err := processEvent(h, ev); err != nil {
		t.Fatalf("process: %v", err)
	}
	if h.emitter.count() != 1 || effectTexts(h.emitter.snapshot())[0] != "ok conditional" {
		t.Fatalf("effects = %v", effectTexts(h.emitter.snapshot()))
	}
	// 状态持久化键带版本 + 账号/会话作用域。
	chatKey := coreworkflow.StateKey("chat", h.account, "12345", "last")
	raw, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, chatKey)
	if err != nil || string(raw) != "/check go" {
		t.Fatalf("chat state = %q, %v", raw, err)
	}
	accountKey := coreworkflow.StateKey("account", h.account, "12345", "count")
	if raw, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, accountKey); err != nil || string(raw) != "1" {
		t.Fatalf("account state = %q, %v", raw, err)
	}
	// 同一分钟第二次触发被 rate 条件限制；不产生第二个回复/状态。
	ev2 := ev
	ev2.ID = "evt-2"
	ev2.DedupKey = "dedup-2"
	if err := processEvent(h, ev2); err != nil {
		t.Fatalf("second process: %v", err)
	}
	if h.emitter.count() != 1 {
		t.Fatalf("rate limit not enforced: %v", effectTexts(h.emitter.snapshot()))
	}
	if raw, _ := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, accountKey); string(raw) != "1" {
		t.Fatalf("rate-limited event mutated state: %q", raw)
	}
	// 虚拟时钟推进到下一分钟窗口后可再次触发。
	if err := h.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	ev3 := ev
	ev3.ID = "evt-3"
	ev3.DedupKey = "dedup-3"
	if err := processEvent(h, ev3); err != nil {
		t.Fatalf("third process: %v", err)
	}
	if h.emitter.count() != 2 || !strings.Contains(effectTexts(h.emitter.snapshot())[1], "conditional") {
		t.Fatalf("rate window did not reset: %v", effectTexts(h.emitter.snapshot()))
	}
	if raw, _ := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, accountKey); string(raw) != "2" {
		t.Fatalf("increment after rate reset = %q, want 2", raw)
	}
	// 时间条件在窗口外不匹配（推进到 10:30）。
	if err := h.clock.Advance(90 * time.Minute); err != nil {
		t.Fatal(err)
	}
	ev4 := ev
	ev4.ID = "evt-4"
	ev4.DedupKey = "dedup-4"
	if err := processEvent(h, ev4); err != nil {
		t.Fatalf("outside time window process: %v", err)
	}
	if h.emitter.count() != 2 {
		t.Fatalf("time window condition not enforced: %v", effectTexts(h.emitter.snapshot()))
	}
}

func TestWorkflowCommandActionRespectsExposureAndAuthorizer(t *testing.T) {
	t.Run("exposed command allowed", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id":      "invoke",
				"trigger": triggerCommand("go"),
				"actions": listOf(map[string]any{
					"type": "command", "command": "echo", "args": listOf("hello", "world"),
				}),
			},
		)
		cfg["exposed_commands"] = listOf(map[string]any{"name": "echo", "permissions": listOf("admin")})
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
			t.Fatalf("process: %v", err)
		}
		invocations := h.commands.invocations()
		if len(invocations) != 1 || invocations[0] != "echo:hello world" {
			t.Fatalf("invocations = %v, want echo:hello world", invocations)
		}
	})
	t.Run("exposure permission denied", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id":      "invoke",
				"trigger": triggerCommand("go"),
				"actions": listOf(map[string]any{"type": "command", "command": "echo"}),
			},
		)
		cfg["exposed_commands"] = listOf(map[string]any{"name": "echo", "permissions": listOf("admin")})
		h := newHarness(t, harnessOptions{config: cfg, authorizer: &stubAuthorizer{allow: map[string]bool{}}})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
			t.Fatalf("process: %v", err)
		}
		if got := h.commands.invocations(); len(got) != 0 {
			t.Fatalf("denied command invoked: %v", got)
		}
		stats := h.workflow.Stats()
		if stats.Denied["invoke"] != 1 || stats.Failures["invoke"] != 1 {
			t.Fatalf("denied stats = %+v", stats)
		}
		if len(h.workflow.DeadLetters()) != 0 {
			t.Fatalf("denied action should not dead-letter: %+v", h.workflow.DeadLetters())
		}
	})
	t.Run("target command permission still enforced by engine authorizer", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id":      "invoke",
				"trigger": triggerCommand("go"),
				"actions": listOf(map[string]any{"type": "command", "command": "adminonly"}),
			},
		)
		cfg["exposed_commands"] = listOf(map[string]any{"name": "adminonly"})
		h := newHarness(t, harnessOptions{config: cfg, authorizer: &stubAuthorizer{allow: map[string]bool{}}})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
			t.Fatalf("process: %v", err)
		}
		if got := h.commands.invocations(); len(got) != 0 {
			t.Fatalf("engine permission bypassed: %v", got)
		}
		// 没有 Authorizer 时 fail closed。
		h.engine.SetAuthorizer(nil)
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/go")); err != nil {
			t.Fatalf("process: %v", err)
		}
		if got := h.commands.invocations(); len(got) != 0 {
			t.Fatalf("nil authorizer bypassed: %v", got)
		}
	})
	t.Run("command action loop is bypassed", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id":      "loop",
				"trigger": triggerCommand("loop"),
				"actions": listOf(map[string]any{"type": "command", "command": "loop"}),
			},
		)
		cfg["exposed_commands"] = listOf(map[string]any{"name": "loop"})
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/loop")); err != nil {
			t.Fatalf("process: %v", err)
		}
		invocations := h.commands.invocations()
		// 父事件自身由 testcmd 处理一次，command 动作合成的 /loop 再执行一次；
		// 合成事件不得再次进入工作流规则。
		if len(invocations) != 2 {
			t.Fatalf("loop invocations = %v, want exactly parent + one synthetic call", invocations)
		}
	})
}

func TestWorkflowAIHTTPEgressFSMActionsAndSecretRedaction(t *testing.T) {
	secret := "super-secret-token-440-xyz"
	cfg := buildConfig(
		map[string]any{
			"id": "ai", "trigger": triggerCommand("ask"),
			"actions": listOf(
				map[string]any{
					"type": "ai", "prompt": "hello {{ .user.id }}", "model": "test-model",
					"max_tokens": 64, "permission": "ai.use",
				},
				map[string]any{"type": "fsm", "machine": "onboard", "state": "asked", "data": map[string]any{"who": "{{ .user.id }}"}},
			),
		},
		map[string]any{
			"id": "http", "trigger": triggerCommand("fetch"),
			"actions": listOf(map[string]any{
				"type": "http", "url": "https://example.test/hook?u={{ .user.id }}", "method": "POST",
				"headers": map[string]any{"Authorization": "Bearer secret://api_token"},
				"body":    "hi {{ .user.id }}",
			}),
		},
		map[string]any{
			"id": "egress", "trigger": triggerCommand("emit"),
			"actions": listOf(map[string]any{
				"type": "egress", "kind": "notice", "text": "event from {{ .user.id }}",
			}),
		},
	)
	cfg["secrets"] = map[string]any{"api_token": secret}
	cfg["machines"] = listOf(map[string]any{"name": "onboard", "initial": "start", "states": listOf("start", "asked", "done")})
	h := newHarness(t, harnessOptions{config: cfg})

	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/ask"), "ask-1", "ask-1")); err != nil {
		t.Fatalf("process ask: %v", err)
	}
	reqs := h.ai.requests()
	if len(reqs) != 1 || reqs[0].Prompt != "hello 42" || reqs[0].RuleID != "ai" || reqs[0].ChatID != "12345" || reqs[0].Account != h.account {
		t.Fatalf("ai request = %+v", reqs)
	}
	h.ai.mu.Lock()
	scopes := append([]coreworkflow.Scope(nil), h.ai.scopes...)
	h.ai.mu.Unlock()
	if len(scopes) != 1 || scopes[0].ChatID != "12345" || scopes[0].Account != h.account || scopes[0].RuleID != "ai" {
		t.Fatalf("ai call scope = %+v", scopes)
	}
	if effects := effectTexts(h.emitter.snapshot()); len(effects) != 1 || effects[0] != "ai reply" {
		t.Fatalf("ai reply effects = %v", effects)
	}
	session, err := h.fsm.Get(t.Context(), engine.NewContext(t.Context(), eventOf(event.KindGroupMessage, "/ask"), h.emitter), "onboard")
	if err != nil {
		t.Fatalf("fsm get: %v", err)
	}
	if session.State != "asked" {
		t.Fatalf("fsm state = %q", session.State)
	}
	if v, _ := session.Get("who"); v != "42" {
		t.Fatalf("fsm data who = %v", v)
	}

	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/fetch"), "fetch-1", "fetch-1")); err != nil {
		t.Fatalf("process fetch: %v", err)
	}
	httpReqs := h.http.requests()
	if len(httpReqs) != 1 {
		t.Fatalf("http requests = %d, want 1", len(httpReqs))
	}
	req := httpReqs[0]
	if req.Method != "POST" || !strings.HasPrefix(req.URL, "https://example.test/hook?u=42") {
		t.Fatalf("unexpected http request: %+v", req)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+secret {
		t.Fatalf("secret header = %q, want resolved secret", got)
	}
	if req.Body != "hi 42" {
		t.Fatalf("http body = %q", req.Body)
	}
	if req.Scope.Account != h.account || req.Scope.ChatID != "12345" || req.Scope.RuleID != "http" {
		t.Fatalf("http action scope = %+v", req.Scope)
	}

	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/emit"), "emit-1", "emit-1")); err != nil {
		t.Fatalf("process emit: %v", err)
	}
	egressEvents := h.egress.snapshot()
	if len(egressEvents) != 1 || egressEvents[0].Kind != event.KindNotice || egressEvents[0].Chat.ID != "12345" {
		t.Fatalf("egress events = %+v", egressEvents)
	}
	if egressEvents[0].Tenant != "default" || egressEvents[0].Platform != "onebot" || egressEvents[0].Account != "10001" {
		t.Fatalf("egress event scope = %+v", egressEvents[0])
	}
	if got := egressEvents[0].Segments[0].Text; got != "event from 42" {
		t.Fatalf("egress text = %q", got)
	}

	// 失败动作错误中包含秘密时，审计/死信/报告/日志不得泄漏。
	h.http.handler = func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("transport echoed Authorization: Bearer " + secret)
	}
	ev2 := eventOf(event.KindGroupMessage, "/fetch")
	ev2.ID = "evt-2"
	ev2.DedupKey = "dedup-2"
	if err := processEvent(h, ev2); err != nil {
		t.Fatalf("failing action must not break engine: %v", err)
	}
	var auditJSON []byte
	for _, rec := range h.audit.snapshot() {
		raw, _ := jsonx.Marshal(rec)
		auditJSON = append(auditJSON, raw...)
	}
	if strings.Contains(string(auditJSON), secret) {
		t.Fatalf("secret leaked into audit: %s", auditJSON)
	}
	dead := h.workflow.DeadLetters()
	if len(dead) == 0 {
		t.Fatal("expected dead-letter record for failed action")
	}
	deadRaw, _ := jsonx.Marshal(dead)
	if strings.Contains(string(deadRaw), secret) {
		t.Fatalf("secret leaked into dead letters: %s", deadRaw)
	}
	reportRaw, _ := jsonx.Marshal(h.workflow.DryRunReport())
	if strings.Contains(string(reportRaw), secret) {
		t.Fatalf("secret leaked into report: %s", reportRaw)
	}
}

func TestWorkflowDryRunPlansWithoutSideEffects(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "plan", "trigger": triggerCommand("plan"),
			"actions": listOf(
				actionReply("visible {{ .user.id }}"),
				map[string]any{"type": "send", "chat_id": "999", "text": "out"},
				map[string]any{"type": "state", "op": "set", "scope": "chat", "key": "counter", "value": "1"},
				map[string]any{"type": "state", "op": "increment", "scope": "chat", "key": "counter", "delta": 2},
				map[string]any{"type": "http", "url": "https://example.test/x", "method": "POST", "headers": map[string]any{"Authorization": "Bearer secret://token"}, "body": "b"},
				map[string]any{"type": "ai", "prompt": "question {{ .user.id }}"},
				map[string]any{"type": "egress", "text": "egress text"},
				map[string]any{"type": "command", "command": "echo", "args": listOf("dry")},
			),
		},
	)
	cfg["dry_run"] = true
	cfg["secrets"] = map[string]any{"token": "dry-run-secret-440"}
	cfg["exposed_commands"] = listOf(map[string]any{"name": "echo"})
	h := newHarness(t, harnessOptions{config: cfg})

	if err := processEvent(h, eventOf(event.KindGroupMessage, "/plan")); err != nil {
		t.Fatalf("dry-run process: %v", err)
	}
	if h.emitter.count() != 0 {
		t.Fatalf("dry-run emitted effects: %v", effectTexts(h.emitter.snapshot()))
	}
	if len(h.http.requests()) != 0 || len(h.ai.requests()) != 0 || len(h.egress.snapshot()) != 0 || len(h.commands.invocations()) != 0 {
		t.Fatalf("dry-run called external boundaries: http=%d ai=%d egress=%d cmd=%d",
			len(h.http.requests()), len(h.ai.requests()), len(h.egress.snapshot()), len(h.commands.invocations()))
	}
	key := coreworkflow.StateKey("chat", h.account, "12345", "counter")
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); err == nil {
		t.Fatal("dry-run mutated base state")
	}
	report := h.workflow.DryRunReport()
	if !report.DryRun || report.Rules != 1 || len(report.Plans) != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	plan := report.Plans[0]
	if plan.RuleID != "plan" || plan.Status != "planned" || len(plan.Actions) != 8 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if len(plan.Diffs) != 2 ||
		plan.Diffs[0].Op != "set" || plan.Diffs[0].Before != "" || plan.Diffs[0].After != "1" ||
		plan.Diffs[1].Op != "set" || plan.Diffs[1].Before != "1" || plan.Diffs[1].After != "3" ||
		!strings.Contains(plan.Diffs[0].Key, "counter") || plan.Diffs[0].Key != plan.Diffs[1].Key {
		t.Fatalf("state diffs = %+v, want counter changes 1 then 3", plan.Diffs)
	}
	raw, _ := jsonx.Marshal(report)
	if strings.Contains(string(raw), "dry-run-secret-440") {
		t.Fatalf("secret leaked into dry-run report: %s", raw)
	}
	if strings.Contains(string(raw), "Bearer dry-run-secret-440") {
		t.Fatal("secret header leaked into dry-run report")
	}
	// 重复事件在 dry-run 下也不重复规划（middleware dedup 写入隔离预览层）。
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/plan")); err != nil {
		t.Fatalf("duplicate dry-run process: %v", err)
	}
	if got := len(h.workflow.DryRunReport().Plans); got != 1 {
		t.Fatalf("duplicate dry-run plans = %d, want 1", got)
	}
	h.workflow.ResetReport()
	if report := h.workflow.DryRunReport(); len(report.Plans) != 0 {
		t.Fatalf("ResetReport left plans: %+v", report.Plans)
	}
}

func TestWorkflowOfflineModeForcesNoSideEffectDryRun(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "offline", "trigger": triggerCommand("plan"),
			"actions": listOf(actionReply("should not emit"), map[string]any{"type": "state", "op": "set", "key": "k", "value": "v"}),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg, offline: true})
	if err := processEvent(h, eventOf(event.KindGroupMessage, "/plan")); err != nil {
		t.Fatalf("offline process: %v", err)
	}
	if h.emitter.count() != 0 {
		t.Fatalf("offline mode emitted effects: %v", effectTexts(h.emitter.snapshot()))
	}
	key := coreworkflow.StateKey("chat", h.account, "12345", "k")
	if _, err := h.state.Get(t.Context(), coreworkflow.DefaultNamespace, key); err == nil {
		t.Fatal("offline mode mutated base state")
	}
	report := h.workflow.DryRunReport()
	if !report.Offline || !report.DryRun || len(report.Plans) != 1 || report.Plans[0].Status != "planned" {
		t.Fatalf("offline report = %+v", report)
	}
}

func TestWorkflowActionFailurePolicyDeadLetterAndMetrics(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "continue", "trigger": triggerCommand("cont"),
			"actions": listOf(
				map[string]any{"type": "http", "url": "https://example.test/fail"},
				actionReply("still runs"),
			),
		},
		map[string]any{
			"id": "stop", "trigger": triggerCommand("stop"),
			"actions": listOf(
				map[string]any{"type": "http", "url": "https://example.test/fail", "on_error": "stop"},
				actionReply("should not run"),
			),
		},
	)
	h := newHarness(t, harnessOptions{config: cfg})
	h.http.handler = func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("upstream unavailable")
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/cont"), "cont-1", "cont-1")); err != nil {
		t.Fatalf("continue process returned engine error: %v", err)
	}
	if texts := effectTexts(h.emitter.snapshot()); len(texts) != 1 || texts[0] != "still runs" {
		t.Fatalf("continue effects = %v", texts)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/stop"), "stop-1", "stop-1")); err != nil {
		t.Fatalf("stop process returned engine error: %v", err)
	}
	if got := h.emitter.count(); got != 1 {
		t.Fatalf("on_error stop did not stop rule: %v", effectTexts(h.emitter.snapshot()))
	}
	stats := h.workflow.Stats()
	if stats.Failures["continue"] != 1 || stats.Failures["stop"] != 1 {
		t.Fatalf("failure stats = %+v", stats)
	}
	dead := h.workflow.DeadLetters()
	if len(dead) != 2 {
		t.Fatalf("dead letters = %+v, want 2", dead)
	}
	for _, rec := range dead {
		if rec.Error == "" || rec.ActionType != "http" || rec.Status != "error" {
			t.Fatalf("unexpected dead letter: %+v", rec)
		}
	}
	// 审计记录 rule/action/status 且不含错误正文中的消息内容。
	seen := map[string]bool{}
	for _, rec := range h.audit.snapshot() {
		if rec.Action == "workflow.action" || rec.Action == "workflow.rule" {
			seen[rec.Action+":"+rec.Meta["status"].(string)] = true
		}
	}
	if !seen["workflow.action:error"] || !seen["workflow.rule:error"] {
		t.Fatalf("audit statuses = %v", seen)
	}
	// Prometheus 插件指标暴露 runs/failures/limits/actions/dead_letters。
	families := h.extensions.PluginMetrics()
	values := map[string][]plugin.MetricSample{}
	for _, family := range families {
		if family.Plugin != "workflow" {
			continue
		}
		samples, err := family.Collect(t.Context())
		if err != nil {
			t.Fatalf("collect %s: %v", family.Name, err)
		}
		values[family.Name] = samples
	}
	checkSample := func(metric, labelKey, labelValue string, want float64) {
		t.Helper()
		for _, metricName := range []string{metric, "remilia_v2_plugin_workflow_" + metric} {
			for _, sample := range values[metricName] {
				if labelKey == "" || sample.Labels[labelKey] == labelValue {
					if sample.Value != want {
						t.Fatalf("%s[%s=%s] = %v, want %v", metric, labelKey, labelValue, sample.Value, want)
					}
					return
				}
			}
		}
		t.Fatalf("metric %s[%s=%s] not collected; available=%v", metric, labelKey, labelValue, values)
	}
	checkSample("failures_total", "rule", "continue", 1)
	checkSample("runs_total", "rule", "continue", 1)
	checkSample("actions_total", "action", "http", 2)
	checkSample("actions_total", "action", "reply", 1)
	// dead_letters_total 无标签。
	foundDead := false
	for _, metricName := range []string{"dead_letters_total", "remilia_v2_plugin_workflow_dead_letters_total"} {
		for _, sample := range values[metricName] {
			if sample.Value == 2 {
				foundDead = true
			}
		}
	}
	if !foundDead {
		t.Fatalf("dead_letters_total samples missing: %v", values)
	}
}

func TestWorkflowDryRunPermissionDeniedReportsWithoutSideEffects(t *testing.T) {
	cfg := buildConfig(
		map[string]any{
			"id": "ai", "trigger": triggerCommand("ask"),
			"actions": listOf(map[string]any{"type": "ai", "prompt": "secret?"}),
		},
		map[string]any{
			"id": "cmd", "trigger": triggerCommand("run"),
			"actions": listOf(map[string]any{"type": "command", "command": "echo"}),
		},
	)
	cfg["dry_run"] = true
	cfg["exposed_commands"] = listOf(map[string]any{"name": "echo", "permissions": listOf("admin")})
	h := newHarness(t, harnessOptions{config: cfg, authorizer: &stubAuthorizer{allow: map[string]bool{}}})
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/ask"), "ask-dry", "ask-dry")); err != nil {
		t.Fatal(err)
	}
	if err := processEvent(h, eventWithDedup(eventOf(event.KindGroupMessage, "/run"), "run-dry", "run-dry")); err != nil {
		t.Fatal(err)
	}
	if len(h.ai.requests()) != 0 || len(h.commands.invocations()) != 0 || h.emitter.count() != 0 {
		t.Fatal("denied dry-run actions caused side effects")
	}
	report := h.workflow.DryRunReport()
	if len(report.Plans) != 2 {
		t.Fatalf("plans = %+v", report.Plans)
	}
	for _, plan := range report.Plans {
		if plan.Status != "denied" || len(plan.Actions) != 1 || plan.Actions[0].Status != "denied" {
			t.Fatalf("denied dry-run plan = %+v", plan)
		}
	}
}

func TestWorkflowRuleTimeoutMaxActionBudgetAndLoopGuards(t *testing.T) {
	t.Run("rule timeout cancels action and reports limit", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "slow", "trigger": triggerCommand("slow"),
				"actions": listOf(map[string]any{"type": "ai", "prompt": "wait", "permission": "ai.use"}),
			},
		)
		cfg["limits"] = map[string]any{"rule_timeout": "100ms"}
		h := newHarness(t, harnessOptions{config: cfg})
		h.ai.blockCh = make(chan struct{})
		h.ai.started = make(chan struct{})
		h.ai.canceled = make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- processEvent(h, eventOf(event.KindGroupMessage, "/slow")) }()
		<-h.ai.started
		if err := h.clock.Advance(100 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("timeout must not return engine error: %v", err)
			}
		case <-t.Context().Done():
			t.Fatal("timeout test hung")
		}
		select {
		case <-h.ai.canceled:
		case <-t.Context().Done():
			t.Fatal("action context was not canceled")
		}
		stats := h.workflow.Stats()
		if stats.Timeouts["slow"] != 1 || stats.Failures["slow"] == 0 {
			t.Fatalf("timeout stats = %+v", stats)
		}
	})
	t.Run("max actions per event", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "two", "trigger": triggerCommand("two"),
				"actions": listOf(actionReply("one"), actionReply("two")),
			},
		)
		cfg["limits"] = map[string]any{"max_actions_per_event": 1}
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "/two")); err != nil {
			t.Fatalf("process: %v", err)
		}
		if got := h.emitter.count(); got != 1 {
			t.Fatalf("effects = %d, want 1", got)
		}
		if h.workflow.Stats().Limits["actions_per_event"] != 1 {
			t.Fatalf("limits = %+v", h.workflow.Stats().Limits)
		}
		found := false
		for _, family := range h.extensions.PluginMetrics() {
			if family.Plugin != "workflow" || family.Name != "remilia_v2_plugin_workflow_limits_total" {
				continue
			}
			samples, err := family.Collect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, sample := range samples {
				if sample.Labels["kind"] == "actions_per_event" && sample.Value == 1 {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("limits_total metric missing actions_per_event=1: %+v", h.extensions.PluginMetrics())
		}
	})
	t.Run("recursion depth guard and action budget dry-run", func(t *testing.T) {
		cfg := buildConfig(
			map[string]any{
				"id": "depth", "trigger": triggerEvent("group_message"),
				"actions": listOf(actionReply("x"), actionReply("y")),
			},
		)
		cfg["dry_run"] = true
		cfg["limits"] = map[string]any{"max_actions_per_event": 1}
		h := newHarness(t, harnessOptions{config: cfg})
		if err := processEvent(h, eventOf(event.KindGroupMessage, "hi")); err != nil {
			t.Fatalf("process: %v", err)
		}
		report := h.workflow.DryRunReport()
		if len(report.Plans) != 1 || len(report.Plans[0].Actions) != 2 ||
			report.Plans[0].Actions[1].Status != "limit" || report.Plans[0].Status != "limited" {
			t.Fatalf("dry-run action limit report = %+v", report.Plans)
		}
		if report.Stats.Limits["actions_per_event"] != 1 {
			t.Fatalf("dry-run limit stats = %+v", report.Stats.Limits)
		}
	})
}
