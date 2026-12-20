package ai

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	roleUser      = string(coreai.RoleUser)
	roleAssistant = string(coreai.RoleAssistant)
	roleTool      = string(coreai.RoleTool)
)

// 会话/策略/预算状态命名空间与 schema 版本（#434）。
//
// 所有状态都写入注入的 state.Store（app 已按账号 state.Scoped）；不同账号、
// 不同 chat 的 key 互相隔离。记录内带 schema_version，读取时校验版本与 chat_id，
// 不兼容/损坏记录 fail closed（返回 typed error 并保留原始字节），不影响其他 chat（#649）。
const (
	SessionNamespace = "ai.session"
	PolicyNamespace  = "ai.policy"
	BudgetNamespace  = "ai.budget"

	SessionSchemaVersion = 1
	PolicySchemaVersion  = 1
	BudgetSchemaVersion  = 1

	// 历史模式（每会话策略/配置）。
	HistoryModeSession    = "session"
	HistoryModeMessagelog = "messagelog"
	HistoryModeHybrid     = "hybrid"
	HistoryModeOff        = "off"

	defaultSessionKeyPrefix = "chat:"
	defaultSessionEntryMax  = 2000
	defaultSessionRecordMax = 1 << 20
	maxSessionChatIDRunes   = 512
	maxSessionCASAttempts   = 256
)

var (
	// ErrSessionNotFound 表示会话不存在。
	ErrSessionNotFound = errors.New("ai: session not found")
	// ErrSessionStorage 表示会话存储不可用；错误文本固定，不包含底层错误或会话内容。
	ErrSessionStorage = errors.New("ai: session storage unavailable")
	// ErrSessionCorrupt 表示会话记录 JSON 畸形或字段非法。
	ErrSessionCorrupt = errors.New("ai: session record corrupt")
	// ErrSessionIncompatible 表示会话记录 schema 版本不兼容。
	ErrSessionIncompatible = errors.New("ai: session record incompatible")
	// ErrSessionConflict 表示多次 CAS 重试后仍无法原子更新会话。
	ErrSessionConflict = errors.New("ai: session update conflict")
	// ErrInvalidChatID 表示会话 ID 为空或过长。
	ErrInvalidChatID = errors.New("ai: invalid chat id")
	// ErrNothingToUndo 表示没有可撤销的用户轮次。
	ErrNothingToUndo = errors.New("ai: nothing to undo")
	// ErrNothingToRetry 表示没有可重试的用户轮次。
	ErrNothingToRetry = errors.New("ai: nothing to retry")
)

// safeStorageError 保留底层 cause 供 errors.Is/As 使用，但 Error() 只返回固定
// 的安全文本，避免存储后端错误回显会话内容/凭据。
type safeStorageError struct {
	sentinel error
	err      error
}

func (e *safeStorageError) Error() string {
	if e == nil || e.sentinel == nil {
		return "ai: storage unavailable"
	}
	return e.sentinel.Error()
}

func (e *safeStorageError) Is(target error) bool {
	if target == e.sentinel {
		return true
	}
	if e.err == nil {
		return false
	}
	return errors.Is(e.err, target)
}

func (e *safeStorageError) Unwrap() error { return e.err }

func storageError(sentinel error, err error) error {
	if err == nil {
		return nil
	}
	return &safeStorageError{sentinel: sentinel, err: err}
}

