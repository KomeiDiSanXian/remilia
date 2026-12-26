package ai

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestValidateToolNormalizesAndRejectsInvalid(t *testing.T) {
	schema := jsonx.RawMessage(`{"type":"object"}`)
	tool, err := ValidateTool(Tool{Name: "  lookup  ", Schema: schema, Permission: "  ai.tool.lookup  ", RequiresApproval: true, Timeout: time.Second},
		ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "ok", nil }))
	if err != nil {
		t.Fatalf("ValidateTool: %v", err)
	}
	if tool.Name != "lookup" || tool.Permission != "ai.tool.lookup" || !tool.RequiresApproval || tool.Timeout != time.Second {
		t.Fatalf("normalized tool = %+v", tool)
	}
	schema[0] = 'X'
	if string(tool.Schema) != `{"type":"object"}` {
		t.Fatalf("schema aliased caller slice: %s", tool.Schema)
	}
	exec := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "", nil })
	cases := []struct {
		name string
		tool Tool
		exec ToolExecutor
	}{
		{"empty name", Tool{}, exec},
		{"bad name", Tool{Name: "bad name"}, exec},
		{"nil exec", Tool{Name: "ok"}, nil},
		{"invalid schema", Tool{Name: "ok", Schema: jsonx.RawMessage(`{broken`)}, exec},
		{"negative timeout", Tool{Name: "ok", Timeout: -time.Second}, exec},
	}
	for _, tc := range cases {
		if _, err := ValidateTool(tc.tool, tc.exec); !errors.Is(err, ErrInvalidTool) {
			t.Fatalf("%s error = %v, want ErrInvalidTool", tc.name, err)
		}
	}
}

func TestPluginToolNameDeterministicAndSanitized(t *testing.T) {
	got := PluginToolName("weather.bot", "look up/x")
	if got != "plugin_weather_bot_look_up_x" {
		t.Fatalf("PluginToolName = %q", got)
	}
	if again := PluginToolName("weather.bot", "look up/x"); again != got {
		t.Fatalf("PluginToolName not deterministic: %q != %q", again, got)
	}
}

func TestToolHubNamespacingConflictAndAtomicReplace(t *testing.T) {
	hub := NewToolHub()
	execA := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "a", nil })
	execB := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "b", nil })
	if err := hub.ReplaceOwner("host/a", []ToolRegistration{
		{Tool: Tool{Name: "plugin_a_lookup", Permission: "ai.tool.a"}, Executor: execA},
		{Tool: Tool{Name: "plugin_a_echo"}, Executor: execA},
	}); err != nil {
		t.Fatalf("ReplaceOwner a: %v", err)
	}
	if err := hub.ReplaceOwner("host/b", []ToolRegistration{
		{Tool: Tool{Name: "plugin_b_lookup"}, Executor: execB},
	}); err != nil {
		t.Fatalf("ReplaceOwner b: %v", err)
	}
	listed := hub.List()
	if len(listed) != 3 || listed[0].Name != "plugin_a_echo" || listed[1].Name != "plugin_a_lookup" || listed[2].Name != "plugin_b_lookup" {
		t.Fatalf("List = %+v", listed)
	}
	if tool, ok := hub.Get("plugin_a_lookup"); !ok || tool.Permission != "ai.tool.a" {
		t.Fatalf("Get = (%+v, %v)", tool, ok)
	}

	// 同一批重复名失败且不改变现有工具。
	if err := hub.ReplaceOwner("host/a", []ToolRegistration{
		{Tool: Tool{Name: "plugin_a_new"}, Executor: execA},
		{Tool: Tool{Name: "plugin_a_new"}, Executor: execA},
	}); !errors.Is(err, ErrToolConflict) {
		t.Fatalf("duplicate batch error = %v, want ErrToolConflict", err)
	}
	if len(hub.OwnerTools("host/a")) != 2 || !hub.Has("plugin_a_lookup") {
		t.Fatalf("failed duplicate replace mutated owner: %+v", hub.OwnerTools("host/a"))
	}

	// 跨提供方冲突确定性拒绝，原工具保留。
	if err := hub.ReplaceOwner("host/b", []ToolRegistration{
		{Tool: Tool{Name: "plugin_a_lookup"}, Executor: execB},
	}); !errors.Is(err, ErrToolConflict) || !strings.Contains(err.Error(), "host/a") {
		t.Fatalf("cross-owner conflict error = %v", err)
	}
	if !hub.Has("plugin_b_lookup") || hub.Has("plugin_a_lookup") == false {
		t.Fatalf("failed cross-owner replace mutated tools: %+v", hub.List())
	}

	// 原子替换：旧名删除、新名可见。
	if err := hub.ReplaceOwner("host/a", []ToolRegistration{
		{Tool: Tool{Name: "plugin_a_v2", Permission: "ai.tool.a2"}, Executor: execA},
	}); err != nil {
		t.Fatalf("atomic replace: %v", err)
	}
	if hub.Has("plugin_a_lookup") || hub.Has("plugin_a_echo") || !hub.Has("plugin_a_v2") {
		t.Fatalf("replace result = %+v", hub.List())
	}
	if err := hub.ReplaceOwner("host/a", nil); err != nil {
		t.Fatalf("empty replace: %v", err)
	}
	if len(hub.OwnerTools("host/a")) != 0 || hub.Has("plugin_a_v2") {
		t.Fatalf("empty replace left tools: %+v", hub.List())
	}
}

