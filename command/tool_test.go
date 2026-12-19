package command

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func weatherToolDefinition() Definition {
	return Definition{
		Name:     "weather",
		Usage:    "/weather <city> [days] [unit]",
		Summary:  "查询天气",
		Category: "工具",
		Arguments: []Argument{
			{Name: "city", Type: ArgText, Required: true, Usage: "城市", Min: new(float64(1)), Max: new(float64(20))},
			{Name: "days", Type: ArgInt, Default: "3", Min: new(float64(1)), Max: new(float64(7))},
			{Name: "unit", Type: ArgText, Default: "c", Choices: []string{"c", "f"}},
			{Name: "alerts", Type: ArgBool, Default: "false"},
			{Name: "delay", Type: ArgDuration, Default: "0s", Min: new(float64(0)), Max: new(float64(3600))},
			{Name: "ratio", Type: ArgFloat, Default: "0.5", Pattern: `^0\.5$`},
		},
		Flags: []Argument{
			{Name: "verbose", Type: ArgBool, Default: "false", Usage: "详细输出"},
			{Name: "note", Type: ArgText, Pattern: `^[a-z]+$`, Usage: "备注"},
		},
		Tool: &ToolSpec{
			Name:            "cmd_weather",
			Description:     "查询指定城市的天气",
			Permission:      "ai.tool.cmd.weather",
			RequireApproval: true,
			Timeout:         5 * time.Second,
		},
	}
}

