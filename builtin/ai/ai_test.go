package ai

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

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

func (e *captureEmitter) snapshot() []effect.Effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]effect.Effect(nil), e.effects...)
}

func (e *captureEmitter) reset() {
	e.mu.Lock()
	e.effects = nil
	e.mu.Unlock()
}

func (e *captureEmitter) text() string {
	var b strings.Builder
	for _, eff := range e.snapshot() {
		if eff.Message.Markdown != "" {
			b.WriteString(eff.Message.Markdown)
			b.WriteByte('\n')
		}
		for _, seg := range eff.Message.Segments {
			if seg.Type == event.SegmentText && seg.Text != "" {
				b.WriteString(seg.Text)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

type fakePlatform struct {
	stream bool
}

func (p fakePlatform) Capabilities() transport.Capabilities {
	return transport.Capabilities{Stream: p.stream}
}

func startAIHost(t *testing.T, aiCfg map[string]any, services map[string]any) (*engine.Engine, *plugin.Host, *captureEmitter, *Plugin) {
	t.Helper()
	registry := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{permission.New, messagelog.New, New} {
		if err := registry.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	eng := engine.New()
	em := &captureEmitter{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	allServices := map[string]any{}
	maps.Copy(allServices, services)
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Engine:   eng,
		State:    state.NewMemory(),
		Emitter:  em,
		Config: map[string]map[string]any{
			"ai":         aiCfg,
			"messagelog": {"dir": t.TempDir()},
			"permission": {"admins": []any{"admin"}},
		},
		Services: allServices,
	})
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

func aiEvent(id, chat, user, text string) event.Event {
	return event.Event{
		ID:       id,
		DedupKey: "d/" + id,
		Kind:     event.KindGroupMessage,
		Seq:      1,
		Tenant:   "t",
		Platform: "p",
		Account:  "a",
		Chat:     event.Chat{ID: chat, IsGroup: true},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func processEvent(t *testing.T, eng *engine.Engine, em *captureEmitter, ev event.Event) {
	t.Helper()
	if err := eng.Process(engine.WithEmitter(context.Background(), em), ev); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

func grantPermission(t *testing.T, eng *engine.Engine, em *captureEmitter, user, permission string) {
	t.Helper()
	em.reset()
	processEvent(t, eng, em, aiEvent("grant-"+user+"-"+permission, "g", "admin", "/perm grant "+user+" "+permission))
	if !strings.Contains(em.text(), "已授予") {
		t.Fatalf("grant reply = %q", em.text())
	}
	em.reset()
}

type recordingProvider struct {
	mu       sync.Mutex
	inner    coreai.Provider
	requests []coreai.Request
}

func (p *recordingProvider) Chat(ctx context.Context, req coreai.Request) (coreai.Response, error) {
	p.record(req)
	return p.inner.Chat(ctx, req)
}

func (p *recordingProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	p.record(req)
	return p.inner.Stream(ctx, req, fn)
}

func (p *recordingProvider) record(req coreai.Request) {
	req.Messages = append([]coreai.Message(nil), req.Messages...)
	req.Tools = append([]coreai.Tool(nil), req.Tools...)
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
}

func (p *recordingProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *recordingProvider) last() (coreai.Request, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return coreai.Request{}, false
	}
	return p.requests[len(p.requests)-1], true
}

func TestAIEchoUsesPermissionAndHistory(t *testing.T) {
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":      "echo",
		"history_limit": 5,
		"history_chats": []any{"g"},
	}, nil)
	processEvent(t, eng, em, aiEvent("prior", "g", "u2", "earlier context"))
	grantPermission(t, eng, em, "u", permissionUse)

	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	processEvent(t, eng, em, aiEvent("ask", "g", "u", "/ai what is up"))
	reply := em.text()
	if !strings.Contains(reply, "echo: what is up") {
		t.Fatalf("reply = %q", reply)
	}
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider was not called")
	}
	var joined strings.Builder
	for _, msg := range req.Messages {
		joined.WriteString(msg.Content)
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), "earlier context") {
		t.Fatalf("history missing: %+v", req.Messages)
	}
	if strings.Count(joined.String(), "what is up") != 1 {
		t.Fatalf("current prompt duplicated: %+v", req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != kbSearchToolName {
		t.Fatalf("tools = %+v", req.Tools)
	}

	em.reset()
	before := rec.count()
	processEvent(t, eng, em, aiEvent("denied", "g", "stranger", "/ai hi"))
	if !strings.Contains(em.text(), "ai.use") {
		t.Fatalf("denied reply = %q", em.text())
	}
	if rec.count() != before {
		t.Fatal("provider was called for a user without ai.use")
	}
}

type fakeHistoryProvider struct {
	entries []messagelog.HistoryEntry
	calls   int
}

func (f *fakeHistoryProvider) RecentHistory(context.Context, string, int) ([]messagelog.HistoryEntry, error) {
	f.calls++
	return append([]messagelog.HistoryEntry(nil), f.entries...), nil
}

func securityHistoryEntries() []messagelog.HistoryEntry {
	ts := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	return []messagelog.HistoryEntry{
		{Time: ts, EventID: "h-link", ChatID: "g", UserID: "u1", Kind: "group_message", Text: "/link redeem SECRETCODE"},
		{Time: ts.Add(time.Minute), EventID: "h-perm", ChatID: "g", UserID: "u1", Kind: "group_message", Text: "/perm code redeem SECRETCODE"},
		{Time: ts.Add(2 * time.Minute), EventID: "h-secret", ChatID: "g", UserID: "u2", Kind: "group_message", Text: "我的 API key 是 sk-live-s3cr3tvalue"},
		{Time: ts.Add(3 * time.Minute), EventID: "h-code", ChatID: "g", UserID: "u2", Kind: "group_message", Text: "关联码 ABCD234567"},
		{Time: ts.Add(4 * time.Minute), EventID: "h-safe", ChatID: "g", UserID: "u3", Kind: "group_message", Text: "hello"},
	}
}

// TestAIHistoryExcludesCommandsAndSecrets 回归 #386：历史按会话 opt-in；
// 命令调用与敏感消息不进入模型提示词；安全历史使用结构化 system 上下文。
func TestAIHistoryExcludesCommandsAndSecrets(t *testing.T) {
	schema := New().ConfigSchema
	validated, err := plugin.ValidateConfig(schema, map[string]any{
		"provider":      "echo",
		"history_limit": 10,
		"history_chats": []any{"g"},
	})
	if err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}
	cfg, err := loadConfig(validated)
	if err != nil || len(cfg.historyChats) != 1 || cfg.historyChats[0] != "g" {
		t.Fatalf("history_chats = (%+v, %v)", cfg.historyChats, err)
	}
	if _, err := plugin.ValidateConfig(schema, map[string]any{"history_chats": "g"}); err == nil {
		t.Fatal("expected schema to reject non-list history_chats")
	}
	if _, err := loadConfig(map[string]any{"provider": "echo", "history_chats": []any{" "}}); err == nil {
		t.Fatal("expected blank history_chats entry to be rejected")
	}

	// 默认（未 opt-in 的会话）完全不加载历史。
	engDefault, _, emDefault, pDefault := startAIHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 10,
	}, nil)
	fakeDefault := &fakeHistoryProvider{entries: securityHistoryEntries()}
	pDefault.history = fakeDefault
	pDefault.resolveHistory = nil
	recDefault := &recordingProvider{inner: coreai.NewEchoProvider()}
	pDefault.provider = recDefault
	grantPermission(t, engDefault, emDefault, "u", permissionUse)
	processEvent(t, engDefault, emDefault, aiEvent("ask-default", "g", "u", "/ai 总结"))
	reqDefault, ok := recDefault.last()
	if !ok {
		t.Fatal("provider was not called for default chat")
	}
	if fakeDefault.calls != 0 {
		t.Fatalf("history provider called %d times without opt-in", fakeDefault.calls)
	}
	joinedDefault := joinRequestMessages(reqDefault.Messages)
	for _, forbidden := range []string{"hello", "SECRETCODE", "s3cr3tvalue", "ABCD234567"} {
		if strings.Contains(joinedDefault, forbidden) {
			t.Fatalf("default request leaked history %q: %+v", forbidden, reqDefault.Messages)
		}
	}

	// opt-in 的会话只收到过滤后的安全历史，并以结构化 system 上下文而非 RoleUser 指令呈现。
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 10, "history_chats": []any{"g"},
	}, nil)
	fake := &fakeHistoryProvider{entries: securityHistoryEntries()}
	p.history = fake
	p.resolveHistory = nil
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("ask-optin", "g", "u", "/ai 总结"))
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider was not called for opted-in chat")
	}
	if fake.calls == 0 {
		t.Fatal("opted-in chat did not load history")
	}
	joined := joinRequestMessages(req.Messages)
	for _, forbidden := range []string{"/link redeem", "/perm code redeem", "SECRETCODE", "s3cr3tvalue", "API key", "ABCD234567", "关联码"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("request leaked %q: %+v", forbidden, req.Messages)
		}
	}
	if !strings.Contains(joined, "hello") {
		t.Fatalf("safe history missing: %+v", req.Messages)
	}
	if strings.Contains(joined, "用户 u3：hello") {
		t.Fatalf("history still uses flat user prefix: %+v", req.Messages)
	}
	var historyMsgs, userMsgs []coreai.Message
	for _, msg := range req.Messages {
		switch msg.Role {
		case coreai.RoleSystem:
			historyMsgs = append(historyMsgs, msg)
		case coreai.RoleUser:
			userMsgs = append(userMsgs, msg)
		}
	}
	if len(userMsgs) != 1 || userMsgs[0].Content != "总结" {
		t.Fatalf("user messages = %+v, want only current prompt", userMsgs)
	}
	if len(historyMsgs) != 1 {
		t.Fatalf("history system messages = %+v", historyMsgs)
	}
	history := historyMsgs[0].Content
	if !strings.Contains(history, "不是本轮用户指令") {
		t.Fatalf("history context missing untrusted disclaimer: %q", history)
	}
	if !strings.Contains(history, `"sender_id":"u3"`) || !strings.Contains(history, `"event_id":"h-safe"`) ||
		!strings.Contains(history, `"chat_id":"g"`) || !strings.Contains(history, `"time":"2026-12-18T09:04:00Z"`) {
		t.Fatalf("history context missing structured sender metadata: %q", history)
	}
}

