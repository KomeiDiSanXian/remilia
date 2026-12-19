package ai

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

type usageProvider struct {
	mu            sync.Mutex
	calls         int
	requests      []coreai.Request
	reply         string
	usageTokens   int
	streamPartial bool
}

func (p *usageProvider) record(req coreai.Request) {
	stored := req
	stored.Messages = append([]coreai.Message(nil), req.Messages...)
	stored.Tools = append([]coreai.Tool(nil), req.Tools...)
	p.requests = append(p.requests, stored)
	p.calls++
}

func (p *usageProvider) Chat(ctx context.Context, req coreai.Request) (coreai.Response, error) {
	if err := ctx.Err(); err != nil {
		return coreai.Response{}, err
	}
	p.mu.Lock()
	p.record(req)
	reply := p.reply
	if reply == "" {
		reply = "usage-reply"
	}
	usage := p.usageTokens
	p.mu.Unlock()
	return coreai.Response{
		Message: coreai.Message{Role: coreai.RoleAssistant, Content: reply},
		Usage:   coreai.Usage{TotalTokens: usage},
	}, nil
}

func (p *usageProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return err
	}
	if p.streamPartial {
		if err := fn(coreai.Delta{Content: "partial"}); err != nil {
			return err
		}
	}
	if err := fn(coreai.Delta{Content: resp.Message.Content, Usage: &resp.Usage}); err != nil {
		return err
	}
	return fn(coreai.Delta{Done: true})
}

func (p *usageProvider) snapshot() (calls int, requests []coreai.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([]coreai.Request(nil), p.requests...)
}

func (p *usageProvider) lastRequest() (coreai.Request, bool) {
	_, requests := p.snapshot()
	if len(requests) == 0 {
		return coreai.Request{}, false
	}
	return requests[len(requests)-1], true
}

func findPolicyAudit(records []plugin.AuditRecord, content, status string) bool {
	for _, rec := range records {
		if rec.Action == "ai.policy" && rec.Content == content && rec.Meta["status"] == status {
			return true
		}
	}
	return false
}

