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
	// 账号级配额命名空间与 schema 版本（#584）。
	AccountQuotaNamespace      = "ai.quota"
	AccountQuotaSchemaVersion  = 1
	AccountQuotaPolicyVersion  = 1
	accountQuotaUsageKey       = "account:state"
	accountQuotaPolicyKey      = "account:policy"
	accountQuotaKeyPrefix      = "account:"
	maxAccountQuotaCASAttempts = 512
	accountQuotaRecordMaxBytes = 512 << 10
	accountQuotaPolicyMaxBytes = 64 << 10
	maxAccountQuotaPending     = 256
	defaultAccountQuotaWindow  = "day"
	maxAccountQuotaWindow      = 366 * 24 * time.Hour
	maxAccountQuotaTokens      = maxSessionBudgetTokens
	maxAccountQuotaCost        = maxSessionBudgetCost
	maxAccountQuotaRequests    = int64(1_000_000_000)
	maxAccountQuotaToolCalls   = int64(1_000_000_000)
	defaultAccountQuotaResTTL  = 5 * time.Minute
	accountQuotaScopeName      = "account"
)

var (
	// ErrAccountQuotaStorage 表示账号配额状态存储不可用。
	ErrAccountQuotaStorage = errors.New("ai: account quota storage unavailable")
	// ErrAccountQuotaCorrupt 表示账号配额记录畸形。
	ErrAccountQuotaCorrupt = errors.New("ai: account quota record corrupt")
	// ErrAccountQuotaIncompatible 表示账号配额记录 schema 不兼容。
	ErrAccountQuotaIncompatible = errors.New("ai: account quota record incompatible")
	// ErrAccountQuotaConflict 表示账号配额 CAS 冲突耗尽。
	ErrAccountQuotaConflict = errors.New("ai: account quota update conflict")
	// ErrAccountQuotaExceeded 表示账号配额不足。
	ErrAccountQuotaExceeded = errors.New("ai: account quota exceeded")
	// ErrAccountQuotaBusy 表示账号配额并发预留过多。
	ErrAccountQuotaBusy = errors.New("ai: too many concurrent account quota reservations")
	// ErrAccountQuotaReservationExpired 表示预留已过期/被重置。
	ErrAccountQuotaReservationExpired = errors.New("ai: account quota reservation expired")
	// ErrInvalidAccountQuota 表示账号配额策略字段非法。
	ErrInvalidAccountQuota = errors.New("ai: invalid account quota policy")
)

// AccountQuotaPolicy 是账号级配额策略；配置提供默认值，管理员可通过 /ai quota
// 持久化账号覆盖（account:policy）。
type AccountQuotaPolicy struct {
	SchemaVersion int       `json:"schema_version"`
	Enabled       bool      `json:"enabled"`
	Window        string    `json:"window,omitempty"`
	MaxTokens     int64     `json:"max_tokens,omitempty"`
	MaxCost       float64   `json:"max_cost,omitempty"`
	MaxRequests   int64     `json:"max_requests,omitempty"`
	MaxToolCalls  int64     `json:"max_tool_calls,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitzero"`
	UpdatedBy     string    `json:"updated_by,omitempty"`
}

// normalizeAccountQuotaWindow 归一化窗口：hour|day|month（UTC 日历窗口）或 (0, 366d] 固定时长。
func normalizeAccountQuotaWindow(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		value = defaultAccountQuotaWindow
	}
	switch value {
	case "hour", "day", "month":
		return value, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 || d > maxAccountQuotaWindow {
		return "", fmt.Errorf("window must be hour|day|month or a duration in (0, %s]", maxAccountQuotaWindow)
	}
	return d.String(), nil
}

// Normalize 归一化并校验策略字段。
func (p *AccountQuotaPolicy) Normalize() error {
	if p == nil {
		return fmt.Errorf("%w: nil policy", ErrInvalidAccountQuota)
	}
	window, err := normalizeAccountQuotaWindow(p.Window)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAccountQuota, err)
	}
	p.Window = window
	if p.MaxTokens < 0 || p.MaxTokens > maxAccountQuotaTokens {
		return fmt.Errorf("%w: max_tokens must be in [0, %d]", ErrInvalidAccountQuota, int64(maxAccountQuotaTokens))
	}
	if math.IsNaN(p.MaxCost) || math.IsInf(p.MaxCost, 0) || p.MaxCost < 0 || p.MaxCost > maxAccountQuotaCost {
		return fmt.Errorf("%w: max_cost must be finite and in [0, %v]", ErrInvalidAccountQuota, maxAccountQuotaCost)
	}
	if p.MaxRequests < 0 || p.MaxRequests > maxAccountQuotaRequests {
		return fmt.Errorf("%w: max_requests must be in [0, %d]", ErrInvalidAccountQuota, maxAccountQuotaRequests)
	}
	if p.MaxToolCalls < 0 || p.MaxToolCalls > maxAccountQuotaToolCalls {
		return fmt.Errorf("%w: max_tool_calls must be in [0, %d]", ErrInvalidAccountQuota, maxAccountQuotaToolCalls)
	}
	p.UpdatedBy = strings.TrimSpace(p.UpdatedBy)
	if len([]rune(p.UpdatedBy)) > 128 {
		p.UpdatedBy = string([]rune(p.UpdatedBy)[:128])
	}
	if p.Enabled && p.MaxTokens == 0 && p.MaxCost == 0 && p.MaxRequests == 0 && p.MaxToolCalls == 0 {
		return fmt.Errorf("%w: enabled account quota requires at least one limit > 0", ErrInvalidAccountQuota)
	}
	p.SchemaVersion = AccountQuotaPolicyVersion
	return nil
}

// Validate 校验副本而不修改原值。
func (p AccountQuotaPolicy) Validate() error {
	clone := p
	return clone.Normalize()
}

