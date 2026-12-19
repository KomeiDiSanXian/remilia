package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// faultStore 按 namespace 注入读写错误，模拟 state 后端故障。
type faultStore struct {
	state.Store
	mu       sync.Mutex
	readErr  map[string]error
	writeErr map[string]error
}

func newFaultStore(inner state.Store) *faultStore {
	return &faultStore{Store: inner, readErr: map[string]error{}, writeErr: map[string]error{}}
}

func (s *faultStore) setWriteError(ns string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.writeErr, ns)
	} else {
		s.writeErr[ns] = err
	}
}

func (s *faultStore) setReadError(ns string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.readErr, ns)
	} else {
		s.readErr[ns] = err
	}
}

func (s *faultStore) errFor(table map[string]error, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return table[ns]
}

func (s *faultStore) Get(ctx context.Context, ns, key string) ([]byte, error) {
	if err := s.errFor(s.readErr, ns); err != nil {
		return nil, err
	}
	return s.Store.Get(ctx, ns, key)
}

func (s *faultStore) List(ctx context.Context, ns, prefix string, limit int) ([]state.KV, error) {
	if err := s.errFor(s.readErr, ns); err != nil {
		return nil, err
	}
	return s.Store.List(ctx, ns, prefix, limit)
}

func (s *faultStore) Put(ctx context.Context, ns, key string, value []byte, opts ...state.Opt) error {
	if err := s.errFor(s.writeErr, ns); err != nil {
		return err
	}
	return s.Store.Put(ctx, ns, key, value, opts...)
}

func (s *faultStore) CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error) {
	if err := s.errFor(s.writeErr, ns); err != nil {
		return false, err
	}
	return s.Store.CAS(ctx, ns, key, old, new)
}

func (s *faultStore) Delete(ctx context.Context, ns, key string) error {
	if err := s.errFor(s.writeErr, ns); err != nil {
		return err
	}
	return s.Store.Delete(ctx, ns, key)
}

func (s *faultStore) DeleteIf(ctx context.Context, ns, key string, old []byte) (bool, error) {
	if err := s.errFor(s.writeErr, ns); err != nil {
		return false, err
	}
	return state.DeleteIf(ctx, s.Store, ns, key, old)
}

