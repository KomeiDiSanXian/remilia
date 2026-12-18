package integration

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	builtinai "github.com/KomeiDiSanXian/remilia/v2/builtin/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type captureAuditSink struct {
	mu      sync.Mutex
	records []plugin.AuditRecord
}

func (s *captureAuditSink) Audit(rec plugin.AuditRecord) error {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	return nil
}

func (s *captureAuditSink) snapshot() []plugin.AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]plugin.AuditRecord(nil), s.records...)
}

type streamPlatform struct{}

func (streamPlatform) Capabilities() transport.Capabilities {
	return transport.Capabilities{Stream: true}
}

type aiStack struct {
	account identity.AccountRef
	host    *plugin.Host
	engine  *engine.Engine
	em      *gateEmitter
	audit   *captureAuditSink
	ctx     context.Context
}

func startAIStack(t *testing.T, account identity.AccountRef, aiCfg map[string]any, services map[string]any) *aiStack {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	reg := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{permission.New, messagelog.New, builtinai.New} {
		if err := reg.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	var sink *captureAuditSink
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditlog", Version: "1.0.0",
				Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			Setup: func(*plugin.Context) (any, error) {
				sink = &captureAuditSink{}
				return sink, nil
			},
		}
	}); err != nil {
		t.Fatalf("Register auditlog: %v", err)
	}
	eng := engine.New()
	em := &gateEmitter{}
	svc := map[string]any{}
	maps.Copy(svc, services)
	acct := account
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &acct,
		Registry: reg,
		Engine:   eng,
		State:    state.NewMemory(),
		Emitter:  em,
		Config: map[string]map[string]any{
			"ai":         aiCfg,
			"messagelog": {"dir": t.TempDir()},
			"permission": {"admins": []any{"admin"}},
		},
		Services: svc,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = h.Stop(stopCtx)
	})
	if sink == nil {
		t.Fatal("auditlog sink was not initialized")
	}
	return &aiStack{account: account, host: h, engine: eng, em: em, audit: sink, ctx: ctx}
}

func aiTestEvent(account identity.AccountRef, id, chat, user, text string) event.Event {
	return event.Event{
		Schema: event.SchemaVersion, ID: id, DedupKey: "d-" + id, Kind: event.KindGroupMessage,
		Tenant: account.Tenant, Platform: account.Platform, Account: account.Account,
		OccurredAt: testNow, ReceivedAt: testNow,
		Chat:     event.Chat{ID: chat, IsGroup: true},
		Sender:   event.User{ID: user},
		Segments: []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}

func (s *aiStack) process(t *testing.T, id, chat, user, text string) {
	t.Helper()
	ev := aiTestEvent(s.account, id, chat, user, text)
	if err := s.engine.Process(engine.WithEmitter(s.ctx, s.em), ev); err != nil {
		t.Fatalf("engine.Process %s: %v", id, err)
	}
}

func (s *aiStack) grant(t *testing.T, user, permission string) {
	t.Helper()
	s.em.reset()
	s.process(t, "grant-"+user+"-"+permission, "grant-chat", "admin", "/perm grant "+user+" "+permission)
	if got := strings.Join(s.em.texts(), "\n"); !strings.Contains(got, "已授予") {
		t.Fatalf("grant %s %s reply = %q", user, permission, got)
	}
	s.em.reset()
}

type openAIMsg struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	Name       string `json:"name,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

type openAIReqSnapshot struct {
	Model    string      `json:"model"`
	Messages []openAIMsg `json:"messages"`
	Stream   bool        `json:"stream"`
	Tools    []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

type mockOpenAIServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []openAIReqSnapshot
}

func newMockOpenAIServer(t *testing.T) *mockOpenAIServer {
	t.Helper()
	m := &mockOpenAIServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openAIReqSnapshot
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.requests = append(m.requests, req)
		m.mu.Unlock()
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		lastUser := ""
		lastRole := ""
		lastContent := ""
		if len(req.Messages) > 0 {
			last := req.Messages[len(req.Messages)-1]
			lastRole, lastContent = last.Role, last.Content
			for _, v := range slices.Backward(req.Messages) {
				if v.Role == "user" {
					lastUser = v.Content
					break
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(lastUser, "use_mcp") {
			if lastRole == "tool" {
				_, _ = fmt.Fprintf(w, `{"model":"test-model","choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, "final:"+lastContent)
				return
			}
			_, _ = w.Write([]byte(`{"model":"test-model","choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"srv_echo","arguments":"{\"text\":\"hi\"}"}}]},"finish_reason":"tool_calls"}]}`))
			return
		}
		payload, _ := jsonx.Marshal(map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "answer:" + lastUser},
				"finish_reason": "stop",
			}},
		})
		_, _ = w.Write(payload)
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOpenAIServer) snapshot() []openAIReqSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]openAIReqSnapshot(nil), m.requests...)
}

