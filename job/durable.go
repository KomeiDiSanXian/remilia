package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	jobSchemaVersion       = 1
	defaultMaxRetainedJobs = 256
)

// Stats 是 job.Manager 的累计指标快照（也导出到 Prometheus）。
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
	Recovered        uint64 `json:"recovered"`
}

// attemptWriteTracker 记录 ReplaceDeclarative 当前尝试对单个条目的持久化写入归属：
// created 表示键在本次写入前不存在（由本次尝试创建），priorRaw 是首次覆盖前读到的
// 精确字节，writtenRaw 是本次尝试最后一次成功写入的精确字节（#703）。
type attemptWriteTracker struct {
	wrote      bool
	created    bool
	priorRaw   []byte
	writtenRaw []byte
}

func (e *entry) recordAttemptWrite(created bool, priorRaw, writtenRaw []byte) {
	if e == nil || e.attempt == nil {
		return
	}
	a := e.attempt
	if !a.wrote {
		a.wrote = true
		a.created = created
		if !created {
			a.priorRaw = append([]byte(nil), priorRaw...)
		}
	}
	a.writtenRaw = append([]byte(nil), writtenRaw...)
}

// Stats 返回累计指标快照。
func (m *Manager) Stats() Stats {
	if m == nil {
		return Stats{}
	}
	return Stats{
		Scheduled:        m.metrics.scheduled.Load(),
		Runs:             m.metrics.runs.Load(),
		Failures:         m.metrics.failures.Load(),
		Retries:          m.metrics.retries.Load(),
		Missed:           m.metrics.missed.Load(),
		LeaderSkips:      m.metrics.leaderSkips.Load(),
		RetentionCleanup: m.metrics.retentionCleanup.Load(),
		Corrupt:          m.metrics.corrupt.Load(),
		StaleCommits:     m.metrics.staleCommits.Load(),
		Recovered:        m.metrics.recovered.Load(),
	}
}

type jobMetrics struct {
	scheduled        atomic.Uint64
	runs             atomic.Uint64
	failures         atomic.Uint64
	retries          atomic.Uint64
	missed           atomic.Uint64
	leaderSkips      atomic.Uint64
	retentionCleanup atomic.Uint64
	corrupt          atomic.Uint64
	staleCommits     atomic.Uint64
	recovered        atomic.Uint64
}

type jobDurableState struct {
	store            state.Store
	namespace        string
	ownership        scheduler.Ownership
	missedPolicy     MissedPolicy
	maxBackfill      int
	cronDefaults     scheduler.CronOptions
	historyRetention time.Duration
	maxJobs          int
	onError          func(error)
	loaded           bool
	ops              int
}

func newJobDurableState() *jobDurableState {
	return &jobDurableState{
		namespace:    "jobs",
		missedPolicy: scheduler.MissedSkip,
		maxBackfill:  1,
		maxJobs:      defaultMaxRetainedJobs,
	}
}

func (m *Manager) durableEnabled() bool {
	return m != nil && m.dur != nil && m.dur.store != nil
}

func (m *Manager) reportPersistError(err error) {
	if err != nil && m.dur != nil && m.dur.onError != nil {
		m.dur.onError(err)
	}
}

func (m *Manager) ownedNow() (bool, string, uint64) {
	if m.dur == nil || m.dur.ownership == nil {
		return true, "local", 0
	}
	return m.dur.ownership.Owned(), m.dur.ownership.Owner(), m.dur.ownership.Epoch()
}

type persistedJob struct {
	SchemaVersion int           `json:"schema_version"`
	Spec          Spec          `json:"spec"`
	State         State         `json:"state"`
	Running       bool          `json:"running,omitempty"`
	Attempts      int           `json:"attempts,omitempty"`
	Runs          int64         `json:"runs,omitempty"`
	Failures      int64         `json:"failures,omitempty"`
	Skips         int64         `json:"skips,omitempty"`
	HasRun        bool          `json:"has_run,omitempty"`
	LastSuccess   bool          `json:"last_success,omitempty"`
	LastStart     time.Time     `json:"last_start,omitzero"`
	LastEnd       time.Time     `json:"last_end,omitzero"`
	LastDuration  time.Duration `json:"last_duration,omitempty"`
	LastError     string        `json:"last_error,omitempty"`
	Next          time.Time     `json:"next,omitzero"`
	History       []Record      `json:"history,omitempty"`
	Owner         string        `json:"owner,omitempty"`
	Epoch         uint64        `json:"epoch,omitempty"`
	UpdatedAt     time.Time     `json:"updated_at,omitzero"`
	Canceled      bool          `json:"canceled,omitempty"`
}

