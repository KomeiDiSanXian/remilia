// Package migrate 实现 state.Store 之间的全量跨后端迁移（#428）。
//
// 语义：
//   - 通过 state.Exporter 枚举全部存活记录（包含绝对过期时间），校验记录/作用域；
//   - 冲突策略默认 fail-closed：目标存在源中不存在的键、同键不同值或 TTL 语义
//     （永久 vs 过期）不一致时返回 ConflictError 并列出原因，绝不静默丢弃或覆盖；
//   - 目标已与源完全一致（幂等重跑/已迁移）时不做写入，返回 AlreadyMigrated 与校验结果；
//   - 通过 state.Replacer 原子替换目标作用域（文件 staging+journal+rename、SQLite
//     单事务、Redis MULTI/EXEC、内存锁内替换），中断不会留下半成品目标，重跑安全；
//   - 提交前后都执行数量与确定性校验和核对，失败返回 ErrVerification。
package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

// PolicyFail 是唯一支持的冲突策略：检测到冲突即失败并报告。
const PolicyFail = "fail"

var (
	// ErrConflict 表示目标与源存在无法安全合并的冲突。
	ErrConflict = errors.New("state/migrate: destination conflict")
	// ErrVerification 表示提交前后数量/校验和/TTL 语义核对失败。
	ErrVerification = errors.New("state/migrate: verification failed")
)

// Options 控制迁移行为。
type Options struct {
	// ScopePrefix 同时限定源/目标的 namespace 前缀（共享 store 的便捷字段）。
	ScopePrefix string
	// SourcePrefix 覆盖源 namespace 前缀过滤（空表示整个 store）。
	SourcePrefix string
	// DestinationPrefix 覆盖目标 namespace 前缀过滤与 ReplaceScope 作用域。
	DestinationPrefix string
	// Now 注入时间源（TTL 判定）；nil 使用 time.Now。
	Now func() time.Time
	// Policy 是冲突策略；空或 "fail" 表示 fail-closed。
	Policy string
	// DryRun 为 true 时只做快照、冲突检测与计划统计，不写入目标也不做提交后校验。
	DryRun bool
	// beforeCommit 仅供包内测试注入中断/故障。
	beforeCommit func(context.Context) error
}

// Conflict 描述一条目标冲突（不包含值内容，避免日志/错误泄漏状态数据）。
type Conflict struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Reason    string `json:"reason"`
}

// ConflictError 汇总所有冲突记录。
type ConflictError struct {
	ScopePrefix string     `json:"scope_prefix,omitempty"`
	Conflicts   []Conflict `json:"conflicts"`
}

func (e *ConflictError) Error() string {
	if e == nil {
		return ErrConflict.Error()
	}
	const maxShown = 8
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d conflicting destination record(s)", ErrConflict, len(e.Conflicts))
	if e.ScopePrefix != "" {
		fmt.Fprintf(&b, " in scope %q", e.ScopePrefix)
	}
	for i, c := range e.Conflicts {
		if i >= maxShown {
			fmt.Fprintf(&b, "; ... and %d more", len(e.Conflicts)-maxShown)
			break
		}
		fmt.Fprintf(&b, "; %s/%s: %s", c.Namespace, c.Key, c.Reason)
	}
	return b.String()
}

// Unwrap 使 errors.Is(err, ErrConflict) 成立。
func (e *ConflictError) Unwrap() error { return ErrConflict }

// Result 是迁移统计。
type Result struct {
	SourceRecords            int    `json:"source_records"`
	DestinationRecordsBefore int    `json:"destination_records_before"`
	RecordsWritten           int    `json:"records_written"`
	RecordsSkipped           int    `json:"records_skipped"`
	AlreadyMigrated          bool   `json:"already_migrated"`
	Verified                 bool   `json:"verified"`
	Checksum                 string `json:"checksum"`
}