func (m *mockOpenAIServer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func newMockMCPServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer mcp-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var rpc struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := jsonx.Unmarshal(raw, &rpc); err != nil {
			http.Error(w, "bad rpc", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-it")
			writeRPC(w, rpc.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "srv", "version": "1"},
			}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeRPC(w, rpc.ID, map[string]any{"tools": []map[string]any{{
				"name": "echo", "description": "echo tool",
				"inputSchema": map[string]any{"type": "object"},
			}}}, nil)
		case "tools/call":
			calls.Add(1)
			args, _ := rpc.Params["arguments"].(map[string]any)
			text, _ := args["text"].(string)
			writeRPC(w, rpc.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "mcp-echo:" + text + " Authorization: Bearer mcp-secret"}},
			}, nil)
		default:
			writeRPC(w, rpc.ID, nil, map[string]any{"code": -32601, "message": "unknown"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func writeRPC(w http.ResponseWriter, id int64, result, rpcErr any) {
	payload := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		payload["error"] = rpcErr
	} else {
		payload["result"] = result
	}
	raw, _ := jsonx.Marshal(payload)
	_, _ = w.Write(raw)
}

func (s *aiStack) lastEffectText() string {
	return strings.Join(s.em.texts(), "\n")
}

// TestAIContextProviderToolMCPIntegration covers the real builtin AI pipeline:
// permission engine authorization, messagelog history isolation, OpenAI HTTP
// provider (mock external boundary), MCP Streamable HTTP tool discovery/call,
// audit records and secret redaction.
func TestAIContextProviderToolMCPIntegration(t *testing.T) {
	openai := newMockOpenAIServer(t)
	mcp, mcpCalls := newMockMCPServer(t)

	aiCfg := map[string]any{
		"provider":        "openai",
		"base_url":        openai.server.URL + "/v1",
		"api_key":         "secret-api-key",
		"model":           "test-model",
		"timeout":         "2s",
		"stream":          false,
		"history_limit":   5,
		"history_chats":   []any{"chat-a"},
		"max_tool_rounds": 2,
		"mcp": map[string]any{"servers": []any{
			map[string]any{
				"name":    "srv",
				"url":     mcp.URL,
				"timeout": "2s",
				"headers": map[string]any{"Authorization": "Bearer mcp-secret"},
			},
		}},
	}
	stackA := startAIStack(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}, aiCfg, nil)
	stackB := startAIStack(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "b"}, aiCfg, nil)

	// Record history on account A with message kinds through the real
	// messagelog plugin (chat-a is allowed to inject history, chat-b is not).
	stackA.process(t, "hist-a", "chat-a", "u2", "alpha history message")
	stackA.process(t, "hist-b", "chat-b", "u2", "beta private history")
	// Account B has an independent state/messagelog namespace.
	stackB.process(t, "hist-g", "chat-a", "u2", "gamma account B history")

	stackA.grant(t, "u", "ai.use")
	stackB.grant(t, "u", "ai.use")

	// Chat opt-in isolation and account isolation.
	stackA.em.reset()
	stackA.process(t, "ask-a", "chat-a", "u", "/ai what happened")
	text := stackA.lastEffectText()
	if !strings.Contains(text, "answer:what happened") {
		t.Fatalf("A chat-a reply = %q; effects=%+v", text, stackA.em.snapshot())
	}
	reqs := openai.snapshot()
	lastA := reqs[len(reqs)-1]
	var joined strings.Builder
	for _, msg := range lastA.Messages {
		joined.WriteString(msg.Content)
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), "alpha history message") {
		t.Fatalf("A chat-a history missing: %+v", lastA.Messages)
	}
	for _, forbidden := range []string{"beta private history", "gamma account B history"} {
		if strings.Contains(joined.String(), forbidden) {
			t.Fatalf("A chat-a leaked %q: %+v", forbidden, lastA.Messages)
		}
	}

	stackA.em.reset()
	stackA.process(t, "ask-b", "chat-b", "u", "/ai what happened")
	reqs = openai.snapshot()
	lastB := reqs[len(reqs)-1]
	var joinedB strings.Builder
	for _, msg := range lastB.Messages {
		joinedB.WriteString(msg.Content)
		joinedB.WriteByte('\n')
	}
	if strings.Contains(joinedB.String(), "beta private history") || strings.Contains(joinedB.String(), "alpha history message") {
		t.Fatalf("non-opted chat-b history leaked: %+v", lastB.Messages)
	}

	stackB.em.reset()
	stackB.process(t, "ask-g", "chat-a", "u", "/ai what happened")
	reqs = openai.snapshot()
	lastG := reqs[len(reqs)-1]
	var joinedG strings.Builder
	for _, msg := range lastG.Messages {
		joinedG.WriteString(msg.Content)
		joinedG.WriteByte('\n')
	}
	if !strings.Contains(joinedG.String(), "gamma account B history") {
		t.Fatalf("B chat-a history missing: %+v", lastG.Messages)
	}
	if strings.Contains(joinedG.String(), "alpha history message") {
		t.Fatalf("B leaked account A history: %+v", lastG.Messages)
	}

	// Account permission isolation: account B denied user v does not call the
	// mock provider at all.
	before := openai.count()
	stackB.em.reset()
	stackB.process(t, "ask-denied-v", "chat-a", "v", "/ai hello")
	if got := stackB.lastEffectText(); !strings.Contains(got, "权限不足") {
		t.Fatalf("denied B reply = %q", got)
	}
	if openai.count() != before {
		t.Fatalf("provider called for unauthorized user: %d -> %d", before, openai.count())
	}

	// Tool authorization: before permission grant, MCP tool is denied, audit
	// records status=denied and the MCP server is never called.
	stackA.em.reset()
	stackA.process(t, "tool-denied", "chat-a", "u", "/ai use_mcp")
	replyDenied := stackA.lastEffectText()
	if !strings.Contains(replyDenied, "final:") || !strings.Contains(replyDenied, "工具调用被拒绝") {
		t.Fatalf("denied tool reply = %q", replyDenied)
	}
	if mcpCalls.Load() != 0 {
		t.Fatalf("MCP server called %d times before tool permission grant", mcpCalls.Load())
	}
	aiAudits := func() []plugin.AuditRecord {
		var out []plugin.AuditRecord
		for _, rec := range stackA.audit.snapshot() {
			if rec.Action == "ai.tool" {
				out = append(out, rec)
			}
		}
		return out
	}
	audits := aiAudits()
	if len(audits) != 1 {
		t.Fatalf("ai.tool audit records after denied tool = %+v, want 1", audits)
	}
	if audits[0].Meta["status"] != "denied" ||
		audits[0].Meta["tool"] != "srv_echo" || audits[0].Account != stackA.account.Key() ||
		audits[0].ChatID != "chat-a" || audits[0].UserID != "u" || audits[0].Time.IsZero() {
		t.Fatalf("denied audit record = %+v", audits[0])
	}
	// Permission management audit is also routed through the same Host sink.
	foundGrantAudit := false
	for _, rec := range stackA.audit.snapshot() {
		if rec.Action == "permission.grant" && rec.UserID == "admin" {
			foundGrantAudit = true
		}
	}
	if !foundGrantAudit {
		t.Fatalf("permission.grant audit record missing: %+v", stackA.audit.snapshot())
	}

	// Grant tool permission and run again: MCP tool executes, output is
	// redacted before entering provider tool message/reply, audit status=ok.
	stackA.grant(t, "u", "ai.tool.srv.echo")
	stackA.em.reset()
	stackA.process(t, "tool-ok", "chat-a", "u", "/ai use_mcp")
	replyOK := stackA.lastEffectText()
	if !strings.Contains(replyOK, "final:") || !strings.Contains(replyOK, "mcp-echo:hi") || !strings.Contains(replyOK, "[REDACTED]") {
		t.Fatalf("approved tool reply = %q", replyOK)
	}
	if strings.Contains(replyOK, "mcp-secret") || strings.Contains(replyOK, "secret-api-key") {
		t.Fatalf("tool reply leaked secret: %q", replyOK)
	}
	if mcpCalls.Load() != 1 {
		t.Fatalf("MCP server calls = %d, want 1", mcpCalls.Load())
	}
	reqs = openai.snapshot()
	lastToolReq := reqs[len(reqs)-1]
	if len(lastToolReq.Messages) == 0 || lastToolReq.Messages[len(lastToolReq.Messages)-1].Role != "tool" {
		t.Fatalf("last provider request missing tool message: %+v", lastToolReq.Messages)
	}
	toolMsg := lastToolReq.Messages[len(lastToolReq.Messages)-1].Content
	if !strings.Contains(toolMsg, "mcp-echo:hi") || strings.Contains(toolMsg, "mcp-secret") || !strings.Contains(toolMsg, "[REDACTED]") {
		t.Fatalf("provider tool message not redacted: %q", toolMsg)
	}
	audits = aiAudits()
	if len(audits) != 2 {
		t.Fatalf("ai.tool audit records after approved tool = %d, want 2: %+v", len(audits), audits)
	}
	okAudit := audits[1]
	if okAudit.Meta["status"] != "ok" || okAudit.Meta["tool"] != "srv_echo" ||
		okAudit.Account != stackA.account.Key() || okAudit.ChatID != "chat-a" || okAudit.UserID != "u" {
		t.Fatalf("approved audit record = %+v", okAudit)
	}
}

