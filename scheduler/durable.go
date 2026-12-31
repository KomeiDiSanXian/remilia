package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ErrNotOwner 表示当前调度器实例不持有租约/所有权，cluster-singleton 任务
// 拒绝执行或手动触发（#431）。
var ErrNotOwner = errors.New("scheduler: not lease owner")

// ErrStaleOwner 表示提交作业结果时所有权/epoch 已过期，提交被 fencing 拒绝。
var ErrStaleOwner = errors.New("scheduler: stale owner or epoch")

// MissedPolicy 描述迟到/恢复时对错过的 cron 触发点的处理策略。
type MissedPolicy string

const (
	// MissedSkip 跳过所有错过触发点，只把 Next 推进到当前时间之后（默认）。
	MissedSkip MissedPolicy = "skip"
	// MissedRunOnce 最多补跑一次（取最近一次错过触发点），其余跳过。
	MissedRunOnce MissedPolicy = "run-once"
	// MissedBackfill 按时间顺序补跑最多 MaxBackfill 次错过触发点，其余跳过。
	MissedBackfill MissedPolicy = "backfill"
)

// ParseMissedPolicy 解析错过策略；兼容 run_once/runonce 写法。
func ParseMissedPolicy(raw string) (MissedPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "skip":
		return MissedSkip, nil
	case "run-once", "run_once", "runonce":
		return MissedRunOnce, nil
	case "backfill", "bounded-backfill", "bounded_backfill":
		return MissedBackfill, nil
	default:
		return "", fmt.Errorf("scheduler: unsupported missed policy %q (want skip|run-once|backfill)", raw)
	}
}

// Ownership 是调度器/作业管理器可见的租约 fencing 视图。
//
// Owned 为 false 时非 owner 不得触发 cluster-singleton 任务、不得写共享状态；
// Epoch 在租约接管时单调递增，用于拒绝旧 owner 的迟到提交。
type Ownership interface {
	Owner() string
	Epoch() uint64
	Owned() bool
}

// Stats 是 scheduler/job 的进程内累计指标快照（也导出到 Prometheus）。
type Stats struct {
	Scheduled        uint64 `json:"scheduled"`
	Runs             uint64 `json:"runs"`
	Failures         uint64 `json:"failures"`
	Retries          uint64 `json:"retries"`
	Missed           uint64 `json:"missed"`
	LeaderSkips      uint64 `json:"leader_skips"`
	RetentionCleanup uint64 `json:"retention_cleanup"`
	Corrupt          uint64 `json:"corrupt"`
	StaleCommits     uint64 `json:"stale_commits"`
	ClaimConflicts   uint64 `json:"claim_conflicts"`
	Recovered        uint64 `json:"recovered"`
}

// Stats 返回累计指标快照。
func (s *Scheduler) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	return Stats{
		Scheduled:        s.metrics.scheduled.Load(),
		Runs:             s.metrics.runs.Load(),
		Failures:         s.metrics.failures.Load(),
		Retries:          s.metrics.retries.Load(),
		Missed:           s.metrics.missed.Load(),
		LeaderSkips:      s.metrics.leaderSkips.Load(),
		RetentionCleanup: s.metrics.retentionCleanup.Load(),
		Corrupt:          s.metrics.corrupt.Load(),
		StaleCommits:     s.metrics.staleCommits.Load(),
		ClaimConflicts:   s.metrics.claimConflicts.Load(),
		Recovered:        s.metrics.recovered.Load(),
	}
}

type schedulerMetrics struct {
	scheduled        atomic.Uint64
	runs             atomic.Uint64
	failures         atomic.Uint64
	retries          atomic.Uint64
	missed           atomic.Uint64
	leaderSkips      atomic.Uint64
	retentionCleanup atomic.Uint64
	corrupt          atomic.Uint64
	staleCommits     atomic.Uint64
	claimConflicts   atomic.Uint64
	recovered        atomic.Uint64
}

const (
	schedulerSchemaVersion = 1
	defaultMaxBackfill     = 1
	defaultMaxPersisted    = 256
	maxClaimAttempts       = 2
	defaultClaimRetention  = 24 * time.Hour
	maxClaimRecords        = 512
	missedScanLimit        = 4096
	// missedCountLimit 限制一次大间隔恢复为 missed 指标/计数扫描的最大触发点数（#688）；
	// 超过时显式标记 truncated/“>=”，避免把截断值当作精确计数。
	missedCountLimit = 4 * missedScanLimit
)

type durableState struct {
	store            state.Store
	ownership        Ownership
	onError          func(error)
	namespace        string
	missedPolicy     MissedPolicy
	cronDefaults     CronOptions
	maxBackfill      int
	historyRetention time.Duration
	maxJobs          int
	claimRetention   time.Duration
	ops              int
	missedPolicySet  bool
	loaded           bool
	lastOwned        bool
	ownershipInit    bool
}

