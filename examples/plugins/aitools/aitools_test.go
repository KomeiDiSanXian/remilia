package aitools_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/examples/plugins/aitools"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Authorize(context.Context, event.Event, ...string) bool { return true }

type captureEmitter struct {
	mu      sync.Mutex
	effects []effect.Effect
}

func (e *captureEmitter) Emit(_ context.Context, eff effect.Effect) error {
	e.mu.Lock()
	e.effects = append(e.effects, eff)
	e.mu.Unlock()
	return nil
}

func (e *captureEmitter) text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	for _, eff := range e.effects {
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
	}
	return b.String()
}

func TestExamplePluginToolAndOptInCommand(t *testing.T) {
	ctx := context.Background()
	reg := plugin.NewRegistry()
	if err := reg.Register(aitools.New); err != nil {
		t.Fatalf("Register: %v", err)
	}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	eng := engine.New()
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: reg,
		Engine:   eng,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	// 1) 插件 AI 工具：命名空间化暴露、权限前置、可执行并返回结果。
	exposed := coreai.PluginToolName("aitools", "lookup")
	if !h.AITools().Has(exposed) {
		t.Fatalf("example plugin tool missing: %+v", h.AITools().List())
	}
	if _, err := h.AITools().ExecuteResult(ctx, exposed, jsonx.RawMessage(`{"query":"remilia"}`),
		coreai.AuthorizerFunc(func(context.Context, string) bool { return false })); err == nil {
		t.Fatal("example plugin tool ran without permission")
	}
	out, err := h.AITools().ExecuteResult(ctx, exposed, jsonx.RawMessage(`{"query":"remilia","limit":2}`),
		coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || !strings.Contains(out.Content, "1:remilia, 2:remilia") {
		t.Fatalf("example plugin tool = (%+v, %v)", out, err)
	}

	// 2) 命令工具：只有显式 opt-in 的 /example 出现在目录中，schema 映射参数/默认/flags。
	infos := eng.CommandTools(event.KindGroupMessage)
	if len(infos) != 1 || infos[0].Name != "cmd_example" {
		t.Fatalf("command tools = %+v", infos)
	}
	info := infos[0]
	schema, err := info.Definition.ToolSchema()
	if err != nil {
		t.Fatalf("ToolSchema: %v", err)
	}
	for _, want := range []string{`"topic"`, `"count"`, `"mode"`, `"verbose"`, `"required":["topic"]`, `"enum":["brief","full"]`} {
		if !strings.Contains(string(schema), want) {
			t.Fatalf("schema missing %s: %s", want, schema)
		}
	}
	inv, err := info.Definition.BuildToolInvocation(jsonx.RawMessage(`{"topic":"go","count":2,"mode":"full","verbose":true}`))
	if err != nil {
		t.Fatalf("BuildToolInvocation: %v", err)
	}
	eng.SetAuthorizer(allowAllAuthorizer{})
	em := &captureEmitter{}
	ev := event.Event{
		Schema: event.SchemaVersion, ID: "ev1", DedupKey: "d1",
		Tenant: "t", Platform: "p", Account: "a", Kind: event.KindGroupMessage,
		Chat: event.Chat{ID: "g"}, Sender: event.User{ID: "u"},
	}
	if err := eng.InvokeCommandTool(ctx, event.KindGroupMessage, ev, "cmd_example", inv, em); err != nil {
		t.Fatalf("InvokeCommandTool: %v", err)
	}
	if got := em.text(); got != "example: topic=go count=2 mode=full verbose=true" {
		t.Fatalf("command tool output = %q", got)
	}

	// 未 opt-in 命令不会出现，也不能作为工具调用。
	if _, ok := eng.CommandTool(event.KindGroupMessage, "example_internal"); ok {
		t.Fatal("non-opt-in command exposed")
	}
	if _, err := info.Definition.BuildToolInvocation(jsonx.RawMessage(`{"topic":"go","unknown":1}`)); err == nil {
		t.Fatal("unknown tool argument accepted")
	}
}
