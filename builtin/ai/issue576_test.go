package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func TestAIApprovalExpiredPendingPrunedWithoutExhaustingCapacity576(t *testing.T) {
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	current := base
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		mu.Lock()
		current = current.Add(d)
		mu.Unlock()
	}
	var calls atomic.Int32
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
		"tools":           map[string]any{"approval": map[string]any{"ttl": "5m"}},
	}, aiToolHostOptions{
		extras: []plugin.Factory{approvalTestFactory(func() { calls.Add(1) })},
		now:    nowFn,
	})
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.approvalp.danger")

	promptEffects := func() int {
		count := 0
		for _, eff := range em.snapshot() {
			if eff.Message.Stream == nil && len(eff.Message.Buttons) > 0 {
				count++
			}
		}
		return count
	}
	for i := range maxPendingApprovals {
		em.reset()
		processEvent(t, eng, em, aiEvent(fmt.Sprintf("approval-fill-%d", i), "g", "u", `/ai [[tool:plugin_approvalp_danger {"i":`+fmt.Sprint(i)+`}]]`))
		if got := promptEffects(); got != 1 {
			t.Fatalf("fill %d approval prompts = %d, want 1 (reply=%q)", i, got, em.text())
		}
	}
	p.approvalMu.Lock()
	if got := p.pendingApprovalsLocked(); got != maxPendingApprovals {
		p.approvalMu.Unlock()
		t.Fatalf("pending approvals = %d, want %d", got, maxPendingApprovals)
	}
	p.approvalMu.Unlock()

	// 达到 64 上限时第 65 个请求被拒绝。
	em.reset()
	processEvent(t, eng, em, aiEvent("approval-over-cap", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	if promptEffects() != 0 || !strings.Contains(em.text(), "待审批的工具调用过多") {
		t.Fatalf("over-cap reply = %q prompts=%d", em.text(), promptEffects())
	}
	if calls.Load() != 0 {
		t.Fatalf("over-cap sensitive tool executed %d times", calls.Load())
	}

	// 所有旧待审批过期后无需点击即可被 prune 清理并释放容量与敏感数据。
	advance(10 * time.Minute)
	em.reset()
	processEvent(t, eng, em, aiEvent("approval-after-expiry", "g", "u", `/ai [[tool:plugin_approvalp_danger {}]]`))
	if promptEffects() != 1 {
		t.Fatalf("approval prompt after expiry = %d, want 1 (reply=%q)", promptEffects(), em.text())
	}
	if strings.Contains(em.text(), "待审批的工具调用过多") {
		t.Fatalf("new approval still rejected after expiry: %q", em.text())
	}
	if calls.Load() != 0 {
		t.Fatalf("new approval executed handler before click: %d", calls.Load())
	}

	p.approvalMu.Lock()
	defer p.approvalMu.Unlock()
	if got := p.pendingApprovalsLocked(); got != 1 {
		t.Fatalf("pending approvals after prune = %d, want 1 active", got)
	}
	seen := make(map[*approvalRequest]bool)
	expired, active := 0, 0
	for _, entry := range p.approvalTokens {
		if entry == nil || entry.request == nil || seen[entry.request] {
			continue
		}
		req := entry.request
		seen[req] = true
		switch req.status {
		case approvalStatusExpired:
			expired++
			if len(req.args) != 0 {
				t.Fatalf("expired approval retained args: %q", req.args)
			}
			if req.baseEvent.ID != "" || req.baseEvent.Account != "" || req.baseEvent.Chat.ID != "" || req.baseEvent.Sender.ID != "" {
				t.Fatalf("expired approval retained base event: %+v", req.baseEvent)
			}
		case approvalStatusPending:
			active++
			if len(req.args) == 0 || req.baseEvent.ID == "" {
				t.Fatalf("active approval lost args/event: %+v", req)
			}
		default:
			t.Fatalf("unexpected approval status %q", req.status)
		}
	}
	if expired != maxPendingApprovals || active != 1 {
		t.Fatalf("approval statuses expired=%d active=%d, want %d/1", expired, active, maxPendingApprovals)
	}
	if got := p.metrics.approvalsExpired.Load(); got != maxPendingApprovals {
		t.Fatalf("approvals_expired metric = %d, want %d", got, maxPendingApprovals)
	}
}

func TestBudgetCleanupThenSettleRenewAndExpiryAccounting576(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	current := base
	budgets, err := NewBudgetStore(state.NewMemory(), BudgetStoreConfig{
		Now: func() time.Time { return current },
	})
	if err != nil {
		t.Fatal(err)
	}
	tokenPolicy := ChatPolicy{
		SchemaVersion: 1,
		Enabled:       true,
		HistoryMode:   HistoryModeSession,
		BudgetTokens:  1000,
		RateWindow:    "1m",
	}

	// 复现 #576：过期清理释放预留后 Settle 仍须记录实际用量。
	res, err := budgets.Reserve(ctx, "cleanup-chat", "res-576", tokenPolicy, 100, 200, 0, current, 90*time.Second)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if res.TokensReserved != 300 {
		t.Fatalf("reserved = %d, want 300", res.TokensReserved)
	}
	current = current.Add(2 * time.Minute)
	cleanup, err := budgets.Cleanup(ctx, current, 0, 0)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if cleanup.ReleasedPending != 1 {
		t.Fatalf("cleanup released = %d, want 1", cleanup.ReleasedPending)
	}
	afterCleanup, err := budgets.Snapshot(ctx, "cleanup-chat")
	if err != nil {
		t.Fatal(err)
	}
	if afterCleanup.TokensUsed != 0 || afterCleanup.PendingCount != 0 {
		t.Fatalf("after cleanup = %+v, want 0 used / 0 pending", afterCleanup)
	}
	settled, err := res.Settle(ctx, 250, 0)
	if err != nil {
		t.Fatalf("Settle after cleanup: %v", err)
	}
	if settled.ChargedTokens != 250 || settled.Overrun || !settled.Recovered {
		t.Fatalf("settlement = %+v, want charged 250 recovered", settled)
	}
	afterSettle, err := budgets.Snapshot(ctx, "cleanup-chat")
	if err != nil {
		t.Fatal(err)
	}
	if afterSettle.TokensUsed != 250 || afterSettle.PendingCount != 0 {
		t.Fatalf("after settle = %+v, want 250 used / 0 pending", afterSettle)
	}
	if again, err := res.Settle(ctx, 999, 0); err != nil || again.ChargedTokens != 250 {
		t.Fatalf("repeat settle = (%+v, %v), want idempotent 250", again, err)
	}
	if snap, _ := budgets.Snapshot(ctx, "cleanup-chat"); snap.TokensUsed != 250 {
		t.Fatalf("repeat settle changed usage: %+v", snap)
	}

	// 费用预算同样在清理后结算时补记实际费用。
	costPolicy := ChatPolicy{
		SchemaVersion: 1,
		Enabled:       true,
		HistoryMode:   HistoryModeSession,
		BudgetCost:    1.0,
		RateWindow:    "1m",
	}
	costRes, err := budgets.Reserve(ctx, "cost-cleanup-chat", "cost-576", costPolicy, 100, 200, 1.0, current, 90*time.Second)
	if err != nil {
		t.Fatalf("cost Reserve: %v", err)
	}
	current = current.Add(2 * time.Minute)
	if _, err := budgets.Cleanup(ctx, current, 0, 0); err != nil {
		t.Fatalf("cost Cleanup: %v", err)
	}
	costSettled, err := costRes.Settle(ctx, 150, 0.15)
	if err != nil {
		t.Fatalf("cost Settle: %v", err)
	}
	if costSettled.ChargedCost != 0.15 || costSettled.ChargedTokens != 150 || !costSettled.Recovered {
		t.Fatalf("cost settlement = %+v", costSettled)
	}
	costSnap, _ := budgets.Snapshot(ctx, "cost-cleanup-chat")
	if costSnap.CostUsed != 0.15 || costSnap.TokensUsed != 150 || costSnap.PendingCount != 0 {
		t.Fatalf("cost snapshot = %+v", costSnap)
	}

	// 过期结算的实际用量超过预留时仍按预留封顶并标记 Overrun。
	current = current.Add(time.Hour)
	overRes, err := budgets.Reserve(ctx, "overrun-chat", "over-576", tokenPolicy, 10, 20, 0, current, time.Minute)
	if err != nil {
		t.Fatalf("overrun Reserve: %v", err)
	}
	current = current.Add(2 * time.Minute)
	if _, err := budgets.Cleanup(ctx, current, 0, 0); err != nil {
		t.Fatal(err)
	}
	overSettled, err := overRes.Settle(ctx, 999, 0)
	if err != nil {
		t.Fatalf("overrun Settle: %v", err)
	}
	if !overSettled.Overrun || overSettled.ChargedTokens != overRes.TokensReserved || !overSettled.Recovered {
		t.Fatalf("overrun settlement = %+v (reserved=%d)", overSettled, overRes.TokensReserved)
	}
	overSnap, _ := budgets.Snapshot(ctx, "overrun-chat")
	if overSnap.TokensUsed != overRes.TokensReserved || overSnap.PendingCount != 0 {
		t.Fatalf("overrun snapshot = %+v", overSnap)
	}

	// Renew 延长存活预留，清理不得释放；已清理预留续期返回明确错误。
	current = current.Add(time.Hour)
	liveRes, err := budgets.Reserve(ctx, "renew-chat", "renew-576", tokenPolicy, 10, 20, 0, current, 90*time.Second)
	if err != nil {
		t.Fatalf("renew Reserve: %v", err)
	}
	current = current.Add(60 * time.Second)
	if err := liveRes.Renew(ctx, 2*time.Minute); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	current = current.Add(60 * time.Second) // 超过原始 90s，但未超过续期后的期限。
	cleanup, err = budgets.Cleanup(ctx, current, 0, 0)
	if err != nil {
		t.Fatalf("Cleanup after renew: %v", err)
	}
	if cleanup.ReleasedPending != 0 {
		t.Fatalf("cleanup released live renewed reservation: %+v", cleanup)
	}
	liveSnap, _ := budgets.Snapshot(ctx, "renew-chat")
	if liveSnap.PendingCount != 1 || liveSnap.TokensUsed != liveRes.TokensReserved {
		t.Fatalf("renewed snapshot = %+v", liveSnap)
	}
	liveSettled, err := liveRes.Settle(ctx, 25, 0)
	if err != nil {
		t.Fatal(err)
	}
	if liveSettled.Recovered || liveSettled.ChargedTokens != 25 {
		t.Fatalf("live settlement = %+v", liveSettled)
	}
	if snap, _ := budgets.Snapshot(ctx, "renew-chat"); snap.TokensUsed != 25 || snap.PendingCount != 0 {
		t.Fatalf("live after settle = %+v", snap)
	}

	expiredRes, err := budgets.Reserve(ctx, "expired-renew-chat", "expired-renew-576", tokenPolicy, 10, 20, 0, current, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	current = current.Add(2 * time.Minute)
	if _, err := budgets.Cleanup(ctx, current, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := expiredRes.Renew(ctx, time.Minute); !errors.Is(err, ErrBudgetReservationExpired) {
		t.Fatalf("Renew after expiry = %v, want ErrBudgetReservationExpired", err)
	}
}

func TestBudgetConcurrentCleanupAndSettleNeverDropsUsage576(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	policy := ChatPolicy{
		SchemaVersion: 1,
		Enabled:       true,
		HistoryMode:   HistoryModeSession,
		BudgetTokens:  1000,
		RateWindow:    "1m",
	}
	for i := range 20 {
		current := base
		budgets, err := NewBudgetStore(state.NewMemory(), BudgetStoreConfig{
			Now: func() time.Time { return current },
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := budgets.Reserve(ctx, "race586", fmt.Sprintf("res-%d", i), policy, 10, 20, 0, current, time.Minute)
		if err != nil {
			t.Fatalf("iter %d Reserve: %v", i, err)
		}
		current = current.Add(2 * time.Minute)
		cleanupNow := current
		start := make(chan struct{})
		var wg sync.WaitGroup
		var cleanupErr, settleErr error
		var settlement BudgetSettlement
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, cleanupErr = budgets.Cleanup(ctx, cleanupNow, 0, 0)
		}()
		go func() {
			defer wg.Done()
			<-start
			settlement, settleErr = res.Settle(ctx, 25, 0)
		}()
		close(start)
		wg.Wait()
		if cleanupErr != nil || settleErr != nil {
			t.Fatalf("iter %d errors: cleanup=%v settle=%v", i, cleanupErr, settleErr)
		}
		snap, err := budgets.Snapshot(ctx, "race586")
		if err != nil {
			t.Fatal(err)
		}
		if snap.TokensUsed != 25 || snap.PendingCount != 0 || settlement.ChargedTokens != 25 {
			t.Fatalf("iter %d snapshot=%+v settlement=%+v, want charged 25 / 0 pending", i, snap, settlement)
		}
	}
}

type advanceAndCleanupProvider struct {
	mu         sync.Mutex
	nowMu      *sync.Mutex
	now        *time.Time
	calls      int
	cleanup    func(context.Context) (CleanupOutcome, error)
	cleanupOut CleanupOutcome
	cleanupErr error
}

func (p *advanceAndCleanupProvider) advance(d time.Duration) {
	p.nowMu.Lock()
	*p.now = p.now.Add(d)
	p.nowMu.Unlock()
}

func (p *advanceAndCleanupProvider) Chat(ctx context.Context, req coreai.Request) (coreai.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call == 1 {
		p.advance(6 * time.Minute)
		return coreai.Response{
			Message: coreai.Message{
				Role: coreai.RoleAssistant,
				ToolCalls: []coreai.ToolCall{{
					ID:        "call-576",
					Name:      "lookup",
					Arguments: jsonx.RawMessage(`{}`),
				}},
			},
			Usage: coreai.Usage{TotalTokens: 1},
		}, nil
	}
	out, err := p.cleanup(ctx)
	p.mu.Lock()
	p.cleanupOut = out
	p.cleanupErr = err
	p.mu.Unlock()
	return coreai.Response{
		Message: coreai.Message{Role: coreai.RoleAssistant, Content: "long turn done"},
		Usage:   coreai.Usage{TotalTokens: 50},
	}, nil
}

func (p *advanceAndCleanupProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return err
	}
	if len(resp.Message.ToolCalls) > 0 {
		if err := fn(coreai.Delta{ToolCalls: resp.Message.ToolCalls, Usage: &resp.Usage}); err != nil {
			return err
		}
		return fn(coreai.Delta{Done: true})
	}
	if err := fn(coreai.Delta{Content: resp.Message.Content, Usage: &resp.Usage}); err != nil {
		return err
	}
	return fn(coreai.Delta{Done: true})
}

func TestAILongMultiRoundTurnRenewsReservationAndSurvivesCleanup576(t *testing.T) {
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	current := base
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return current
	}
	eng, _, em, p := startAIToolHost(t, map[string]any{
		"provider":        "echo",
		"stream":          false,
		"max_tool_rounds": 2,
		"timeout":         "1s",
		"max_tokens":      200,
		"retry":           map[string]any{"max_attempts": 1, "base_delay": "1ms", "max_delay": "1ms", "max_retry_after": "1s"},
		"session":         map[string]any{"enabled": true, "history_limit": 10},
	}, aiToolHostOptions{now: nowFn})
	var toolRuns atomic.Int32
	if err := p.registry.Register(coreai.Tool{Name: "lookup", Permission: "ai.tool.lookup"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
		toolRuns.Add(1)
		return "tool ok", nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	grantPermission(t, eng, em, "u", permissionUse)
	grantPermission(t, eng, em, "u", "ai.tool.lookup")
	processEvent(t, eng, em, aiEvent("long-enable", "g", "admin", "/ai policy enable"))
	processEvent(t, eng, em, aiEvent("long-budget", "g", "admin", "/ai policy budget 1000"))

	provider := &advanceAndCleanupProvider{
		nowMu: &nowMu,
		now:   &current,
		cleanup: func(ctx context.Context) (CleanupOutcome, error) {
			return p.CleanupExpired(ctx)
		},
	}
	p.provider = provider
	em.reset()
	processEvent(t, eng, em, aiEvent("long-turn-576", "g", "u", "/ai long multi round turn"))
	if !strings.Contains(em.text(), "long turn done") {
		t.Fatalf("reply = %q", em.text())
	}
	provider.mu.Lock()
	calls := provider.calls
	cleanupErr := provider.cleanupErr
	cleanupOut := provider.cleanupOut
	provider.mu.Unlock()
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}
	if cleanupErr != nil {
		t.Fatalf("cleanup err = %v", cleanupErr)
	}
	if cleanupOut.Budget.ReleasedPending != 0 {
		t.Fatalf("cleanup released live-turn reservation: %+v", cleanupOut.Budget)
	}
	if toolRuns.Load() != 1 {
		t.Fatalf("tool runs = %d, want 1", toolRuns.Load())
	}
	usage, err := p.Usage(context.Background(), "g")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if usage.TokensUsed != 51 || usage.PendingCount != 0 {
		t.Fatalf("usage after long turn = %+v, want used 51 pending 0", usage)
	}
	if p.metrics.budgetSettledExpired.Load() != 0 {
		t.Fatalf("budget_settled_after_expiry = %d, want 0 for renewed live turn", p.metrics.budgetSettledExpired.Load())
	}
}