func TestCommandToolOptInMetadataAndValidation(t *testing.T) {
	def := weatherToolDefinition()
	if err := def.Validate(); err != nil {
		t.Fatalf("Validate weather: %v", err)
	}
	if got := def.ToolName(); got != "cmd_weather" {
		t.Fatalf("ToolName = %q", got)
	}
	if got := def.ToolPermission(); got != "ai.tool.cmd.weather" {
		t.Fatalf("ToolPermission = %q", got)
	}
	if got := def.ToolDescription(); got != "查询指定城市的天气" {
		t.Fatalf("ToolDescription = %q", got)
	}
	if !def.ToolRequiresApproval() || def.ToolTimeout() != 5*time.Second {
		t.Fatalf("approval/timeout = %v/%s", def.ToolRequiresApproval(), def.ToolTimeout())
	}

	// 默认 opt-in 未设置时永不暴露，也不命名空间化。
	plain := Definition{Name: "secret", Summary: "nope"}
	if plain.ToolName() != "" {
		t.Fatalf("non-opt-in ToolName = %q", plain.ToolName())
	}
	if _, err := plain.BuildToolInvocation(jsonx.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "not exposed") {
		t.Fatalf("non-opt-in BuildToolInvocation error = %v", err)
	}
	if err := plain.Validate(); err != nil {
		t.Fatalf("plain Validate: %v", err)
	}

	defaultName := Definition{Name: "my-cmd!", Tool: &ToolSpec{}}
	if got := defaultName.ToolName(); got != "cmd_my-cmd" {
		t.Fatalf("default ToolName = %q", got)
	}
	if got := defaultName.ToolPermission(); got != "ai.tool.command.my-cmd!" {
		t.Fatalf("default ToolPermission = %q", got)
	}
	if got := defaultName.ToolDescription(); got != "命令 /my-cmd!" {
		t.Fatalf("default ToolDescription = %q", got)
	}

	cases := []struct {
		name string
		def  Definition
		want string
	}{
		{"invalid tool name", Definition{Name: "x", Tool: &ToolSpec{Name: "bad name"}}, "invalid tool name"},
		{"negative timeout", Definition{Name: "x", Tool: &ToolSpec{Timeout: -time.Second}}, "tool.timeout"},
		{"too long timeout", Definition{Name: "x", Tool: &ToolSpec{Timeout: MaxCommandToolTimeout + time.Second}}, "tool.timeout"},
		{"duplicate flag", Definition{Name: "x", Flags: []Argument{{Name: "a"}, {Name: "a"}}}, "duplicate argument"},
		{"flag conflicts arg", Definition{Name: "x", Arguments: []Argument{{Name: "a"}}, Flags: []Argument{{Name: "a"}}}, "conflicts with positional argument"},
		{"invalid flag type", Definition{Name: "x", Flags: []Argument{{Name: "a", Type: "date"}}}, "unknown type"},
		{"invalid tool choice", Definition{
			Name:      "x",
			Arguments: []Argument{{Name: "a", Type: ArgInt, Choices: []string{"not-int"}}},
			Tool:      &ToolSpec{Name: "cmd_x"},
		}, "invalid choice"},
		{"invalid default choices", Definition{
			Name:      "x",
			Arguments: []Argument{{Name: "a", Default: "bad", Choices: []string{"ok"}}},
			Tool:      &ToolSpec{Name: "cmd_x"},
		}, "invalid default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.def.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestCommandToolSchemaMappingDeterministic(t *testing.T) {
	def := weatherToolDefinition()
	first, err := def.ToolSchema()
	if err != nil {
		t.Fatalf("ToolSchema: %v", err)
	}
	second, err := def.ToolSchema()
	if err != nil {
		t.Fatalf("ToolSchema second: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("ToolSchema not deterministic:\n%s\n%s", first, second)
	}
	if !jsonx.RawMessage(first).IsValid() {
		t.Fatalf("ToolSchema invalid JSON: %s", first)
	}
	var schema struct {
		Type                 string   `json:"type"`
		AdditionalProperties *bool    `json:"additionalProperties"`
		Required             []string `json:"required"`
		Properties           map[string]struct {
			Type        string   `json:"type"`
			Format      string   `json:"format"`
			Description string   `json:"description"`
			Pattern     string   `json:"pattern"`
			Enum        []string `json:"enum"`
			Default     any      `json:"default"`
			Minimum     *float64 `json:"minimum"`
			Maximum     *float64 `json:"maximum"`
			MinLength   *int     `json:"minLength"`
			MaxLength   *int     `json:"maxLength"`
			XMinSeconds *float64 `json:"x-min-seconds"`
			XMaxSeconds *float64 `json:"x-max-seconds"`
		} `json:"properties"`
	}
	if err := jsonx.Unmarshal(first, &schema); err != nil {
		t.Fatalf("decode schema: %v\n%s", err, first)
	}
	if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties {
		t.Fatalf("schema object flags = %+v", schema)
	}
	if len(schema.Required) != 1 || schema.Required[0] != "city" {
		t.Fatalf("required = %+v", schema.Required)
	}
	city := schema.Properties["city"]
	if city.Type != "string" || city.Description != "城市" || city.MinLength == nil || *city.MinLength != 1 || city.MaxLength == nil || *city.MaxLength != 20 {
		t.Fatalf("city = %+v", city)
	}
	days := schema.Properties["days"]
	if days.Type != "integer" || days.Default != float64(3) || days.Minimum == nil || *days.Minimum != 1 || days.Maximum == nil || *days.Maximum != 7 {
		t.Fatalf("days = %+v", days)
	}
	unit := schema.Properties["unit"]
	if unit.Type != "string" || len(unit.Enum) != 2 || unit.Enum[0] != "c" || unit.Enum[1] != "f" || unit.Default != "c" {
		t.Fatalf("unit = %+v", unit)
	}
	alerts := schema.Properties["alerts"]
	if alerts.Type != "boolean" || alerts.Default != false {
		t.Fatalf("alerts = %+v", alerts)
	}
	delay := schema.Properties["delay"]
	if delay.Type != "string" || delay.Format != "duration" || delay.Default != "0s" || delay.XMinSeconds == nil || *delay.XMinSeconds != 0 || delay.XMaxSeconds == nil || *delay.XMaxSeconds != 3600 {
		t.Fatalf("delay = %+v", delay)
	}
	ratio := schema.Properties["ratio"]
	if ratio.Type != "number" || ratio.Pattern != `^0\.5$` || ratio.Default != float64(0.5) {
		t.Fatalf("ratio = %+v", ratio)
	}
	verbose := schema.Properties["verbose"]
	if verbose.Type != "boolean" || !strings.Contains(verbose.Description, "--verbose") || verbose.Default != false {
		t.Fatalf("verbose = %+v", verbose)
	}
	note := schema.Properties["note"]
	if note.Type != "string" || note.Pattern != `^[a-z]+$` || !strings.Contains(note.Description, "--note") {
		t.Fatalf("note = %+v", note)
	}
	if len(schema.Properties) != 8 {
		t.Fatalf("properties count = %d, want 8", len(schema.Properties))
	}
}

func TestCommandToolInvocationTypedMappingAndDefaults(t *testing.T) {
	def := weatherToolDefinition()
	inv, err := def.BuildToolInvocation(jsonx.RawMessage(`{"city":"Paris","days":5,"verbose":true,"note":"ok"}`))
	if err != nil {
		t.Fatalf("BuildToolInvocation: %v", err)
	}
	if inv.Name != "weather" || inv.Sub != "Paris" || len(inv.Args) != 2 || inv.Args[0] != "Paris" || inv.Args[1] != "5" {
		t.Fatalf("invocation args = %+v", inv)
	}
	if inv.Flags["verbose"] != "true" || !inv.BoolFlags["verbose"] || inv.Flags["note"] != "ok" {
		t.Fatalf("invocation flags = %+v bool=%+v", inv.Flags, inv.BoolFlags)
	}
	bound, err := def.Bind(inv)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if city, _ := bound.String("city"); city != "Paris" {
		t.Fatalf("city = %q", city)
	}
	if days, _ := bound.Int("days"); days != 5 {
		t.Fatalf("days = %d", days)
	}
	if unit, _ := bound.String("unit"); unit != "c" {
		t.Fatalf("unit default = %q", unit)
	}
	if alerts, _ := bound.Bool("alerts"); alerts {
		t.Fatalf("alerts default = %v", alerts)
	}
	flags, err := def.BindFlags(inv)
	if err != nil {
		t.Fatalf("BindFlags: %v", err)
	}
	if v, ok := flags["verbose"]; !ok || v.Value != true || v.Type != ArgBool {
		t.Fatalf("verbose flag = %+v", v)
	}
	if v, ok := flags["note"]; !ok || v.Value != "ok" {
		t.Fatalf("note flag = %+v", v)
	}

	// 省略可选参数时使用默认值，flags 默认值也写入 Invocation。
	withDefaults, err := def.BuildToolInvocation(jsonx.RawMessage(`{"city":"Paris"}`))
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if len(withDefaults.Args) != 1 || withDefaults.Args[0] != "Paris" {
		t.Fatalf("default invocation args = %+v", withDefaults.Args)
	}
	if withDefaults.Flags["verbose"] != "false" || withDefaults.BoolFlags["verbose"] {
		t.Fatalf("default bool flag = %+v bool=%+v", withDefaults.Flags, withDefaults.BoolFlags)
	}
	if _, present := withDefaults.Flags["note"]; present {
		t.Fatalf("optional flag without default unexpectedly present: %+v", withDefaults.Flags)
	}
	boundDefaults, err := def.Bind(withDefaults)
	if err != nil {
		t.Fatalf("Bind defaults: %v", err)
	}
	if days, _ := boundDefaults.Int("days"); days != 3 {
		t.Fatalf("days default = %d", days)
	}
	if ratio, _ := boundDefaults.Float("ratio"); ratio != 0.5 {
		t.Fatalf("ratio default = %v", ratio)
	}

	// 中间可选位置参数缺失时按默认值/零值补齐，保证后续参数定位正确。
	optional := Definition{
		Name: "opt",
		Arguments: []Argument{
			{Name: "first", Type: ArgInt, Default: "7"},
			{Name: "second", Type: ArgText},
		},
		Tool: &ToolSpec{Name: "cmd_opt"},
	}
	optInv, err := optional.BuildToolInvocation(jsonx.RawMessage(`{"second":"tail"}`))
	if err != nil {
		t.Fatalf("optional middle: %v", err)
	}
	if len(optInv.Args) != 2 || optInv.Args[0] != "7" || optInv.Args[1] != "tail" {
		t.Fatalf("optional middle args = %+v", optInv.Args)
	}

	optionalZero := Definition{
		Name: "optzero",
		Arguments: []Argument{
			{Name: "first", Type: ArgBool},
			{Name: "second", Type: ArgDuration},
			{Name: "third", Type: ArgText},
		},
		Tool: &ToolSpec{Name: "cmd_optzero"},
	}
	zeroInv, err := optionalZero.BuildToolInvocation(jsonx.RawMessage(`{"third":"x"}`))
	if err != nil {
		t.Fatalf("optional zero: %v", err)
	}
	boundZero, err := optionalZero.Bind(zeroInv)
	if err != nil {
		t.Fatalf("Bind optional zero: %v", err)
	}
	if v, _ := boundZero.Bool("first"); v {
		t.Fatalf("first zero = %v", v)
	}
	if v, _ := boundZero.Duration("second"); v != 0 {
		t.Fatalf("second zero = %v", v)
	}
	if v, _ := boundZero.String("third"); v != "x" {
		t.Fatalf("third = %q", v)
	}

	// 布尔 flag 显式 false 不设置 BoolFlags。
	falseFlag, err := def.BuildToolInvocation(jsonx.RawMessage(`{"city":"Paris","verbose":false}`))
	if err != nil {
		t.Fatalf("false flag: %v", err)
	}
	if falseFlag.Flags["verbose"] != "false" || falseFlag.BoolFlags["verbose"] {
		t.Fatalf("false flag = %+v bool=%+v", falseFlag.Flags, falseFlag.BoolFlags)
	}
}

func TestCommandToolBindingRejectsNonFiniteAndOverflow539(t *testing.T) {
	def := Definition{
		Name: "metric",
		Arguments: []Argument{
			{Name: "ratio", Type: ArgFloat, Required: true, Min: new(float64(0)), Max: new(float64(1))},
			{Name: "delay", Type: ArgDuration, Required: true},
		},
		Flags: []Argument{
			{Name: "threshold", Type: ArgFloat, Min: new(float64(0)), Max: new(float64(1))},
			{Name: "window", Type: ArgDuration},
		},
		Tool: &ToolSpec{Name: "cmd_metric"},
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	valid, err := def.BuildToolInvocation(jsonx.RawMessage(`{"ratio":0.5,"delay":"5s","threshold":0.25,"window":"2s"}`))
	if err != nil {
		t.Fatalf("BuildToolInvocation valid: %v", err)
	}
	if _, err := def.Bind(valid); err != nil {
		t.Fatalf("Bind valid tool invocation: %v", err)
	}
	flags, err := def.BindFlags(valid)
	if err != nil {
		t.Fatalf("BindFlags valid tool invocation: %v", err)
	}
	if v, ok := flags["threshold"]; !ok || v.Value != 0.25 {
		t.Fatalf("threshold = %+v %v", v, ok)
	}
	if v, ok := flags["window"]; !ok || v.Value != 2*time.Second {
		t.Fatalf("window = %+v %v", v, ok)
	}

	// 文本位置参数与工具位置参数（JSON duration 字符串）都必须拒绝非有限/溢出。
	for _, raw := range []string{"NaN", "Inf", "-Inf", "1e30"} {
		t.Run("positional_duration_"+raw, func(t *testing.T) {
			quoted := `"` + raw + `"`
			_, err := def.BuildToolInvocation(jsonx.RawMessage(`{"ratio":0.5,"delay":` + quoted + `}`))
			if err == nil || !strings.Contains(err.Error(), "时长") {
				t.Fatalf("tool duration %q err = %v, want duration rejection", raw, err)
			}
			if _, err := def.Bind(Invocation{Name: "metric", Args: []string{"0.5", raw}}); err == nil || !strings.Contains(err.Error(), "时长") {
				t.Fatalf("text duration %q err = %v, want duration rejection", raw, err)
			}
		})
		t.Run("flag_duration_"+raw, func(t *testing.T) {
			_, err := def.BuildToolInvocation(jsonx.RawMessage(`{"ratio":0.5,"delay":"1s","window":"` + raw + `"}`))
			if err == nil || !strings.Contains(err.Error(), "flag --window") || !strings.Contains(err.Error(), "时长") {
				t.Fatalf("tool flag duration %q err = %v, want flag duration rejection", raw, err)
			}
			_, err = def.BindFlags(Invocation{Name: "metric", Flags: map[string]string{"window": raw}})
			if err == nil || !strings.Contains(err.Error(), "时长") {
				t.Fatalf("BindFlags duration %q err = %v, want duration rejection", raw, err)
			}
		})
	}

	// 工具 flag 绑定路径对 NaN/Inf float64 与文本路径一致拒绝，不能绕过 Min/Max。
	for _, raw := range []string{"NaN", "Inf", "-Inf"} {
		t.Run("flag_float_"+raw, func(t *testing.T) {
			_, err := def.BindFlags(Invocation{Name: "metric", Flags: map[string]string{"threshold": raw}})
			if err == nil || !strings.Contains(err.Error(), "数字") {
				t.Fatalf("BindFlags threshold %q err = %v, want finite number rejection", raw, err)
			}
			_, err = def.Bind(Invocation{Name: "metric", Args: []string{raw, "1s"}})
			if err == nil || !strings.Contains(err.Error(), "数字") {
				t.Fatalf("Bind ratio %q err = %v, want finite number rejection", raw, err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		raw  jsonx.RawMessage
		want string
	}{
		{name: "float json NaN", raw: jsonx.RawMessage(`{"ratio":NaN,"delay":"1s"}`), want: ""},
		{name: "float json Infinity", raw: jsonx.RawMessage(`{"ratio":Infinity,"delay":"1s"}`), want: ""},
		{name: "float json overflow", raw: jsonx.RawMessage(`{"ratio":1e400,"delay":"1s"}`), want: ""},
		{name: "flag float out of max", raw: jsonx.RawMessage(`{"ratio":0.5,"delay":"1s","threshold":1.5}`), want: "不能大于"},
		{name: "positional float out of max", raw: jsonx.RawMessage(`{"ratio":2,"delay":"1s"}`), want: "不能大于"},
		{name: "flag float min/max boundaries", raw: jsonx.RawMessage(`{"ratio":0,"delay":"0s","threshold":1,"window":"2562047h47m16.854775807s"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := def.BuildToolInvocation(tc.raw)
			if tc.want == "" {
				if tc.name == "flag float min/max boundaries" {
					if err != nil {
						t.Fatalf("valid boundary tool invocation rejected: %v", err)
					}
					return
				}
				if err == nil {
					t.Fatalf("BuildToolInvocation accepted non-finite/overflow JSON: %s", tc.raw)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BuildToolInvocation error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCommandToolInvocationStrictValidationAndModelSafeErrors(t *testing.T) {
	def := weatherToolDefinition()
	const secretArg = "SECRET-ARG-SENTINEL-435"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"not object", `[]`, "JSON object"},
		{"malformed", `{broken`, "invalid arguments JSON"},
		{"missing required", `{}`, `missing required argument "city"`},
		{"wrong string type", `{"city":123}`, "must be a string"},
		{"null value", `{"city":null}`, "must be a JSON string"},
		{"wrong int type", `{"city":"Paris","days":` + `"` + secretArg + `"}`, "must be an integer"},
		{"float for int", `{"city":"Paris","days":1.5}`, "must be an integer"},
		{"wrong bool type", `{"city":"Paris","alerts":"yes"}`, "must be a boolean"},
		{"wrong duration type", `{"city":"Paris","delay":5}`, "duration string"},
		{"invalid duration", `{"city":"Paris","delay":"bad"}`, "需要时长"},
		{"invalid choices", `{"city":"Paris","unit":"k"}`, "不在可选范围"},
		{"out of range", `{"city":"Paris","days":9}`, "不能大于"},
		{"pattern mismatch", `{"city":"Paris","ratio":0.6}`, "不符合格式"},
		{"too long text", `{"city":"` + strings.Repeat("x", 21) + `"}`, "不能大于"},
		{"unknown argument", `{"city":"Paris","bogus":1}`, `unknown argument "bogus"`},
		{"unknown flag", `{"city":"Paris","extra":true}`, `unknown argument "extra"`},
		{"flag wrong type", `{"city":"Paris","note":5}`, "must be a string"},
		{"flag pattern", `{"city":"Paris","note":"BAD"}`, "不符合格式"},
		{"trailing garbage", `{"city":"Paris"} garbage`, "invalid arguments JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := def.BuildToolInvocation(jsonx.RawMessage(tc.raw))
			if err == nil {
				t.Fatalf("BuildToolInvocation accepted %s", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
			if tc.name == "wrong int type" {
				if strings.Contains(err.Error(), secretArg) {
					t.Fatalf("type error echoed argument value: %v", err)
				}
			}
		})
	}

	requiredFlag := Definition{
		Name:  "flagreq",
		Flags: []Argument{{Name: "token", Type: ArgText, Required: true}},
		Tool:  &ToolSpec{Name: "cmd_flagreq"},
	}
	if _, err := requiredFlag.BuildToolInvocation(jsonx.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), `missing required flag "token"`) {
		t.Fatalf("missing required flag error = %v", err)
	}
	// BindFlags 对未声明 flag 也严格拒绝并在非 tool 字段上拒绝未知 flag。
	if _, err := def.BindFlags(Invocation{Name: "weather", Flags: map[string]string{"verbose": "true", "bogus": "1"}}); err == nil || !strings.Contains(err.Error(), "未声明 flag") {
		t.Fatalf("BindFlags unknown flag error = %v", err)
	}
	if _, err := def.BindFlags(Invocation{Name: "weather", Flags: map[string]string{"verbose": "maybe"}}); err == nil || !strings.Contains(err.Error(), "需要布尔值") {
		t.Fatalf("BindFlags invalid bool error = %v", err)
	}
}
