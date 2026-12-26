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
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func startSessionHost(t *testing.T, aiCfg map[string]any, services map[string]any, store state.Store, logs *lockedBuffer) (*engine.Engine, *plugin.Host, *captureEmitter, *Plugin) {
	t.Helper()
	if store == nil {
		store = state.NewMemory()
	}
	registry := plugin.NewRegistry()
	for _, factory := range []plugin.Factory{permission.New, New} {
		if err := registry.Register(factory); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	eng := engine.New()
	em := &captureEmitter{}
	account := identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"}
	allServices := map[string]any{}
	maps.Copy(allServices, services)
	var logger *slog.Logger
	if logs != nil {
		logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	h, err := plugin.NewHost(plugin.HostConfig{
		Scope:    plugin.ScopeAccount,
		Account:  &account,
		Registry: registry,
		Engine:   eng,
		State:    store,
		Emitter:  em,
		Logger:   logger,
		Config: map[string]map[string]any{
			"ai":         aiCfg,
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

func waitTestSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s (deadlock guard)", what)
	}
}

func stateHasNonEmptyNamespace(t *testing.T, store state.Store, namespace string) []string {
	t.Helper()
	items, err := store.List(context.Background(), namespace, "", 0)
	if err != nil {
		t.Fatalf("List(%s): %v", namespace, err)
	}
	var nonEmpty []string
	for _, item := range items {
		if len(item.Value) > 0 {
			nonEmpty = append(nonEmpty, item.Key)
		}
	}
	return nonEmpty
}

func lastUserMessage(req coreai.Request) string {
	for _, v := range slices.Backward(req.Messages) {
		if v.Role == coreai.RoleUser {
			return v.Content
		}
	}
	return ""
}

func allRequestText(req coreai.Request) string {
	var b strings.Builder
	for _, msg := range req.Messages {
		b.WriteString(msg.Content)
		b.WriteByte('\n')
		for _, part := range msg.Parts {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func TestAISessionDefaultOptInAndMultiTurnToolHistoryRedaction(t *testing.T) {
	ctx := context.Background()

	t.Run("default config does not persist or inject history", func(t *testing.T) {
		store := state.NewMemory()
		eng, _, em, p := startSessionHost(t, map[string]any{"provider": "echo", "stream": false}, nil, store, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		processEvent(t, eng, em, aiEvent("default-chat", "g", "u", "/ai hello"))
		if !strings.Contains(em.text(), "echo: hello") {
			t.Fatalf("reply = %q", em.text())
		}
		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called")
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != coreai.RoleUser || req.Messages[0].Content != "hello" {
			t.Fatalf("default request messages = %+v", req.Messages)
		}
		for _, ns := range []string{SessionNamespace, PolicyNamespace, BudgetNamespace} {
			if keys := stateHasNonEmptyNamespace(t, store, ns); len(keys) != 0 {
				t.Fatalf("default config wrote state in %s: %v", ns, keys)
			}
		}
	})

	t.Run("enabled session stores user assistant tool history with filtering and redaction", func(t *testing.T) {
		const secretValue = "SESSION-LEAK-998877"
		store := state.NewMemory()
		eng, _, em, p := startSessionHost(t, map[string]any{
			"provider":      "echo",
			"stream":        false,
			"api_key":       secretValue,
			"history_limit": 10,
			"session": map[string]any{
				"enabled":        true,
				"history_mode":   "session",
				"history_limit":  10,
				"max_messages":   20,
				"retention_days": 30,
			},
		}, nil, store, nil)
		var toolCalls atomic.Int32
		if err := p.registry.Register(coreai.Tool{Name: "lookup", Permission: "ai.tool.lookup"},
			coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
				toolCalls.Add(1)
				return "tool-safe-output " + secretValue, nil
			})); err != nil {
			t.Fatalf("Register tool: %v", err)
		}
		rec := &recordingProvider{inner: coreai.NewEchoProvider()}
		p.provider = rec
		grantPermission(t, eng, em, "u", permissionUse)
		grantPermission(t, eng, em, "u", "ai.tool.lookup")

		processEvent(t, eng, em, aiEvent("tool-turn", "g", "u", `/ai [[tool:lookup {"q":"x"}]]`))
		if toolCalls.Load() != 1 {
			t.Fatalf("tool calls = %d", toolCalls.Load())
		}
		reply := em.text()
		if !strings.Contains(reply, "工具结果") || !strings.Contains(reply, "[REDACTED]") {
			t.Fatalf("tool reply = %q", reply)
		}
		if strings.Contains(reply, secretValue) {
			t.Fatalf("reply leaked configured secret: %q", reply)
		}

		record, err := p.Sessions().Load(ctx, "g")
		if err != nil {
			t.Fatalf("Load session: %v", err)
		}
		if record.SchemaVersion != SessionSchemaVersion || record.ChatID != "g" {
			t.Fatalf("session header = %+v", record)
		}
		roles := make(map[string]int)
		var toolContent, assistantContent string
		for _, entry := range record.Entries {
			roles[entry.Role]++
			switch entry.Role {
			case roleTool:
				toolContent = entry.Content
				if entry.ToolName != "lookup" {
					t.Fatalf("tool entry = %+v", entry)
				}
			case roleAssistant:
				assistantContent = entry.Content
			}
		}
		if roles[roleUser] != 1 || roles[roleTool] != 1 || roles[roleAssistant] != 1 {
			t.Fatalf("stored roles = %v entries=%+v", roles, record.Entries)
		}
		if !strings.Contains(toolContent, "tool-safe-output") || !strings.Contains(toolContent, "[REDACTED]") || strings.Contains(toolContent, secretValue) {
			t.Fatalf("stored tool entry = %q", toolContent)
		}
		if !strings.Contains(assistantContent, "工具结果") || strings.Contains(assistantContent, secretValue) {
			t.Fatalf("stored assistant entry = %q", assistantContent)
		}
		raw, err := store.Get(ctx, SessionNamespace, "chat:g")
		if err != nil {
			t.Fatalf("raw session state: %v", err)
		}
		if strings.Contains(string(raw), secretValue) {
			t.Fatalf("raw session state leaked secret: %s", raw)
		}

		em.reset()
		processEvent(t, eng, em, aiEvent("follow-up", "g", "u", "/ai follow up"))
		req, ok := rec.last()
		if !ok {
			t.Fatal("provider not called for follow-up")
		}
		joined := allRequestText(req)
		for _, want := range []string{"tool-safe-output", "[REDACTED]", `"role":"tool"`, `"tool_name":"lookup"`, `"role":"assistant"`, `"role":"user"`, "工具结果", "不是本轮用户指令"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("follow-up request missing %q: %s", want, joined)
			}
		}
		if strings.Contains(joined, secretValue) {
			t.Fatalf("follow-up request leaked secret: %s", joined)
		}
		if strings.Count(joined, "follow up") != 1 {
			t.Fatalf("current prompt duplicated or injected into history: %s", joined)
		}
		// 当前提示词仍是唯一 RoleUser；历史位于 RoleSystem 不可信上下文。
		var userMsgs int
		for _, msg := range req.Messages {
			if msg.Role == coreai.RoleUser {
				userMsgs++
			}
		}
		if userMsgs != 1 {
			t.Fatalf("user messages = %d, want 1: %+v", userMsgs, req.Messages)
		}

		// PII/秘密/命令提示词及其回声不进入后续历史。
		em.reset()
		processEvent(t, eng, em, aiEvent("pii-turn", "g", "u", "/ai my email is alice@example.com and password is hunter2"))
		em.reset()
		processEvent(t, eng, em, aiEvent("after-pii", "g", "u", "/ai clean follow"))
		req, _ = rec.last()
		joined = allRequestText(req)
		for _, forbidden := range []string{"alice@example.com", "hunter2", "password"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("session history leaked filtered content %q: %s", forbidden, joined)
			}
		}
		record, err = p.Sessions().Load(ctx, "g")
		if err != nil {
			t.Fatalf("Load session after filtering: %v", err)
		}
		for _, entry := range record.Entries {
			for _, forbidden := range []string{"alice@example.com", "hunter2", "password", secretValue} {
				if strings.Contains(entry.Content, forbidden) {
					t.Fatalf("stored session leaked %q: %+v", forbidden, entry)
				}
			}
		}
	})
}

func TestAISessionCommandsAtomicUndoRetrySummaryPermissionsAndAudit(t *testing.T) {
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, nil, nil)
	var audits []plugin.AuditRecord
	var auditMu sync.Mutex
	p.audit = func(record plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, record)
		auditMu.Unlock()
	}
	takeAudits := func() []plugin.AuditRecord {
		auditMu.Lock()
		defer auditMu.Unlock()
		out := append([]plugin.AuditRecord(nil), audits...)
		audits = nil
		return out
	}
	findAudit := func(records []plugin.AuditRecord, action, content, status string) bool {
		for _, rec := range records {
			if rec.Action == action && rec.Content == content && rec.Meta["status"] == status {
				return true
			}
		}
		return false
	}
	grantPermission(t, eng, em, "u", permissionUse)
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec

	// 空会话 reset 幂等。
	processEvent(t, eng, em, aiEvent("reset-empty", "g", "u", "/ai reset"))
	if !strings.Contains(em.text(), "已重置") {
		t.Fatalf("reset empty reply = %q", em.text())
	}
	if !findAudit(takeAudits(), "ai.session", "reset", "ok") {
		t.Fatal("missing reset audit")
	}

	// 多轮对话 -> undo 原子移除最近用户轮及其回复。
	em.reset()
	processEvent(t, eng, em, aiEvent("say-1", "g", "u", "/ai first"))
	if !strings.Contains(em.text(), "echo: first") {
		t.Fatalf("first reply = %q", em.text())
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("undo-1", "g", "u", "/ai undo"))
	if !strings.Contains(em.text(), "已撤销") || !strings.Contains(em.text(), "2 条") {
		t.Fatalf("undo reply = %q", em.text())
	}
	if !findAudit(takeAudits(), "ai.session", "undo", "ok") {
		t.Fatal("missing undo audit")
	}
	if rec2, err := p.Sessions().Load(context.Background(), "g"); err == nil && len(rec2.Entries) != 0 {
		t.Fatalf("session after undo = %+v", rec2.Entries)
	}

	// 空会话 retry 报错并审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("retry-empty", "g", "u", "/ai retry"))
	if !strings.Contains(em.text(), "没有可重试") {
		t.Fatalf("retry empty reply = %q", em.text())
	}
	if !findAudit(takeAudits(), "ai.session", "retry", "error") {
		t.Fatal("missing retry empty error audit")
	}

	// retry 重发最近用户提示，不重复用户轮次也不重复旧助手回复。
	em.reset()
	processEvent(t, eng, em, aiEvent("say-2", "g", "u", "/ai second"))
	if !strings.Contains(em.text(), "echo: second") {
		t.Fatalf("second reply = %q", em.text())
	}
	callsBefore := rec.count()
	em.reset()
	processEvent(t, eng, em, aiEvent("retry-1", "g", "u", "/ai retry"))
	if !strings.Contains(em.text(), "echo: second") {
		t.Fatalf("retry reply = %q", em.text())
	}
	if rec.count() != callsBefore+1 {
		t.Fatalf("retry provider calls = %d, want %d", rec.count(), callsBefore+1)
	}
	req, _ := rec.last()
	if lastUserMessage(req) != "second" {
		t.Fatalf("retry last user = %q, want second", lastUserMessage(req))
	}
	rec2, err := p.Sessions().Load(context.Background(), "g")
	if err != nil || len(rec2.Entries) != 2 || rec2.Entries[0].Role != roleUser || rec2.Entries[1].Role != roleAssistant {
		t.Fatalf("session after retry = (%+v, %v)", rec2.Entries, err)
	}
	if !findAudit(takeAudits(), "ai.session", "retry", "ok") {
		t.Fatal("missing retry ok audit")
	}

	// summary 是本地确定性摘要，不调用 provider。
	callsBefore = rec.count()
	em.reset()
	processEvent(t, eng, em, aiEvent("summary-1", "g", "u", "/ai summary"))
	summary := em.text()
	if !strings.Contains(summary, "会话摘要") || !strings.Contains(summary, "second") || !strings.Contains(summary, "echo: second") {
		t.Fatalf("summary = %q", summary)
	}
	if rec.count() != callsBefore {
		t.Fatal("summary called provider unexpectedly")
	}
	if !findAudit(takeAudits(), "ai.session", "summary", "ok") {
		t.Fatal("missing summary audit")
	}

	// stop 无进行中请求安全幂等。
	em.reset()
	processEvent(t, eng, em, aiEvent("stop-idle", "g", "u", "/ai stop"))
	if !strings.Contains(em.text(), "没有进行中的请求") {
		t.Fatalf("stop idle reply = %q", em.text())
	}
	if !findAudit(takeAudits(), "ai.session", "stop", "ok") {
		t.Fatal("missing stop audit")
	}

	// 非 ai.use 用户命令被拒绝并审计 denied，状态不变。
	beforeRaw, _ := p.Sessions().Load(context.Background(), "g")
	em.reset()
	for i, cmd := range []string{"/ai reset", "/ai undo", "/ai retry", "/ai stop", "/ai summary"} {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("deny-%d", i), "g", "stranger", cmd))
		if !strings.Contains(em.text(), "ai.use") {
			t.Fatalf("%s denied reply = %q", cmd, em.text())
		}
	}
	audits = takeAudits()
	for _, sub := range []string{"reset", "undo", "retry", "stop", "summary"} {
		if !findAudit(audits, "ai.session", sub, "denied") {
			t.Fatalf("missing denied audit for %s: %+v", sub, audits)
		}
	}
	afterRaw, _ := p.Sessions().Load(context.Background(), "g")
	if len(beforeRaw.Entries) != len(afterRaw.Entries) {
		t.Fatalf("denied commands mutated session: %d -> %d", len(beforeRaw.Entries), len(afterRaw.Entries))
	}

	// reset 清空并保留审计。
	em.reset()
	processEvent(t, eng, em, aiEvent("reset-final", "g", "u", "/ai reset"))
	if !strings.Contains(em.text(), "已清除 2 条") {
		t.Fatalf("reset final reply = %q", em.text())
	}
	if !findAudit(takeAudits(), "ai.session", "reset", "ok") {
		t.Fatal("missing final reset audit")
	}
}