func jobStateKey(id string) string { return "job/" + id }

// ErrRecordIncompatible 表示 job 持久化记录 schema 版本缺失或不兼容。
var ErrRecordIncompatible = errors.New("job: persisted job schema incompatible")

// ErrRecordCorrupt 表示 job 持久化记录 JSON 损坏。
var ErrRecordCorrupt = errors.New("job: corrupt job record")

func (m *Manager) decodeJobRecord(raw []byte) (persistedJob, error) {
	var rec persistedJob
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return persistedJob{}, fmt.Errorf("%w: corrupt job record: %v", ErrRecordCorrupt, err)
	}
	if rec.SchemaVersion != jobSchemaVersion {
		if rec.SchemaVersion == 0 {
			return persistedJob{}, fmt.Errorf("%w: missing schema_version (pre-2.0 job records are unsupported)",
				ErrRecordIncompatible)
		} else if rec.SchemaVersion > jobSchemaVersion {
			return persistedJob{}, fmt.Errorf("%w: unsupported job schema version %d (want <= %d)",
				ErrRecordIncompatible, rec.SchemaVersion, jobSchemaVersion)
		} else {
			return persistedJob{}, fmt.Errorf("%w: corrupt job record: unsupported job schema version %d",
				ErrRecordCorrupt, rec.SchemaVersion)
		}
	}
	if rec.Spec.ID == "" {
		return persistedJob{}, fmt.Errorf("%w: missing id", ErrRecordCorrupt)
	}
	return rec, nil
}

func (m *Manager) loadPersistedJob(id string) (*persistedJob, []byte, error) {
	if !m.durableEnabled() || id == "" {
		return nil, nil, nil
	}
	raw, err := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(id))
	if errors.Is(err, state.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("job: read %s: %w", id, err)
	}
	rec, err := m.decodeJobRecord(raw)
	if err != nil {
		m.metrics.corrupt.Add(1)
		m.reportPersistError(err)
		return nil, raw, err
	}
	return &rec, raw, nil
}

func (m *Manager) newPersistedLocked(e *entry) persistedJob {
	_, owner, epoch := m.ownedNow()
	if m.dur != nil && m.dur.ownership != nil {
		owner = m.dur.ownership.Owner()
		epoch = m.dur.ownership.Epoch()
	}
	next := e.next
	if e.spec.Schedule != "" && e.fn != nil {
		if provider, ok := m.scheduler.(interface {
			Next(string) (time.Time, bool)
		}); ok {
			if n, ok := provider.Next(schedulerName(e.spec.ID)); ok {
				next = n
			}
		}
	}
	return persistedJob{
		SchemaVersion: jobSchemaVersion,
		Spec:          cloneSpec(e.spec),
		State:         e.state,
		Running:       e.running,
		Attempts:      e.attempts,
		Runs:          e.runs,
		Failures:      e.failures,
		Skips:         e.skips,
		HasRun:        e.hasRun,
		LastSuccess:   e.lastSuccess,
		LastStart:     e.lastStart,
		LastEnd:       e.lastEnd,
		LastDuration:  e.lastDuration,
		LastError:     e.lastError,
		Next:          next,
		History:       append([]Record(nil), e.history...),
		Owner:         owner,
		Epoch:         epoch,
		UpdatedAt:     m.now().UTC(),
		Canceled:      e.state == StateCanceled,
	}
}

func cloneSpec(spec Spec) Spec {
	spec.Chain = append([]string(nil), spec.Chain...)
	return spec
}

