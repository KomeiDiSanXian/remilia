package ai

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/interactions"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func aiToolTestPluginFactory(name string, setup func(*plugin.Context) (any, error)) plugin.Factory {
	return func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2",
				Name:       name,
				Version:    "1.0.0",
				Scope:      plugin.ScopeAccount,
				Source:     plugin.SourceNative,
				Isolation:  plugin.IsolationInProc,
			},
			Setup: setup,
		}
	}
}

type aiToolHostOptions struct {
	extras              []plugin.Factory
	configs             map[string]map[string]any
	services            map[string]any
	toolCatalogs        []*coreai.ToolHub
	store               state.Store
	now                 func() time.Time
	withoutInteractions bool
	prepareEngine       func(*engine.Engine)
}

func startAIToolHost(t *testing.T, aiCfg map[string]any, opts aiToolHostOptions) (*engine.Engine, *plugin.Host, *captureEmitter, *Plugin) {
	t.Helper()
	store := opts.store
	if store == nil {
		store = state.NewMemory()
	}
	reg := plugin.NewRegistry()
	factories := []plugin.Factory{permission.New, messagelog.New}
	if !opts.withoutInteractions {
		factories = append(factories, interactions.New)
	}
	factories = append(factories, New)
	factories = append(factories, opts.extras...)
	for _, factory := range factories {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	eng := engine.New()
	if opts.prepareEngine != nil {
		opts.prepareEngine(eng)
	}
	em := &captureEmitter{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	configs := map[string]map[string]any{
		"ai":         aiCfg,
		"messagelog": {"dir": t.TempDir()},
		"permission": {"admins": []any{"admin"}},
	}
	maps.Copy(configs, opts.configs)
	hostCfg := plugin.HostConfig{
		Scope:          plugin.ScopeAccount,
		Account:        &account,
		Registry:       reg,
		Engine:         eng,
		State:          store,
		Emitter:        em,
		Logger:         slog.New(slog.DiscardHandler),
		Config:         configs,
		Services:       opts.services,
		AIToolCatalogs: opts.toolCatalogs,
	}
	if opts.now != nil {
		hostCfg.Primitives = clock.Source{Clock: clock.Func(opts.now)}
	}
	h, err := plugin.NewHost(hostCfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	instance, ok := h.Get("ai")
	if !ok {
		t.Fatal("ai plugin instance missing")
	}
	p, ok := instance.(*Plugin)
	if !ok {
		t.Fatalf("ai instance = %T", instance)
	}
	return eng, h, em, p
}

func aiInteractionEvent(id, chat, user, token string) event.Event {
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         id,
		DedupKey:   "d/" + id,
		NativeID:   "n/" + id,
		Tenant:     "t",
		Platform:   "p",
		Account:    "a",
		Kind:       event.KindInteraction,
		OccurredAt: time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC),
		ReceivedAt: time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC),
		Chat:       event.Chat{ID: chat, IsGroup: true},
		Sender:     event.User{ID: user},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: token}},
	}
}

func lastAIProviderTools(req coreai.Request) []string {
	out := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		out = append(out, tool.Name)
	}
	return out
}