func newDurableState() *durableState {
	return &durableState{
		namespace:      "scheduler",
		missedPolicy:   MissedSkip,
		maxBackfill:    defaultMaxBackfill,
		maxJobs:        defaultMaxPersisted,
		claimRetention: defaultClaimRetention,
	}
}

// WithState 启用持久化：作业定义/状态/有界历史/取消状态写入 account-scoped
// state.Store（#431）。未配置时保持原有纯内存行为。
func WithState(store state.Store) Option {
	return func(s *Scheduler) {
		if store != nil {
			s.dur.store = store
		}
	}
}

// WithNamespace 设置持久化 namespace；默认 "scheduler"。
func WithNamespace(namespace string) Option {
	return func(s *Scheduler) {
		if namespace != "" {
			s.dur.namespace = namespace
		}
	}
}

// WithOwnership 注入 lease 所有权/epoch fencing 视图。
func WithOwnership(o Ownership) Option {
	return func(s *Scheduler) {
		if o != nil {
			s.dur.ownership = o
		}
	}
}

// WithMissedPolicy 设置错过触发点策略（skip|run-once|backfill）。
func WithMissedPolicy(p MissedPolicy) Option {
	return func(s *Scheduler) {
		if p == "" {
			return
		}
		if parsed, err := ParseMissedPolicy(string(p)); err == nil {
			s.dur.missedPolicy = parsed
			s.dur.missedPolicySet = true
		}
	}
}

// WithMaxBackfill 设置 backfill 单次恢复最多补跑的触发点数；<=0 使用默认 1。
func WithMaxBackfill(n int) Option {
	return func(s *Scheduler) {
		if n > 0 {
			s.dur.maxBackfill = n
		}
	}
}

// WithCronDefaults 设置 AddCron 未显式提供时区/jitter 时的默认值。
func WithCronDefaults(opts CronOptions) Option {
	return func(s *Scheduler) {
		s.dur.cronDefaults = opts
	}
}

// WithHistoryRetention 设置历史记录按时间保留窗口；<=0 表示不按时间淘汰（仍按
// HistoryLimit 条数有界）。
func WithHistoryRetention(d time.Duration) Option {
	return func(s *Scheduler) {
		if d >= 0 {
			s.dur.historyRetention = d
		}
	}
}

// WithMaxRetainedJobs 设置持久化作业记录条数上限；<=0 使用默认 256。
func WithMaxRetainedJobs(n int) Option {
	return func(s *Scheduler) {
		if n > 0 {
			s.dur.maxJobs = n
		}
	}
}

// WithClaimRetention 设置幂等 claim 记录的最短保留时间；<=0 使用默认 24h。
func WithClaimRetention(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.dur.claimRetention = d
		}
	}
}

// WithPersistError 设置持久化/损坏状态/陈旧提交等错误回调。
func WithPersistError(fn func(error)) Option {
	return func(s *Scheduler) {
		s.dur.onError = fn
	}
}

func (s *Scheduler) durableEnabled() bool {
	return s != nil && s.dur != nil && s.dur.store != nil
}

func (s *Scheduler) reportPersistError(err error) {
	if err != nil && s.dur != nil && s.dur.onError != nil {
		s.dur.onError(err)
	}
}

func (s *Scheduler) ownedNow() (bool, string, uint64) {
	if s.dur == nil || s.dur.ownership == nil {
		return true, "local", 0
	}
	return s.dur.ownership.Owned(), s.dur.ownership.Owner(), s.dur.ownership.Epoch()
}

func (s *Scheduler) effectiveMissedPolicy() (MissedPolicy, bool) {
	if s == nil || s.dur == nil {
		return MissedSkip, false
	}
	if s.dur.missedPolicySet {
		return s.dur.missedPolicy, true
	}
	if s.durableEnabled() {
		return s.dur.missedPolicy, true
	}
	return MissedSkip, false
}

type persistedSchedulerJob struct {
	Next         time.Time      `json:"next,omitzero"`
	LastStart    time.Time      `json:"last_start,omitzero"`
	LastEnd      time.Time      `json:"last_end,omitzero"`
	UpdatedAt    time.Time      `json:"updated_at,omitzero"`
	Extra        map[string]any `json:"extra,omitempty"`
	Name         string         `json:"name"`
	Kind         string         `json:"kind"`
	Schedule     string         `json:"schedule,omitempty"`
	Timezone     string         `json:"timezone,omitempty"`
	MissedPolicy MissedPolicy   `json:"missed_policy,omitempty"`
	LastError    string         `json:"last_error,omitempty"`
	Owner        string         `json:"owner,omitempty"`
	History      []RunRecord    `json:"history,omitempty"`
	// PendingOccurrences/FinalizePending 记录部分 backfill / finalize 中止后的
	// 未完成进度（#704）：仅追加可选字段，旧读取方忽略未知字段。
	PendingOccurrences []time.Time   `json:"pending_occurrences,omitempty"`
	SchemaVersion      int           `json:"schema_version"`
	Jitter             time.Duration `json:"jitter,omitempty"`
	JitterSeed         uint64        `json:"jitter_seed,omitempty"`
	Interval           time.Duration `json:"interval,omitempty"`
	MaxBackfill        int           `json:"max_backfill,omitempty"`
	LastDuration       time.Duration `json:"last_duration,omitempty"`
	Runs               int64         `json:"runs,omitempty"`
	Failures           int64         `json:"failures,omitempty"`
	Skips              int64         `json:"skips,omitempty"`
	Epoch              uint64        `json:"epoch,omitempty"`
	MissedTotal        int64         `json:"missed_total,omitempty"`
	LeaderSkips        int64         `json:"leader_skips,omitempty"`
	Singleton          bool          `json:"singleton,omitempty"`
	Removed            bool          `json:"removed,omitempty"`
	Canceled           bool          `json:"canceled,omitempty"`
	HasRun             bool          `json:"has_run,omitempty"`
	LastSuccess        bool          `json:"last_success,omitempty"`
	FinalizePending    bool          `json:"finalize_pending,omitempty"`
}

