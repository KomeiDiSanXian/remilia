package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

func dryRun570(t *testing.T, f *placementFixture, at time.Time) PlacementRebalanceResult {
	t.Helper()
	*f.now = at
	result, err := f.mgr.RebalancePlacement(context.Background(), true)
	if err != nil {
		t.Fatalf("RebalancePlacement(dry-run) at %s: %v", at.Format(time.RFC3339), err)
	}
	if !result.DryRun {
		t.Fatalf("dry-run result DryRun = false: %+v", result)
	}
	return result
}

// 回归 #570：从空追踪器开始的 dry-run 评估必须累计 hysteresis 与最小违规持续时间，
// 达到阈值后返回准确样本数的计划动作，同时不执行 drain/不改真实状态。
func TestPlacementWatchDryRunAccumulatesHysteresisAndMinViolationDuration570(t *testing.T) {
	accounts := placementAccounts()[:1]
	watch := PlacementWatchConfig{
		Enabled: true, DryRun: true, Hysteresis: 2,
		MinViolationDuration: 2 * time.Second, Cooldown: 10 * time.Second, MaxMovesPerCycle: 1,
	}
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, watch, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	base := *f.now

	// 第 1 次：预览样本 1 < Hysteresis 2。
	result := dryRun570(t, f, base)
	if len(result.Actions) != 0 || result.Evaluated != 1 {
		t.Fatalf("dry1 = %+v, want no actions evaluated=1", result)
	}
	report := f.mgr.PlacementReport()
	if !report.Watch.DryRun || report.Watch.Evaluations != 0 || report.Watch.Moves != 0 {
		t.Fatalf("dry1 real watch counters mutated: %+v", report.Watch)
	}
	if len(report.Accounts) != 1 || report.Accounts[0].Watch.PendingSamples != 1 ||
		report.Accounts[0].Watch.PendingReason != PlacementReasonAntiAffinity ||
		!report.Accounts[0].Watch.PendingSince.Equal(base) {
		t.Fatalf("dry1 preview tracker = %+v, want samples=1 since=%s", report.Accounts[0].Watch, base)
	}

	// 第 2 次：样本达到阈值 2，但最小违规持续时间只有 1s < 2s。
	result = dryRun570(t, f, base.Add(time.Second))
	if len(result.Actions) != 0 {
		t.Fatalf("dry2 before min duration = %+v, want no actions", result)
	}
	if got := f.mgr.PlacementReport().Accounts[0].Watch; got.PendingSamples != 2 || !got.PendingSince.Equal(base) {
		t.Fatalf("dry2 preview tracker = %+v, want samples=2 since=%s", got, base)
	}

	// 第 3 次：恰好满足 MinViolationDuration 边界 -> 计划 1 个 drain，不执行。
	result = dryRun570(t, f, base.Add(2*time.Second))
	if len(result.Actions) != 1 {
		t.Fatalf("dry3 actions = %+v, want 1 planned action", result.Actions)
	}
	action := result.Actions[0]
	if action.Executed || action.Result != "planned" || action.Action != "drain" ||
		action.Account.Key() != "t/p/a" || action.Reason != PlacementReasonAntiAffinity || action.Samples != 3 {
		t.Fatalf("dry3 action = %+v", action)
	}
	if got := len(f.mgr.Accounts()); got != 1 {
		t.Fatalf("dry-run drained account: owned=%d", got)
	}
	if got := len(f.mgr.DrainMetrics().Accounts); got != 0 {
		t.Fatalf("dry-run recorded drain metrics: %d", got)
	}
	report = f.mgr.PlacementReport()
	if report.Watch.Evaluations != 0 || report.Watch.Moves != 0 || report.Watch.MoveErrors != 0 ||
		len(report.Watch.LastActions) != 0 {
		t.Fatalf("dry-run updated real counters/actions: %+v", report.Watch)
	}
	if got := report.Accounts[0].Watch; got.PendingSamples != 3 || !got.PendingSince.Equal(base) {
		t.Fatalf("dry3 preview tracker = %+v", got)
	}

	// 第 4 次：稳定违规继续产生计划（dry-run 不记录 last_move，不自我冷却）。
	result = dryRun570(t, f, base.Add(3*time.Second))
	if len(result.Actions) != 1 || result.Actions[0].Samples != 4 || result.Actions[0].Executed {
		t.Fatalf("dry4 = %+v, want planned samples=4", result)
	}
	if got := len(f.mgr.Accounts()); got != 1 {
		t.Fatalf("repeated dry-run drained account: owned=%d", got)
	}
}

