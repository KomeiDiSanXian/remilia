package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

// PlacementWatchConfig 是可选 placement watch/rebalance 的配置（#430）。
//
// 默认零值不启用（Enabled=false），因此 Reconcile 行为与之前完全一致：
// 已持有账号不会被策略驱逐。启用后管理器观察租约归属变化与周期性快照，
// 仅当本节点持有的账号连续违反放置策略（affinity/anti-affinity/capacity）
// 达到阈值与最小持续时间，并经过冷却时间后才计划执行 drain；dry-run 只返回
// 计划，不修改任何运行时状态。
type PlacementWatchConfig struct {
	Enabled              bool          `json:"enabled"`
	DryRun               bool          `json:"dry_run"`
	Interval             time.Duration `json:"interval"`
	Hysteresis           int           `json:"hysteresis"`
	MinViolationDuration time.Duration `json:"min_violation_duration"`
	Cooldown             time.Duration `json:"cooldown"`
	MaxMovesPerCycle     int           `json:"max_moves_per_cycle"`
}

// Normalize 为未设置的字段填充保守默认值。
func (c PlacementWatchConfig) Normalize() PlacementWatchConfig {
	if c.Interval <= 0 {
		c.Interval = 5 * time.Second
	}
	if c.Hysteresis <= 0 {
		c.Hysteresis = 3
	}
	if c.MinViolationDuration < 0 {
		c.MinViolationDuration = 0
	}
	if c.Cooldown < 0 {
		c.Cooldown = 0
	}
	if c.MaxMovesPerCycle <= 0 {
		c.MaxMovesPerCycle = 1
	}
	return c
}

// Validate 校验 placement watch 配置范围。
func (c PlacementWatchConfig) Validate() error {
	if c.Interval < 100*time.Millisecond || c.Interval > 10*time.Minute {
		return fmt.Errorf("runtime: placement watch interval must be between 100ms and 10m, got %s", c.Interval)
	}
	if c.Hysteresis < 1 || c.Hysteresis > 1000 {
		return fmt.Errorf("runtime: placement watch hysteresis must be between 1 and 1000, got %d", c.Hysteresis)
	}
	if c.MinViolationDuration < 0 {
		return errors.New("runtime: placement watch min_violation_duration must be >= 0")
	}
	if c.Cooldown < 0 {
		return errors.New("runtime: placement watch cooldown must be >= 0")
	}
	if c.MaxMovesPerCycle < 1 || c.MaxMovesPerCycle > 100 {
		return fmt.Errorf("runtime: placement watch max_moves_per_cycle must be between 1 and 100, got %d", c.MaxMovesPerCycle)
	}
	return nil
}

// PlacementAction 是一次 rebalance 计划/执行的动作。
type PlacementAction struct {
	Account  identity.AccountRef `json:"account"`
	Action   string              `json:"action"`
	Reason   string              `json:"reason"`
	Samples  int                 `json:"samples,omitempty"`
	Executed bool                `json:"executed"`
	Result   string              `json:"result"`
	Error    string              `json:"error,omitempty"`
}

// PlacementRebalanceResult 是一次 placement 评估/再平衡的结果。
type PlacementRebalanceResult struct {
	SchemaVersion int               `json:"schema_version"`
	GeneratedAt   time.Time         `json:"generated_at"`
	DryRun        bool              `json:"dry_run"`
	Evaluated     int               `json:"evaluated"`
	Deferred      int               `json:"deferred,omitempty"`
	Actions       []PlacementAction `json:"actions"`
}

// PlacementAccountWatch 是单个账号的 watch/hysteresis 观测状态。
type PlacementAccountWatch struct {
	PendingSamples int       `json:"pending_samples,omitempty"`
	PendingReason  string    `json:"pending_reason,omitempty"`
	PendingSince   time.Time `json:"pending_since,omitzero"`
	LastMoveAt     time.Time `json:"last_move_at,omitzero"`
	CooldownUntil  time.Time `json:"cooldown_until,omitzero"`
	BlockedReason  string    `json:"blocked_reason,omitempty"`
}