type claimRecord struct {
	SchemaVersion int       `json:"schema_version"`
	Job           string    `json:"job"`
	Occurrence    time.Time `json:"occurrence"`
	Owner         string    `json:"owner,omitempty"`
	Epoch         uint64    `json:"epoch"`
	Attempts      int       `json:"attempts"`
	ClaimedAt     time.Time `json:"claimed_at,omitzero"`
}

func schedulerJobKey(name string) string { return "job/" + name }

func schedulerClaimKey(name string, occurrence time.Time) string {
	return "claim/" + name + "/" + strconv.FormatInt(occurrence.UTC().UnixNano(), 10)
}

// ErrRecordIncompatible 表示 scheduler 持久化记录 schema 版本缺失或不兼容。
var ErrRecordIncompatible = errors.New("scheduler: persisted job schema incompatible")

// ErrRecordCorrupt 表示 scheduler 持久化记录 JSON 损坏。
var ErrRecordCorrupt = errors.New("scheduler: corrupt persisted job record")

func (s *Scheduler) decodeJobRecord(raw []byte) (persistedSchedulerJob, error) {
	var rec persistedSchedulerJob
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return persistedSchedulerJob{}, fmt.Errorf("%w: corrupt job record: %v", ErrRecordCorrupt, err)
	}
	if rec.SchemaVersion != schedulerSchemaVersion {
		if rec.SchemaVersion == 0 {
			return persistedSchedulerJob{}, fmt.Errorf("%w: missing schema_version (pre-2.0 scheduler records are unsupported)",
				ErrRecordIncompatible)
		} else if rec.SchemaVersion > schedulerSchemaVersion {
			return persistedSchedulerJob{}, fmt.Errorf("%w: unsupported job schema version %d (want <= %d)",
				ErrRecordIncompatible, rec.SchemaVersion, schedulerSchemaVersion)
		} else {
			return persistedSchedulerJob{}, fmt.Errorf("%w: corrupt job record: unsupported job schema version %d",
				ErrRecordCorrupt, rec.SchemaVersion)
		}
	}
	if rec.Name == "" {
		return persistedSchedulerJob{}, fmt.Errorf("%w: missing name", ErrRecordCorrupt)
	}
	return rec, nil
}

func (s *Scheduler) loadPersistedJob(name string) (*persistedSchedulerJob, []byte, error) {
	if !s.durableEnabled() || name == "" {
		return nil, nil, nil
	}
	raw, err := s.dur.store.Get(context.Background(), s.dur.namespace, schedulerJobKey(name))
	if errors.Is(err, state.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("scheduler: read job %s: %w", name, err)
	}
	rec, err := s.decodeJobRecord(raw)
	if err != nil {
		s.metrics.corrupt.Add(1)
		s.reportPersistError(err)
		return nil, nil, err
	}
	return &rec, raw, nil
}

func (s *Scheduler) newPersistedJobLocked(j *job) persistedSchedulerJob {
	owned, owner, epoch := s.ownedNow()
	rec := persistedSchedulerJob{
		SchemaVersion:      schedulerSchemaVersion,
		Name:               j.name,
		Kind:               kindOf(j),
		Schedule:           j.scheduleExpr,
		Interval:           j.interval,
		Singleton:          j.singleton,
		MissedPolicy:       j.missedPolicy,
		MaxBackfill:        j.maxBackfill,
		Next:               j.next,
		Removed:            j.removed,
		Canceled:           j.canceled,
		HasRun:             j.hasRun,
		LastSuccess:        j.lastSuccess,
		LastStart:          j.lastStart,
		LastEnd:            j.lastEnd,
		LastDuration:       j.lastDuration,
		LastError:          j.lastError,
		Runs:               j.runs,
		Failures:           j.failures,
		Skips:              j.skips,
		History:            append([]RunRecord(nil), j.history...),
		PendingOccurrences: append([]time.Time(nil), j.pending...),
		FinalizePending:    j.finalizePending,
		UpdatedAt:          s.now().UTC(),
	}
	if owned {
		rec.Owner = owner
		rec.Epoch = epoch
	}
	if j.schedule != nil {
		opts := j.schedule.Options()
		rec.Timezone = opts.Timezone
		rec.Jitter = opts.Jitter
		rec.JitterSeed = opts.JitterSeed
	}
	return rec
}