// WindowStart 计算给定时间所属窗口起点；固定时长窗口使用调用方提供的锚点。
func (p AccountQuotaPolicy) windowStart(now time.Time, anchor time.Time, hasAnchor bool) (start time.Time, end time.Time, fixed bool, err error) {
	now = now.UTC()
	window, werr := normalizeAccountQuotaWindow(p.Window)
	if werr != nil {
		return time.Time{}, time.Time{}, false, fmt.Errorf("%w: %v", ErrInvalidAccountQuota, werr)
	}
	switch window {
	case "hour":
		start = now.Truncate(time.Hour)
		return start, start.Add(time.Hour), false, nil
	case "day":
		y, m, d := now.Date()
		start = time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 0, 1), false, nil
	case "month":
		y, m, _ := now.Date()
		start = time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0), false, nil
	default:
		d, _ := time.ParseDuration(window)
		if hasAnchor && !anchor.IsZero() && !now.Before(anchor) && now.Sub(anchor) < d {
			start = anchor.UTC()
		} else {
			start = now
		}
		return start, start.Add(d), true, nil
	}
}

// AccountQuotaExceededError 描述账号配额不足的明确原因。
type AccountQuotaExceededError struct {
	Resource  string // tokens | cost | requests | tool_calls
	Limit     float64
	Used      float64
	Requested float64
}

func (e *AccountQuotaExceededError) Error() string {
	if e == nil {
		return ErrAccountQuotaExceeded.Error()
	}
	return fmt.Sprintf("ai: account quota exceeded (%s used %.4f + requested %.4f > limit %.4f)", e.Resource, e.Used, e.Requested, e.Limit)
}

// Unwrap 使 errors.Is(err, ErrAccountQuotaExceeded) 生效。
func (e *AccountQuotaExceededError) Unwrap() error { return ErrAccountQuotaExceeded }