// 回归 #570：dry-run 预览追踪器与真实追踪器隔离；真实评估清空预览且不继承预览样本；
// 原因变化/非违规清理预览样本并重置 Since。
func TestPlacementWatchDryRunIsolatedFromRealTrackerAndReset570(t *testing.T) {
	accounts := placementAccounts()[:1]
	watch := PlacementWatchConfig{Enabled: true, DryRun: true, Hysteresis: 3, MaxMovesPerCycle: 1}
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, watch, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	base := *f.now

	// 连续 dry-run 达到预览样本 2。
	if res := dryRun570(t, f, base); len(res.Actions) != 0 {
		t.Fatalf("dry1 = %+v", res)
	}
	if res := dryRun570(t, f, base.Add(time.Second)); len(res.Actions) != 0 {
		t.Fatalf("dry2 = %+v", res)
	}
	if got := f.mgr.PlacementReport().Accounts[0].Watch.PendingSamples; got != 2 {
		t.Fatalf("preview samples before real = %d, want 2", got)
	}

	// 真实评估：真实追踪器从样本 1 开始，预览被清空，不被预览的 2 个样本推进。
	*f.now = base.Add(2 * time.Second)
	real1, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil || len(real1.Actions) != 0 {
		t.Fatalf("real1 = (%+v, %v), want no action", real1, err)
	}
	f.mgr.mu.Lock()
	realTracker := f.mgr.placementTrackers["t/p/a"]
	previewLen := len(f.mgr.placementPreview)
	f.mgr.mu.Unlock()
	if realTracker.Samples != 1 || previewLen != 0 {
		t.Fatalf("real tracker = %+v previewLen=%d, want real=1 preview=0", realTracker, previewLen)
	}

	// dry-run 以真实样本 1 为基准模拟：下一次预览样本为 2，仍未达到阈值 3。
	if res := dryRun570(t, f, base.Add(3*time.Second)); len(res.Actions) != 0 {
		t.Fatalf("dry3 = %+v, want no action", res)
	}
	if got := f.mgr.PlacementReport().Accounts[0].Watch.PendingSamples; got != 2 {
		t.Fatalf("preview samples after real = %d, want 2 (real 1 + preview 1)", got)
	}
	// 再下一次预览达到 3 -> 返回计划，但真实追踪器仍为 1。
	res := dryRun570(t, f, base.Add(4*time.Second))
	if len(res.Actions) != 1 || res.Actions[0].Samples != 3 || res.Actions[0].Executed {
		t.Fatalf("dry4 = %+v, want planned samples=3", res)
	}
	f.mgr.mu.Lock()
	realTracker = f.mgr.placementTrackers["t/p/a"]
	f.mgr.mu.Unlock()
	if realTracker.Samples != 1 {
		t.Fatalf("dry-run mutated real tracker: %+v", realTracker)
	}
	if got := len(f.mgr.Accounts()); got != 1 {
		t.Fatalf("dry-run drained account: %d", got)
	}

	// 原因变化（anti_affinity -> affinity）重置预览追踪器 Since/Samples。
	reasonChangeAt := base.Add(5 * time.Second)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		Affinity: []PlacementSelector{{Tenants: []string{"other"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy affinity: %v", err)
	}
	if res := dryRun570(t, f, reasonChangeAt); len(res.Actions) != 0 {
		t.Fatalf("dry after reason change = %+v, want sample reset", res)
	}
	report := f.mgr.PlacementReport()
	w := report.Accounts[0].Watch
	if w.PendingSamples != 1 || w.PendingReason != PlacementReasonAffinity || !w.PendingSince.Equal(reasonChangeAt) {
		t.Fatalf("preview after reason change = %+v", w)
	}
	if res := dryRun570(t, f, reasonChangeAt.Add(time.Second)); len(res.Actions) != 0 {
		t.Fatalf("dry after reason change 2 = %+v", res)
	}
	res = dryRun570(t, f, reasonChangeAt.Add(2*time.Second))
	if len(res.Actions) != 1 || res.Actions[0].Samples != 3 ||
		res.Actions[0].Reason != PlacementReasonAffinity || res.Actions[0].Executed {
		t.Fatalf("dry after reason change 3 = %+v", res)
	}

	// 真实评估继续从真实样本 1 开始（原因变化重置真实追踪器）：两次后到 2，
	// 第三次才到 3 并执行 drain；dry-run 的预览样本从未推进真实计数。
	*f.now = reasonChangeAt.Add(3 * time.Second)
	for i := 1; i <= 2; i++ {
		res, err := f.mgr.RebalancePlacement(context.Background(), false)
		if err != nil || len(res.Actions) != 0 {
			t.Fatalf("real after reason change #%d = (%+v, %v), want no action", i, res, err)
		}
	}
	real3, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil || len(real3.Actions) != 1 || !real3.Actions[0].Executed || real3.Actions[0].Samples != 3 {
		t.Fatalf("real3 = (%+v, %v), want executed action samples=3", real3, err)
	}
	if got := len(f.mgr.Accounts()); got != 0 {
		t.Fatalf("real evaluation did not drain: owned=%d", got)
	}
}

// 回归 #570：容量超额场景下 dry-run 也按 key 降序产生计划、尊重每轮上限与真实冷却。
func TestPlacementWatchDryRunCapacityAndCooldown570(t *testing.T) {
	accounts := placementAccounts()
	watch := PlacementWatchConfig{
		Enabled: true, DryRun: true, Hysteresis: 2, Cooldown: 10 * time.Second, MaxMovesPerCycle: 2,
	}
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, watch, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{Capacity: 1}); err != nil {
		t.Fatalf("UpdatePlacementPolicy capacity: %v", err)
	}
	base := *f.now
	if res := dryRun570(t, f, base); len(res.Actions) != 0 {
		t.Fatalf("dry1 = %+v, want no actions", res)
	}
	// 第 2 次：a 允许放置；b/c/d 超额违规（容量从 key 降序选择），上限 2 -> b? 按 key 升序
	// 组装 pending 后截断前 2 个：b、c 计划，d 记入 deferred。
	res := dryRun570(t, f, base.Add(time.Second))
	if len(res.Actions) != 2 || res.Deferred != 1 || res.Evaluated != 4 {
		t.Fatalf("dry capacity = %+v, want 2 actions deferred 1", res)
	}
	for i, act := range res.Actions {
		wantKey := []string{"t/p/b", "t/p/c"}[i]
		if act.Account.Key() != wantKey || act.Reason != PlacementReasonCapacity ||
			act.Samples != 2 || act.Executed || act.Result != "planned" {
			t.Fatalf("capacity action[%d] = %+v, want %s planned samples=2", i, act, wantKey)
		}
	}
	if got := len(f.mgr.Accounts()); got != 4 {
		t.Fatalf("dry capacity drained accounts: owned=%d", got)
	}
	if got := len(f.mgr.DrainMetrics().Accounts); got != 0 {
		t.Fatalf("dry capacity recorded drain metrics: %d", got)
	}

	// 真实冷却优先：给 b 设置真实 last_move 后 dry-run 跳过 b，只计划 c、d。
	*f.now = base.Add(2 * time.Second)
	f.mgr.mu.Lock()
	f.mgr.placementLastMove["t/p/b"] = base.Add(2 * time.Second)
	f.mgr.mu.Unlock()
	res = dryRun570(t, f, base.Add(2*time.Second))
	if len(res.Actions) != 2 {
		t.Fatalf("dry cooldown actions = %+v, want c,d", res.Actions)
	}
	if res.Actions[0].Account.Key() != "t/p/c" || res.Actions[1].Account.Key() != "t/p/d" {
		t.Fatalf("dry cooldown actions = %+v, want c,d (b suppressed)", res.Actions)
	}
	for _, act := range res.Actions {
		if act.Executed {
			t.Fatalf("dry cooldown action executed: %+v", act)
		}
	}
}

// 回归 #570：RunPlacementWatch 在 dry_run 配置下重复评估会累计预览样本并达到阈值，
// 但始终不 drain/不修改真实指标；取消后干净退出。
func TestPlacementWatchDryRunLoopAccumulatesWithoutDraining570(t *testing.T) {
	accounts := placementAccounts()[:2]
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	silent := &silentWatchLease{Memory: leases, ch: make(chan lease.Assignment, 4)}
	tickCh := make(chan time.Time, 8)
	evalDone := make(chan struct{}, 8)
	hooks := managerHooks{
		now: func() time.Time { return now },
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			if d == 5*time.Second {
				return tickCh, func() {}
			}
			return make(chan time.Time), func() {}
		},
		afterPlacementEval: func() { evalDone <- struct{}{} },
	}
	watch := PlacementWatchConfig{
		Enabled: true, DryRun: true, Interval: 5 * time.Second, Hysteresis: 2, MaxMovesPerCycle: 1,
	}
	mgr := newPlacementFixtureWithLeases(t, silent, accounts, PlacementPolicy{}, watch, hooks)
	if err := mgr.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.RunPlacementWatch(ctx) }()
	t.Cleanup(cancel)

	waitEval := func() {
		t.Helper()
		tickCh <- time.Time{}
		select {
		case <-evalDone:
		case <-time.After(5 * time.Second):
			t.Fatal("placement watch dry-run evaluation did not finish (deadlock guard)")
		}
	}

	waitEval()
	report := mgr.PlacementReport()
	if !report.Watch.Running || !report.Watch.DryRun || len(report.Accounts) != 2 {
		t.Fatalf("watch report after tick1 = %+v", report)
	}
	for _, account := range report.Accounts {
		if account.Watch.PendingSamples != 1 || account.Watch.PendingReason != PlacementReasonAntiAffinity {
			t.Fatalf("tick1 account watch = %+v", account.Watch)
		}
	}

	now = now.Add(time.Second)
	waitEval()
	report = mgr.PlacementReport()
	if report.Watch.Evaluations != 0 || report.Watch.Moves != 0 || len(report.Watch.LastActions) != 0 {
		t.Fatalf("dry-run loop mutated real counters: %+v", report.Watch)
	}
	for _, account := range report.Accounts {
		if !account.Owned || account.Watch.PendingSamples != 2 {
			t.Fatalf("tick2 account = %+v, want owned pending=2", account)
		}
	}

	now = now.Add(time.Second)
	waitEval()
	report = mgr.PlacementReport()
	if len(report.Accounts) != 2 || report.Watch.Moves != 0 || report.Watch.Evaluations != 0 {
		t.Fatalf("dry-run loop after threshold = %+v", report.Watch)
	}
	for _, account := range report.Accounts {
		if !account.Owned || account.Watch.PendingSamples != 3 {
			t.Fatalf("tick3 account = %+v, want still owned pending=3", account)
		}
	}
	if got := len(mgr.DrainMetrics().Accounts); got != 0 {
		t.Fatalf("dry-run loop recorded drain metrics: %d", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunPlacementWatch returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunPlacementWatch did not stop on context cancel")
	}
	if mgr.PlacementReport().Watch.Running {
		t.Fatal("watch running flag stayed true after loop exit")
	}
}

type silentWatchLease struct {
	*lease.Memory
	ch chan lease.Assignment
}

func (l *silentWatchLease) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return l.ch, nil
}