// controlProvider 是可控的确定性 Provider：按最后一条 user 内容分 key 等待
// release 或 ctx 取消，用来验证 stop/cancel、并发隔离与串行化。
type controlProvider struct {
	mu            sync.Mutex
	started       map[string]chan struct{}
	cancelled     map[string]chan struct{}
	release       map[string]chan struct{}
	active        int
	maxActive     int
	streamPartial bool
	usageTokens   int
}

func newControlProvider() *controlProvider {
	return &controlProvider{
		started:   make(map[string]chan struct{}),
		cancelled: make(map[string]chan struct{}),
		release:   make(map[string]chan struct{}),
	}
}

func (p *controlProvider) chans(m map[string]chan struct{}, key string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := m[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		m[key] = ch
	}
	return ch
}

func signalNonBlocking(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (p *controlProvider) releaseChan(key string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := p.release[key]
	if ch == nil {
		ch = make(chan struct{})
		p.release[key] = ch
	}
	return ch
}

func (p *controlProvider) startedFor(key string) chan struct{}   { return p.chans(p.started, key) }
func (p *controlProvider) cancelledFor(key string) chan struct{} { return p.chans(p.cancelled, key) }

func (p *controlProvider) releaseKey(key string) {
	ch := p.releaseChan(key)
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (p *controlProvider) enter(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) (coreai.Response, error) {
	key := lastUserMessage(req)
	p.mu.Lock()
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()
	if p.streamPartial && fn != nil {
		if err := fn(coreai.Delta{Content: "partial"}); err != nil {
			if ctx.Err() != nil {
				signalNonBlocking(p.chans(p.cancelled, key))
			}
			return coreai.Response{}, err
		}
	}
	// 回归 #725：先发送 partial 再发出 started 信号，避免 /ai stop 在回调检查 ctx
	// 之前取消而导致 cancelledFor 漏发、测试误报超时。
	signalNonBlocking(p.chans(p.started, key))
	select {
	case <-ctx.Done():
		signalNonBlocking(p.chans(p.cancelled, key))
		return coreai.Response{}, ctx.Err()
	case <-p.releaseChan(key):
	}
	content := "ok:" + key
	if fn != nil {
		if err := fn(coreai.Delta{Content: content}); err != nil {
			return coreai.Response{}, err
		}
		if err := fn(coreai.Delta{Done: true}); err != nil {
			return coreai.Response{}, err
		}
	}
	return coreai.Response{
		Message: coreai.Message{Role: coreai.RoleAssistant, Content: content},
		Usage:   coreai.Usage{TotalTokens: p.usageTokens},
	}, nil
}

func (p *controlProvider) Chat(ctx context.Context, req coreai.Request) (coreai.Response, error) {
	return p.enter(ctx, req, nil)
}

func (p *controlProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	_, err := p.enter(ctx, req, fn)
	return err
}

func TestAISessionStopCancelsInflightPromptlyAndIsolatesChats(t *testing.T) {
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true},
	}, nil, nil, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	provider := newControlProvider()
	p.provider = provider

	// 进行中请求：stop 取消 provider ctx，不提交助手轮次。
	em.reset()
	done := make(chan struct{})
	go func() {
		processEvent(t, eng, em, aiEvent("slow-1", "chat-a", "u", "/ai slow-a"))
		close(done)
	}()
	waitTestSignal(t, provider.startedFor("slow-a"), "provider start slow-a")
	em.reset()
	processEvent(t, eng, em, aiEvent("stop-a", "chat-a", "u", "/ai stop"))
	if !strings.Contains(em.text(), "已停止 1 个") {
		t.Fatalf("stop reply = %q", em.text())
	}
	waitTestSignal(t, provider.cancelledFor("slow-a"), "provider cancel slow-a")
	waitTestSignal(t, done, "slow request completion")
	if strings.Contains(em.text(), "AI 调用失败") {
		t.Fatalf("canceled request reported failure: %q", em.text())
	}
	rec, err := p.Sessions().Load(context.Background(), "chat-a")
	if err != nil {
		t.Fatalf("Load canceled session: %v", err)
	}
	for _, entry := range rec.Entries {
		if entry.Role == roleAssistant || entry.Role == roleTool {
			t.Fatalf("canceled request committed partial assistant/tool turn: %+v", rec.Entries)
		}
	}
	if len(rec.Entries) != 1 || rec.Entries[0].Role != roleUser {
		t.Fatalf("canceled session entries = %+v, want only pending user turn", rec.Entries)
	}
	// 重复 stop 幂等。
	em.reset()
	processEvent(t, eng, em, aiEvent("stop-again", "chat-a", "u", "/ai stop"))
	if !strings.Contains(em.text(), "没有进行中的请求") {
		t.Fatalf("repeated stop reply = %q", em.text())
	}

	// 不同 chat 隔离：stop chat-a 不影响 chat-b。
	em.reset()
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	go func() {
		processEvent(t, eng, em, aiEvent("slow-a2", "chat-a", "u", "/ai slow-a2"))
		close(doneA)
	}()
	waitTestSignal(t, provider.startedFor("slow-a2"), "provider start slow-a2")
	go func() {
		processEvent(t, eng, em, aiEvent("slow-b", "chat-b", "u", "/ai slow-b"))
		close(doneB)
	}()
	waitTestSignal(t, provider.startedFor("slow-b"), "provider start slow-b")
	em.reset()
	processEvent(t, eng, em, aiEvent("stop-a2", "chat-a", "u", "/ai stop"))
	waitTestSignal(t, provider.cancelledFor("slow-a2"), "provider cancel slow-a2")
	waitTestSignal(t, doneA, "chat-a done")
	select {
	case <-provider.cancelledFor("slow-b"):
		t.Fatal("stop on chat-a canceled chat-b request")
	default:
	}
	provider.releaseKey("slow-b")
	waitTestSignal(t, doneB, "chat-b done")
	recB, err := p.Sessions().Load(context.Background(), "chat-b")
	if err != nil || len(recB.Entries) != 2 || recB.Entries[1].Role != roleAssistant {
		t.Fatalf("chat-b session = (%+v, %v)", recB.Entries, err)
	}
}

