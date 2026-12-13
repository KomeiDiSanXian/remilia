package command

import (
	"strings"
	"testing"
	"time"
)

//go:fix inline
func limit(v float64) *float64 { return new(v) }

func TestBindTypedArguments(t *testing.T) {
	def := Definition{
		Name: "remind",
		Arguments: []Argument{
			{Name: "target", Type: ArgUser, Required: true, Usage: "提醒对象"},
			{Name: "count", Type: ArgInt, Default: "1", Min: new(float64(1)), Max: new(float64(10))},
			{Name: "delay", Type: ArgDuration, Default: "5m"},
			{Name: "ratio", Type: ArgFloat, Default: "0.5", Min: new(float64(0)), Max: new(float64(1))},
			{Name: "loud", Type: ArgBool, Default: "true"},
			{Name: "mode", Type: ArgText, Default: "fast", Choices: []string{"fast", "slow"}},
		},
	}
	inv := Invocation{Name: "remind", Args: []string{"@alice", "3", "10s", "0.75", "false"}}
	bound, err := def.Bind(inv)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if !bound.Validated() {
		t.Fatal("bound result is not validated")
	}
	if bound.Len() != 6 {
		t.Fatalf("len = %d, want 6", bound.Len())
	}
	if got, ok := bound.String("target"); !ok || got != "@alice" {
		t.Fatalf("target = %q %v", got, ok)
	}
	if got, ok := bound.Int("count"); !ok || got != 3 {
		t.Fatalf("count = %d %v", got, ok)
	}
	if got, ok := bound.Duration("delay"); !ok || got != 10*time.Second {
		t.Fatalf("delay = %v %v", got, ok)
	}
	if got, ok := bound.Float("ratio"); !ok || got != 0.75 {
		t.Fatalf("ratio = %v %v", got, ok)
	}
	if got, ok := bound.Bool("loud"); !ok || got {
		t.Fatalf("loud = %v %v", got, ok)
	}
	// 未提供的位置参数使用默认值。
	if got, ok := bound.String("mode"); !ok || got != "fast" {
		t.Fatalf("mode = %q %v", got, ok)
	}
	pos := bound.Positional()
	if len(pos) != 6 || pos[5].Raw != "fast" || pos[5].Type != ArgText {
		t.Fatalf("positional = %+v", pos)
	}
	if v, ok := bound.At(1); !ok || v.Name != "count" {
		t.Fatalf("At(1) = %+v %v", v, ok)
	}
	if _, ok := bound.At(99); ok {
		t.Fatal("At(99) should fail")
	}
	if v, ok := bound.Lookup("delay"); !ok || v.Value != 10*time.Second {
		t.Fatalf("Lookup(delay) = %+v %v", v, ok)
	}
	if _, ok := bound.Lookup("missing"); ok {
		t.Fatal("Lookup(missing) should fail")
	}
	if _, ok := bound.Int("target"); ok {
		t.Fatal("Int(target) should reject string value")
	}
}

func TestBindOptionalZeroValues(t *testing.T) {
	def := Definition{
		Name: "status",
		Arguments: []Argument{
			{Name: "count", Type: ArgInt},
			{Name: "ratio", Type: ArgFloat},
			{Name: "loud", Type: ArgBool},
			{Name: "delay", Type: ArgDuration},
			{Name: "note"},
		},
	}
	bound, err := def.Bind(Invocation{Name: "status"})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if n, ok := bound.Int("count"); !ok || n != 0 {
		t.Fatalf("count = %d %v", n, ok)
	}
	if f, ok := bound.Float("ratio"); !ok || f != 0 {
		t.Fatalf("ratio = %v %v", f, ok)
	}
	if b, ok := bound.Bool("loud"); !ok || b {
		t.Fatalf("loud = %v %v", b, ok)
	}
	if d, ok := bound.Duration("delay"); !ok || d != 0 {
		t.Fatalf("delay = %v %v", d, ok)
	}
	if s, ok := bound.String("note"); !ok || s != "" {
		t.Fatalf("note = %q %v", s, ok)
	}
}

