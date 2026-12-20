package ai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	defaultPolicyKeyPrefix       = "chat:"
	maxPolicyCASAttempts         = 256
	maxBudgetCASAttempts         = 512
	maxPendingBudgetReservations = 256
	defaultReservationTTL        = 5 * time.Minute
	policyRecordMaxBytes         = 64 << 10
	budgetRecordMaxBytes         = 256 << 10
)

var (
	// ErrPolicyStorage 表示策略存储不可用。
	ErrPolicyStorage = errors.New("ai: policy storage unavailable")
	// ErrPolicyCorrupt 表示策略记录畸形。
	ErrPolicyCorrupt = errors.New("ai: policy record corrupt")
	// ErrPolicyIncompatible 表示策略记录 schema 不兼容。
	ErrPolicyIncompatible = errors.New("ai: policy record incompatible")
	// ErrPolicyConflict 表示策略并发更新冲突。
	ErrPolicyConflict = errors.New("ai: policy update conflict")
	// ErrInvalidPolicy 表示策略字段非法。
	ErrInvalidPolicy = errors.New("ai: invalid chat policy")
	// ErrModelNotAllowed 表示模型不在管理员白名单中。
	ErrModelNotAllowed = errors.New("ai: model is not in allowed_models")
	// ErrBudgetStorage 表示预算/限速状态存储不可用。
	ErrBudgetStorage = errors.New("ai: budget storage unavailable")
	// ErrBudgetCorrupt 表示预算/限速记录畸形。
	ErrBudgetCorrupt = errors.New("ai: budget record corrupt")
	// ErrBudgetIncompatible 表示预算/限速记录 schema 不兼容。
	ErrBudgetIncompatible = errors.New("ai: budget record incompatible")
	// ErrBudgetConflict 表示预算并发更新冲突。
	ErrBudgetConflict = errors.New("ai: budget update conflict")
	// ErrBudgetExceeded 表示 token/费用预算不足。
	ErrBudgetExceeded = errors.New("ai: conversation budget exceeded")
	// ErrRateLimited 表示会话请求速率超限。
	ErrRateLimited = errors.New("ai: conversation rate limit exceeded")
	// ErrBudgetBusy 表示该会话并发预留过多（有界保护）。
	ErrBudgetBusy = errors.New("ai: too many concurrent reservations for chat")
	// ErrBudgetReservationExpired 表示预留已过期/被清理，无法继续续期。
	ErrBudgetReservationExpired = errors.New("ai: budget reservation expired")
)

// ChatPolicy 是每个 chat 的持久化会话策略（#434）。
//
// 存储策略记录是完整快照；未存储策略的会话使用全局 session 配置默认值。
type ChatPolicy struct {
	SchemaVersion int       `json:"schema_version"`
	ChatID        string    `json:"chat_id,omitempty"`
	Enabled       bool      `json:"enabled"`
	HistoryMode   string    `json:"history_mode,omitempty"`
	HistoryLimit  int       `json:"history_limit"`
	Model         string    `json:"model,omitempty"`
	BudgetTokens  int64     `json:"budget_tokens,omitempty"`
	BudgetCost    float64   `json:"budget_cost,omitempty"`
	RateLimit     int       `json:"rate_limit,omitempty"`
	RateWindow    string    `json:"rate_window,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitzero"`
	UpdatedBy     string    `json:"updated_by,omitempty"`
}

// Normalize 归一化并校验策略字段。
func (p *ChatPolicy) Normalize() error {
	if p == nil {
		return fmt.Errorf("%w: nil policy", ErrInvalidPolicy)
	}
	mode, err := normalizeHistoryMode(p.HistoryMode)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	p.HistoryMode = mode
	if p.HistoryLimit < 0 || p.HistoryLimit > maxHistoryLimit {
		return fmt.Errorf("%w: history_limit must be in [0, %d]", ErrInvalidPolicy, maxHistoryLimit)
	}
	p.Model = strings.TrimSpace(p.Model)
	if len([]rune(p.Model)) > maxSessionModelNameRunes {
		return fmt.Errorf("%w: model exceeds %d characters", ErrInvalidPolicy, maxSessionModelNameRunes)
	}
	if p.BudgetTokens < 0 || p.BudgetTokens > maxSessionBudgetTokens {
		return fmt.Errorf("%w: budget_tokens must be in [0, %d]", ErrInvalidPolicy, int64(maxSessionBudgetTokens))
	}
	if math.IsNaN(p.BudgetCost) || math.IsInf(p.BudgetCost, 0) ||
		p.BudgetCost < 0 || p.BudgetCost > maxSessionBudgetCost {
		return fmt.Errorf("%w: budget_cost must be finite and in [0, %v]", ErrInvalidPolicy, maxSessionBudgetCost)
	}
	if p.RateLimit < 0 || p.RateLimit > maxSessionRateLimit {
		return fmt.Errorf("%w: rate_limit must be in [0, %d]", ErrInvalidPolicy, maxSessionRateLimit)
	}
	window := strings.TrimSpace(p.RateWindow)
	if window == "" {
		window = defaultSessionRateWindow.String()
	}
	d, err := time.ParseDuration(window)
	if err != nil || d <= 0 || d > maxSessionRateWindow {
		return fmt.Errorf("%w: rate_window must be in (0, %s]", ErrInvalidPolicy, maxSessionRateWindow)
	}
	p.RateWindow = d.String()
	p.UpdatedBy = strings.TrimSpace(p.UpdatedBy)
	if len([]rune(p.UpdatedBy)) > 128 {
		p.UpdatedBy = string([]rune(p.UpdatedBy)[:128])
	}
	p.SchemaVersion = PolicySchemaVersion
	return nil
}

