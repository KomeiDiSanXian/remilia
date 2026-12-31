package workflow

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// StateKey 返回版本化的账号/会话作用域状态键。
//
// 账本 backend 已由 app 做账号级 Scoped；这里仍在键中保留版本与作用域，
// 使 dry-run 差异、清理和跨账号隔离可验证：
//
//	v1/<scope>/<owner>/<key>
func StateKey(scope string, account identity.AccountRef, chatID, key string) string {
	if scope == "" {
		scope = "chat"
	}
	owner := url.PathEscape(chatID)
	if scope == "account" {
		owner = url.PathEscape(account.Key())
	}
	return "v1/" + scope + "/" + owner + "/" + key
}

func validateStateKey(key string) error {
	if key == "" {
		return errors.New("state key is empty")
	}
	if len(key) > HardMaxStateKeyBytes {
		return errors.New("state key exceeds maximum length")
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':' {
			continue
		}
		return errors.New("state key contains unsupported characters")
	}
	return nil
}

type previewEntry struct {
	value   []byte
	deleted bool
}

// PreviewStore 是 dry-run 使用的隔离状态预览层。
//
// 读取先查 overlay（含删除墓碑）再回落到基础 store；所有写入只落在 overlay
// 并记录差异，绝不修改基础 store，报告结束后由执行器丢弃。
type PreviewStore struct {
	mu      sync.Mutex
	base    state.Store
	values  map[string]previewEntry
	changes []StateDiff    // 追加式变更日志：每次成功写入一条，供 Mark/DiffsFrom 使用
	diffs   []StateDiff    // 按 key 聚合的视图：首次 Before 与最终 After/Op，按首次变更顺序
	index   map[string]int // mapKey -> diffs 下标
}

// NewPreviewStore 创建基于 base 的隔离预览层；base 可为 nil（空预览）。
func NewPreviewStore(base state.Store) *PreviewStore {
	return &PreviewStore{
		base:   base,
		values: make(map[string]previewEntry),
	}
}

func previewMapKey(namespace, key string) string {
	return namespace + "\x00" + key
}

func (p *PreviewStore) currentLocked(ctx context.Context, namespace, key string) ([]byte, bool, error) {
	mapKey := previewMapKey(namespace, key)
	if entry, ok := p.values[mapKey]; ok {
		if entry.deleted {
			return nil, false, nil
		}
		return append([]byte(nil), entry.value...), true, nil
	}
	if p.base == nil {
		return nil, false, nil
	}
	value, err := p.base.Get(ctx, namespace, key)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return append([]byte(nil), value...), true, nil
}

func (p *PreviewStore) recordLocked(namespace, key, op string, before []byte, beforeOK bool, after []byte, afterOK bool) {
	mapKey := previewMapKey(namespace, key)
	diff := StateDiff{
		Namespace: namespace,
		Key:       key,
		Op:        op,
	}
	if beforeOK {
		diff.Before = string(before)
	}
	if afterOK {
		diff.After = string(after)
	}
	// 每次成功写入都追加独立事件（重复写同值也记录 Before==After），使
	// Mark/DiffsFrom 成为稳定游标，早期规则的计划差异不会被后续写入改写。
	p.changes = append(p.changes, diff)
	if idx, ok := p.index[mapKey]; ok {
		// 聚合视图只更新最终 After/Op，保留首次写入前的 Before。
		p.diffs[idx].After = diff.After
		p.diffs[idx].Op = op
		return
	}
	if p.index == nil {
		p.index = make(map[string]int)
	}
	p.index[mapKey] = len(p.diffs)
	p.diffs = append(p.diffs, diff)
}

// Get 实现 state.Store。
func (p *PreviewStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	value, ok, err := p.currentLocked(ctx, namespace, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, state.ErrNotFound
	}
	return value, nil
}

// Put 实现 state.Store；只写预览层。
func (p *PreviewStore) Put(ctx context.Context, namespace, key string, value []byte, _ ...state.Opt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	before, beforeOK, err := p.currentLocked(ctx, namespace, key)
	if err != nil {
		return err
	}
	stored := append([]byte(nil), value...)
	if stored == nil {
		stored = []byte{}
	}
	p.values[previewMapKey(namespace, key)] = previewEntry{value: stored}
	p.recordLocked(namespace, key, "set", before, beforeOK, stored, true)
	return nil
}

