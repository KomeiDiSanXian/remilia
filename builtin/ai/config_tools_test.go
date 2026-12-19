package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func TestLoadConfigToolExecutionAndApprovalDefaults(t *testing.T) {
	cfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.tools.timeout != 30*time.Second || cfg.tools.maxConcurrency != 4 ||
		cfg.tools.approvalTTL != 5*time.Minute || cfg.tools.approvalFallback != "deny" {
		t.Fatalf("tool defaults = %+v", cfg.tools)
	}

	full, err := loadConfig(map[string]any{
		"provider": "echo",
		"tools": map[string]any{
			"allowed":         []any{"kb_search"},
			"permissions":     map[string]any{"kb_search": "ai.tool.kb.custom"},
			"timeout":         "45s",
			"max_concurrency": 8,
			"approval": map[string]any{
				"ttl":      "2m",
				"fallback": "deny",
			},
		},
	})
	if err != nil {
		t.Fatalf("loadConfig full tools: %v", err)
	}
	if full.tools.timeout != 45*time.Second || full.tools.maxConcurrency != 8 ||
		full.tools.approvalTTL != 2*time.Minute || full.tools.approvalFallback != "deny" {
		t.Fatalf("parsed tools = %+v", full.tools)
	}
	if len(full.tools.allowed) != 1 || full.tools.allowed[0] != "kb_search" || full.tools.permissions["kb_search"] != "ai.tool.kb.custom" {
		t.Fatalf("legacy tools fields = %+v", full.tools)
	}

	// 新字段通过插件 ConfigSchema 校验，未知键仍拒绝。
	schema := New().ConfigSchema
	validated, err := plugin.ValidateConfig(schema, map[string]any{
		"provider": "echo",
		"tools": map[string]any{
			"timeout":         "10s",
			"max_concurrency": 2,
			"approval":        map[string]any{"ttl": "1m", "fallback": "deny"},
		},
	})
	if err != nil {
		t.Fatalf("ValidateConfig tools: %v", err)
	}
	if _, err := loadConfig(validated); err != nil {
		t.Fatalf("loadConfig validated: %v", err)
	}
}

func TestLoadConfigToolValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want string
	}{
		{"not map", "nope", "tools must be a map"},
		{"unknown key", map[string]any{"nope": true}, "unknown key"},
		{"timeout type", map[string]any{"timeout": 5}, "timeout"},
		{"timeout zero", map[string]any{"timeout": "0s"}, "timeout"},
		{"timeout too long", map[string]any{"timeout": "6m"}, "timeout"},
		{"concurrency zero", map[string]any{"max_concurrency": 0}, "max_concurrency"},
		{"concurrency high", map[string]any{"max_concurrency": 65}, "max_concurrency"},
		{"approval type", map[string]any{"approval": "deny"}, "approval must be a map"},
		{"approval unknown", map[string]any{"approval": map[string]any{"nope": 1}}, "approval has unknown key"},
		{"approval ttl zero", map[string]any{"approval": map[string]any{"ttl": "0s"}}, "approval.ttl"},
		{"approval ttl high", map[string]any{"approval": map[string]any{"ttl": "2h"}}, "approval.ttl"},
		{"approval unsafe fallback", map[string]any{"approval": map[string]any{"fallback": "allow"}}, "fallback must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(map[string]any{"provider": "echo", "tools": tc.raw})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestAIConfigHookValidatesToolApprovalAndLimits(t *testing.T) {
	hook := New().ValidateConfig
	if hook == nil {
		t.Fatal("ValidateConfig hook missing")
	}
	if err := hook(map[string]any{
		"provider": "echo",
		"tools": map[string]any{
			"timeout":         "5s",
			"max_concurrency": 2,
			"approval":        map[string]any{"ttl": "30s", "fallback": "deny"},
		},
	}); err != nil {
		t.Fatalf("hook rejected valid tools config: %v", err)
	}
	for _, bad := range []map[string]any{
		{"provider": "echo", "tools": map[string]any{"approval": map[string]any{"fallback": "allow"}}},
		{"provider": "echo", "tools": map[string]any{"max_concurrency": 0}},
		{"provider": "echo", "tools": map[string]any{"timeout": "10m"}},
	} {
		if err := hook(bad); err == nil {
			t.Fatalf("hook accepted invalid tools config: %+v", bad)
		}
	}
}

func TestAIToolMetadataFieldsSurviveValidation(t *testing.T) {
	tool, err := coreai.ValidateTool(coreai.Tool{
		Name:             "sensitive",
		Schema:           jsonx.RawMessage(`{"type":"object"}`),
		Permission:       "ai.tool.sensitive",
		RequiresApproval: true,
		Timeout:          15 * time.Second,
	}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "", nil }))
	if err != nil {
		t.Fatalf("ValidateTool: %v", err)
	}
	if !tool.RequiresApproval || tool.Timeout != 15*time.Second {
		t.Fatalf("tool metadata = %+v", tool)
	}
	if _, err := coreai.ValidateTool(coreai.Tool{Name: "neg", Timeout: -time.Second},
		coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) { return "", nil })); !errors.Is(err, coreai.ErrInvalidTool) {
		t.Fatalf("negative timeout error = %v", err)
	}
}
