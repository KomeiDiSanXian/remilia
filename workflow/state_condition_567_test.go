package workflow

import (
	"strconv"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func stateConditionDoc(cond map[string]any) map[string]any {
	rule := mapRule(eventTrigger("group_message"), replyAction("hit"))
	rule["conditions"] = []any{cond}
	return baseDoc(rule)
}

// 回归 #567：显式 equals: "" / not_equals: "" 必须按字段存在性校验、编译，
// 不能被 Go 零值当成未配置而跳过比较（旧实现导致条件恒为 true）。
func TestStateConditionExplicitEmptyStringPresenceAndValidation567(t *testing.T) {
	t.Run("equals empty compiles marker", func(t *testing.T) {
		doc, err := ParseConfig(stateConditionDoc(map[string]any{
			"type": "state", "key": "k", "equals": "",
		}), "")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		cc := doc.compiled.rules[0].conditions[0]
		if !cc.condition.equalsSet || cc.condition.notEqualsSet {
			t.Fatalf("presence flags = equalsSet:%v notEqualsSet:%v, want true/false",
				cc.condition.equalsSet, cc.condition.notEqualsSet)
		}
		if cc.equals == nil || cc.equals.raw != "" {
			t.Fatalf("compiled equals = %+v, want explicit empty template", cc.equals)
		}
		if cc.notEquals != nil {
			t.Fatalf("compiled notEquals = %+v, want nil", cc.notEquals)
		}
	})
	t.Run("not_equals empty compiles marker", func(t *testing.T) {
		doc, err := ParseConfig(stateConditionDoc(map[string]any{
			"type": "state", "key": "k", "not_equals": "",
		}), "")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		cc := doc.compiled.rules[0].conditions[0]
		if !cc.condition.notEqualsSet || cc.condition.equalsSet {
			t.Fatalf("presence flags = equalsSet:%v notEqualsSet:%v, want false/true",
				cc.condition.equalsSet, cc.condition.notEqualsSet)
		}
		if cc.notEquals == nil || cc.notEquals.raw != "" {
			t.Fatalf("compiled notEquals = %+v, want explicit empty template", cc.notEquals)
		}
		if cc.equals != nil {
			t.Fatalf("compiled equals = %+v, want nil", cc.equals)
		}
	})
	t.Run("omitted comparisons do not compile", func(t *testing.T) {
		doc, err := ParseConfig(stateConditionDoc(map[string]any{
			"type": "state", "key": "k", "exists": true,
		}), "")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		cc := doc.compiled.rules[0].conditions[0]
		if cc.equals != nil || cc.notEquals != nil {
			t.Fatalf("omitted comparisons compiled: equals=%+v notEquals=%+v", cc.equals, cc.notEquals)
		}
	})
	for _, tc := range []struct {
		name string
		cond map[string]any
		want string
	}{
		{
			name: "both explicit empty are mutually exclusive",
			cond: map[string]any{"type": "state", "key": "k", "equals": "", "not_equals": ""},
			want: "mutually exclusive",
		},
		{
			name: "non-empty plus explicit empty are mutually exclusive",
			cond: map[string]any{"type": "state", "key": "k", "equals": "x", "not_equals": ""},
			want: "mutually exclusive",
		},
		{
			name: "equals wrong type rejected",
			cond: map[string]any{"type": "state", "key": "k", "equals": 1},
			want: ".equals",
		},
		{
			name: "not_equals wrong type rejected",
			cond: map[string]any{"type": "state", "key": "k", "not_equals": 1},
			want: ".not_equals",
		},
		{
			name: "no comparison or exists rejected",
			cond: map[string]any{"type": "state", "key": "k"},
			want: "requires exists, equals, or not_equals",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig(stateConditionDoc(tc.cond), "")
			firstErrorPath(t, err, tc.want)
		})
	}
}

