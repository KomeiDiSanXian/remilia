package ai

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRegistryListAndExecute(t *testing.T) {
	registry := NewRegistry()
	var gotArgs string
	if err := registry.Register(Tool{Name: "b", Permission: "ai.tool.b"}, ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		gotArgs = string(args)
		return "b-result", nil
	})); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if err := registry.Register(Tool{Name: "a"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		return "a-result", nil
	})); err != nil {
		t.Fatalf("Register a: %v", err)
	}
	tools := registry.List()
	if len(tools) != 2 || tools[0].Name != "a" || tools[1].Name != "b" {
		t.Fatalf("List = %+v", tools)
	}
	authorizer := AuthorizerFunc(func(_ context.Context, permission string) bool {
		return permission == "ai.tool.b"
	})
	out, err := registry.Execute(context.Background(), "b", jsonx.RawMessage(`{"x":1}`), authorizer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "b-result" || gotArgs != `{"x":1}` {
		t.Fatalf("out=%q args=%q", out, gotArgs)
	}
	if _, err := registry.Execute(context.Background(), "a", nil, authorizer); err != nil {
		t.Fatalf("Execute a: %v", err)
	}
}

func TestRegistryDeniesBeforeExecution(t *testing.T) {
	registry := NewRegistry()
	calls := 0
	if err := registry.Register(Tool{Name: "danger", Permission: "ai.tool.danger"}, ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		calls++
		return "should not run", nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	_, err := registry.Execute(context.Background(), "danger", nil, AuthorizerFunc(func(context.Context, string) bool { return false }))
	if !errors.Is(err, ErrToolDenied) {
		t.Fatalf("error = %v", err)
	}
	if calls != 0 {
		t.Fatalf("executor ran %d times", calls)
	}
	_, err = registry.Execute(context.Background(), "danger", nil, nil)
	if !errors.Is(err, ErrToolDenied) {
		t.Fatalf("nil authorizer error = %v", err)
	}
	if calls != 0 {
		t.Fatalf("executor ran after nil authorizer: %d", calls)
	}
}

func TestRegistryValidation(t *testing.T) {
	registry := NewRegistry()
	exec := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "", nil })
	cases := []struct {
		name string
		tool Tool
		exec ToolExecutor
	}{
		{"empty name", Tool{}, exec},
		{"invalid name", Tool{Name: "bad name"}, exec},
		{"nil executor", Tool{Name: "ok"}, nil},
		{"invalid schema", Tool{Name: "ok", Schema: jsonx.RawMessage(`{not json`)}, exec},
	}
	for _, tc := range cases {
		if err := registry.Register(tc.tool, tc.exec); !errors.Is(err, ErrInvalidTool) {
			t.Fatalf("%s: error = %v", tc.name, err)
		}
	}
	if err := registry.Register(Tool{Name: "ok"}, exec); err != nil {
		t.Fatalf("Register ok: %v", err)
	}
	if err := registry.Register(Tool{Name: "ok"}, exec); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("duplicate error = %v", err)
	}
	if _, err := registry.Execute(context.Background(), "missing", nil, nil); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("missing error = %v", err)
	}
	if _, err := registry.Execute(context.Background(), "ok", jsonx.RawMessage(`[]`), nil); !errors.Is(err, ErrInvalidArguments) {
		t.Fatalf("arguments error = %v", err)
	}
}

func TestRegistryDefaultArguments(t *testing.T) {
	registry := NewRegistry()
	var got string
	if err := registry.Register(Tool{Name: "echo"}, ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		got = string(args)
		return "ok", nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := registry.Execute(context.Background(), "echo", nil, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.TrimSpace(got) != "{}" {
		t.Fatalf("default args = %q", got)
	}
}
