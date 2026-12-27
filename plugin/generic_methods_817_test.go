package plugin

import (
	"reflect"
	"strings"
	"testing"
)

// TestContextServiceMethodsNilReceiver817 验证泛型方法的 nil receiver 与旧包级函数
// 的 nil Context 语义一致：不支持 panic，错误/零值结果稳定。
func TestContextServiceMethodsNilReceiver817(t *testing.T) {
	var nilCtx *Context
	if _, err := nilCtx.RequireService[string]("x"); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("nil receiver RequireService err = %v", err)
	}
	if value, ok := nilCtx.OptionalService[string]("x"); ok || value != "" {
		t.Fatalf("nil receiver OptionalService = %q/%v, want zero/false", value, ok)
	}
	if _, err := nilCtx.WatchDependency[string]("x"); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("nil receiver WatchDependency err = %v", err)
	}
	// 包级兼容包装对 nil ctx 调用方法，结果必须与直接方法调用一致。
	if _, err := RequireService[string](nil, "x"); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("wrapper RequireService nil err = %v", err)
	}
	if value, ok := OptionalService[string](nil, "x"); ok || value != "" {
		t.Fatalf("wrapper OptionalService nil = %q/%v, want zero/false", value, ok)
	}
	if _, err := WatchDependency[string](nil, "x"); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("wrapper WatchDependency nil err = %v", err)
	}
}

// TestServiceTypedCompatibilityWrappers817 验证包级 RequireService/OptionalService/
// WatchDependency 包装与方法形式返回值、错误文本完全一致。
func TestServiceTypedCompatibilityWrappers817(t *testing.T) {
	identity := &typedServiceFake{id: "svc-817"}
	ctx := &Context{
		PluginName:   "demo",
		Services:     map[string]any{"identity": identity, "wrong": 42, "typednil": (*typedServiceFake)(nil)},
		declaredDeps: map[string]bool{"identity": true},
	}
	methodValue, methodErr := ctx.RequireService[*typedServiceFake]("identity")
	funcValue, funcErr := RequireService[*typedServiceFake](ctx, "identity")
	if methodErr != nil || funcErr != nil || methodValue != funcValue || methodValue != identity {
		t.Fatalf("RequireService parity = %v/%v vs %v/%v", methodValue, methodErr, funcValue, funcErr)
	}
	_, methodErr = ctx.RequireService[string]("wrong")
	_, funcErr = RequireService[string](ctx, "wrong")
	if methodErr == nil || funcErr == nil || methodErr.Error() != funcErr.Error() {
		t.Fatalf("RequireService wrong-type errors differ: %v vs %v", methodErr, funcErr)
	}
	mOpt, mOK := ctx.OptionalService[*typedServiceFake]("typednil")
	fOpt, fOK := OptionalService[*typedServiceFake](ctx, "typednil")
	if mOK || fOK || mOpt != nil || fOpt != nil {
		t.Fatalf("OptionalService typednil = %v/%v vs %v/%v", mOpt, mOK, fOpt, fOK)
	}
	mHandle, mErr := ctx.WatchDependency[*typedServiceFake]("identity")
	fHandle, fErr := WatchDependency[*typedServiceFake](ctx, "identity")
	if mErr != nil || fErr != nil || mHandle == nil || fHandle == nil || mHandle.Name() != fHandle.Name() {
		t.Fatalf("WatchDependency parity = %v/%v vs %v/%v", mHandle, mErr, fHandle, fErr)
	}
	_, mErr = ctx.WatchDependency[*typedServiceFake]("undeclared")
	_, fErr = WatchDependency[*typedServiceFake](ctx, "undeclared")
	if mErr == nil || fErr == nil || mErr.Error() != fErr.Error() {
		t.Fatalf("WatchDependency errors differ: %v vs %v", mErr, fErr)
	}
}

