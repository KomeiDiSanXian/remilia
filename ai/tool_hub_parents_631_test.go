package ai

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func hubExec(label string) ToolExecutor {
	return ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return label, nil })
}

// TestToolHubParentCatalogAggregationIsolationAndConflict631 验证共享父目录
// 聚合、账号本地目录隔离、冲突确定性拒绝、权限检查与并发安全。
func TestToolHubParentCatalogAggregationIsolationAndConflict631(t *testing.T) {
	shared := NewToolHub()
	if err := shared.ReplaceOwner("node-host/weather", []ToolRegistration{
		{Tool: Tool{Name: "plugin_weather_lookup", Permission: "ai.tool.weather.lookup"}, Executor: hubExec("shared")},
	}); err != nil {
		t.Fatalf("shared ReplaceOwner: %v", err)
	}
	acctA := NewToolHubWithParents(shared)
	acctB := NewToolHubWithParents(shared)
	if err := acctA.ReplaceOwner("acct-host/a/tool", []ToolRegistration{
		{Tool: Tool{Name: "plugin_local_a_only"}, Executor: hubExec("a")},
	}); err != nil {
		t.Fatalf("acctA ReplaceOwner: %v", err)
	}
	if !acctA.Has("plugin_weather_lookup") || !acctB.Has("plugin_weather_lookup") {
		t.Fatal("parent catalog tool not visible in both account hubs")
	}
	if acctB.Has("plugin_local_a_only") || acctA.Has("plugin_local_a_only") != true {
		t.Fatalf("account local tool isolation broken: A=%+v B=%+v", acctA.List(), acctB.List())
	}
	if len(acctB.List()) != 1 || acctB.List()[0].Name != "plugin_weather_lookup" {
		t.Fatalf("acctB List = %+v", acctB.List())
	}
	if err := acctB.ReplaceOwner("acct-host/b/conflict", []ToolRegistration{
		{Tool: Tool{Name: "plugin_weather_lookup"}, Executor: hubExec("conflict")},
	}); !errors.Is(err, ErrToolConflict) {
		t.Fatalf("parent collision err = %v, want ErrToolConflict", err)
	}
	auth := AuthorizerFunc(func(_ context.Context, permission string) bool { return permission == "ai.tool.weather.lookup" })
	out, err := acctB.ExecuteResult(context.Background(), "plugin_weather_lookup", nil, auth)
	if err != nil || out.Content != "shared" {
		t.Fatalf("aggregated ExecuteResult = (%+v, %v)", out, err)
	}
	if _, err := acctB.ExecuteResult(context.Background(), "plugin_weather_lookup", nil, AuthorizerFunc(func(context.Context, string) bool { return false })); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("denied aggregated tool err = %v, want ErrToolDenied", err)
	}

	// 并发注册/读取/执行只移除父目录 owner 时不影响账号本地工具。
	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 16 {
				if i%2 == 0 {
					_ = acctB.List()
					if _, ok := acctB.Get("plugin_weather_lookup"); !ok {
						failed.Add(1)
					}
				} else {
					if err := acctA.ReplaceOwner("acct-host/a/dyn", []ToolRegistration{
						{Tool: Tool{Name: "plugin_dyn"}, Executor: hubExec("dyn")},
					}); err != nil {
						failed.Add(1)
					}
					_ = j
				}
			}
		}(i)
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("concurrent parent hub operations failed %d times", failed.Load())
	}
	shared.RemoveOwner("node-host/weather")
	if acctA.Has("plugin_weather_lookup") || acctB.Has("plugin_weather_lookup") {
		t.Fatal("removed parent tool still visible")
	}
	if !acctA.Has("plugin_local_a_only") {
		t.Fatal("parent removal deleted account local tool")
	}
}