func kindOf(j *job) string {
	switch {
	case j == nil:
		return ""
	case j.once:
		return "after"
	case j.schedule != nil:
		return "cron"
	default:
		return "every"
	}
}

// persistJobLocked 把作业当前状态写回 state.Store。
//
// 若当前实例不再持有租约或提交时状态已被新 epoch 覆盖，则拒绝提交并计入
// StaleCommits（#431 fencing）。
func (s *Scheduler) persistJobLocked(j *job, runOwner string, runEpoch uint64) error {
	if !s.durableEnabled() || j == nil || j.name == "" {
		return nil
	}
	if s.dur.ownership != nil {
		owned, owner, epoch := s.ownedNow()
		if !owned {
			s.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s owner=%s epoch=%d", ErrStaleOwner, j.name, owner, epoch)
		}
		if runOwner != "" && owner != runOwner {
			s.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s owner=%s want %s", ErrStaleOwner, j.name, owner, runOwner)
		}
		if runOwner != "" && epoch != runEpoch {
			s.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s epoch=%d want %d", ErrStaleOwner, j.name, epoch, runEpoch)
		}
	}
	rec := s.newPersistedJobLocked(j)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("scheduler: encode job %s: %w", j.name, err)
	}
	expected := j.persistedRaw
	if expected == nil {
		// 新建记录：先尝试 CAS(nil)；若并发已创建则重新读取并比较 epoch。
		ok, err := s.dur.store.CAS(context.Background(), s.dur.namespace, schedulerJobKey(j.name), nil, raw)
		if err != nil {
			return fmt.Errorf("scheduler: persist job %s: %w", j.name, err)
		}
		if ok {
			j.persistedRaw = raw
			j.reactivated = false
			s.afterPersistLocked()
			return nil
		}
		curRaw, getErr := s.dur.store.Get(context.Background(), s.dur.namespace, schedulerJobKey(j.name))
		if getErr != nil && !errors.Is(getErr, state.ErrNotFound) {
			return fmt.Errorf("scheduler: read job %s after CAS conflict: %w", j.name, getErr)
		}
		if getErr == nil {
			cur, decErr := s.decodeJobRecord(curRaw)
			if decErr != nil {
				// 损坏/未来版本记录必须保留字节并返回 typed error，禁止删除后覆盖。
				return fmt.Errorf("scheduler: job %s: %w", j.name, decErr)
			}
			if s.isStaleAgainst(cur, runOwner, runEpoch) {
				s.metrics.staleCommits.Add(1)
				return fmt.Errorf("%w: job %s epoch=%d current=%d", ErrStaleOwner, j.name, runEpoch, cur.Epoch)
			}
			// 同 owner 并发更新：保留当前状态再重试一次。
			expected = curRaw
		}
	}
	if expected == nil {
		ok, err := s.dur.store.CAS(context.Background(), s.dur.namespace, schedulerJobKey(j.name), nil, raw)
		if err != nil {
			return fmt.Errorf("scheduler: persist job %s: %w", j.name, err)
		}
		if !ok {
			s.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s create raced", ErrStaleOwner, j.name)
		}
		j.persistedRaw = raw
		j.reactivated = false
		s.afterPersistLocked()
		return nil
	}
	ok, err := s.dur.store.CAS(context.Background(), s.dur.namespace, schedulerJobKey(j.name), expected, raw)
	if err != nil {
		return fmt.Errorf("scheduler: persist job %s: %w", j.name, err)
	}
	if !ok {
		curRaw, getErr := s.dur.store.Get(context.Background(), s.dur.namespace, schedulerJobKey(j.name))
		if getErr == nil {
			if cur, decErr := s.decodeJobRecord(curRaw); decErr == nil && s.isStaleAgainst(cur, runOwner, runEpoch) {
				s.metrics.staleCommits.Add(1)
				return fmt.Errorf("%w: job %s epoch=%d current=%d", ErrStaleOwner, j.name, runEpoch, cur.Epoch)
			}
		}
		s.metrics.staleCommits.Add(1)
		return fmt.Errorf("%w: job %s persists conflicted", ErrStaleOwner, j.name)
	}
	j.persistedRaw = raw
	j.reactivated = false
	s.afterPersistLocked()
	return nil
}