// TestServiceInstanceAs817 验证 ServiceInstance.As 对匹配、错误类型、缺失与 typed nil
// 的类型安全行为，避免调用方自行断言 inst.Value。
func TestServiceInstanceAs817(t *testing.T) {
	value := &typedServiceFake{id: "inst-817"}
	if got, ok := (ServiceInstance{Value: value}).As[*typedServiceFake](); !ok || got != value {
		t.Fatalf("As matching = %v/%v, want %p/true", got, ok, value)
	}
	if got, ok := (ServiceInstance{Value: value}).As[typedServiceManager](); !ok || got.ID() != "inst-817" {
		t.Fatalf("As interface = %v/%v, want inst-817/true", got, ok)
	}
	if got, ok := (ServiceInstance{Value: 42}).As[string](); ok || got != "" {
		t.Fatalf("As wrong type = %q/%v, want zero/false", got, ok)
	}
	if got, ok := (ServiceInstance{}).As[*typedServiceFake](); ok || got != nil {
		t.Fatalf("As missing = %v/%v, want zero/false", got, ok)
	}
	typedNil := (*typedServiceFake)(nil)
	if got, ok := (ServiceInstance{Value: typedNil}).As[*typedServiceFake](); ok || got != nil {
		t.Fatalf("As typed nil = %v/%v, want zero/false", got, ok)
	}
	if got, ok := (ServiceInstance{Value: typedNil}).As[any](); ok || got != nil {
		t.Fatalf("As typed nil as any = %v/%v, want zero/false", got, ok)
	}
}

type decodeMethodConfig817 struct {
	Mode string   `yaml:"mode" plugin:"required;enum=fast,safe;description=运行模式"`
	Tags []string `yaml:"tags" plugin:"default=a,b;min=1;description=标签"`
}

// TestContextDecodeConfigMethod817 验证 (*Context).DecodeConfig 与包级 DecodeConfig
// 规则一致，并覆盖 nil receiver / nil Config 按空配置处理。
func TestContextDecodeConfigMethod817(t *testing.T) {
	raw := map[string]any{"mode": "fast", "tags": []any{"x", "y"}}
	ctx := &Context{Config: raw}
	got, err := ctx.DecodeConfig[decodeMethodConfig817]()
	if err != nil {
		t.Fatalf("Context.DecodeConfig: %v", err)
	}
	want, err := DecodeConfig[decodeMethodConfig817](raw)
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Context.DecodeConfig = %+v, want %+v", got, want)
	}
	if _, err := (&Context{Config: map[string]any{"mode": "fast", "unknown_817": true}}).DecodeConfig[decodeMethodConfig817](); err == nil ||
		!strings.Contains(err.Error(), `unknown config key(s) "unknown_817"`) {
		t.Fatalf("Context.DecodeConfig unknown key err = %v", err)
	}
	var nilCtx *Context
	if _, methodErr := nilCtx.DecodeConfig[decodeMethodConfig817](); methodErr == nil {
		t.Fatal("nil receiver required config unexpectedly succeeded")
	} else if _, funcErr := DecodeConfig[decodeMethodConfig817](nil); funcErr == nil || methodErr.Error() != funcErr.Error() {
		t.Fatalf("nil receiver required error = %v, want %v", methodErr, funcErr)
	}
	type decodeDefaultsConfig817 struct {
		Name string `yaml:"name" plugin:"default=ok;description=名称"`
	}
	defaults, err := nilCtx.DecodeConfig[decodeDefaultsConfig817]()
	if err != nil {
		t.Fatalf("nil receiver defaults DecodeConfig: %v", err)
	}
	wantDefaults, err := DecodeConfig[decodeDefaultsConfig817](nil)
	if err != nil {
		t.Fatalf("DecodeConfig(nil) defaults: %v", err)
	}
	if !reflect.DeepEqual(defaults, wantDefaults) || defaults.Name != "ok" {
		t.Fatalf("nil receiver defaults = %+v, want %+v", defaults, wantDefaults)
	}
	if _, err := nilCtx.DecodeConfig[string](); err == nil || !strings.Contains(err.Error(), "want a struct") {
		t.Fatalf("nil receiver non-struct err = %v", err)
	}
}