// PlacementAccountView 是 placement 读视图中的单个账号条目。
type PlacementAccountView struct {
	Account    identity.AccountRef   `json:"account"`
	Owned      bool                  `json:"owned"`
	Ready      bool                  `json:"ready"`
	Owner      string                `json:"owner,omitempty"`
	Epoch      uint64                `json:"epoch"`
	DrainPhase DrainPhase            `json:"drain_phase,omitempty"`
	Allowed    bool                  `json:"allowed"`
	Reason     string                `json:"reason,omitempty"`
	Labels     map[string]string     `json:"labels,omitempty"`
	Watch      PlacementAccountWatch `json:"watch,omitzero"`
}

// PlacementWatchStatus 是 watch loop 与累计指标的只读状态。
type PlacementWatchStatus struct {
	Enabled                     bool              `json:"enabled"`
	DryRun                      bool              `json:"dry_run"`
	Running                     bool              `json:"running"`
	IntervalSeconds             float64           `json:"interval_seconds"`
	Hysteresis                  int               `json:"hysteresis"`
	MinViolationDurationSeconds float64           `json:"min_violation_duration_seconds"`
	CooldownSeconds             float64           `json:"cooldown_seconds"`
	MaxMovesPerCycle            int               `json:"max_moves_per_cycle"`
	LastEvaluationAt            time.Time         `json:"last_evaluation_at,omitzero"`
	LastActions                 []PlacementAction `json:"last_actions,omitempty"`
	Evaluations                 uint64            `json:"evaluations"`
	Moves                       uint64            `json:"moves"`
	MoveErrors                  uint64            `json:"move_errors"`
	WatchBackendErrors          uint64            `json:"watch_backend_errors"`
	SkippedDraining             uint64            `json:"skipped_draining"`
	SkippedUnready              uint64            `json:"skipped_unready"`
	SkippedCooldown             uint64            `json:"skipped_cooldown"`
	SkippedHysteresis           uint64            `json:"skipped_hysteresis"`
}

// PlacementReport 是 GET /api/v1/placement 与指标采集使用的稳定报告。
type PlacementReport struct {
	SchemaVersion int                    `json:"schema_version"`
	Policy        PlacementPolicy        `json:"policy"`
	Watch         PlacementWatchStatus   `json:"watch"`
	Accounts      []PlacementAccountView `json:"accounts"`
}

type placementTracker struct {
	Reason  string
	Samples int
	Since   time.Time
}

type placementWatchCounters struct {
	Evaluations        uint64
	Moves              uint64
	MoveErrors         uint64
	WatchBackendErrors uint64
	SkippedDraining    uint64
	SkippedUnready     uint64
	SkippedCooldown    uint64
	SkippedHysteresis  uint64
}

// UpdatePlacementPolicy 原子替换本节点的放置策略（#430 placement reload）。
//
// 该操作不直接驱逐/迁移已持有账号；调用方可随后调用 RebalancePlacement（或
// 启用 placement watch）按阈值/冷却安全收敛。策略校验失败不改变当前策略。
func (m *AccountManager) UpdatePlacementPolicy(policy PlacementPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.cfg.Placement = policy
	return nil
}