// 回归 #567：状态条件空缺/空值/非空值与 exists 组合的确定性求值矩阵。
// 语义：equals 要求 key 存在且等于期望值（显式 "" 不匹配缺失 key）；
// not_equals 对缺失 key 为 true，对存在值要求不等于期望值（存在 "" 时 "" 为 false）。
func TestStateConditionExplicitEmptyStringEvaluationMatrix567(t *testing.T) {
	account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
	empty := ""
	nonEmpty := "x"
	cases := []struct {
		name    string
		cond    map[string]any
		initial *string
		want    bool
	}{
		{name: "equals empty absent false", cond: map[string]any{"type": "state", "key": "k", "equals": ""}, initial: nil, want: false},
		{name: "equals empty empty true", cond: map[string]any{"type": "state", "key": "k", "equals": ""}, initial: &empty, want: true},
		{name: "equals empty nonempty false", cond: map[string]any{"type": "state", "key": "k", "equals": ""}, initial: &nonEmpty, want: false},
		{name: "equals value absent false", cond: map[string]any{"type": "state", "key": "k", "equals": "x"}, initial: nil, want: false},
		{name: "equals value empty false", cond: map[string]any{"type": "state", "key": "k", "equals": "x"}, initial: &empty, want: false},
		{name: "equals value match true", cond: map[string]any{"type": "state", "key": "k", "equals": "x"}, initial: &nonEmpty, want: true},
		{name: "not_equals empty absent true", cond: map[string]any{"type": "state", "key": "k", "not_equals": ""}, initial: nil, want: true},
		{name: "not_equals empty empty false", cond: map[string]any{"type": "state", "key": "k", "not_equals": ""}, initial: &empty, want: false},
		{name: "not_equals empty nonempty true", cond: map[string]any{"type": "state", "key": "k", "not_equals": ""}, initial: &nonEmpty, want: true},
		{name: "not_equals value absent true", cond: map[string]any{"type": "state", "key": "k", "not_equals": "x"}, initial: nil, want: true},
		{name: "not_equals value empty true", cond: map[string]any{"type": "state", "key": "k", "not_equals": "x"}, initial: &empty, want: true},
		{name: "not_equals value match false", cond: map[string]any{"type": "state", "key": "k", "not_equals": "x"}, initial: &nonEmpty, want: false},
		{name: "exists false absent true", cond: map[string]any{"type": "state", "key": "k", "exists": false}, initial: nil, want: true},
		{name: "exists false empty false", cond: map[string]any{"type": "state", "key": "k", "exists": false}, initial: &empty, want: false},
		{name: "exists true absent false", cond: map[string]any{"type": "state", "key": "k", "exists": true}, initial: nil, want: false},
		{name: "exists true empty true", cond: map[string]any{"type": "state", "key": "k", "exists": true}, initial: &empty, want: true},
		{name: "exists true plus equals empty absent false", cond: map[string]any{"type": "state", "key": "k", "exists": true, "equals": ""}, initial: nil, want: false},
		{name: "exists true plus equals empty empty true", cond: map[string]any{"type": "state", "key": "k", "exists": true, "equals": ""}, initial: &empty, want: true},
		{name: "exists false plus equals empty empty false", cond: map[string]any{"type": "state", "key": "k", "exists": false, "equals": ""}, initial: &empty, want: false},
		{name: "exists false plus not_equals empty absent true", cond: map[string]any{"type": "state", "key": "k", "exists": false, "not_equals": ""}, initial: nil, want: true},
		{name: "exists false plus not_equals empty empty false", cond: map[string]any{"type": "state", "key": "k", "exists": false, "not_equals": ""}, initial: &empty, want: false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := executorDoc(t, stateConditionDoc(tc.cond))
			store := state.NewMemory()
			fullKey := StateKey("chat", account, "12345", "k")
			if tc.initial != nil {
				if err := store.Put(t.Context(), DefaultNamespace, fullKey, []byte(*tc.initial)); err != nil {
					t.Fatalf("seed state: %v", err)
				}
			}
			emit := &testEmitter{}
			exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Store = store })
			ev := executorEvent(event.KindGroupMessage, "hi", "cond-case-"+strconv.Itoa(i))
			if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
				t.Fatalf("ExecuteEvent: %v", err)
			}
			if got := emit.count() > 0; got != tc.want {
				t.Fatalf("condition matched = %v, want %v; cond=%v initial=%v",
					got, tc.want, tc.cond, initialValue(tc.initial))
			}
		})
	}
	// 模板形式的空值比较同样按显式存在编译，不能退化为恒真。
	t.Run("template equals empty absent false", func(t *testing.T) {
		cond := map[string]any{"type": "state", "key": "k", "equals": "{{ .content }}"}
		doc := executorDoc(t, stateConditionDoc(cond))
		emit := &testEmitter{}
		exec := newCoreExecutor(t, doc, emit, func(cfg *ExecutorConfig) { cfg.Store = state.NewMemory() })
		ev := executorEvent(event.KindGroupMessage, "", "cond-template")
		if err := exec.ExecuteEvent(engine.NewContext(t.Context(), ev, emit)); err != nil {
			t.Fatalf("ExecuteEvent: %v", err)
		}
		if emit.count() != 0 {
			t.Fatalf("template equals matched absent state: effects=%d", emit.count())
		}
	})
}

func initialValue(v *string) string {
	if v == nil {
		return "<absent>"
	}
	return strconv.Quote(*v)
}