func TestBindErrors(t *testing.T) {
	intDef := Definition{
		Name:      "timer",
		Arguments: []Argument{{Name: "n", Type: ArgInt, Required: true}},
	}
	choiceDef := Definition{
		Name:      "mode",
		Arguments: []Argument{{Name: "m", Choices: []string{"fast", "slow"}, Required: true}},
	}
	patternDef := Definition{
		Name:      "code",
		Arguments: []Argument{{Name: "c", Pattern: `^[a-z]+$`, Required: true}},
	}
	rangeDef := Definition{
		Name:      "range",
		Arguments: []Argument{{Name: "n", Type: ArgInt, Min: new(float64(1)), Max: new(float64(5)), Required: true}},
	}
	boolDef := Definition{
		Name:      "flag",
		Arguments: []Argument{{Name: "b", Type: ArgBool, Required: true}},
	}
	durationDef := Definition{
		Name:      "wait",
		Arguments: []Argument{{Name: "d", Type: ArgDuration, Required: true}},
	}
	cases := []struct {
		name string
		def  Definition
		args []string
		want string
	}{
		{"missing required", intDef, nil, "缺少必填参数 <n>"},
		{"empty required", intDef, []string{""}, "不能为空"},
		{"int", intDef, []string{"abc"}, "需要整数"},
		{"bool", boolDef, []string{"maybe"}, "需要布尔值"},
		{"duration", durationDef, []string{"soon"}, "需要时长"},
		{"choices", choiceDef, []string{"medium"}, "不在可选范围"},
		{"pattern", patternDef, []string{"ABC"}, "不符合格式"},
		{"min", rangeDef, []string{"0"}, "不能小于"},
		{"max", rangeDef, []string{"9"}, "不能大于"},
		{"too many", intDef, []string{"1", "2"}, "参数过多"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bound, err := tc.def.Bind(Invocation{Name: tc.def.Name, Args: tc.args})
			if err == nil {
				t.Fatalf("Bind succeeded with %+v", bound)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
			if bound.Validated() {
				t.Fatal("failed Bind must not validate")
			}
		})
	}
}

func TestDefinitionValidateArguments(t *testing.T) {
	valid := Definition{
		Name: "valid",
		Arguments: []Argument{
			{Name: "user", Type: ArgUser, Required: true},
			{Name: "count", Type: ArgInt, Default: "2", Min: new(float64(1)), Max: new(float64(9))},
			{Name: "mode", Default: "a", Choices: []string{"a", "b"}},
			{Name: "code", Pattern: `^[0-9]+$`},
		},
		Examples: []string{"/valid @alice 2"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid definition: %v", err)
	}

	cases := []struct {
		name string
		arg  Argument
		want string
	}{
		{"empty name", Argument{Name: ""}, "name is required"},
		{"whitespace name", Argument{Name: "a b"}, "must not contain whitespace"},
		{"dash name", Argument{Name: "-flag"}, "must not start with '-'"},
		{"unknown type", Argument{Name: "x", Type: "date"}, "unknown type"},
		{"required default", Argument{Name: "x", Required: true, Default: "1"}, "must not declare a default"},
		{"choices pattern", Argument{Name: "x", Choices: []string{"a"}, Pattern: "a"}, "mutually exclusive"},
		{"empty choice", Argument{Name: "x", Choices: []string{""}}, "choice must not be empty"},
		{"bad pattern", Argument{Name: "x", Pattern: "("}, "invalid pattern"},
		{"bool range", Argument{Name: "x", Type: ArgBool, Min: new(float64(0))}, "must not declare min/max"},
		{"min max", Argument{Name: "x", Type: ArgInt, Min: new(float64(2)), Max: new(float64(1))}, "is greater than max"},
		{"bad default", Argument{Name: "x", Type: ArgInt, Default: "abc"}, "invalid default"},
		{"default choices", Argument{Name: "x", Default: "c", Choices: []string{"a", "b"}}, "invalid default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			def := Definition{Name: "bad", Arguments: []Argument{tc.arg}}
			err := def.Validate()
			if err == nil {
				t.Fatalf("Validate accepted %+v", tc.arg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestDefinitionValidateRejectsDuplicateAndOptionalOrder(t *testing.T) {
	dup := Definition{Name: "dup", Arguments: []Argument{
		{Name: "x", Required: true},
		{Name: "x"},
	}}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate argument") {
		t.Fatalf("duplicate: %v", err)
	}

	order := Definition{Name: "order", Arguments: []Argument{
		{Name: "optional"},
		{Name: "required", Required: true},
	}}
	if err := order.Validate(); err == nil || !strings.Contains(err.Error(), "must precede optional") {
		t.Fatalf("order: %v", err)
	}
}

func TestBindRejectsInvalidDefinition(t *testing.T) {
	def := Definition{Name: "bad", Arguments: []Argument{{Name: "x", Type: "date"}}}
	if _, err := def.Bind(Invocation{Name: "bad"}); err == nil {
		t.Fatal("Bind should reject invalid definition")
	}
}

func TestBoundZeroValue(t *testing.T) {
	var bound Bound
	if bound.Validated() {
		t.Fatal("zero Bound must not be validated")
	}
	if bound.Len() != 0 || len(bound.Positional()) != 0 {
		t.Fatalf("zero Bound = %+v", bound)
	}
	if _, ok := bound.Lookup("x"); ok {
		t.Fatal("zero Bound lookup should fail")
	}
}