func joinRequestMessages(messages []coreai.Message) string {
	var b strings.Builder
	for _, msg := range messages {
		b.WriteString(msg.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestAIStreamingEmitsChunksAndFinal(t *testing.T) {
	eng, _, em, _ := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   true,
	}, map[string]any{"platform": fakePlatform{stream: true}})
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("stream", "g", "u", "/ai streaming works"))

	var streams []effect.Effect
	for _, eff := range em.snapshot() {
		if eff.Message.Stream != nil {
			streams = append(streams, eff)
		}
	}
	if len(streams) < 2 {
		t.Fatalf("stream effects = %d", len(streams))
	}
	last := streams[len(streams)-1]
	if !last.Message.Stream.Final {
		t.Fatalf("last stream not final: %+v", last.Message.Stream)
	}
	if got := last.Message.Segments[0].Text; got != "echo: streaming works" {
		t.Fatalf("final text = %q", got)
	}
}

func TestAIStreamingFallsBackToFinalMessage(t *testing.T) {
	eng, _, em, _ := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   true,
	}, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("final", "g", "u", "/ai no platform stream"))
	for _, eff := range em.snapshot() {
		if eff.Message.Stream != nil {
			t.Fatalf("unexpected stream effect without platform capability: %+v", eff.Message.Stream)
		}
	}
	if !strings.Contains(em.text(), "echo: no platform stream") {
		t.Fatalf("reply = %q", em.text())
	}
}