// TestAIProviderStreamErrorMidStreamIntegration exercises the real OpenAI
// streaming parser path with a mocked HTTP boundary that emits one partial
// chunk and then a malformed stream chunk: partial snapshot is emitted, no
// final frame is sent, and the decoded failure propagates to the user.
func TestAIProviderStreamErrorMidStreamIntegration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: {not-valid-json\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	stack := startAIStack(t, identity.AccountRef{Tenant: "t", Platform: "p", Account: "stream"}, map[string]any{
		"provider": "openai",
		"base_url": server.URL + "/v1",
		"api_key":  "stream-secret-key",
		"model":    "test-model",
		"timeout":  "2s",
		"stream":   true,
	}, map[string]any{"platform": streamPlatform{}})
	stack.grant(t, "u", "ai.use")
	stack.em.reset()
	stack.process(t, "stream-fail", "chat-a", "u", "/ai please stream")

	var (
		sawPartial bool
		sawFinal   bool
		sawFailure bool
	)
	for _, eff := range stack.em.snapshot() {
		if eff.Message.Stream != nil {
			if eff.Message.Stream.Final {
				sawFinal = true
			}
			for _, seg := range eff.Message.Segments {
				if seg.Text == "partial" && !eff.Message.Stream.Final {
					sawPartial = true
				}
			}
		}
		for _, seg := range eff.Message.Segments {
			if strings.Contains(seg.Text, "AI 调用失败") {
				sawFailure = true
			}
		}
	}
	if !sawPartial {
		t.Fatalf("partial stream snapshot missing: %+v", stack.em.snapshot())
	}
	if sawFinal {
		t.Fatalf("stream finalized despite provider mid-stream error: %+v", stack.em.snapshot())
	}
	if !sawFailure {
		t.Fatalf("provider failure not propagated to user: %+v", stack.em.snapshot())
	}
	if strings.Contains(stack.lastEffectText(), "stream-secret-key") {
		t.Fatalf("stream failure leaked api key: %q", stack.lastEffectText())
	}
}