func TestAIPolicyAllowlistAuditPersistenceReloadAndDisable(t *testing.T) {
	ctx := context.Background()
	store := state.NewMemory()
	baseCfg := map[string]any{
		"provider": "echo",
		"stream":   false,
		"session": map[string]any{
			"enabled":            false,
			"allowed_models":     []any{"m-ok"},
			"cost_per_1k_tokens": 0.01,
		},
	}
	eng, h, em, p := startSessionHost(t, baseCfg, nil, store, nil)
	var auditMu sync.Mutex
	var audits []plugin.AuditRecord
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

	// 非管理员 /ai policy 被拒绝并审计 denied。
	processEvent(t, eng, em, aiEvent("policy-denied", "g", "u", "/ai policy enable"))
	if !strings.Contains(em.text(), "admin") {
		t.Fatalf("non-admin policy reply = %q", em.text())
	}
	if !findPolicyAudit(takeAudits(), "enable", "denied") {
		t.Fatal("missing policy denied audit")
	}

	// 模型不在白名单被拒绝且策略未变更。
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-model-bad", "g", "admin", "/ai policy model m-bad"))
	if !strings.Contains(em.text(), "allowed_models") {
		t.Fatalf("model allowlist rejection = %q", em.text())
	}
	if !findPolicyAudit(takeAudits(), "model", "error") {
		t.Fatal("missing model rejection audit")
	}
	if _, found, _ := p.Policies().Get(ctx, "g"); found {
		t.Fatal("rejected policy model persisted state")
	}

	// 合法策略设置：enable/history/budget/rate/model。
	commands := []struct {
		id   string
		text string
	}{
		{"policy-enable", "/ai policy enable"},
		{"policy-history", "/ai policy history hybrid 5"},
		{"policy-budget", "/ai policy budget 1000 0.5"},
		{"policy-rate", "/ai policy rate 3 1m"},
		{"policy-model", "/ai policy model m-ok"},
	}
	for _, cmd := range commands {
		em.reset()
		processEvent(t, eng, em, aiEvent(cmd.id, "g", "admin", cmd.text))
		if strings.Contains(em.text(), "无效") || strings.Contains(em.text(), "权限不足") {
			t.Fatalf("%s rejected: %q", cmd.text, em.text())
		}
	}
	policy, found, err := p.Policies().Get(ctx, "g")
	if err != nil || !found {
		t.Fatalf("stored policy = (%+v, %v, %v)", policy, found, err)
	}
	if !policy.Enabled || policy.HistoryMode != HistoryModeHybrid || policy.HistoryLimit != 5 ||
		policy.Model != "m-ok" || policy.BudgetTokens != 1000 || policy.BudgetCost != 0.5 ||
		policy.RateLimit != 3 || policy.RateWindow != "1m0s" || policy.UpdatedBy != "admin" {
		t.Fatalf("policy fields = %+v", policy)
	}
	if keys := stateHasNonEmptyNamespace(t, store, PolicyNamespace); len(keys) == 0 {
		t.Fatal("policy not persisted in state")
	}
	policyAudits := takeAudits()
	for _, sub := range []string{"enable", "history", "budget", "rate", "model"} {
		if !findPolicyAudit(policyAudits, sub, "ok") {
			t.Fatalf("missing policy ok audit for %s: %+v", sub, policyAudits)
		}
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-show", "g", "admin", "/ai policy show"))
	if !strings.Contains(em.text(), "enabled=true") || !strings.Contains(em.text(), "model=m-ok") {
		t.Fatalf("policy show = %q", em.text())
	}
	if !findPolicyAudit(takeAudits(), "show", "ok") {
		t.Fatal("missing policy show audit")
	}

	// 使用策略模型并持久化会话。
	provider1 := &usageProvider{reply: "policy-reply"}
	p.provider = provider1
	grantPermission(t, eng, em, "u", permissionUse)
	em.reset()
	processEvent(t, eng, em, aiEvent("policy-chat", "g", "u", "/ai hello policy"))
	if !strings.Contains(em.text(), "policy-reply") {
		t.Fatalf("policy chat reply = %q", em.text())
	}
	req, ok := provider1.lastRequest()
	if !ok || req.Model != "m-ok" {
		t.Fatalf("request model = %q, want m-ok (request=%+v)", req.Model, req)
	}
	entriesBefore, _ := p.Sessions().Load(ctx, "g")
	if len(entriesBefore.Entries) != 2 {
		t.Fatalf("session entries after one turn = %+v", entriesBefore.Entries)
	}

	// 重启（新 Host 共享 state.Store）恢复会话、策略与限速用量。
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop host1: %v", err)
	}
	eng2, h2, em2, p2 := startSessionHost(t, baseCfg, nil, store, nil)
	provider2 := &usageProvider{reply: "restart-reply"}
	p2.provider = provider2
	grantPermission(t, eng2, em2, "u", permissionUse)
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("restart-chat", "g", "u", "/ai after restart"))
	if !strings.Contains(em2.text(), "restart-reply") {
		t.Fatalf("restart reply = %q", em2.text())
	}
	req2, ok := provider2.lastRequest()
	if !ok || req2.Model != "m-ok" {
		t.Fatalf("restart model = %q, want m-ok", req2.Model)
	}
	joined := allRequestText(req2)
	if !strings.Contains(joined, "hello policy") || !strings.Contains(joined, "policy-reply") {
		t.Fatalf("restart history missing persisted turns: %s", joined)
	}
	usage, err := p2.Usage(ctx, "g")
	if err != nil {
		t.Fatalf("Usage after restart: %v", err)
	}
	if usage.WindowCount != 2 {
		t.Fatalf("rate window count after restart = %d, want 2 (one before + one after restart)", usage.WindowCount)
	}
	policy2, found2, err := p2.Policies().Get(ctx, "g")
	if err != nil || !found2 || policy2.Model != "m-ok" || policy2.BudgetTokens != 1000 {
		t.Fatalf("restart policy = (%+v, %v, %v)", policy2, found2, err)
	}

	// Reload 后允许列表移除 m-ok：存储的覆盖被拒绝并回退配置模型，同时记录指标。
	reloadedCfg := map[string]any{
		"provider": "echo",
		"stream":   false,
		"session": map[string]any{
			"enabled":            false,
			"allowed_models":     []any{"m-other"},
			"cost_per_1k_tokens": 0.01,
		},
	}
	if err := h2.ReloadPluginConfig(ctx, "ai", reloadedCfg); err != nil {
		t.Fatalf("ReloadPluginConfig allowlist: %v", err)
	}
	inst3, ok := h2.Get("ai")
	if !ok {
		t.Fatal("ai instance missing after reload")
	}
	p3 := inst3.(*Plugin)
	provider3 := &usageProvider{reply: "fallback-model-reply"}
	p3.provider = provider3
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("after-reload", "g", "u", "/ai after reload"))
	if !strings.Contains(em2.text(), "fallback-model-reply") {
		t.Fatalf("reload chat reply = %q", em2.text())
	}
	req3, ok := provider3.lastRequest()
	if !ok || req3.Model != "echo" {
		t.Fatalf("disallowed stored model used after reload: %q, want echo", req3.Model)
	}
	stats := p3.PluginStats()
	if stats.Metrics["model_override_rejected"] < 1 {
		t.Fatalf("model_override_rejected metric = %v", stats.Metrics["model_override_rejected"])
	}
	if joined3 := allRequestText(req3); !strings.Contains(joined3, "hello policy") || !strings.Contains(joined3, "after restart") {
		t.Fatalf("reload lost persisted session history: %s", joined3)
	}

	// Reload 失败回滚：KB 路径指向普通文件导致 Setup 失败，旧插件应恢复并保留会话/策略。
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	badCfg := map[string]any{
		"provider": "echo",
		"stream":   false,
		"kb":       map[string]any{"backend": "file", "dir": filePath},
		"session": map[string]any{
			"enabled":            false,
			"allowed_models":     []any{"m-other"},
			"cost_per_1k_tokens": 0.01,
		},
	}
	if err := h2.ReloadPluginConfig(ctx, "ai", badCfg); err != nil {
		t.Fatalf("failed reload should restore previous plugin and recover: %v", err)
	}
	inst4, ok := h2.Get("ai")
	if !ok {
		t.Fatal("ai instance missing after failed reload rollback")
	}
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("after-rollback-reset-usage", "g", "admin", "/ai policy reset-usage"))
	p4 := inst4.(*Plugin)
	provider4 := &usageProvider{reply: "rollback-reply"}
	p4.provider = provider4
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("after-rollback", "g", "u", "/ai after rollback"))
	if !strings.Contains(em2.text(), "rollback-reply") {
		t.Fatalf("rollback chat reply = %q", em2.text())
	}
	if _, found, err := p4.Policies().Get(ctx, "g"); err != nil || !found {
		t.Fatalf("policy lost after failed reload: found=%v err=%v", found, err)
	}
	if rec, err := p4.Sessions().Load(ctx, "g"); err != nil || len(rec.Entries) < 6 {
		t.Fatalf("session lost after failed reload: (%+v, %v)", rec.Entries, err)
	}

	// per-chat disable：不记录新轮次、不注入历史，/ai 仍可用。
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("policy-disable", "g", "admin", "/ai policy disable"))
	if !strings.Contains(em2.text(), "enabled=false") {
		t.Fatalf("policy disable reply = %q", em2.text())
	}
	before, _ := p4.Sessions().Load(ctx, "g")
	processEvent(t, eng2, em2, aiEvent("before-disabled-reset-usage", "g", "admin", "/ai policy reset-usage"))
	provider4.reply = "disabled-reply"
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("disabled-chat", "g", "u", "/ai disabled turn"))
	if !strings.Contains(em2.text(), "disabled-reply") {
		t.Fatalf("disabled policy chat reply = %q", em2.text())
	}
	after, _ := p4.Sessions().Load(ctx, "g")
	if len(after.Entries) != len(before.Entries) {
		t.Fatalf("disabled policy recorded turns: %d -> %d", len(before.Entries), len(after.Entries))
	}
	req4, _ := provider4.lastRequest()
	if strings.Contains(allRequestText(req4), "hello policy") || len(req4.Messages) != 1 {
		t.Fatalf("disabled policy injected history: %+v", req4.Messages)
	}

	// policy reset / erase / cleanup commands。
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("policy-reset", "g", "admin", "/ai policy reset"))
	if !strings.Contains(em2.text(), "恢复全局默认") {
		t.Fatalf("policy reset reply = %q", em2.text())
	}
	if _, found, _ := p4.Policies().Get(ctx, "g"); found {
		t.Fatal("policy still stored after reset")
	}
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("policy-erase", "g", "admin", "/ai policy erase"))
	if !strings.Contains(em2.text(), "已擦除") {
		t.Fatalf("policy erase reply = %q", em2.text())
	}
	if _, err := p4.Sessions().Load(ctx, "g"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("session still present after policy erase: %v", err)
	}
	em2.reset()
	processEvent(t, eng2, em2, aiEvent("policy-cleanup", "g", "admin", "/ai policy cleanup"))
	if !strings.Contains(em2.text(), "清理完成") {
		t.Fatalf("policy cleanup reply = %q", em2.text())
	}
}

