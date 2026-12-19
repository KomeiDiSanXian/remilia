package ai

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRegistryReplaceIsAtomicAndValidatesAllEntries(t *testing.T) {
	registry := NewRegistry()
	exec := ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "ok", nil })
	if err := registry.Register(Tool{Name: "keep", Permission: "ai.tool.keep"}, exec); err != nil {
		t.Fatalf("Register keep: %v", err)
	}
	if err := registry.Register(Tool{Name: "old", Permission: "ai.tool.old"}, exec); err != nil {
		t.Fatalf("Register old: %v", err)
	}

	// 与保留工具冲突时整体拒绝且不删除旧工具。
	err := registry.Replace([]string{"old"}, []ToolRegistration{
		{Tool: Tool{Name: "new"}, Executor: exec},
		{Tool: Tool{Name: "keep"}, Executor: exec},
	})
	if !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("Replace conflict error = %v, want ErrInvalidTool", err)
	}
	if !registry.Has("old") || registry.Has("new") || !registry.Has("keep") {
		t.Fatalf("failed Replace mutated registry: %+v", registry.List())
	}

	// 非法 schema/重复添加在变更前失败。
	err = registry.Replace([]string{"old"}, []ToolRegistration{
		{Tool: Tool{Name: "bad", Schema: jsonx.RawMessage(`{`)}, Executor: exec},
	})
	if !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("Replace invalid schema error = %v", err)
	}
	err = registry.Replace([]string{"old"}, []ToolRegistration{
		{Tool: Tool{Name: "dup"}, Executor: exec},
		{Tool: Tool{Name: "dup"}, Executor: exec},
	})
	if !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("Replace duplicate error = %v", err)
	}
	if !registry.Has("old") || len(registry.List()) != 2 {
		t.Fatalf("invalid Replace changed registry: %+v", registry.List())
	}

	// 成功替换：旧条目移除、新增权限与 schema 复制、移除+同名重注册允许。
	err = registry.Replace([]string{"old", "keep"}, []ToolRegistration{
		{Tool: Tool{Name: "keep", Permission: "ai.tool.keep.v2", Schema: jsonx.RawMessage(`{"type":"object"}`)}, Executor: exec},
		{Tool: Tool{Name: "new", Permission: "ai.tool.new"}, Executor: exec},
	})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if registry.Has("old") || !registry.Has("keep") || !registry.Has("new") {
		t.Fatalf("registry after Replace = %+v", registry.List())
	}
	var keep Tool
	for _, tool := range registry.List() {
		if tool.Name == "keep" {
			keep = tool
		}
	}
	if keep.Name == "" || keep.Permission != "ai.tool.keep.v2" || string(keep.Schema) != `{"type":"object"}` {
		t.Fatalf("replaced keep = %+v", keep)
	}
	out, err := registry.Execute(context.Background(), "new", nil, AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "ok" {
		t.Fatalf("Execute new = (%q, %v)", out, err)
	}
}
