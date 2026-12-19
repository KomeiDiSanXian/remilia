package workflow

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func mapRule(trigger map[string]any, actions ...map[string]any) map[string]any {
	list := make([]any, len(actions))
	for i, action := range actions {
		list[i] = action
	}
	return map[string]any{
		"id":      "r1",
		"trigger": trigger,
		"actions": list,
	}
}

func eventTrigger(kinds ...string) map[string]any {
	list := make([]any, len(kinds))
	for i, kind := range kinds {
		list[i] = kind
	}
	return map[string]any{"type": "event", "kinds": list}
}

func replyAction(text string) map[string]any {
	return map[string]any{"type": "reply", "text": text}
}

func baseDoc(rules ...map[string]any) map[string]any {
	list := make([]any, len(rules))
	for i, rule := range rules {
		list[i] = rule
	}
	return map[string]any{"version": 1, "rules": list}
}

func firstErrorPath(t *testing.T, err error, needle string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", needle)
	}
	if !strings.Contains(err.Error(), needle) {
		t.Fatalf("error = %q, want substring %q", err.Error(), needle)
	}
}

func TestParseConfigStrictValidationPathsAndVersioning(t *testing.T) {
	cfg, err := ParseConfig(baseDoc(mapRule(eventTrigger("group_message"), replyAction("hi {{ .user.id }}"))), "plugins.workflow")
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.Version != SchemaVersion || len(cfg.Rules) != 1 || cfg.Rules[0].ID != "r1" {
		t.Fatalf("unexpected compiled doc: %+v", cfg)
	}
	if cfg.Limits.MaxConcurrency != DefaultLimits().MaxConcurrency {
		t.Fatalf("default limits not applied: %+v", cfg.Limits)
	}
	for _, tc := range []struct {
		name string
		raw  map[string]any
		path string
	}{
		{
			name: "missing version",
			raw: map[string]any{"rules": []any{
				mapRule(eventTrigger("group_message"), replyAction("x")),
			}},
			path: "plugins.workflow.version",
		},
		{
			name: "unsupported version",
			raw: map[string]any{"version": 2, "rules": []any{
				mapRule(eventTrigger("group_message"), replyAction("x")),
			}},
			path: "plugins.workflow.version",
		},
		{
			name: "unknown top field",
			raw: map[string]any{"version": 1, "bogus": true, "rules": []any{
				mapRule(eventTrigger("group_message"), replyAction("x")),
			}},
			path: "plugins.workflow.bogus",
		},
		{
			name: "unknown trigger type",
			raw:  baseDoc(mapRule(map[string]any{"type": "webhook"}, replyAction("x"))),
			path: "plugins.workflow.rules[0].trigger.type",
		},
		{
			name: "unknown trigger field",
			raw:  baseDoc(mapRule(map[string]any{"type": "event", "kinds": []any{"group_message"}, "bogus": 1}, replyAction("x"))),
			path: "plugins.workflow.rules[0].trigger.bogus",
		},
		{
			name: "unknown condition type",
			raw: func() map[string]any {
				rule := mapRule(eventTrigger("group_message"), replyAction("x"))
				rule["conditions"] = []any{map[string]any{"type": "magic"}}
				return baseDoc(rule)
			}(),
			path: "plugins.workflow.rules[0].conditions[0].type",
		},
		{
			name: "unknown condition field",
			raw: func() map[string]any {
				rule := mapRule(eventTrigger("group_message"), replyAction("x"))
				rule["conditions"] = []any{map[string]any{"type": "platform", "values": []any{"onebot"}, "bogus": true}}
				return baseDoc(rule)
			}(),
			path: "plugins.workflow.rules[0].conditions[0].bogus",
		},
		{
			name: "unknown action type",
			raw:  baseDoc(mapRule(eventTrigger("group_message"), map[string]any{"type": "shell", "text": "id"})),
			path: "plugins.workflow.rules[0].actions[0].type",
		},
		{
			name: "unknown action field",
			raw:  baseDoc(mapRule(eventTrigger("group_message"), map[string]any{"type": "reply", "text": "x", "bogus": true})),
			path: "plugins.workflow.rules[0].actions[0].bogus",
		},
		{
			name: "duplicate rule id",
			raw: baseDoc(
				mapRule(eventTrigger("group_message"), replyAction("x")),
				mapRule(eventTrigger("group_message"), replyAction("y")),
			),
			path: "plugins.workflow.rules[1].id",
		},
		{
			name: "invalid action template function",
			raw:  baseDoc(mapRule(eventTrigger("group_message"), replyAction(`{{ env "SECRET" }}`))),
			path: "plugins.workflow.rules[0].actions[0].text",
		},
		{
			name: "template call/code escape rejected",
			raw:  baseDoc(mapRule(eventTrigger("group_message"), replyAction(`{{ call .event }}`))),
			path: "plugins.workflow.rules[0].actions[0].text",
		},
		{
			name: "invalid expression function",
			raw: func() map[string]any {
				rule := mapRule(eventTrigger("group_message"), replyAction("x"))
				rule["conditions"] = []any{map[string]any{"type": "expression", "expr": `env("SECRET") == "x"`}}
				return baseDoc(rule)
			}(),
			path: "plugins.workflow.rules[0].conditions[0].expr",
		},
		{
			name: "unknown secret reference",
			raw: baseDoc(mapRule(eventTrigger("group_message"), map[string]any{
				"type": "http", "url": "https://example.com", "headers": map[string]any{"Authorization": "Bearer secret://missing"},
			})),
			path: "plugins.workflow.rules[0].actions[0].headers.Authorization",
		},
		{
			name: "command action not exposed",
			raw:  baseDoc(mapRule(eventTrigger("group_message"), map[string]any{"type": "command", "command": "ping"})),
			path: "plugins.workflow.rules[0].actions[0].command",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig(tc.raw, "plugins.workflow")
			if err == nil {
				t.Fatal("expected validation error")
			}
			firstErrorPath(t, err, tc.path)
			var validation ValidationErrors
			if !errors.As(err, &validation) || len(validation) == 0 {
				t.Fatalf("error is not ValidationErrors: %T %v", err, err)
			}
		})
	}
}

