package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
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
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startAISecurityHost(t *testing.T, aiCfg map[string]any, services map[string]any) (*engine.Engine, *plugin.Host, *captureEmitter, *Plugin, *lockedBuffer) {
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
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Engine:   eng,
		State:    state.NewMemory(),
		Emitter:  em,
		Logger:   logger,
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
	return eng, h, em, p, logs
}

type recordingHistoryFake struct {
	mu       sync.Mutex
	calls    []historyCall
	entries  []messagelog.HistoryEntry
	err      error
	onRecent func()
}

type historyCall struct {
	chatID string
	limit  int
}

func (f *recordingHistoryFake) RecentHistory(_ context.Context, chatID string, limit int) ([]messagelog.HistoryEntry, error) {
	if f.onRecent != nil {
		f.onRecent()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, historyCall{chatID: chatID, limit: limit})
	if f.err != nil {
		return nil, f.err
	}
	return append([]messagelog.HistoryEntry(nil), f.entries...), nil
}

func (f *recordingHistoryFake) snapshot() []historyCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]historyCall(nil), f.calls...)
}

func requestRoleMessages(req coreai.Request, role coreai.Role) []coreai.Message {
	var out []coreai.Message
	for _, msg := range req.Messages {
		if msg.Role == role {
			out = append(out, msg)
		}
	}
	return out
}

func TestAISystemPromptAndHistoryTruncation(t *testing.T) {
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	longText := strings.Repeat("长", historyEntryMaxRunes+25)
	entries := []messagelog.HistoryEntry{
		{Time: now, EventID: "ask", ChatID: "chat-a", UserID: "u1", Kind: "group_message", Text: "current event should be excluded"},
		{Time: now, EventID: "prior", ChatID: "chat-a", UserID: "u2", Kind: "group_message", Text: "earlier safe message"},
		{Time: now, EventID: "long", ChatID: "chat-a", UserID: "u3", Kind: "group_message", Text: longText},
		{Time: now, EventID: "empty", ChatID: "chat-a", UserID: "u4", Kind: "group_message", Text: "   "},
	}
	eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
		"provider":      "echo",
		"stream":        false,
		"system_prompt": "  You are Remilia.  ",
		"history_limit": 7,
		"history_chats": []any{"chat-a"},
	}, nil)
	fake := &recordingHistoryFake{entries: entries}
	p.history = fake
	p.resolveHistory = nil
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec
	grantPermission(t, eng, em, "u", permissionUse)

	processEvent(t, eng, em, aiEvent("ask", "chat-a", "u", "/ai summarize"))
	if !strings.Contains(em.text(), "echo: summarize") {
		t.Fatalf("reply = %q", em.text())
	}
	req, ok := rec.last()
	if !ok {
		t.Fatal("provider not called")
	}
	calls := fake.snapshot()
	if len(calls) != 1 || calls[0].chatID != "chat-a" || calls[0].limit != 7 {
		t.Fatalf("history calls = %+v, want chat-a limit 7", calls)
	}
	if len(req.Messages) < 3 {
		t.Fatalf("messages = %+v", req.Messages)
	}
	if req.Messages[0].Role != coreai.RoleSystem || req.Messages[0].Content != "You are Remilia." {
		t.Fatalf("system prompt message = %+v", req.Messages[0])
	}
	historyMsgs := requestRoleMessages(coreai.Request{Messages: req.Messages[1:]}, coreai.RoleSystem)
	if len(historyMsgs) != 1 {
		t.Fatalf("history system messages = %+v", historyMsgs)
	}
	history := historyMsgs[0].Content
	if strings.Contains(history, "current event should be excluded") {
		t.Fatalf("history leaked current event: %q", history)
	}
	if !strings.Contains(history, "earlier safe message") || !strings.Contains(history, `"sender_id":"u2"`) {
		t.Fatalf("history missing safe prior entry metadata: %q", history)
	}
	if strings.Contains(history, "     ") {
		t.Fatalf("history included whitespace-only entry: %q", history)
	}
	lines := strings.Split(strings.TrimPrefix(history, historyContextHeader), "\n")
	var parsed []historyPromptEntry
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var item historyPromptEntry
		if err := jsonx.Unmarshal([]byte(line), &item); err != nil {
			t.Fatalf("decode history line %q: %v", line, err)
		}
		parsed = append(parsed, item)
	}
	if len(parsed) != 2 {
		t.Fatalf("history entries = %+v, want 2 (prior + truncated long)", parsed)
	}
	for _, item := range parsed {
		if item.EventID == "long" {
			runes := []rune(item.Content)
			if len(runes) != historyEntryMaxRunes+1 || runes[len(runes)-1] != '…' {
				t.Fatalf("long history content runes = %d, suffix=%q", len(runes), string(runes[len(runes)-1]))
			}
		}
	}
	users := requestRoleMessages(req, coreai.RoleUser)
	if len(users) != 1 || users[0].Content != "summarize" {
		t.Fatalf("user messages = %+v, want only current prompt", users)
	}
}

