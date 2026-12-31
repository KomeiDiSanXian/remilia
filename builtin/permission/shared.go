package permission

import (
	"context"
	"errors"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// maxSharedWriteAttempts 限制租户共享主体读改写 CAS 的重试次数（#686），
	// 避免持续冲突时无限循环，并把冲突转化为明确错误。
	maxSharedWriteAttempts = 64
)

var (
	// errSharedWriteConflict 表示共享主体写操作在有限 CAS 重试后仍冲突。
	errSharedWriteConflict = errors.New("permission: shared state update conflict")
	// errSharedRecordCorrupt 表示共享主体记录无法解析；拒绝覆盖原字节。
	errSharedRecordCorrupt = errors.New("permission: corrupt shared record")
)

// isSharedSubject 报告用户数据是否写入租户共享存储（usr_ 主体且 identity 启用）。
func (p *Plugin) isSharedSubject(userID string) bool {
	return p.subjectStore != nil && identity.IsUserID(userID)
}

// decodeSharedStringSet 解析共享主体授权/角色分配列表（兼容旧的无序/重复数组）。
func decodeSharedStringSet(raw []byte) (map[string]bool, error) {
	var values []string
	if err := jsonx.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = true
		}
	}
	return set, nil
}

// mutateSharedSet 以权威共享存储为基准执行读改写（#686）：
// Get -> 解析 -> update 合并 -> CAS/条件删除，冲突时重新读取并重试。
//
// 调用方必须持有 persistMu（lockPersist）。只有持久化成功后才通过 apply 更新
// 本地缓存；存储失败、损坏记录、取消或重试耗尽都不修改本地缓存与共享数据。
// 空集合仅在权威集合确实为空时使用条件删除，避免删除其他账号的授权。
func (p *Plugin) mutateSharedSet(ctx context.Context, key string, update func(map[string]bool) bool, apply func(map[string]bool)) error {
	store := p.subjectStore
	if store == nil {
		return errors.New("permission: shared subject store is not configured")
	}
	for range maxSharedWriteAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := store.Get(ctx, namespace, key)
		exists := true
		if err != nil {
			if !errors.Is(err, state.ErrNotFound) {
				return err
			}
			exists = false
			raw = nil
		} else {
			raw = state.CloneValue(raw)
		}
		set := make(map[string]bool)
		if exists {
			decoded, decodeErr := decodeSharedStringSet(raw)
			if decodeErr != nil {
				return fmt.Errorf("%w %q: %w", errSharedRecordCorrupt, key, decodeErr)
			}
			set = decoded
		}
		if !update(set) {
			apply(set)
			return nil
		}
		if len(set) > 0 {
			next, marshalErr := jsonx.Marshal(sortedKeys(set))
			if marshalErr != nil {
				return marshalErr
			}
			var old []byte
			if exists {
				old = raw
			}
			ok, casErr := store.CAS(ctx, namespace, key, old, next)
			if casErr != nil {
				return casErr
			}
			if !ok {
				// CAS 冲突：重新读取权威值合并，不能把陈旧快照覆盖回去。
				continue
			}
			apply(set)
			return nil
		}
		if !exists {
			apply(set)
			return nil
		}
		deleted, deleteErr := state.DeleteIf(ctx, store, namespace, key, raw)
		if deleteErr != nil {
			return deleteErr
		}
		if !deleted {
			continue
		}
		apply(set)
		return nil
	}
	return fmt.Errorf("%w: %s after %d attempts", errSharedWriteConflict, key, maxSharedWriteAttempts)
}

// applySharedGrants 用权威共享授权快照替换本地缓存（调用方持有 persistMu）。
func (p *Plugin) applySharedGrants(userID string, set map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(set) == 0 {
		delete(p.grants, userID)
		p.refreshAuthEntryLocked(userID)
		return
	}
	if p.grants == nil {
		p.grants = make(map[string]map[string]bool)
	}
	copied := make(map[string]bool, len(set))
	for perm := range set {
		copied[perm] = true
	}
	p.grants[userID] = copied
	p.refreshAuthEntryLocked(userID)
}

// applySharedUserRoles 用权威共享角色分配快照替换本地缓存（调用方持有 persistMu）。
func (p *Plugin) applySharedUserRoles(userID string, set map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(set) == 0 {
		delete(p.userRoles, userID)
		return
	}
	if p.userRoles == nil {
		p.userRoles = make(map[string]map[string]bool)
	}
	copied := make(map[string]bool, len(set))
	for role := range set {
		copied[role] = true
	}
	p.userRoles[userID] = copied
}