func TestParseConfigEnforcesBoundedDocumentRuleActionAndLimitSizes(t *testing.T) {
	t.Run("max rules", func(t *testing.T) {
		raw := map[string]any{
			"version": 1,
			"limits":  map[string]any{"max_rules": 1},
			"rules": []any{
				mapRule(eventTrigger("group_message"), replyAction("x")),
				mapRule(eventTrigger("private_message"), replyAction("y")),
			},
		}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.rules")
	})
	t.Run("max actions per rule", func(t *testing.T) {
		rule := mapRule(eventTrigger("group_message"), replyAction("x"), replyAction("y"))
		raw := baseDoc(rule)
		raw["limits"] = map[string]any{"max_actions_per_rule": 1}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.rules[0].actions")
	})
	t.Run("max action bytes", func(t *testing.T) {
		raw := baseDoc(mapRule(eventTrigger("group_message"), replyAction(strings.Repeat("a", 600))))
		raw["limits"] = map[string]any{"max_action_bytes": 128}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.rules[0].actions[0]")
	})
	t.Run("max rule bytes", func(t *testing.T) {
		rule := mapRule(eventTrigger("group_message"), replyAction(strings.Repeat("a", 600)))
		raw := baseDoc(rule)
		raw["limits"] = map[string]any{"max_rule_bytes": 256}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.rules[0]")
	})
	t.Run("max template bytes", func(t *testing.T) {
		raw := baseDoc(mapRule(eventTrigger("group_message"), replyAction(strings.Repeat("x", 200))))
		raw["limits"] = map[string]any{"max_template_bytes": 64}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.rules[0].actions[0].text")
	})
	t.Run("max document bytes", func(t *testing.T) {
		raw := baseDoc(mapRule(eventTrigger("group_message"), replyAction(strings.Repeat("a", 600))))
		raw["limits"] = map[string]any{"max_document_bytes": 512}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow:")
	})
	t.Run("limit hard bounds", func(t *testing.T) {
		raw := baseDoc(mapRule(eventTrigger("group_message"), replyAction("x")))
		raw["limits"] = map[string]any{"max_concurrency": 999}
		_, err := ParseConfig(raw, "plugins.workflow")
		firstErrorPath(t, err, "plugins.workflow.limits.max_concurrency")
	})
}

