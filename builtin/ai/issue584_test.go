package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/encrypted"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
)

func TestAccountQuotaConfigValidation584(t *testing.T) {
	cfg, err := loadConfig(map[string]any{
		"provider": "echo",
		"session":  map[string]any{"cost_per_1k_tokens": 0.01},
		"quota": map[string]any{
			"enabled":        true,
			"window":         "day",
			"max_tokens":     1000,
			"max_cost":       0.5,
			"max_requests":   3,
			"max_tool_calls": 2,
		},
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.quota.Enabled || cfg.quota.Window != "day" || cfg.quota.MaxTokens != 1000 ||
		cfg.quota.MaxCost != 0.5 || cfg.quota.MaxRequests != 3 || cfg.quota.MaxToolCalls != 2 {
		t.Fatalf("quota config = %+v", cfg.quota)
	}
	defaultCfg, err := loadConfig(map[string]any{"provider": "echo"})
	if err != nil {
		t.Fatalf("default loadConfig: %v", err)
	}
	if defaultCfg.quota.Enabled || defaultCfg.quota.Window != defaultAccountQuotaWindow {
		t.Fatalf("default quota config = %+v", defaultCfg.quota)
	}
	// 固定时长窗口与日历月窗口归一化。
	for _, tc := range []struct {
		in   string
		want string
	}{{"2h", "2h0m0s"}, {"hour", "hour"}, {"month", "month"}, {"24h", "24h0m0s"}} {
		parsed, err := loadConfig(map[string]any{
			"provider": "echo",
			"quota":    map[string]any{"window": tc.in, "max_tokens": 1},
		})
		if err != nil || parsed.quota.Window != tc.want {
			t.Fatalf("window %q = (%q, %v), want %q", tc.in, parsed.quota.Window, err, tc.want)
		}
	}

	invalid := []struct {
		name string
		vals map[string]any
		want string
	}{
		{"not map", map[string]any{"provider": "echo", "quota": "nope"}, "quota must be a map"},
		{"unknown", map[string]any{"provider": "echo", "quota": map[string]any{"nope": true}}, "unknown key"},
		{"bad window", map[string]any{"provider": "echo", "quota": map[string]any{"window": "2weeks", "max_tokens": 1}}, "window"},
		{"zero window", map[string]any{"provider": "echo", "quota": map[string]any{"window": "0s", "max_tokens": 1}}, "window"},
		{"window too large", map[string]any{"provider": "echo", "quota": map[string]any{"window": "9000h", "max_tokens": 1}}, "window"},
		{"enabled no limits", map[string]any{"provider": "echo", "quota": map[string]any{"enabled": true}}, "at least one limit"},
		{"negative tokens", map[string]any{"provider": "echo", "quota": map[string]any{"max_tokens": -1}}, "max_tokens"},
		{"tokens too high", map[string]any{"provider": "echo", "quota": map[string]any{"max_tokens": maxAccountQuotaTokens + 1}}, "max_tokens"},
		{"negative cost", map[string]any{"provider": "echo", "quota": map[string]any{"max_cost": -1.0}}, "max_cost"},
		{"nan cost", map[string]any{"provider": "echo", "quota": map[string]any{"max_cost": math.NaN()}}, "max_cost"},
		{"negative requests", map[string]any{"provider": "echo", "quota": map[string]any{"max_requests": -1}}, "max_requests"},
		{"requests too high", map[string]any{"provider": "echo", "quota": map[string]any{"max_requests": maxAccountQuotaRequests + 1}}, "max_requests"},
		{"negative tools", map[string]any{"provider": "echo", "quota": map[string]any{"max_tool_calls": -1}}, "max_tool_calls"},
		{"tools too high", map[string]any{"provider": "echo", "quota": map[string]any{"max_tool_calls": maxAccountQuotaToolCalls + 1}}, "max_tool_calls"},
		{"wrong type", map[string]any{"provider": "echo", "quota": map[string]any{"max_tokens": "100"}}, "max_tokens"},
		{"cost needs pricing", map[string]any{"provider": "echo", "quota": map[string]any{"max_cost": 1.0}}, "cost_per_1k_tokens"},
		{"enabled flag type", map[string]any{"provider": "echo", "quota": map[string]any{"enabled": "yes"}}, "enabled"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadConfig(tc.vals); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
	hook := New().ValidateConfig
	if hook == nil {
		t.Fatal("ValidateConfig hook missing")
	}
	if err := hook(map[string]any{
		"provider": "echo",
		"quota":    map[string]any{"enabled": true, "window": "day", "max_requests": 2},
	}); err != nil {
		t.Fatalf("ValidateConfig rejected valid quota: %v", err)
	}
	if err := hook(map[string]any{
		"provider": "echo",
		"quota":    map[string]any{"enabled": true},
	}); err == nil {
		t.Fatal("ValidateConfig accepted enabled quota with no limits")
	}
}

func TestAccountQuotaStoreConcurrentReservationAtomicityAndAccounting584(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	newStore := func(t *testing.T, policy AccountQuotaPolicy) (*AccountQuotaStore, state.Store) {
		t.Helper()
		base := state.NewMemory()
		store, err := NewAccountQuotaStore(base, policy, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("NewAccountQuotaStore: %v", err)
		}
		return store, base
	}

	t.Run("concurrent tokens exactly allowed and settle idempotent", func(t *testing.T) {
		store, _ := newStore(t, AccountQuotaPolicy{
			Enabled: true, Window: "day", MaxTokens: 100, MaxRequests: 10, MaxToolCalls: 10,
		})
		const workers = 20
		var wg sync.WaitGroup
		var success atomic.Int32
		var denied atomic.Int32
		var other atomic.Int32
		reservations := make(chan *AccountQuotaReservation, workers)
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				res, err := store.Reserve(ctx, fmt.Sprintf("chat-%d", i), "echo", "m-echo", 10, 20, 0, now, time.Minute)
				if err == nil {
					success.Add(1)
					reservations <- res
					return
				}
				if errors.Is(err, ErrAccountQuotaExceeded) {
					denied.Add(1)
					return
				}
				other.Add(1)
			}(i)
		}
		wg.Wait()
		close(reservations)
		if success.Load() != 3 || denied.Load() != workers-3 || other.Load() != 0 {
			t.Fatalf("reserve results success=%d denied=%d other=%d, want 3/%d/0", success.Load(), denied.Load(), other.Load(), workers-3)
		}
		snap, err := store.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Usage.TokensUsed != 90 || snap.Usage.TokensUsed > 100 || snap.Usage.RequestsUsed != 3 || snap.Usage.PendingCount != 3 {
			t.Fatalf("snapshot after reserves = %+v", snap.Usage)
		}
		var settleWG sync.WaitGroup
		for res := range reservations {
			settleWG.Add(1)
			go func(res *AccountQuotaReservation) {
				defer settleWG.Done()
				settlement, err := res.Settle(ctx, 25, 0)
				if err != nil || settlement.Overrun || settlement.ChargedTokens != 25 {
					t.Errorf("Settle = (%+v, %v), want charged 25 no overrun", settlement, err)
				}
				// 重复结算幂等。
				again, err := res.Settle(ctx, 999, 999)
				if err != nil || again != settlement {
					t.Errorf("repeat Settle = (%+v, %v), want %+v", again, err, settlement)
				}
			}(res)
		}
		settleWG.Wait()
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.TokensUsed != 75 || snap.Usage.RequestsUsed != 3 || snap.Usage.PendingCount != 0 {
			t.Fatalf("snapshot after settle = %+v", snap.Usage)
		}
		// 再次预留被剩余 token 裁剪 MaxTokens。
		capped, err := store.Reserve(ctx, "chat-cap", "echo", "m-echo", 10, 80, 0, now, time.Minute)
		if err != nil {
			t.Fatalf("Reserve capped: %v", err)
		}
		if capped.MaxTokens != 15 || capped.TokensReserved != 25 {
			t.Fatalf("capped reservation max=%d reserved=%d, want 15/25", capped.MaxTokens, capped.TokensReserved)
		}
		if _, err := store.Reserve(ctx, "chat-over", "echo", "m-echo", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaExceeded) {
			t.Fatalf("Reserve beyond budget err = %v, want ErrAccountQuotaExceeded", err)
		}
		// 超预留结算封顶并标记 Overrun。
		overrun, err := capped.Settle(ctx, 100, 0)
		if err != nil || !overrun.Overrun || overrun.ChargedTokens != 25 {
			t.Fatalf("overrun settle = (%+v, %v), want charged 25 overrun", overrun, err)
		}
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.TokensUsed != 100 || snap.Usage.TokensUsed > 100 {
			t.Fatalf("usage after capped settle = %+v", snap.Usage)
		}
	})

	t.Run("concurrent request and tool limits", func(t *testing.T) {
		reqStore, _ := newStore(t, AccountQuotaPolicy{Enabled: true, Window: "day", MaxRequests: 2})
		const workers = 10
		var reqWG sync.WaitGroup
		var reqOK atomic.Int32
		for i := range workers {
			reqWG.Add(1)
			go func(i int) {
				defer reqWG.Done()
				res, err := reqStore.Reserve(ctx, fmt.Sprintf("req-%d", i), "echo", "m", 1, 1, 0, now, time.Minute)
				if err == nil {
					reqOK.Add(1)
					_, _ = res.Settle(ctx, 1, 0)
				} else if !errors.Is(err, ErrAccountQuotaExceeded) {
					t.Errorf("unexpected Reserve error: %v", err)
				}
			}(i)
		}
		reqWG.Wait()
		if reqOK.Load() != 2 {
			t.Fatalf("allowed requests = %d, want 2", reqOK.Load())
		}
		reqSnap, _ := reqStore.Snapshot(ctx)
		if reqSnap.Usage.RequestsUsed != 2 || reqSnap.Usage.PendingCount != 0 {
			t.Fatalf("request snapshot = %+v", reqSnap.Usage)
		}

		toolStore, _ := newStore(t, AccountQuotaPolicy{Enabled: true, Window: "day", MaxToolCalls: 2})
		var toolWG sync.WaitGroup
		var toolOK atomic.Int32
		tools := make(chan *AccountQuotaToolReservation, workers)
		for i := range workers {
			toolWG.Add(1)
			go func(i int) {
				defer toolWG.Done()
				res, err := toolStore.ReserveTool(ctx, fmt.Sprintf("tool-%d", i), now, time.Minute)
				if err == nil {
					toolOK.Add(1)
					tools <- res
					return
				}
				if !errors.Is(err, ErrAccountQuotaExceeded) {
					t.Errorf("unexpected ReserveTool error: %v", err)
				}
			}(i)
		}
		toolWG.Wait()
		close(tools)
		if toolOK.Load() != 2 {
			t.Fatalf("allowed tool calls = %d, want 2", toolOK.Load())
		}
		var settled atomic.Int32
		for res := range tools {
			if settled.Add(1) == 1 {
				if err := res.Settle(ctx, true); err != nil {
					t.Fatalf("tool settle used: %v", err)
				}
			} else {
				if err := res.Release(ctx); err != nil {
					t.Fatalf("tool release: %v", err)
				}
				// Release/Settle 幂等。
				if err := res.Settle(ctx, true); err != nil {
					t.Fatalf("idempotent tool release: %v", err)
				}
			}
		}
		toolSnap, _ := toolStore.Snapshot(ctx)
		if toolSnap.Usage.ToolCallsUsed != 1 || toolSnap.Usage.PendingCount != 0 {
			t.Fatalf("tool snapshot = %+v, want 1 used (one released)", toolSnap.Usage)
		}
		if _, err := toolStore.ReserveTool(ctx, "tool-next", now, time.Minute); err != nil {
			t.Fatalf("ReserveTool after release should succeed: %v", err)
		}
		if _, err := toolStore.ReserveTool(ctx, "tool-over", now, time.Minute); !errors.Is(err, ErrAccountQuotaExceeded) {
			t.Fatalf("ReserveTool over limit err = %v, want ErrAccountQuotaExceeded", err)
		}
	})

	t.Run("cost limit request refund and cancellation", func(t *testing.T) {
		store, _ := newStore(t, AccountQuotaPolicy{Enabled: true, Window: "day", MaxCost: 0.1})
		res, err := store.Reserve(ctx, "cost-1", "echo", "m", 10, 20, 1.0, now, time.Minute)
		if err != nil {
			t.Fatalf("Reserve cost: %v", err)
		}
		if res.CostReserved <= 0 {
			t.Fatalf("cost reserved = %v, want >0", res.CostReserved)
		}
		// 取消/失败释放全额退还 token/cost/request 计数。
		rel, err := res.Release(ctx)
		if err != nil {
			t.Fatalf("Release: %v", err)
		}
		if rel.Recovered {
			t.Fatalf("Release recovered = true for live reservation: %+v", rel)
		}
		snap, _ := store.Snapshot(ctx)
		if snap.Usage.TokensUsed != 0 || snap.Usage.CostUsed != 0 || snap.Usage.RequestsUsed != 0 || snap.Usage.PendingCount != 0 {
			t.Fatalf("snapshot after release = %+v", snap.Usage)
		}
		// 释放后费用额度完全恢复。
		res2, err := store.Reserve(ctx, "cost-2", "echo", "m", 10, 20, 1.0, now, time.Minute)
		if err != nil {
			t.Fatalf("Reserve after release: %v", err)
		}
		if res2.TokensReserved != 30 {
			t.Fatalf("reserved tokens = %d, want 30", res2.TokensReserved)
		}
		settlement, err := res2.Settle(ctx, 30, 0.03)
		if err != nil || settlement.Overrun {
			t.Fatalf("cost settle = (%+v, %v)", settlement, err)
		}
		// 超费用预留结算封顶并 Overrun。
		res3, err := store.Reserve(ctx, "cost-3", "echo", "m", 10, 20, 1.0, now, time.Minute)
		if err != nil {
			t.Fatalf("Reserve cost3: %v", err)
		}
		over, err := res3.Settle(ctx, 30, 0.9)
		if err != nil || !over.Overrun || over.ChargedCost > res3.CostReserved+1e-9 {
			t.Fatalf("cost overrun settle = (%+v, %v)", over, err)
		}
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.CostUsed > 0.1+1e-9 {
			t.Fatalf("cost used overspent: %+v", snap.Usage)
		}
	})
}

func TestAccountQuotaStoreWindowRolloverCleanupCorruptionAndBackends584(t *testing.T) {
	ctx := context.Background()
	t.Run("calendar and duration window rollover", func(t *testing.T) {
		current := time.Date(2026, 12, 19, 23, 59, 0, 0, time.UTC)
		store, err := NewAccountQuotaStore(state.NewMemory(), AccountQuotaPolicy{
			Enabled: true, Window: "day", MaxRequests: 2, MaxTokens: 1000,
		}, AccountQuotaStoreConfig{Now: func() time.Time { return current }})
		if err != nil {
			t.Fatal(err)
		}
		res, err := store.Reserve(ctx, "day-old", "echo", "m", 5, 5, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := res.Settle(ctx, 7, 0); err != nil {
			t.Fatal(err)
		}
		// 同一 UTC 日 23:59:59 仍属旧窗口，第二次请求后达到 limit=2。
		current = time.Date(2026, 12, 19, 23, 59, 59, 0, time.UTC)
		second, err := store.Reserve(ctx, "day-second", "echo", "m", 5, 5, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := second.Settle(ctx, 7, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Reserve(ctx, "day-full", "echo", "m", 5, 5, 0, current, time.Minute); !errors.Is(err, ErrAccountQuotaExceeded) {
			t.Fatalf("same day over limit err = %v", err)
		}
		// 次日 UTC 00:00 重置窗口。
		current = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		next, err := store.Reserve(ctx, "day-next", "echo", "m", 5, 5, 0, current, time.Minute)
		if err != nil {
			t.Fatalf("next UTC day Reserve: %v", err)
		}
		if _, err := next.Settle(ctx, 3, 0); err != nil {
			t.Fatal(err)
		}
		snap, _ := store.Snapshot(ctx)
		if snap.Usage.RequestsUsed != 1 || snap.Usage.TokensUsed != 3 || !snap.Usage.WindowStart.Equal(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("snapshot after day rollover = %+v", snap.Usage)
		}

		// 旧窗口的 stale reservation 在窗口推进后结算不得计入新窗口。
		oldRes, err := store.Reserve(ctx, "day-pending", "echo", "m", 5, 5, 0, current, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		current = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
		fresh, err := store.Reserve(ctx, "day-fresh", "echo", "m", 5, 5, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		staleSettle, err := oldRes.Settle(ctx, 50, 0)
		if err != nil {
			t.Fatalf("stale settle: %v", err)
		}
		if !staleSettle.WindowReset || staleSettle.ChargedTokens != 0 {
			t.Fatalf("stale settle = %+v, want WindowReset no charge", staleSettle)
		}
		if _, err := fresh.Settle(ctx, 4, 0); err != nil {
			t.Fatal(err)
		}
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.TokensUsed != 4 || snap.Usage.RequestsUsed != 1 {
			t.Fatalf("new window polluted by stale settle: %+v", snap.Usage)
		}

		// 月历窗口：月底 -> 次月 1 日重置。
		current = time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
		monthStore, err := NewAccountQuotaStore(state.NewMemory(), AccountQuotaPolicy{
			Enabled: true, Window: "month", MaxRequests: 1,
		}, AccountQuotaStoreConfig{Now: func() time.Time { return current }})
		if err != nil {
			t.Fatal(err)
		}
		m1, err := monthStore.Reserve(ctx, "month-1", "echo", "m", 1, 1, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = m1.Settle(ctx, 1, 0)
		current = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := monthStore.Reserve(ctx, "month-2", "echo", "m", 1, 1, 0, current, time.Minute); err != nil {
			t.Fatalf("month rollover Reserve: %v", err)
		}

		// 固定时长窗口 1h 自首用起算，边界前拒绝追加超限、边界后重置。
		current = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		durStore, err := NewAccountQuotaStore(state.NewMemory(), AccountQuotaPolicy{
			Enabled: true, Window: "1h", MaxRequests: 1,
		}, AccountQuotaStoreConfig{Now: func() time.Time { return current }})
		if err != nil {
			t.Fatal(err)
		}
		d1, err := durStore.Reserve(ctx, "dur-1", "echo", "m", 1, 1, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = d1.Settle(ctx, 1, 0)
		current = time.Date(2026, 12, 19, 10, 59, 59, 0, time.UTC)
		if _, err := durStore.Reserve(ctx, "dur-full", "echo", "m", 1, 1, 0, current, time.Minute); !errors.Is(err, ErrAccountQuotaExceeded) {
			t.Fatalf("duration window before boundary err = %v", err)
		}
		current = time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
		if _, err := durStore.Reserve(ctx, "dur-2", "echo", "m", 1, 1, 0, current, time.Minute); err != nil {
			t.Fatalf("duration window at boundary Reserve: %v", err)
		}
	})

	t.Run("renew cleanup expired pending and reset epoch", func(t *testing.T) {
		current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		store, err := NewAccountQuotaStore(state.NewMemory(), AccountQuotaPolicy{
			Enabled: true, Window: "day", MaxTokens: 1000, MaxRequests: 10, MaxToolCalls: 10,
		}, AccountQuotaStoreConfig{Now: func() time.Time { return current }})
		if err != nil {
			t.Fatal(err)
		}
		res, err := store.Reserve(ctx, "renew-1", "echo", "m", 10, 20, 0, current, 60*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		toolRes, err := store.ReserveTool(ctx, "tool-expire", current, 60*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		current = current.Add(45 * time.Second)
		if err := res.Renew(ctx, 60*time.Second); err != nil {
			t.Fatalf("Renew: %v", err)
		}
		// 原 TTL 过期点（+60s）之后、续期点（+105s）之前仍有效。
		current = current.Add(20 * time.Second)
		clean, err := store.Cleanup(ctx, current, 30*24*time.Hour, 100)
		if err != nil || clean.ReleasedPending != 1 { // tool pending expired at +60s, turn renewed until +105s
			t.Fatalf("Cleanup at +65s = (%+v, %v), want 1 released tool pending", clean, err)
		}
		snap, _ := store.Snapshot(ctx)
		if snap.Usage.RequestsUsed != 1 || snap.Usage.ToolCallsUsed != 0 || snap.Usage.PendingCount != 1 {
			t.Fatalf("snapshot after partial expiry = %+v", snap.Usage)
		}
		if err := toolRes.Release(ctx); err != nil {
			t.Fatalf("expired tool release should be safe no-op: %v", err)
		}
		// 续期预留仍可结算；之后清理不释放。
		current = current.Add(20 * time.Second)
		settled, err := res.Settle(ctx, 12, 0)
		if err != nil || settled.Recovered || settled.ChargedTokens != 12 {
			t.Fatalf("renewed settle = (%+v, %v)", settled, err)
		}
		if err := res.Renew(ctx, time.Minute); !errors.Is(err, ErrAccountQuotaReservationExpired) {
			t.Fatalf("Renew after settle = %v, want expired", err)
		}
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.PendingCount != 0 || snap.Usage.TokensUsed != 12 || snap.Usage.ToolCallsUsed != 0 {
			t.Fatalf("snapshot after renew/cleanup = %+v", snap.Usage)
		}

		// 未释放 pending 过期清理；ResetUsage 让在途旧预留失效。
		pending, err := store.Reserve(ctx, "expire-pending", "echo", "m", 10, 20, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		_ = pending
		current = current.Add(2 * time.Minute)
		clean, err = store.Cleanup(ctx, current, 0, 100)
		if err != nil || clean.ReleasedPending != 1 {
			t.Fatalf("Cleanup expired pending = (%+v, %v)", clean, err)
		}
		snap, _ = store.Snapshot(ctx)
		if snap.Usage.PendingCount != 0 || snap.Usage.TokensUsed != 12 || snap.Usage.RequestsUsed != 1 {
			t.Fatalf("snapshot after expired turn release = %+v", snap.Usage)
		}
		inFlight, err := store.Reserve(ctx, "inflight", "echo", "m", 10, 20, 0, current, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		changed, err := store.ResetUsage(ctx)
		if err != nil || !changed {
			t.Fatalf("ResetUsage = (%v, %v)", changed, err)
		}
		afterReset, err := store.Snapshot(ctx)
		if err != nil || afterReset.Usage.TokensUsed != 0 || afterReset.Usage.RequestsUsed != 0 || afterReset.Usage.PendingCount != 0 {
			t.Fatalf("snapshot after ResetUsage = (%+v, %v)", afterReset.Usage, err)
		}
		stale, err := inFlight.Settle(ctx, 30, 0)
		if err != nil || !stale.WindowReset || stale.ChargedTokens != 0 {
			t.Fatalf("in-flight settle after ResetUsage = (%+v, %v)", stale, err)
		}
		afterStale, _ := store.Snapshot(ctx)
		if afterStale.Usage.TokensUsed != 0 || afterStale.Usage.RequestsUsed != 0 {
			t.Fatalf("reset usage resurrected by in-flight settle: %+v", afterStale.Usage)
		}
	})

	t.Run("policy override corrupt records and store failures", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		base := state.NewMemory()
		store, err := NewAccountQuotaStore(base, AccountQuotaPolicy{Enabled: false, Window: "day"}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		// 配置禁用且无覆盖：Reserve/ReserveTool 不写任何状态。
		noop, err := store.Reserve(ctx, "noop", "echo", "m", 1, 1, 0, now, time.Minute)
		if err != nil || noop == nil {
			t.Fatalf("noop Reserve = (%v, %v)", noop, err)
		}
		if _, err := noop.Settle(ctx, 10, 10); err != nil {
			t.Fatalf("noop Settle: %v", err)
		}
		if keys := stateHasNonEmptyNamespace(t, base, AccountQuotaNamespace); len(keys) != 0 {
			t.Fatalf("disabled quota wrote state: %v", keys)
		}
		if err := noop.Renew(ctx, time.Minute); err != nil {
			t.Fatalf("noop Renew: %v", err)
		}
		// 管理员覆盖启用并设置限制（PolicySource=override）。
		override, err := store.UpdatePolicy(ctx, func(policy *AccountQuotaPolicy) error {
			policy.Enabled = true
			policy.Window = "day"
			policy.MaxTokens = 50
			policy.MaxRequests = 2
			policy.UpdatedBy = "admin"
			return nil
		})
		if err != nil || !override.Enabled || override.MaxTokens != 50 {
			t.Fatalf("UpdatePolicy = (%+v, %v)", override, err)
		}
		policy, source, err := store.EffectivePolicy(ctx)
		if err != nil || source != "override" || policy.MaxTokens != 50 {
			t.Fatalf("EffectivePolicy = (%+v, %q, %v)", policy, source, err)
		}
		if _, err := store.UpdatePolicy(ctx, func(policy *AccountQuotaPolicy) error {
			policy.Enabled = true
			policy.MaxTokens = 0
			policy.MaxRequests = 0
			policy.MaxCost = 0
			policy.MaxToolCalls = 0
			return nil
		}); !errors.Is(err, ErrInvalidAccountQuota) {
			t.Fatalf("invalid policy update err = %v, want ErrInvalidAccountQuota", err)
		}
		// 损坏 usage：fail closed，其他 accounts 不受影响，ResetUsage/Cleanup 可修复。
		if err := base.Put(ctx, AccountQuotaNamespace, accountQuotaUsageKey, []byte("{bad-usage")); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Reserve(ctx, "corrupt", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaCorrupt) {
			t.Fatalf("corrupt usage Reserve err = %v, want ErrAccountQuotaCorrupt", err)
		}
		if _, err := base.Get(ctx, AccountQuotaNamespace, accountQuotaUsageKey); err != nil {
			t.Fatalf("corrupt record was mutated: %v", err)
		}
		changed, err := store.ResetUsage(ctx)
		if err != nil || !changed {
			t.Fatalf("ResetUsage corrupt = (%v, %v)", changed, err)
		}
		if _, err := store.Reserve(ctx, "recovered", "echo", "m", 1, 1, 0, now, time.Minute); err != nil {
			t.Fatalf("Reserve after corrupt reset: %v", err)
		}
		// 损坏 policy：fail closed；UpdatePolicy 以默认值为基础修复，ResetPolicy 清除覆盖。
		if err := base.Put(ctx, AccountQuotaNamespace, accountQuotaPolicyKey, []byte("{bad-policy")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.EffectivePolicy(ctx); !errors.Is(err, ErrAccountQuotaCorrupt) {
			t.Fatalf("corrupt policy EffectivePolicy err = %v", err)
		}
		if _, err := store.Reserve(ctx, "policy-corrupt", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaCorrupt) {
			t.Fatalf("corrupt policy Reserve err = %v", err)
		}
		if _, err := store.UpdatePolicy(ctx, func(policy *AccountQuotaPolicy) error {
			policy.Enabled = true
			policy.MaxRequests = 3
			return nil
		}); err != nil {
			t.Fatalf("UpdatePolicy repair: %v", err)
		}
		if changed, err := store.ResetPolicy(ctx); err != nil || !changed {
			t.Fatalf("ResetPolicy = (%v, %v)", changed, err)
		}
		policy, source, err = store.EffectivePolicy(ctx)
		if err != nil || source != "config" || policy.Enabled {
			t.Fatalf("EffectivePolicy after reset = (%+v, %q, %v)", policy, source, err)
		}
		// 不兼容版本。
		if _, err := store.UpdatePolicy(ctx, func(policy *AccountQuotaPolicy) error {
			policy.Enabled = true
			policy.MaxRequests = 2
			return nil
		}); err != nil {
			t.Fatalf("UpdatePolicy before incompatible test: %v", err)
		}
		if err := base.Put(ctx, AccountQuotaNamespace, accountQuotaUsageKey, []byte(`{"schema_version":99,"scope":"account","epoch":1}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Reserve(ctx, "incompatible", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaIncompatible) {
			t.Fatalf("incompatible record err = %v", err)
		}
		cleanup, err := store.Cleanup(ctx, now, time.Hour, 10)
		if err != nil || cleanup.CorruptDeleted != 1 {
			t.Fatalf("Cleanup corrupt = (%+v, %v)", cleanup, err)
		}
		// 存储读写失败 fail closed 且错误文本不泄漏底层信息。
		faulty := newFaultStore(state.NewMemory())
		faultStore, err := NewAccountQuotaStore(faulty, AccountQuotaPolicy{Enabled: true, Window: "day", MaxTokens: 100}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		faulty.setWriteError(AccountQuotaNamespace, errors.New("disk failed SECRET-584-WRITE"))
		if _, err := faultStore.Reserve(ctx, "fault-write", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaStorage) || strings.Contains(err.Error(), "SECRET-584-WRITE") {
			t.Fatalf("write failure err = %v", err)
		}
		faulty.setWriteError(AccountQuotaNamespace, nil)
		faulty.setReadError(AccountQuotaNamespace, errors.New("read failed SECRET-584-READ"))
		if _, err := faultStore.Reserve(ctx, "fault-read", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaStorage) || strings.Contains(err.Error(), "SECRET-584-READ") {
			t.Fatalf("read failure err = %v", err)
		}
		faulty.setReadError(AccountQuotaNamespace, nil)
		// CAS 始终失败 -> ErrAccountQuotaConflict。
		conflict, err := NewAccountQuotaStore(&quotaCASConflictStore{Store: state.NewMemory()}, AccountQuotaPolicy{Enabled: true, Window: "day", MaxTokens: 100}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conflict.Reserve(ctx, "conflict", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaConflict) {
			t.Fatalf("CAS conflict err = %v, want ErrAccountQuotaConflict", err)
		}
		// 多账号 Scoped 隔离：A 的损坏/用量不影响 B。
		shared := state.NewMemory()
		storeA, _ := NewAccountQuotaStore(state.Scoped(shared, "t/p/a"), AccountQuotaPolicy{Enabled: true, Window: "day", MaxRequests: 1}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		storeB, _ := NewAccountQuotaStore(state.Scoped(shared, "t/p/b"), AccountQuotaPolicy{Enabled: true, Window: "day", MaxRequests: 1}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
		if _, err := storeA.Reserve(ctx, "a-1", "echo", "m", 1, 1, 0, now, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := storeA.Reserve(ctx, "a-2", "echo", "m", 1, 1, 0, now, time.Minute); !errors.Is(err, ErrAccountQuotaExceeded) {
			t.Fatalf("account A second reserve err = %v", err)
		}
		if _, err := storeB.Reserve(ctx, "b-1", "echo", "m", 1, 1, 0, now, time.Minute); err != nil {
			t.Fatalf("account B affected by A quota: %v", err)
		}
	})

	t.Run("store backend parity and encryption", func(t *testing.T) {
		type backend struct {
			name string
			open func(t *testing.T) (state.Store, state.Store)
		}
		backends := []backend{
			{"memory", func(t *testing.T) (state.Store, state.Store) { s := state.NewMemory(); return s, s }},
			{"file", func(t *testing.T) (state.Store, state.Store) {
				s, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
				if err != nil {
					t.Fatalf("filestore.Open: %v", err)
				}
				return s, s
			}},
			{"sqlite", func(t *testing.T) (state.Store, state.Store) {
				s, err := sqlitestore.Open(sqlitestore.Config{Path: t.TempDir() + string(os.PathSeparator) + "quota.db"})
				if err != nil {
					t.Fatalf("sqlitestore.Open: %v", err)
				}
				t.Cleanup(func() { _ = s.Close() })
				return s, s
			}},
			{"encrypted", func(t *testing.T) (state.Store, state.Store) {
				ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte("0123456789abcdef0123456789abcdef")})
				if err != nil {
					t.Fatalf("NewKeyring: %v", err)
				}
				inner := state.NewMemory()
				enc, err := encrypted.New(inner, encrypted.Config{Scope: "t/p/a", Keyring: ring})
				if err != nil {
					t.Fatalf("encrypted.New: %v", err)
				}
				return enc, inner
			}},
			{"redis", func(t *testing.T) (state.Store, state.Store) {
				url := os.Getenv("REDIS_URL")
				if url == "" {
					t.Skip("REDIS_URL not set; Redis account quota backend integration skipped")
				}
				s := openRedisTestStore(t, url)
				return s, s
			}},
		}
		for _, tc := range backends {
			t.Run(tc.name, func(t *testing.T) {
				store, raw := tc.open(t)
				now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
				q, err := NewAccountQuotaStore(store, AccountQuotaPolicy{Enabled: true, Window: "day", MaxRequests: 3}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
				if err != nil {
					t.Fatal(err)
				}
				ctx := context.Background()
				const secretID = "quota-secret-reservation-id-584"
				res, err := q.Reserve(ctx, secretID, "echo", "m", 5, 5, 0, now, time.Minute)
				if err != nil {
					t.Fatalf("Reserve: %v", err)
				}
				if tc.name == "encrypted" {
					rawBytes, err := raw.Get(ctx, AccountQuotaNamespace, accountQuotaUsageKey)
					if err != nil {
						t.Fatalf("raw encrypted Get: %v", err)
					}
					if bytes.Contains(rawBytes, []byte(secretID)) {
						t.Fatalf("encrypted quota state leaked reservation id/plaintext")
					}
				}
				settlement, err := res.Settle(ctx, 8, 0)
				if err != nil || settlement.ChargedTokens != 8 {
					t.Fatalf("Settle = (%+v, %v)", settlement, err)
				}
				snap, err := q.Snapshot(ctx)
				if err != nil || snap.Usage.TokensUsed != 8 || snap.Usage.RequestsUsed != 1 || snap.Usage.PendingCount != 0 {
					t.Fatalf("Snapshot = (%+v, %v)", snap.Usage, err)
				}
				// 重启/新 Store 实例读取持久化用量。
				reloaded, err := NewAccountQuotaStore(store, AccountQuotaPolicy{Enabled: true, Window: "day", MaxRequests: 3}, AccountQuotaStoreConfig{Now: func() time.Time { return now }})
				if err != nil {
					t.Fatal(err)
				}
				// 并发预留 CAS 平价：同一记录只允许多次成功由 limit 决定。
				var wg sync.WaitGroup
				var ok atomic.Int32
				for i := range 8 {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						_, err := reloaded.Reserve(ctx, fmt.Sprintf("parity-%d", i), "echo", "m", 1, 1, 0, now, time.Minute)
						if err == nil {
							ok.Add(1)
						} else if !errors.Is(err, ErrAccountQuotaExceeded) {
							t.Errorf("unexpected reserve error: %v", err)
						}
					}(i)
				}
				wg.Wait()
				if ok.Load() != 2 { // 已使用 1 次请求，limit=3
					t.Fatalf("parity concurrent allowed = %d, want 2", ok.Load())
				}
				if changed, err := reloaded.ResetUsage(ctx); err != nil || !changed {
					t.Fatalf("ResetUsage = (%v, %v)", changed, err)
				}
				after, _ := reloaded.Snapshot(ctx)
				if after.Usage.RequestsUsed != 0 || after.Usage.TokensUsed != 0 {
					t.Fatalf("snapshot after reset = %+v", after.Usage)
				}
			})
		}
	})
}

type quotaCASConflictStore struct {
	state.Store
}

func (s *quotaCASConflictStore) CAS(context.Context, string, string, []byte, []byte) (bool, error) {
	return false, nil
}

func TestAIAccountQuotaDisabledDefaultAndCommands584(t *testing.T) {
	ctx := context.Background()
	t.Run("disabled default writes nothing", func(t *testing.T) {
		store := state.NewMemory()
		eng, _, em, p := startSessionHost(t, map[string]any{
			"provider": "echo",
			"stream":   false,
			"quota":    map[string]any{"enabled": false, "max_tokens": 10, "max_requests": 1},
		}, nil, store, nil)
		grantPermission(t, eng, em, "u", permissionUse)
		em.reset()
		processEvent(t, eng, em, aiEvent("disabled-quota", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "echo: hi") {
			t.Fatalf("disabled quota reply = %q", em.text())
		}
		if keys := stateHasNonEmptyNamespace(t, store, AccountQuotaNamespace); len(keys) != 0 {
			t.Fatalf("disabled quota wrote state: %v", keys)
		}
		stats := p.PluginStats()
		if stats.Metrics["account_quota_denied"] != 0 || stats.Metrics["account_quota_tokens_used"] != 0 {
			t.Fatalf("disabled quota metrics = %+v", stats.Metrics)
		}
	})

	t.Run("admin commands permission audit limits and reset", func(t *testing.T) {
		store := state.NewMemory()
		eng, _, em, p := startSessionHost(t, map[string]any{
			"provider": "echo",
			"stream":   false,
			"session":  map[string]any{"enabled": false, "cost_per_1k_tokens": 0.01},
			"quota":    map[string]any{"enabled": false, "window": "day"},
		}, nil, store, nil)
		grantPermission(t, eng, em, "u", permissionUse)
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
		findQuotaAudit := func(records []plugin.AuditRecord, sub, status string) bool {
			for _, rec := range records {
				if rec.Action == "ai.quota" && rec.Content == sub && rec.Meta["status"] == status {
					return true
				}
			}
			return false
		}

		// 非 admin 被拒绝并审计 denied。
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-denied", "g", "u", "/ai quota show"))
		if !strings.Contains(em.text(), "admin") {
			t.Fatalf("non-admin quota reply = %q", em.text())
		}
		if !findQuotaAudit(takeAudits(), "show", "denied") {
			t.Fatal("missing quota denied audit")
		}
		// 零限制下 enable 拒绝。
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-enable-bad", "g", "admin", "/ai quota enable"))
		if !strings.Contains(em.text(), "配额配置无效") && !strings.Contains(em.text(), "至少一个") && !strings.Contains(em.text(), "at least one") {
			t.Fatalf("enable with no limits reply = %q", em.text())
		}
		if !findQuotaAudit(takeAudits(), "enable", "error") {
			t.Fatal("missing invalid enable audit")
		}
		// 设置限制并启用。
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-limits", "g", "admin", "/ai quota limits 100 0.5 5 2 day"))
		if !strings.Contains(em.text(), "限制已更新") || !strings.Contains(em.text(), "tokens=100") {
			t.Fatalf("quota limits reply = %q", em.text())
		}
		if !findQuotaAudit(takeAudits(), "limits", "ok") {
			t.Fatal("missing quota limits ok audit")
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-enable", "g", "admin", "/ai quota enable"))
		if !strings.Contains(em.text(), "已启用") {
			t.Fatalf("quota enable reply = %q", em.text())
		}
		if !findQuotaAudit(takeAudits(), "enable", "ok") {
			t.Fatal("missing quota enable ok audit")
		}
		// 非法输入拒绝且不改变策略。
		for _, cmd := range []string{
			"/ai quota window 0s",
			"/ai quota tokens -1",
			"/ai quota requests abc",
			"/ai quota tools -2",
			"/ai quota limits 0 0 0 0",
			"/ai quota nope",
		} {
			em.reset()
			processEvent(t, eng, em, aiEvent("quota-invalid", "g", "admin", cmd))
			if strings.Contains(em.text(), "已更新") || strings.Contains(em.text(), "已启用") {
				t.Fatalf("invalid command %q accepted: %q", cmd, em.text())
			}
		}
		takeAudits()
		// 请求产生用量，show/status 报告 limits+usage。
		provider := &usageProvider{reply: "quota-reply", usageTokens: 25}
		p.provider = provider
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-turn", "chat-a", "u", "/ai hi"))
		if !strings.Contains(em.text(), "quota-reply") {
			t.Fatalf("quota turn reply = %q", em.text())
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-show", "g", "admin", "/ai quota show"))
		if !strings.Contains(em.text(), "enabled=true") || !strings.Contains(em.text(), "tokens=25") || !strings.Contains(em.text(), "requests=1") || !strings.Contains(em.text(), "window=day") {
			t.Fatalf("quota show reply = %q", em.text())
		}
		if !findQuotaAudit(takeAudits(), "show", "ok") {
			t.Fatal("missing quota show ok audit")
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-status", "g", "admin", "/ai status"))
		if !strings.Contains(em.text(), "account_quota.enabled=true") || !strings.Contains(em.text(), "account_quota.max_tokens=100") ||
			!strings.Contains(em.text(), "account_quota.usage_tokens=25") || !strings.Contains(em.text(), "account_quota.usage_requests=1") {
			t.Fatalf("status missing quota lines: %q", em.text())
		}
		// reset-usage 清零但保留限制覆盖。
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-reset-usage", "g", "admin", "/ai quota reset-usage"))
		if !strings.Contains(em.text(), "用量已重置") {
			t.Fatalf("reset-usage reply = %q", em.text())
		}
		status, err := p.AccountQuota(ctx)
		if err != nil || status.Usage.TokensUsed != 0 || !status.Policy.Enabled || status.Policy.MaxTokens != 100 {
			t.Fatalf("status after reset-usage = (%+v, %v)", status, err)
		}
		// reset-limits 恢复配置默认（disabled），reset 清理全部。
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-reset-limits", "g", "admin", "/ai quota reset-limits"))
		if !strings.Contains(em.text(), "覆盖已清除") {
			t.Fatalf("reset-limits reply = %q", em.text())
		}
		status, _ = p.AccountQuota(ctx)
		if status.PolicySource != "config" || status.Policy.Enabled {
			t.Fatalf("status after reset-limits = %+v", status)
		}
		// limits 单字段命令与 cleanup/erase。
		for _, cmd := range []string{"/ai quota tokens 50", "/ai quota cost 0.25", "/ai quota requests 3", "/ai quota tools 4", "/ai quota window 2h"} {
			em.reset()
			processEvent(t, eng, em, aiEvent("quota-single", "g", "admin", cmd))
			if !strings.Contains(em.text(), "已更新") {
				t.Fatalf("single quota command %q reply = %q", cmd, em.text())
			}
		}
		status, _ = p.AccountQuota(ctx)
		if status.Policy.MaxTokens != 50 || status.Policy.MaxCost != 0.25 || status.Policy.MaxRequests != 3 || status.Policy.MaxToolCalls != 4 || status.Policy.Window != "2h0m0s" {
			t.Fatalf("policy after single commands = %+v", status.Policy)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-cleanup", "g", "admin", "/ai quota cleanup"))
		if !strings.Contains(em.text(), "清理完成") {
			t.Fatalf("quota cleanup reply = %q", em.text())
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-erase", "g", "admin", "/ai quota erase"))
		if !strings.Contains(em.text(), "已擦除") {
			t.Fatalf("quota erase reply = %q", em.text())
		}
		if keys := stateHasNonEmptyNamespace(t, store, AccountQuotaNamespace); len(keys) != 0 {
			t.Fatalf("quota state remains after erase: %v", keys)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-reset-all", "g", "admin", "/ai quota reset"))
		if !strings.Contains(em.text(), "已重置") {
			t.Fatalf("quota reset reply = %q", em.text())
		}
		if p.metrics.quotaUpdates.Load() < 5 {
			t.Fatalf("quota_updates metric = %d, want >=5", p.metrics.quotaUpdates.Load())
		}
	})
}

func TestAIAccountQuotaIntegrationConcurrencyCombinedToolQuotaRestart584(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return current }

	t.Run("multi-chat concurrency exact allowance metrics audit combined per-chat and restart", func(t *testing.T) {
		store := state.NewMemory()
		baseCfg := map[string]any{
			"provider": "echo",
			"stream":   false,
			"session": map[string]any{
				"enabled":            false,
				"cleanup_interval":   "0s",
				"cost_per_1k_tokens": 0.01,
			},
			"quota": map[string]any{
				"enabled":        true,
				"window":         "day",
				"max_tokens":     10000,
				"max_cost":       10.0,
				"max_requests":   3,
				"max_tool_calls": 10,
			},
		}
		eng, h, em, p := startSessionHost(t, baseCfg, nil, store, nil)
		p.now = nowFn
		var auditMu sync.Mutex
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) {
			auditMu.Lock()
			audits = append(audits, record)
			auditMu.Unlock()
		}
		grantPermission(t, eng, em, "u", permissionUse)
		provider := &usageProvider{reply: "quota-ok", usageTokens: 10}
		p.provider = provider

		const workers = 6
		type result struct {
			chat string
			text string
			err  error
		}
		results := make(chan result, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				chat := fmt.Sprintf("chat-%d", i)
				em := &captureEmitter{}
				ev := aiEvent(fmt.Sprintf("concurrent-%d", i), chat, "u", "/ai hello")
				err := eng.Process(engine.WithEmitter(context.Background(), em), ev)
				results <- result{chat: chat, text: em.text(), err: err}
			}(i)
		}
		wg.Wait()
		close(results)
		okCount, deniedCount := 0, 0
		for res := range results {
			if res.err != nil {
				t.Fatalf("chat %s Process error: %v", res.chat, res.err)
			}
			if strings.Contains(res.text, "quota-ok") {
				okCount++
			} else if strings.Contains(res.text, "账号配额不足") {
				deniedCount++
			} else {
				t.Fatalf("chat %s unexpected reply: %q", res.chat, res.text)
			}
		}
		if okCount != 3 || deniedCount != 3 {
			t.Fatalf("concurrent quota results ok=%d denied=%d, want 3/3", okCount, deniedCount)
		}
		calls, _ := provider.snapshot()
		if calls != 3 {
			t.Fatalf("provider calls = %d, want 3 (denied requests must not reach provider)", calls)
		}
		status, err := p.AccountQuota(ctx)
		if err != nil || status.Usage.RequestsUsed != 3 || status.Usage.TokensUsed != 30 || status.Usage.PendingCount != 0 {
			t.Fatalf("account quota status = (%+v, %v)", status, err)
		}
		stats := p.PluginStats()
		if stats.Metrics["account_quota_denied"] < 3 || stats.Metrics["account_quota_requests_used"] != 3 ||
			stats.Metrics["account_quota_tokens_used"] != 30 || stats.Metrics["account_quota_enabled"] != 1 {
			t.Fatalf("quota metrics = %+v", stats.Metrics)
		}
		auditMu.Lock()
		quotaDeniedAudits := 0
		for _, rec := range audits {
			if rec.Action == "ai.quota" && rec.Meta["status"] == "denied" && rec.Content == "turn" {
				quotaDeniedAudits++
			}
		}
		auditMu.Unlock()
		if quotaDeniedAudits != 3 {
			t.Fatalf("quota denied audit count = %d, want 3", quotaDeniedAudits)
		}

		// 组合每会话预算：每会话预算拒绝不消耗账号配额请求数。
		processEvent(t, eng, em, aiEvent("reset-usage-1", "admin-chat", "admin", "/ai quota reset-usage"))
		processEvent(t, eng, em, aiEvent("policy-a-enable", "budget-chat", "admin", "/ai policy enable"))
		processEvent(t, eng, em, aiEvent("policy-a-budget", "budget-chat", "admin", "/ai policy budget 10"))
		provider2 := &usageProvider{reply: "combined-ok", usageTokens: 10}
		p.provider = provider2
		em.reset()
		processEvent(t, eng, em, aiEvent("combined-1", "budget-chat", "u", "/ai hi"))
		if !strings.Contains(em.text(), "combined-ok") {
			t.Fatalf("combined first reply = %q", em.text())
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("combined-2", "budget-chat", "u", "/ai hi again"))
		if !strings.Contains(em.text(), "预算不足") {
			t.Fatalf("per-chat budget denial reply = %q", em.text())
		}
		status, _ = p.AccountQuota(ctx)
		if status.Usage.RequestsUsed != 1 || status.Usage.TokensUsed != 10 {
			t.Fatalf("account quota after per-chat denial = %+v, want 1 request / 10 tokens", status.Usage)
		}
		// 账号配额耗尽时即使每会话预算充足也拒绝。
		processEvent(t, eng, em, aiEvent("quota-request-2", "other-1", "u", "/ai hi"))
		processEvent(t, eng, em, aiEvent("quota-request-3", "other-2", "u", "/ai hi"))
		beforeCalls, _ := provider2.snapshot()
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-combined-denied", "other-3", "u", "/ai hi"))
		if !strings.Contains(em.text(), "账号配额不足") {
			t.Fatalf("account quota combined denial reply = %q", em.text())
		}
		afterCalls, _ := provider2.snapshot()
		if afterCalls != beforeCalls {
			t.Fatalf("account quota denied request still called provider: %d -> %d", beforeCalls, afterCalls)
		}

		// 重启保留用量/策略；新 Host 继续拒绝直到管理员重置。
		if err := h.Stop(ctx); err != nil {
			t.Fatalf("Stop host1: %v", err)
		}
		newCfg := map[string]any{
			"provider": "echo",
			"stream":   false,
			"session":  map[string]any{"enabled": false, "cleanup_interval": "0s", "cost_per_1k_tokens": 0.01},
			"quota": map[string]any{
				"enabled":      true,
				"window":       "day",
				"max_tokens":   10000,
				"max_cost":     10.0,
				"max_requests": 3,
			},
		}
		eng2, h2, em2, p2 := startSessionHost(t, newCfg, nil, store, nil)
		p2.now = nowFn
		grantPermission(t, eng2, em2, "u", permissionUse)
		provider3 := &usageProvider{reply: "after-restart", usageTokens: 5}
		p2.provider = provider3
		em2.reset()
		processEvent(t, eng2, em2, aiEvent("restart-denied", "new-chat", "u", "/ai hi"))
		if !strings.Contains(em2.text(), "账号配额不足") {
			t.Fatalf("restart should preserve exhausted account quota: %q", em2.text())
		}
		em2.reset()
		processEvent(t, eng2, em2, aiEvent("restart-reset", "admin-chat", "admin", "/ai quota reset-usage"))
		em2.reset()
		processEvent(t, eng2, em2, aiEvent("restart-ok", "new-chat", "u", "/ai hi"))
		if !strings.Contains(em2.text(), "after-restart") {
			t.Fatalf("after admin reset restart reply = %q", em2.text())
		}
		status, err = p2.AccountQuota(ctx)
		if err != nil || status.Usage.RequestsUsed != 1 || status.Usage.TokensUsed != 5 {
			t.Fatalf("restart quota usage = (%+v, %v)", status, err)
		}
		if err := h2.Stop(ctx); err != nil {
			t.Fatalf("Stop host2: %v", err)
		}
	})

	t.Run("expired pending reservation recovered on restart cleanup", func(t *testing.T) {
		store := state.NewMemory()
		cfg := map[string]any{
			"provider": "echo",
			"stream":   false,
			"session":  map[string]any{"enabled": false, "cleanup_interval": "0s", "retention_days": 30},
			"quota":    map[string]any{"enabled": true, "window": "day", "max_requests": 1},
		}
		eng, h, em, p := startSessionHost(t, cfg, nil, store, nil)
		p.now = nowFn
		grantPermission(t, eng, em, "u", permissionUse)
		res, err := p.quotas.Reserve(ctx, "crash-pending", "echo", "m", 10, 20, 0, current, 2*time.Minute)
		if err != nil {
			t.Fatalf("simulate crashed reservation: %v", err)
		}
		_ = res
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		// 推进时钟超过 TTL，重启后显式清理应释放崩溃遗留 pending。
		current = current.Add(10 * time.Minute)
		eng2, h2, em2, p2 := startSessionHost(t, cfg, nil, store, nil)
		p2.now = nowFn
		if _, err := p2.CleanupExpired(ctx); err != nil {
			t.Fatalf("restart cleanup: %v", err)
		}
		grantPermission(t, eng2, em2, "u", permissionUse)
		status, err := p2.AccountQuota(ctx)
		if err != nil || status.Usage.PendingCount != 0 || status.Usage.RequestsUsed != 0 || status.Usage.TokensUsed != 0 {
			t.Fatalf("restart cleanup did not release expired pending: (%+v, %v)", status, err)
		}
		provider := &usageProvider{reply: "recovered", usageTokens: 4}
		p2.provider = provider
		em2.reset()
		processEvent(t, eng2, em2, aiEvent("recovered", "g", "u", "/ai hi"))
		if !strings.Contains(em2.text(), "recovered") {
			t.Fatalf("request after pending recovery = %q", em2.text())
		}
		if err := h2.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tool quota enforcement audit and no-reexecution", func(t *testing.T) {
		store := state.NewMemory()
		eng, h, em, p := startSessionHost(t, map[string]any{
			"provider":        "echo",
			"stream":          false,
			"max_tool_rounds": 3,
			"session":         map[string]any{"enabled": false, "cleanup_interval": "0s", "cost_per_1k_tokens": 0.01},
			"quota": map[string]any{
				"enabled":        true,
				"window":         "day",
				"max_tokens":     10000,
				"max_requests":   10,
				"max_tool_calls": 1,
			},
		}, nil, store, nil)
		p.now = nowFn
		var auditMu sync.Mutex
		var audits []plugin.AuditRecord
		p.audit = func(record plugin.AuditRecord) {
			auditMu.Lock()
			audits = append(audits, record)
			auditMu.Unlock()
		}
		var toolCalls atomic.Int32
		if err := p.registry.Register(coreai.Tool{Name: "probe", Permission: "ai.tool.probe"}, coreai.ToolExecutorFunc(func(context.Context, jsonx.RawMessage) (string, error) {
			toolCalls.Add(1)
			return "probe-result", nil
		})); err != nil {
			t.Fatal(err)
		}
		grantPermission(t, eng, em, "u", permissionUse)
		grantPermission(t, eng, em, "u", "ai.tool.probe")
		toolCallResponse := func(id string) coreai.Response {
			return coreai.Response{
				Message: coreai.Message{
					Role:      coreai.RoleAssistant,
					ToolCalls: []coreai.ToolCall{{ID: id, Name: "probe", Arguments: jsonx.RawMessage(`{}`)}},
				},
				Usage: coreai.Usage{TotalTokens: 5},
			}
		}
		finalResponse := func(text string) coreai.Response {
			return coreai.Response{Message: coreai.Message{Role: coreai.RoleAssistant, Content: text}, Usage: coreai.Usage{TotalTokens: 5}}
		}
		provider := &scriptedProvider{responses: []coreai.Response{
			toolCallResponse("call-1"), finalResponse("first-final"),
			toolCallResponse("call-2"), finalResponse("second-final"),
		}}
		p.provider = provider
		em.reset()
		processEvent(t, eng, em, aiEvent("tool-turn-1", "g", "u", "/ai run tool"))
		if !strings.Contains(em.text(), "first-final") {
			t.Fatalf("first tool turn reply = %q", em.text())
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("tool-turn-2", "g", "u", "/ai run tool again"))
		if !strings.Contains(em.text(), "second-final") {
			t.Fatalf("second tool turn reply = %q", em.text())
		}
		if toolCalls.Load() != 1 {
			t.Fatalf("executed tool calls = %d, want exactly 1 under max_tool_calls=1", toolCalls.Load())
		}
		lastReq, hasLast := provider.lastRequest()
		if !hasLast || !strings.Contains(allRequestText(lastReq), "账号工具调用配额不足") {
			t.Fatalf("provider did not receive quota denial tool result: %+v", lastReq.Messages)
		}
		status, err := p.AccountQuota(ctx)
		if err != nil || status.Usage.ToolCallsUsed != 1 || status.Usage.RequestsUsed != 2 || status.Usage.TokensUsed != 20 {
			t.Fatalf("tool quota usage = (%+v, %v), want tool_calls=1 requests=2 tokens=20", status, err)
		}
		stats := p.PluginStats()
		if stats.Metrics["account_quota_denied"] < 1 {
			t.Fatalf("tool quota denied metric = %v", stats.Metrics["account_quota_denied"])
		}
		auditMu.Lock()
		toolQuotaDenied, toolQuotaAudit := false, false
		for _, rec := range audits {
			if rec.Action == "ai.quota" && rec.Content == "tool" && rec.Meta["status"] == "denied" {
				toolQuotaDenied = true
			}
			if rec.Action == "ai.tool" && rec.Content == "probe" && rec.Meta["status"] == "quota_denied" {
				toolQuotaAudit = true
			}
		}
		auditMu.Unlock()
		if !toolQuotaDenied || !toolQuotaAudit {
			t.Fatalf("tool quota audits missing: quota=%v tool=%v", toolQuotaDenied, toolQuotaAudit)
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

type blockingTestProvider struct {
	entered chan struct{}
	once    sync.Once
}

func (p *blockingTestProvider) Chat(ctx context.Context, _ coreai.Request) (coreai.Response, error) {
	p.once.Do(func() { close(p.entered) })
	<-ctx.Done()
	return coreai.Response{}, ctx.Err()
}

func (p *blockingTestProvider) Stream(ctx context.Context, req coreai.Request, fn func(coreai.Delta) error) error {
	_, err := p.Chat(ctx, req)
	return err
}

func TestAIAccountQuotaCancellationProviderErrorRetryAndStoreFailure584(t *testing.T) {
	ctx := context.Background()
	current := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cfg := map[string]any{
		"provider": "echo",
		"stream":   false,
		"session":  map[string]any{"enabled": true, "history_limit": 10, "cleanup_interval": "0s", "cost_per_1k_tokens": 0.01},
		"quota": map[string]any{
			"enabled":        true,
			"window":         "day",
			"max_tokens":     10000,
			"max_requests":   10,
			"max_tool_calls": 10,
		},
	}

	t.Run("stop cancels and refunds reservation", func(t *testing.T) {
		// #729：仅迁移这条纯内存取消/退款子测试，验证 /ai stop 取消并退回预留。
		synctest.Test(t, func(t *testing.T) {
			store := state.NewMemory()
			eng, h, em, p := startSessionHost(t, cfg, nil, store, nil)
			p.now = func() time.Time { return current }
			grantPermission(t, eng, em, "u", permissionUse)
			blocking := &blockingTestProvider{entered: make(chan struct{})}
			p.provider = blocking
			done := make(chan error, 1)
			go func() {
				ev := aiEvent("slow-turn", "g", "u", "/ai slow")
				inner := &captureEmitter{}
				err := eng.Process(engine.WithEmitter(context.Background(), inner), ev)
				done <- err
			}()
			select {
			case <-blocking.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("provider did not start (deadlock guard)")
			}
			status, err := p.AccountQuota(ctx)
			if err != nil || status.Usage.PendingCount != 1 || status.Usage.RequestsUsed != 1 {
				t.Fatalf("mid-turn quota = (%+v, %v), want pending=1 requests=1", status.Usage, err)
			}
			// 通过 /ai stop 取消当前 chat 请求。
			stopEm := &captureEmitter{}
			if err := eng.Process(engine.WithEmitter(context.Background(), stopEm), aiEvent("stop-turn", "g", "u", "/ai stop")); err != nil {
				t.Fatalf("stop process: %v", err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("canceled turn did not return (deadlock guard)")
			}
			status, err = p.AccountQuota(ctx)
			if err != nil || status.Usage.PendingCount != 0 || status.Usage.RequestsUsed != 0 || status.Usage.TokensUsed != 0 {
				t.Fatalf("quota after canceled turn = (%+v, %v), want refunded", status.Usage, err)
			}
			if err := h.Stop(ctx); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("provider failure refunds and retry charges once", func(t *testing.T) {
		store := state.NewMemory()
		eng, h, em, p := startSessionHost(t, cfg, nil, store, nil)
		p.now = func() time.Time { return current }
		grantPermission(t, eng, em, "u", permissionUse)
		p.provider = &scriptedProvider{errs: []error{errors.New("provider down")}}
		em.reset()
		processEvent(t, eng, em, aiEvent("fail-turn", "g", "u", "/ai retryable prompt"))
		if !strings.Contains(em.text(), "AI 调用失败") {
			t.Fatalf("failure reply = %q", em.text())
		}
		status, err := p.AccountQuota(ctx)
		if err != nil || status.Usage.PendingCount != 0 || status.Usage.RequestsUsed != 0 || status.Usage.TokensUsed != 0 {
			t.Fatalf("quota after provider failure = (%+v, %v), want refunded", status.Usage, err)
		}
		// /ai retry 成功仅计一次请求与一次用量。
		p.provider = &usageProvider{reply: "retry-success", usageTokens: 7}
		em.reset()
		processEvent(t, eng, em, aiEvent("retry-turn", "g", "u", "/ai retry"))
		if !strings.Contains(em.text(), "retry-success") {
			t.Fatalf("retry reply = %q", em.text())
		}
		status, err = p.AccountQuota(ctx)
		if err != nil || status.Usage.RequestsUsed != 1 || status.Usage.TokensUsed != 7 || status.Usage.PendingCount != 0 {
			t.Fatalf("quota after retry = (%+v, %v)", status.Usage, err)
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("quota store failure fails closed and corrupt record reset", func(t *testing.T) {
		base := state.NewMemory()
		faulty := newFaultStore(base)
		eng, h, em, p := startSessionHost(t, cfg, nil, faulty, nil)
		p.now = func() time.Time { return current }
		grantPermission(t, eng, em, "u", permissionUse)
		provider := &usageProvider{reply: "should-not-happen", usageTokens: 5}
		p.provider = provider
		var auditMu sync.Mutex
		var audits []plugin.AuditRecord
		p.audit = func(rec plugin.AuditRecord) {
			auditMu.Lock()
			audits = append(audits, rec)
			auditMu.Unlock()
		}
		faulty.setWriteError(AccountQuotaNamespace, errors.New("quota write failed SECRET-584-STORE"))
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-store-fail", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "账号配额存储暂时不可用") || strings.Contains(em.text(), "SECRET-584-STORE") {
			t.Fatalf("quota storage failure reply = %q", em.text())
		}
		calls, _ := provider.snapshot()
		if calls != 0 {
			t.Fatalf("provider called despite quota storage failure: %d", calls)
		}
		stats := p.PluginStats()
		if stats.Metrics["account_quota_storage_errors"] < 1 {
			t.Fatalf("account_quota_storage_errors = %v", stats.Metrics["account_quota_storage_errors"])
		}
		auditMu.Lock()
		foundAudit := false
		for _, rec := range audits {
			if rec.Action == "ai.quota" && rec.Meta["status"] == "error" {
				foundAudit = true
				for _, value := range rec.Meta {
					if strings.Contains(fmt.Sprint(value), "SECRET-584-STORE") {
						t.Fatalf("quota audit leaked store secret: %+v", rec.Meta)
					}
				}
			}
		}
		auditMu.Unlock()
		if !foundAudit {
			t.Fatal("missing quota storage error audit")
		}
		faulty.setWriteError(AccountQuotaNamespace, nil)

		// 注入损坏记录：请求 fail closed，管理员 reset 后恢复。
		if err := base.Put(ctx, AccountQuotaNamespace, accountQuotaUsageKey, []byte("{corrupt-quota-record")); err != nil {
			t.Fatal(err)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-corrupt", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "账号配额状态损坏") {
			t.Fatalf("corrupt quota reply = %q", em.text())
		}
		calls, _ = provider.snapshot()
		if calls != 0 {
			t.Fatalf("provider called despite corrupt quota: %d", calls)
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-corrupt-reset", "g", "admin", "/ai quota reset"))
		if !strings.Contains(em.text(), "已重置") {
			t.Fatalf("quota reset corrupt reply = %q", em.text())
		}
		em.reset()
		processEvent(t, eng, em, aiEvent("quota-recovered", "g", "u", "/ai hi"))
		if !strings.Contains(em.text(), "should-not-happen") {
			t.Fatalf("quota reply after corrupt reset = %q", em.text())
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})
}