func TestToolHubReplaceRejectsOverCapAndPreservesTools(t *testing.T) {
	hub := NewToolHub()
	exec := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "ok", nil })
	tools := make([]ToolRegistration, MaxToolsPerOwner+1)
	for i := range tools {
		tools[i] = ToolRegistration{Tool: Tool{Name: "plugin_x_t" + string(rune('a'+i%26)) + string(rune('0'+i/26))}, Executor: exec}
	}
	if err := hub.ReplaceOwner("x", tools); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("over-cap error = %v, want ErrInvalidTool", err)
	}
	if len(hub.List()) != 0 {
		t.Fatalf("over-cap replace published tools: %+v", hub.List())
	}
}

func TestToolHubExecutePermissionBeforeHandlerAndPanicRecovery(t *testing.T) {
	hub := NewToolHub()
	var calls atomic.Int32
	if err := hub.ReplaceOwner("host/demo", []ToolRegistration{{
		Tool: Tool{Name: "demo_tool", Permission: "ai.tool.demo"},
		Executor: ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
			calls.Add(1)
			return "args=" + string(args), nil
		}),
	}}); err != nil {
		t.Fatalf("ReplaceOwner: %v", err)
	}
	if _, err := hub.ExecuteResult(context.Background(), "demo_tool", nil,
		AuthorizerFunc(func(context.Context, string) bool { return false })); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("denied error = %v, want ErrToolDenied", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler called despite denial: %d", calls.Load())
	}
	if _, err := hub.ExecuteResult(context.Background(), "demo_tool", nil, nil); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("nil authorizer error = %v, want ErrToolDenied", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler called with nil authorizer: %d", calls.Load())
	}
	out, err := hub.ExecuteResult(context.Background(), "demo_tool", jsonx.RawMessage(`{"x":1}`),
		AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out.Content != `args={"x":1}` {
		t.Fatalf("ExecuteResult = (%+v, %v)", out, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if _, err := hub.ExecuteResult(context.Background(), "missing", nil,
		AuthorizerFunc(func(context.Context, string) bool { return true })); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("missing error = %v, want ErrToolNotFound", err)
	}

	if err := hub.ReplaceOwner("host/bad", []ToolRegistration{{
		Tool: Tool{Name: "panic_tool"},
		Executor: ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			calls.Add(1)
			panic("hub executor exploded")
		}),
	}}); err != nil {
		t.Fatalf("register panic tool: %v", err)
	}
	_, err = hub.ExecuteResult(context.Background(), "panic_tool", nil,
		AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err == nil || !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "hub executor exploded") {
		t.Fatalf("panic error = %v", err)
	}
	if !hub.Has("demo_tool") {
		t.Fatal("panic removed unrelated tool")
	}
}