func TestAIPluginToolRegistrationListEchoInvocationAndRemoval(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var argsMu sync.Mutex
	var lastArgs string
	factory := aiToolTestPluginFactory("weatherp", func(pctx *plugin.Context) (any, error) {
		if pctx.AITools == nil {
			return nil, fmt.Errorf("AITools registrar missing")
		}
		tool := coreai.Tool{
			Name:        "lookup",
			Description: "查询天气",
			Schema:      jsonx.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
			Permission:  "ai.tool.weatherp.lookup",
		}
		if err := pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(_ context.Context, raw jsonx.RawMessage) (string, error) {
			calls.Add(1)
			argsMu.Lock()
			lastArgs = string(raw)
			argsMu.Unlock()
			return "found:" + string(raw), nil
		})); err != nil {
			return nil, err
		}
		return "weatherp", nil
	})
	eng, h, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{extras: []plugin.Factory{factory}})
	exposed := coreai.PluginToolName("weatherp", "lookup")
	if !h.AITools().Has(exposed) {
		t.Fatalf("hub missing exposed tool: %+v", h.AITools().List())
	}

	processEvent(t, eng, em, aiEvent("list-tools", "g", "admin", "/ai tools"))
	reply := em.text()
	if !strings.Contains(reply, exposed) || !strings.Contains(reply, "ai.tool.weatherp.lookup") || !strings.Contains(reply, "查询天气") {
		t.Fatalf("/ai tools reply = %q", reply)
	}
	if !strings.Contains(reply, kbSearchToolName) || !strings.Contains(reply, "ai.tool.kb.search") {
		t.Fatalf("/ai tools lost kb_search compatibility: %q", reply)
	}

	// record audits
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}

	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.weatherp.lookup")
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	em.reset()
	processEvent(t, eng, em, aiEvent("call-tool", "g", "u", `/ai [[tool:plugin_weatherp_lookup {\"q\":\"paris\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	argsMu.Lock()
	gotArgs := lastArgs
	argsMu.Unlock()
	if gotArgs != `{"q":"paris"}` {
		t.Fatalf("handler args = %q", gotArgs)
	}
	if !strings.Contains(em.text(), "found:") {
		t.Fatalf("tool reply = %q", em.text())
	}
	req, _ := rec.last()
	if tools := lastAIProviderTools(req); !containsString(tools, exposed) || !containsString(tools, kbSearchToolName) {
		t.Fatalf("provider tools = %v", tools)
	} else if !containsString(tools, exposed) {
		t.Fatalf("provider missing plugin tool: %v", tools)
	} else if len(tools) != 2 {
		t.Fatalf("provider tools = %v, want plugin tool + kb_search", tools)
	}
	auditsNow := takeAudits()
	if len(auditsNow) != 1 || auditsNow[0].Action != "ai.tool" || auditsNow[0].Content != exposed || auditsNow[0].Meta["status"] != "ok" {
		t.Fatalf("tool audits = %+v", auditsNow)
	}
	if len(auditsNow[0].Meta) != 2 {
		t.Fatalf("audit meta shape = %+v, want tool/status only", auditsNow[0].Meta)
	}
	if strings.Contains(fmt.Sprint(auditsNow[0]), "paris") {
		t.Fatalf("audit leaked tool arguments: %+v", auditsNow[0])
	}

	// 无工具权限：拒绝、不执行 handler、审计 denied，模型收到安全提示。
	grantPermission(t, eng, em, "u2", permissionUse)
	em.reset()
	processEvent(t, eng, em, aiEvent("call-denied", "g", "u2", `/ai [[tool:plugin_weatherp_lookup {\"q\":\"secret-arg-435\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("denied tool executed handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("denied reply = %q", em.text())
	}
	deniedAudits := takeAudits()
	if len(deniedAudits) != 1 || deniedAudits[0].Meta["status"] != "denied" {
		t.Fatalf("denied audits = %+v", deniedAudits)
	}
	if strings.Contains(fmt.Sprint(deniedAudits[0]), "secret-arg-435") {
		t.Fatalf("denied audit leaked secret args: %+v", deniedAudits[0])
	}

	// 停用提供插件后工具移除；调用返回清晰 model-safe 错误且不执行旧 handler。
	if err := h.DisablePlugin(ctx, "weatherp"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if h.AITools().Has(exposed) {
		t.Fatalf("tool survived provider disable: %+v", h.AITools().List())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("call-removed", "g", "u", `/ai [[tool:plugin_weatherp_lookup {\"q\":\"gone\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("removed tool ran handler: %d", calls.Load())
	}
	if !strings.Contains(em.text(), "工具不存在或已移除") {
		t.Fatalf("removed tool reply = %q", em.text())
	}
	removedAudits := takeAudits()
	if len(removedAudits) != 1 || removedAudits[0].Meta["status"] != "error" {
		t.Fatalf("removed audits = %+v", removedAudits)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("list-after-disable", "g", "admin", "/ai tools"))
	if strings.Contains(em.text(), exposed) {
		t.Fatalf("/ai tools still shows removed tool: %q", em.text())
	}
	if err := h.EnablePlugin(ctx, "weatherp"); err != nil {
		t.Fatalf("EnablePlugin: %v", err)
	}
	if !h.AITools().Has(exposed) {
		t.Fatalf("tool missing after re-enable: %+v", h.AITools().List())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("call-reenabled", "g", "u", `/ai [[tool:plugin_weatherp_lookup {\"q\":\"back\"}]]`))
	if calls.Load() != 2 || !strings.Contains(em.text(), "found:") {
		t.Fatalf("after re-enable calls=%d reply=%q", calls.Load(), em.text())
	}
}

func containsString(list []string, target string) bool {
	return slices.Contains(list, target)
}

func TestAIPluginToolErrorArgumentsRedactedInAuditAndReply(t *testing.T) {
	const secret = "sk-AUDIT-435-SENTINEL"
	var calls atomic.Int32
	factory := aiToolTestPluginFactory("redactp", func(pctx *plugin.Context) (any, error) {
		tool := coreai.Tool{
			Name:       "fail",
			Permission: "ai.tool.redactp.fail",
			Schema:     jsonx.RawMessage(`{"type":"object","properties":{"token":{"type":"string"}}}`),
		}
		return "redactp", pctx.AITools.Register(tool, coreai.ToolExecutorFunc(func(_ context.Context, raw jsonx.RawMessage) (string, error) {
			calls.Add(1)
			return "", fmt.Errorf("handler rejected arguments %s", string(raw))
		}))
	})
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"api_key":         secret,
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{extras: []plugin.Factory{factory}})
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) { audits = append(audits, rec) }
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.redactp.fail")
	em.reset()
	processEvent(t, eng, em, aiEvent("fail-secret", "g", "u", `/ai [[tool:plugin_redactp_fail {\"token\":\"`+secret+`\"}]]`))
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	if strings.Contains(em.text(), secret) || !strings.Contains(em.text(), "[REDACTED]") {
		t.Fatalf("reply leaked secret or missing redaction: %q", em.text())
	}
	if len(audits) != 1 || audits[0].Action != "ai.tool" || audits[0].Meta["status"] != "error" {
		t.Fatalf("audits = %+v", audits)
	}
	if len(audits[0].Meta) != 3 {
		t.Fatalf("audit meta keys = %+v, want tool/status/error only", audits[0].Meta)
	}
	errText, _ := audits[0].Meta["error"].(string)
	if errText == "" || strings.Contains(errText, secret) || !strings.Contains(errText, "[REDACTED]") {
		t.Fatalf("audit error not redacted: %q", errText)
	}
	if strings.Contains(fmt.Sprint(audits[0]), secret) {
		t.Fatalf("audit record leaked secret: %+v", audits[0])
	}
}

func TestAIPluginToolsAllowedPermissionsOverrideAndKBCompatibility(t *testing.T) {
	var hiddenCalls atomic.Int32
	factory := aiToolTestPluginFactory("demop", func(pctx *plugin.Context) (any, error) {
		for _, logical := range []string{"lookup", "hidden"} {
			tool := coreai.Tool{Name: logical, Permission: "ai.tool.demop." + logical}
			exec := coreai.ToolExecutorFunc(func(ctx context.Context, raw jsonx.RawMessage) (string, error) {
				if logical == "hidden" {
					hiddenCalls.Add(1)
				}
				return logical + ":" + string(raw), nil
			})
			if err := pctx.AITools.Register(tool, exec); err != nil {
				return nil, err
			}
		}
		return "demop", nil
	})
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"tools": map[string]any{
			"allowed": []any{kbSearchToolName, "plugin_demop_lookup"},
			"permissions": map[string]any{
				"plugin_demop_lookup": "ai.tool.override.lookup",
			},
		},
	}, aiToolHostOptions{extras: []plugin.Factory{factory}})
	if !p.toolAllowedName("plugin_demop_lookup") || p.toolAllowedName("plugin_demop_hidden") {
		t.Fatalf("tools.allowed filtering mismatch")
	}
	processEvent(t, eng, em, aiEvent("tools", "g", "admin", "/ai tools"))
	reply := em.text()
	if !strings.Contains(reply, "plugin_demop_lookup") || !strings.Contains(reply, "ai.tool.override.lookup") {
		t.Fatalf("/ai tools override missing: %q", reply)
	}
	if strings.Contains(reply, "plugin_demop_hidden") {
		t.Fatalf("/ai tools exposed disallowed tool: %q", reply)
	}
	if !strings.Contains(reply, kbSearchToolName) || !strings.Contains(reply, kbSearchPermission) {
		t.Fatalf("kb_search permission default changed: %q", reply)
	}

	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.override.lookup")
	em.reset()
	processEvent(t, eng, em, aiEvent("call-override", "g", "u", `/ai [[tool:plugin_demop_lookup {\"x\":1}]]`))
	if !strings.Contains(em.text(), "lookup:") {
		t.Fatalf("override permission call reply = %q", em.text())
	}
	// 旧默认权限未被覆盖后的权限串接受。
	grantPermission(t, eng, em, "u3", permissionUse)
	grantPermission(t, eng, em, "u3", "ai.tool.demop.lookup")
	em.reset()
	processEvent(t, eng, em, aiEvent("call-old-perm", "g", "u3", `/ai [[tool:plugin_demop_lookup {\"x\":1}]]`))
	if strings.Contains(em.text(), "lookup:") {
		t.Fatalf("old permission unexpectedly accepted after override: %q", em.text())
	}
	// 被 tools.allowed 排除的工具不可调用且 handler 不执行。
	grantPermission(t, eng, em, "u4", permissionUse)
	grantPermission(t, eng, em, "u4", "ai.tool.demop.hidden")
	em.reset()
	processEvent(t, eng, em, aiEvent("call-hidden", "g", "u4", `/ai [[tool:plugin_demop_hidden {}]]`))
	if hiddenCalls.Load() != 0 || !strings.Contains(em.text(), "工具不存在或已移除") {
		t.Fatalf("disallowed tool calls=%d reply=%q", hiddenCalls.Load(), em.text())
	}
}

func TestAICommandToolOptInSchemaInvocationAndPermissionMatrix(t *testing.T) {
	ctx := context.Background()
	var (
		weatherCalls atomic.Int32
		secretCalls  atomic.Int32
		adminCalls   atomic.Int32
		captureMu    sync.Mutex
		lastCity     string
		lastDays     int64
		lastUnit     string
		lastVerbose  string
		lastNote     string
	)
	factory := aiToolTestPluginFactory("cmdpack", func(pctx *plugin.Context) (any, error) {
		minDays, maxDays := float64(1), float64(7)
		weather := command.Definition{
			Name:        "weather",
			Usage:       "/weather <city> [days] [unit] [--verbose] [--note=]",
			Summary:     "天气命令",
			Permissions: []string{"command:weather"},
			Arguments: []command.Argument{
				{Name: "city", Type: command.ArgText, Required: true, Usage: "城市"},
				{Name: "days", Type: command.ArgInt, Default: "3", Min: &minDays, Max: &maxDays},
				{Name: "unit", Type: command.ArgText, Default: "c", Choices: []string{"c", "f"}},
			},
			Flags: []command.Argument{
				{Name: "verbose", Type: command.ArgBool, Default: "false"},
				{Name: "note", Type: command.ArgText, Pattern: `^[a-z]*$`},
			},
			Tool: &command.ToolSpec{
				Name:        "cmd_weather",
				Description: "查询天气命令",
				Permission:  "ai.tool.cmd.weather",
			},
		}
		weatherHandler := func(c *engine.Context) error {
			weatherCalls.Add(1)
			def, ok := c.Definition()
			if !ok {
				return fmt.Errorf("definition missing")
			}
			inv, ok := c.Invocation()
			if !ok {
				return fmt.Errorf("invocation missing")
			}
			bound, err := def.Bind(inv)
			if err != nil {
				return err
			}
			if _, err := def.BindFlags(inv); err != nil {
				return err
			}
			city, _ := bound.String("city")
			days, _ := bound.Int("days")
			unit, _ := bound.String("unit")
			verbose, _ := c.Flag("verbose")
			note, _ := c.Flag("note")
			captureMu.Lock()
			lastCity, lastDays, lastUnit, lastVerbose, lastNote = city, days, unit, verbose, note
			captureMu.Unlock()
			return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("weather|city=%s|days=%d|unit=%s|verbose=%s|note=%s", city, days, unit, verbose, note)})
		}
		secret := command.Definition{Name: "secret", Summary: "未 opt-in 管理命令", Permissions: []string{"admin"}}
		secretHandler := func(c *engine.Context) error {
			secretCalls.Add(1)
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "secret-run"})
		}
		adminDef := command.Definition{
			Name:        "adminop",
			Summary:     "管理操作",
			Permissions: []string{"admin"},
			Tool: &command.ToolSpec{
				Name:        "cmd_adminop",
				Description: "需要 admin 的管理工具",
				Permission:  "ai.tool.cmd.adminop",
			},
		}
		adminHandler := func(c *engine.Context) error {
			adminCalls.Add(1)
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "admin-ok"})
		}
		for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
			pctx.Engine.OnDefinition(kind, weather).ID("cmdpack/weather/" + string(kind)).Handle(weatherHandler)
			pctx.Engine.OnDefinition(kind, secret).ID("cmdpack/secret/" + string(kind)).Handle(secretHandler)
			pctx.Engine.OnDefinition(kind, adminDef).ID("cmdpack/admin/" + string(kind)).Handle(adminHandler)
		}
		return "cmdpack", nil
	})
	eng, h, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, aiToolHostOptions{extras: []plugin.Factory{factory}})

	processEvent(t, eng, em, aiEvent("tools", "g", "admin", "/ai tools"))
	reply := em.text()
	if !strings.Contains(reply, "cmd_weather") || !strings.Contains(reply, "ai.tool.cmd.weather") || !strings.Contains(reply, "查询天气命令") {
		t.Fatalf("/ai tools missing opt-in command tool: %q", reply)
	}
	if !strings.Contains(reply, "cmd_adminop") {
		t.Fatalf("/ai tools missing admin opt-in tool: %q", reply)
	}
	if strings.Contains(reply, "cmd_secret") || strings.Contains(reply, "/secret") {
		t.Fatalf("/ai tools exposed non-opt-in command: %q", reply)
	}
	// 命令自身未 opt-in 时引擎命令目录也没有对应工具。
	for _, info := range eng.CommandTools(event.KindGroupMessage) {
		if info.Definition.Name == "secret" {
			t.Fatalf("non-opt-in command exposed as tool: %+v", info)
		}
	}

	// 检查 provider 请求中的 schema（类型/choices/defaults/flags）与权限。
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.cmd.weather")
	grantPermission(t, eng, em, "u", "command:weather")
	em.reset()
	processEvent(t, eng, em, aiEvent("weather-call", "g", "u", `/ai [[tool:cmd_weather {\"city\":\"Paris\",\"days\":5,\"verbose\":true}]]`))
	if weatherCalls.Load() != 1 {
		t.Fatalf("weather handler calls = %d, want 1", weatherCalls.Load())
	}
	captureMu.Lock()
	got := [5]any{lastCity, lastDays, lastUnit, lastVerbose, lastNote}
	captureMu.Unlock()
	if got != [5]any{"Paris", int64(5), "c", "true", ""} {
		t.Fatalf("handler bound values = %+v", got)
	}
	if !strings.Contains(em.text(), "weather|city=Paris|days=5|unit=c|verbose=true") {
		t.Fatalf("command tool reply = %q", em.text())
	}
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider not called")
	}
	var weatherSpec *coreai.Tool
	for i := range req.Tools {
		if req.Tools[i].Name == "cmd_weather" {
			weatherSpec = &req.Tools[i]
		}
	}
	if weatherSpec == nil || weatherSpec.Permission != "ai.tool.cmd.weather" {
		t.Fatalf("weather tool spec = %+v, all=%v", weatherSpec, req.Tools)
	}
	for _, want := range []string{`"city"`, `"days"`, `"unit"`, `"verbose"`, `"note"`, `"required":["city"]`, `"default":3`, `"enum":["c","f"]`, `"additionalProperties":false`} {
		if !strings.Contains(string(weatherSpec.Schema), want) {
			t.Fatalf("weather schema missing %s: %s", want, weatherSpec.Schema)
		}
	}

	// 未知参数/提权尝试在 handler 前拒绝，审计不包含秘密参数值。
	const secretArg = "TOPSECRET-ARG-435"
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(rec plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, rec)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("weather-bad-arg", "g", "u", `/ai [[tool:cmd_weather {\"city\":\"Paris\",\"admin\":true,\"token\":\"`+secretArg+`\"}]]`))
	if weatherCalls.Load() != 1 {
		t.Fatalf("invalid args executed handler: %d", weatherCalls.Load())
	}
	if strings.Contains(em.text(), secretArg) || strings.Contains(em.text(), "403") {
		t.Fatalf("invalid args reply leaked secret arg: %q", em.text())
	}
	badAudits := takeAudits()
	if len(badAudits) != 1 || badAudits[0].Meta["status"] != "error" || badAudits[0].Meta["error"] != "invalid tool arguments" {
		t.Fatalf("invalid args audit = %+v", badAudits)
	}
	if strings.Contains(fmt.Sprint(badAudits[0]), secretArg) {
		t.Fatalf("invalid args audit leaked secret arg: %+v", badAudits[0])
	}

	// 仅有工具权限没有命令权限：提权失败且 handler 不执行。
	grantPermission(t, eng, em, "u2", permissionUse)
	grantPermission(t, eng, em, "u2", "ai.tool.cmd.adminop")
	em.reset()
	processEvent(t, eng, em, aiEvent("admin-escalate", "g", "u2", `/ai [[tool:cmd_adminop {}]]`))
	if adminCalls.Load() != 0 {
		t.Fatalf("non-admin executed admin command via tool: %d", adminCalls.Load())
	}
	if !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("escalation reply = %q", em.text())
	}
	escAudits := takeAudits()
	if len(escAudits) != 1 || escAudits[0].Meta["status"] != "denied" {
		t.Fatalf("escalation audit = %+v", escAudits)
	}

	// 有命令 admin 权限但缺少工具权限：同样拒绝。
	grantPermission(t, eng, em, "u3", permissionUse)
	grantPermission(t, eng, em, "u3", "admin")
	em.reset()
	processEvent(t, eng, em, aiEvent("admin-no-tool-perm", "g", "u3", `/ai [[tool:cmd_adminop {}]]`))
	if adminCalls.Load() != 0 || !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("missing tool perm calls=%d reply=%q", adminCalls.Load(), em.text())
	}
	missingToolAudits := takeAudits()
	if len(missingToolAudits) != 1 || missingToolAudits[0].Meta["status"] != "denied" {
		t.Fatalf("missing tool perm audit = %+v", missingToolAudits)
	}

	// 同时具备 admin 与工具权限：执行成功。
	grantPermission(t, eng, em, "admin", permissionUse)
	grantPermission(t, eng, em, "admin", "ai.tool.cmd.adminop")
	em.reset()
	processEvent(t, eng, em, aiEvent("admin-allowed", "g", "admin", `/ai [[tool:cmd_adminop {}]]`))
	if adminCalls.Load() != 1 || !strings.Contains(em.text(), "admin-ok") {
		t.Fatalf("admin allowed calls=%d reply=%q", adminCalls.Load(), em.text())
	}
	if okAudits := takeAudits(); len(okAudits) != 1 || okAudits[0].Meta["status"] != "ok" {
		t.Fatalf("admin allowed audit = %+v", okAudits)
	}

	// 运行期撤销命令权限后立即拒绝（每次执行前检查命令权限）。
	em.reset()
	processEvent(t, eng, em, aiEvent("revoke-command", "g", "admin", "/perm revoke u command:weather"))
	em.reset()
	processEvent(t, eng, em, aiEvent("weather-revoked", "g", "u", `/ai [[tool:cmd_weather {\"city\":\"Rome\"}]]`))
	if weatherCalls.Load() != 1 || !strings.Contains(em.text(), "拒绝") {
		t.Fatalf("revoked command perm calls=%d reply=%q", weatherCalls.Load(), em.text())
	}
	_ = takeAudits()

	// 停用命令插件后命令工具消失且调用安全失败，重新启用后恢复。
	if err := h.DisablePlugin(ctx, "cmdpack"); err != nil {
		t.Fatalf("DisablePlugin cmdpack: %v", err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("tools-disabled", "g", "admin", "/ai tools"))
	if strings.Contains(em.text(), "cmd_weather") || strings.Contains(em.text(), "cmd_adminop") {
		t.Fatalf("/ai tools still shows disabled command tools: %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("weather-after-disable", "g", "u", `/ai [[tool:cmd_weather {\"city\":\"Rome\"}]]`))
	if weatherCalls.Load() != 1 || !strings.Contains(em.text(), "工具不存在或已移除") {
		t.Fatalf("disabled command tool calls=%d reply=%q", weatherCalls.Load(), em.text())
	}
	_ = takeAudits()
	if err := h.EnablePlugin(ctx, "cmdpack"); err != nil {
		t.Fatalf("EnablePlugin cmdpack: %v", err)
	}
	grantPermission(t, eng, em, "u", "command:weather") // permission plugin reload? no; command plugin enable; permission still revoked; re-grant
	em.reset()
	processEvent(t, eng, em, aiEvent("weather-reenabled", "g", "u", `/ai [[tool:cmd_weather {\"city\":\"Rome\"}]]`))
	if weatherCalls.Load() != 2 || !strings.Contains(em.text(), "weather|city=Rome|days=3|unit=c|verbose=false") {
		t.Fatalf("reenabled command tool calls=%d reply=%q", weatherCalls.Load(), em.text())
	}
	if secretCalls.Load() != 0 {
		t.Fatalf("non-opt-in secret command executed: %d", secretCalls.Load())
	}
}

func TestAIPluginToolTimeoutPanicConcurrencyAndUnload(t *testing.T) {
	// #729：工具超时、并发槽位与解除加载的同步屏障在 synctest 气泡内确定性验证。
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		var panicCalls atomic.Int32
		holdStarted := make(chan chan struct{}, 8)
		releaseProgress := make(chan struct{}, 8)
		var active, maxActive atomic.Int32
		factory := aiToolTestPluginFactory("limitp", func(pctx *plugin.Context) (any, error) {
			tools := []struct {
				tool coreai.Tool
				exec coreai.ToolExecutor
			}{
				{coreai.Tool{Name: "ok", Permission: "ai.tool.limitp.ok"}, coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
					calls.Add(1)
					return "ok-result", nil
				})},
				{coreai.Tool{Name: "boom", Permission: "ai.tool.limitp.boom"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
					panicCalls.Add(1)
					panic("plugin-boom-435")
				})},
				{coreai.Tool{Name: "slow", Permission: "ai.tool.limitp.slow"}, coreai.ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
					calls.Add(1)
					<-ctx.Done()
					return "", ctx.Err()
				})},
				{coreai.Tool{Name: "hold", Permission: "ai.tool.limitp.hold"}, coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
					now := active.Add(1)
					for {
						prev := maxActive.Load()
						if now <= prev || maxActive.CompareAndSwap(prev, now) {
							break
						}
					}
					rel := make(chan struct{})
					holdStarted <- rel
					<-rel
					active.Add(-1)
					return "held-done", nil
				})},
			}
			for _, item := range tools {
				if err := pctx.AITools.Register(item.tool, item.exec); err != nil {
					return nil, err
				}
			}
			return "limitp", nil
		})
		eng, h, em, p := startAIToolHost(t, map[string]any{
			"provider":        "echo",
			"stream":          false,
			"max_tool_rounds": 2,
			"tools":           map[string]any{"max_concurrency": 2},
		}, aiToolHostOptions{extras: []plugin.Factory{factory}})
		grantPermission(t, eng, em, "u", permissionUse)
		for _, name := range []string{"ok", "boom", "slow", "hold"} {
			grantPermission(t, eng, em, "u", "ai.tool.limitp."+name)
		}

		// 超时：注入立即到期的 timeout context（不依赖真实睡眠），映射为安全超时消息与审计。
		p.toolTimeoutCtx = func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithDeadline(parent, time.Unix(0, 0))
			return ctx, cancel
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("timeout", "g", "u", `/ai [[tool:plugin_limitp_slow {}]]`))
		if calls.Load() != 0 {
			t.Fatalf("timed out tool ran handler: %d", calls.Load())
		}
		if !strings.Contains(em.text(), "工具执行超时") {
			t.Fatalf("timeout reply = %q", em.text())
		}
		p.toolTimeoutCtx = nil

		// panic 恢复：不崩溃引擎，转换为工具错误并完成审计。
		var auditMu sync.Mutex
		var audits []plugin.AuditRecord
		p.audit = func(rec plugin.AuditRecord) {
			auditMu.Lock()
			audits = append(audits, rec)
			auditMu.Unlock()
		}
		takeAudits := func() []plugin.AuditRecord {
			auditMu.Lock()
			defer auditMu.Unlock()
			out := append([]plugin.AuditRecord(nil), audits...)
			audits = nil
			return out
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("panic", "g", "u", `/ai [[tool:plugin_limitp_boom {}]]`))
		if panicCalls.Load() != 1 {
			t.Fatalf("panic handler calls = %d", panicCalls.Load())
		}
		if !strings.Contains(em.text(), "工具执行失败") || !strings.Contains(em.text(), "panic") {
			t.Fatalf("panic reply = %q", em.text())
		}
		panicAudits := takeAudits()
		if len(panicAudits) != 1 || panicAudits[0].Meta["status"] != "error" || !strings.Contains(fmt.Sprint(panicAudits[0].Meta["error"]), "panic") {
			t.Fatalf("panic audits = %+v", panicAudits)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("after-panic", "g", "u", `/ai [[tool:plugin_limitp_ok {}]]`))
		if !strings.Contains(em.text(), "ok-result") {
			t.Fatalf("engine unusable after panic: %q", em.text())
		}
		_ = takeAudits()

		// 并发上限：max_concurrency=2，第三个调用等待；屏障确定性证明无超额。
		p.onToolSlotBlocked = func() { releaseProgress <- struct{}{} }
		var wg sync.WaitGroup
		results := make([]string, 3)
		processErrs := make([]error, 3)
		for i := range 3 {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				chat := fmt.Sprintf("chat-%d", i)
				local := &captureEmitter{}
				ev := aiEvent(fmt.Sprintf("hold-%d", i), chat, "u", `/ai [[tool:plugin_limitp_hold {}]]`)
				processErrs[i] = eng.Process(engine.WithEmitter(context.Background(), local), ev)
				results[i] = local.text()
			}(i)
		}
		waitStartedRel := func() chan struct{} {
			select {
			case rel := <-holdStarted:
				return rel
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for hold handler start (deadlock guard)")
				return nil
			}
		}
		firstRel := waitStartedRel()
		secondRel := waitStartedRel()
		select {
		case <-releaseProgress:
		case <-time.After(3 * time.Second):
			t.Fatal("third concurrent call did not block on tool concurrency limit")
		}
		if active.Load() != 2 || maxActive.Load() != 2 {
			t.Fatalf("active=%d maxActive=%d, want 2/2", active.Load(), maxActive.Load())
		}
		close(firstRel)
		thirdRel := waitStartedRel()
		if maxActive.Load() > 2 {
			t.Fatalf("concurrency limit exceeded: maxActive=%d", maxActive.Load())
		}
		close(secondRel)
		close(thirdRel)
		wg.Wait()
		for i := range 3 {
			if processErrs[i] != nil {
				t.Fatalf("concurrent Process %d error = %v", i, processErrs[i])
			}
			if !strings.Contains(results[i], "held-done") {
				t.Fatalf("concurrent call %d reply = %q", i, results[i])
			}
		}
		if maxActive.Load() != 2 {
			t.Fatalf("maxActive = %d, want 2", maxActive.Load())
		}
		p.onToolSlotBlocked = nil
		_ = h
	})
}