func (s *Scheduler) isStaleAgainst(cur persistedSchedulerJob, runOwner string, runEpoch uint64) bool {
	if s.dur == nil || s.dur.ownership == nil {
		return false
	}
	owned, owner, epoch := s.ownedNow()
	if !owned {
		return true
	}
	if cur.Epoch > epoch || (cur.Owner != "" && cur.Owner != owner) {
		return true
	}
	if runOwner != "" && (cur.Owner != runOwner || cur.Epoch > runEpoch) {
		return true
	}
	return false
}

func (s *Scheduler) applyPersistedLocked(j *job, rec persistedSchedulerJob, raw []byte) {
	j.persistedRaw = append([]byte(nil), raw...)
	j.reactivated = false
	if rec.Canceled || rec.Removed {
		j.canceled = rec.Canceled
		j.removed = rec.Removed
		if rec.Canceled && !rec.Removed {
			j.removed = true
		}
		// 已取消/已结束的持久任务不重新挂调度。
		if rec.Canceled && rec.Removed {
			s.markRemovedLocked(j)
		}
	}
	if rec.Kind == kindOf(j) && rec.Schedule == j.scheduleExpr && rec.Interval == j.interval {
		if rec.Canceled || rec.Removed {
			j.pending = nil
			j.finalizePending = false
		} else {
			j.pending = append([]time.Time(nil), rec.PendingOccurrences...)
			j.finalizePending = rec.FinalizePending
		}
		if !rec.Next.IsZero() {
			j.next = rec.Next
			if j.schedule != nil && rec.Next.Before(s.now()) {
				j.recoveredDue = true
			}
		}
	}
	s.applyPersistedStateLocked(j, rec)
}

// applyPersistedRegistrationLocked 在重新注册同名任务时合并持久记录。
//
// 持久记录处于 canceled/removed 终态时，重新注册代表新的激活意图：
// 清除终态并按当前定义使用新的 Next（不继承旧终态记录的过期 Next）；历史/
// 计数保留用于可观测性。显式取消在未重新注册时仍由 applyPersistedLocked
// 保持终态，不会因重启自动复活。
func (s *Scheduler) applyPersistedRegistrationLocked(j *job, rec persistedSchedulerJob, raw []byte) {
	if rec.Canceled || rec.Removed {
		j.persistedRaw = append([]byte(nil), raw...)
		j.removed = false
		j.canceled = false
		j.reactivated = true
		s.applyPersistedStateLocked(j, rec)
		return
	}
	s.applyPersistedLocked(j, rec, raw)
}

func (s *Scheduler) applyPersistedStateLocked(j *job, rec persistedSchedulerJob) {
	j.hasRun = rec.HasRun
	j.lastSuccess = rec.LastSuccess
	j.lastStart = rec.LastStart
	j.lastEnd = rec.LastEnd
	j.lastDuration = rec.LastDuration
	j.lastError = rec.LastError
	j.runs = rec.Runs
	j.failures = rec.Failures
	j.skips = rec.Skips
	j.history = s.trimHistoryLocked(append([]RunRecord(nil), rec.History...))
}

// loadDurableLocked 读取 account-scoped state 中全部 scheduler 记录。
// 损坏记录会被隔离、计数并向 OnError 报告；不影响其他记录。
func (s *Scheduler) loadDurableLocked() {
	if !s.durableEnabled() || s.dur.loaded {
		return
	}
	items, err := s.dur.store.List(context.Background(), s.dur.namespace, "job/", 0)
	if err != nil {
		s.reportPersistError(fmt.Errorf("scheduler: list persisted jobs: %w", err))
		return
	}
	// 仅在 List 成功后标记已加载；瞬时错误必须在下次访问时重试，避免永久隐藏持久作业。
	s.dur.loaded = true
	for _, item := range items {
		rec, err := s.decodeJobRecord(item.Value)
		if err != nil {
			s.metrics.corrupt.Add(1)
			s.reportPersistError(err)
			continue
		}
		if existing := s.findAnyLocked(rec.Name); existing != nil {
			// 已注册作业在 Add/AddCron 时已合并持久状态；首次加载不得再次
			// 覆盖在途内存状态或把当前正常到期误判为恢复 missed。所有权切换
			// 时由 resyncPersistedLocked 显式同步。
			continue
		}
		j := s.jobFromPersistedLocked(rec, item.Value)
		if j == nil {
			s.metrics.corrupt.Add(1)
			s.reportPersistError(fmt.Errorf("scheduler: corrupt job record %s: invalid kind", rec.Name))
			continue
		}
		s.jobs = append(s.jobs, j)
		s.metrics.recovered.Add(1)
	}
	s.compactLocked()
	s.cleanupRetentionLocked()
}