// PlacementReport 返回当前放置策略、watch 状态与逐账号判定。
func (m *AccountManager) PlacementReport() PlacementReport {
	statuses := m.Status()
	cfg := m.cfg.PlacementWatch.Normalize()
	m.mu.Lock()
	running := m.placementWatchRunning
	lastEval := m.placementLastEval
	lastActions := append([]PlacementAction(nil), m.placementLastActions...)
	counters := m.placementWatchCounters
	policy := m.cfg.Placement
	trackerSource := m.placementTrackers
	if cfg.DryRun {
		// watch.dry_run 时报告独立的预览追踪器，使运维能看到连续 dry-run 观测进度；
		// 真实追踪器/指标不受影响。
		trackerSource = m.placementPreview
	}
	trackers := make(map[string]placementTracker, len(trackerSource))
	maps.Copy(trackers, trackerSource)
	lastMoves := make(map[string]time.Time, len(m.placementLastMove))
	maps.Copy(lastMoves, m.placementLastMove)
	m.mu.Unlock()

	accounts := make([]PlacementAccountView, 0, len(statuses))
	for _, st := range statuses {
		decision := policy.Decide(st.Account)
		view := PlacementAccountView{
			Account:    st.Account,
			Owned:      st.Owned,
			Ready:      st.Ready,
			Owner:      st.Owner,
			Epoch:      st.Epoch,
			DrainPhase: st.Drain.Phase,
			Allowed:    decision.Allowed,
			Reason:     decision.Reason,
			Labels:     policy.Labels(st.Account),
		}
		key := st.Account.Key()
		if tracker, ok := trackers[key]; ok {
			view.Watch.PendingSamples = tracker.Samples
			view.Watch.PendingReason = tracker.Reason
			view.Watch.PendingSince = tracker.Since
		}
		if at, ok := lastMoves[key]; ok {
			view.Watch.LastMoveAt = at
			if cfg.Cooldown > 0 {
				view.Watch.CooldownUntil = at.Add(cfg.Cooldown)
				if !at.IsZero() && lastEval.Before(view.Watch.CooldownUntil) {
					view.Watch.BlockedReason = "cooldown"
				}
			}
		}
		accounts = append(accounts, view)
	}

	return PlacementReport{
		SchemaVersion: 1,
		Policy:        policy,
		Watch: PlacementWatchStatus{
			Enabled:                     m.cfg.PlacementWatch.Enabled,
			DryRun:                      m.cfg.PlacementWatch.DryRun,
			Running:                     running,
			IntervalSeconds:             cfg.Interval.Seconds(),
			Hysteresis:                  cfg.Hysteresis,
			MinViolationDurationSeconds: cfg.MinViolationDuration.Seconds(),
			CooldownSeconds:             cfg.Cooldown.Seconds(),
			MaxMovesPerCycle:            cfg.MaxMovesPerCycle,
			LastEvaluationAt:            lastEval,
			LastActions:                 lastActions,
			Evaluations:                 counters.Evaluations,
			Moves:                       counters.Moves,
			MoveErrors:                  counters.MoveErrors,
			WatchBackendErrors:          counters.WatchBackendErrors,
			SkippedDraining:             counters.SkippedDraining,
			SkippedUnready:              counters.SkippedUnready,
			SkippedCooldown:             counters.SkippedCooldown,
			SkippedHysteresis:           counters.SkippedHysteresis,
		},
		Accounts: accounts,
	}
}

type placementOwnedSnapshot struct {
	account identity.AccountRef
	phase   DrainPhase
	rt      *Runtime
}

type placementEvaluation struct {
	snapshot  placementOwnedSnapshot
	ready     bool
	reason    string
	skip      string
	violation bool
}