func TestAISessionCorruptPolicyBudgetRecordsIsolatedAndRecovered(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, store, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec

	// 注入损坏与会话版本不兼容记录。
	corruptRaw := []byte("{broken-json")
	incompatRaw := []byte(`{"schema_version":99,"chat_id":"incompat-chat"}`)
	if err := store.Put(ctx, SessionNamespace, "chat:corrupt-chat", corruptRaw); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, SessionNamespace, "chat:incompat-chat", incompatRaw); err != nil {
		t.Fatal(err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("corrupt-chat", "corrupt-chat", "u", "/ai hello"))
	if !strings.Contains(em.text(), "echo: hello") {
		t.Fatalf("chat with corrupt session reply = %q", em.text())
	}
	// 损坏记录必须保留原始字节并被 typed error 拒绝，不能重置/覆盖（#649）。
	if _, err := p.Sessions().Load(ctx, "corrupt-chat"); !errors.Is(err, ErrSessionCorrupt) {
		t.Fatalf("corrupt session Load err = %v, want ErrSessionCorrupt", err)
	}
	if raw, err := store.Get(ctx, SessionNamespace, "chat:corrupt-chat"); err != nil || string(raw) != string(corruptRaw) {
		t.Fatalf("corrupt session overwritten = (%q, %v), want preserved", raw, err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("incompat-chat", "incompat-chat", "u", "/ai hello"))
	if !strings.Contains(em.text(), "echo: hello") {
		t.Fatalf("chat with incompatible session reply = %q", em.text())
	}
	if _, err := p.Sessions().Load(ctx, "incompat-chat"); !errors.Is(err, ErrSessionIncompatible) {
		t.Fatalf("incompatible session Load err = %v, want ErrSessionIncompatible", err)
	}
	if raw, err := store.Get(ctx, SessionNamespace, "chat:incompat-chat"); err != nil || string(raw) != string(incompatRaw) {
		t.Fatalf("incompatible session overwritten = (%q, %v), want preserved", raw, err)
	}
	stats := p.PluginStats()
	if stats.Metrics["session_corrupt_records"] < 1 {
		t.Fatalf("session_corrupt_records metric = %v", stats.Metrics["session_corrupt_records"])
	}

	// 损坏策略记录：健康聊天安全降级默认策略，策略 reset 可清理。
	if err := store.Put(ctx, PolicyNamespace, "chat:policy-bad", []byte("{bad-policy")); err != nil {
		t.Fatal(err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-bad-chat", "policy-bad", "u", "/ai hi"))
	if !strings.Contains(em.text(), "echo: hi") {
		t.Fatalf("chat with corrupt policy reply = %q", em.text())
	}
	stats = p.PluginStats()
	if stats.Metrics["session_corrupt_policies"] < 1 {
		t.Fatalf("session_corrupt_policies metric = %v", stats.Metrics["session_corrupt_policies"])
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-bad-reset", "policy-bad", "admin", "/ai policy reset"))
	if !strings.Contains(em.text(), "恢复全局默认") {
		t.Fatalf("policy reset corrupt reply = %q", em.text())
	}
	if _, found, err := p.Policies().Get(ctx, "policy-bad"); err != nil || found {
		t.Fatalf("corrupt policy still present after reset: found=%v err=%v", found, err)
	}

	// 损坏预算记录：请求被明确拒绝（fail closed），其他 chat 不受影响，reset-usage 恢复。
	processEvent(t, eng, em, aiEvent("budget-policy-enable", "budget-bad", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("budget-policy-set", "budget-bad", "admin", "/ai policy budget 100"))
	if err := store.Put(ctx, BudgetNamespace, "chat:budget-bad:state", []byte("{bad-budget")); err != nil {
		t.Fatal(err)
	}
	callsBefore := rec.count()
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-bad-chat", "budget-bad", "u", "/ai hi"))
	if !strings.Contains(em.text(), "预算状态损坏") {
		t.Fatalf("corrupt budget reply = %q", em.text())
	}
	if rec.count() != callsBefore {
		t.Fatal("provider called despite corrupt budget state")
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-good-chat", "budget-good", "u", "/ai hi"))
	if !strings.Contains(em.text(), "echo: hi") {
		t.Fatalf("unrelated chat broken by corrupt budget: %q", em.text())
	}
	stats = p.PluginStats()
	if stats.Metrics["session_corrupt_budgets"] < 1 {
		t.Fatalf("session_corrupt_budgets metric = %v", stats.Metrics["session_corrupt_budgets"])
	}
	processEvent(t, eng, em, aiEvent("budget-reset-usage", "budget-bad", "admin", "/ai policy reset-usage"))
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-bad-recovered", "budget-bad", "u", "/ai hi"))
	if !strings.Contains(em.text(), "echo: hi") {
		t.Fatalf("budget chat not recovered after reset-usage: %q", em.text())
	}
}

func TestAISessionStorageErrorsDegradeBoundedNoSecretAndStatePreserved(t *testing.T) {
	const storeSecret = "STORE-ERROR-SECRET-434"
	store := newFaultStore(state.NewMemory())
	logs := &lockedBuffer{}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"api_key":  storeSecret,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, store, logs)
	p.now = func() time.Time { return now }
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
	p.audit = func(record plugin.AuditRecord) {
		auditMu.Lock()
		audits = append(audits, record)
		auditMu.Unlock()
	}
	grantPermission(t, eng, em, "u", permissionUse)
	rec := &recordingProvider{inner: coreai.NewEchoProvider()}
	p.provider = rec

	// 先建立一条良好会话记录，随后写失败必须保持原始字节不变。
	processEvent(t, eng, em, aiEvent("seed", "g", "u", "/ai seed"))
	rawBefore, err := store.Store.Get(context.Background(), SessionNamespace, "chat:g")
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
	store.setWriteError(SessionNamespace, errors.New("disk write failed: "+storeSecret))

	for i := range 5 {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("degraded-%d", i), "g", "u", "/ai degraded prompt"))
		if !strings.Contains(em.text(), "echo: degraded prompt") {
			t.Fatalf("degraded request %d reply = %q", i, em.text())
		}
	}
	rawAfter, err := store.Store.Get(context.Background(), SessionNamespace, "chat:g")
	if err != nil {
		t.Fatalf("session after degraded writes: %v", err)
	}
	if !bytes.Equal(rawBefore, rawAfter) {
		t.Fatalf("storage failure corrupted session state:\nbefore=%s\nafter=%s", rawBefore, rawAfter)
	}
	logText := logs.String()
	if strings.Contains(logText, storeSecret) || strings.Contains(logText, "degraded prompt") {
		t.Fatalf("storage failure log leaked secret/prompt: %s", logText)
	}
	if got := strings.Count(logText, "session storage unavailable"); got != 1 {
		t.Fatalf("bounded session storage log count = %d, want 1 within window: %s", got, logText)
	}
	stats := p.PluginStats()
	if stats.Metrics["session_storage_errors"] < 5 {
		t.Fatalf("session_storage_errors = %v, want >=5", stats.Metrics["session_storage_errors"])
	}
	// 窗口推进后允许再记录一次，但仍有界且不含秘密。
	now = now.Add(2 * time.Minute)
	em.reset()
	processEvent(t, eng, em, aiEvent("degraded-next-window", "g", "u", "/ai degraded prompt"))
	if got := strings.Count(logs.String(), "session storage unavailable"); got != 2 {
		t.Fatalf("bounded log count after new window = %d, want 2", got)
	}

	// 策略写失败：返回安全错误、审计不含密钥、策略未落地。
	store.setWriteError(PolicyNamespace, errors.New("policy write failed "+storeSecret))
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-fail", "policy-fail-chat", "admin", "/ai policy enable"))
	if strings.Contains(em.text(), storeSecret) || !strings.Contains(em.text(), "策略存储暂时不可用") {
		t.Fatalf("policy storage failure reply = %q", em.text())
	}
	if _, found, _ := p.Policies().Get(context.Background(), "policy-fail-chat"); found {
		t.Fatal("policy stored despite write failure")
	}
	auditMu.Lock()
	var policyAudit *plugin.AuditRecord
	for i := range audits {
		if audits[i].Action == "ai.policy" && audits[i].ChatID == "policy-fail-chat" {
			rec := audits[i]
			policyAudit = &rec
		}
	}
	auditMu.Unlock()
	if policyAudit == nil || policyAudit.Meta["status"] != "error" || policyAudit.Meta["error"] != "storage_unavailable" {
		t.Fatalf("policy failure audit = %+v", policyAudit)
	}
	for k, v := range policyAudit.Meta {
		if strings.Contains(fmt.Sprint(k), storeSecret) || strings.Contains(fmt.Sprint(v), storeSecret) {
			t.Fatalf("policy audit leaked secret: %+v", policyAudit.Meta)
		}
	}
	store.setWriteError(PolicyNamespace, nil)

	// 预算存储失败：请求被拒绝且不调用 provider，错误/日志不含密钥。
	processEvent(t, eng, em, aiEvent("budget-policy-enable", "budget-fail", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("budget-policy-set", "budget-fail", "admin", "/ai policy budget 100"))
	store.setWriteError(BudgetNamespace, errors.New("budget write failed "+storeSecret))
	callsBefore := rec.count()
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-fail-chat", "budget-fail", "u", "/ai budget blocked"))
	if strings.Contains(em.text(), storeSecret) || !strings.Contains(em.text(), "预算存储暂时不可用") {
		t.Fatalf("budget storage failure reply = %q", em.text())
	}
	if rec.count() != callsBefore {
		t.Fatal("provider called despite budget storage failure")
	}
	if strings.Contains(logs.String(), storeSecret) {
		t.Fatalf("logs leaked storage secret: %s", logs.String())
	}
	store.setWriteError(BudgetNamespace, nil)

	// 会话读取失败（存储不可用或损坏）降级为无历史且不阻断回复。
	beforeLogs := strings.Count(logs.String(), "session storage unavailable")
	store.setReadError(SessionNamespace, errors.New("read failed "+storeSecret))
	em.reset()
	processEvent(t, eng, em, aiEvent("read-fail-chat", "read-fail", "u", "/ai read failure"))
	if !strings.Contains(em.text(), "echo: read failure") {
		t.Fatalf("read failure chat reply = %q", em.text())
	}
	if strings.Contains(logs.String(), storeSecret) {
		t.Fatalf("read failure log leaked secret: %s", logs.String())
	}
	_ = beforeLogs
	store.setReadError(SessionNamespace, nil)
}

type toolThenHangProvider struct {
	mu           sync.Mutex
	calls        int
	toolName     string
	secondStart  chan struct{}
	cancelSignal chan struct{}
	onceStart    sync.Once
	onceCancel   sync.Once
}

func newToolThenHangProvider(toolName string) *toolThenHangProvider {
	return &toolThenHangProvider{
		toolName:     toolName,
		secondStart:  make(chan struct{}),
		cancelSignal: make(chan struct{}),
	}
}

func (p *toolThenHangProvider) Chat(ctx context.Context, req coreai.Request) (coreai.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call == 1 {
		return coreai.Response{Message: coreai.Message{
			Role: coreai.RoleAssistant,
			ToolCalls: []coreai.ToolCall{{
				ID: "call-1", Name: p.toolName, Arguments: jsonx.RawMessage(`{}`),
			}},
		}}, nil
	}
	p.onceStart.Do(func() { close(p.secondStart) })
	<-ctx.Done()
	p.onceCancel.Do(func() { close(p.cancelSignal) })
	return coreai.Response{}, ctx.Err()
}

func (p *toolThenHangProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return err
	}
	if len(resp.Message.ToolCalls) > 0 {
		if err := fn(coreai.Delta{ToolCalls: resp.Message.ToolCalls, Done: true}); err != nil {
			return err
		}
		return nil
	}
	if err := fn(coreai.Delta{Content: resp.Message.Content, Done: true}); err != nil {
		return err
	}
	return nil
}

func TestAISessionCrashMidToolTurnRestartAndRetryNoDuplicateAssistant(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	eng, h, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, store, nil)
	var toolCalls int
	var toolMu sync.Mutex
	if err := p.registry.Register(coreai.Tool{Name: "slow_tool", Permission: "ai.tool.slow"},
		coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			toolMu.Lock()
			toolCalls++
			toolMu.Unlock()
			return "tool-partial-result", nil
		})); err != nil {
		t.Fatal(err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.slow")
	hanging := newToolThenHangProvider("slow_tool")
	p.provider = hanging
	done := make(chan struct{})
	go func() {
		processEvent(t, eng, em, aiEvent("mid-turn", "g", "u", "/ai trigger tool"))
		close(done)
	}()
	waitTestSignal(t, hanging.secondStart, "second provider round started")
	// 崩溃前（工具已执行但最终回复未返回）只持久化用户轮，不提交部分工具/助手轮。
	partial, err := p.Sessions().Load(ctx, "g")
	if err != nil {
		t.Fatalf("Load mid-turn: %v", err)
	}
	if len(partial.Entries) != 1 || partial.Entries[0].Role != roleUser || partial.Entries[0].Content != "trigger tool" {
		t.Fatalf("mid-turn persisted entries = %+v, want only user", partial.Entries)
	}
	toolMu.Lock()
	if toolCalls != 1 {
		t.Fatalf("tool calls mid-turn = %d, want 1", toolCalls)
	}
	toolMu.Unlock()

	// 停止旧 Host（即将旧插件视为崩溃退出），进行中请求被取消且不提交部分轮次。
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop host: %v", err)
	}
	waitTestSignal(t, hanging.cancelSignal, "hanging provider cancel on host stop")
	waitTestSignal(t, done, "mid-turn handler exit")
	afterStop, err := p.Sessions().Load(ctx, "g")
	if err != nil || len(afterStop.Entries) != 1 || afterStop.Entries[0].Role != roleUser {
		t.Fatalf("entries after crash/stop = (%+v, %v), want only user", afterStop.Entries, err)
	}

	// 重启后共享 state：/ai retry 使用最后用户消息完成回复，不重复用户轮或助手轮。
	eng2, _, em2, p2 := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, store, nil)
	grantPermission(t, eng2, em2, "u", permissionUse)
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("retry-after-crash", "g", "u", "/ai retry"))
	if !strings.Contains(em2.text(), "echo: trigger tool") {
		t.Fatalf("retry after restart reply = %q", em2.text())
	}
	final, err := p2.Sessions().Load(ctx, "g")
	if err != nil || len(final.Entries) != 2 || final.Entries[0].Role != roleUser || final.Entries[1].Role != roleAssistant {
		t.Fatalf("session after retry = (%+v, %v), want user+assistant", final.Entries, err)
	}
	if strings.Count(final.Entries[0].Content, "trigger tool") != 1 {
		t.Fatalf("user turn duplicated: %+v", final.Entries)
	}
}