func (s *Scheduler) jobFromPersistedLocked(rec persistedSchedulerJob, raw []byte) *job {
	j := &job{
		name:         rec.Name,
		interval:     rec.Interval,
		scheduleExpr: rec.Schedule,
		next:         rec.Next,
		removed:      rec.Removed,
		canceled:     rec.Canceled,
		persistedRaw: append([]byte(nil), raw...),
		orphan:       true,
		singleton:    rec.Singleton,
		missedPolicy: rec.MissedPolicy,
		maxBackfill:  rec.MaxBackfill,
	}
	switch rec.Kind {
	case "after":
		j.once = true
	case "every":
	case "cron":
		opts := CronOptions{Timezone: rec.Timezone, Jitter: rec.Jitter, JitterSeed: rec.JitterSeed}
		cron, err := ParseCronWithOptions(rec.Schedule, opts)
		if err != nil {
			return nil
		}
		j.schedule = cron
	default:
		return nil
	}
	s.applyPersistedLocked(j, rec, raw)
	return j
}

// trimHistoryLocked 应用条数上限与时间保留窗口（#431）。
func (s *Scheduler) trimHistoryLocked(history []RunRecord) []RunRecord {
	if len(history) == 0 {
		return history
	}
	limit := s.historyLimit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if s.dur != nil && s.dur.historyRetention > 0 {
		cutoff := s.now().Add(-s.dur.historyRetention)
		kept := history[:0]
		dropped := 0
		for _, rec := range history {
			ts := rec.End
			if ts.IsZero() {
				ts = rec.Start
			}
			if !ts.IsZero() && ts.Before(cutoff) {
				dropped++
				continue
			}
			kept = append(kept, rec)
		}
		if dropped > 0 {
			s.metrics.retentionCleanup.Add(uint64(dropped))
		}
		history = kept
	}
	if len(history) > limit {
		dropped := len(history) - limit
		s.metrics.retentionCleanup.Add(uint64(dropped))
		history = append([]RunRecord(nil), history[dropped:]...)
	}
	return history
}

// cleanupRetentionLocked 回收超限的持久作业与过期 claim 记录。
func (s *Scheduler) cleanupRetentionLocked() {
	if !s.durableEnabled() {
		return
	}
	maxJobs := s.dur.maxJobs
	if maxJobs > 0 {
		items, err := s.dur.store.List(context.Background(), s.dur.namespace, "job/", 0)
		if err == nil && len(items) > maxJobs {
			type candidate struct {
				key  string
				name string
				raw  []byte
				at   time.Time
			}
			cands := make([]candidate, 0, len(items))
			for _, item := range items {
				rec, decErr := s.decodeJobRecord(item.Value)
				if decErr != nil {
					continue
				}
				// 只回收已移除/已取消的终态记录；活跃任务即使超过 max_jobs 也必须保留，
				// 避免删除其持久记录后内存 persistedRaw 失配导致后续 CAS 全部失败。
				if !rec.Removed && !rec.Canceled {
					continue
				}
				cands = append(cands, candidate{
					key: item.Key, name: rec.Name, raw: item.Value, at: rec.UpdatedAt,
				})
			}
			sort.Slice(cands, func(i, j int) bool {
				if !cands[i].at.Equal(cands[j].at) {
					return cands[i].at.Before(cands[j].at)
				}
				return cands[i].key < cands[j].key
			})
			excess := len(items) - maxJobs
			deleted := 0
			for _, c := range cands {
				if deleted >= excess {
					break
				}
				if err := s.dur.store.Delete(context.Background(), s.dur.namespace, c.key); err != nil {
					s.reportPersistError(fmt.Errorf("scheduler: retention delete %s: %w", c.key, err))
					continue
				}
				deleted++
				s.metrics.retentionCleanup.Add(1)
				s.reconcileEvictedJobLocked(c.name, c.raw)
			}
		} else if err != nil {
			s.reportPersistError(fmt.Errorf("scheduler: list persisted jobs for retention: %w", err))
		}
	}
	// claim 记录回收：按保留时间删除过期记录，并保留最近 maxClaimRecords 条。
	claims, err := s.dur.store.List(context.Background(), s.dur.namespace, "claim/", 0)
	if err != nil {
		return
	}
	now := s.now()
	cutoff := now.Add(-s.dur.claimRetention)
	type claimItem struct {
		key string
		at  time.Time
	}
	kept := make([]claimItem, 0, len(claims))
	deleted := 0
	for _, item := range claims {
		var rec claimRecord
		at := time.Time{}
		if err := jsonx.Unmarshal(item.Value, &rec); err == nil {
			at = rec.ClaimedAt
		}
		if !at.IsZero() && at.Before(cutoff) {
			if err := s.dur.store.Delete(context.Background(), s.dur.namespace, item.Key); err == nil {
				s.metrics.retentionCleanup.Add(1)
				deleted++
			}
			continue
		}
		kept = append(kept, claimItem{key: item.Key, at: at})
	}
	if len(kept) > maxClaimRecords {
		sort.Slice(kept, func(i, j int) bool {
			if !kept[i].at.Equal(kept[j].at) {
				return kept[i].at.Before(kept[j].at)
			}
			return kept[i].key < kept[j].key
		})
		for _, c := range kept[:len(kept)-maxClaimRecords] {
			if err := s.dur.store.Delete(context.Background(), s.dur.namespace, c.key); err == nil {
				s.metrics.retentionCleanup.Add(1)
				deleted++
			}
		}
	}
	_ = deleted
}