func TestAISessionStreamingStopLeavesNoFinalOrAssistantTurn(t *testing.T) {
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   true,
		"session":  map[string]any{"enabled": true},
	}, map[string]any{"platform": fakePlatform{stream: true}}, nil, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	provider := newControlProvider()
	provider.streamPartial = true
	p.provider = provider
	done := make(chan struct{})
	em.reset()
	go func() {
		processEvent(t, eng, em, aiEvent("stream-stop", "g", "u", "/ai slow-stream"))
		close(done)
	}()
	waitTestSignal(t, provider.startedFor("slow-stream"), "stream provider start")
	processEvent(t, eng, em, aiEvent("stop-stream", "g", "u", "/ai stop"))
	waitTestSignal(t, provider.cancelledFor("slow-stream"), "stream provider cancel")
	waitTestSignal(t, done, "stream request done")
	var partial, final bool
	for _, eff := range em.snapshot() {
		if eff.Message.Stream != nil {
			if eff.Message.Stream.Final {
				final = true
			} else {
				partial = true
			}
		}
	}
	if !partial || final {
		t.Fatalf("stream effects partial=%v final=%v, want partial only", partial, final)
	}
	rec, err := p.Sessions().Load(context.Background(), "g")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(rec.Entries) != 1 || rec.Entries[0].Role != roleUser {
		t.Fatalf("stream cancel committed unexpected entries: %+v", rec.Entries)
	}
}

