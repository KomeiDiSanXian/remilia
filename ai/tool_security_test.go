package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRegistryConcurrentRegisterListExecute(t *testing.T) {
	registry := NewRegistry()
	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	var registered atomic.Int32
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			name := fmt.Sprintf("tool-%02d", i)
			err := registry.Register(Tool{Name: name, Permission: "ai.tool." + name, Schema: jsonx.RawMessage(`{"type":"object"}`)},
				ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
					return name + ":" + string(args), nil
				}))
			if err != nil {
				t.Errorf("Register %s: %v", name, err)
				return
			}
			registered.Add(1)
		}(i)
	}
	close(start)
	wg.Wait()
	if registered.Load() != workers {
		t.Fatalf("registered = %d, want %d", registered.Load(), workers)
	}

	tools := registry.List()
	if len(tools) != workers {
		t.Fatalf("List = %d tools, want %d", len(tools), workers)
	}
	for i, tool := range tools {
		if want := fmt.Sprintf("tool-%02d", i); tool.Name != want {
			t.Fatalf("List[%d] = %q, want %q", i, tool.Name, want)
		}
	}

	authorizer := AuthorizerFunc(func(context.Context, string) bool { return true })
	barrier := make(chan struct{})
	var execWG sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		execWG.Add(1)
		go func(i int) {
			defer execWG.Done()
			<-barrier
			name := fmt.Sprintf("tool-%02d", i)
			// 同时验证并发 Execute 与 List 读取不产生数据竞争或错配。
			_ = registry.List()
			out, err := registry.Execute(context.Background(), name, jsonx.RawMessage(`{"i":1}`), authorizer)
			if err != nil {
				errs <- fmt.Errorf("Execute %s: %w", name, err)
				return
			}
			if want := name + `:{"i":1}`; out != want {
				errs <- fmt.Errorf("Execute %s = %q, want %q", name, out, want)
			}
		}(i)
	}
	close(barrier)
	execWG.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 同名并发注册只能有一个成功。
	const contenders = 8
	var cwg sync.WaitGroup
	var successes atomic.Int32
	duplicateStart := make(chan struct{})
	dupErrs := make(chan error, contenders)
	for range contenders {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			<-duplicateStart
			err := registry.Register(Tool{Name: "contested"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
				return "ok", nil
			}))
			switch {
			case err == nil:
				successes.Add(1)
			case errors.Is(err, ErrInvalidTool) && strings.Contains(err.Error(), "already registered"):
				// expected loser
			default:
				dupErrs <- err
			}
		}()
	}
	close(duplicateStart)
	cwg.Wait()
	close(dupErrs)
	for err := range dupErrs {
		t.Fatalf("unexpected duplicate registration error: %v", err)
	}
	if successes.Load() != 1 {
		t.Fatalf("contested registrations succeeded = %d, want 1", successes.Load())
	}
}

func TestRegistrySchemaAndSnapshotIsolation(t *testing.T) {
	registry := NewRegistry()
	schema := jsonx.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	if err := registry.Register(Tool{Name: "search", Schema: schema, Description: "d", Permission: "  ai.tool.search  "},
		ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "ok", nil })); err != nil {
		t.Fatalf("Register: %v", err)
	}
	// 修改调用方传入的 schema 字节不得影响注册表。
	schema[0] = 'X'
	first := registry.List()
	if len(first) != 1 {
		t.Fatalf("List = %+v", first)
	}
	if got := string(first[0].Schema); got != `{"type":"object","properties":{"q":{"type":"string"}}}` {
		t.Fatalf("schema after caller mutation = %q", got)
	}
	if first[0].Permission != "ai.tool.search" {
		t.Fatalf("permission = %q, want trimmed", first[0].Permission)
	}
	// 修改 List 返回的快照也不得影响后续调用。
	first[0].Schema[0] = 'Y'
	second := registry.List()
	if got := string(second[0].Schema); got != `{"type":"object","properties":{"q":{"type":"string"}}}` {
		t.Fatalf("schema after snapshot mutation = %q", got)
	}

	// 名称两端空白会被规范化；与原名称的重复检测一致。
	if err := registry.Register(Tool{Name: "  spaced  "}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		return "ok", nil
	})); err != nil {
		t.Fatalf("Register spaced: %v", err)
	}
	if !registry.Has("spaced") || registry.Has("  spaced  ") {
		t.Fatalf("normalized tool missing: %+v", registry.List())
	}
	if err := registry.Register(Tool{Name: "spaced"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		return "other", nil
	})); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("duplicate normalized name error = %v", err)
	}
}

func TestRegistryExecutorPanicBecomesError(t *testing.T) {
	registry := NewRegistry()
	var calls atomic.Int32
	if err := registry.Register(Tool{Name: "boom"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		calls.Add(1)
		panic("executor exploded")
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	out, err := registry.Execute(context.Background(), "boom", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "executor exploded") {
		t.Fatalf("Execute panic = (%q, %v), want error containing panic details", out, err)
	}
	if out != "" {
		t.Fatalf("output = %q, want empty on panic", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	// 触发 panic 之后注册表仍然可用，其他工具可以继续执行。
	if err := registry.Register(Tool{Name: "ok"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		return "fine", nil
	})); err != nil {
		t.Fatalf("Register after panic: %v", err)
	}
	if out, err := registry.Execute(context.Background(), "ok", nil, nil); err != nil || out != "fine" {
		t.Fatalf("Execute after panic = %q, %v", out, err)
	}
}

func TestRegistryCancellationBeforeAndDuringExecution(t *testing.T) {
	registry := NewRegistry()
	var authorizerCalls, executorCalls atomic.Int32
	started := make(chan struct{})
	if err := registry.Register(Tool{Name: "cancelable", Permission: "ai.tool.cancelable"},
		ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
			executorCalls.Add(1)
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	authorizer := AuthorizerFunc(func(context.Context, string) bool {
		authorizerCalls.Add(1)
		return true
	})

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := registry.Execute(canceled, "cancelable", nil, authorizer); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Execute error = %v, want context.Canceled", err)
	}
	if authorizerCalls.Load() != 0 || executorCalls.Load() != 0 {
		t.Fatalf("pre-canceled calls = authorizer %d executor %d, want 0/0", authorizerCalls.Load(), executorCalls.Load())
	}

	ctx, cancelRun := context.WithCancel(context.Background())
	done := make(chan struct{})
	var execErr error
	go func() {
		defer close(done)
		_, execErr = registry.Execute(ctx, "cancelable", nil, authorizer)
	}()
	<-started
	cancelRun()
	<-done
	if !errors.Is(execErr, context.Canceled) {
		t.Fatalf("in-flight cancellation error = %v, want context.Canceled", execErr)
	}
	if executorCalls.Load() != 1 {
		t.Fatalf("executor calls = %d, want 1", executorCalls.Load())
	}
}