func TestToolHubRemovalAndReplacementCancelInFlightAndRejectStaleResult(t *testing.T) {
	authorizer := AuthorizerFunc(func(context.Context, string) bool { return true })

	// #729：在 synctest 气泡内验证移除/替换取消在途调用与拒绝过期结果，避免真实时钟等待。
	t.Run("remove cancels context and returns not found", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hub := NewToolHub()
			started := make(chan struct{})
			finished := make(chan struct{})
			var canceled atomic.Bool
			if err := hub.ReplaceOwner("host/demo", []ToolRegistration{{
				Tool: Tool{Name: "blocking"},
				Executor: ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
					close(started)
					<-ctx.Done()
					canceled.Store(true)
					close(finished)
					return "", ctx.Err()
				}),
			}}); err != nil {
				t.Fatalf("ReplaceOwner: %v", err)
			}
			errCh := make(chan error, 1)
			go func() {
				_, err := hub.ExecuteResult(context.Background(), "blocking", nil, authorizer)
				errCh <- err
			}()
			<-started
			hub.RemoveOwner("host/demo")
			select {
			case err := <-errCh:
				if !errors.Is(err, ErrToolNotFound) {
					t.Fatalf("in-flight remove error = %v, want ErrToolNotFound", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight tool call did not return after RemoveOwner (deadlock guard)")
			}
			<-finished
			if !canceled.Load() {
				t.Fatal("handler context was not canceled on RemoveOwner")
			}
			if hub.Has("blocking") {
				t.Fatal("tool still present after RemoveOwner")
			}
		})
	})

	t.Run("replacement rejects stale success and cancels old generation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hub := NewToolHub()
			started := make(chan struct{})
			release := make(chan struct{})
			var oldCalls, newCalls atomic.Int32
			if err := hub.ReplaceOwner("host/demo", []ToolRegistration{{
				Tool: Tool{Name: "same"},
				Executor: ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
					oldCalls.Add(1)
					close(started)
					<-release // 故意忽略 ctx，验证 hub 的 stale 结果检查
					return "stale", nil
				}),
			}}); err != nil {
				t.Fatalf("ReplaceOwner old: %v", err)
			}
			errCh := make(chan error, 1)
			go func() {
				_, err := hub.ExecuteResult(context.Background(), "same", nil, authorizer)
				errCh <- err
			}()
			<-started
			if err := hub.ReplaceOwner("host/demo", []ToolRegistration{{
				Tool: Tool{Name: "same"},
				Executor: ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
					newCalls.Add(1)
					return "fresh", nil
				}),
			}}); err != nil {
				t.Fatalf("ReplaceOwner new: %v", err)
			}
			close(release)
			select {
			case err := <-errCh:
				if !errors.Is(err, ErrToolNotFound) {
					t.Fatalf("stale success error = %v, want ErrToolNotFound", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stale tool call did not return (deadlock guard)")
			}
			out, err := hub.ExecuteResult(context.Background(), "same", nil, authorizer)
			if err != nil || out.Content != "fresh" || newCalls.Load() != 1 {
				t.Fatalf("fresh tool = (%+v, %v) calls=%d", out, err, newCalls.Load())
			}
			if oldCalls.Load() != 1 {
				t.Fatalf("old executor calls = %d, want 1", oldCalls.Load())
			}
		})
	})
}

func TestToolHubConcurrentReplaceListExecuteRaceFree(t *testing.T) {
	hub := NewToolHub()
	exec := ToolExecutorFunc(func(ctx context.Context, args jsonx.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return string(args), nil
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := "host/" + string(rune('a'+i))
			for round := range 20 {
				name := "plugin_" + string(rune('a'+i)) + "_tool"
				if err := hub.ReplaceOwner(owner, []ToolRegistration{{Tool: Tool{Name: name}, Executor: exec}}); err != nil {
					t.Errorf("ReplaceOwner: %v", err)
					return
				}
				if round%3 == 0 {
					_ = hub.List()
					_, _ = hub.ExecuteResult(context.Background(), name, jsonx.RawMessage(`{}`), AuthorizerFunc(func(context.Context, string) bool { return true }))
				}
				if round%5 == 0 {
					hub.RemoveOwner(owner)
				}
			}
		}(i)
	}
	wg.Wait()
	// 清理后无残留 owner。
	for i := range 8 {
		hub.RemoveOwner("host/" + string(rune('a'+i)))
	}
	if len(hub.List()) != 0 {
		t.Fatalf("List after cleanup = %+v", hub.List())
	}
}