func (m *Manager) persistJobLocked(e *entry, runOwner string, runEpoch uint64) error {
	if !m.durableEnabled() || e == nil {
		return nil
	}
	if m.dur.ownership != nil {
		owned, owner, epoch := m.ownedNow()
		if !owned {
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s", ErrStaleOwner, e.spec.ID)
		}
		if runOwner != "" && owner != runOwner {
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s owner changed", ErrStaleOwner, e.spec.ID)
		}
		if runOwner != "" && epoch != runEpoch {
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s epoch=%d want %d", ErrStaleOwner, e.spec.ID, epoch, runEpoch)
		}
	}
	rec := m.newPersistedLocked(e)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("job: encode %s: %w", e.spec.ID, err)
	}
	expected := e.persistedRaw
	if len(expected) == 0 {
		if m.durableEnabled() {
			if curRaw, err := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID)); err == nil {
				if _, decErr := m.decodeJobRecord(curRaw); decErr != nil {
					// 损坏/未来版本记录必须保留原字节并返回 typed error。
					return fmt.Errorf("job: persist %s: %w", e.spec.ID, decErr)
				}
				expected = curRaw
			}
		}
	}
	if len(expected) == 0 {
		ok, err := m.dur.store.CAS(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID), nil, raw)
		if err != nil {
			return fmt.Errorf("job: persist %s: %w", e.spec.ID, err)
		}
		if !ok {
			curRaw, getErr := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID))
			if getErr == nil {
				if cur, decErr := m.decodeJobRecord(curRaw); decErr == nil && m.isStaleLocked(cur, runOwner, runEpoch) {
					m.metrics.staleCommits.Add(1)
					return fmt.Errorf("%w: job %s epoch=%d current=%d", ErrStaleOwner, e.spec.ID, runEpoch, cur.Epoch)
				}
			}
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: job %s create raced", ErrStaleOwner, e.spec.ID)
		}
		e.persistedRaw = raw
		e.recordAttemptWrite(true, nil, raw)
		m.afterPersistLocked()
		return nil
	}
	ok, err := m.dur.store.CAS(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID), expected, raw)
	if err != nil {
		return fmt.Errorf("job: persist %s: %w", e.spec.ID, err)
	}
	if !ok {
		curRaw, getErr := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID))
		if getErr == nil {
			if cur, decErr := m.decodeJobRecord(curRaw); decErr == nil && m.isStaleLocked(cur, runOwner, runEpoch) {
				m.metrics.staleCommits.Add(1)
				return fmt.Errorf("%w: job %s epoch=%d current=%d", ErrStaleOwner, e.spec.ID, runEpoch, cur.Epoch)
			}
		}
		m.metrics.staleCommits.Add(1)
		return fmt.Errorf("%w: job %s persist conflicted", ErrStaleOwner, e.spec.ID)
	}
	e.persistedRaw = raw
	e.recordAttemptWrite(false, expected, raw)
	m.afterPersistLocked()
	return nil
}

// restorePersistedRawLocked 在回滚时把已存在作业的持久化记录恢复为尝试前的精确字节（#685）。
//
// 回滚期间不得复用 persistJobLocked 的旧 persistedRaw CAS 逻辑：记录可能已被本次
// 尝试覆盖或删除，直接按原字节写回才能保证旧记录不丢失。若调用方给出本次尝试实际
// 写入的字节（writtenRaw，非空），则先确认记录仍等于本次写入，发现外部并发更新时
// 返回冲突错误且不覆盖外部字节（#703）。
func (m *Manager) restorePersistedRawLocked(id string, raw, writtenRaw []byte) error {
	if !m.durableEnabled() || len(raw) == 0 {
		return nil
	}
	if m.dur.ownership != nil {
		if owned, owner, epoch := m.ownedNow(); !owned {
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: rollback restore %s owner=%s epoch=%d", ErrStaleOwner, id, owner, epoch)
		}
	}
	if len(writtenRaw) > 0 {
		cur, err := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(id))
		if errors.Is(err, state.ErrNotFound) {
			return fmt.Errorf("job: rollback restore %s: record missing after write", id)
		}
		if err != nil {
			return fmt.Errorf("job: rollback read restore %s: %w", id, err)
		}
		if !bytes.Equal(cur, writtenRaw) {
			return fmt.Errorf("job: rollback restore %s: record changed after write", id)
		}
	}
	if err := m.dur.store.Put(context.Background(), m.dur.namespace, jobStateKey(id), raw); err != nil {
		return fmt.Errorf("job: rollback restore %s: %w", id, err)
	}
	return nil
}