func TestAISessionRetryProviderFailureRefundsBudgetAndLeavesRetryableUser(t *testing.T) {
	ctx := context.Background()
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, nil, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("retry-budget-enable", "g", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("retry-budget-set", "g", "admin", "/ai policy budget 100"))
	p.provider = &scriptedProvider{errs: []error{errors.New("provider down")}}
	em.reset()
	processEvent(t, eng, em, aiEvent("retry-fail", "g", "u", "/ai retryable prompt"))
	if !strings.Contains(em.text(), "AI 调用失败") {
		t.Fatalf("provider failure reply = %q", em.text())
	}
	usage, err := p.Usage(ctx, "g")
	if err != nil || usage.TokensUsed != 0 || usage.PendingCount != 0 {
		t.Fatalf("failed request did not refund budget reservation: (%+v, %v)", usage, err)
	}
	rec, err := p.Sessions().Load(ctx, "g")
	if err != nil || len(rec.Entries) != 1 || rec.Entries[0].Role != roleUser {
		t.Fatalf("failed request session = (%+v, %v), want only user prompt", rec.Entries, err)
	}
	// 换用可用 provider 后 /ai retry 成功且不重复用户轮。
	p.provider = &recordingProvider{inner: coreai.NewEchoProvider()}
	em.reset()
	processEvent(t, eng, em, aiEvent("retry-ok", "g", "u", "/ai retry"))
	if !strings.Contains(em.text(), "echo: retryable prompt") {
		t.Fatalf("retry reply = %q", em.text())
	}
	rec, _ = p.Sessions().Load(ctx, "g")
	if len(rec.Entries) != 2 || rec.Entries[0].Role != roleUser || rec.Entries[1].Role != roleAssistant {
		t.Fatalf("session after retry success = %+v", rec.Entries)
	}
	usage, _ = p.Usage(ctx, "g")
	if usage.TokensUsed <= 0 || usage.PendingCount != 0 || usage.TokensUsed > 100 {
		t.Fatalf("usage after retry success = %+v, want charged within budget", usage)
	}
}