func TestAIPluginUnloadDuringCallCancelsAndReturnsSafeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finished := make(chan struct{})
		var calls atomic.Int32
		factory := aiToolTestPluginFactory("unloadp", func(pctx *plugin.Context) (any, error) {
			tool := coreai.Tool{Name: "block", Permission: "ai.tool.unloadp.block"}
			exec := coreai.ToolExecutorFunc(func(ctx context.Context, _ jsonx.RawMessage) (string, error) {
				calls.Add(1)
				close(started)
				<-ctx.Done()
				close(finished)
				return "", ctx.Err()
			})
			if err := pctx.AITools.Register(tool, exec); err != nil {
				return nil, err
			}
			return "unloadp", nil
		})
		eng, h, em, _ := startAIToolHost(t, map[string]any{
			"provider":        "echo",
			"stream":          false,
			"max_tool_rounds": 2,
		}, aiToolHostOptions{extras: []plugin.Factory{factory}})
		grantPermission(t, eng, em, "u", permissionUse)
		grantPermission(t, eng, em, "u", "ai.tool.unloadp.block")
		em.reset()
		done := make(chan struct{})
		go func() {
			defer close(done)
			err := eng.Process(engine.WithEmitter(context.Background(), em), aiEvent("unload-call", "g", "u", `/ai [[tool:plugin_unloadp_block {}]]`))
			if err != nil {
				t.Errorf("Process after unload: %v", err)
			}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("tool handler did not start")
		}
		if err := h.DisablePlugin(context.Background(), "unloadp"); err != nil {
			t.Fatalf("DisablePlugin: %v", err)
		}
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("tool handler context not canceled on plugin unload")
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("AI tool loop did not return after plugin unload (deadlock guard)")
		}
		if calls.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1", calls.Load())
		}
		reply := em.text()
		if !strings.Contains(reply, "工具不存在或已移除") && !strings.Contains(reply, "工具调用已取消") {
			t.Fatalf("reply after unload = %q", reply)
		}
	})
}