// reconcileEvictedJobLocked 在回收持久记录后清除对应内存任务的 persistedRaw，
// 避免后续持久化继续用已删除记录的旧字节做 CAS 而永久冲突（#892）。
// 终态任务仍保留在内存用于 Status/History 可观测性（受 maxRetainedRemovedJobs 约束）。
func (s *Scheduler) reconcileEvictedJobLocked(name string, raw []byte) {
	for _, j := range s.jobs {
		if j.name != name {
			continue
		}
		if len(j.persistedRaw) > 0 && bytes.Equal(j.persistedRaw, raw) {
			j.persistedRaw = nil
		}
	}
}

// persistRegistrationLocked 持久化作业注册定义（#431）。
//
// 插件 Setup/Prepare 可能发生在拿到账号租约之前或 standby 预准备阶段：
// 此时不得覆盖现有 owner 的状态记录；仅在记录不存在时创建元数据。拿到租约后
// 的常规状态变更走 persistJobLocked 的严格 fencing 校验。
func (s *Scheduler) persistRegistrationLocked(j *job, existed bool) error {
	if !s.durableEnabled() {
		return nil
	}
	owned, _, _ := s.ownedNow()
	if owned {
		return s.persistJobLocked(j, "", 0)
	}
	if existed {
		return nil
	}
	rec := s.newPersistedJobLocked(j)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	ok, err := s.dur.store.CAS(context.Background(), s.dur.namespace, schedulerJobKey(j.name), nil, raw)
	if err != nil {
		return err
	}
	if ok {
		j.persistedRaw = raw
		return nil
	}
	curRaw, getErr := s.dur.store.Get(context.Background(), s.dur.namespace, schedulerJobKey(j.name))
	if getErr != nil {
		if errors.Is(getErr, state.ErrNotFound) {
			return nil
		}
		return getErr
	}
	cur, decErr := s.decodeJobRecord(curRaw)
	if decErr != nil {
		return decErr
	}
	if cur.Canceled || cur.Removed {
		// 并发创建/取消竞争下仍按重新注册意图激活本地任务，待取得所有权后补写。
		s.applyPersistedRegistrationLocked(j, cur, curRaw)
		return nil
	}
	s.applyPersistedLocked(j, cur, curRaw)
	return nil
}

func (s *Scheduler) afterPersistLocked() {
	if s.dur == nil {
		return
	}
	s.dur.ops++
	if s.dur.ops%64 == 0 {
		s.cleanupRetentionLocked()
	}
}

// resyncPersistedLocked 在所有权从非 owner 切换为 owner 时同步共享状态，
// 避免旧的非 owner 本地 Next 推进掩盖接管期间错过的触发点。
func (s *Scheduler) resyncPersistedLocked() {
	if !s.durableEnabled() {
		return
	}
	items, err := s.dur.store.List(context.Background(), s.dur.namespace, "job/", 0)
	if err != nil {
		s.reportPersistError(fmt.Errorf("scheduler: resync persisted jobs: %w", err))
		return
	}
	for _, item := range items {
		rec, decErr := s.decodeJobRecord(item.Value)
		if decErr != nil {
			s.metrics.corrupt.Add(1)
			s.reportPersistError(decErr)
			continue
		}
		existing := s.findAnyLocked(rec.Name)
		if existing == nil {
			if j := s.jobFromPersistedLocked(rec, item.Value); j != nil {
				s.jobs = append(s.jobs, j)
			}
			continue
		}
		if existing.reactivated && (rec.Canceled || rec.Removed) {
			// 重新注册已把本地任务激活；共享记录仍是旧终态时不要把终态覆盖回来，
			// 所有权已可用则立即补写 active 记录。
			if owned, _, _ := s.ownedNow(); owned {
				if err := s.persistJobLocked(existing, "", 0); err != nil {
					s.reportPersistError(err)
				}
			}
			continue
		}
		s.applyPersistedLocked(existing, rec, item.Value)
		if existing.canceled {
			existing.removed = true
		}
	}
	s.compactLocked()
	s.updateTickerLocked()
}