func TestAISessionRetryBudgetDeniedPreservesExistingAssistant(t *testing.T) {
	ctx := context.Background()
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10},
	}, nil, nil, nil)
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("rb-enable", "g", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("rb-history", "g", "admin", "/ai policy history off 0"))
	processEvent(t, eng, em, aiEvent("rb-budget", "g", "admin", "/ai policy budget 100"))
	provider := &usageProvider{reply: "kept-reply", usageTokens: 100}
	p.provider = provider
	em.reset()
	processEvent(t, eng, em, aiEvent("rb-first", "g", "u", "/ai hi"))
	if !strings.Contains(em.text(), "kept-reply") {
		t.Fatalf("first reply = %q", em.text())
	}
	beforeCalls, _ := provider.snapshot()
	before, err := p.Sessions().Load(ctx, "g")
	if err != nil || len(before.Entries) != 2 || before.Entries[1].Content != "kept-reply" {
		t.Fatalf("session before denied retry = (%+v, %v)", before.Entries, err)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("rb-retry", "g", "u", "/ai retry"))
	if !strings.Contains(em.text(), "预算不足") {
		t.Fatalf("denied retry reply = %q", em.text())
	}
	afterCalls, _ := provider.snapshot()
	if afterCalls != beforeCalls {
		t.Fatalf("denied retry called provider: %d -> %d", beforeCalls, afterCalls)
	}
	after, err := p.Sessions().Load(ctx, "g")
	if err != nil || len(after.Entries) != 2 || after.Entries[1].Content != "kept-reply" {
		t.Fatalf("denied retry mutated existing assistant: (%+v, %v)", after.Entries, err)
	}
}