func TestAIBudgetRateLimitEchoOfflineAndMetrics(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	eng, _, em, p := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session": map[string]any{
			"enabled":            true,
			"history_limit":      10,
			"cost_per_1k_tokens": 0.01,
		},
	}, nil, nil, nil)
	p.now = func() time.Time { return current }
	grantPermission(t, eng, em, "u", permissionUse)

	// 预算：budget_tokens=100；provider 每次报告 50 tokens；仅 2 次成功，第 3 次明确预算不足且不记用户轮次。
	processEvent(t, eng, em, aiEvent("budget-enable", "budget-chat", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("budget-history-off", "budget-chat", "admin", "/ai policy history off 0"))
	processEvent(t, eng, em, aiEvent("budget-set", "budget-chat", "admin", "/ai policy budget 100"))
	provider := &usageProvider{reply: "budget-reply", usageTokens: 50}
	p.provider = provider
	for i := range 2 {
		em.reset()
		processEvent(t, eng, em, aiEvent("budget-ok-"+string(rune('0'+i)), "budget-chat", "u", "/ai hi"))
		if !strings.Contains(em.text(), "budget-reply") {
			t.Fatalf("budget request %d reply = %q", i, em.text())
		}
	}
	callsBefore, _ := provider.snapshot()
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-denied", "budget-chat", "u", "/ai hi again"))
	if !strings.Contains(em.text(), "预算不足") || !strings.Contains(em.text(), "token") {
		t.Fatalf("budget denial reply = %q", em.text())
	}
	callsAfter, _ := provider.snapshot()
	if callsAfter != callsBefore {
		t.Fatalf("budget denied still called provider: %d -> %d", callsBefore, callsAfter)
	}
	usage, err := p.Usage(ctx, "budget-chat")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if usage.TokensUsed != 100 || usage.TokensUsed > 100 {
		t.Fatalf("budget usage = %+v, want exactly 100 and never > budget", usage)
	}
	rec, err := p.Sessions().Load(ctx, "budget-chat")
	if err != nil || len(rec.Entries) != 4 {
		t.Fatalf("session entries = (%+v, %v), want 4 (denied request not recorded)", rec.Entries, err)
	}
	stats := p.PluginStats()
	if stats.Metrics["budget_denied"] < 1 || stats.Metrics["session_chats"] != 1 || stats.Metrics["session_messages"] != 4 {
		t.Fatalf("metrics = %+v", stats.Metrics)
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("budget-usage", "budget-chat", "admin", "/ai policy usage"))
	if !strings.Contains(em.text(), "tokens=100") {
		t.Fatalf("policy usage reply = %q", em.text())
	}

	// 并发预算：新 chat budget=50，5 个并发请求，仅 1 个成功，无超支。
	processEvent(t, eng, em, aiEvent("conc-enable", "conc-chat", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("conc-budget", "conc-chat", "admin", "/ai policy budget 50"))
	provider2 := &usageProvider{reply: "conc-reply", usageTokens: 50}
	p.provider = provider2
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			processEvent(t, eng, em, aiEvent("conc-"+string(rune('0'+i)), "conc-chat", "u", "/ai conc"))
		}(i)
	}
	wg.Wait()
	calls, _ := provider2.snapshot()
	if calls != 1 {
		t.Fatalf("concurrent budget provider calls = %d, want 1", calls)
	}
	usage2, err := p.Usage(ctx, "conc-chat")
	if err != nil || usage2.TokensUsed > 50 {
		t.Fatalf("concurrent budget usage = (%+v, %v), want <=50", usage2, err)
	}

	// 限速：每 1m 最多 2 次；第 3 次被拒绝；推进 fake clock 1m 后重置。
	processEvent(t, eng, em, aiEvent("rate-enable", "rate-chat", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("rate-set", "rate-chat", "admin", "/ai policy rate 2 1m"))
	provider3 := &usageProvider{reply: "rate-reply"}
	p.provider = provider3
	for i := range 2 {
		em.reset()
		processEvent(t, eng, em, aiEvent("rate-ok-"+string(rune('0'+i)), "rate-chat", "u", "/ai hello"))
		if !strings.Contains(em.text(), "rate-reply") {
			t.Fatalf("rate request %d reply = %q", i, em.text())
		}
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("rate-denied", "rate-chat", "u", "/ai hello"))
	if !strings.Contains(em.text(), "速率限制") {
		t.Fatalf("rate denial reply = %q", em.text())
	}
	callsRate, _ := provider3.snapshot()
	if callsRate != 2 {
		t.Fatalf("rate limited provider calls = %d, want 2", callsRate)
	}
	current = current.Add(time.Minute)
	em.reset()
	processEvent(t, eng, em, aiEvent("rate-after-window", "rate-chat", "u", "/ai hello"))
	if !strings.Contains(em.text(), "rate-reply") {
		t.Fatalf("rate request after window reply = %q", em.text())
	}
	stats = p.PluginStats()
	if stats.Metrics["rate_limited"] < 1 {
		t.Fatalf("rate_limited metric = %v", stats.Metrics["rate_limited"])
	}

	// 费用预算：cost_per_1k_tokens=0.01，budget_cost=0.001（100 tokens）；provider 每次 20 tokens => 5 次成功、第 6 次拒绝。
	processEvent(t, eng, em, aiEvent("cost-enable", "cost-chat", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("cost-history-off", "cost-chat", "admin", "/ai policy history off 0"))
	processEvent(t, eng, em, aiEvent("cost-set", "cost-chat", "admin", "/ai policy budget-cost 0.001"))
	provider4 := &usageProvider{reply: "cost-reply", usageTokens: 20}
	p.provider = provider4
	for i := range 5 {
		current = current.Add(time.Second)
		em.reset()
		processEvent(t, eng, em, aiEvent("cost-ok-"+string(rune('0'+i)), "cost-chat", "u", "/ai cost"))
		if !strings.Contains(em.text(), "cost-reply") {
			t.Fatalf("cost request %d reply = %q", i, em.text())
		}
	}
	em.reset()
	processEvent(t, eng, em, aiEvent("cost-denied", "cost-chat", "u", "/ai cost"))
	if !strings.Contains(em.text(), "预算不足") || !strings.Contains(em.text(), "费用") {
		t.Fatalf("cost denial reply = %q", em.text())
	}
	usageCost, err := p.Usage(ctx, "cost-chat")
	if err != nil || usageCost.CostUsed > 0.001+1e-9 {
		t.Fatalf("cost usage = (%+v, %v), want <=0.001", usageCost, err)
	}
	// 费用预算缺少单价在策略命令阶段被明确拒绝。
	noRateEng, _, noRateEm, _ := startSessionHost(t, map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true},
	}, nil, nil, nil)
	processEvent(t, noRateEng, noRateEm, aiEvent("cost-unset", "no-rate-chat", "admin", "/ai policy enable"))
	noRateEm.reset()
	processEvent(t, noRateEng, noRateEm, aiEvent("cost-no-rate", "no-rate-chat", "admin", "/ai policy budget-cost 1"))
	if !strings.Contains(noRateEm.text(), "cost_per_1k_tokens") {
		t.Fatalf("cost without rate reply = %q", noRateEm.text())
	}

	// 离线回放（provider 配置 openai 但 offline 服务强制 echo）不破坏会话/策略/预算。
	offlineEng, _, offlineEm, offlineP := startSessionHost(t, map[string]any{
		"provider": "openai",
		"api_key":  "offline-key",
		"model":    "offline-model",
		"session":  map[string]any{"enabled": true},
	}, map[string]any{plugin.ServiceOffline: true}, state.NewMemory(), nil)
	grantPermission(t, offlineEng, offlineEm, "u", permissionUse)
	processEvent(t, offlineEng, offlineEm, aiEvent("offline-chat", "g", "u", "/ai offline hello"))
	if !strings.Contains(offlineEm.text(), "echo: offline hello") {
		t.Fatalf("offline reply = %q", offlineEm.text())
	}
	if _, err := offlineP.Sessions().Load(ctx, "g"); err != nil {
		t.Fatalf("offline session persistence: %v", err)
	}
	if u, err := offlineP.Usage(ctx, "g"); err != nil || u.TokensUsed != 0 {
		t.Fatalf("offline usage should not write budget state: (%+v, %v)", u, err)
	}
}