func TestAIHistoryLimitZeroAndProviderFailure(t *testing.T) {
	t.Run("history_limit zero skips provider", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "history_limit": 0, "history_chats": []any{"g"},
		}, nil)
		fake := &recordingHistoryFake{entries: messagelogHistoryEntries()}
		p.history = fake
		p.resolveHistory = nil
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("ask-zero", "g", "u", "/ai hello"))
		if len(fake.snapshot()) != 0 {
			t.Fatalf("history provider called with history_limit=0: %+v", fake.snapshot())
		}
		req, _ := rec.last()
		joined := joinRequestMessages(req.Messages)
		if strings.Contains(joined, "earlier history") || len(req.Messages) != 1 {
			t.Fatalf("messages with history_limit=0 = %+v", req.Messages)
		}
	})

	t.Run("missing provider degrades to no history", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "history_limit": 5, "history_chats": []any{"g"},
		}, nil)
		p.history = nil
		p.resolveHistory = func() historyProvider { return nil }
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("ask-missing", "g", "u", "/ai hello"))
		req, ok := rec.last()
		if !ok || len(req.Messages) != 1 || req.Messages[0].Role != coreai.RoleUser {
			t.Fatalf("messages without history provider = %+v, ok=%v", req.Messages, ok)
		}
		if !strings.Contains(em.text(), "echo: hello") {
			t.Fatalf("reply = %q", em.text())
		}
	})

	t.Run("provider error logs and continues without history", func(t *testing.T) {
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "history_limit": 5, "history_chats": []any{"g"},
		}, nil)
		fake := &recordingHistoryFake{err: errors.New("history backend offline")}
		p.history = fake
		p.resolveHistory = nil
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("ask-err", "g", "u", "/ai hello"))
		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called after history error")
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != coreai.RoleUser {
			t.Fatalf("messages after history error = %+v", req.Messages)
		}
		if !strings.Contains(em.text(), "echo: hello") {
			t.Fatalf("reply after history error = %q", em.text())
		}
		if !strings.Contains(logs.String(), "load message history failed") || !strings.Contains(logs.String(), "history backend offline") {
			t.Fatalf("history failure not logged: %s", logs.String())
		}
	})
}

func messagelogHistoryEntries() []messagelog.HistoryEntry {
	return []messagelog.HistoryEntry{{
		Time: time.Unix(1700000000, 0).UTC(), EventID: "h1", ChatID: "g", UserID: "u2", Kind: "group_message", Text: "earlier history",
	}}
}