// Validate 校验策略副本而不修改原值。
func (p ChatPolicy) Validate() error {
	clone := p
	return clone.Normalize()
}

// RateWindowDuration 返回解析后的限速窗口（策略已校验时不会失败）。
func (p ChatPolicy) RateWindowDuration() time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(p.RateWindow)); err == nil && d > 0 && d <= maxSessionRateWindow {
		return d
	}
	return defaultSessionRateWindow
}

// PolicyStoreConfig 配置 PolicyStore。
type PolicyStoreConfig struct {
	Namespace string
	KeyPrefix string
	Now       func() time.Time
}

// PolicyStore 在 state.Store 上持久化每会话策略。
type PolicyStore struct {
	store     state.Store
	namespace string
	keyPrefix string
	defaults  ChatPolicy
	now       func() time.Time
}

// NewPolicyStore 创建策略存储；defaults 必须合法。
func NewPolicyStore(store state.Store, defaults ChatPolicy, cfg PolicyStoreConfig) (*PolicyStore, error) {
	if store == nil {
		return nil, errors.New("ai: policy store is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = PolicyNamespace
	}
	if cfg.KeyPrefix == "" {
		cfg.KeyPrefix = defaultPolicyKeyPrefix
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := defaults.Normalize(); err != nil {
		return nil, err
	}
	defaults.SchemaVersion = PolicySchemaVersion
	return &PolicyStore{
		store:     store,
		namespace: cfg.Namespace,
		keyPrefix: cfg.KeyPrefix,
		defaults:  defaults,
		now:       cfg.Now,
	}, nil
}

func (s *PolicyStore) nowTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *PolicyStore) key(chatID string) (string, string, error) {
	normalized, err := normalizeChatID(chatID)
	if err != nil {
		return "", "", err
	}
	return s.keyPrefix + normalized, normalized, nil
}

func (s *PolicyStore) decode(chatID string, raw []byte) (ChatPolicy, error) {
	if len(raw) == 0 {
		return ChatPolicy{}, fmt.Errorf("%w: empty record", ErrPolicyCorrupt)
	}
	if len(raw) > policyRecordMaxBytes {
		return ChatPolicy{}, fmt.Errorf("%w: record too large", ErrPolicyIncompatible)
	}
	var policy ChatPolicy
	if err := jsonx.Unmarshal(raw, &policy); err != nil {
		return ChatPolicy{}, fmt.Errorf("%w: invalid json", ErrPolicyCorrupt)
	}
	if policy.SchemaVersion != PolicySchemaVersion {
		if policy.SchemaVersion == 0 {
			return ChatPolicy{}, fmt.Errorf("%w: missing schema_version (pre-2.0 policy records are unsupported)", ErrPolicyIncompatible)
		}
		return ChatPolicy{}, fmt.Errorf("%w: schema version %d", ErrPolicyIncompatible, policy.SchemaVersion)
	}
	if policy.ChatID != chatID {
		return ChatPolicy{}, fmt.Errorf("%w: chat id mismatch", ErrPolicyCorrupt)
	}
	if err := policy.Normalize(); err != nil {
		return ChatPolicy{}, fmt.Errorf("%w: %v", ErrPolicyCorrupt, err)
	}
	policy.ChatID = chatID
	return policy, nil
}

func (s *PolicyStore) rawGet(ctx context.Context, key string) ([]byte, bool, error) {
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
	return nil, false, storageError(ErrPolicyStorage, err)
}

// Defaults 返回全局默认策略（不写存储）。
func (s *PolicyStore) Defaults() ChatPolicy {
	if s == nil {
		return ChatPolicy{}
	}
	return s.defaults
}

// Get 读取会话策略；不存在返回 false。损坏/不兼容返回 typed error。
func (s *PolicyStore) Get(ctx context.Context, chatID string) (ChatPolicy, bool, error) {
	if s == nil {
		return ChatPolicy{}, false, errors.New("ai: policy store is nil")
	}
	key, normalized, err := s.key(chatID)
	if err != nil {
		return ChatPolicy{}, false, err
	}
	raw, found, err := s.rawGet(ctx, key)
	if err != nil || !found {
		return ChatPolicy{}, false, err
	}
	policy, derr := s.decode(normalized, raw)
	if derr != nil {
		return ChatPolicy{}, false, derr
	}
	return policy, true, nil
}

// Update 以 CAS 原子读取/修改/写入策略；mutate 在副本上执行（不存在或损坏时
// 以全局默认值为基础），校验失败不会写入。
func (s *PolicyStore) Update(ctx context.Context, chatID string, mutate func(*ChatPolicy) error) (ChatPolicy, error) {
	if s == nil {
		return ChatPolicy{}, errors.New("ai: policy store is nil")
	}
	key, normalized, err := s.key(chatID)
	if err != nil {
		return ChatPolicy{}, err
	}
	for range maxPolicyCASAttempts {
		if err := ctx.Err(); err != nil {
			return ChatPolicy{}, err
		}
		raw, found, rerr := s.rawGet(ctx, key)
		if rerr != nil {
			return ChatPolicy{}, rerr
		}
		policy := s.defaults
		if found {
			decoded, derr := s.decode(normalized, raw)
			if derr != nil {
				// 不兼容/损坏策略记录 fail closed 并保留原始字节；不得静默
				// 回退默认值后 CAS 覆盖。
				return ChatPolicy{}, derr
			}
			policy = decoded
		}
		policy.ChatID = normalized
		if err := mutate(&policy); err != nil {
			return ChatPolicy{}, err
		}
		policy.SchemaVersion = PolicySchemaVersion
		policy.ChatID = normalized
		if err := policy.Normalize(); err != nil {
			return ChatPolicy{}, err
		}
		policy.UpdatedAt = s.nowTime()
		encoded, merr := jsonx.Marshal(policy)
		if merr != nil {
			return ChatPolicy{}, fmt.Errorf("%w: encode failed", ErrPolicyStorage)
		}
		if len(encoded) > policyRecordMaxBytes {
			return ChatPolicy{}, fmt.Errorf("%w: record too large", ErrPolicyStorage)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, key, old, encoded)
		if cerr != nil {
			return ChatPolicy{}, storageError(ErrPolicyStorage, cerr)
		}
		if ok {
			return policy, nil
		}
		runtime.Gosched()
	}
	return ChatPolicy{}, ErrPolicyConflict
}

// Reset 删除会话的持久化策略（恢复全局默认值）；损坏策略同样可删除。
func (s *PolicyStore) Reset(ctx context.Context, chatID string) (bool, error) {
	if s == nil {
		return false, errors.New("ai: policy store is nil")
	}
	key, _, err := s.key(chatID)
	if err != nil {
		return false, err
	}
	for range maxPolicyCASAttempts {
		raw, found, rerr := s.rawGet(ctx, key)
		if rerr != nil {
			return false, rerr
		}
		if !found {
			return false, nil
		}
		ok, derr := state.DeleteIf(ctx, s.store, s.namespace, key, raw)
		if derr != nil {
			return false, storageError(ErrPolicyStorage, derr)
		}
		if ok {
			return true, nil
		}
		runtime.Gosched()
	}
	return false, ErrPolicyConflict
}

// Erase 删除当前账号作用域的全部策略记录。
func (s *PolicyStore) Erase(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return 0, storageError(ErrPolicyStorage, err)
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
			return deleted, storageError(ErrPolicyStorage, err)
		}
		deleted++
	}
	return deleted, nil
}