// CAS 实现 state.Store；仅在预览当前值等于 old 时写入。
func (p *PreviewStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.casLocked(ctx, namespace, key, old, new)
}

func (p *PreviewStore) casLocked(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	current, currentOK, err := p.currentLocked(ctx, namespace, key)
	if err != nil {
		return false, err
	}
	if old == nil {
		if currentOK {
			return false, nil
		}
	} else if !currentOK || !bytes.Equal(current, old) {
		return false, nil
	}
	stored := append([]byte(nil), new...)
	if stored == nil {
		stored = []byte{}
	}
	p.values[previewMapKey(namespace, key)] = previewEntry{value: stored}
	p.recordLocked(namespace, key, "set", current, currentOK, stored, true)
	return true, nil
}

// CASWithTTL 实现 state.TTLCAS：预览层与 Put 一样不保存 TTL，但必须原子地
// 完成比较与写入，避免通用回退路径 CAS+Put 为同一次 claim 记录两条变更。
func (p *PreviewStore) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, _ time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.casLocked(ctx, namespace, key, old, new)
}

// Delete 实现 state.Store；写入删除墓碑。
func (p *PreviewStore) Delete(ctx context.Context, namespace, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	before, beforeOK, err := p.currentLocked(ctx, namespace, key)
	if err != nil {
		return err
	}
	p.values[previewMapKey(namespace, key)] = previewEntry{deleted: true}
	if beforeOK {
		p.recordLocked(namespace, key, "delete", before, true, nil, false)
	}
	return nil
}

// DeleteIf 实现 state.CondDelete 的语义。
func (p *PreviewStore) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current, currentOK, err := p.currentLocked(ctx, namespace, key)
	if err != nil {
		return false, err
	}
	if !currentOK || !bytes.Equal(current, old) {
		return false, nil
	}
	p.values[previewMapKey(namespace, key)] = previewEntry{deleted: true}
	p.recordLocked(namespace, key, "delete", current, true, nil, false)
	return true, nil
}

// List 实现 state.Store；合并基础列表与预览层并按 key 排序。
func (p *PreviewStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	merged := make(map[string][]byte)
	if p.base != nil {
		items, err := p.base.List(ctx, namespace, prefix, 0)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			merged[item.Key] = append([]byte(nil), item.Value...)
		}
	}
	p.mu.Lock()
	for mapKey, entry := range p.values {
		ns, key, ok := strings.Cut(mapKey, "\x00")
		if !ok || ns != namespace || !strings.HasPrefix(key, prefix) {
			continue
		}
		if entry.deleted {
			delete(merged, key)
			continue
		}
		merged[key] = append([]byte(nil), entry.value...)
	}
	p.mu.Unlock()
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]state.KV, 0, len(keys))
	for _, key := range keys {
		out = append(out, state.KV{Key: key, Value: merged[key]})
	}
	return out, nil
}

// rawDiffs 返回按 key 聚合差异的未截断副本（调用方决定脱敏/截断顺序）。
func (p *PreviewStore) rawDiffs() []StateDiff {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]StateDiff(nil), p.diffs...)
}

// Diffs 返回按 key 聚合的变更副本（按首次变更顺序，保留首次 Before 与最终 After/Op）。
func (p *PreviewStore) Diffs() []StateDiff {
	diffs := p.rawDiffs()
	for i := range diffs {
		diffs[i].Before = truncatePreviewValue(diffs[i].Before, nil)
		diffs[i].After = truncatePreviewValue(diffs[i].After, nil)
	}
	return diffs
}

// Mark 返回追加式变更日志的当前位置，可作为 DiffsFrom 的稳定游标。
func (p *PreviewStore) Mark() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.changes)
}