func TestAIHistoryCrossChatAndCrossAccountIsolation(t *testing.T) {
	// 真实组件链路：messagelog 插件按账号 Host 接入，AI 通过可选依赖读取历史。
	engA, _, emA, pA, _ := startAISecurityHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 10, "history_chats": []any{"chat-a", "chat-b"},
	}, nil)
	engB, _, emB, pB, _ := startAISecurityHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 10, "history_chats": []any{"chat-a", "chat-b"},
	}, nil)

	// 先写入普通群消息（由 messagelog 记录）。
	processEvent(t, engA, emA, aiEvent("h-a-a", "chat-a", "u2", "alpha account A chat A"))
	processEvent(t, engA, emA, aiEvent("h-a-b", "chat-b", "u2", "beta account A chat B"))
	processEvent(t, engB, emB, aiEvent("h-b-a", "chat-a", "u2", "gamma account B chat A"))

	recA := &recordingProvider{inner: coreai.NewEchoProvider()}
	recB := &recordingProvider{inner: coreai.NewEchoProvider()}
	pA.provider = recA
	pB.provider = recB
	grantPermission(t, engA, emA, "u", permissionUse)
	grantPermission(t, engB, emB, "u", permissionUse)

	processEvent(t, engA, emA, aiEvent("ask-a", "chat-a", "u", "/ai question"))
	reqA, ok := recA.last()
	if !ok {
		t.Fatal("account A provider not called")
	}
	joinedA := joinRequestMessages(reqA.Messages)
	if !strings.Contains(joinedA, "alpha account A chat A") {
		t.Fatalf("account A chat A missing own history: %+v", reqA.Messages)
	}
	for _, forbidden := range []string{"beta account A chat B", "gamma account B chat A"} {
		if strings.Contains(joinedA, forbidden) {
			t.Fatalf("account A chat A leaked %q: %+v", forbidden, reqA.Messages)
		}
	}
	if strings.Count(joinedA, "question") != 1 || strings.Contains(joinedA, "/ai question") {
		t.Fatalf("current prompt duplicated or included in history: %+v", reqA.Messages)
	}

	processEvent(t, engB, emB, aiEvent("ask-b", "chat-a", "u", "/ai question"))
	reqB, ok := recB.last()
	if !ok {
		t.Fatal("account B provider not called")
	}
	joinedB := joinRequestMessages(reqB.Messages)
	if !strings.Contains(joinedB, "gamma account B chat A") {
		t.Fatalf("account B chat A missing own history: %+v", reqB.Messages)
	}
	if strings.Contains(joinedB, "alpha account A chat A") || strings.Contains(joinedB, "beta account A chat B") {
		t.Fatalf("account B leaked account A history: %+v", reqB.Messages)
	}

	// 非 opt-in 会话不加载历史。
	engC, _, emC, pC, _ := startAISecurityHost(t, map[string]any{
		"provider": "echo", "stream": false, "history_limit": 10, "history_chats": []any{"chat-allowed"},
	}, nil)
	processEvent(t, engC, emC, aiEvent("h-c", "chat-other", "u2", "non opted history"))
	recC := &recordingProvider{inner: coreai.NewEchoProvider()}
	pC.provider = recC
	grantPermission(t, engC, emC, "u", permissionUse)
	processEvent(t, engC, emC, aiEvent("ask-c", "chat-other", "u", "/ai question"))
	reqC, _ := recC.last()
	if strings.Contains(joinRequestMessages(reqC.Messages), "non opted history") || len(reqC.Messages) != 1 {
		t.Fatalf("non-opted chat loaded history: %+v", reqC.Messages)
	}
}

type scriptedProvider struct {
	mu        sync.Mutex
	responses []coreai.Response
	errs      []error
	requests  []coreai.Request
}

func (p *scriptedProvider) next(req coreai.Request) (coreai.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stored := req
	stored.Messages = append([]coreai.Message(nil), req.Messages...)
	p.requests = append(p.requests, stored)
	idx := len(p.requests) - 1
	if idx < len(p.errs) && p.errs[idx] != nil {
		return coreai.Response{}, p.errs[idx]
	}
	if idx < len(p.responses) {
		return p.responses[idx], nil
	}
	return coreai.Response{Message: coreai.Message{Role: coreai.RoleAssistant, Content: "fallback"}}, nil
}

func (p *scriptedProvider) Chat(_ context.Context, req coreai.Request) (coreai.Response, error) {
	return p.next(req)
}

