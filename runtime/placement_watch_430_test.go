package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
)

type healthToggleSource struct {
	*mock.Source
	unhealthy atomic.Bool
	at        time.Time
}

func (s *healthToggleSource) LastError() error {
	if s.unhealthy.Load() {
		return errors.New("source unavailable")
	}
	return nil
}

func (s *healthToggleSource) LastErrorAt() time.Time { return s.at }

func placementAccounts() []identity.AccountRef {
	return []identity.AccountRef{
		{Tenant: "t", Platform: "p", Account: "a"},
		{Tenant: "t", Platform: "p", Account: "b"},
		{Tenant: "t", Platform: "p", Account: "c"},
		{Tenant: "t", Platform: "p", Account: "d"},
	}
}

type placementFixture struct {
	mgr     *AccountManager
	leases  *lease.Memory
	now     *time.Time
	sources map[string]*healthToggleSource
}

func newPlacementFixture(t *testing.T, accounts []identity.AccountRef, policy PlacementPolicy, watch PlacementWatchConfig, hooks managerHooks, now *time.Time) *placementFixture {
	t.Helper()
	if now == nil {
		initial := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		now = &initial
	}
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	if hooks.now == nil {
		hooks.now = func() time.Time { return *now }
	}
	sources := make(map[string]*healthToggleSource)
	var sourcesMu sync.Mutex
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		src := &healthToggleSource{Source: mock.NewSource(ref), at: *now}
		sourcesMu.Lock()
		sources[ref.Key()] = src
		sourcesMu.Unlock()
		return New(Config{
			Account: ref,
			Sources: []transport.Source{src},
			Codec:   drainCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := newAccountManagerWithHooks(ManagerConfig{
		Leases: leases, LeaseTTL: time.Hour, RenewInterval: 30 * time.Minute,
		NewRuntime: factory, Placement: policy, PlacementWatch: watch,
	}, hooks)
	if err != nil {
		t.Fatalf("newAccountManagerWithHooks: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(ctx)
	})
	if err := mgr.Start(context.Background(), accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return &placementFixture{mgr: mgr, leases: leases, now: now, sources: sources}
}

func (f *placementFixture) source(key string) *healthToggleSource {
	return f.sources[key]
}

func TestPlacementRebalanceDefaultPreservesReconcileAndNoPolicyNoop(t *testing.T) {
	accounts := placementAccounts()[:2]
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, PlacementWatchConfig{}, managerHooks{}, nil)
	// 默认 watch 关闭：RunPlacementWatch 立即返回 nil。
	if err := f.mgr.RunPlacementWatch(context.Background()); err != nil {
		t.Fatalf("RunPlacementWatch disabled = %v", err)
	}
	report := f.mgr.PlacementReport()
	if report.Watch.Enabled || report.Watch.Running {
		t.Fatalf("default watch report = %+v", report.Watch)
	}
	if len(report.Accounts) != 2 || !report.Accounts[0].Allowed || !report.Accounts[1].Allowed {
		t.Fatalf("default report accounts = %+v", report.Accounts)
	}
	result, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil {
		t.Fatalf("RebalancePlacement: %v", err)
	}
	if result.DryRun || len(result.Actions) != 0 || result.Evaluated != 2 {
		t.Fatalf("no-policy result = %+v", result)
	}
	if got := len(f.mgr.Accounts()); got != 2 {
		t.Fatalf("accounts after noop rebalance = %d, want 2", got)
	}
}

func TestPlacementRebalanceHysteresisDryRunAndNoThrash(t *testing.T) {
	accounts := placementAccounts()[:3]
	watch := PlacementWatchConfig{
		Enabled: true, Hysteresis: 2, Cooldown: 10 * time.Second, MaxMovesPerCycle: 1,
	}
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, watch, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	report := f.mgr.PlacementReport()
	if report.Accounts[0].Allowed || report.Accounts[0].Reason != PlacementReasonAntiAffinity {
		t.Fatalf("report after policy update = %+v", report.Accounts[0])
	}

	// 第 1 次 dry-run：虚拟样本 1 < hysteresis 2 -> 不产生动作，且不修改状态/指标。
	dry1, err := f.mgr.RebalancePlacement(context.Background(), true)
	if err != nil || len(dry1.Actions) != 0 || dry1.Deferred != 0 {
		t.Fatalf("dry1 = %+v err=%v", dry1, err)
	}
	if report := f.mgr.PlacementReport(); report.Watch.Evaluations != 0 ||
		report.Accounts[0].Watch.PendingSamples != 0 {
		t.Fatalf("dry-run mutated state: %+v / %+v", report.Watch, report.Accounts[0].Watch)
	}

	// 第 1 次真实评估：记录样本 1，未达阈值不移动。
	first, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil || len(first.Actions) != 0 || first.Evaluated != 3 {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	if got := len(f.mgr.Accounts()); got != 3 {
		t.Fatalf("accounts after first eval = %d, want 3", got)
	}
	report = f.mgr.PlacementReport()
	if report.Watch.Evaluations != 1 || report.Watch.SkippedHysteresis != 3 ||
		report.Accounts[0].Watch.PendingSamples != 1 || report.Accounts[0].Watch.PendingReason != PlacementReasonAntiAffinity {
		t.Fatalf("report after first sample = %+v / %+v", report.Watch, report.Accounts[0].Watch)
	}

	// dry-run 虚拟样本达到阈值：只返回计划，不实际 drain，也不改指标/样本。
	*f.now = f.now.Add(time.Second)
	dry2, err := f.mgr.RebalancePlacement(context.Background(), true)
	if err != nil {
		t.Fatalf("dry2: %v", err)
	}
	if !dry2.DryRun || len(dry2.Actions) != 1 || dry2.Actions[0].Executed ||
		dry2.Actions[0].Action != "drain" || dry2.Actions[0].Account.Key() != "t/p/a" ||
		dry2.Actions[0].Reason != PlacementReasonAntiAffinity || dry2.Deferred != 2 {
		t.Fatalf("dry2 = %+v", dry2)
	}
	if got := len(f.mgr.Accounts()); got != 3 {
		t.Fatalf("dry-run drained accounts: %d", got)
	}
	if report := f.mgr.PlacementReport(); report.Watch.Evaluations != 1 || report.Watch.Moves != 0 {
		t.Fatalf("dry-run mutated counters: %+v", report.Watch)
	}

	// 真实评估达到阈值：max_moves_per_cycle=1 只 drain 一个账号（按 key 排序）。
	second, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if len(second.Actions) != 1 || !second.Actions[0].Executed || second.Actions[0].Result != "success" ||
		second.Actions[0].Account.Key() != "t/p/a" || second.Deferred != 2 {
		t.Fatalf("second = %+v", second)
	}
	ownedKeys := make(map[string]bool)
	for _, acc := range f.mgr.Accounts() {
		ownedKeys[acc.Key()] = true
	}
	if len(ownedKeys) != 2 || !ownedKeys["t/p/b"] || !ownedKeys["t/p/c"] {
		t.Fatalf("owned after second = %+v", ownedKeys)
	}
	report = f.mgr.PlacementReport()
	if report.Watch.Moves != 1 || report.Watch.Evaluations != 2 {
		t.Fatalf("watch counters = %+v", report.Watch)
	}
	if report.Accounts[0].Owned || !report.Accounts[1].Owned || report.Accounts[1].Watch.PendingSamples != 2 {
		t.Fatalf("report accounts after move = %+v", report.Accounts)
	}

	// 冷却期：模拟已有 last_move 的违规账号不应被再次移动（内部字段用于确定性屏障）。
	*f.now = f.now.Add(2 * time.Second) // 超过 hysteresis 但仍在 cooldown 内
	f.mgr.mu.Lock()
	f.mgr.placementLastMove["t/p/b"] = *f.now
	f.mgr.mu.Unlock()
	cooldown, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil {
		t.Fatalf("cooldown: %v", err)
	}
	if len(cooldown.Actions) != 1 || cooldown.Actions[0].Account.Key() != "t/p/c" {
		t.Fatalf("cooldown result = %+v, want only c", cooldown)
	}
	if report := f.mgr.PlacementReport(); report.Watch.SkippedCooldown == 0 {
		t.Fatalf("expected cooldown skip counter: %+v", report.Watch)
	}
	// dry-run 在冷却期内不得移动。
	*f.now = f.now.Add(time.Second)
	dryCooldown, err := f.mgr.RebalancePlacement(context.Background(), true)
	if err != nil || len(dryCooldown.Actions) != 0 {
		t.Fatalf("dry cooldown = %+v err=%v", dryCooldown, err)
	}
}

func TestPlacementRebalanceRespectsCapacityAndNeverMovesDrainingOrUnready(t *testing.T) {
	accounts := placementAccounts() // a ready, b draining, c unready, d ready
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, PlacementWatchConfig{
		Enabled: true, Hysteresis: 1, MaxMovesPerCycle: 10,
	}, managerHooks{}, nil)
	// b 处于 draining（内部状态注入，模拟真实 drain 窗口）。
	f.mgr.mu.Lock()
	entryB := f.mgr.entries["t/p/b"]
	f.mgr.mu.Unlock()
	entryB.rt.mu.Lock()
	entryB.rt.drain.phase = DrainPhaseDraining
	entryB.rt.mu.Unlock()
	// c 的 source 上报健康故障，Ready=false。
	f.source("t/p/c").unhealthy.Store(true)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{Capacity: 1}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}

	result, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil {
		t.Fatalf("RebalancePlacement: %v", err)
	}
	if len(result.Actions) != 2 {
		t.Fatalf("actions = %+v, want only ready non-draining accounts", result.Actions)
	}
	for _, action := range result.Actions {
		if action.Account.Key() == "t/p/b" || action.Account.Key() == "t/p/c" {
			t.Fatalf("rebalance moved draining/unready account: %+v", action)
		}
		if action.Reason != PlacementReasonCapacity || !action.Executed || action.Result != "success" {
			t.Fatalf("action = %+v", action)
		}
	}
	// b 仍保留在 entries（draining 计数未变），c 因 unready 未被移动/未 drain 成功。
	f.mgr.mu.Lock()
	bEntry, bStillOwned := f.mgr.entries["t/p/b"]
	_, cStillOwned := f.mgr.entries["t/p/c"]
	f.mgr.mu.Unlock()
	bPhase := DrainPhase("")
	if bEntry != nil && bEntry.rt != nil {
		bPhase = bEntry.rt.DrainPhase()
	}
	if !bStillOwned || bPhase != DrainPhaseDraining || !cStillOwned {
		t.Fatalf("draining/unready account affected: bOwned=%t bPhase=%s cOwned=%t", bStillOwned, bPhase, cStillOwned)
	}
	report := f.mgr.PlacementReport()
	if report.Watch.SkippedDraining != 1 || report.Watch.SkippedUnready != 1 {
		t.Fatalf("watch skipped counters = %+v", report.Watch)
	}
	// 策略判定独立于运行态：b/c 未因 draining/unready 被标记为放置拒绝。
	if !report.Accounts[1].Allowed || !report.Accounts[2].Allowed {
		t.Fatalf("unexpected report accounts: %+v", report.Accounts)
	}
}

func TestPlacementRebalanceAffinityAndDryRunDoNotMutate(t *testing.T) {
	accounts := placementAccounts()[:2]
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, PlacementWatchConfig{
		Enabled: true, Hysteresis: 1, MaxMovesPerCycle: 2,
	}, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		Affinity: []PlacementSelector{{Tenants: []string{"other"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	accountKeySet := func(accounts []identity.AccountRef) map[string]bool {
		set := make(map[string]bool, len(accounts))
		for _, acc := range accounts {
			set[acc.Key()] = true
		}
		return set
	}
	before := accountKeySet(f.mgr.Accounts())
	dry, err := f.mgr.RebalancePlacement(context.Background(), true)
	if err != nil || len(dry.Actions) != 2 || dry.Actions[0].Executed {
		t.Fatalf("dry = %+v err=%v", dry, err)
	}
	afterDry := accountKeySet(f.mgr.Accounts())
	if len(before) != 2 || len(afterDry) != 2 || !afterDry["t/p/a"] || !afterDry["t/p/b"] {
		t.Fatalf("dry-run mutated ownership: before=%+v after=%+v", before, afterDry)
	}
	if got := len(f.mgr.DrainMetrics().Accounts); got != 0 {
		t.Fatalf("dry-run recorded drain metrics: %d", got)
	}
	reportAfterDry := f.mgr.PlacementReport()
	if reportAfterDry.Watch.Evaluations != 0 {
		t.Fatalf("dry-run mutated evaluation counter: %+v", reportAfterDry.Watch)
	}
	for _, account := range reportAfterDry.Accounts {
		if account.Watch.PendingSamples != 0 || account.Watch.PendingReason != "" {
			t.Fatalf("dry-run mutated tracker: %+v", account.Watch)
		}
	}
	real, err := f.mgr.RebalancePlacement(context.Background(), false)
	if err != nil || len(real.Actions) != 2 || real.Actions[0].Reason != PlacementReasonAffinity {
		t.Fatalf("real = %+v err=%v", real, err)
	}
	if got := len(f.mgr.Accounts()); got != 0 {
		t.Fatalf("real rebalance owned = %d, want 0", got)
	}
}

type flakyWatchLease struct {
	*lease.Memory
	mu         sync.Mutex
	watchCalls int
	watchErr   bool
	watchCh    chan lease.Assignment
}

func (l *flakyWatchLease) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.watchCalls++
	if l.watchErr {
		l.watchErr = false
		return nil, errors.New("watch backend unavailable")
	}
	return l.watchCh, nil
}

func TestPlacementWatchObservesOwnershipChangesReconnectsAndCancels(t *testing.T) {
	accounts := placementAccounts()[:2]
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	leases := lease.NewMemory()
	t.Cleanup(leases.Close)
	flaky := &flakyWatchLease{Memory: leases, watchErr: true, watchCh: make(chan lease.Assignment, 4)}
	tickCh := make(chan time.Time)
	hooks := managerHooks{
		now: func() time.Time { return now },
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			// watch 默认 interval 为 5s；renew ticker（1h）使用永不触发的通道，
			// 避免测试驱动 tick 被租约续期循环消费。
			if d == 5*time.Second {
				return tickCh, func() {}
			}
			return make(chan time.Time), func() {}
		},
	}
	f := newPlacementFixtureWithLeases(t, flaky, accounts, PlacementPolicy{}, PlacementWatchConfig{
		Enabled: true, Hysteresis: 1, MaxMovesPerCycle: 1,
	}, hooks)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.RunPlacementWatch(ctx) }()
	t.Cleanup(cancel)

	// 第一次 tick：Watch 后端失败 -> 重试成功，尚无策略违规。
	tickCh <- now
	{
		deadline := time.Now().Add(2 * time.Second)
		ok := false
		for time.Now().Before(deadline) {
			report := f.PlacementReport()
			if report.Watch.Evaluations >= 1 && report.Watch.WatchBackendErrors >= 1 {
				ok = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !ok {
			flaky.mu.Lock()
			calls := flaky.watchCalls
			flaky.mu.Unlock()
			select {
			case err := <-done:
				t.Fatalf("watch exited early: %v report=%+v calls=%d", err, f.PlacementReport(), calls)
			default:
			}
			t.Fatalf("watch did not record backend failure and first evaluation: report=%+v calls=%d", f.PlacementReport(), calls)
		}
	}

	// 更新策略产生违规，并通过 watch 归属变化事件触发评估（不依赖 tick）。
	if err := f.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Tenants: []string{"t"}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	flaky.watchCh <- lease.Assignment{Key: "account/t/p/a", Owner: "other", Epoch: 2}
	waitForRuntimeCondition(t, func() bool {
		owned := f.Accounts()
		report := f.PlacementReport()
		return len(owned) == 1 && owned[0].Key() == "t/p/b" && report.Watch.Moves == 1
	}, "watch did not react to ownership change")

	// 关闭 watch 通道后，下一次 tick 重连并继续收敛剩余账号。
	close(flaky.watchCh)
	flaky.mu.Lock()
	flaky.watchCh = make(chan lease.Assignment, 4)
	flaky.mu.Unlock()
	tickCh <- now
	{
		deadline := time.Now().Add(2 * time.Second)
		ok := false
		for time.Now().Before(deadline) {
			report := f.PlacementReport()
			if len(f.Accounts()) == 0 && report.Watch.Moves == 2 && report.Watch.Evaluations >= 3 {
				ok = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !ok {
			flaky.mu.Lock()
			calls := flaky.watchCalls
			flaky.mu.Unlock()
			select {
			case err := <-done:
				t.Fatalf("watch exited early: %v report=%+v accounts=%+v calls=%d", err, f.PlacementReport(), f.Accounts(), calls)
			default:
			}
			t.Fatalf("watch did not reconnect and drain remaining account: report=%+v accounts=%+v calls=%d", f.PlacementReport(), f.Accounts(), calls)
		}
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
	waitForRuntimeCondition(t, func() bool { return !f.PlacementReport().Watch.Running }, "watch running flag not cleared")
}

// RunPlacementWatch uses a separate lease wrapper; share helper construction.
func newPlacementFixtureWithLeases(t *testing.T, leases lease.Assigner, accounts []identity.AccountRef, policy PlacementPolicy, watch PlacementWatchConfig, hooks managerHooks) *AccountManager {
	t.Helper()
	if hooks.now == nil {
		initial := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		hooks.now = func() time.Time { return initial }
	}
	factory := func(ref identity.AccountRef) (*Runtime, error) {
		return New(Config{
			Account: ref,
			Sources: []transport.Source{mock.NewSource(ref)},
			Codec:   drainCodec{},
			Spool:   spool.NewMemory(),
			Handler: HandlerFunc(func(context.Context, event.Event) error { return nil }),
		})
	}
	mgr, err := newAccountManagerWithHooks(ManagerConfig{
		Leases: leases, LeaseTTL: time.Hour, RenewInterval: 30 * time.Minute,
		NewRuntime: factory, Placement: policy, PlacementWatch: watch,
	}, hooks)
	if err != nil {
		t.Fatalf("newAccountManagerWithHooks: %v", err)
	}
	if err := mgr.Start(context.Background(), accounts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(ctx)
	})
	return mgr
}

func waitForRuntimeCondition(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s", msg)
}

func TestResumeAccountStateTransitionsAndIsolation(t *testing.T) {
	accounts := placementAccounts()[:2]
	f := newPlacementFixture(t, accounts, PlacementPolicy{}, PlacementWatchConfig{}, managerHooks{}, nil)
	a, b := accounts[0], accounts[1]
	unknown := identity.AccountRef{Tenant: "t", Platform: "p", Account: "missing"}
	invalid := identity.AccountRef{Tenant: "t", Platform: "p", Account: "bad/ref"}

	if _, err := f.mgr.ResumeAccount(context.Background(), invalid); !errors.Is(err, identity.ErrInvalidAccountRef) {
		t.Fatalf("invalid account resume err = %v", err)
	}
	if _, err := f.mgr.ResumeAccount(context.Background(), unknown); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("unknown account resume err = %v", err)
	}
	// 运行中的账号不是 drained 状态，resume 必须返回 invalid transition 且不影响其他账号。
	if _, err := f.mgr.ResumeAccount(context.Background(), b); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("running account resume err = %v", err)
	}
	if got := len(f.mgr.Accounts()); got != 2 {
		t.Fatalf("invalid resume changed ownership: %d", got)
	}
	for _, status := range f.mgr.Status() {
		if !status.Owned || !status.Ready || status.Drain.Phase != DrainPhaseRunning || status.Epoch != 1 {
			t.Fatalf("invalid resume affected account %s: %+v", status.Account.Key(), status)
		}
	}

	// drain a；b 保持运行。
	if _, err := f.mgr.Drain(context.Background(), a); err != nil {
		t.Fatalf("Drain a: %v", err)
	}
	if got := len(f.mgr.Accounts()); got != 1 || f.mgr.Accounts()[0] != b {
		t.Fatalf("accounts after drain a = %+v", f.mgr.Accounts())
	}
	// 放置策略拒绝时 resume 失败且不悄悄清除 drained 标记。
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{
		AntiAffinity: []PlacementSelector{{Accounts: []string{a.Key()}}},
	}); err != nil {
		t.Fatalf("UpdatePlacementPolicy: %v", err)
	}
	if _, err := f.mgr.ResumeAccount(context.Background(), a); !errors.Is(err, ErrPlacementDenied) {
		t.Fatalf("placement denied resume err = %v", err)
	}
	if got := len(f.mgr.Accounts()); got != 1 {
		t.Fatalf("placement denied resume changed ownership: %d", got)
	}
	if err := f.mgr.Reconcile(context.Background(), accounts); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := len(f.mgr.Accounts()); got != 1 {
		t.Fatalf("placement denied resume let reconcile re-acquire: %d", got)
	}
	// 恢复策略后可 resume；resume 立即重新获取租约并保留 epoch 递增。
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{}); err != nil {
		t.Fatalf("UpdatePlacementPolicy reset: %v", err)
	}
	resumed, err := f.mgr.ResumeAccount(context.Background(), a)
	if err != nil {
		t.Fatalf("ResumeAccount a: %v", err)
	}
	if !resumed.Resumed || !resumed.Owned || !resumed.Allowed || resumed.Phase != DrainPhaseRunning || resumed.Epoch < 2 {
		t.Fatalf("resume result = %+v", resumed)
	}
	if got := len(f.mgr.Accounts()); got != 2 {
		t.Fatalf("accounts after resume = %d, want 2", got)
	}
	// 重复 resume 已运行账号为 invalid transition，不影响 b。
	if _, err := f.mgr.ResumeAccount(context.Background(), a); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("second resume err = %v", err)
	}
	// 节点级 DrainAll 停止所有持有账号并返回非 nil 结果；未知账号不受影响。
	results, err := f.mgr.DrainAll(context.Background())
	if err != nil || len(results) != 2 {
		t.Fatalf("DrainAll = (%+v, %v)", results, err)
	}
	if got := len(f.mgr.Accounts()); got != 0 {
		t.Fatalf("accounts after DrainAll = %d", got)
	}
	if _, err := f.mgr.ResumeAccount(context.Background(), unknown); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("unknown after DrainAll err = %v", err)
	}
}

func TestUpdatePlacementPolicyValidationPreservesOldPolicy(t *testing.T) {
	accounts := placementAccounts()[:1]
	f := newPlacementFixture(t, accounts, PlacementPolicy{Capacity: 2}, PlacementWatchConfig{}, managerHooks{}, nil)
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{Capacity: -1}); err == nil {
		t.Fatal("negative capacity accepted")
	}
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{Affinity: []PlacementSelector{{}}}); err == nil {
		t.Fatal("empty selector accepted")
	}
	report := f.mgr.PlacementReport()
	if report.Policy.Capacity != 2 || len(report.Policy.Affinity) != 0 {
		t.Fatalf("failed update changed policy: %+v", report.Policy)
	}
	if err := f.mgr.UpdatePlacementPolicy(PlacementPolicy{Capacity: 1}); err != nil {
		t.Fatalf("valid update: %v", err)
	}
	if report := f.mgr.PlacementReport(); report.Policy.Capacity != 1 {
		t.Fatalf("policy not updated: %+v", report.Policy)
	}
}