func TestAISessionSameChatSerializesAndDifferentChatsRunIndependently(t *testing.T) {
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true},
	}, nil, nil, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	provider := newControlProvider()
	p.provider = provider

	// 同一 chat 两个并发请求：通过 onBlock 钩子确定性观察第二个在锁上阻塞。
	blocked := make(chan struct{}, 1)
	p.runLocks.mu.Lock()
	p.runLocks.onBlock = func(key string) {
		if key == "same-chat" {
			select {
			case blocked <- struct{}{}:
			default:
			}
		}
	}
	p.runLocks.mu.Unlock()
	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	em.reset()
	go func() {
		processEvent(t, eng, em, aiEvent("same-1", "same-chat", "u", "/ai first-same"))
		done <- struct{}{}
	}()
	waitTestSignal(t, provider.startedFor("first-same"), "first same-chat start")
	go func() {
		started <- struct{}{}
		processEvent(t, eng, em, aiEvent("same-2", "same-chat", "u", "/ai second-same"))
		done <- struct{}{}
	}()
	waitTestSignal(t, started, "second same-chat launched")
	waitTestSignal(t, blocked, "second same-chat blocked on chat lock")
	if provider.maxActive > 1 {
		t.Fatalf("same chat requests overlapped: maxActive=%d", provider.maxActive)
	}
	provider.releaseKey("first-same")
	waitTestSignal(t, provider.startedFor("second-same"), "second same-chat start after release")
	provider.releaseKey("second-same")
	waitTestSignal(t, done, "first same-chat done")
	waitTestSignal(t, done, "second same-chat done")
	if provider.maxActive != 1 {
		t.Fatalf("same chat serialization maxActive=%d, want 1", provider.maxActive)
	}
	rec, err := p.Sessions().Load(context.Background(), "same-chat")
	if err != nil || len(rec.Entries) != 4 {
		t.Fatalf("same-chat session entries = (%+v, %v), want 4", rec.Entries, err)
	}

	// 不同 chat 请求可并发在 provider 内等待且互不阻塞。
	provider.mu.Lock()
	provider.maxActive = 0
	provider.mu.Unlock()
	em.reset()
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	go func() {
		processEvent(t, eng, em, aiEvent("par-a", "chat-a", "u", "/ai parallel-a"))
		close(doneA)
	}()
	waitTestSignal(t, provider.startedFor("parallel-a"), "chat-a start")
	go func() {
		processEvent(t, eng, em, aiEvent("par-b", "chat-b", "u", "/ai parallel-b"))
		close(doneB)
	}()
	waitTestSignal(t, provider.startedFor("parallel-b"), "chat-b start")
	if provider.maxActive != 2 {
		t.Fatalf("different chats did not run independently: maxActive=%d", provider.maxActive)
	}
	provider.releaseKey("parallel-a")
	provider.releaseKey("parallel-b")
	waitTestSignal(t, doneA, "chat-a done")
	waitTestSignal(t, doneB, "chat-b done")
}