func (p *scriptedProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	resp, err := p.next(req)
	if err != nil {
		return err
	}
	if len(resp.Message.ToolCalls) > 0 {
		if err := fn(coreai.Delta{ToolCalls: resp.Message.ToolCalls}); err != nil {
			return err
		}
		return fn(coreai.Delta{Done: true})
	}
	if resp.Message.Content != "" {
		if err := fn(coreai.Delta{Content: resp.Message.Content}); err != nil {
			return err
		}
	}
	return fn(coreai.Delta{Done: true})
}

func (p *scriptedProvider) lastRequest() (coreai.Request, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return coreai.Request{}, false
	}
	return p.requests[len(p.requests)-1], true
}

func TestAIProviderAndToolErrorsMidStream(t *testing.T) {
	t.Run("non-stream provider error", func(t *testing.T) {
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{"provider": "echo", "stream": false}, nil)
		p.provider = &scriptedProvider{errs: []error{errors.New("provider offline")}}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("err1", "g", "u", "/ai hi"))
		reply := em.text()
		if !strings.Contains(reply, "AI 调用失败") || !strings.Contains(reply, "provider offline") {
			t.Fatalf("reply = %q", reply)
		}
		if !strings.Contains(logs.String(), "provider call failed") {
			t.Fatalf("provider failure not logged: %s", logs.String())
		}
	})

	t.Run("stream error after partial content", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{"provider": "echo", "stream": true},
			map[string]any{"platform": fakePlatform{stream: true}})
		p.provider = &streamFailProvider{failAfter: "partial", err: errors.New("stream broke")}
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("err2", "g", "u", "/ai hi"))
		var partial, final bool
		var texts []string
		for _, eff := range em.snapshot() {
			if eff.Message.Stream != nil {
				if eff.Message.Stream.Final {
					final = true
				} else if len(eff.Message.Segments) > 0 && eff.Message.Segments[0].Text == "partial" {
					partial = true
				}
			}
			for _, seg := range eff.Message.Segments {
				if seg.Text != "" {
					texts = append(texts, seg.Text)
				}
			}
		}
		if !partial {
			t.Fatalf("partial stream snapshot missing: %+v", em.snapshot())
		}
		if final {
			t.Fatalf("stream was finalized despite provider error: %+v", em.snapshot())
		}
		joined := strings.Join(texts, "\n")
		if !strings.Contains(joined, "AI 调用失败") || !strings.Contains(joined, "stream broke") {
			t.Fatalf("effects = %q", joined)
		}
	})

	t.Run("tool error continues to next round", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
		}, nil)
		if err := p.registry.Register(coreai.Tool{Name: "broken"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			return "", errors.New("tool exploded")
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{
				ID: "c1", Name: "broken", Arguments: jsonx.RawMessage(`{}`),
			}}}},
			{Message: coreai.Message{Role: coreai.RoleAssistant, Content: "recovered answer"}},
		}}
		p.provider = provider
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("toolerr", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "recovered answer") {
			t.Fatalf("reply = %q", em.text())
		}
		req, ok := provider.lastRequest()
		if !ok {
			t.Fatal("provider not called")
		}
		var toolMsgs []coreai.Message
		for _, msg := range req.Messages {
			if msg.Role == coreai.RoleTool {
				toolMsgs = append(toolMsgs, msg)
			}
		}
		if len(toolMsgs) != 1 || !strings.Contains(toolMsgs[0].Content, "工具执行失败") || !strings.Contains(toolMsgs[0].Content, "tool exploded") {
			t.Fatalf("tool messages = %+v", toolMsgs)
		}
		if len(audits) != 1 || audits[0].Action != "ai.tool" || audits[0].Meta["status"] != "error" || !strings.Contains(audits[0].Meta["error"].(string), "tool exploded") {
			t.Fatalf("audits = %+v", audits)
		}
	})

	t.Run("executor panic becomes tool error and chat continues", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
		}, nil)
		if err := p.registry.Register(coreai.Tool{Name: "panic_tool"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			panic("boom inside tool")
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{
				ID: "p1", Name: "panic_tool", Arguments: jsonx.RawMessage(`{}`),
			}}}},
			{Message: coreai.Message{Role: coreai.RoleAssistant, Content: "still alive"}},
		}}
		p.provider = provider
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("panic", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "still alive") {
			t.Fatalf("reply after tool panic = %q", em.text())
		}
		if len(audits) != 1 || audits[0].Meta["status"] != "error" || !strings.Contains(audits[0].Meta["error"].(string), "panic") {
			t.Fatalf("audits after panic = %+v", audits)
		}
	})
}

