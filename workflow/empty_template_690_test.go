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

func rule690(id string, trigger map[string]any, actions ...map[string]any) map[string]any {
	list := make([]any, len(actions))
	for i := range actions {
		list[i] = actions[i]
	}
	return map[string]any{"id": id, "trigger": trigger, "actions": list}
}

func textConditionDoc690(cond map[string]any) map[string]any {
	rule := mapRule(eventTrigger("group_message"), replyAction("hit"))
	rule["conditions"] = []any{cond}
	return baseDoc(rule)
}

func expectWorkflowValidation690(t *testing.T, raw map[string]any, wantPath string, wantSubstrings ...string) {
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
			break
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
	errs := ValidateConfig(raw, "plugins.workflow")
	if len(errs) == 0 {
		t.Fatal("ValidateConfig returned no errors")
	}
	found = false
	for _, item := range errs {
		if item.Path == wantPath {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ValidateConfig errors = %+v, want path %q", errs, wantPath)
	}
	report := ValidateReport(raw, "plugins.workflow")
	if len(report.ValidationErrors) == 0 || len(report.Plans) != 0 {
		t.Fatalf("ValidateReport = %+v, want validation errors and no plans", report)
	}
	if !strings.Contains(strings.Join(report.ValidationErrors, "; "), wantPath) {
		t.Fatalf("ValidateReport errors = %v, want path %q", report.ValidationErrors, wantPath)
	}
}

func assertEmptyTemplate690(t *testing.T, name string, tmpl *compiledTemplate) {
	t.Helper()
	if tmpl == nil {
		t.Fatalf("%s compiled template = nil, want non-nil empty template", name)
	}
	if tmpl.raw != "" {
		t.Fatalf("%s template raw = %q, want empty", name, tmpl.raw)
	}
	got, err := tmpl.render(map[string]any{}, EvalLimits{MaxSteps: 100, MaxOutputBytes: 64})
	if err != nil || got != "" {
		t.Fatalf("%s render = (%q, %v), want empty output", name, got, err)
	}
}

// 回归 #690：显式空字符串模板必须在编译后保持非 nil 并渲染为 ""，
// 省略字段才保持 nil；校验接受即编译，不得静默丢弃。
func TestWorkflowOptionalTemplatePresenceCompilesEmpty690(t *testing.T) {
	raw := map[string]any{
		"version": 1,
		"exposed_commands": []any{
			map[string]any{"name": "echo"},
		},
		"rules": []any{
			rule690("reply", eventTrigger("group_message"), map[string]any{"type": "reply", "text": "r"}),
			rule690("send", eventTrigger("group_message"),
				map[string]any{"type": "send", "text": "s"},
				map[string]any{"type": "send", "text": "s2", "chat_id": "{{ .chat.id }}"},
			),
			rule690("egress", eventTrigger("group_message"),
				map[string]any{"type": "egress", "text": "e"},
				map[string]any{"type": "egress", "text": "e2", "chat_id": "", "user_id": ""},
			),
			rule690("ai", eventTrigger("group_message"),
				map[string]any{"type": "ai", "prompt": "p"},
				map[string]any{"type": "ai", "prompt": "p2", "system": ""},
			),
			rule690("http", eventTrigger("group_message"),
				map[string]any{"type": "http", "url": "https://example.test/1"},
				map[string]any{"type": "http", "url": "https://example.test/2", "body": "", "headers": map[string]any{"X-Empty": ""}},
			),
			rule690("state", eventTrigger("group_message"),
				map[string]any{"type": "state", "op": "delete", "key": "k"},
				map[string]any{"type": "state", "op": "delete", "key": "k2", "value": ""},
				map[string]any{"type": "state", "op": "increment", "key": "n", "value": ""},
				map[string]any{"type": "state", "op": "set", "key": "s", "value": "v"},
			),
			rule690("command", eventTrigger("group_message"),
				map[string]any{"type": "command", "command": "echo", "args": []any{"", "x"}},
			),
			rule690("timer-omitted", map[string]any{"type": "timer", "every": "1m"}, replyAction("t")),
			rule690("timer-empty", map[string]any{"type": "timer", "every": "1m", "chat_id": ""}, replyAction("t2")),
			rule690("timer-set", map[string]any{"type": "timer", "every": "1m", "chat_id": "c-{{ .account.account }}"}, replyAction("t3")),
		},
	}
	if errs := ValidateConfig(raw, "plugins.workflow"); len(errs) != 0 {
		t.Fatalf("ValidateConfig valid document errors = %+v", errs)
	}
	if report := ValidateReport(raw, "plugins.workflow"); len(report.ValidationErrors) != 0 || report.Rules != 10 {
		t.Fatalf("ValidateReport = %+v, want 10 valid rules", report)
	}
	doc, err := ParseConfig(raw, "plugins.workflow")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	rule := func(id string) *compiledRule {
		t.Helper()
		cr, ok := doc.compiled.byID[id]
		if !ok {
			t.Fatalf("compiled rule %q missing", id)
		}
		return cr
	}

	// 必填非空模板（reply/send/egress text、ai prompt、http url、state key）保持非 nil。
	reply := rule("reply").actions[0]
	if reply.text == nil || reply.text.raw != "r" {
		t.Fatalf("reply text = %+v, want compiled %q", reply.text, "r")
	}

	send := rule("send").actions
	if send[0].chatID != nil {
		t.Fatalf("omitted send chat_id compiled = %+v, want nil", send[0].chatID)
	}
	if send[1].chatID == nil || send[1].chatID.raw != "{{ .chat.id }}" {
		t.Fatalf("send chat_id template = %+v, want compiled non-empty template", send[1].chatID)
	}

	egress := rule("egress").actions
	if egress[0].chatID != nil || egress[0].userID != nil {
		t.Fatalf("omitted egress targets compiled: chat=%+v user=%+v", egress[0].chatID, egress[0].userID)
	}
	assertEmptyTemplate690(t, "egress.chat_id", egress[1].chatID)
	assertEmptyTemplate690(t, "egress.user_id", egress[1].userID)

	ai := rule("ai").actions
	if ai[0].system != nil {
		t.Fatalf("omitted ai system compiled = %+v, want nil", ai[0].system)
	}
	if ai[0].prompt == nil || ai[0].prompt.raw != "p" || ai[1].prompt == nil || ai[1].prompt.raw != "p2" {
		t.Fatalf("ai prompts = %+v/%+v, want compiled prompts", ai[0].prompt, ai[1].prompt)
	}
	assertEmptyTemplate690(t, "ai.system", ai[1].system)

	httpActions := rule("http").actions
	if httpActions[0].body != nil || len(httpActions[0].headers) != 0 {
		t.Fatalf("omitted http body/headers compiled: body=%+v headers=%d", httpActions[0].body, len(httpActions[0].headers))
	}
	if httpActions[0].url == nil || httpActions[1].url == nil {
		t.Fatalf("http url templates not compiled: %+v/%+v", httpActions[0].url, httpActions[1].url)
	}
	assertEmptyTemplate690(t, "http.body", httpActions[1].body)
	if len(httpActions[1].headers) != 1 || httpActions[1].headers[0].name != "X-Empty" || httpActions[1].headers[0].literal {
		t.Fatalf("http empty header = %+v, want one non-literal template header", httpActions[1].headers)
	}
	assertEmptyTemplate690(t, "http.headers.X-Empty", httpActions[1].headers[0].tmpl)

	stateActions := rule("state").actions
	if stateActions[0].value != nil {
		t.Fatalf("omitted state delete value compiled = %+v, want nil", stateActions[0].value)
	}
	assertEmptyTemplate690(t, "state.delete.value", stateActions[1].value)
	assertEmptyTemplate690(t, "state.increment.value", stateActions[2].value)
	if stateActions[3].value == nil || stateActions[3].value.raw != "v" {
		t.Fatalf("state set value = %+v, want compiled %q", stateActions[3].value, "v")
	}
	for i, ca := range stateActions {
		if ca.stateKey == nil {
			t.Fatalf("state action[%d] key template not compiled", i)
		}
	}

	command := rule("command").actions[0]
	if len(command.args) != 2 {
		t.Fatalf("command args compiled count = %d, want 2", len(command.args))
	}
	assertEmptyTemplate690(t, "command.args[0]", command.args[0])
	if command.args[1] == nil || command.args[1].raw != "x" {
		t.Fatalf("command.args[1] = %+v, want compiled %q", command.args[1], "x")
	}

	if got := rule("timer-omitted").trigger.chatID; got != nil {
		t.Fatalf("omitted timer chat_id compiled = %+v, want nil", got)
	}
	assertEmptyTemplate690(t, "timer.chat_id empty", rule("timer-empty").trigger.chatID)
	if got := rule("timer-set").trigger.chatID; got == nil || got.raw != "c-{{ .account.account }}" {
		t.Fatalf("timer chat_id template = %+v, want compiled template", got)
	}
}

// 回归 #690：显式空模板与必填/类型边界的校验矩阵；校验错误必须带精确路径，
// 并在 ParseConfig/ValidateConfig/ValidateReport 间一致。
func TestWorkflowEmptyTemplateValidationMatrix690(t *testing.T) {
	eventRule := func(actions ...map[string]any) map[string]any {
		return baseDoc(rule690("r", eventTrigger("group_message"), actions...))
	}
	fsmDoc := func(action map[string]any) map[string]any {
		raw := eventRule(action)
		raw["machines"] = []any{map[string]any{"name": "onboard", "initial": "start", "states": []any{"start", "asked"}}}
		return raw
	}
	commandDoc := func(action map[string]any) map[string]any {
		raw := eventRule(action)
		raw["exposed_commands"] = []any{map[string]any{"name": "echo"}}
		return raw
	}
	timerDoc := func(trigger map[string]any) map[string]any {
		return baseDoc(rule690("r", trigger, replyAction("tick")))
	}
	oversizeText := func(withLimits bool) map[string]any {
		value := strings.Repeat("a", 65)
		if !withLimits {
			value = strings.Repeat("a", DefaultLimits().MaxTemplateBytes+1)
		}
		raw := textConditionDoc690(map[string]any{"type": "text", "op": "equals", "pattern": "x", "value": value})
		if withLimits {
			raw["limits"] = map[string]any{"max_template_bytes": 64}
		}
		return raw
	}
	cases := []struct {
		name       string
		raw        map[string]any
		path       string
		substrings []string
	}{
		{
			name: "reply empty text",
			raw:  eventRule(map[string]any{"type": "reply", "text": ""}),
			path: "plugins.workflow.rules[0].actions[0].text",
		},
		{
			name:       "send empty text",
			raw:        eventRule(map[string]any{"type": "send", "text": ""}),
			path:       "plugins.workflow.rules[0].actions[0].text",
			substrings: []string{"send text template is required"},
		},
		{
			name:       "send explicit empty chat_id rejected",
			raw:        eventRule(map[string]any{"type": "send", "text": "ok", "chat_id": ""}),
			path:       "plugins.workflow.rules[0].actions[0].chat_id",
			substrings: []string{"non-empty template string"},
		},
		{
			name:       "egress empty text",
			raw:        eventRule(map[string]any{"type": "egress", "text": ""}),
			path:       "plugins.workflow.rules[0].actions[0].text",
			substrings: []string{"egress text template is required"},
		},
		{
			name:       "egress chat_id non-string",
			raw:        eventRule(map[string]any{"type": "egress", "text": "e", "chat_id": 1}),
			path:       "plugins.workflow.rules[0].actions[0].chat_id",
			substrings: []string{"chat_id must be a template string"},
		},
		{
			name:       "ai empty prompt",
			raw:        eventRule(map[string]any{"type": "ai", "prompt": ""}),
			path:       "plugins.workflow.rules[0].actions[0].prompt",
			substrings: []string{"prompt template is required"},
		},
		{
			name:       "ai system non-string",
			raw:        eventRule(map[string]any{"type": "ai", "prompt": "p", "system": 1}),
			path:       "plugins.workflow.rules[0].actions[0].system",
			substrings: []string{"system must be a template string"},
		},
		{
			name:       "http empty url",
			raw:        eventRule(map[string]any{"type": "http", "url": ""}),
			path:       "plugins.workflow.rules[0].actions[0].url",
			substrings: []string{"url template is required"},
		},
		{
			name:       "http body non-string",
			raw:        eventRule(map[string]any{"type": "http", "url": "https://example.test/x", "body": 1}),
			path:       "plugins.workflow.rules[0].actions[0].body",
			substrings: []string{"body must be a template string"},
		},
		{
			name:       "http header value non-string",
			raw:        eventRule(map[string]any{"type": "http", "url": "https://example.test/x", "headers": map[string]any{"X-Bad": 1}}),
			path:       "plugins.workflow.rules[0].actions[0].headers",
			substrings: []string{`key "X-Bad": expected string`},
		},
		{
			name:       "state empty key",
			raw:        eventRule(map[string]any{"type": "state", "op": "delete", "key": ""}),
			path:       "plugins.workflow.rules[0].actions[0].key",
			substrings: []string{"state key template is required"},
		},
		{
			name:       "state set explicit empty value rejected",
			raw:        eventRule(map[string]any{"type": "state", "op": "set", "key": "k", "value": ""}),
			path:       "plugins.workflow.rules[0].actions[0].value",
			substrings: []string{"state set requires value"},
		},
		{
			name:       "state value non-string",
			raw:        eventRule(map[string]any{"type": "state", "op": "set", "key": "k", "value": 1}),
			path:       "plugins.workflow.rules[0].actions[0].value",
			substrings: []string{"value must be a template string"},
		},
		{
			name:       "fsm empty state",
			raw:        fsmDoc(map[string]any{"type": "fsm", "machine": "onboard", "state": ""}),
			path:       "plugins.workflow.rules[0].actions[0].state",
			substrings: []string{"state template is required"},
		},
		{
			name:       "fsm data non-string",
			raw:        fsmDoc(map[string]any{"type": "fsm", "machine": "onboard", "state": "asked", "data": map[string]any{"note": 1}}),
			path:       "plugins.workflow.rules[0].actions[0].data",
			substrings: []string{`key "note": expected string`},
		},
		{
			name: "fsm data oversized template",
			raw: func() map[string]any {
				raw := fsmDoc(map[string]any{
					"type": "fsm", "machine": "onboard", "state": "asked",
					"data": map[string]any{"note": strings.Repeat("x", 65)},
				})
				raw["limits"] = map[string]any{"max_template_bytes": 64}
				return raw
			}(),
			path:       "plugins.workflow.rules[0].actions[0].data.note",
			substrings: []string{"template size 65 exceeds limit 64"},
		},
		{
			name:       "timer chat_id non-string",
			raw:        timerDoc(map[string]any{"type": "timer", "every": "1m", "chat_id": 1}),
			path:       "plugins.workflow.rules[0].trigger.chat_id",
			substrings: []string{"chat_id must be a string template"},
		},
		{
			name:       "timer chat_id invalid template",
			raw:        timerDoc(map[string]any{"type": "timer", "every": "1m", "chat_id": `{{ env "SECRET" }}`}),
			path:       "plugins.workflow.rules[0].trigger.chat_id",
			substrings: []string{"env"},
		},
		{
			name:       "text value non-string",
			raw:        textConditionDoc690(map[string]any{"type": "text", "op": "equals", "pattern": "x", "value": 1}),
			path:       "plugins.workflow.rules[0].conditions[0].value",
			substrings: []string{"value must be a template string"},
		},
		{
			name:       "text value list rejected",
			raw:        textConditionDoc690(map[string]any{"type": "text", "op": "equals", "pattern": "x", "value": []any{"a"}}),
			path:       "plugins.workflow.rules[0].conditions[0].value",
			substrings: []string{"value must be a template string"},
		},
		{
			name:       "text value invalid template",
			raw:        textConditionDoc690(map[string]any{"type": "text", "op": "equals", "pattern": "x", "value": `{{ env "SECRET" }}`}),
			path:       "plugins.workflow.rules[0].conditions[0].value",
			substrings: []string{"env"},
		},
		{
			name:       "text value oversized template",
			raw:        oversizeText(true),
			path:       "plugins.workflow.rules[0].conditions[0].value",
			substrings: []string{"template size 65 exceeds limit 64"},
		},
		{
			name:       "text value oversized default limit",
			raw:        oversizeText(false),
			path:       "plugins.workflow.rules[0].conditions[0].value",
			substrings: []string{"exceeds limit 4096"},
		},
		{
			name:       "command args non-string element",
			raw:        commandDoc(map[string]any{"type": "command", "command": "echo", "args": []any{1}}),
			path:       "plugins.workflow.rules[0].actions[0].args",
			substrings: []string{"expected string"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectWorkflowValidation690(t, tc.raw, tc.path, tc.substrings...)
		})
	}
}

// 回归 #690：text 条件显式 value（包含 ""）必须编译并按渲染结果比较，
// 省略 value 才使用默认事件正文；空模板不能回落到事件内容。
func TestWorkflowTextConditionExplicitEmptyValue690(t *testing.T) {
	t.Run("presence and compile", func(t *testing.T) {
		doc := executorDoc(t, textConditionDoc690(map[string]any{
			"type": "text", "op": "equals", "pattern": "x", "value": "",
		}))
		cc := doc.compiled.rules[0].conditions[0]
		if !cc.condition.valueSet || cc.condition.Value != "" {
			t.Fatalf("explicit empty condition = valueSet:%v Value:%q, want true/empty",
				cc.condition.valueSet, cc.condition.Value)
		}
		assertEmptyTemplate690(t, "text.value", cc.value)

		doc = executorDoc(t, textConditionDoc690(map[string]any{
			"type": "text", "op": "equals", "pattern": "x",
		}))
		cc = doc.compiled.rules[0].conditions[0]
		if cc.condition.valueSet || cc.value != nil {
			t.Fatalf("omitted value compiled: valueSet=%v value=%+v, want false/nil",
				cc.condition.valueSet, cc.value)
		}

		doc = executorDoc(t, textConditionDoc690(map[string]any{
			"type": "text", "op": "equals", "pattern": "x", "value": nil,
		}))
		cc = doc.compiled.rules[0].conditions[0]
		if cc.condition.valueSet || cc.value != nil {
			t.Fatalf("null value compiled: valueSet=%v value=%+v, want false/nil",
				cc.condition.valueSet, cc.value)
		}

		doc = executorDoc(t, textConditionDoc690(map[string]any{
			"type": "text", "op": "equals", "pattern": "42", "value": "{{ .user.id }}",
		}))
		cc = doc.compiled.rules[0].conditions[0]
		if !cc.condition.valueSet || cc.value == nil || cc.value.raw != "{{ .user.id }}" {
			t.Fatalf("template value = valueSet:%v value:%+v, want compiled template",
				cc.condition.valueSet, cc.value)
		}
		rendered, err := cc.value.render(map[string]any{"user": map[string]any{"id": "42"}}, EvalLimits{MaxSteps: 100, MaxOutputBytes: 64})
		if err != nil || rendered != "42" {
			t.Fatalf("template value render = (%q, %v), want 42", rendered, err)
		}

		// 仅空白字符串不是空字符串，必须保留原始值且不作为 empty 处理。
		doc = executorDoc(t, textConditionDoc690(map[string]any{
			"type": "text", "op": "equals", "pattern": "x", "value": "   ",
		}))
		cc = doc.compiled.rules[0].conditions[0]
		if !cc.condition.valueSet || cc.value == nil || cc.value.raw != "   " {
			t.Fatalf("whitespace value = valueSet:%v value:%+v, want preserved raw whitespace template",
				cc.condition.valueSet, cc.value)
		}
	})

	cases := []struct {
		name    string
		cond    map[string]any
		content string
		want    bool
	}{
		{
			name:    "explicit empty regex matches empty string not content",
			cond:    map[string]any{"type": "text", "op": "regex", "pattern": "^$", "value": ""},
			content: "foo",
			want:    true,
		},
		{
			name:    "explicit empty equals does not match event content",
			cond:    map[string]any{"type": "text", "op": "equals", "pattern": "foo", "value": ""},
			content: "foo",
			want:    false,
		},
		{
			name:    "explicit empty not_equals matches non-empty content",
			cond:    map[string]any{"type": "text", "op": "not_equals", "pattern": "foo", "value": ""},
			content: "foo",
			want:    true,
		},
		{
			name:    "explicit empty contains does not match event content",
			cond:    map[string]any{"type": "text", "op": "contains", "pattern": "foo", "value": ""},
			content: "foo",
			want:    false,
		},
		{
			name:    "explicit empty not_contains matches event content",
			cond:    map[string]any{"type": "text", "op": "not_contains", "pattern": "foo", "value": ""},
			content: "foo",
			want:    true,
		},
		{
			name:    "explicit empty prefix does not match event content",
			cond:    map[string]any{"type": "text", "op": "prefix", "pattern": "foo", "value": ""},
			content: "foo",
			want:    false,
		},
		{
			name:    "explicit empty suffix does not match event content",
			cond:    map[string]any{"type": "text", "op": "suffix", "pattern": "foo", "value": ""},
			content: "foo",
			want:    false,
		},
		{
			name:    "explicit empty negate flips empty regex result",
			cond:    map[string]any{"type": "text", "negate": true, "op": "regex", "pattern": "^$", "value": ""},
			content: "foo",
			want:    false,
		},
		{
			name:    "explicit template value renders user id",
			cond:    map[string]any{"type": "text", "op": "equals", "pattern": "42", "value": "{{ .user.id }}"},
			content: "foo",
			want:    true,
		},
		{
			name:    "omitted value equals event content",
			cond:    map[string]any{"type": "text", "op": "equals", "pattern": "foo"},
			content: "foo",
			want:    true,
		},
		{
			name:    "omitted value not_equals event content",
			cond:    map[string]any{"type": "text", "op": "not_equals", "pattern": "foo"},
			content: "foo",
			want:    false,
		},
		{
			name:    "omitted value contains event content",
			cond:    map[string]any{"type": "text", "op": "contains", "pattern": "oo"},
			content: "foo",
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := executorDoc(t, textConditionDoc690(tc.cond))
			emit := &testEmitter{}
			exec := newCoreExecutor(t, doc, emit)
			ev := executorEvent(event.KindGroupMessage, tc.content, "690-text-"+tc.name)
			if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
				t.Fatalf("ExecuteEvent: %v", err)
			}
			if dead := exec.DeadLetters(); len(dead) != 0 {
				t.Fatalf("unexpected dead letters: %+v", dead)
			}
			if got := emit.count() > 0; got != tc.want {
				t.Fatalf("condition matched = %v, want %v (cond=%v content=%q stats=%+v)",
					got, tc.want, tc.cond, tc.content, exec.Stats())
			}
		})
	}
}