// SessionEntry 是会话中的一条用户/助手/工具记录。
//
// ID 用于幂等追加（重试 CAS 或重复提交同一事件不会产生重复轮次）。
// Content 已在写入前脱敏并按历史过滤规则筛选；存储层只做长度截断。
type SessionEntry struct {
	ID         string    `json:"id,omitempty"`
	EventID    string    `json:"event_id,omitempty"`
	Role       string    `json:"role"`
	Content    string    `json:"content,omitempty"`
	UserID     string    `json:"user_id,omitempty"`
	ToolName   string    `json:"tool_name,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
	Time       time.Time `json:"time,omitzero"`
}

// SessionRecord 是单会话的版本化持久化记录。
type SessionRecord struct {
	SchemaVersion int            `json:"schema_version"`
	ChatID        string         `json:"chat_id,omitempty"`
	Revision      uint64         `json:"revision"`
	CreatedAt     time.Time      `json:"created_at,omitzero"`
	UpdatedAt     time.Time      `json:"updated_at,omitzero"`
	Entries       []SessionEntry `json:"entries,omitempty"`
}

// SessionStoreConfig 配置 SessionStore；零值使用生产默认值。
type SessionStoreConfig struct {
	Namespace      string
	KeyPrefix      string
	MaxMessages    int
	MaxEntryRunes  int
	MaxRecordBytes int
	Now            func() time.Time
}

// SessionStore 在 state.Store 上实现按账号/会话隔离的会话记录。
type SessionStore struct {
	store          state.Store
	namespace      string
	keyPrefix      string
	maxMessages    int
	maxEntryRunes  int
	maxRecordBytes int
	now            func() time.Time
}

// NewSessionStore 创建会话存储；store 必填。
func NewSessionStore(store state.Store, cfg SessionStoreConfig) (*SessionStore, error) {
	if store == nil {
		return nil, errors.New("ai: session store is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = SessionNamespace
	}
	if cfg.KeyPrefix == "" {
		cfg.KeyPrefix = defaultSessionKeyPrefix
	}
	if cfg.MaxMessages <= 0 {
		cfg.MaxMessages = defaultSessionMaxMessages
	}
	if cfg.MaxEntryRunes <= 0 {
		cfg.MaxEntryRunes = defaultSessionEntryMax
	}
	if cfg.MaxRecordBytes <= 0 {
		cfg.MaxRecordBytes = defaultSessionRecordMax
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &SessionStore{
		store:          store,
		namespace:      cfg.Namespace,
		keyPrefix:      cfg.KeyPrefix,
		maxMessages:    cfg.MaxMessages,
		maxEntryRunes:  cfg.MaxEntryRunes,
		maxRecordBytes: cfg.MaxRecordBytes,
		now:            cfg.Now,
	}, nil
}

func (s *SessionStore) nowTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func normalizeChatID(chatID string) (string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" || len([]rune(chatID)) > maxSessionChatIDRunes {
		return "", ErrInvalidChatID
	}
	return chatID, nil
}

func (s *SessionStore) sessionKey(chatID string) (string, string, error) {
	normalized, err := normalizeChatID(chatID)
	if err != nil {
		return "", "", err
	}
	return s.keyPrefix + normalized, normalized, nil
}

func (s *SessionStore) rawGet(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	raw, err := s.store.Get(ctx, s.namespace, key)
	if err == nil {
		return raw, true, nil
	}
	if errors.Is(err, state.ErrNotFound) {
		return nil, false, nil
	}
	return nil, false, storageError(ErrSessionStorage, err)
}

func (s *SessionStore) decode(chatID string, raw []byte) (SessionRecord, error) {
	if len(raw) == 0 {
		return SessionRecord{}, fmt.Errorf("%w: empty record", ErrSessionCorrupt)
	}
	if len(raw) > s.maxRecordBytes {
		return SessionRecord{}, fmt.Errorf("%w: record exceeds %d bytes", ErrSessionIncompatible, s.maxRecordBytes)
	}
	var rec SessionRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return SessionRecord{}, fmt.Errorf("%w: invalid json", ErrSessionCorrupt)
	}
	if rec.SchemaVersion != SessionSchemaVersion {
		if rec.SchemaVersion == 0 {
			return SessionRecord{}, fmt.Errorf("%w: missing schema_version (pre-2.0 session records are unsupported)", ErrSessionIncompatible)
		}
		return SessionRecord{}, fmt.Errorf("%w: schema version %d", ErrSessionIncompatible, rec.SchemaVersion)
	}
	if rec.ChatID != chatID {
		return SessionRecord{}, fmt.Errorf("%w: chat id mismatch", ErrSessionCorrupt)
	}
	for _, entry := range rec.Entries {
		switch entry.Role {
		case roleUser, roleAssistant, roleTool:
		default:
			return SessionRecord{}, fmt.Errorf("%w: invalid role", ErrSessionCorrupt)
		}
	}
	return rec, nil
}

func isSessionRecordError(err error) bool {
	return errors.Is(err, ErrSessionCorrupt) || errors.Is(err, ErrSessionIncompatible)
}

func (s *SessionStore) update(ctx context.Context, chatID string, mutate func(*SessionRecord) (bool, error)) (SessionRecord, error) {
	key, normalized, err := s.sessionKey(chatID)
	if err != nil {
		return SessionRecord{}, err
	}
	for range maxSessionCASAttempts {
		if err := ctx.Err(); err != nil {
			return SessionRecord{}, err
		}
		raw, found, err := s.rawGet(ctx, key)
		if err != nil {
			return SessionRecord{}, err
		}
		rec := SessionRecord{
			SchemaVersion: SessionSchemaVersion,
			ChatID:        normalized,
		}
		if found {
			decoded, derr := s.decode(normalized, raw)
			if derr != nil {
				// schema 不兼容/损坏记录 fail closed：返回 typed error 并保留原始字节，
				// 不得像旧实现一样按空会话重置并 CAS 覆盖。
				return SessionRecord{}, derr
			}
			rec = decoded
		}
		changed, merr := mutate(&rec)
		if merr != nil {
			return SessionRecord{}, merr
		}
		if !changed {
			return rec, nil
		}
		if s.maxMessages > 0 && len(rec.Entries) > s.maxMessages {
			rec.Entries = append([]SessionEntry(nil), rec.Entries[len(rec.Entries)-s.maxMessages:]...)
		}
		now := s.nowTime()
		if rec.CreatedAt.IsZero() {
			rec.CreatedAt = now
		}
		rec.SchemaVersion = SessionSchemaVersion
		rec.ChatID = normalized
		rec.Revision++
		rec.UpdatedAt = now
		if len(rec.Entries) == 0 {
			rec.Entries = nil
		}
		encoded, merr2 := jsonx.Marshal(rec)
		if merr2 != nil {
			return SessionRecord{}, fmt.Errorf("%w: encode failed", ErrSessionStorage)
		}
		if len(encoded) > s.maxRecordBytes {
			return SessionRecord{}, fmt.Errorf("%w: record exceeds %d bytes", ErrSessionStorage, s.maxRecordBytes)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, key, old, encoded)
		if cerr != nil {
			return SessionRecord{}, storageError(ErrSessionStorage, cerr)
		}
		if ok {
			return rec, nil
		}
		runtime.Gosched()
	}
	return SessionRecord{}, ErrSessionConflict
}

// Load 读取指定会话记录；不存在返回 ErrSessionNotFound，损坏返回 ErrSessionCorrupt/
// ErrSessionIncompatible（错误文本不含记录内容）。
func (s *SessionStore) Load(ctx context.Context, chatID string) (SessionRecord, error) {
	if s == nil {
		return SessionRecord{}, errors.New("ai: session store is nil")
	}
	key, normalized, err := s.sessionKey(chatID)
	if err != nil {
		return SessionRecord{}, err
	}
	raw, found, err := s.rawGet(ctx, key)
	if err != nil {
		return SessionRecord{}, err
	}
	if !found {
		return SessionRecord{}, ErrSessionNotFound
	}
	return s.decode(normalized, raw)
}

// Append 原子追加条目并返回更新后的记录；按 ID 幂等去重，按 max_messages 裁剪
// 最旧条目。损坏/不兼容记录 fail closed 返回 typed error，不用空会话覆盖原字节（#649）。
func (s *SessionStore) Append(ctx context.Context, chatID string, entries ...SessionEntry) (SessionRecord, bool, error) {
	if s == nil {
		return SessionRecord{}, false, errors.New("ai: session store is nil")
	}
	added := false
	rec, err := s.update(ctx, chatID, func(r *SessionRecord) (bool, error) {
		added = false
		if len(entries) == 0 {
			return false, nil
		}
		ids := make(map[string]bool, len(r.Entries)+len(entries))
		for _, existing := range r.Entries {
			if existing.ID != "" {
				ids[existing.ID] = true
			}
		}
		now := s.nowTime()
		for _, entry := range entries {
			entry.Role = strings.ToLower(strings.TrimSpace(entry.Role))
			switch entry.Role {
			case roleUser, roleAssistant, roleTool:
			default:
				return false, fmt.Errorf("%w: invalid role", ErrSessionCorrupt)
			}
			entry.Content = truncateRunes(entry.Content, s.maxEntryRunes)
			if entry.Time.IsZero() {
				entry.Time = now
			}
			if entry.ID != "" {
				if ids[entry.ID] {
					continue
				}
				ids[entry.ID] = true
			}
			r.Entries = append(r.Entries, entry)
			added = true
		}
		if !added {
			return false, nil
		}
		if s.maxMessages > 0 && len(r.Entries) > s.maxMessages {
			r.Entries = append([]SessionEntry(nil), r.Entries[len(r.Entries)-s.maxMessages:]...)
		}
		return true, nil
	})
	if err != nil {
		return SessionRecord{}, false, err
	}
	return rec, added, nil
}

// Undo 原子删除最近一次用户消息及其后的助手/工具记录，返回删除条数。
func (s *SessionStore) Undo(ctx context.Context, chatID string) (int, error) {
	if s == nil {
		return 0, errors.New("ai: session store is nil")
	}
	removed := 0
	_, err := s.update(ctx, chatID, func(r *SessionRecord) (bool, error) {
		removed = 0
		idx := lastUserEntryIndex(r.Entries)
		if idx < 0 {
			return false, ErrNothingToUndo
		}
		removed = len(r.Entries) - idx
		r.Entries = append([]SessionEntry(nil), r.Entries[:idx]...)
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// PrepareRetry 原子移除最近用户消息之后的助手/工具记录（保留该用户消息），
// 返回要重试的用户条目；用于 /ai retry，重复调用幂等。
func (s *SessionStore) PrepareRetry(ctx context.Context, chatID string) (SessionEntry, error) {
	if s == nil {
		return SessionEntry{}, errors.New("ai: session store is nil")
	}
	var prompt SessionEntry
	_, err := s.update(ctx, chatID, func(r *SessionRecord) (bool, error) {
		idx := lastUserEntryIndex(r.Entries)
		if idx < 0 {
			return false, ErrNothingToRetry
		}
		prompt = r.Entries[idx]
		if idx == len(r.Entries)-1 {
			return false, nil
		}
		r.Entries = append([]SessionEntry(nil), r.Entries[:idx+1]...)
		return true, nil
	})
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return SessionEntry{}, ErrNothingToRetry
		}
		return SessionEntry{}, err
	}
	return prompt, nil
}

func lastUserEntryIndex(entries []SessionEntry) int {
	for i, entrie := range slices.Backward(entries) {
		if entrie.Role == roleUser {
			return i
		}
	}
	return -1
}

// History 返回最近 limit 条会话条目（时间升序的存储顺序）；limit<=0 返回空。
// 损坏/不兼容记录返回 typed error，由调用方降级为无历史且保留原字节，不影响其他 chat（#649）。
func (s *SessionStore) History(ctx context.Context, chatID string, limit int) ([]SessionEntry, error) {
	if s == nil || limit <= 0 {
		return nil, nil
	}
	rec, err := s.Load(ctx, chatID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	entries := rec.Entries
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	out := make([]SessionEntry, len(entries))
	copy(out, entries)
	return out, nil
}

// ResetResult 报告会话重置/删除结果。
type ResetResult struct {
	RemovedEntries int
	Existed        bool
}

// Reset 原子删除整个会话记录（幂等）；损坏记录同样可被删除。
func (s *SessionStore) Reset(ctx context.Context, chatID string) (ResetResult, error) {
	if s == nil {
		return ResetResult{}, errors.New("ai: session store is nil")
	}
	key, normalized, err := s.sessionKey(chatID)
	if err != nil {
		return ResetResult{}, err
	}
	for range maxSessionCASAttempts {
		raw, found, rerr := s.rawGet(ctx, key)
		if rerr != nil {
			return ResetResult{}, rerr
		}
		if !found {
			return ResetResult{}, nil
		}
		result := ResetResult{Existed: true}
		if rec, derr := s.decode(normalized, raw); derr == nil {
			result.RemovedEntries = len(rec.Entries)
		} else if isSessionRecordError(derr) {
			result.RemovedEntries = 1
		} else {
			return ResetResult{}, derr
		}
		ok, derr := state.DeleteIf(ctx, s.store, s.namespace, key, raw)
		if derr != nil {
			return ResetResult{}, storageError(ErrSessionStorage, derr)
		}
		if ok {
			return result, nil
		}
		runtime.Gosched()
	}
	return ResetResult{}, ErrSessionConflict
}

// SessionStats 是会话命名空间的只读统计。
type SessionStats struct {
	Chats   int
	Entries int
	Corrupt int
}

// Stats 汇总当前账号作用域内的会话数量；读取失败返回安全存储错误。
func (s *SessionStore) Stats(ctx context.Context) (SessionStats, error) {
	if s == nil {
		return SessionStats{}, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return SessionStats{}, storageError(ErrSessionStorage, err)
	}
	var out SessionStats
	for _, item := range items {
		chatID := strings.TrimPrefix(item.Key, s.keyPrefix)
		rec, derr := s.decode(chatID, item.Value)
		if derr != nil {
			out.Corrupt++
			continue
		}
		out.Chats++
		out.Entries += len(rec.Entries)
	}
	return out, nil
}

// CleanupStats 报告一次保留清理的结果。
type CleanupStats struct {
	SessionsScanned int
	SessionsDeleted int
	CorruptDeleted  int
	More            bool
}

// Cleanup 清理超期会话、损坏记录并按 maxChats 删除最旧会话；maxDelete<=0
// 表示不限制单次删除数量。删除使用 DeleteIf 匹配扫描时的字节，避免删除并发
// 更新后的新记录；ctx 取消时返回已完成的部分结果与错误，可安全重跑。
func (s *SessionStore) Cleanup(ctx context.Context, now time.Time, retention time.Duration, maxChats, maxDelete int) (CleanupStats, error) {
	if s == nil {
		return CleanupStats{}, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return CleanupStats{}, storageError(ErrSessionStorage, err)
	}
	out := CleanupStats{SessionsScanned: len(items)}
	type candidate struct {
		key     string
		value   []byte
		updated time.Time
	}
	var expired, corrupt []candidate
	var alive []candidate
	cutoff := now.Add(-retention)
	for _, item := range items {
		chatID := strings.TrimPrefix(item.Key, s.keyPrefix)
		rec, derr := s.decode(chatID, item.Value)
		if derr != nil {
			corrupt = append(corrupt, candidate{key: item.Key, value: state.CloneValue(item.Value)})
			continue
		}
		if retention > 0 && !rec.UpdatedAt.IsZero() && rec.UpdatedAt.Before(cutoff) {
			expired = append(expired, candidate{key: item.Key, value: state.CloneValue(item.Value)})
			continue
		}
		alive = append(alive, candidate{key: item.Key, value: state.CloneValue(item.Value), updated: rec.UpdatedAt})
	}
	if maxChats > 0 && len(alive) > maxChats {
		sort.SliceStable(alive, func(i, j int) bool {
			if alive[i].updated.Equal(alive[j].updated) {
				return alive[i].key < alive[j].key
			}
			return alive[i].updated.Before(alive[j].updated)
		})
		expired = append(expired, alive[:len(alive)-maxChats]...)
	}
	deleted := 0
	deleteOne := func(c candidate, corruptRecord bool) (bool, error) {
		if maxDelete > 0 && deleted >= maxDelete {
			out.More = true
			return false, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ok, derr := state.DeleteIf(ctx, s.store, s.namespace, c.key, c.value)
		if derr != nil {
			return false, storageError(ErrSessionStorage, derr)
		}
		if !ok {
			return false, nil
		}
		deleted++
		if corruptRecord {
			out.CorruptDeleted++
		} else {
			out.SessionsDeleted++
		}
		return true, nil
	}
	for _, c := range corrupt {
		if _, derr := deleteOne(c, true); derr != nil {
			return out, derr
		}
	}
	for _, c := range expired {
		if _, derr := deleteOne(c, false); derr != nil {
			return out, derr
		}
	}
	return out, nil
}

// Erase 删除当前账号作用域内的全部会话记录（幂等，支持取消后重跑）。
func (s *SessionStore) Erase(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return 0, storageError(ErrSessionStorage, err)
	}
	deleted := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		if err := s.store.Delete(ctx, s.namespace, item.Key); err != nil {
			if errors.Is(err, state.ErrNotFound) {
				continue
			}
			return deleted, storageError(ErrSessionStorage, err)
		}
		deleted++
	}
	return deleted, nil
}