// PolicyStats 汇总当前策略数量。
func (s *PolicyStore) Stats(ctx context.Context) (count, corrupt int, err error) {
	if s == nil {
		return 0, 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return 0, 0, storageError(ErrPolicyStorage, err)
	}
	for _, item := range items {
		chatID := strings.TrimPrefix(item.Key, s.keyPrefix)
		if _, derr := s.decode(chatID, item.Value); derr != nil {
			corrupt++
			continue
		}
		count++
	}
	return count, corrupt, nil
}

// BudgetExceededError 描述预算不足的明确原因，供用户/管理员错误提示使用。
type BudgetExceededError struct {
	Resource  string // "tokens" | "cost"
	Limit     float64
	Used      float64
	Requested float64
}

func (e *BudgetExceededError) Error() string {
	if e == nil {
		return ErrBudgetExceeded.Error()
	}
	if e.Resource == "cost" {
		return fmt.Sprintf("ai: conversation cost budget exceeded (used %.4f + requested %.4f > limit %.4f)", e.Used, e.Requested, e.Limit)
	}
	return fmt.Sprintf("ai: conversation token budget exceeded (used %.0f + requested %.0f > limit %.0f)", e.Used, e.Requested, e.Limit)
}

// Unwrap 使 errors.Is(err, ErrBudgetExceeded) 生效。
func (e *BudgetExceededError) Unwrap() error { return ErrBudgetExceeded }

// RateLimitError 描述速率限制与建议等待时间。
type RateLimitError struct {
	Limit      int
	Window     time.Duration
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return ErrRateLimited.Error()
	}
	return fmt.Sprintf("ai: conversation rate limit exceeded (limit %d per %s, retry after %s)", e.Limit, e.Window, e.RetryAfter)
}