// RebalancePlacement 评估当前本节点持有的账号是否违反放置策略并可选执行 drain。
//
// 仅当账号处于本节点持有、ready、非 draining，并且连续违反策略达到 hysteresis、
// 最小持续时间与冷却要求时才会生成动作。dryRun=true 时使用独立预览追踪器
// 累计连续观察样本（首次可基于真实追踪器副本模拟），因此从空状态重复 dry-run
// 同样能达到阈值并返回计划；但绝不修改真实追踪器、指标、所有权、冷却 last_move
// 或执行 drain。真实评估会清空预览追踪器，预览结果不会提前触发真实动作。
// 默认策略零值不会产生任何动作。
func (m *AccountManager) RebalancePlacement(ctx context.Context, dryRun bool) (PlacementRebalanceResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PlacementRebalanceResult{}, err
	}
	cfg := m.cfg.PlacementWatch.Normalize()
	now := m.now().UTC()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return PlacementRebalanceResult{}, ErrClosed
	}
	policy := m.cfg.Placement
	owned := make([]placementOwnedSnapshot, 0, len(m.entries))
	for _, entry := range m.entries {
		phase := DrainPhaseRunning
		if entry.rt != nil {
			phase = entry.rt.DrainPhase()
		}
		owned = append(owned, placementOwnedSnapshot{account: entry.account, phase: phase, rt: entry.rt})
	}
	m.mu.Unlock()
	sort.Slice(owned, func(i, j int) bool { return owned[i].account.Key() < owned[j].account.Key() })

	// 第一步：计算每个持有账号的放置判定与不可移动原因。
	evals := make([]placementEvaluation, 0, len(owned))
	active := 0
	for _, snap := range owned {
		ev := placementEvaluation{snapshot: snap}
		switch snap.phase {
		case DrainPhaseDraining, DrainPhaseDrained, DrainPhaseStopped:
			ev.skip = "draining"
			evals = append(evals, ev)
			continue
		}
		active++
		if snap.rt == nil || !snap.rt.Ready() {
			ev.skip = "unready"
			evals = append(evals, ev)
			continue
		}
		ev.ready = true
		decision := policy.Decide(snap.account)
		if !decision.Allowed {
			ev.violation = true
			ev.reason = decision.Reason
		}
		evals = append(evals, ev)
	}

	// 容量超额时，从允许放置且 ready 的账号中按 key 降序选出超额数量；
	// 不可变动的 draining/unready 账号绝不进入候选。
	if policy.Capacity > 0 && active > policy.Capacity {
		excess := active - policy.Capacity
		for i := len(evals) - 1; i >= 0 && excess > 0; i-- {
			ev := &evals[i]
			if ev.skip != "" || !ev.ready || ev.violation {
				continue
			}
			ev.violation = true
			ev.reason = PlacementReasonCapacity
			excess--
		}
	}

	result := PlacementRebalanceResult{
		SchemaVersion: 1,
		GeneratedAt:   now,
		DryRun:        dryRun,
		Evaluated:     len(evals),
		Actions:       make([]PlacementAction, 0),
	}

	// 第二步：更新追踪器并筛选动作。
	type pendingAction struct {
		action PlacementAction
	}
	var pending []pendingAction
	var skippedDraining, skippedUnready uint64

	m.mu.Lock()
	if dryRun {
		// dry-run 使用独立预览追踪器累计观测：回写 placementPreview（不影响真实
		// placementTrackers/计数器/冷却），支持从空状态达到 hysteresis 与
		// min_violation_duration；首次预览可在相同 reason 下以真实追踪器为基准模拟。
		current := make(map[string]bool, len(evals))
		for _, ev := range evals {
			key := ev.snapshot.account.Key()
			current[key] = true
			switch {
			case ev.skip == "draining", ev.skip == "unready":
				delete(m.placementPreview, key)
				continue
			case !ev.violation:
				delete(m.placementPreview, key)
				continue
			}
			tracker, ok := m.placementPreview[key]
			if !ok {
				if real, rok := m.placementTrackers[key]; rok && real.Reason == ev.reason {
					tracker, ok = real, true
				}
			}
			if !ok || tracker.Reason != ev.reason {
				tracker = placementTracker{Reason: ev.reason, Since: now}
			}
			tracker.Samples++
			m.placementPreview[key] = tracker
			if tracker.Samples < cfg.Hysteresis {
				continue
			}
			if cfg.MinViolationDuration > 0 && now.Sub(tracker.Since) < cfg.MinViolationDuration {
				continue
			}
			if at, ok := m.placementLastMove[key]; ok && cfg.Cooldown > 0 && now.Sub(at) < cfg.Cooldown {
				continue
			}
			if m.placementMoving[key] {
				continue
			}
			pending = append(pending, pendingAction{action: PlacementAction{
				Account: ev.snapshot.account, Action: "drain", Reason: ev.reason,
				Samples: tracker.Samples, Executed: false, Result: "planned",
			}})
		}
		for key := range m.placementPreview {
			if !current[key] {
				delete(m.placementPreview, key)
			}
		}
	} else {
		// 真实评估清空隔离的 dry-run 预览，避免预览观测跨模式污染后续模拟。
		clear(m.placementPreview)
		current := make(map[string]bool, len(evals))
		for _, ev := range evals {
			key := ev.snapshot.account.Key()
			current[key] = true
			switch {
			case ev.skip == "draining":
				skippedDraining++
				delete(m.placementTrackers, key)
				continue
			case ev.skip == "unready":
				skippedUnready++
				delete(m.placementTrackers, key)
				continue
			case !ev.violation:
				delete(m.placementTrackers, key)
				continue
			}
			tracker := m.placementTrackers[key]
			if tracker.Reason != ev.reason {
				tracker = placementTracker{Reason: ev.reason, Since: now}
			}
			tracker.Samples++
			m.placementTrackers[key] = tracker
			if tracker.Samples < cfg.Hysteresis {
				m.placementWatchCounters.SkippedHysteresis++
				continue
			}
			if cfg.MinViolationDuration > 0 && now.Sub(tracker.Since) < cfg.MinViolationDuration {
				m.placementWatchCounters.SkippedHysteresis++
				continue
			}
			if at, ok := m.placementLastMove[key]; ok && cfg.Cooldown > 0 && now.Sub(at) < cfg.Cooldown {
				m.placementWatchCounters.SkippedCooldown++
				continue
			}
			if m.placementMoving[key] {
				continue
			}
			pending = append(pending, pendingAction{action: PlacementAction{
				Account: ev.snapshot.account, Action: "drain", Reason: ev.reason,
				Samples: tracker.Samples, Executed: false, Result: "pending",
			}})
		}
		// 清理已不再持有的账号追踪器；保留 lastMove 以维持冷却语义。
		for key := range m.placementTrackers {
			if !current[key] {
				delete(m.placementTrackers, key)
			}
		}
		m.placementWatchCounters.SkippedDraining += skippedDraining
		m.placementWatchCounters.SkippedUnready += skippedUnready
	}
	m.mu.Unlock()

	if len(pending) > cfg.MaxMovesPerCycle {
		if dryRun {
			result.Deferred = len(pending) - cfg.MaxMovesPerCycle
		} else {
			result.Deferred = len(pending) - cfg.MaxMovesPerCycle
		}
		pending = pending[:cfg.MaxMovesPerCycle]
	}

	actions := make([]PlacementAction, 0, len(pending))
	if dryRun {
		for _, p := range pending {
			actions = append(actions, p.action)
		}
		result.Actions = actions
		return result, nil
	}

	for _, item := range pending {
		act := item.action
		key := act.Account.Key()
		m.mu.Lock()
		entry, stillOwned := m.entries[key]
		if !stillOwned || entry == nil || entry.rt == nil || entry.rt.DrainPhase() == DrainPhaseDraining || m.placementMoving[key] {
			m.mu.Unlock()
			continue
		}
		if entry.rt == nil || !entry.rt.Ready() {
			m.mu.Unlock()
			continue
		}
		if m.placementMoving == nil {
			m.placementMoving = make(map[string]bool)
		}
		m.placementMoving[key] = true
		if m.placementLastMove == nil {
			m.placementLastMove = make(map[string]time.Time)
		}
		m.placementLastMove[key] = now
		m.mu.Unlock()

		_, err := m.Drain(ctx, act.Account)

		m.mu.Lock()
		delete(m.placementMoving, key)
		if err != nil {
			m.placementWatchCounters.MoveErrors++
			act.Result = "error"
			act.Error = err.Error()
		} else {
			m.placementWatchCounters.Moves++
			act.Result = "success"
		}
		act.Executed = true
		m.mu.Unlock()
		actions = append(actions, act)
	}

	m.mu.Lock()
	m.placementWatchCounters.Evaluations++
	m.placementLastEval = now
	m.placementLastActions = append([]PlacementAction(nil), actions...)
	m.mu.Unlock()

	result.Actions = actions
	return result, nil
}