func TestAISessionRetentionCleanupAndInterruptedAccountErase(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	base := state.NewMemory()
	cancelStore := &cancelAfterDeleteStore{Store: base, after: 1 << 30}
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session": map[string]any{
			"enabled":        true,
			"history_limit":  10,
			"retention_days": 1,
			"max_chats":      10,
		},
	}, nil, cancelStore, nil)
	p.now = func() time.Time { return current }
	grantPermission(t, eng, em, "u", permissionUse)
	processEvent(t, eng, em, aiEvent("cleanup-policy", "chat-b", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("cleanup-budget", "chat-b", "admin", "/ai policy budget 100"))
	processEvent(t, eng, em, aiEvent("cleanup-a", "chat-a", "u", "/ai hello a"))
	processEvent(t, eng, em, aiEvent("cleanup-b", "chat-b", "u", "/ai hello b"))
	processEvent(t, eng, em, aiEvent("cleanup-kb", "chat-a", "admin", "/ai kb add Notes alpha beta"))

	for _, ns := range []string{SessionNamespace, PolicyNamespace, BudgetNamespace} {
		if keys := stateHasNonEmptyNamespace(t, base, ns); len(keys) == 0 {
			t.Fatalf("expected state in %s before cleanup", ns)
		}
	}
	current = current.Add(48 * time.Hour)
	outcome, err := p.CleanupExpired(ctx)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if outcome.Sessions.SessionsDeleted != 2 {
		t.Fatalf("cleanup deleted sessions = %d, want 2", outcome.Sessions.SessionsDeleted)
	}
	if keys := stateHasNonEmptyNamespace(t, base, SessionNamespace); len(keys) != 0 {
		t.Fatalf("sessions remain after retention cleanup: %v", keys)
	}
	if keys := stateHasNonEmptyNamespace(t, base, BudgetNamespace); len(keys) != 0 {
		t.Fatalf("budget usage remains after retention cleanup: %v", keys)
	}
	// 策略属于配置，保留直到管理员重置或账号擦除（文档语义）。
	if _, found, err := p.Policies().Get(ctx, "chat-b"); err != nil || !found {
		t.Fatalf("policy unexpectedly removed by retention cleanup: found=%v err=%v", found, err)
	}
	// KB 不在会话保留/擦除范围内。
	if _, err := p.kb.Count(ctx); err != nil {
		t.Fatalf("kb affected by cleanup: %v", err)
	}

	// 重建会话/策略/预算后模拟账号擦除中途取消，重跑后全部清除且 KB 保留。
	processEvent(t, eng, em, aiEvent("erase-a", "chat-a", "u", "/ai hello again"))
	processEvent(t, eng, em, aiEvent("erase-b", "chat-b", "u", "/ai hello again"))
	processEvent(t, eng, em, aiEvent("erase-policy", "chat-b", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("erase-budget", "chat-b", "admin", "/ai policy budget 100"))
	processEvent(t, eng, em, aiEvent("erase-b-chat", "chat-b", "u", "/ai spend"))
	if keys := stateHasNonEmptyNamespace(t, base, SessionNamespace); len(keys) == 0 {
		t.Fatal("test setup missing sessions before erase")
	}
	eraseCtx, cancel := context.WithCancel(context.Background())
	cancelStore.mu.Lock()
	cancelStore.deletes = 0
	cancelStore.after = 1
	cancelStore.cancel = cancel
	cancelStore.mu.Unlock()
	partialOutcome, err := p.EraseAccountData(eraseCtx)
	if err == nil {
		t.Fatal("expected interrupted erase to return cancellation error")
	}
	if partialOutcome.Sessions+partialOutcome.Policies+partialOutcome.Budgets == 0 {
		t.Fatalf("interrupted erase made no progress: %+v", partialOutcome)
	}
	cancelStore.mu.Lock()
	cancelStore.cancel = nil
	cancelStore.after = 1 << 30
	cancelStore.deletes = 0
	cancelStore.mu.Unlock()
	if _, err := p.EraseAccountData(context.Background()); err != nil {
		t.Fatalf("rerun erase: %v", err)
	}
	for _, ns := range []string{SessionNamespace, PolicyNamespace, BudgetNamespace} {
		if keys := stateHasNonEmptyNamespace(t, base, ns); len(keys) != 0 {
			t.Fatalf("state remains in %s after erase rerun: %v", ns, keys)
		}
	}
	// 幂等再次擦除。
	if out, err := p.EraseAccountData(context.Background()); err != nil || out.Sessions != 0 || out.Policies != 0 || out.Budgets != 0 {
		t.Fatalf("idempotent erase = (%+v, %v)", out, err)
	}
	// KB 保留且可查询。
	em.reset()
	processEvent(t, eng, em, aiEvent("kb-after-erase", "chat-a", "admin", "/ai kb query alpha"))
	if !strings.Contains(em.text(), "Notes") {
		t.Fatalf("kb query after session erase = %q", em.text())
	}
}