// DiffsFrom 返回 mark 之后追加的全部变更副本，按写入顺序排列。
//
// mark 是稳定游标：后续对同 key 的写入只追加新事件，不会修改本次返回的快照。
func (p *PreviewStore) DiffsFrom(mark int) []StateDiff {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if mark < 0 {
		mark = 0
	}
	if mark > len(p.changes) {
		mark = len(p.changes)
	}
	out := make([]StateDiff, len(p.changes)-mark)
	copy(out, p.changes[mark:])
	return out
}

// RedactedDiffs 返回按 key 聚合差异经脱敏器和长度截断后的副本。
// 必须先对原始值脱敏再截断，避免跨截断边界的秘密前缀泄漏（#890）。
func (p *PreviewStore) RedactedDiffs(redactor *Redactor) []StateDiff {
	diffs := p.rawDiffs()
	for i := range diffs {
		diffs[i].Before = truncatePreviewValue(diffs[i].Before, redactor)
		diffs[i].After = truncatePreviewValue(diffs[i].After, redactor)
	}
	return diffs
}

// Reset 丢弃全部预览写入、追加式变更日志与聚合差异。
func (p *PreviewStore) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.values)
	p.changes = nil
	p.diffs = nil
	p.index = nil
}

func truncatePreviewValue(value string, redactor *Redactor) string {
	if redactor != nil {
		value = redactor.Redact(value)
	}
	const maxPreview = 128
	if len(value) <= maxPreview {
		return value
	}
	cut := maxPreview
	for cut > 0 && value[cut]&0xC0 == 0x80 {
		cut--
	}
	return value[:cut] + "…"
}

type storeHolder struct {
	store state.Store
}

// SwitchStore 是可原子切换底层 store 的适配器（middleware.Dedup 与 dry-run 使用）。
type SwitchStore struct {
	ptr atomic.Pointer[storeHolder]
}

// NewSwitchStore 创建指向 initial 的切换存储。
func NewSwitchStore(initial state.Store) *SwitchStore {
	s := &SwitchStore{}
	s.Set(initial)
	return s
}

// Set 原子替换底层 store；nil 使用空内存存储。
func (s *SwitchStore) Set(store state.Store) {
	if store == nil {
		store = state.NewMemory()
	}
	s.ptr.Store(&storeHolder{store: store})
}

func (s *SwitchStore) current() state.Store {
	if s == nil {
		return state.NewMemory()
	}
	if holder := s.ptr.Load(); holder != nil && holder.store != nil {
		return holder.store
	}
	return state.NewMemory()
}

// Get 实现 state.Store。
func (s *SwitchStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	return s.current().Get(ctx, namespace, key)
}

// Put 实现 state.Store。
func (s *SwitchStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	return s.current().Put(ctx, namespace, key, value, opts...)
}

// CAS 实现 state.Store。
func (s *SwitchStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	return s.current().CAS(ctx, namespace, key, old, new)
}

// CASWithTTL 实现 state.TTLCAS：把原子 CAS+TTL 转发给同一时刻的底层 store。
// middleware.Dedup 依赖该扩展避免非原子的 Get+Put claim。
func (s *SwitchStore) CASWithTTL(ctx context.Context, namespace, key string, old, new []byte, ttl time.Duration) (bool, error) {
	return state.CASWithTTL(ctx, s.current(), namespace, key, old, new, ttl)
}

// DeleteIf 实现 state.CondDelete：把条件删除转发给同一时刻的底层 store。
func (s *SwitchStore) DeleteIf(ctx context.Context, namespace, key string, old []byte) (bool, error) {
	return state.DeleteIf(ctx, s.current(), namespace, key, old)
}

// Delete 实现 state.Store。
func (s *SwitchStore) Delete(ctx context.Context, namespace, key string) error {
	return s.current().Delete(ctx, namespace, key)
}

// List 实现 state.Store。
func (s *SwitchStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	return s.current().List(ctx, namespace, prefix, limit)
}

var (
	_ state.Store      = (*PreviewStore)(nil)
	_ state.TTLCAS     = (*PreviewStore)(nil)
	_ state.CondDelete = (*PreviewStore)(nil)
	_ state.Store      = (*SwitchStore)(nil)
	_ state.TTLCAS     = (*SwitchStore)(nil)
	_ state.CondDelete = (*SwitchStore)(nil)
)