// RunPlacementWatch 启动可选的 placement watch 循环，直到 ctx 取消。
//
// 它订阅 lease.Assigner.Watch 的归属变化，并以 cfg.Interval 周期性评估作为
// 兜底；watch 后端失败或通道关闭时不会影响 Reconcile，只记录 WatchBackendErrors
// 并在后续 tick 重试订阅。
func (m *AccountManager) RunPlacementWatch(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg.PlacementWatch.Normalize()
	if !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.placementWatchRunning = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.placementWatchRunning = false
		m.mu.Unlock()
	}()

	var watchCh <-chan lease.Assignment
	if ch, err := m.cfg.Leases.Watch(ctx); err != nil {
		m.noteWatchBackendError(err)
	} else {
		watchCh = ch
	}

	evaluate := func() {
		if ctx.Err() != nil {
			return
		}
		if _, err := m.RebalancePlacement(ctx, cfg.DryRun); err != nil && ctx.Err() == nil && m.cfg.OnError != nil {
			m.cfg.OnError(fmt.Errorf("runtime: placement rebalance: %w", err))
		}
		if m.afterPlacementEval != nil {
			m.afterPlacementEval()
		}
	}

	ticks, stop := m.newTicker(cfg.Interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-watchCh:
			if !ok {
				watchCh = nil
				continue
			}
			evaluate()
		case <-ticks:
			if watchCh == nil {
				if ch, err := m.cfg.Leases.Watch(ctx); err != nil {
					m.noteWatchBackendError(err)
				} else {
					watchCh = ch
				}
			}
			evaluate()
		}
	}
}

func (m *AccountManager) noteWatchBackendError(err error) {
	m.mu.Lock()
	m.placementWatchCounters.WatchBackendErrors++
	m.mu.Unlock()
	if m.cfg.OnError != nil && err != nil {
		m.cfg.OnError(fmt.Errorf("runtime: placement watch: %w", err))
	}
}