// claimOccurrenceFor 使用 state CAS 原子抢占某个调度触发点（#431）。
//
// 返回 true 表示本实例赢得该触发点；已由其他实例/epoch 抢占时返回 false。
// 同一触发点在旧 epoch 崩溃后可被新 epoch 有限次回收（最多 2 次执行），
// 因此跨重启/接管的重复执行上界为每个触发点 2 次。
func (s *Scheduler) claimOccurrenceFor(ctx context.Context, name string, occurrence time.Time, owner string, epoch uint64) (bool, error) {
	if !s.durableEnabled() {
		return true, nil
	}
	key := schedulerClaimKey(name, occurrence)
	now := s.now().UTC()
	for attempt := range 4 {
		rec := claimRecord{
			SchemaVersion: schedulerSchemaVersion,
			Job:           name,
			Occurrence:    occurrence.UTC(),
			Owner:         owner,
			Epoch:         epoch,
			Attempts:      1,
			ClaimedAt:     now,
		}
		raw, err := jsonx.Marshal(rec)
		if err != nil {
			return false, err
		}
		ok, err := s.dur.store.CAS(ctx, s.dur.namespace, key, nil, raw)
		if err != nil {
			return false, fmt.Errorf("scheduler: claim %s@%s: %w", name, occurrence.Format(time.RFC3339), err)
		}
		if ok {
			return true, nil
		}
		curRaw, err := s.dur.store.Get(ctx, s.dur.namespace, key)
		if errors.Is(err, state.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		var cur claimRecord
		if err := jsonx.Unmarshal(curRaw, &cur); err != nil || cur.SchemaVersion != schedulerSchemaVersion || cur.Job != name {
			s.metrics.corrupt.Add(1)
			s.reportPersistError(fmt.Errorf("scheduler: corrupt claim record for %s@%s", name, occurrence.Format(time.RFC3339)))
			return false, nil
		}
		if cur.InEpoch(owner, epoch) {
			s.metrics.claimConflicts.Add(1)
			return false, nil
		}
		if cur.Epoch >= epoch || cur.Attempts >= maxClaimAttempts {
			s.metrics.claimConflicts.Add(1)
			return false, nil
		}
		next := claimRecord{
			SchemaVersion: schedulerSchemaVersion,
			Job:           name,
			Occurrence:    occurrence.UTC(),
			Owner:         owner,
			Epoch:         epoch,
			Attempts:      cur.Attempts + 1,
			ClaimedAt:     now,
		}
		nextRaw, err := jsonx.Marshal(next)
		if err != nil {
			return false, err
		}
		ok, err = s.dur.store.CAS(ctx, s.dur.namespace, key, curRaw, nextRaw)
		if err != nil {
			return false, err
		}
		if ok {
			s.metrics.claimConflicts.Add(1)
			return true, nil
		}
		if attempt == 3 {
			return false, nil
		}
	}
	return false, nil
}

// releaseClaimsFor 仅释放本实例已 claim 但尚未成功提交/执行完毕的 claim（#689/#704）。
//
// 调用方必须只传入 claimed-but-not-committed 的触发点；已由 recordOccurrence
// 持久化成功的触发点 claim 必须保留，以防重试/接管重复执行已完成触发点。
// 仅删除 owner/epoch 完全匹配自己的 claim，绝不误删新 owner/新 epoch 的抢占；
// 释放后重试可重新执行该未完成触发点（语义仍为 at-least-once）。
func (s *Scheduler) releaseClaimsFor(name string, occurrences []time.Time, owner string, epoch uint64) {
	if !s.durableEnabled() || len(occurrences) == 0 || owner == "" {
		return
	}
	if s.dur.ownership != nil {
		owned, curOwner, curEpoch := s.ownedNow()
		if !owned || curOwner != owner || curEpoch != epoch {
			// 已失去所有权/epoch 已变化：不得用陈旧句柄写共享状态或删除新 owner 的 claim。
			return
		}
	}
	ctx := context.Background()
	for _, occurrence := range occurrences {
		key := schedulerClaimKey(name, occurrence)
		curRaw, err := s.dur.store.Get(ctx, s.dur.namespace, key)
		if err != nil {
			if errors.Is(err, state.ErrNotFound) {
				continue
			}
			s.reportPersistError(fmt.Errorf("scheduler: release claim read %s@%s: %w", name, occurrence.Format(time.RFC3339), err))
			continue
		}
		var cur claimRecord
		if err := jsonx.Unmarshal(curRaw, &cur); err != nil || cur.SchemaVersion != schedulerSchemaVersion || cur.Job != name {
			continue
		}
		if cur.Owner != owner || cur.Epoch != epoch {
			continue
		}
		if _, err := state.DeleteIf(ctx, s.dur.store, s.dur.namespace, key, curRaw); err != nil {
			s.reportPersistError(fmt.Errorf("scheduler: release claim %s@%s: %w", name, occurrence.Format(time.RFC3339), err))
		}
	}
}

func (c claimRecord) InEpoch(owner string, epoch uint64) bool {
	return c.Owner == owner && c.Epoch == epoch
}

type dueTask struct {
	j              *job
	occurrences    []time.Time
	prevSkipMarked bool
	// finalizeOnly 表示触发点已在之前运行中提交，当前仅重试 finalize 持久化（#704）。
	finalizeOnly bool
	// planSnap 保存规划阶段对 job/metrics 的修改，未提交任何触发点即中止时回滚（#704）。
	planSnap    *duePlanSnapshot
	missedAdded uint64
}

type duePlanSnapshot struct {
	skips        int64
	history      []RunRecord
	recoveredDue bool
}