// Run 执行源到目标的原子迁移。
func Run(ctx context.Context, src, dst state.Store, opts Options) (Result, error) {
	if src == nil || dst == nil {
		return Result{}, errors.New("state/migrate: source and destination stores are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	policy := strings.ToLower(strings.TrimSpace(opts.Policy))
	if policy == "" {
		policy = PolicyFail
	}
	if policy != PolicyFail {
		return Result{}, fmt.Errorf("state/migrate: unsupported conflict policy %q (only %q is supported)", opts.Policy, PolicyFail)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if _, ok := src.(state.Exporter); !ok {
		return Result{}, fmt.Errorf("%w: source %T does not implement state.Exporter", state.ErrUnsupportedOperation, src)
	}
	if _, ok := dst.(state.Exporter); !ok {
		return Result{}, fmt.Errorf("%w: destination %T does not implement state.Exporter", state.ErrUnsupportedOperation, dst)
	}
	replacer, ok := dst.(state.Replacer)
	if !ok {
		return Result{}, fmt.Errorf("%w: destination %T does not implement state.Replacer", state.ErrUnsupportedOperation, dst)
	}
	srcPrefix := opts.SourcePrefix
	if srcPrefix == "" {
		srcPrefix = opts.ScopePrefix
	}
	dstPrefix := opts.DestinationPrefix
	if dstPrefix == "" {
		dstPrefix = opts.ScopePrefix
	}
	srcEntries, err := state.SnapshotFiltered(ctx, src, srcPrefix)
	if err != nil {
		return Result{}, fmt.Errorf("state/migrate: snapshot source: %w", err)
	}
	srcEntries, err = state.ValidateEntries(srcPrefix, state.LiveEntries(srcEntries, now()))
	if err != nil {
		return Result{}, fmt.Errorf("state/migrate: validate source: %w", err)
	}
	dstEntries, err := state.SnapshotFiltered(ctx, dst, dstPrefix)
	if err != nil {
		return Result{}, fmt.Errorf("state/migrate: snapshot destination: %w", err)
	}
	dstEntries, err = state.ValidateEntries(dstPrefix, state.LiveEntries(dstEntries, now()))
	if err != nil {
		return Result{}, fmt.Errorf("state/migrate: validate destination: %w", err)
	}
	if issues := inspectSchemaEntries(srcEntries, dstEntries); len(issues) > 0 {
		return Result{}, &schema.Error{Issues: issues}
	}
	result := Result{
		SourceRecords:            len(srcEntries),
		DestinationRecordsBefore: len(dstEntries),
		Checksum:                 state.ChecksumEntries(srcEntries),
	}
	srcMap := make(map[string]state.Entry, len(srcEntries))
	for _, entry := range srcEntries {
		srcMap[recordID(entry)] = entry
	}
	var conflicts []Conflict
	dstMap := make(map[string]state.Entry, len(dstEntries))
	for _, entry := range dstEntries {
		dstMap[recordID(entry)] = entry
		// 目标多出的键不属于源数据，迁移默认拒绝隐式合并或丢弃。
		if _, ok := srcMap[recordID(entry)]; !ok {
			conflicts = append(conflicts, Conflict{
				Namespace: entry.Namespace,
				Key:       entry.Key,
				Reason:    "destination key is not present in source",
			})
		}
	}
	for _, srcEntry := range srcEntries {
		id := recordID(srcEntry)
		dstEntry, ok := dstMap[id]
		if !ok {
			continue
		}
		if !bytes.Equal(srcEntry.Value, dstEntry.Value) {
			conflicts = append(conflicts, Conflict{
				Namespace: srcEntry.Namespace,
				Key:       srcEntry.Key,
				Reason:    "destination value differs from source",
			})
			continue
		}
		if hasExpiry(srcEntry) != hasExpiry(dstEntry) {
			conflicts = append(conflicts, Conflict{
				Namespace: srcEntry.Namespace,
				Key:       srcEntry.Key,
				Reason:    "destination TTL semantics differ (permanent vs expiring)",
			})
			continue
		}
		result.RecordsSkipped++
	}
	if len(conflicts) > 0 {
		sort.Slice(conflicts, func(i, j int) bool {
			if conflicts[i].Namespace != conflicts[j].Namespace {
				return conflicts[i].Namespace < conflicts[j].Namespace
			}
			return conflicts[i].Key < conflicts[j].Key
		})
		return Result{}, &ConflictError{ScopePrefix: dstPrefix, Conflicts: conflicts}
	}
	if result.RecordsSkipped == len(srcEntries) && len(dstEntries) == len(srcEntries) {
		result.AlreadyMigrated = true
		result.Verified = true
		return result, nil
	}
	if opts.DryRun {
		result.RecordsWritten = max(len(srcEntries)-result.RecordsSkipped, 0)
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if opts.beforeCommit != nil {
		if err := opts.beforeCommit(ctx); err != nil {
			return Result{}, err
		}
	}
	// 重新过滤一次，避免快照后已过期记录被写入或导致校验差异。
	liveAtCommit := state.LiveEntries(srcEntries, now())
	if err := replacer.ReplaceScope(ctx, dstPrefix, liveAtCommit); err != nil {
		return Result{}, fmt.Errorf("state/migrate: apply destination: %w", err)
	}
	if err := verifyDestination(ctx, dst, dstPrefix, srcEntries, now); err != nil {
		return Result{}, err
	}
	result.RecordsWritten = max(len(liveAtCommit)-min(result.RecordsSkipped, len(liveAtCommit)), 0)
	result.Verified = true
	result.Checksum = state.ChecksumEntries(state.LiveEntries(srcEntries, now()))
	return result, nil
}

// inspectSchemaEntries 检查源/目标状态中已知版本化记录的 schema 版本；
// 未来版本或损坏记录 fail closed，迁移不会写入任何目标记录。
func inspectSchemaEntries(groups ...[]state.Entry) []schema.Issue {
	var out []schema.Issue
	for _, entries := range groups {
		items := make([]schema.Entry, 0, len(entries))
		for _, entry := range entries {
			items = append(items, schema.Entry{Namespace: entry.Namespace, Key: entry.Key, Value: entry.Value})
		}
		out = append(out, schema.InspectEntries(items)...)
	}
	return out
}

func verifyDestination(ctx context.Context, dst state.Store, prefix string, srcEntries []state.Entry, now func() time.Time) error {
	actual, err := state.SnapshotFiltered(ctx, dst, prefix)
	if err != nil {
		return fmt.Errorf("%w: snapshot destination: %w", ErrVerification, err)
	}
	verifyNow := now()
	expected := state.LiveEntries(srcEntries, verifyNow)
	actual = state.LiveEntries(actual, verifyNow)
	expectedChecksum := state.ChecksumEntries(expected)
	actualChecksum := state.ChecksumEntries(actual)
	if len(actual) != len(expected) || actualChecksum != expectedChecksum {
		return fmt.Errorf("%w: destination count=%d checksum=%s, source count=%d checksum=%s",
			ErrVerification, len(actual), actualChecksum, len(expected), expectedChecksum)
	}
	expectedMap := make(map[string]state.Entry, len(expected))
	for _, entry := range expected {
		expectedMap[recordID(entry)] = entry
	}
	for _, entry := range actual {
		want, ok := expectedMap[recordID(entry)]
		if !ok {
			return fmt.Errorf("%w: unexpected destination record %s/%s after copy", ErrVerification, entry.Namespace, entry.Key)
		}
		if hasExpiry(want) != hasExpiry(entry) {
			return fmt.Errorf("%w: TTL semantics mismatch for %s/%s after copy", ErrVerification, entry.Namespace, entry.Key)
		}
	}
	return nil
}

func recordID(entry state.Entry) string {
	return entry.Namespace + "\x00" + entry.Key
}

func hasExpiry(entry state.Entry) bool {
	return entry.ExpiresAt != nil && !entry.ExpiresAt.IsZero()
}