type streamFailProvider struct {
	failAfter string
	err       error
}

func (p *streamFailProvider) Chat(context.Context, coreai.Request) (coreai.Response, error) {
	return coreai.Response{}, p.err
}

func (p *streamFailProvider) Stream(_ context.Context, _ coreai.Request, fn func(coreai.Delta) error) error {
	if err := fn(coreai.Delta{Content: p.failAfter}); err != nil {
		return err
	}
	return p.err
}

func TestAIToolPermissionRevokedBetweenRounds(t *testing.T) {
	eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
		"provider": "echo", "stream": false, "max_tool_rounds": 3,
	}, nil)
	var calls atomic.Int32
	var revokedOnce sync.Once
	if err := p.registry.Register(coreai.Tool{Name: "secret", Permission: "ai.tool.secret"},
		coreai.ToolExecutorFunc(func(_ context.Context, _ jsonx.RawMessage) (string, error) {
			calls.Add(1)
			revokedOnce.Do(func() {
				revokeEmitter := &captureEmitter{}
				ev := aiEvent("revoke-1", "g", "admin", "/perm revoke u ai.tool.secret")
				if err := eng.Process(engine.WithEmitter(context.Background(), revokeEmitter), ev); err != nil {
					t.Errorf("revoke Process: %v", err)
				}
				if !strings.Contains(revokeEmitter.text(), "撤销") {
					t.Errorf("revoke reply = %q", revokeEmitter.text())
				}
			})
			return "secret-output", nil
		})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	provider := &scriptedProvider{responses: []coreai.Response{
		{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{
			ID: "r1", Name: "secret", Arguments: jsonx.RawMessage(`{"round":1}`),
		}}}},
		{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{
			ID: "r2", Name: "secret", Arguments: jsonx.RawMessage(`{"round":2}`),
		}}}},
		{Message: coreai.Message{Role: coreai.RoleAssistant, Content: "done"}},
	}}
	p.provider = provider
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.secret")
	processEvent(t, eng, em, aiEvent("revoke-between", "g", "u", "/ai hi"))
	if calls.Load() != 1 {
		t.Fatalf("secret executor calls = %d, want 1 (second round must be denied)", calls.Load())
	}
	if !strings.Contains(em.text(), "done") {
		t.Fatalf("reply = %q", em.text())
	}
	req, _ := provider.lastRequest()
	var toolMsgs []coreai.Message
	for _, msg := range req.Messages {
		if msg.Role == coreai.RoleTool {
			toolMsgs = append(toolMsgs, msg)
		}
	}
	if len(toolMsgs) != 2 {
		t.Fatalf("tool messages = %+v, want 2", toolMsgs)
	}
	if toolMsgs[0].Content != "secret-output" {
		t.Fatalf("first tool message = %q", toolMsgs[0].Content)
	}
	if !strings.Contains(toolMsgs[1].Content, "拒绝") {
		t.Fatalf("second tool message = %q, want denied", toolMsgs[1].Content)
	}
	if len(audits) != 2 || audits[0].Meta["status"] != "ok" || audits[1].Meta["status"] != "denied" {
		t.Fatalf("audits = %+v", audits)
	}
}