// restoreDeletedPersistedRawLocked 恢复本次尝试已条件删除的旧作业记录；若记录在
// 删除后已被外部重建则保留外部字节并报告冲突（#703）。
func (m *Manager) restoreDeletedPersistedRawLocked(id string, raw []byte) error {
	if !m.durableEnabled() || len(raw) == 0 {
		return nil
	}
	if m.dur.ownership != nil {
		if owned, owner, epoch := m.ownedNow(); !owned {
			m.metrics.staleCommits.Add(1)
			return fmt.Errorf("%w: rollback restore deleted %s owner=%s epoch=%d", ErrStaleOwner, id, owner, epoch)
		}
	}
	key := jobStateKey(id)
	cur, err := m.dur.store.Get(context.Background(), m.dur.namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		if err := m.dur.store.Put(context.Background(), m.dur.namespace, key, raw); err != nil {
			return fmt.Errorf("job: rollback restore deleted %s: %w", id, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("job: rollback read deleted %s: %w", id, err)
	}
	if bytes.Equal(cur, raw) {
		return nil
	}
	return fmt.Errorf("job: rollback restore deleted %s: record recreated after delete", id)
}

// deleteRollbackCreatedLocked 删除本次失败尝试新建的持久化记录；仅当记录仍是本次
// 写入的精确字节时才条件删除，避免误删并发写入或预先存在的损坏/未知记录（#685/#703）。
func (m *Manager) deleteRollbackCreatedLocked(id string, createdRaw []byte) error {
	if !m.durableEnabled() || len(createdRaw) == 0 {
		return nil
	}
	key := jobStateKey(id)
	cur, err := m.dur.store.Get(context.Background(), m.dur.namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("job: rollback read created %s: %w", id, err)
	}
	if !bytes.Equal(cur, createdRaw) {
		return fmt.Errorf("job: rollback delete %s: record changed after create", id)
	}
	ok, err := state.DeleteIf(context.Background(), m.dur.store, m.dur.namespace, key, createdRaw)
	if err != nil {
		return fmt.Errorf("job: rollback delete %s: %w", id, err)
	}
	if ok {
		return nil
	}
	cur, err = m.dur.store.Get(context.Background(), m.dur.namespace, key)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("job: rollback delete check %s: %w", id, err)
	}
	if !bytes.Equal(cur, createdRaw) {
		return fmt.Errorf("job: rollback delete %s: record changed after create", id)
	}
	return fmt.Errorf("job: rollback delete %s: conditional delete did not apply", id)
}

// persistRegistrationLocked 在插件 Prepare/Setup 阶段（尚未取得租约或 standby
// 预准备）安全持久化注册元数据：不覆盖现有 owner 的状态记录，仅在不存在时创建。
func (m *Manager) persistRegistrationLocked(e *entry, existed bool) error {
	if !m.durableEnabled() {
		return nil
	}
	owned, _, _ := m.ownedNow()
	if owned {
		return m.persistJobLocked(e, "", 0)
	}
	if existed {
		return nil
	}
	rec := m.newPersistedLocked(e)
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return err
	}
	ok, err := m.dur.store.CAS(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID), nil, raw)
	if err != nil {
		return err
	}
	if ok {
		e.persistedRaw = raw
		e.recordAttemptWrite(true, nil, raw)
		return nil
	}
	curRaw, getErr := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(e.spec.ID))
	if getErr != nil {
		if errors.Is(getErr, state.ErrNotFound) {
			return nil
		}
		return getErr
	}
	cur, decErr := m.decodeJobRecord(curRaw)
	if decErr != nil {
		return decErr
	}
	m.applyPersistedLocked(e, cur, curRaw)
	return nil
}

func (m *Manager) isStaleLocked(cur persistedJob, runOwner string, runEpoch uint64) bool {
	if m.dur == nil || m.dur.ownership == nil {
		return false
	}
	owned, owner, epoch := m.ownedNow()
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

func (m *Manager) afterPersistLocked() {
	if m.dur == nil {
		return
	}
	m.dur.ops++
	if m.dur.ops%64 == 0 {
		m.cleanupRetentionLocked()
	}
}

func (m *Manager) applyPersistedLocked(e *entry, rec persistedJob, raw []byte) {
	e.persistedRaw = append([]byte(nil), raw...)
	if rec.Spec.ID != "" {
		e.spec = mergePersistedSpec(e.spec, rec.Spec)
	}
	e.state = rec.State
	if rec.Canceled {
		e.state = StateCanceled
	}
	e.running = false
	e.attempts = rec.Attempts
	e.runs = rec.Runs
	e.failures = rec.Failures
	e.skips = rec.Skips
	e.hasRun = rec.HasRun
	e.lastSuccess = rec.LastSuccess
	e.lastStart = rec.LastStart
	e.lastEnd = rec.LastEnd
	e.lastDuration = rec.LastDuration
	e.lastError = rec.LastError
	e.next = rec.Next
	e.history = m.trimHistoryLocked(append([]Record(nil), rec.History...))
}

func mergePersistedSpec(current, persisted Spec) Spec {
	// 注册方提供的回调/定义优先；占位记录（无当前注册）使用持久化定义元数据。
	if current.ID == "" {
		return cloneSpec(persisted)
	}
	return cloneSpec(current)
}

// reconcileLoadedLocked 处理上次进程崩溃留下的 running=true 记录：不把它当作
// 仍在运行，而是标记为失败并追加 Interrupted 历史以便审计（#431）。
func (m *Manager) reconcileLoadedLocked(e *entry, rec persistedJob, raw []byte) bool {
	reconciled := false
	if rec.Running {
		now := m.now()
		e.running = false
		if e.state != StateCanceled {
			e.state = StateFailed
		}
		e.lastEnd = now
		e.lastDuration = max(now.Sub(e.lastStart), 0)
		if e.lastError == "" {
			e.lastError = "interrupted by restart"
		}
		m.appendHistoryLocked(e, Record{
			ID:          e.spec.ID,
			Run:         e.seq,
			Start:       e.lastStart,
			End:         now,
			Duration:    e.lastDuration,
			Attempts:    e.attempts,
			Success:     false,
			Interrupted: true,
			Error:       "interrupted by restart",
		})
		m.metrics.recovered.Add(1)
		reconciled = true
		_ = raw
	}
	return reconciled
}

func (m *Manager) trimHistoryLocked(history []Record) []Record {
	if len(history) == 0 {
		return history
	}
	limit := m.historyLimit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if m.dur != nil && m.dur.historyRetention > 0 {
		cutoff := m.now().Add(-m.dur.historyRetention)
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
			m.metrics.retentionCleanup.Add(uint64(dropped))
		}
		history = kept
	}
	if len(history) > limit {
		dropped := len(history) - limit
		m.metrics.retentionCleanup.Add(uint64(dropped))
		history = append([]Record(nil), history[dropped:]...)
	}
	return history
}