type pendingAccountQuotaReservation struct {
	Tokens    int64     `json:"tokens,omitempty"`
	Cost      float64   `json:"cost,omitempty"`
	Requests  int64     `json:"requests,omitempty"`
	ToolCalls int64     `json:"tool_calls,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// AccountQuotaRecord 是账号级单条 usage 记录（命名空间 ai.quota，key account:state）。
type AccountQuotaRecord struct {
	SchemaVersion int                                       `json:"schema_version"`
	Scope         string                                    `json:"scope,omitempty"`
	Revision      uint64                                    `json:"revision"`
	Epoch         uint64                                    `json:"epoch,omitempty"`
	Window        string                                    `json:"window,omitempty"`
	WindowStart   time.Time                                 `json:"window_start,omitzero"`
	TokensUsed    int64                                     `json:"tokens_used,omitempty"`
	CostUsed      float64                                   `json:"cost_used,omitempty"`
	RequestsUsed  int64                                     `json:"requests_used,omitempty"`
	ToolCallsUsed int64                                     `json:"tool_calls_used,omitempty"`
	Pending       map[string]pendingAccountQuotaReservation `json:"pending,omitempty"`
	UpdatedAt     time.Time                                 `json:"updated_at,omitzero"`
}

// AccountQuotaUsage 是账号配额的只读用量快照。
type AccountQuotaUsage struct {
	Window        string
	WindowStart   time.Time
	TokensUsed    int64
	CostUsed      float64
	RequestsUsed  int64
	ToolCallsUsed int64
	PendingCount  int
	UpdatedAt     time.Time
}

// AccountQuotaStatus 包含生效策略、策略来源与用量。
type AccountQuotaStatus struct {
	Policy       AccountQuotaPolicy
	PolicySource string // config | override
	Usage        AccountQuotaUsage
}

// AccountQuotaSettlement 是一次预留结算结果。
type AccountQuotaSettlement struct {
	ChargedTokens int64
	ChargedCost   float64
	Overrun       bool
	Recovered     bool
	WindowReset   bool
	Snapshot      AccountQuotaUsage
}

// AccountQuotaCleanupStats 汇总清理结果。
type AccountQuotaCleanupStats struct {
	Scanned         int
	ReleasedPending int
	CorruptDeleted  int
	Deleted         int
	More            bool
}

// AccountQuotaStoreConfig 配置账号配额存储。
type AccountQuotaStoreConfig struct {
	Namespace string
	Now       func() time.Time
}

// AccountQuotaStore 在注入的 state.Store（账号作用域）上实现账号级配额单记录 CAS。
type AccountQuotaStore struct {
	store     state.Store
	namespace string
	defaults  AccountQuotaPolicy
	now       func() time.Time
}

// NewAccountQuotaStore 创建账号配额存储；defaults 非法时返回错误。
func NewAccountQuotaStore(store state.Store, defaults AccountQuotaPolicy, cfg AccountQuotaStoreConfig) (*AccountQuotaStore, error) {
	if store == nil {
		return nil, errors.New("ai: account quota store is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = AccountQuotaNamespace
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := defaults.Normalize(); err != nil {
		return nil, err
	}
	defaults.SchemaVersion = AccountQuotaPolicyVersion
	return &AccountQuotaStore{
		store:     store,
		namespace: cfg.Namespace,
		defaults:  defaults,
		now:       cfg.Now,
	}, nil
}

func (s *AccountQuotaStore) nowTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *AccountQuotaStore) rawGet(ctx context.Context, key string) ([]byte, bool, error) {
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
	return nil, false, storageError(ErrAccountQuotaStorage, err)
}

func decodeAccountQuotaPolicy(raw []byte) (AccountQuotaPolicy, error) {
	if len(raw) == 0 {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: empty policy", ErrAccountQuotaCorrupt)
	}
	if len(raw) > accountQuotaPolicyMaxBytes {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: policy too large", ErrAccountQuotaIncompatible)
	}
	var policy AccountQuotaPolicy
	if err := jsonx.Unmarshal(raw, &policy); err != nil {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: invalid json", ErrAccountQuotaCorrupt)
	}
	if policy.SchemaVersion != AccountQuotaPolicyVersion {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: schema version %d", ErrAccountQuotaIncompatible, policy.SchemaVersion)
	}
	if err := policy.Normalize(); err != nil {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: %v", ErrAccountQuotaCorrupt, err)
	}
	return policy, nil
}

func decodeAccountQuotaRecord(raw []byte) (AccountQuotaRecord, error) {
	if len(raw) == 0 {
		return AccountQuotaRecord{}, fmt.Errorf("%w: empty record", ErrAccountQuotaCorrupt)
	}
	if len(raw) > accountQuotaRecordMaxBytes {
		return AccountQuotaRecord{}, fmt.Errorf("%w: record too large", ErrAccountQuotaIncompatible)
	}
	var rec AccountQuotaRecord
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return AccountQuotaRecord{}, fmt.Errorf("%w: invalid json", ErrAccountQuotaCorrupt)
	}
	if rec.SchemaVersion != AccountQuotaSchemaVersion {
		return AccountQuotaRecord{}, fmt.Errorf("%w: schema version %d", ErrAccountQuotaIncompatible, rec.SchemaVersion)
	}
	if rec.Scope != accountQuotaScopeName {
		return AccountQuotaRecord{}, fmt.Errorf("%w: scope mismatch", ErrAccountQuotaCorrupt)
	}
	if rec.Epoch == 0 {
		return AccountQuotaRecord{}, fmt.Errorf("%w: missing epoch", ErrAccountQuotaCorrupt)
	}
	if _, err := normalizeAccountQuotaWindow(rec.Window); err != nil || strings.TrimSpace(rec.Window) == "" {
		return AccountQuotaRecord{}, fmt.Errorf("%w: invalid window", ErrAccountQuotaCorrupt)
	}
	if rec.TokensUsed < 0 || rec.CostUsed < 0 || math.IsNaN(rec.CostUsed) || math.IsInf(rec.CostUsed, 0) ||
		rec.RequestsUsed < 0 || rec.ToolCallsUsed < 0 {
		return AccountQuotaRecord{}, fmt.Errorf("%w: invalid usage", ErrAccountQuotaCorrupt)
	}
	for _, pending := range rec.Pending {
		if pending.Tokens < 0 || pending.Cost < 0 || math.IsNaN(pending.Cost) || math.IsInf(pending.Cost, 0) ||
			pending.Requests < 0 || pending.ToolCalls < 0 || pending.ExpiresAt.IsZero() {
			return AccountQuotaRecord{}, fmt.Errorf("%w: invalid pending reservation", ErrAccountQuotaCorrupt)
		}
	}
	return rec, nil
}

func (r AccountQuotaRecord) usage() AccountQuotaUsage {
	return AccountQuotaUsage{
		Window:        r.Window,
		WindowStart:   r.WindowStart,
		TokensUsed:    r.TokensUsed,
		CostUsed:      r.CostUsed,
		RequestsUsed:  r.RequestsUsed,
		ToolCallsUsed: r.ToolCallsUsed,
		PendingCount:  len(r.Pending),
		UpdatedAt:     r.UpdatedAt,
	}
}

func (s *AccountQuotaStore) effectivePolicy(ctx context.Context) (AccountQuotaPolicy, string, error) {
	raw, found, err := s.rawGet(ctx, accountQuotaPolicyKey)
	if err != nil {
		return AccountQuotaPolicy{}, "", err
	}
	if !found {
		policy := s.defaults
		policy.SchemaVersion = AccountQuotaPolicyVersion
		return policy, "config", nil
	}
	policy, derr := decodeAccountQuotaPolicy(raw)
	if derr != nil {
		return AccountQuotaPolicy{}, "", derr
	}
	return policy, "override", nil
}

// EffectivePolicy 返回当前生效账号配额策略与来源（config|override）。
func (s *AccountQuotaStore) EffectivePolicy(ctx context.Context) (AccountQuotaPolicy, string, error) {
	if s == nil {
		return AccountQuotaPolicy{}, "", errors.New("ai: account quota store is nil")
	}
	return s.effectivePolicy(ctx)
}

// UpdatePolicy 原子更新账号策略覆盖记录；损坏/不兼容旧记录会以配置默认值为基础修复。
func (s *AccountQuotaStore) UpdatePolicy(ctx context.Context, mutate func(*AccountQuotaPolicy) error) (AccountQuotaPolicy, error) {
	if s == nil {
		return AccountQuotaPolicy{}, errors.New("ai: account quota store is nil")
	}
	if mutate == nil {
		return AccountQuotaPolicy{}, fmt.Errorf("%w: mutate is nil", ErrInvalidAccountQuota)
	}
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return AccountQuotaPolicy{}, err
		}
		raw, found, rerr := s.rawGet(ctx, accountQuotaPolicyKey)
		if rerr != nil {
			return AccountQuotaPolicy{}, rerr
		}
		policy := s.defaults
		if found {
			decoded, derr := decodeAccountQuotaPolicy(raw)
			if derr != nil {
				if !errors.Is(derr, ErrAccountQuotaCorrupt) && !errors.Is(derr, ErrAccountQuotaIncompatible) {
					return AccountQuotaPolicy{}, derr
				}
			} else {
				policy = decoded
			}
		}
		if err := mutate(&policy); err != nil {
			return AccountQuotaPolicy{}, err
		}
		policy.SchemaVersion = AccountQuotaPolicyVersion
		if err := policy.Normalize(); err != nil {
			return AccountQuotaPolicy{}, err
		}
		policy.SchemaVersion = AccountQuotaPolicyVersion
		policy.UpdatedAt = s.nowTime()
		encoded, merr := jsonx.Marshal(policy)
		if merr != nil {
			return AccountQuotaPolicy{}, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaPolicyMaxBytes {
			return AccountQuotaPolicy{}, fmt.Errorf("%w: policy too large", ErrAccountQuotaStorage)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, accountQuotaPolicyKey, old, encoded)
		if cerr != nil {
			return AccountQuotaPolicy{}, storageError(ErrAccountQuotaStorage, cerr)
		}
		if ok {
			return policy, nil
		}
		runtime.Gosched()
	}
	return AccountQuotaPolicy{}, ErrAccountQuotaConflict
}

// ResetPolicy 删除账号策略覆盖记录，恢复配置默认策略（损坏记录也可删除）。
func (s *AccountQuotaStore) ResetPolicy(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("ai: account quota store is nil")
	}
	for range maxAccountQuotaCASAttempts {
		raw, found, rerr := s.rawGet(ctx, accountQuotaPolicyKey)
		if rerr != nil {
			return false, rerr
		}
		if !found {
			return false, nil
		}
		ok, derr := state.DeleteIf(ctx, s.store, s.namespace, accountQuotaPolicyKey, raw)
		if derr != nil {
			return false, storageError(ErrAccountQuotaStorage, derr)
		}
		if ok {
			return true, nil
		}
		runtime.Gosched()
	}
	return false, ErrAccountQuotaConflict
}

// AccountQuotaReservation 是一次账号配额 turn 预留；Settle/Release 幂等。
type AccountQuotaReservation struct {
	ID             string
	Epoch          uint64
	Window         string
	WindowStart    time.Time
	TokensReserved int64
	CostReserved   float64
	// MaxTokens 是应用账号配额裁剪后的本次请求补全 token 上限。
	MaxTokens int

	store       *AccountQuotaStore
	noop        bool
	limitTokens bool
	limitCost   bool

	mu      sync.Mutex
	settled bool
	result  AccountQuotaSettlement
}

func (r *pendingAccountQuotaReservation) subtractFrom(rec *AccountQuotaRecord) {
	rec.TokensUsed -= r.Tokens
	rec.CostUsed -= r.Cost
	rec.RequestsUsed -= r.Requests
	rec.ToolCallsUsed -= r.ToolCalls
	if rec.TokensUsed < 0 {
		rec.TokensUsed = 0
	}
	if rec.CostUsed < 0 {
		rec.CostUsed = 0
	}
	if rec.RequestsUsed < 0 {
		rec.RequestsUsed = 0
	}
	if rec.ToolCallsUsed < 0 {
		rec.ToolCallsUsed = 0
	}
}

func releaseExpiredPending(rec *AccountQuotaRecord, now time.Time) int {
	released := 0
	for id, pending := range rec.Pending {
		if !pending.ExpiresAt.IsZero() && !now.Before(pending.ExpiresAt) {
			pending.subtractFrom(rec)
			delete(rec.Pending, id)
			released++
		}
	}
	return released
}

func rollAccountQuotaWindow(rec *AccountQuotaRecord, policy AccountQuotaPolicy, now time.Time) (bool, error) {
	start, end, _, err := policy.windowStart(now, rec.WindowStart, rec.Window == policy.Window && !rec.WindowStart.IsZero())
	if err != nil {
		return false, err
	}
	expired := rec.Window != policy.Window || rec.WindowStart.IsZero() ||
		!rec.WindowStart.Equal(start) || now.Before(rec.WindowStart) || !now.Before(end)
	if !expired {
		return false, nil
	}
	rec.Epoch++
	if rec.Epoch == 0 {
		rec.Epoch = 1
	}
	rec.Window = policy.Window
	rec.WindowStart = start
	rec.TokensUsed = 0
	rec.CostUsed = 0
	rec.RequestsUsed = 0
	rec.ToolCallsUsed = 0
	rec.Pending = make(map[string]pendingAccountQuotaReservation)
	return true, nil
}

func clampCompletionTokenInt(v int64) int {
	maxInt := int(^uint(0) >> 1)
	if v > int64(maxInt) {
		return maxInt
	}
	if v < 0 {
		return 0
	}
	return int(v)
}

// Reserve 为一次账号级 AI turn 原子检查并预留 token/费用/请求额度。
// 禁用或未配置限制时返回 noop 预留且不写状态。
func (s *AccountQuotaStore) Reserve(ctx context.Context, id, provider, model string, promptTokens int64, maxTokens int, costPer1K float64, now time.Time, reservationTTL time.Duration) (*AccountQuotaReservation, error) {
	if s == nil {
		return nil, errors.New("ai: account quota store is nil")
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: reservation id is required", ErrAccountQuotaStorage)
	}
	if math.IsNaN(costPer1K) || math.IsInf(costPer1K, 0) || costPer1K < 0 {
		return nil, fmt.Errorf("%w: invalid cost_per_1k_tokens", ErrAccountQuotaStorage)
	}
	if promptTokens < 1 {
		promptTokens = 1
	}
	if now.IsZero() {
		now = s.nowTime()
	} else {
		now = now.UTC()
	}
	if reservationTTL <= 0 {
		reservationTTL = defaultAccountQuotaResTTL
	}
	policy, _, err := s.effectivePolicy(ctx)
	if err != nil {
		return nil, err
	}
	if !policy.Enabled {
		return &AccountQuotaReservation{ID: id, MaxTokens: maxTokens, store: s, noop: true}, nil
	}
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, found, rerr := s.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return nil, rerr
		}
		rec := AccountQuotaRecord{SchemaVersion: AccountQuotaSchemaVersion, Scope: accountQuotaScopeName, Epoch: 1, Pending: make(map[string]pendingAccountQuotaReservation)}
		if found {
			decoded, derr := decodeAccountQuotaRecord(raw)
			if derr != nil {
				return nil, derr
			}
			rec = decoded
		}
		if _, rerr := rollAccountQuotaWindow(&rec, policy, now); rerr != nil {
			return nil, rerr
		}
		releaseExpiredPending(&rec, now)

		if policy.MaxRequests > 0 && rec.RequestsUsed+1 > policy.MaxRequests {
			return nil, &AccountQuotaExceededError{Resource: "requests", Limit: float64(policy.MaxRequests), Used: float64(rec.RequestsUsed), Requested: 1}
		}

		completionReserve := int64(max(maxTokens, 0))
		capped := false
		if policy.MaxTokens > 0 {
			remaining := policy.MaxTokens - rec.TokensUsed
			if remaining <= 0 {
				return nil, &AccountQuotaExceededError{Resource: "tokens", Limit: float64(policy.MaxTokens), Used: float64(rec.TokensUsed), Requested: float64(promptTokens)}
			}
			maxByRemaining := remaining - promptTokens
			if maxByRemaining < 1 {
				return nil, &AccountQuotaExceededError{Resource: "tokens", Limit: float64(policy.MaxTokens), Used: float64(rec.TokensUsed), Requested: float64(promptTokens + 1)}
			}
			if completionReserve <= 0 || completionReserve > maxByRemaining {
				completionReserve = maxByRemaining
				capped = true
			}
		}
		if policy.MaxCost > 0 {
			if costPer1K <= 0 {
				return nil, &AccountQuotaExceededError{Resource: "cost", Limit: policy.MaxCost, Used: rec.CostUsed, Requested: 0}
			}
			remainingCost := policy.MaxCost - rec.CostUsed
			if remainingCost <= 0 {
				return nil, &AccountQuotaExceededError{Resource: "cost", Limit: policy.MaxCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens, costPer1K)}
			}
			totalTokensByCost := int64(math.Floor((remainingCost/costPer1K)*1000.0 + 1e-9))
			maxByCost := totalTokensByCost - promptTokens
			if maxByCost < 1 {
				return nil, &AccountQuotaExceededError{Resource: "cost", Limit: policy.MaxCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens+1, costPer1K)}
			}
			if completionReserve <= 0 || completionReserve > maxByCost {
				completionReserve = maxByCost
				capped = true
			}
			for completionReserve > 0 && costForTokens(promptTokens+completionReserve, costPer1K) > remainingCost+1e-9 {
				completionReserve--
			}
			if completionReserve < 1 {
				return nil, &AccountQuotaExceededError{Resource: "cost", Limit: policy.MaxCost, Used: rec.CostUsed, Requested: costForTokens(promptTokens+1, costPer1K)}
			}
		}

		reserveTokens := promptTokens + completionReserve
		reserveCost := costForTokens(reserveTokens, costPer1K)
		maxTokensOut := maxTokens
		if policy.MaxTokens > 0 || policy.MaxCost > 0 {
			if capped || maxTokens <= 0 {
				maxTokensOut = clampCompletionTokenInt(completionReserve)
			}
		}
		if rec.Pending == nil {
			rec.Pending = make(map[string]pendingAccountQuotaReservation)
		}
		if len(rec.Pending) >= maxAccountQuotaPending {
			return nil, ErrAccountQuotaBusy
		}
		if _, exists := rec.Pending[id]; exists {
			return nil, fmt.Errorf("%w: duplicate reservation id", ErrAccountQuotaBusy)
		}
		rec.Pending[id] = pendingAccountQuotaReservation{
			Tokens:    reserveTokens,
			Cost:      reserveCost,
			Requests:  1,
			ExpiresAt: now.Add(reservationTTL),
		}
		rec.TokensUsed += reserveTokens
		rec.CostUsed += reserveCost
		rec.RequestsUsed++
		rec.Revision++
		rec.UpdatedAt = now
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return nil, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaRecordMaxBytes {
			return nil, fmt.Errorf("%w: record too large", ErrAccountQuotaStorage)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, accountQuotaUsageKey, old, encoded)
		if cerr != nil {
			return nil, storageError(ErrAccountQuotaStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		return &AccountQuotaReservation{
			ID:             id,
			Epoch:          rec.Epoch,
			Window:         rec.Window,
			WindowStart:    rec.WindowStart,
			TokensReserved: reserveTokens,
			CostReserved:   reserveCost,
			MaxTokens:      maxTokensOut,
			store:          s,
			limitTokens:    policy.MaxTokens > 0,
			limitCost:      policy.MaxCost > 0,
		}, nil
	}
	return nil, ErrAccountQuotaConflict
}

func (s *AccountQuotaStore) recordObsolete(rec AccountQuotaRecord, r *AccountQuotaReservation) bool {
	return rec.Epoch != r.Epoch || rec.Window != r.Window || !rec.WindowStart.Equal(r.WindowStart)
}

// Settle 幂等结算 turn 预留：按实际用量替换预留；仅当存在对应限制且实际超出预留时
// 封顶并标记 Overrun。记录已重置/窗口已推进时不计入新窗口（WindowReset）。
func (r *AccountQuotaReservation) Settle(ctx context.Context, actualTokens int64, actualCost float64) (AccountQuotaSettlement, error) {
	if r == nil || r.store == nil || r.noop {
		if r != nil {
			r.mu.Lock()
			r.settled = true
			r.mu.Unlock()
		}
		return AccountQuotaSettlement{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return r.result, nil
	}
	if actualTokens < 0 {
		actualTokens = 0
	}
	if math.IsNaN(actualCost) || math.IsInf(actualCost, 0) || actualCost < 0 {
		actualCost = 0
	}
	chargedTokens := actualTokens
	chargedCost := actualCost
	overrun := false
	if r.limitTokens && chargedTokens > r.TokensReserved {
		chargedTokens = r.TokensReserved
		overrun = true
	}
	if r.limitCost && chargedCost > r.CostReserved+1e-9 {
		chargedCost = r.CostReserved
		overrun = true
	}
	store := r.store
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return AccountQuotaSettlement{}, err
		}
		raw, found, rerr := store.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return AccountQuotaSettlement{}, rerr
		}
		if !found {
			r.settled = true
			r.result = AccountQuotaSettlement{Recovered: true, WindowReset: true}
			return r.result, nil
		}
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			return AccountQuotaSettlement{}, derr
		}
		if store.recordObsolete(rec, r) {
			r.settled = true
			r.result = AccountQuotaSettlement{Recovered: true, WindowReset: true, Snapshot: rec.usage()}
			return r.result, nil
		}
		pending, exists := rec.Pending[r.ID]
		if exists {
			delete(rec.Pending, r.ID)
			rec.TokensUsed -= pending.Tokens
			rec.CostUsed -= pending.Cost
			rec.RequestsUsed -= pending.Requests
			rec.ToolCallsUsed -= pending.ToolCalls
			rec.TokensUsed += chargedTokens
			rec.CostUsed += chargedCost
			rec.RequestsUsed += pending.Requests
		} else {
			rec.TokensUsed += chargedTokens
			rec.CostUsed += chargedCost
			rec.RequestsUsed++
		}
		if rec.TokensUsed < 0 {
			rec.TokensUsed = 0
		}
		if rec.CostUsed < 0 {
			rec.CostUsed = 0
		}
		if rec.RequestsUsed < 0 {
			rec.RequestsUsed = 0
		}
		if rec.ToolCallsUsed < 0 {
			rec.ToolCallsUsed = 0
		}
		rec.Revision++
		rec.UpdatedAt = store.nowTime()
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return AccountQuotaSettlement{}, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaRecordMaxBytes {
			return AccountQuotaSettlement{}, fmt.Errorf("%w: record too large", ErrAccountQuotaStorage)
		}
		ok, cerr := store.store.CAS(ctx, store.namespace, accountQuotaUsageKey, state.CloneValue(raw), encoded)
		if cerr != nil {
			return AccountQuotaSettlement{}, storageError(ErrAccountQuotaStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		r.settled = true
		r.result = AccountQuotaSettlement{
			ChargedTokens: chargedTokens,
			ChargedCost:   chargedCost,
			Overrun:       overrun,
			Recovered:     !exists,
			Snapshot:      rec.usage(),
		}
		return r.result, nil
	}
	return AccountQuotaSettlement{}, ErrAccountQuotaConflict
}

// Release 全额退还预留（失败/取消路径，幂等）。
func (r *AccountQuotaReservation) Release(ctx context.Context) (AccountQuotaSettlement, error) {
	if r == nil || r.store == nil || r.noop {
		if r != nil {
			r.mu.Lock()
			r.settled = true
			r.mu.Unlock()
		}
		return AccountQuotaSettlement{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return r.result, nil
	}
	store := r.store
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return AccountQuotaSettlement{}, err
		}
		raw, found, rerr := store.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return AccountQuotaSettlement{}, rerr
		}
		if !found {
			r.settled = true
			r.result = AccountQuotaSettlement{Recovered: true, WindowReset: true}
			return r.result, nil
		}
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			return AccountQuotaSettlement{}, derr
		}
		if store.recordObsolete(rec, r) {
			r.settled = true
			r.result = AccountQuotaSettlement{Recovered: true, WindowReset: true, Snapshot: rec.usage()}
			return r.result, nil
		}
		pending, exists := rec.Pending[r.ID]
		if exists {
			delete(rec.Pending, r.ID)
			pending.subtractFrom(&rec)
			rec.Revision++
			rec.UpdatedAt = store.nowTime()
			encoded, merr := jsonx.Marshal(rec)
			if merr != nil {
				return AccountQuotaSettlement{}, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
			}
			ok, cerr := store.store.CAS(ctx, store.namespace, accountQuotaUsageKey, state.CloneValue(raw), encoded)
			if cerr != nil {
				return AccountQuotaSettlement{}, storageError(ErrAccountQuotaStorage, cerr)
			}
			if !ok {
				runtime.Gosched()
				continue
			}
			r.settled = true
			r.result = AccountQuotaSettlement{Recovered: false, Snapshot: rec.usage()}
			return r.result, nil
		}
		// 已过期清理/无待结算预留：视为已释放，不重复退款。
		r.settled = true
		r.result = AccountQuotaSettlement{Recovered: true, Snapshot: rec.usage()}
		return r.result, nil
	}
	return AccountQuotaSettlement{}, ErrAccountQuotaConflict
}

// Renew 延长预留过期时间；已结算/已清理/窗口重置返回 ErrAccountQuotaReservationExpired。
func (r *AccountQuotaReservation) Renew(ctx context.Context, ttl time.Duration) error {
	if r == nil || r.store == nil || r.noop {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultAccountQuotaResTTL
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return ErrAccountQuotaReservationExpired
	}
	store := r.store
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, found, rerr := store.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return rerr
		}
		if !found {
			return ErrAccountQuotaReservationExpired
		}
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			return derr
		}
		if store.recordObsolete(rec, r) {
			return ErrAccountQuotaReservationExpired
		}
		pending, exists := rec.Pending[r.ID]
		if !exists {
			return ErrAccountQuotaReservationExpired
		}
		now := store.nowTime()
		pending.ExpiresAt = now.Add(ttl)
		rec.Pending[r.ID] = pending
		rec.Revision++
		rec.UpdatedAt = now
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaRecordMaxBytes {
			return fmt.Errorf("%w: record too large", ErrAccountQuotaStorage)
		}
		ok, cerr := store.store.CAS(ctx, store.namespace, accountQuotaUsageKey, state.CloneValue(raw), encoded)
		if cerr != nil {
			return storageError(ErrAccountQuotaStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		return nil
	}
	return ErrAccountQuotaConflict
}

// AccountQuotaToolReservation 是一次账号级工具调用配额预留；Settle/Release 幂等。
type AccountQuotaToolReservation struct {
	ID          string
	Epoch       uint64
	Window      string
	WindowStart time.Time

	store *AccountQuotaStore
	noop  bool

	mu      sync.Mutex
	settled bool
}

// ReserveTool 原子检查并占用一次账号工具调用额度；禁用时返回 noop 且不写状态。
func (s *AccountQuotaStore) ReserveTool(ctx context.Context, id string, now time.Time, reservationTTL time.Duration) (*AccountQuotaToolReservation, error) {
	if s == nil {
		return nil, errors.New("ai: account quota store is nil")
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: reservation id is required", ErrAccountQuotaStorage)
	}
	if now.IsZero() {
		now = s.nowTime()
	} else {
		now = now.UTC()
	}
	if reservationTTL <= 0 {
		reservationTTL = defaultAccountQuotaResTTL
	}
	policy, _, err := s.effectivePolicy(ctx)
	if err != nil {
		return nil, err
	}
	if !policy.Enabled {
		return &AccountQuotaToolReservation{ID: id, store: s, noop: true}, nil
	}
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, found, rerr := s.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return nil, rerr
		}
		rec := AccountQuotaRecord{SchemaVersion: AccountQuotaSchemaVersion, Scope: accountQuotaScopeName, Epoch: 1, Pending: make(map[string]pendingAccountQuotaReservation)}
		if found {
			decoded, derr := decodeAccountQuotaRecord(raw)
			if derr != nil {
				return nil, derr
			}
			rec = decoded
		}
		if _, rerr := rollAccountQuotaWindow(&rec, policy, now); rerr != nil {
			return nil, rerr
		}
		releaseExpiredPending(&rec, now)
		if policy.MaxToolCalls > 0 && rec.ToolCallsUsed+1 > policy.MaxToolCalls {
			return nil, &AccountQuotaExceededError{Resource: "tool_calls", Limit: float64(policy.MaxToolCalls), Used: float64(rec.ToolCallsUsed), Requested: 1}
		}
		if rec.Pending == nil {
			rec.Pending = make(map[string]pendingAccountQuotaReservation)
		}
		if len(rec.Pending) >= maxAccountQuotaPending {
			return nil, ErrAccountQuotaBusy
		}
		if _, exists := rec.Pending[id]; exists {
			return nil, fmt.Errorf("%w: duplicate reservation id", ErrAccountQuotaBusy)
		}
		rec.Pending[id] = pendingAccountQuotaReservation{ToolCalls: 1, ExpiresAt: now.Add(reservationTTL)}
		rec.ToolCallsUsed++
		rec.Revision++
		rec.UpdatedAt = now
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return nil, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaRecordMaxBytes {
			return nil, fmt.Errorf("%w: record too large", ErrAccountQuotaStorage)
		}
		var old []byte
		if found {
			old = state.CloneValue(raw)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, accountQuotaUsageKey, old, encoded)
		if cerr != nil {
			return nil, storageError(ErrAccountQuotaStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		return &AccountQuotaToolReservation{ID: id, Epoch: rec.Epoch, Window: rec.Window, WindowStart: rec.WindowStart, store: s}, nil
	}
	return nil, ErrAccountQuotaConflict
}

func (r *AccountQuotaToolReservation) obsolete(rec AccountQuotaRecord) bool {
	return rec.Epoch != r.Epoch || rec.Window != r.Window || !rec.WindowStart.Equal(r.WindowStart)
}

// Settle 幂等结算工具调用预留；used=false 时全额退还（取消/未执行）。
func (r *AccountQuotaToolReservation) Settle(ctx context.Context, used bool) error {
	if r == nil || r.store == nil || r.noop {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return nil
	}
	store := r.store
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, found, rerr := store.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return rerr
		}
		if !found {
			r.settled = true
			return nil
		}
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			return derr
		}
		if r.obsolete(rec) {
			r.settled = true
			return nil
		}
		pending, exists := rec.Pending[r.ID]
		if exists {
			delete(rec.Pending, r.ID)
			if !used {
				pending.subtractFrom(&rec)
			}
		} else if used {
			rec.ToolCallsUsed++
		}
		rec.Revision++
		rec.UpdatedAt = store.nowTime()
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		if len(encoded) > accountQuotaRecordMaxBytes {
			return fmt.Errorf("%w: record too large", ErrAccountQuotaStorage)
		}
		ok, cerr := store.store.CAS(ctx, store.namespace, accountQuotaUsageKey, state.CloneValue(raw), encoded)
		if cerr != nil {
			return storageError(ErrAccountQuotaStorage, cerr)
		}
		if !ok {
			runtime.Gosched()
			continue
		}
		r.settled = true
		return nil
	}
	return ErrAccountQuotaConflict
}

// Release 全额退还工具调用预留。
func (r *AccountQuotaToolReservation) Release(ctx context.Context) error {
	return r.Settle(ctx, false)
}

// Snapshot 返回当前生效策略与用量；不写状态。
func (s *AccountQuotaStore) Snapshot(ctx context.Context) (AccountQuotaStatus, error) {
	if s == nil {
		return AccountQuotaStatus{}, errors.New("ai: account quota store is nil")
	}
	policy, source, err := s.effectivePolicy(ctx)
	if err != nil {
		return AccountQuotaStatus{}, err
	}
	raw, found, rerr := s.rawGet(ctx, accountQuotaUsageKey)
	if rerr != nil {
		return AccountQuotaStatus{}, rerr
	}
	status := AccountQuotaStatus{Policy: policy, PolicySource: source, Usage: AccountQuotaUsage{Window: policy.Window}}
	if found {
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			return AccountQuotaStatus{}, derr
		}
		status.Usage = rec.usage()
	}
	return status, nil
}

// ResetUsage 清零账号用量并推进 Epoch，使在途旧预留不再计入；损坏记录直接删除。
func (s *AccountQuotaStore) ResetUsage(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("ai: account quota store is nil")
	}
	for range maxAccountQuotaCASAttempts {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		raw, found, rerr := s.rawGet(ctx, accountQuotaUsageKey)
		if rerr != nil {
			return false, rerr
		}
		if !found {
			return false, nil
		}
		rec, derr := decodeAccountQuotaRecord(raw)
		if derr != nil {
			if !errors.Is(derr, ErrAccountQuotaCorrupt) && !errors.Is(derr, ErrAccountQuotaIncompatible) {
				return false, derr
			}
			ok, cerr := state.DeleteIf(ctx, s.store, s.namespace, accountQuotaUsageKey, raw)
			if cerr != nil {
				return false, storageError(ErrAccountQuotaStorage, cerr)
			}
			if ok {
				return true, nil
			}
			runtime.Gosched()
			continue
		}
		if rec.TokensUsed == 0 && rec.CostUsed == 0 && rec.RequestsUsed == 0 && rec.ToolCallsUsed == 0 && len(rec.Pending) == 0 {
			return false, nil
		}
		rec.Epoch++
		if rec.Epoch == 0 {
			rec.Epoch = 1
		}
		rec.TokensUsed = 0
		rec.CostUsed = 0
		rec.RequestsUsed = 0
		rec.ToolCallsUsed = 0
		rec.Pending = nil
		rec.Revision++
		rec.UpdatedAt = s.nowTime()
		encoded, merr := jsonx.Marshal(rec)
		if merr != nil {
			return false, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
		}
		ok, cerr := s.store.CAS(ctx, s.namespace, accountQuotaUsageKey, state.CloneValue(raw), encoded)
		if cerr != nil {
			return false, storageError(ErrAccountQuotaStorage, cerr)
		}
		if ok {
			return true, nil
		}
		runtime.Gosched()
	}
	return false, ErrAccountQuotaConflict
}

// Cleanup 释放过期未结算预留并清理损坏/过期记录；单次受 maxDelete 限制。
func (s *AccountQuotaStore) Cleanup(ctx context.Context, now time.Time, retention time.Duration, maxDelete int) (AccountQuotaCleanupStats, error) {
	if s == nil {
		return AccountQuotaCleanupStats{}, nil
	}
	items, err := s.store.List(ctx, s.namespace, accountQuotaKeyPrefix, 0)
	if err != nil {
		return AccountQuotaCleanupStats{}, storageError(ErrAccountQuotaStorage, err)
	}
	now = now.UTC()
	cutoff := now.Add(-retention)
	out := AccountQuotaCleanupStats{Scanned: len(items)}
	deleted := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		switch item.Key {
		case accountQuotaPolicyKey:
			if _, derr := decodeAccountQuotaPolicy(item.Value); derr == nil {
				continue
			}
			if maxDelete > 0 && deleted >= maxDelete {
				out.More = true
				continue
			}
			ok, derr := state.DeleteIf(ctx, s.store, s.namespace, item.Key, state.CloneValue(item.Value))
			if derr != nil {
				return out, storageError(ErrAccountQuotaStorage, derr)
			}
			if ok {
				deleted++
				out.CorruptDeleted++
			}
		case accountQuotaUsageKey:
			rec, derr := decodeAccountQuotaRecord(item.Value)
			if derr != nil {
				if maxDelete > 0 && deleted >= maxDelete {
					out.More = true
					continue
				}
				ok, cerr := state.DeleteIf(ctx, s.store, s.namespace, item.Key, state.CloneValue(item.Value))
				if cerr != nil {
					return out, storageError(ErrAccountQuotaStorage, cerr)
				}
				if ok {
					deleted++
					out.CorruptDeleted++
				}
				continue
			}
			released := releaseExpiredPending(&rec, now)
			changed := released > 0
			windowExpired := accountQuotaWindowExpired(rec, now)
			empty := rec.TokensUsed == 0 && rec.CostUsed == 0 && rec.RequestsUsed == 0 && rec.ToolCallsUsed == 0 && len(rec.Pending) == 0
			if changed {
				rec.Revision++
				rec.UpdatedAt = now
				encoded, merr := jsonx.Marshal(rec)
				if merr != nil {
					return out, fmt.Errorf("%w: encode failed", ErrAccountQuotaStorage)
				}
				ok, cerr := s.store.CAS(ctx, s.namespace, item.Key, state.CloneValue(item.Value), encoded)
				if cerr != nil {
					return out, storageError(ErrAccountQuotaStorage, cerr)
				}
				if !ok {
					continue
				}
				out.ReleasedPending += released
				item.Value = encoded
			}
			shouldDelete := len(rec.Pending) == 0 && (windowExpired && (empty || retention <= 0 || rec.UpdatedAt.IsZero() || !rec.UpdatedAt.After(cutoff)) ||
				(empty && retention > 0 && !rec.UpdatedAt.IsZero() && rec.UpdatedAt.Before(cutoff)))
			if !shouldDelete {
				continue
			}
			if maxDelete > 0 && deleted >= maxDelete {
				out.More = true
				continue
			}
			ok, cerr := state.DeleteIf(ctx, s.store, s.namespace, item.Key, state.CloneValue(item.Value))
			if cerr != nil {
				return out, storageError(ErrAccountQuotaStorage, cerr)
			}
			if ok {
				deleted++
				out.Deleted++
			}
		}
	}
	return out, nil
}

func accountQuotaWindowExpired(rec AccountQuotaRecord, now time.Time) bool {
	if rec.WindowStart.IsZero() {
		return true
	}
	policy := AccountQuotaPolicy{Window: rec.Window}
	_, end, fixed, err := policy.windowStart(now, rec.WindowStart, true)
	if err != nil {
		return true
	}
	if fixed {
		return now.Before(rec.WindowStart) || !now.Before(end)
	}
	start, _, _, _ := policy.windowStart(now, time.Time{}, false)
	return now.Before(rec.WindowStart) || !rec.WindowStart.Equal(start)
}

// Erase 删除当前账号作用域内全部 ai.quota 记录。
func (s *AccountQuotaStore) Erase(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, accountQuotaKeyPrefix, 0)
	if err != nil {
		return 0, storageError(ErrAccountQuotaStorage, err)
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
			return deleted, storageError(ErrAccountQuotaStorage, err)
		}
		deleted++
	}
	return deleted, nil
}

// Stats 统计 ai.quota 记录数（usage/policy）与损坏数。
func (s *AccountQuotaStore) Stats(ctx context.Context) (count, corrupt int, err error) {
	if s == nil {
		return 0, 0, nil
	}
	items, err := s.store.List(ctx, s.namespace, accountQuotaKeyPrefix, 0)
	if err != nil {
		return 0, 0, storageError(ErrAccountQuotaStorage, err)
	}
	for _, item := range items {
		switch item.Key {
		case accountQuotaPolicyKey:
			if _, derr := decodeAccountQuotaPolicy(item.Value); derr != nil {
				corrupt++
				continue
			}
			count++
		case accountQuotaUsageKey:
			if _, derr := decodeAccountQuotaRecord(item.Value); derr != nil {
				corrupt++
				continue
			}
			count++
		}
	}
	return count, corrupt, nil
}

// accountQuotaConfig 是 plugins.ai.quota 的解析结果。
type accountQuotaConfig struct {
	Enabled      bool
	Window       string
	MaxTokens    int64
	MaxCost      float64
	MaxRequests  int64
	MaxToolCalls int64
}

func defaultAccountQuotaConfig() accountQuotaConfig {
	return accountQuotaConfig{Window: defaultAccountQuotaWindow}
}

func (c accountQuotaConfig) policy() AccountQuotaPolicy {
	return AccountQuotaPolicy{
		SchemaVersion: AccountQuotaPolicyVersion,
		Enabled:       c.Enabled,
		Window:        c.Window,
		MaxTokens:     c.MaxTokens,
		MaxCost:       c.MaxCost,
		MaxRequests:   c.MaxRequests,
		MaxToolCalls:  c.MaxToolCalls,
	}
}

func parseQuota(raw any, cfg pluginConfig) (accountQuotaConfig, error) {
	out := defaultAccountQuotaConfig()
	if raw == nil {
		return out, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return out, fmt.Errorf("ai: quota must be a map, got %T", raw)
	}
	for key, value := range values {
		var err error
		switch key {
		case "enabled":
			out.Enabled, err = optionalBool(values, "enabled", out.Enabled)
		case "window":
			out.Window, err = stringValue(value)
		case "max_tokens":
			out.MaxTokens, err = int64ValueStrict(value, "max_tokens")
		case "max_cost":
			out.MaxCost, err = floatValue(value, "max_cost")
		case "max_requests":
			out.MaxRequests, err = int64ValueStrict(value, "max_requests")
		case "max_tool_calls":
			out.MaxToolCalls, err = int64ValueStrict(value, "max_tool_calls")
		default:
			return out, fmt.Errorf("ai: quota has unknown key %q (want enabled|window|max_tokens|max_cost|max_requests|max_tool_calls)", key)
		}
		if err != nil {
			return out, fmt.Errorf("ai: quota.%s: %w", key, err)
		}
	}
	policy := out.policy()
	if err := policy.Normalize(); err != nil {
		return out, fmt.Errorf("ai: quota: %w", err)
	}
	out.Window = policy.Window
	if out.MaxCost > 0 && cfg.session.costPer1KTokens <= 0 {
		return out, fmt.Errorf("ai: quota.max_cost requires session.cost_per_1k_tokens > 0")
	}
	return out, nil
}