func TestAIToolCallsPerRoundBoundAndZeroRounds(t *testing.T) {
	t.Run("per round cap", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
		}, nil)
		var executed []string
		if err := p.registry.Register(coreai.Tool{Name: "many"}, coreai.ToolExecutorFunc(func(_ context.Context, args jsonx.RawMessage) (string, error) {
			executed = append(executed, string(args))
			return "ok", nil
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		calls := make([]coreai.ToolCall, 10)
		for i := range calls {
			calls[i] = coreai.ToolCall{ID: "c" + string(rune('0'+i)), Name: "many", Arguments: jsonx.RawMessage(`{"i":` + string(rune('0'+i)) + `}`)}
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: calls}},
			{Message: coreai.Message{Role: coreai.RoleAssistant, Content: "finished"}},
		}}
		p.provider = provider
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("many", "g", "u", "/ai hi"))
		if len(executed) != maxToolCallsPerRound {
			t.Fatalf("executed = %d, want %d", len(executed), maxToolCallsPerRound)
		}
		if len(audits) != maxToolCallsPerRound {
			t.Fatalf("audits = %d, want %d", len(audits), maxToolCallsPerRound)
		}
		req, _ := provider.lastRequest()
		var toolMsgs []coreai.Message
		for _, msg := range req.Messages {
			if msg.Role == coreai.RoleTool {
				toolMsgs = append(toolMsgs, msg)
			}
		}
		if len(toolMsgs) != len(calls) {
			t.Fatalf("tool messages = %d, want %d", len(toolMsgs), len(calls))
		}
		for i := maxToolCallsPerRound; i < len(toolMsgs); i++ {
			if !strings.Contains(toolMsgs[i].Content, "超过单轮工具调用上限") {
				t.Fatalf("tool message[%d] = %q, want bound message", i, toolMsgs[i].Content)
			}
			if toolMsgs[i].ToolCallID != calls[i].ID {
				t.Fatalf("tool message[%d] id = %q, want %q", i, toolMsgs[i].ToolCallID, calls[i].ID)
			}
		}
		if !strings.Contains(em.text(), "finished") {
			t.Fatalf("reply = %q", em.text())
		}
	})

	t.Run("zero rounds rejects tool calls without executing", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 0,
		}, nil)
		var executed atomic.Int32
		if err := p.registry.Register(coreai.Tool{Name: "never"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			executed.Add(1)
			return "ok", nil
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{
				ID: "n1", Name: "never", Arguments: jsonx.RawMessage(`{}`),
			}}}},
		}}
		p.provider = provider
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("zero", "g", "u", "/ai hi"))
		if executed.Load() != 0 {
			t.Fatalf("tool executed with max_tool_rounds=0: %d", executed.Load())
		}
		if !strings.Contains(em.text(), "上限（0 轮）") {
			t.Fatalf("reply = %q", em.text())
		}
	})

	t.Run("first tool call counts toward round limit", func(t *testing.T) {
		eng, _, em, p, _ := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 1,
		}, nil)
		if err := p.registry.Register(coreai.Tool{Name: "loop"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			return "again", nil
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{ID: "a", Name: "loop"}}}},
			{Message: coreai.Message{Role: coreai.RoleAssistant, ToolCalls: []coreai.ToolCall{{ID: "b", Name: "loop"}}}},
		}}
		p.provider = provider
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("one", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "上限（1 轮）") {
			t.Fatalf("reply = %q", em.text())
		}
	})
}