func TestTemplateAllowlistLimitsAndEscapeRejection(t *testing.T) {
	data := map[string]any{
		"content": "  Hello World  ",
		"user":    map[string]any{"id": "42", "name": "alice"},
		"args":    []any{"a", "b"},
	}
	limits := EvalLimits{MaxSteps: 100, MaxOutputBytes: 256}
	got, err := RenderTemplate(`{{ upper (trim .content) }}|{{ lower .user.name }}|{{ join (split "a,b" ",") "-" }}|{{ len .args }}|{{ add 1 2 }}|{{ sha256 "x" }}`, data, limits)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := "HELLO WORLD|alice|a-b|2|3|2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
	if got != want {
		t.Fatalf("render = %q, want %q", got, want)
	}
	// 确定性：同一输入与限制输出字节一致。
	got2, err := RenderTemplate(`{{ upper (trim .content) }}|{{ lower .user.name }}|{{ join (split "a,b" ",") "-" }}|{{ len .args }}|{{ add 1 2 }}|{{ sha256 "x" }}`, data, limits)
	if err != nil || got2 != got {
		t.Fatalf("non-deterministic render: %q vs %q (%v)", got, got2, err)
	}
	for _, raw := range []string{
		`{{ env "SECRET" }}`,
		`{{ exec "cmd" }}`,
		`{{ readFile "/etc/passwd" }}`,
		`{{ call .user }}`,
		`{{ template "x" . }}`,
		`{{ define "x" }}1{{ end }}`,
		`{{ .missing.key }}`,
	} {
		if _, err := RenderTemplate(raw, data, limits); err == nil {
			t.Fatalf("expected template %q to fail", raw)
		}
	}
	if _, err := RenderTemplate(`{{ upper .content }}`, data, EvalLimits{MaxSteps: 100, MaxOutputBytes: 3}); !errors.Is(err, ErrEvalLimit) {
		t.Fatalf("output limit error = %v, want ErrEvalLimit", err)
	}
	if _, err := RenderTemplate(`{{ upper (upper (upper "x")) }}`, data, EvalLimits{MaxSteps: 2, MaxOutputBytes: 64}); !errors.Is(err, ErrEvalLimit) {
		t.Fatalf("step limit error = %v, want ErrEvalLimit", err)
	}
	calls := 0
	clockFn := func() time.Time {
		calls++
		return time.Unix(int64(calls), 0).UTC()
	}
	limits = EvalLimits{MaxSteps: 1000, MaxOutputBytes: 64, Deadline: time.Unix(3, 0), Now: clockFn}
	if _, err := RenderTemplate(`{{ upper (lower (trim " X ")) }}`, data, limits); !errors.Is(err, ErrEvalLimit) {
		t.Fatalf("time limit error = %v, want ErrEvalLimit", err)
	}
}

func TestExpressionEvaluationAndSandbox(t *testing.T) {
	data := map[string]any{
		"content": "Hello World",
		"user":    map[string]any{"id": "42", "roles": []any{"admin"}},
		"count":   2,
	}
	limits := EvalLimits{MaxSteps: 200, MaxOutputBytes: 128}
	result, err := EvalExpression(`contains(lower(.content), "world") and .count * 3 == 6 and "admin" in .user.roles`, data, limits)
	if err != nil || result != true {
		t.Fatalf("expression result = %v, err = %v", result, err)
	}
	if _, err := EvalExpression(`env("SECRET") != ""`, data, limits); err == nil {
		t.Fatal("env() must be rejected in expressions")
	}
	if _, err := EvalExpression(`1 / 0`, data, limits); err == nil {
		t.Fatal("division by zero must fail")
	}
	if _, err := EvalExpression(strings.Repeat("1 + ", 50)+"1", data, EvalLimits{MaxSteps: 5, MaxOutputBytes: 128}); !errors.Is(err, ErrEvalLimit) {
		t.Fatalf("step limit error = %v, want ErrEvalLimit", err)
	}
}