func (m *Manager) cleanupRetentionLocked() {
	if !m.durableEnabled() {
		return
	}
	items, err := m.dur.store.List(context.Background(), m.dur.namespace, "job/", 0)
	if err != nil {
		m.reportPersistError(fmt.Errorf("job: list persisted jobs for retention: %w", err))
		return
	}
	maxJobs := m.dur.maxJobs
	if maxJobs > 0 && len(items) > maxJobs {
		type cand struct {
			key  string
			name string
			raw  []byte
			at   time.Time
		}
		cands := make([]cand, 0, len(items))
		for _, item := range items {
			rec, decErr := m.decodeJobRecord(item.Value)
			if decErr != nil {
				continue
			}
			// 只回收终态记录（canceled/succeeded/failed）；活跃记录必须保留。
			if !rec.Canceled && rec.State != StateCanceled &&
				rec.State != StateSucceeded && rec.State != StateFailed {
				continue
			}
			cands = append(cands, cand{
				key: item.Key, name: rec.Spec.ID, raw: item.Value, at: rec.UpdatedAt,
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
			if err := m.dur.store.Delete(context.Background(), m.dur.namespace, c.key); err != nil {
				m.reportPersistError(err)
				continue
			}
			deleted++
			m.metrics.retentionCleanup.Add(1)
			// 不删除内存 entry/order：已注册任务仍可能再次 Run（succeeded/failed 不是
			// 注册生命周期终态）；仅清除与被删记录匹配的 persistedRaw，使后续持久化
			// 按新建记录重新 CAS，而不是与已删除字节永久冲突（#892）。
			if e := m.entries[c.name]; e != nil && len(e.persistedRaw) > 0 && bytes.Equal(e.persistedRaw, c.raw) {
				e.persistedRaw = nil
			}
		}
	}
}

func (m *Manager) loadAllPersistedLocked() {
	if !m.durableEnabled() || m.dur.loaded {
		return
	}
	items, err := m.dur.store.List(context.Background(), m.dur.namespace, "job/", 0)
	if err != nil {
		m.reportPersistError(fmt.Errorf("job: list persisted jobs: %w", err))
		return
	}
	// 仅在 List 成功后标记已加载；瞬时错误必须在下次访问时重试，避免永久隐藏持久作业。
	m.dur.loaded = true
	for _, item := range items {
		rec, decErr := m.decodeJobRecord(item.Value)
		if decErr != nil {
			m.metrics.corrupt.Add(1)
			m.reportPersistError(decErr)
			continue
		}
		if e, ok := m.entries[rec.Spec.ID]; ok {
			m.applyPersistedLocked(e, rec, item.Value)
			if m.reconcileLoadedLocked(e, rec, item.Value) {
				if err := m.persistJobLocked(e, "", 0); err != nil {
					m.reportPersistError(err)
				}
			}
			continue
		}
		e := &entry{
			spec:   cloneSpec(rec.Spec),
			state:  StatePending,
			orphan: true,
		}
		m.applyPersistedLocked(e, rec, item.Value)
		if m.reconcileLoadedLocked(e, rec, item.Value) {
			if err := m.persistJobLocked(e, "", 0); err != nil {
				m.reportPersistError(err)
			}
		}
		m.entries[rec.Spec.ID] = e
		m.order = append(m.order, rec.Spec.ID)
		m.metrics.recovered.Add(1)
	}
	m.cleanupRetentionLocked()
}