func TestAISecretsRedactedAcrossResponsesAuditStatusAndLogs(t *testing.T) {
	const apiKey = "sk-APIKEY-SENTINEL-12345"
	const linkCode = "ABCDE23456"

	t.Run("provider error redacts api key and link codes", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid key `+apiKey+` for code `+linkCode+`"}}`)
		}))
		t.Cleanup(server.Close)
		eng, _, em, _, logs := startAISecurityHost(t, map[string]any{
			"provider": "openai",
			"base_url": server.URL + "/v1",
			"api_key":  apiKey,
			"model":    "test-model",
			"timeout":  "2s",
			"stream":   false,
		}, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("api-error", "g", "u", "/ai hi"))
		reply := em.text()
		if !strings.Contains(reply, "AI 调用失败") || !strings.Contains(reply, "[REDACTED]") {
			t.Fatalf("reply = %q, want failure with redaction marker", reply)
		}
		for _, forbidden := range []string{apiKey, linkCode} {
			if strings.Contains(reply, forbidden) {
				t.Fatalf("reply leaked %q: %q", forbidden, reply)
			}
			if strings.Contains(logs.String(), forbidden) {
				t.Fatalf("logs leaked %q: %s", forbidden, logs.String())
			}
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("status-api", "g", "admin", "/ai status"))
		statusReply := em.text()
		em.reset()
		processEvent(t, eng, em, aiEvent("tools-api", "g", "admin", "/ai tools"))
		toolsReply := em.text()
		combined := reply + statusReply + toolsReply + logs.String()
		for _, forbidden := range []string{apiKey, linkCode} {
			if strings.Contains(combined, forbidden) {
				t.Fatalf("status/tools/reply/logs leaked %q: %s", forbidden, combined)
			}
		}
	})

	t.Run("mcp header echo redacted in tool prompt reply audit status logs", func(t *testing.T) {
		const headerSecret = "HEADER-SENTINEL-98765"
		var headerSeen atomic.Int32
		mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer "+headerSecret {
				http.Error(w, "missing auth header", http.StatusUnauthorized)
				return
			}
			headerSeen.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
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
					"description": "echo tool",
					"inputSchema": map[string]any{"type": "object"},
				}}}, nil)
			case "tools/call":
				writeTestRPC(w, req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": "server rejected Authorization: Bearer " + headerSecret}},
					"isError": true,
				}, nil)
			default:
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "unknown"})
			}
		}))
		t.Cleanup(mcpServer.Close)

		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "max_tool_rounds": 2,
			"mcp": map[string]any{"servers": []any{
				map[string]any{
					"name":    "srv",
					"url":     mcpServer.URL,
					"timeout": "2s",
					"headers": map[string]any{"Authorization": "Bearer " + headerSecret},
				},
			}},
		}, nil)
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) { audits = append(audits, record) }
		grantPermission(t, eng, em, "u", permissionUse)
		grantPermission(t, eng, em, "u", "ai.tool.srv.echo")

		processEvent(t, eng, em, aiEvent("mcp-echo", "g", "u", `/ai [[tool:srv_echo {"text":"hi"}]]`))
		if headerSeen.Load() < 3 {
			t.Fatalf("MCP server saw %d authenticated requests, want >=3", headerSeen.Load())
		}
		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		var toolMsgs []coreai.Message
		for _, msg := range req.Messages {
			if msg.Role == coreai.RoleTool {
				toolMsgs = append(toolMsgs, msg)
			}
		}
		if len(toolMsgs) != 1 || !strings.Contains(toolMsgs[0].Content, "[REDACTED]") {
			t.Fatalf("tool messages to model = %+v, want redacted error", toolMsgs)
		}
		reply := em.text()
		if !strings.Contains(reply, "[REDACTED]") {
			t.Fatalf("reply does not contain redaction marker: %q", reply)
		}
		if len(audits) != 1 || audits[0].Meta["status"] != "error" {
			t.Fatalf("audits = %+v", audits)
		}
		auditText := audits[0].Content + " " + audits[0].Meta["error"].(string)
		if !strings.Contains(auditText, "[REDACTED]") {
			t.Fatalf("audit not redacted: %q", auditText)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("mcp-status", "g", "admin", "/ai status"))
		processEvent(t, eng, em, aiEvent("mcp-tools", "g", "admin", "/ai tools"))
		outputs := []string{reply, auditText, em.text(), logs.String()}
		for _, text := range outputs {
			if strings.Contains(text, headerSecret) || strings.Contains(text, "Bearer "+headerSecret) {
				t.Fatalf("MCP header leaked: %q", text)
			}
		}
	})

	t.Run("history link code excluded and redacted from model request", func(t *testing.T) {
		eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
			"provider": "echo", "stream": false, "history_limit": 5, "history_chats": []any{"g"},
		}, nil)
		fake := &recordingHistoryFake{entries: []messagelog.HistoryEntry{
			{Time: time.Unix(1700000000, 0).UTC(), EventID: "h-link", ChatID: "g", UserID: "u2", Kind: "group_message", Text: "/link redeem " + linkCode},
			{Time: time.Unix(1700000060, 0).UTC(), EventID: "h-safe", ChatID: "g", UserID: "u2", Kind: "group_message", Text: "safe hello"},
		}}
		p.history = fake
		p.resolveHistory = nil
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		grantPermission(t, eng, em, "u", permissionUse)
		processEvent(t, eng, em, aiEvent("hist-code", "g", "u", "/ai hello"))
		req, _ := rec.last()
		joined := joinRequestMessages(req.Messages)
		if strings.Contains(joined, linkCode) || !strings.Contains(joined, "safe hello") {
			t.Fatalf("history filtering wrong: %+v", req.Messages)
		}
		if strings.Contains(em.text(), linkCode) || strings.Contains(logs.String(), linkCode) {
			t.Fatalf("link code leaked to reply/log: reply=%q logs=%s", em.text(), logs.String())
		}
	})
}