func newFSMManager690(t *testing.T, store state.Store) *fsm.Manager {
	t.Helper()
	fsmMgr := fsm.New(store)
	if err := fsmMgr.Register(fsm.Definition{
		Name: "onboard", Initial: "start", TTL: time.Minute,
		Handler: func(*engine.Context, *fsm.Session) error { return nil },
	}); err != nil {
		t.Fatalf("fsm Register: %v", err)
	}
	return fsmMgr
}

func newFSMExecutor690(t *testing.T, raw map[string]any, emit *testEmitter) (*Executor, *fsm.Manager) {
	t.Helper()
	doc := executorDoc(t, raw)
	fsmMgr := newFSMManager690(t, state.NewMemory())
	exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.FSM = fsmMgr })
	return exec, fsmMgr
}

// 回归 #690：FSM 动作显式空 data 值必须校验通过、编译为非 nil 空模板，
// 执行时写入空字符串并推进状态，不再报 “template is not compiled” 死信。
func TestWorkflowFSMExplicitEmptyData690(t *testing.T) {
	newRaw := func(withData bool, dryRun bool) map[string]any {
		action := map[string]any{"type": "fsm", "machine": "onboard", "state": "asked"}
		if withData {
			action["data"] = map[string]any{"note": "", "who": "{{ .user.id }}"}
		}
		raw := fsmDoc586(
			[]any{machine586("onboard", "start", []any{"start", "asked"})},
			fsmRule586(action),
		)
		if dryRun {
			raw["dry_run"] = true
		}
		return raw
	}

	t.Run("parse validate compile presence", func(t *testing.T) {
		raw := newRaw(true, false)
		if errs := ValidateConfig(raw, "plugins.workflow"); len(errs) != 0 {
			t.Fatalf("ValidateConfig explicit empty fsm data errors = %+v", errs)
		}
		if report := ValidateReport(raw, "plugins.workflow"); len(report.ValidationErrors) != 0 || report.Rules != 1 {
			t.Fatalf("ValidateReport = %+v, want valid single rule", report)
		}
		doc, err := ParseConfig(raw, "plugins.workflow")
		if err != nil {
			t.Fatalf("ParseConfig explicit empty fsm data: %v", err)
		}
		ca := doc.compiled.rules[0].actions[0]
		if ca.state == nil || ca.state.raw != "asked" {
			t.Fatalf("fsm state template = %+v, want compiled asked", ca.state)
		}
		if len(ca.data) != 2 || ca.data["who"] == nil || ca.data["who"].raw != "{{ .user.id }}" {
			t.Fatalf("fsm compiled data = %+v, want note+who templates", ca.data)
		}
		assertEmptyTemplate690(t, "fsm.data.note", ca.data["note"])
		if ca.action.Data["note"] != "" {
			t.Fatalf("public action data note = %q, want preserved empty", ca.action.Data["note"])
		}

		omitted := executorDoc(t, newRaw(false, false))
		omittedAction := omitted.compiled.rules[0].actions[0]
		if omittedAction.data != nil {
			t.Fatalf("omitted fsm data compiled = %+v, want nil", omittedAction.data)
		}
	})

	t.Run("execution writes empty string and advances", func(t *testing.T) {
		emit := &testEmitter{}
		exec, fsmMgr := newFSMExecutor690(t, newRaw(true, false), emit)
		ev := executorEvent(event.KindGroupMessage, "go", "690-fsm-empty")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent: %v", err)
		}
		if dead := exec.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
		if got := exec.Stats().Actions["fsm"]; got != 1 {
			t.Fatalf("fsm actions = %d, want 1 (stats=%+v)", got, exec.Stats())
		}
		session, err := fsmMgr.Get(context.Background(), engine.NewContext(context.Background(), ev, emit), "onboard")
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
	})

	t.Run("omitted data does not write fields", func(t *testing.T) {
		emit := &testEmitter{}
		exec, fsmMgr := newFSMExecutor690(t, newRaw(false, false), emit)
		ev := executorEvent(event.KindGroupMessage, "go", "690-fsm-omitted")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent: %v", err)
		}
		if dead := exec.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
		session, err := fsmMgr.Get(context.Background(), engine.NewContext(context.Background(), ev, emit), "onboard")
		if err != nil {
			t.Fatalf("fsm Get: %v", err)
		}
		if session.State != "asked" {
			t.Fatalf("fsm state = %q, want asked", session.State)
		}
		if got, ok := session.Get("note"); ok {
			t.Fatalf("omitted data wrote note = %v", got)
		}
		if len(session.Data) != 0 {
			t.Fatalf("omitted data session fields = %+v, want empty", session.Data)
		}
	})

	t.Run("persisted empty data survives manager restart", func(t *testing.T) {
		raw := newRaw(true, false)
		doc := executorDoc(t, raw)
		store := state.NewMemory()
		mgr1 := newFSMManager690(t, store)
		emit := &testEmitter{}
		exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.FSM = mgr1 })
		ev := executorEvent(event.KindGroupMessage, "go", "690-fsm-restart")
		ctx := engine.NewContext(context.Background(), ev, emit)
		if err := exec.ExecuteEvent(ctx); err != nil {
			t.Fatalf("ExecuteEvent: %v", err)
		}
		if dead := exec.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters = %+v, want none", dead)
		}
		// 新建 Manager 共享同一 state.Store：无内存缓存，必须从持久记录恢复空值。
		mgr2 := newFSMManager690(t, store)
		session, err := mgr2.Get(context.Background(), ctx, "onboard")
		if err != nil {
			t.Fatalf("Get after restart: %v", err)
		}
		if session.State != "asked" {
			t.Fatalf("fsm state after restart = %q, want asked", session.State)
		}
		if got, ok := session.Get("note"); !ok || got != "" {
			t.Fatalf("fsm persisted note after restart = (%v, %v), want present empty string", got, ok)
		}
	})

	t.Run("dry-run preview plans empty data without touching fsm", func(t *testing.T) {
		emit := &testEmitter{}
		exec, fsmMgr := newFSMExecutor690(t, newRaw(true, true), emit)
		ev := executorEvent(event.KindGroupMessage, "go", "690-fsm-dry")
		if err := exec.ExecuteEvent(engine.NewContext(context.Background(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent dry-run: %v", err)
		}
		if emit.count() != 0 {
			t.Fatalf("dry-run emitted effects: %d", emit.count())
		}
		if dead := exec.DeadLetters(); len(dead) != 0 {
			t.Fatalf("dry-run dead letters = %+v, want none", dead)
		}
		report := exec.Report()
		if len(report.Plans) != 1 || len(report.Plans[0].Actions) != 1 {
			t.Fatalf("dry-run report = %+v, want one plan/action", report)
		}
		plan := report.Plans[0]
		if plan.Status != "planned" || len(plan.Errors) != 0 {
			t.Fatalf("dry-run plan = %+v, want planned without errors", plan)
		}
		action := plan.Actions[0]
		if action.Status != "planned" || action.Summary != "onboard -> asked" || action.Detail["data_keys"] != 2 {
			t.Fatalf("dry-run fsm action = %+v, want planned onboard -> asked with 2 data keys", action)
		}
		readEv := executorEvent(event.KindGroupMessage, "go", "690-fsm-dry-read")
		if _, err := fsmMgr.Get(context.Background(), engine.NewContext(context.Background(), readEv, emit), "onboard"); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("dry-run touched fsm session: %v", err)
		}
	})
}
