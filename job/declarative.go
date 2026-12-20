package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"

	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// ReplaceDeclarative 原子地把先前声明的作业集合 oldIDs 替换为 specs（#554）。
//
// 语义：
//   - 先校验全部新 spec（ID、schedule/timezone/jitter、重复 ID 与保留作业冲突），
//     校验失败不修改任何调度/状态；
//   - 与 existing 中 spec 完全一致且仍注册的声明式作业保持不变（不重置计数/历史/
//     定时器），因此重复应用相同定义是幂等 no-op；
//   - 其余声明式作业（变更或移除）若正在运行则拒绝本次替换，避免数据竞争；
//   - 非声明式作业（oldIDs 之外）保持不变；
//   - 任何注册、调度添加、持久化或删除失败都会回滚内存实例/定时器/顺序，
//     并尽力恢复持久化记录；
//   - 成功移除的声明式作业在持久化启用且当前持有 owner 时删除其状态记录。
func (m *Manager) ReplaceDeclarative(oldIDs []string, specs []Spec, fn Func) error {
	if m == nil {
		return errors.New("job: manager is nil")
	}
	if fn == nil {
		return errors.New("job: fn is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return ErrStopped
	}
	m.loadAllPersistedLocked()

	oldSet := make(map[string]bool, len(oldIDs))
	for _, id := range oldIDs {
		if id != "" {
			oldSet[id] = true
		}
	}
	normalized := make([]Spec, 0, len(specs))
	byID := make(map[string]Spec, len(specs))
	for _, spec := range specs {
		if err := m.validateDeclarativeSpecLocked(spec); err != nil {
			return err
		}
		if _, dup := byID[spec.ID]; dup {
			return fmt.Errorf("job: duplicate declarative id %q", spec.ID)
		}
		spec.Chain = append([]string(nil), spec.Chain...)
		byID[spec.ID] = spec
		normalized = append(normalized, spec)
	}

	oldEntries := maps.Clone(m.entries)
	oldOrder := append([]string(nil), m.order...)

	// 确定未变化作业：同 ID 已有非孤儿条目且 spec 完全一致。
	unchanged := make(map[string]bool, len(normalized))
	for _, spec := range normalized {
		if e, ok := m.entries[spec.ID]; ok && e != nil && !e.orphan && reflect.DeepEqual(e.spec, spec) {
			unchanged[spec.ID] = true
		}
	}

	// 需要替换/移除的旧条目（oldIDs 以及与非声明式冲突但可替换的 orphan/canceled）。
	detached := make(map[string]*entry)
	for id, e := range m.entries {
		if e == nil {
			continue
		}
		_, inNew := byID[id]
		if oldSet[id] {
			if inNew && unchanged[id] {
				continue
			}
			if e.running {
				return fmt.Errorf("%w: declarative job %s is running", ErrOverlap, id)
			}
			detached[id] = e
			continue
		}
		if inNew {
			// 与已注册的非声明式作业冲突；orphan/canceled 可按 Register 语义替换。
			if !e.orphan && e.state != StateCanceled {
				return fmt.Errorf("%w: %s", ErrAlreadyRegistered, id)
			}
			if e.running {
				return fmt.Errorf("%w: declarative job %s is running", ErrOverlap, id)
			}
			detached[id] = e
		}
	}

	// 移除被替换/移除条目的 cron 注册（保留旧 entry 结构供回滚）。
	for id, e := range detached {
		if e.cronAdded && m.scheduler != nil {
			m.scheduler.Remove(schedulerName(id))
		}
		delete(m.entries, id)
		m.order = removeString(m.order, id)
	}

	type addedEntry struct {
		id     string
		e      *entry
		oldRaw []byte
	}
	var added []addedEntry
	// deletedDetached 记录本次尝试已条件删除的旧作业，回滚仅恢复这些记录（#703）。
	deletedDetached := make(map[string]bool)
	durableOwned := false
	if m.durableEnabled() {
		durableOwned, _, _ = m.ownedNow()
	}
	rollback := func(cause error) error {
		// 撤销本次新增的 cron/ schedules 与持久化记录；恢复内存表后再恢复旧 cron。
		for _, item := range added {
			if item.e.cronAdded && m.scheduler != nil {
				m.scheduler.Remove(schedulerName(item.id))
				item.e.cronAdded = false
			}
		}
		m.entries = maps.Clone(oldEntries)
		m.order = append([]string(nil), oldOrder...)
		// 再次清理 detached/new 残留 crons（新 cron 已清理），恢复旧 cron。
		for id, e := range detached {
			if e.cronAdded && m.scheduler != nil && m.started && e.spec.Schedule != "" {
				e.cronAdded = false
				if err := m.addCronLocked(e); err != nil {
					m.reportPersistError(fmt.Errorf("job: rollback cron %s: %w", id, err))
				}
			}
		}
		// 按尝试前的精确字节恢复旧记录，并删除本次新建/覆盖产生的记录（#685）。
		// 注意不能对已被本次覆盖或删除的 key 复用旧的 persistedRaw CAS，否则必然
		// ErrStaleOwner 并丢失旧记录。
		var rollbackErrs []error
		recordRollbackErr := func(err error) {
			if err == nil {
				return
			}
			rollbackErrs = append(rollbackErrs, err)
			m.reportPersistError(err)
		}
		if m.durableEnabled() && m.dur != nil {
			ownedNow := true
			if m.dur.ownership != nil {
				ownedNow, _, _ = m.ownedNow()
			}
			if durableOwned && !ownedNow {
				recordRollbackErr(fmt.Errorf("%w: rollback interrupted for %v: ownership lost", ErrStaleOwner, detachedIDs(detached)))
			} else {
				// #703：只撤销本次尝试实际写入的条目。观测/采纳到的外部记录
				// （write tracker 未记录写入）保持原样，绝不传给删除/恢复逻辑。
				for _, item := range added {
					var tr *attemptWriteTracker
					if item.e != nil {
						tr = item.e.attempt
					}
					if tr == nil || !tr.wrote {
						continue
					}
					if tr.created {
						recordRollbackErr(m.deleteRollbackCreatedLocked(item.id, tr.writtenRaw))
						continue
					}
					prior := tr.priorRaw
					if len(prior) == 0 {
						prior = item.oldRaw
					}
					if len(prior) == 0 {
						recordRollbackErr(fmt.Errorf("job: rollback restore %s: missing prior record bytes", item.id))
						continue
					}
					recordRollbackErr(m.restorePersistedRawLocked(item.id, prior, tr.writtenRaw))
				}
				if durableOwned && len(deletedDetached) > 0 {
					ids := make([]string, 0, len(deletedDetached))
					for id := range deletedDetached {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					for _, id := range ids {
						old := oldEntries[id]
						if old == nil || len(old.persistedRaw) == 0 {
							continue
						}
						recordRollbackErr(m.restoreDeletedPersistedRawLocked(id, old.persistedRaw))
					}
				}
			}
		}
		if len(rollbackErrs) > 0 {
			return errors.Join(cause, fmt.Errorf("job: rollback incomplete: %w", errors.Join(rollbackErrs...)))
		}
		return cause
	}

	for _, spec := range normalized {
		if unchanged[spec.ID] {
			continue
		}
		old := detached[spec.ID]
		if old == nil {
			old = m.entries[spec.ID] // 理论上已在 detached，仅防御。
		}
		e := &entry{spec: cloneSpec(spec), fn: fn, state: StatePending, attempt: &attemptWriteTracker{}}
		var oldRaw []byte
		if old != nil && !old.orphan {
			copyEntryProgress(e, old)
			e.persistedRaw = append([]byte(nil), old.persistedRaw...)
			if len(old.persistedRaw) > 0 {
				oldRaw = append([]byte(nil), old.persistedRaw...)
			}
		} else if persisted, raw, loadErr := m.loadPersistedJob(spec.ID); loadErr != nil {
			// 损坏/未来版本记录必须原样保留并拒绝替换（fail closed）。
			return rollback(fmt.Errorf("job: load persisted %s: %w", spec.ID, loadErr))
		} else if persisted != nil {
			m.applyPersistedLocked(e, *persisted, raw)
			e.spec = cloneSpec(spec)
			e.fn = fn
			e.orphan = false
			e.running = false
			e.state = StatePending
			if len(raw) > 0 {
				oldRaw = append([]byte(nil), raw...)
			}
		}
		m.entries[spec.ID] = e
		m.order = append(m.order, spec.ID)
		added = append(added, addedEntry{id: spec.ID, e: e, oldRaw: oldRaw})

		if m.durableEnabled() && durableOwned {
			var persistErr error
			if old != nil && len(e.persistedRaw) > 0 {
				persistErr = m.persistJobLocked(e, "", 0)
			} else if old != nil {
				persistErr = m.persistJobLocked(e, "", 0)
			} else {
				persistErr = m.persistRegistrationLocked(e, false)
			}
			if persistErr != nil {
				m.reportPersistError(persistErr)
				return rollback(persistErr)
			}
		} else if m.durableEnabled() && old == nil {
			if err := m.persistRegistrationLocked(e, false); err != nil {
				m.reportPersistError(err)
				return rollback(err)
			}
		}
		m.metrics.scheduled.Add(1)
		if m.started && spec.Schedule != "" {
			if err := m.addCronLocked(e); err != nil {
				return rollback(err)
			}
		}
	}

	// 已成功加入新作业后再清理被移除作业的持久化记录；失败可整体回滚。
	if m.durableEnabled() && durableOwned && m.dur != nil {
		ids := make([]string, 0, len(detached))
		for id, e := range detached {
			if _, inNew := byID[id]; inNew {
				continue
			}
			if e == nil || len(e.persistedRaw) == 0 {
				continue
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			e := detached[id]
			ok, err := state.DeleteIf(context.Background(), m.dur.store, m.dur.namespace, jobStateKey(id), e.persistedRaw)
			if err != nil {
				m.reportPersistError(err)
				return rollback(err)
			}
			if !ok {
				cur, getErr := m.dur.store.Get(context.Background(), m.dur.namespace, jobStateKey(id))
				if errors.Is(getErr, state.ErrNotFound) {
					continue
				}
				if getErr != nil {
					m.reportPersistError(getErr)
					return rollback(getErr)
				}
				if bytes.Equal(cur, e.persistedRaw) {
					err := fmt.Errorf("%w: job %s delete conflicted: conditional delete did not apply", ErrStaleOwner, id)
					m.reportPersistError(err)
					return rollback(err)
				}
				err := fmt.Errorf("%w: job %s delete conflicted: record changed", ErrStaleOwner, id)
				m.reportPersistError(err)
				return rollback(err)
			}
			deletedDetached[id] = true
		}
	}
	for _, item := range added {
		if item.e != nil {
			item.e.attempt = nil
		}
	}
	return nil
}

func detachedIDs(detached map[string]*entry) []string {
	ids := make([]string, 0, len(detached))
	for id := range detached {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (m *Manager) validateDeclarativeSpecLocked(spec Spec) error {
	if err := validateSpec(spec); err != nil {
		return err
	}
	cronOpts := m.effectiveCronOptions(spec)
	if spec.Schedule != "" {
		parsed, err := scheduler.ParseCronWithOptions(spec.Schedule, cronOpts)
		if err != nil {
			return fmt.Errorf("job %s: %w", spec.ID, err)
		}
		if parsed.Next(m.now()).IsZero() {
			return fmt.Errorf("job %s: cron %q never fires", spec.ID, spec.Schedule)
		}
		return nil
	}
	if cronOpts.Timezone != "" || cronOpts.Jitter > 0 {
		if _, err := scheduler.ParseCronWithOptions("* * * * *", cronOpts); err != nil {
			return fmt.Errorf("job %s: %w", spec.ID, err)
		}
	}
	return nil
}

func copyEntryProgress(dst, src *entry) {
	if dst == nil || src == nil {
		return
	}
	dst.state = src.state
	if dst.state == StateCanceled {
		dst.state = StatePending
	}
	dst.running = false
	dst.attempts = src.attempts
	dst.runs = src.runs
	dst.failures = src.failures
	dst.skips = src.skips
	dst.hasRun = src.hasRun
	dst.lastSuccess = src.lastSuccess
	dst.lastStart = src.lastStart
	dst.lastEnd = src.lastEnd
	dst.lastDuration = src.lastDuration
	dst.lastError = src.lastError
	dst.next = src.next
	dst.history = append([]Record(nil), src.history...)
}