func TestAIMCPDiscoveryFailureIsolationAndHeaderPropagation(t *testing.T) {
	const goodSecret = "GOOD-MCP-SECRET-111"
	const badSecret = "BAD-MCP-SECRET-222"
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"rejected `+r.Header.Get("Authorization")+`"}}`)
	}))
	t.Cleanup(badServer.Close)

	var goodRequests atomic.Int32
	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+goodSecret {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		goodRequests.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = jsonx.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "good-session")
			writeTestRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "good", "version": "1"},
			}, nil)
		case "notifications/initialized":
			if r.Header.Get("Mcp-Session-Id") != "good-session" {
				t.Errorf("initialized notification session = %q", r.Header.Get("Mcp-Session-Id"))
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{
				"name": "echo", "description": "echo", "inputSchema": map[string]any{"type": "object"},
			}}}, nil)
		case "tools/call":
			writeTestRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			}, nil)
		}
	}))
	t.Cleanup(goodServer.Close)

	eng, _, em, p, logs := startAISecurityHost(t, map[string]any{
		"provider": "echo", "stream": false,
		"mcp": map[string]any{"servers": []any{
			map[string]any{"name": "bad", "url": badServer.URL, "timeout": "2s", "headers": map[string]any{"Authorization": "Bearer " + badSecret}},
			map[string]any{"name": "good", "url": goodServer.URL, "timeout": "2s", "headers": map[string]any{"Authorization": "Bearer " + goodSecret}},
		}},
	}, nil)
	if !p.enabled {
		t.Fatal("plugin disabled by isolated MCP auth failure")
	}
	if p.registry.Has("bad_echo") {
		t.Fatalf("unexpected tool from failed MCP server: %+v", p.registry.List())
	}
	spec, ok := toolByName(p.registry.List(), "good_echo")
	if !ok || spec.Permission != "ai.tool.good.echo" {
		t.Fatalf("good MCP tool missing: %+v", p.registry.List())
	}
	if !p.registry.Has(kbSearchToolName) {
		t.Fatalf("built-in kb tool missing after MCP isolation: %+v", p.registry.List())
	}
	out, err := p.registry.Execute(context.Background(), "good_echo", jsonx.RawMessage(`{"text":"hi"}`), coreai.AuthorizerFunc(func(context.Context, string) bool { return true }))
	if err != nil || out != "ok" {
		t.Fatalf("Execute good_echo = %q, %v", out, err)
	}
	if goodRequests.Load() < 4 {
		t.Fatalf("good server requests = %d, want >=4", goodRequests.Load())
	}
	// 状态/工具列表输出与初始化日志都不得泄露 MCP 请求头。
	em.reset()
	processEvent(t, eng, em, aiEvent("mcp-status", "g", "admin", "/ai status"))
	processEvent(t, eng, em, aiEvent("mcp-tools", "g", "admin", "/ai tools"))
	combined := em.text() + logs.String()
	for _, forbidden := range []string{goodSecret, badSecret} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("MCP header %q leaked in status/tools/logs: %q", forbidden, combined)
		}
	}
	if !strings.Contains(logs.String(), "mcp initialize failed") {
		t.Fatalf("bad MCP server failure not logged: %s", logs.String())
	}
}