func TestPreviewStoreIsolatesWritesAndRecordsDiffs(t *testing.T) {
	base := newMemoryTestStore(t)
	ctx := t.Context()
	if err := base.Put(ctx, "workflow", "v1/chat/c/k", []byte("before")); err != nil {
		t.Fatal(err)
	}
	preview := NewPreviewStore(base)
	got, err := preview.Get(ctx, "workflow", "v1/chat/c/k")
	if err != nil || string(got) != "before" {
		t.Fatalf("preview read-through = %q, %v", got, err)
	}
	if err := preview.Put(ctx, "workflow", "v1/chat/c/k", []byte("after")); err != nil {
		t.Fatal(err)
	}
	if err := preview.Put(ctx, "workflow", "v1/chat/c/new", []byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := preview.Delete(ctx, "workflow", "v1/chat/c/del"); err != nil {
		t.Fatal(err)
	}
	// 基础 store 完全不变。
	raw, err := base.Get(ctx, "workflow", "v1/chat/c/k")
	if err != nil || string(raw) != "before" {
		t.Fatalf("base mutated: %q, %v", raw, err)
	}
	if _, err := base.Get(ctx, "workflow", "v1/chat/c/new"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("base new key leaked: %v", err)
	}
	diffs := preview.Diffs()
	if len(diffs) != 2 {
		t.Fatalf("diffs = %+v, want 2", diffs)
	}
	preview.Reset()
	if got, err := preview.Get(ctx, "workflow", "v1/chat/c/k"); err != nil || string(got) != "before" {
		t.Fatalf("reset preview = %q, %v", got, err)
	}
	if len(preview.Diffs()) != 0 {
		t.Fatalf("diffs after reset = %+v", preview.Diffs())
	}
}

func FuzzParseConfigBytes(f *testing.F) {
	f.Add([]byte("version: 1\nrules: []\n"))
	f.Add([]byte("version: 1\nrules:\n  - id: r1\n    trigger: {type: event, kinds: [group_message]}\n    actions: [{type: reply, text: '{{ .content }}'}]\n"))
	f.Add([]byte("version: 1\nrules:\n  - id: r1\n    trigger: {type: timer, every: 1m}\n    actions: [{type: state, op: set, key: k, value: v}]\n"))
	f.Add([]byte("version: 1\nmachines:\n  - {name: onboard, initial: start, states: [start, done], transitions: [{from: start, to: done, event: finish}]}\nrules:\n  - id: r1\n    trigger: {type: event, kinds: [group_message]}\n    actions: [{type: fsm, machine: onboard, state: done}]\n"))
	f.Add([]byte("version: 1\nmachines:\n  - {name: onboard, states: []}\nrules:\n  - id: r1\n    trigger: {type: event, kinds: [group_message]}\n    actions: [{type: fsm, machine: ghost, state: missing}]\n"))
	f.Add([]byte("version: 1\nmachines:\n  - {name: onboard, initial: ghost, states: [start], transitions: [{from: start, to: ghost}]}\n"))
	f.Add([]byte("version: [broken"))
	f.Add([]byte("not-a-map"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			return
		}
		doc, err := ParseConfigBytes(data, "plugins.workflow")
		if err != nil {
			if doc != nil {
				t.Fatalf("non-nil doc on error: %v", err)
			}
			return
		}
		if doc == nil {
			t.Fatal("nil doc without error")
		}
	})
}