// Unwrap 使 errors.Is(err, ErrRateLimited) 生效。
func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

type pendingBudgetReservation struct {
	Tokens    int64     `json:"tokens"`
	Cost      float64   `json:"cost,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// BudgetRecord 是每会话的预算/限速/待结算预留持久化记录。
type BudgetRecord struct {
	SchemaVersion int                                 `json:"schema_version"`
	ChatID        string                              `json:"chat_id,omitempty"`
	Revision      uint64                              `json:"revision"`
	WindowStart   time.Time                           `json:"window_start,omitzero"`
	WindowCount   int                                 `json:"window_count,omitempty"`
	TokensUsed    int64                               `json:"tokens_used,omitempty"`
	CostUsed      float64                             `json:"cost_used,omitempty"`
	Pending       map[string]pendingBudgetReservation `json:"pending,omitempty"`
	UpdatedAt     time.Time                           `json:"updated_at,omitzero"`
}

// BudgetSnapshot 是只读预算状态快照。
type BudgetSnapshot struct {
	ChatID       string
	TokensUsed   int64
	CostUsed     float64
	WindowStart  time.Time
	WindowCount  int
	PendingCount int
	UpdatedAt    time.Time
}

// BudgetSettlement 是一次预留结算结果。
type BudgetSettlement struct {
	ChargedTokens int64
	ChargedCost   float64
	Overrun       bool
	// Recovered 表示预留已过期/被清理，Settle 仍按实际用量补记到账本。
	Recovered bool
	Snapshot  BudgetSnapshot
}

// BudgetStoreConfig 配置 BudgetStore。
type BudgetStoreConfig struct {
	Namespace string
	KeyPrefix string
	Now       func() time.Time
}

// BudgetStore 在 state.Store 上实现原子预算预留、限速与幂等结算。
type BudgetStore struct {
	store     state.Store
	namespace string
	keyPrefix string
	now       func() time.Time
}

// NewBudgetStore 创建预算存储。
func NewBudgetStore(store state.Store, cfg BudgetStoreConfig) (*BudgetStore, error) {
	if store == nil {
		return nil, errors.New("ai: budget store is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = BudgetNamespace
	}
	if cfg.KeyPrefix == "" {
		cfg.KeyPrefix = defaultPolicyKeyPrefix
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &BudgetStore{
		store:     store,
		namespace: cfg.Namespace,
		keyPrefix: cfg.KeyPrefix,
		now:       cfg.Now,
	}, nil
}

func (s *BudgetStore) nowTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *BudgetStore) key(chatID string) (string, string, error) {
	normalized, err := normalizeChatID(chatID)
	if err != nil {
		return "", "", err
	}
	return s.keyPrefix + normalized + ":state", normalized, nil
}

func (s *BudgetStore) decode(chatID string, raw []byte) (BudgetRecord, error) {
	if len(raw) == 0 {
		return BudgetRecord{}, fmt.Errorf("%w: empty record", ErrBudgetCorrupt)
	}
	if len(raw) > budgetRecordMaxBytes {
		return BudgetRecord{}, fmt.Errorf("%w: record too large", ErrBudgetIncompatible)
	}
	var rec BudgetRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return BudgetRecord{}, fmt.Errorf("%w: invalid json", ErrBudgetCorrupt)
	}
	if rec.SchemaVersion != BudgetSchemaVersion {
		if rec.SchemaVersion == 0 {
			return BudgetRecord{}, fmt.Errorf("%w: missing schema_version (pre-2.0 budget records are unsupported)", ErrBudgetIncompatible)
		}
		return BudgetRecord{}, fmt.Errorf("%w: schema version %d", ErrBudgetIncompatible, rec.SchemaVersion)
	}
	if rec.ChatID != chatID {
		return BudgetRecord{}, fmt.Errorf("%w: chat id mismatch", ErrBudgetCorrupt)
	}
	if rec.TokensUsed < 0 || rec.CostUsed < 0 || math.IsNaN(rec.CostUsed) || math.IsInf(rec.CostUsed, 0) {
		return BudgetRecord{}, fmt.Errorf("%w: invalid usage", ErrBudgetCorrupt)
	}
	if rec.WindowCount < 0 {
		return BudgetRecord{}, fmt.Errorf("%w: invalid window count", ErrBudgetCorrupt)
	}
	for _, pending := range rec.Pending {
		if pending.Tokens < 0 || pending.Cost < 0 || math.IsNaN(pending.Cost) || math.IsInf(pending.Cost, 0) {
			return BudgetRecord{}, fmt.Errorf("%w: invalid pending reservation", ErrBudgetCorrupt)
		}
	}
	return rec, nil
}

func (s *BudgetStore) rawGet(ctx context.Context, key string) ([]byte, bool, error) {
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
	return nil, false, storageError(ErrBudgetStorage, err)
}

func (b BudgetRecord) snapshot(chatID string) BudgetSnapshot {
	return BudgetSnapshot{
		ChatID:       chatID,
		TokensUsed:   b.TokensUsed,
		CostUsed:     b.CostUsed,
		WindowStart:  b.WindowStart,
		WindowCount:  b.WindowCount,
		PendingCount: len(b.Pending),
		UpdatedAt:    b.UpdatedAt,
	}
}

func costForTokens(tokens int64, costPer1K float64) float64 {
	if tokens <= 0 || costPer1K <= 0 {
		return 0
	}
	return float64(tokens) / 1000.0 * costPer1K
}

// BudgetReservation 是一次原子预留；Settle 幂等（重复调用不会重复扣减/退款）。
type BudgetReservation struct {
	ID             string
	ChatID         string
	TokensReserved int64
	CostReserved   float64
	// MaxTokens 是应用预算裁剪后的本次请求补全 token 上限。
	MaxTokens int

	store   *BudgetStore
	noop    bool
	tracked bool

	mu      sync.Mutex
	settled bool
	result  BudgetSettlement
}

// Reserve 原子检查限速与预算并预留本次请求额度。
//
// 语义：
//   - 限速窗口按注入的 now 滑动/固定窗口重置（窗口内最多 RateLimit 次）；
//   - 预算按“提示词估算 + 可用补全上限”预留，可用补全上限会裁剪本次请求的
//     MaxTokens；不足时返回 *BudgetExceededError / *RateLimitError；
//   - 待结算预留记录在状态中，失败/取消调用 Settle(0, 0) 全额退还；
//   - 过期未结算的预留（进程崩溃等）在后续预留/清理时释放；
//   - 未配置任何预算/限速时完全跳过状态访问（离线/echo 默认零写入）。
func (s *BudgetStore) Reserve(ctx context.Context, chatID, id string, policy ChatPolicy, promptTokens int64, maxTokens int, costPer1K float64, now time.Time, reservationTTL time.Duration) (*BudgetReservation, error) {
	if s == nil {
		return nil, errors.New("ai: budget store is nil")
	}
	key, normalized, err := s.key(chatID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: reservation id is required", ErrBudgetStorage)
	}
	hasTokenBudget := policy.BudgetTokens > 0
	hasCostBudget := policy.BudgetCost > 0
	hasRateLimit := policy.RateLimit > 0
	if !hasTokenBudget && !hasCostBudget && !hasRateLimit {
		return &BudgetReservation{
			ID:        id,
			ChatID:    normalized,
			MaxTokens: maxTokens,
			store:     s,
			noop:      true,
		}, nil
	}
	if promptTokens < 1 {
		promptTokens = 1
	}
	if math.IsNaN(costPer1K) || math.IsInf(costPer1K, 0) || costPer1K < 0 {
		return nil, fmt.Errorf("%w: invalid cost_per_1k_tokens", ErrBudgetStorage)
	}
	if now.IsZero() {
		now = s.nowTime()
	} else {
		now = now.UTC()
	}
	if reservationTTL <= 0 {
		reservationTTL = defaultReservationTTL
	}
	window := policy.RateWindowDuration()

	for range maxBudgetCASAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, found, rerr := s.rawGet(ctx, key)
		if rerr != nil {
			return nil, rerr
		}
		rec := BudgetRecord{SchemaVersion: BudgetSchemaVersion, ChatID: normalized}
		if found {
			decoded, derr := s.decode(normalized, raw)
			if derr != nil {
				return nil, derr
			}
			rec = decoded
		}
		// 释放过期未结算预留（进程崩溃/长时间挂起后的恢复）。
		for pendingID, pending := range rec.Pending {
			if !pending.ExpiresAt.IsZero() && !now.Before(pending.ExpiresAt) {
				rec.TokensUsed -= pending.Tokens
				rec.CostUsed -= pending.Cost
				delete(rec.Pending, pendingID)
			}
		}
		if rec.TokensUsed < 0 {
			rec.TokensUsed = 0
		}
		if rec.CostUsed < 0 {
			rec.CostUsed = 0
		}
		if hasRateLimit {
			if rec.WindowStart.IsZero() || now.Before(rec.WindowStart) || now.Sub(rec.WindowStart) >= window {
				rec.WindowStart = now
				rec.WindowCount = 0
			}
			if rec.WindowCount >= policy.RateLimit {
				retryAfter := window - now.Sub(rec.WindowStart)
				if retryAfter <= 0 {
					retryAfter = window
				}
				return nil, &RateLimitError{Limit: policy.RateLimit, Window: window, RetryAfter: retryAfter}
			}
		}

		completionReserve := max(int64(maxTokens), 0)
		capped := false
		if hasTokenBudget {
			remaining := policy.BudgetTokens - rec.TokensUsed
			if remaining <= 0 {
				return nil, &BudgetExceededError{Resource: "tokens", Limit: float64(policy.BudgetTokens), Used: float64(rec.TokensUsed), Requested: float64(promptTokens)}
			}
			maxByRemaining := remaining - promptTokens
			if maxByRemaining < 1 {
				return nil, &BudgetExceededError{Resource: "tokens", Limit: float64(policy.BudgetTokens), Used: float64(rec.TokensUsed), Requested: float64(promptTokens + 1)}
			}
			if completionReserve <= 0 || completionReserve > maxByRemaining {
				completionReserve = maxByRemaining
				capped = true
			}
		}
		if hasCostBudget {
			if costPer1K <= 0 {
				return nil, &BudgetExceededError{Resource: "cost", Limit: policy.BudgetCost, Used: rec.CostUsed, Requested: 0}
			}
			remainingCost := policy.BudgetCost - rec.CostUsed
			if remainingCost <= 0 {
				return nil, &BudgetExceededError{Resource: "cost", Limit: policy.BudgetCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens, costPer1K)}
			}
			totalTokensByCost := int64(math.Floor((remainingCost/costPer1K)*1000.0 + 1e-9))
			maxByCost := totalTokensByCost - promptTokens
			if maxByCost < 1 {
				return nil, &BudgetExceededError{Resource: "cost", Limit: policy.BudgetCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens+1, costPer1K)}
			}
			if completionReserve <= 0 || completionReserve > maxByCost {
				completionReserve = maxByCost
				capped = true
			}
			for completionReserve > 0 && costForTokens(promptTokens+completionReserve, costPer1K) > remainingCost+1e-9 {
				completionReserve--
			}
			if completionReserve < 1 {
				return nil, &BudgetExceededError{Resource: "cost", Limit: policy.BudgetCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens+1, costPer1K)}
			}
		}

		tracked := hasTokenBudget || hasCostBudget
		reserveTokens := int64(0)
		reserveCost := float64(0)
		maxTokensOut := maxTokens
		if tracked {
			reserveTokens = promptTokens + completionReserve
			reserveCost = costForTokens(reserveTokens, costPer1K)
			if capped || maxTokens <= 0 {
				maxTokensOut = int(completionReserve)
			}
			if rec.Pending == nil {
				rec.Pending = make(map[string]pendingBudgetReservation)
			}
			if len(rec.Pending) >= maxPendingBudgetReservations {
				return nil, ErrBudgetBusy
			}
			if _, exists := rec.Pending[id]; exists {
				return nil, fmt.Errorf("%w: duplicate reservation id", ErrBudgetBusy)
			}
			rec.Pending[id] = pendingBudgetReservation{
				Tokens:    reserveTokens,
				Cost:      reserveCost,
				ExpiresAt: now.Add(reservationTTL),
			}
			rec.TokensUsed += reserveTokens
			rec.CostUsed += reserveCost
		} else {
			maxTokensOut = maxTokens
		}
		if hasRateLimit {
			rec.WindowCount++
		}
		rec.SchemaVersion = BudgetSchemaVersion
		rec.ChatID = normalized
		rec.Revision++
		rec.UpdatedAt = now
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return nil, fmt.Errorf("%w: encode failed", ErrBudgetStorage)
		}
		if len(encoded) > budgetRecordMaxBytes {
			return nil, fmt.Errorf("%w: record too large", ErrBudgetStorage)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, key, old, encoded)
		if cerr != nil {
			return nil, storageError(ErrBudgetStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		return &BudgetReservation{
			ID:             id,
			ChatID:         normalized,
			TokensReserved: reserveTokens,
			CostReserved:   reserveCost,
			MaxTokens:      maxTokensOut,
			store:          s,
			tracked:        tracked,
		}, nil
	}
	return nil, ErrBudgetConflict
}

// Settle 幂等结算预留：用实际 token/费用替换预留额；超过预留时按预留额封顶并
// 标记 Overrun（调用方据此拒绝超限结果）。失败/取消传 0,0 即全额退款。
func (r *BudgetReservation) Settle(ctx context.Context, actualTokens int64, actualCost float64) (BudgetSettlement, error) {
	if r == nil || r.store == nil || r.noop || !r.tracked {
		if r != nil {
			r.mu.Lock()
			r.settled = true
			r.mu.Unlock()
		}
		return BudgetSettlement{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return r.result, nil
	}
	if actualTokens < 0 {
		actualTokens = 0
	}
	if actualCost < 0 {
		actualCost = 0
	}
	chargedTokens := actualTokens
	chargedCost := actualCost
	overrun := false
	if chargedTokens > r.TokensReserved {
		chargedTokens = r.TokensReserved
		overrun = true
	}
	if chargedCost > r.CostReserved+1e-9 {
		chargedCost = r.CostReserved
		overrun = true
	}
	store := r.store
	key, normalized, err := store.key(r.ChatID)
	if err != nil {
		return BudgetSettlement{}, err
	}
	for range maxBudgetCASAttempts {
		if err := ctx.Err(); err != nil {
			return BudgetSettlement{}, err
		}
		raw, found, rerr := store.rawGet(ctx, key)
		if rerr != nil {
			return BudgetSettlement{}, rerr
		}
		if !found {
			// 管理重置/清理已移除记录：视为已结算且不重复退款。
			r.settled = true
			r.result = BudgetSettlement{ChargedTokens: chargedTokens, ChargedCost: chargedCost, Overrun: overrun}
			return r.result, nil
		}
		rec, derr := store.decode(normalized, raw)
		if derr != nil {
			return BudgetSettlement{}, derr
		}
		pending, exists := rec.Pending[r.ID]
		if !exists {
			// 预留可能已被过期清理/后续预留释放；仍按实际用量补记，不能丢失已发生的
			// 用量（Settle/Release 幂等由 r.settled 保障）。
			rec.TokensUsed += chargedTokens
			rec.CostUsed += chargedCost
			if rec.TokensUsed < 0 {
				rec.TokensUsed = 0
			}
			if rec.CostUsed < 0 {
				rec.CostUsed = 0
			}
			rec.Revision++
			rec.UpdatedAt = store.nowTime()
			encoded, merr := jsonx.Marshal(rec)
			if merr != nil {
				return BudgetSettlement{}, fmt.Errorf("%w: encode failed", ErrBudgetStorage)
			}
			ok, cerr := store.store.CAS(ctx, store.namespace, key, state.CloneValue(raw), encoded)
			if cerr != nil {
				return BudgetSettlement{}, storageError(ErrBudgetStorage, cerr)
			}
			if !ok {
				runtime.Gosched()
				continue
			}
			r.settled = true
			r.result = BudgetSettlement{
				ChargedTokens: chargedTokens,
				ChargedCost:   chargedCost,
				Overrun:       overrun,
				Recovered:     true,
				Snapshot:      rec.snapshot(normalized),
			}
			return r.result, nil
		}
		delete(rec.Pending, r.ID)
		rec.TokensUsed = rec.TokensUsed - pending.Tokens + chargedTokens
		rec.CostUsed = rec.CostUsed - pending.Cost + chargedCost
		if rec.TokensUsed < 0 {
			rec.TokensUsed = 0
		}
		if rec.CostUsed < 0 {
			rec.CostUsed = 0
		}
		rec.Revision++
		rec.UpdatedAt = store.nowTime()
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return BudgetSettlement{}, fmt.Errorf("%w: encode failed", ErrBudgetStorage)
		}
		ok, cerr := store.store.CAS(ctx, store.namespace, key, state.CloneValue(raw), encoded)
		if cerr != nil {
			return BudgetSettlement{}, storageError(ErrBudgetStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		r.settled = true
		r.result = BudgetSettlement{
			ChargedTokens: chargedTokens,
			ChargedCost:   chargedCost,
			Overrun:       overrun,
			Snapshot:      rec.snapshot(normalized),
		}
		return r.result, nil
	}
	return BudgetSettlement{}, ErrBudgetConflict
}

// Release 全额退还预留（失败/取消路径）。
func (r *BudgetReservation) Release(ctx context.Context) (BudgetSettlement, error) {
	return r.Settle(ctx, 0, 0)
}

// Renew 在活跃多轮/重试请求继续执行前延长预留过期时间，避免保留清理把仍在
// 使用的预留当作崩溃残留释放；预留已被释放/清理时返回 ErrBudgetReservationExpired。
func (r *BudgetReservation) Renew(ctx context.Context, ttl time.Duration) error {
	if r == nil || r.store == nil || r.noop || !r.tracked {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultReservationTTL
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return ErrBudgetReservationExpired
	}
	store := r.store
	key, normalized, err := store.key(r.ChatID)
	if err != nil {
		return err
	}
	for range maxBudgetCASAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, found, rerr := store.rawGet(ctx, key)
		if rerr != nil {
			return rerr
		}
		if !found {
			return ErrBudgetReservationExpired
		}
		rec, derr := store.decode(normalized, raw)
		if derr != nil {
			return derr
		}
		pending, exists := rec.Pending[r.ID]
		if !exists {
			return ErrBudgetReservationExpired
		}
		now := store.nowTime()
		pending.ExpiresAt = now.Add(ttl)
		rec.Pending[r.ID] = pending
		rec.Revision++
		rec.UpdatedAt = now
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return fmt.Errorf("%w: encode failed", ErrBudgetStorage)
		}
		if len(encoded) > budgetRecordMaxBytes {
			return fmt.Errorf("%w: record too large", ErrBudgetStorage)
		}
		ok, cerr := store.store.CAS(ctx, store.namespace, key, state.CloneValue(raw), encoded)
		if cerr != nil {
			return storageError(ErrBudgetStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		return nil
	}
	return ErrBudgetConflict
}

// Snapshot 读取某会话的预算/限速状态；无记录返回零值快照。
func (s *BudgetStore) Snapshot(ctx context.Context, chatID string) (BudgetSnapshot, error) {
	if s == nil {
		return BudgetSnapshot{}, nil
	}
	key, normalized, err := s.key(chatID)
	if err != nil {
		return BudgetSnapshot{}, err
	}
	raw, found, rerr := s.rawGet(ctx, key)
	if rerr != nil {
		return BudgetSnapshot{}, rerr
	}
	if !found {
		return BudgetSnapshot{ChatID: normalized}, nil
	}
	rec, derr := s.decode(normalized, raw)
	if derr != nil {
		return BudgetSnapshot{}, derr
	}
	return rec.snapshot(normalized), nil
}

// Reset 删除会话预算/限速记录（管理员重置用量/损坏恢复）。
func (s *BudgetStore) Reset(ctx context.Context, chatID string) (bool, error) {
	if s == nil {
		return false, errors.New("ai: budget store is nil")
	}
	key, _, err := s.key(chatID)
	if err != nil {
		return false, err
	}
	for range maxBudgetCASAttempts {
		raw, found, rerr := s.rawGet(ctx, key)
		if rerr != nil {
			return false, rerr
		}
		if !found {
			return false, nil
		}
		ok, derr := state.DeleteIf(ctx, s.store, s.namespace, key, raw)
		if derr != nil {
			return false, storageError(ErrBudgetStorage, derr)
		}
		if ok {
			return true, nil
		}
		runtime.Gosched()
	}
	return false, ErrBudgetConflict
}

// BudgetCleanupStats 报告预算保留清理结果。
type BudgetCleanupStats struct {
	Scanned         int
	Deleted         int
	CorruptDeleted  int
	ReleasedPending int
	More            bool
}

// Cleanup 释放过期待结算预留并删除超过保留期的预算/限速记录。
func (s *BudgetStore) Cleanup(ctx context.Context, now time.Time, retention time.Duration, maxDelete int) (BudgetCleanupStats, error) {
	if s == nil {
		return BudgetCleanupStats{}, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return BudgetCleanupStats{}, storageError(ErrBudgetStorage, err)
	}
	now = now.UTC()
	cutoff := now.Add(-retention)
	out := BudgetCleanupStats{Scanned: len(items)}
	deleted := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		chatID := strings.TrimPrefix(item.Key, s.keyPrefix)
		chatID = strings.TrimSuffix(chatID, ":state")
		rec, derr := s.decode(chatID, item.Value)
		if derr != nil {
			if maxDelete > 0 && deleted >= maxDelete {
				out.More = true
				continue
			}
			ok, derr2 := state.DeleteIf(ctx, s.store, s.namespace, item.Key, state.CloneValue(item.Value))
			if derr2 != nil {
				return out, storageError(ErrBudgetStorage, derr2)
			}
			if ok {
				deleted++
				out.CorruptDeleted++
			}
			continue
		}
		changed := false
		released := 0
		for pendingID, pending := range rec.Pending {
			if !pending.ExpiresAt.IsZero() && !now.Before(pending.ExpiresAt) {
				rec.TokensUsed -= pending.Tokens
				rec.CostUsed -= pending.Cost
				delete(rec.Pending, pendingID)
				changed = true
				released++
			}
		}
		if rec.TokensUsed < 0 {
			rec.TokensUsed = 0
		}
		if rec.CostUsed < 0 {
			rec.CostUsed = 0
		}
		if changed {
			rec.Revision++
			rec.UpdatedAt = now
			encoded, merr := jsonx.Marshal(rec)
			if merr != nil {
				return out, fmt.Errorf("%w: encode failed", ErrBudgetStorage)
			}
			ok, cerr := s.store.CAS(ctx, s.namespace, item.Key, state.CloneValue(item.Value), encoded)
			if cerr != nil {
				return out, storageError(ErrBudgetStorage, cerr)
			}
			if !ok {
				continue
			}
			out.ReleasedPending += released
			item.Value = encoded
		}
		if retention > 0 && len(rec.Pending) == 0 && !rec.UpdatedAt.IsZero() && rec.UpdatedAt.Before(cutoff) {
			if maxDelete > 0 && deleted >= maxDelete {
				out.More = true
				continue
			}
			ok, derr2 := state.DeleteIf(ctx, s.store, s.namespace, item.Key, state.CloneValue(item.Value))
			if derr2 != nil {
				return out, storageError(ErrBudgetStorage, derr2)
			}
			if ok {
				deleted++
				out.Deleted++
			}
		}
	}
	return out, nil
}

// Erase 删除当前账号作用域内全部预算/限速记录。
func (s *BudgetStore) Erase(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return 0, storageError(ErrBudgetStorage, err)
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
			return deleted, storageError(ErrBudgetStorage, err)
		}
		deleted++
	}
	return deleted, nil
}

// Stats 汇总预算记录数量与损坏数量。
func (s *BudgetStore) Stats(ctx context.Context) (count, corrupt int, err error) {
	if s == nil {
		return 0, 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, s.keyPrefix, 0)
	if err != nil {
		return 0, 0, storageError(ErrBudgetStorage, err)
	}
	for _, item := range items {
		chatID := strings.TrimPrefix(item.Key, s.keyPrefix)
		chatID = strings.TrimSuffix(chatID, ":state")
		if _, derr := s.decode(chatID, item.Value); derr != nil {
			corrupt++
			continue
		}
		count++
	}
	return count, corrupt, nil
}
