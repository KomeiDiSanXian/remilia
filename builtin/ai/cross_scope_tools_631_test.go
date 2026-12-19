package ai

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func nodeAIToolPluginFactory(name string, calls *atomic.Int32) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       name,
				Version:    "1.0.0",
				Scope:      plugin.ScopeNode,
				Source:     plugin.SourceNative,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				tool := coreai.Tool{
					Name:        "lookup",
					Description: "node tool",
					Schema:      jsonx.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
					Permission:  "ai.tool.nodetool.lookup",
				}
				return "nodetool", pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(_ context.Context, raw jsonx.RawMessage) (string, error) {
					calls.Add(1)
					return "node-found:" + string(raw), nil
				}))
			},
		}
	}
}

// TestNodePluginAIToolReachableFromAccountAI631 回归 #631：node/cluster Host
// 通过 Context.AITools 注册的工具必须可被账号 builtin/ai 发现与执行，遵循
// 权限与审计规则；禁用/停止 node Host 后工具原子移除，且账号本地工具隔离。
func TestNodePluginAIToolReachableFromAccountAI631(t *testing.T) {
	ctx := context.Background()
	shared := coreai.NewToolHub()
	var calls atomic.Int32
	nodeReg := plugin.NewRegistry()
	if err := nodeReg.Register(nodeAIToolPluginFactory("nodetool", &calls)); err != nil {
		t.Fatalf("Register node plugin: %v", err)
	}
	nodeHost, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeNode,
		Registry: nodeReg,
		Logger:   slog.New(slog.DiscardHandler),
		AITools:  shared,
	})
	if err != nil {
		t.Fatalf("NewHost node: %v", err)
	}
	if err := nodeHost.Start(ctx); err != nil {
		t.Fatalf("Start node: %v", err)
	}
	t.Cleanup(func() { _ = nodeHost.Stop(context.Background()) })
	exposed := coreai.PluginToolName("nodetool", "lookup")
	if !shared.Has(exposed) {
		t.Fatalf("node tool not in shared hub: %+v", shared.List())
	}

	eng, accountHost, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 1,
	}, aiToolHostOptions{toolCatalogs: []*coreai.ToolHub{shared}})
	if !accountHost.AITools().Has(exposed) {
		t.Fatalf("account host hub cannot see node tool: %+v", accountHost.AITools().List())
	}
	processEvent(t, eng, em, aiEvent("list-node-tools", "g", "admin", "/ai tools"))
	if reply := em.text(); !strings.Contains(reply, exposed) || !strings.Contains(reply, "ai.tool.nodetool.lookup") {
		t.Fatalf("/ai tools missing node tool: %q", reply)
	}

	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.nodetool.lookup")
	em.reset()
	processEvent(t, eng, em, aiEvent("call-node-tool", "g", "u", `/ai [[tool:plugin_nodetool_lookup {\"q\":\"x\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("node tool handler calls = %d, want 1", calls.Load())
	}
	if !strings.Contains(em.text(), "node-found:") {
		t.Fatalf("node tool reply = %q", em.text())
	}
	auditMu.Lock()
	gotAudits := append([]plugin.AuditRecord(nil), audits...)
	audits = nil
	auditMu.Unlock()
	if len(gotAudits) == 0 || gotAudits[len(gotAudits)-1].Action != "ai.tool" {
		t.Fatalf("node tool audit missing: %+v", gotAudits)
	}

	// 未授权用户仍被拒绝。
	grantPermission(t, eng, em, "u2", permissionUse)
	em.reset()
	processEvent(t, eng, em, aiEvent("deny-node-tool", "g", "u2", `/ai [[tool:plugin_nodetool_lookup {\"q\":\"secret\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("unauthorized node tool executed: %d", calls.Load())
	}

	// 禁用 node 插件只移除其工具，重新启用恢复。
	if err := nodeHost.DisablePlugin(ctx, "nodetool"); err != nil {
		t.Fatalf("DisablePlugin node: %v", err)
	}
	if accountHost.AITools().Has(exposed) {
		t.Fatalf("disabled node tool still visible: %+v", accountHost.AITools().List())
	}
	if err := nodeHost.EnablePlugin(ctx, "nodetool"); err != nil {
		t.Fatalf("EnablePlugin node: %v", err)
	}
	if !accountHost.AITools().Has(exposed) {
		t.Fatalf("re-enabled node tool missing: %+v", accountHost.AITools().List())
	}
	if err := nodeHost.Stop(ctx); err != nil {
		t.Fatalf("Stop node: %v", err)
	}
	if accountHost.AITools().Has(exposed) {
		t.Fatalf("stopped node tool survived: %+v", accountHost.AITools().List())
	}
}