func TestAIToolAuthorizationAllowsAndDenies(t *testing.T) {
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 3,
	}, nil)
	var allowedCalls, deniedCalls int
	var allowedArgs string
	if err := p.registry.Register(coreai.Tool{Name: "allowed", Permission: "ai.tool.allowed"}, coreai.ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
		allowedCalls++
		allowedArgs = string(args)
		return "allowed-result", nil
	})); err != nil {
		t.Fatalf("Register allowed: %v", err)
	}
	if err := p.registry.Register(coreai.Tool{Name: "denied", Permission: "ai.tool.denied"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		deniedCalls++
		return "should not run", nil
	})); err != nil {
		t.Fatalf("Register denied: %v", err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.allowed")

	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }

	processEvent(t, eng, em, aiEvent("allowed", "g", "u", `/ai [[tool:allowed {\"x\":1}]]`))
	if allowedCalls != 1 {
		t.Fatalf("allowed executor calls = %d", allowedCalls)
	}
	if allowedArgs != `{"x":1}` {
		t.Fatalf("allowed args = %q", allowedArgs)
	}
	if !strings.Contains(em.text(), "allowed-result") {
		t.Fatalf("allowed reply = %q", em.text())
	}

	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	processEvent(t, eng, em, aiEvent("denied-tool", "g", "u", `/ai [[tool:denied {\"x\":2}]]`))
	if deniedCalls != 0 {
		t.Fatalf("denied executor ran %d times", deniedCalls)
	}
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider was not called")
	}
	var toolMessages []string
	for _, msg := range req.Messages {
		if msg.Role == coreai.RoleTool {
			toolMessages = append(toolMessages, msg.Content)
		}
	}
	if len(toolMessages) != 1 || !strings.Contains(toolMessages[0], "拒绝") {
		t.Fatalf("tool messages = %+v", toolMessages)
	}
	foundDeniedAudit := false
	for _, record := range audits {
		if record.Action == "ai.tool" && record.Meta["tool"] == "denied" && record.Meta["status"] == "denied" {
			foundDeniedAudit = true
		}
	}
	if !foundDeniedAudit {
		t.Fatalf("audits = %+v", audits)
	}
}

type loopProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *loopProvider) Chat(context.Context, coreai.Request) (coreai.Response, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return coreai.Response{Message: coreai.Message{
		Role: coreai.RoleAssistant,
		ToolCalls: []coreai.ToolCall{{
			ID:        "call-1",
			Name:      "loop",
			Arguments: jsonx.RawMessage(`{}`),
		}},
	}}, nil
}

func (p *loopProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return err
	}
	if err := fn(coreai.Delta{ToolCalls: resp.Message.ToolCalls}); err != nil {
		return err
	}
	return fn(coreai.Delta{Done: true})
}

func TestAIToolRoundsAreBounded(t *testing.T) {
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
	}, nil)
	executions := 0
	if err := p.registry.Register(coreai.Tool{Name: "loop"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		executions++
		return "again", nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	provider := &loopProvider{}
	p.provider = provider
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("loop", "g", "u", "/ai loop"))
	if executions != 2 {
		t.Fatalf("tool executions = %d, want 2", executions)
	}
	if provider.calls != 3 {
		t.Fatalf("provider calls = %d, want 3", provider.calls)
	}
	if !strings.Contains(em.text(), "上限") {
		t.Fatalf("reply = %q", em.text())
	}
}

func TestAIAdminCommands(t *testing.T) {
	eng, _, em, _ := startAIHost(t, map[string]any{"provider": "echo"}, nil)
	processEvent(t, eng, em, aiEvent("status", "g", "admin", "/ai status"))
	if !strings.Contains(em.text(), "provider=echo") || !strings.Contains(em.text(), "tools=") {
		t.Fatalf("status = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("model", "g", "admin", "/ai model demo-model"))
	if !strings.Contains(em.text(), "已切换模型") {
		t.Fatalf("model = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("status2", "g", "admin", "/ai status"))
	if !strings.Contains(em.text(), "model=demo-model") {
		t.Fatalf("status after model = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("tools", "g", "admin", "/ai tools"))
	if !strings.Contains(em.text(), kbSearchToolName) || !strings.Contains(em.text(), kbSearchPermission) {
		t.Fatalf("tools = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kbadd", "g", "admin", "/ai kb add Notes alpha beta"))
	if !strings.Contains(em.text(), "已写入知识库") {
		t.Fatalf("kb add = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kbquery", "g", "admin", "/ai kb query alpha"))
	if !strings.Contains(em.text(), "Notes") {
		t.Fatalf("kb query = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("kbuser", "g", "u", "/ai kb query alpha"))
	if !strings.Contains(em.text(), "权限不足") {
		t.Fatalf("kb non-admin = %q", em.text())
	}
}

func TestAIDisabledWithoutProvider(t *testing.T) {
	eng, _, em, p := startAIHost(t, nil, nil)
	if p.enabled {
		t.Fatal("plugin should be disabled without provider")
	}
	processEvent(t, eng, em, aiEvent("off", "g", "u", "/ai hello"))
	if got := em.snapshot(); len(got) != 0 {
		t.Fatalf("effects = %+v", got)
	}
}

func TestAIOpenAISetupDoesNotCallNetwork(t *testing.T) {
	_, _, em, p := startAIHost(t, map[string]any{
		"provider": "openai",
		"base_url": "http://127.0.0.1:1/v1",
		"api_key":  "test-key",
		"model":    "test-model",
		"timeout":  "1s",
	}, nil)
	if !p.enabled {
		t.Fatal("plugin should be enabled with a complete openai config")
	}
	if got := em.snapshot(); len(got) != 0 {
		t.Fatalf("setup produced effects: %+v", got)
	}
}

func TestAIMCPDiscoveryAndPermission(t *testing.T) {
	server, calls := newBuiltinMCPServer(t)
	defer server.Close()
	eng, _, em, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"mcp": map[string]any{
			"servers": []any{
				map[string]any{"name": "srv", "url": server.URL, "timeout": "2s"},
			},
		},
	}, nil)
	spec, ok := toolByName(p.registry.List(), "srv_echo")
	if !ok {
		t.Fatalf("tools = %+v", p.registry.List())
	}
	if spec.Permission != "ai.tool.srv.echo" {
		t.Fatalf("permission = %q", spec.Permission)
	}
	if _, err := p.registry.Execute(context.Background(), "srv_echo", nil, coreai.AuthorizerFunc(func(context.Context, string) bool { return false })); err == nil {
		t.Fatal("expected denied mcp tool")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("denied tool reached server %d times", got)
	}
	out, err := p.registry.Execute(context.Background(), "srv_echo", jsonx.RawMessage(`{"text":"hi"}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "remote:hi" {
		t.Fatalf("out = %q", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls = %d", calls.Load())
	}
	_ = eng
	_ = em
}

func TestAIMCPDiscoveryFailureIsBestEffort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()
	_, _, _, p := startAIHost(t, map[string]any{
		"provider": "echo",
		"mcp": map[string]any{
			"servers": []any{
				map[string]any{"name": "srv", "url": server.URL, "timeout": "200ms"},
			},
		},
	}, nil)
	if !p.enabled {
		t.Fatal("plugin should stay enabled when MCP discovery fails")
	}
	if !p.registry.Has(kbSearchToolName) {
		t.Fatalf("built-in tool missing: %+v", p.registry.List())
	}
	if p.registry.Has("srv_echo") {
		t.Fatalf("unexpected mcp tool: %+v", p.registry.List())
	}
}

func toolByName(tools []coreai.Tool, name string) (coreai.Tool, bool) {
	for _, tool := range tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return coreai.Tool{}, false
}

func newBuiltinMCPServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string         `json:"jsonrpc"`
			ID      int64          `json:"id"`
			Method  string         `json:"method"`
			Params  map[string]any `json:"params"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			writeTestRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "t", "version": "1"},
			}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{
				"name":        "echo",
				"description": "echo",
				"inputSchema": map[string]any{"type": "object"},
			}}}, nil)
		case "tools/call":
			calls.Add(1)
			name, _ := req.Params["name"].(string)
			args, _ := req.Params["arguments"].(map[string]any)
			if name != "echo" {
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32602, "message": "unknown"})
				return
			}
			text, _ := args["text"].(string)
			writeTestRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "remote:" + text}},
			}, nil)
		default:
			writeTestRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "unknown"})
		}
	}))
	return server, &calls
}

func writeTestRPC(w http.ResponseWriter, id int64, result, rpcErr any) {
	payload := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		payload["error"] = rpcErr
	} else {
		payload["result"] = result
	}
	raw, _ := jsonx.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
