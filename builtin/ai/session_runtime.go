package ai

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	sessionLogWindow      = time.Minute
	cleanupDeleteBatch    = 512
	defaultPromptEstimate = int64(1)
)

type logWindowState struct {
	last       time.Time
	suppressed int
}

type aiMetrics struct {
	storageErrors        atomic.Uint64
	corruptRecords       atomic.Uint64
	corruptPolicies      atomic.Uint64
	corruptBudgets       atomic.Uint64
	resets               atomic.Uint64
	undos                atomic.Uint64
	retries              atomic.Uint64
	stops                atomic.Uint64
	summaries            atomic.Uint64
	budgetDenied         atomic.Uint64
	rateLimited          atomic.Uint64
	modelRejected        atomic.Uint64
	cleanupDeleted       atomic.Uint64
	cleanupRuns          atomic.Uint64
	policyUpdates        atomic.Uint64
	approvalsExpired     atomic.Uint64
	cleanupReleased      atomic.Uint64
	budgetSettledExpired atomic.Uint64
	quotaDenied          atomic.Uint64
	quotaOverrun         atomic.Uint64
	quotaStorageErrors   atomic.Uint64
	quotaCorrupt         atomic.Uint64
	quotaSettledExpired  atomic.Uint64
	quotaCleanupReleased atomic.Uint64
	quotaUpdates         atomic.Uint64
}

func (m *aiMetrics) sessionCommands() uint64 {
	return m.resets.Load() + m.undos.Load() + m.retries.Load() + m.stops.Load() + m.summaries.Load()
}

// keyedLock 是每会话独立的上下文感知互斥锁；引用计数归零后删除条目，避免 map 增长。
type keyedLock struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
	// onBlock 是测试用可观察钩子：调用方在锁被占用时阻塞前回调一次；生产为 nil。
	onBlock func(key string)
}

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

func newKeyedLock() *keyedLock {
	return &keyedLock{locks: make(map[string]*keyedLockEntry)}
}

func (k *keyedLock) Lock(ctx context.Context, key string) (func(), error) {
	if k == nil {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if key == "" {
		key = "_"
	}
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLockEntry)
	}
	entry := k.locks[key]
	if entry == nil {
		entry = &keyedLockEntry{ch: make(chan struct{}, 1)}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()
	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			k.release(key)
		}, nil
	default:
	}
	// 锁已被占用：先通知测试钩子（若有）再阻塞等待。
	k.mu.Lock()
	hook := k.onBlock
	k.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			k.release(key)
		}, nil
	case <-ctx.Done():
		k.release(key)
		return nil, ctx.Err()
	}
}

func (k *keyedLock) release(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	entry := k.locks[key]
	if entry == nil {
		return
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(k.locks, key)
	}
}

func (p *Plugin) nowTime() time.Time {
	if p != nil && p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

// logBounded 对同一类可降级故障在每个窗口内最多记录一条日志（含抑制计数），
// 防止存储故障刷屏；调用方只传固定安全文本，不传会话内容或底层错误。
func (p *Plugin) logBounded(key, message string, attrs ...any) {
	if p == nil || p.logger == nil {
		return
	}
	now := p.nowTime()
	p.logMu.Lock()
	if p.logWindows == nil {
		p.logWindows = make(map[string]logWindowState)
	}
	state := p.logWindows[key]
	if !state.last.IsZero() && now.Sub(state.last) < sessionLogWindow && !now.Before(state.last) {
		state.suppressed++
		p.logWindows[key] = state
		p.logMu.Unlock()
		return
	}
	suppressed := state.suppressed
	state.last = now
	state.suppressed = 0
	p.logWindows[key] = state
	p.logMu.Unlock()
	args := make([]any, 0, len(attrs)+2)
	args = append(args, "suppressed", suppressed)
	args = append(args, attrs...)
	p.logger.Warn(message, args...)
}

func (p *Plugin) handleSessionReadError(operation string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if isSessionRecordError(err) {
		p.metrics.corruptRecords.Add(1)
		p.logBounded("session_corrupt", "ai: session record corrupt or incompatible; ignored", "operation", operation)
		return
	}
	if errors.Is(err, ErrSessionConflict) {
		p.metrics.storageErrors.Add(1)
		p.logBounded("session_storage", "ai: session storage update conflict; degraded", "operation", operation)
		return
	}
	p.metrics.storageErrors.Add(1)
	p.logBounded("session_storage", "ai: session storage unavailable; degraded", "operation", operation)
}

func (p *Plugin) defaultPolicy() ChatPolicy {
	cfg := p.sessionCfg
	policy := ChatPolicy{
		SchemaVersion: PolicySchemaVersion,
		Enabled:       cfg.enabled,
		HistoryMode:   cfg.historyMode,
		HistoryLimit:  cfg.historyLimit,
		BudgetTokens:  cfg.defaultBudgetToken,
		BudgetCost:    cfg.defaultBudgetCost,
		RateLimit:     cfg.defaultRateLimit,
		RateWindow:    cfg.rateWindow.String(),
	}
	if err := policy.Normalize(); err != nil {
		policy.HistoryMode = defaultSessionHistoryMode
		policy.RateWindow = defaultSessionRateWindow.String()
	}
	return policy
}

// effectivePolicy 返回当前会话生效策略；读取失败/损坏时记录指标并有界降级为
// 全局默认策略，不阻断本轮对话，也不影响其他 chat。
func (p *Plugin) effectivePolicy(ctx context.Context, chatID string) (ChatPolicy, bool) {
	defaults := p.defaultPolicy()
	if p == nil || p.policies == nil {
		return defaults, false
	}
	policy, found, err := p.policies.Get(ctx, chatID)
	if err != nil {
		if errors.Is(err, ErrPolicyCorrupt) || errors.Is(err, ErrPolicyIncompatible) {
			p.metrics.corruptPolicies.Add(1)
			p.logBounded("policy_corrupt", "ai: chat policy corrupt or incompatible; using defaults", "operation", "policy_load")
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			p.metrics.storageErrors.Add(1)
			p.logBounded("policy_storage", "ai: chat policy storage unavailable; using defaults", "operation", "policy_load")
		}
		return defaults, false
	}
	if !found {
		return defaults, false
	}
	return policy, true
}

// EffectivePolicy 返回会话当前生效策略（只读，供诊断/管理命令）。
func (p *Plugin) EffectivePolicy(ctx context.Context, chatID string) (ChatPolicy, error) {
	if p == nil {
		return ChatPolicy{}, errors.New("ai: plugin is nil")
	}
	policy, _ := p.effectivePolicy(ctx, chatID)
	return policy, nil
}

func (p *Plugin) modelAllowed(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	return slices.Contains(p.sessionCfg.allowedModels, model)
}

func (p *Plugin) resolveModel(policy ChatPolicy) string {
	if strings.TrimSpace(policy.Model) == "" {
		return p.currentModel()
	}
	if p.modelAllowed(policy.Model) {
		return policy.Model
	}
	p.metrics.modelRejected.Add(1)
	p.logBounded("model_not_allowed", "ai: per-chat model override is not in allowed_models; using configured model", "operation", "model_override")
	return p.currentModel()
}

// beginActiveRun 注册一个可被 /ai stop 取消的进行中请求；返回子 context、run ID
// 与清理函数。
func (p *Plugin) beginActiveRun(c *engine.Context, chatID string) (context.Context, string, func()) {
	parent := context.Background()
	eventID := ""
	if c != nil {
		if c.Context() != nil {
			parent = c.Context()
		}
		eventID = c.Event().ID
	}
	ctx, cancel := context.WithCancel(parent)
	id := fmt.Sprintf("%d:%s", p.runSeq.Add(1), eventID)
	normalized := strings.TrimSpace(chatID)
	if normalized == "" {
		normalized = "_"
	}
	p.activeMu.Lock()
	if p.activeRuns == nil {
		p.activeRuns = make(map[string]map[string]context.CancelFunc)
	}
	if p.activeRuns[normalized] == nil {
		p.activeRuns[normalized] = make(map[string]context.CancelFunc)
	}
	p.activeRuns[normalized][id] = cancel
	p.activeMu.Unlock()
	cleanup := func() {
		p.activeMu.Lock()
		if runs := p.activeRuns[normalized]; runs != nil {
			delete(runs, id)
			if len(runs) == 0 {
				delete(p.activeRuns, normalized)
			}
		}
		p.activeMu.Unlock()
		cancel()
	}
	return ctx, id, cleanup
}

// stopActiveRuns 取消指定 chat 的全部进行中请求并返回取消数量；其他 chat 隔离。
func (p *Plugin) stopActiveRuns(chatID string) int {
	if p == nil {
		return 0
	}
	normalized := strings.TrimSpace(chatID)
	if normalized == "" {
		normalized = "_"
	}
	p.activeMu.Lock()
	runs := p.activeRuns[normalized]
	var cancels []context.CancelFunc
	for id, cancel := range runs {
		cancels = append(cancels, cancel)
		delete(runs, id)
	}
	if len(runs) == 0 {
		delete(p.activeRuns, normalized)
	}
	p.activeMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

func (p *Plugin) cancelAllActiveRuns() int {
	if p == nil {
		return 0
	}
	p.activeMu.Lock()
	var cancels []context.CancelFunc
	for chatID, runs := range p.activeRuns {
		for id, cancel := range runs {
			cancels = append(cancels, cancel)
			delete(runs, id)
		}
		delete(p.activeRuns, chatID)
	}
	p.activeMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

func (p *Plugin) startCleanupLoop() {
	if p == nil || p.cleanupInterval <= 0 {
		return
	}
	p.cleanupStop = make(chan struct{})
	p.cleanupDone = make(chan struct{})
	interval := p.cleanupInterval
	go func() {
		defer close(p.cleanupDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.cleanupRun(context.Background())
			case <-p.cleanupStop:
				return
			}
		}
	}()
}

func (p *Plugin) stopCleanupLoop() {
	if p == nil {
		return
	}
	p.cleanupStopOnce.Do(func() {
		if p.cleanupStop != nil {
			close(p.cleanupStop)
		}
		if p.cleanupDone != nil {
			<-p.cleanupDone
		}
	})
}

func (p *Plugin) cleanupRun(ctx context.Context) {
	out, err := p.CleanupExpired(ctx)
	if err != nil {
		p.metrics.storageErrors.Add(1)
		p.logBounded("cleanup", "ai: session retention cleanup incomplete; will retry", "operation", "cleanup")
	}
	p.metrics.cleanupRuns.Add(1)
	if out.Budget.ReleasedPending > 0 {
		p.metrics.cleanupReleased.Add(uint64(out.Budget.ReleasedPending))
	}
	if out.Sessions.SessionsDeleted+out.Sessions.CorruptDeleted+out.Budget.Deleted+out.Budget.CorruptDeleted+out.Quota.Deleted+out.Quota.CorruptDeleted > 0 {
		p.metrics.cleanupDeleted.Add(uint64(out.Sessions.SessionsDeleted + out.Sessions.CorruptDeleted + out.Budget.Deleted + out.Budget.CorruptDeleted + out.Quota.Deleted + out.Quota.CorruptDeleted))
	}
	if out.Quota.ReleasedPending > 0 {
		p.metrics.quotaCleanupReleased.Add(uint64(out.Quota.ReleasedPending))
	}
}

// CleanupOutcome 汇总会话、预算与账号配额保留清理结果。
type CleanupOutcome struct {
	Sessions SessionCleanupStats
	Budget   BudgetCleanupStats
	Quota    AccountQuotaCleanupStats
}

// SessionCleanupStats 是会话保留清理结果对外别名。
type SessionCleanupStats = CleanupStats

// CleanupExpired 按配置的 retention_days/max_chats 清理会话与预算记录；
// 单次最多删除 cleanupDeleteBatch 条（More=true 表示可重跑继续），ctx 取消后
// 已完成的结果保留且可安全重复执行。
func (p *Plugin) CleanupExpired(ctx context.Context) (CleanupOutcome, error) {
	if p == nil {
		return CleanupOutcome{}, errors.New("ai: plugin is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := p.nowTime()
	retention := time.Duration(p.sessionCfg.retentionDays) * 24 * time.Hour
	if p.sessionCfg.retentionDays <= 0 {
		retention = 0
	}
	var out CleanupOutcome
	var errs []error
	if p.sessions != nil {
		stats, err := p.sessions.Cleanup(ctx, now, retention, p.sessionCfg.maxChats, cleanupDeleteBatch)
		out.Sessions = stats
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.budgets != nil {
		stats, err := p.budgets.Cleanup(ctx, now, retention, cleanupDeleteBatch)
		out.Budget = stats
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.quotas != nil {
		stats, err := p.quotas.Cleanup(ctx, now, retention, cleanupDeleteBatch)
		out.Quota = stats
		if err != nil {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// EraseOutcome 汇总账号/会话数据擦除数量。
type EraseOutcome struct {
	Sessions int
	Policies int
	Budgets  int
	Quota    int
}

// EraseChatData 删除指定 chat 的会话、策略与预算/限速记录（幂等）。
func (p *Plugin) EraseChatData(ctx context.Context, chatID string) error {
	if p == nil {
		return errors.New("ai: plugin is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if p.sessions != nil {
		if _, err := p.sessions.Reset(ctx, chatID); err != nil {
			errs = append(errs, err)
		}
	}
	if p.policies != nil {
		if _, err := p.policies.Reset(ctx, chatID); err != nil {
			errs = append(errs, err)
		}
	}
	if p.budgets != nil {
		if _, err := p.budgets.Reset(ctx, chatID); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// EraseAccountData 删除当前账号作用域内全部会话、策略与预算/限速数据；
// 不删除知识库（KB 有独立管理与备份策略）。支持 ctx 取消后重跑。
func (p *Plugin) EraseAccountData(ctx context.Context) (EraseOutcome, error) {
	if p == nil {
		return EraseOutcome{}, errors.New("ai: plugin is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var out EraseOutcome
	var errs []error
	if p.sessions != nil {
		n, err := p.sessions.Erase(ctx)
		out.Sessions = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.policies != nil {
		n, err := p.policies.Erase(ctx)
		out.Policies = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.budgets != nil {
		n, err := p.budgets.Erase(ctx)
		out.Budgets = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.quotas != nil {
		n, err := p.quotas.Erase(ctx)
		out.Quota = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// Sessions 返回插件持有的会话存储（只读/诊断与组件契约测试）。
func (p *Plugin) Sessions() *SessionStore {
	if p == nil {
		return nil
	}
	return p.sessions
}

// Policies 返回插件持有的策略存储。
func (p *Plugin) Policies() *PolicyStore {
	if p == nil {
		return nil
	}
	return p.policies
}

// Budgets 返回插件持有的预算/限速存储。
func (p *Plugin) Budgets() *BudgetStore {
	if p == nil {
		return nil
	}
	return p.budgets
}

// Usage 返回指定 chat 的预算/限速快照。
func (p *Plugin) Usage(ctx context.Context, chatID string) (BudgetSnapshot, error) {
	if p == nil || p.budgets == nil {
		return BudgetSnapshot{}, nil
	}
	return p.budgets.Snapshot(ctx, chatID)
}

// AccountQuotas 返回插件持有的账号配额存储（只读/诊断与组件契约测试）。
func (p *Plugin) AccountQuotas() *AccountQuotaStore {
	if p == nil {
		return nil
	}
	return p.quotas
}

// AccountQuota 返回当前账号配额策略、来源与用量快照。
func (p *Plugin) AccountQuota(ctx context.Context) (AccountQuotaStatus, error) {
	if p == nil || p.quotas == nil {
		return AccountQuotaStatus{Policy: p.quotaCfg.policy(), PolicySource: "config"}, nil
	}
	return p.quotas.Snapshot(ctx)
}

// filterSessionEntry 应用与历史注入一致的脱敏与 secret/command/PII 过滤；
// 不安全条目整条丢弃，避免进入持久化状态或被后续注入。
func (p *Plugin) filterSessionEntry(entry SessionEntry) (SessionEntry, bool) {
	content := strings.TrimSpace(p.redact(entry.Content))
	if content == "" {
		return SessionEntry{}, false
	}
	filter := newHistoryFilter()
	if filter.unsafe(content) {
		return SessionEntry{}, false
	}
	entry.Content = truncateRunes(content, defaultSessionEntryMax)
	return entry, true
}

// appendSessionEntries 过滤后原子追加会话条目；存储失败只做有界降级日志，
// 不阻断本轮对话、不改变内存状态、也不在日志中写入内容或底层错误。
func (p *Plugin) appendSessionEntries(ctx context.Context, chatID string, entries ...SessionEntry) {
	if p == nil || p.sessions == nil || len(entries) == 0 {
		return
	}
	filtered := make([]SessionEntry, 0, len(entries))
	for _, entry := range entries {
		if safe, ok := p.filterSessionEntry(entry); ok {
			filtered = append(filtered, safe)
		}
	}
	if len(filtered) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := p.sessions.Append(ctx, chatID, filtered...); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		p.handleSessionWriteError(err)
	}
}

func (p *Plugin) handleSessionWriteError(err error) {
	if err == nil {
		return
	}
	if isSessionRecordError(err) {
		p.metrics.corruptRecords.Add(1)
		p.logBounded("session_corrupt", "ai: session record corrupt or incompatible; ignored", "operation", "session_save")
		return
	}
	if errors.Is(err, ErrSessionConflict) {
		p.metrics.storageErrors.Add(1)
		p.logBounded("session_storage", "ai: session storage update conflict; degraded", "operation", "session_save")
		return
	}
	p.metrics.storageErrors.Add(1)
	p.logBounded("session_storage", "ai: session storage unavailable; degraded", "operation", "session_save")
}

// renderedHistory 是历史上下文的一行及其排序/去重元数据。
type renderedHistory struct {
	line    string
	time    time.Time
	eventID string
	session bool
}

// renderSessionHistoryLines 把已加载的会话条目渲染为历史 JSON 行（应用脱敏/过滤/截断）。
func (p *Plugin) renderSessionHistoryLines(chatID string, entries []SessionEntry, limit int) []renderedHistory {
	if p == nil || len(entries) == 0 {
		return nil
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	filter := newHistoryFilter()
	lines := make([]renderedHistory, 0, len(entries))
	for _, entry := range entries {
		text := strings.TrimSpace(p.redact(entry.Content))
		if text == "" || filter.unsafe(text) {
			continue
		}
		text = truncateRunes(text, historyEntryMaxRunes)
		item := historyPromptEntry{
			ChatID:     chatID,
			EventID:    entry.EventID,
			SenderID:   entry.UserID,
			Role:       entry.Role,
			ToolName:   entry.ToolName,
			ToolCallID: entry.ToolCallID,
			Content:    text,
		}
		if !entry.Time.IsZero() {
			item.Time = entry.Time.UTC().Format(time.RFC3339)
		}
		raw, err := jsonx.Marshal(item)
		if err != nil {
			continue
		}
		lines = append(lines, renderedHistory{
			line:    string(raw),
			time:    entry.Time,
			eventID: entry.EventID,
			session: true,
		})
	}
	return lines
}

// sessionHistoryLines 从会话记录读取最近 limit 条安全历史并序列化为 JSON 行。
func (p *Plugin) sessionHistoryLines(ctx context.Context, chatID string, limit int, skipLastUser bool) []renderedHistory {
	if p == nil || p.sessions == nil || limit <= 0 {
		return nil
	}
	fetch := limit
	if skipLastUser {
		fetch++
	}
	entries, err := p.sessions.History(ctx, chatID, fetch)
	if err != nil {
		p.handleSessionReadError("history", err)
		return nil
	}
	if skipLastUser && len(entries) > 0 && entries[len(entries)-1].Role == roleUser {
		entries = entries[:len(entries)-1]
	}
	return p.renderSessionHistoryLines(chatID, entries, limit)
}

// legacyHistoryLines 保留 #386 的 messagelog 历史读取语义与过滤。
func (p *Plugin) legacyHistoryLines(ctx context.Context, c *engine.Context, chatID string, limit int, requireOptIn bool) []renderedHistory {
	if p == nil || limit <= 0 {
		return nil
	}
	if requireOptIn && !p.historyEnabled(chatID) {
		return nil
	}
	source := p.historySource()
	if source == nil {
		return nil
	}
	entries, err := source.RecentHistory(ctx, chatID, limit)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("ai: load message history failed", "chat", chatID, "error", p.redactError(err))
		}
		return nil
	}
	ev := c.Event()
	filter := newHistoryFilter()
	lines := make([]renderedHistory, 0, len(entries))
	for _, entry := range entries {
		if entry.EventID == ev.ID {
			continue
		}
		text := strings.TrimSpace(p.redact(entry.Text))
		if text == "" || filter.unsafe(text) {
			continue
		}
		text = truncateRunes(text, historyEntryMaxRunes)
		item := historyPromptEntry{
			ChatID:   entry.ChatID,
			EventID:  entry.EventID,
			SenderID: entry.UserID,
			Kind:     entry.Kind,
			Content:  text,
		}
		if !entry.Time.IsZero() {
			item.Time = entry.Time.UTC().Format(time.RFC3339)
		}
		raw, err := jsonx.Marshal(item)
		if err != nil {
			continue
		}
		lines = append(lines, renderedHistory{
			line:    string(raw),
			time:    entry.Time,
			eventID: entry.EventID,
		})
	}
	return lines
}

// historyContextMessage 构造带“不可信背景资料”声明的 system 上下文消息。
func historyContextMessage(lines []renderedHistory, limit int) []coreai.Message {
	if len(lines) == 0 {
		return nil
	}
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	parts := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line.line) != "" {
			parts = append(parts, line.line)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []coreai.Message{{Role: coreai.RoleSystem, Content: historyContextHeader + strings.Join(parts, "\n")}}
}

// buildHistoryMessages 根据生效策略/全局默认值与历史模式构造历史上下文。
// session 模式包含用户/助手/工具轮次；hybrid 合并 messagelog 并按时间排序去重。
// sessionOverride 非 nil 时（重试预检查阶段）使用调用方提供的会话条目快照。
func (p *Plugin) buildHistoryMessages(ctx context.Context, c *engine.Context, chatID string, policy ChatPolicy, stored bool, skipLastUser bool, sessionOverride []SessionEntry, hasOverride bool) []coreai.Message {
	if p == nil || c == nil {
		return nil
	}
	var lines []renderedHistory
	if !policy.Enabled {
		if stored {
			// 显式存储的 disable 策略对该会话关闭历史注入。
			return nil
		}
		// 兼容旧配置：history_chats 按会话 opt-in 的 messagelog 历史。
		if p.historyLimit <= 0 {
			return nil
		}
		lines = p.legacyHistoryLines(ctx, c, chatID, p.historyLimit, true)
		return historyContextMessage(lines, p.historyLimit)
	}
	limit := policy.HistoryLimit
	if limit <= 0 || policy.HistoryMode == HistoryModeOff {
		return nil
	}
	includeSession := policy.HistoryMode == HistoryModeSession || policy.HistoryMode == HistoryModeHybrid
	includeLegacy := policy.HistoryMode == HistoryModeMessagelog || policy.HistoryMode == HistoryModeHybrid
	var sessionLines, legacyLines []renderedHistory
	if includeSession {
		if hasOverride {
			sessionLines = p.renderSessionHistoryLines(chatID, sessionOverride, limit)
		} else {
			sessionLines = p.sessionHistoryLines(ctx, chatID, limit, skipLastUser)
		}
	}
	if includeLegacy {
		legacyLines = p.legacyHistoryLines(ctx, c, chatID, limit, false)
	}
	switch {
	case includeSession && includeLegacy:
		seen := make(map[string]bool)
		for _, line := range sessionLines {
			lines = append(lines, line)
			if line.eventID != "" {
				seen[line.eventID] = true
			}
		}
		for _, line := range legacyLines {
			if line.eventID != "" && seen[line.eventID] {
				continue
			}
			lines = append(lines, line)
		}
		sortHistoryLines(lines)
		if len(lines) > limit {
			lines = lines[len(lines)-limit:]
		}
	case includeSession:
		lines = sessionLines
	case includeLegacy:
		lines = legacyLines
	}
	return historyContextMessage(lines, limit)
}

func sortHistoryLines(lines []renderedHistory) {
	// 插入排序稳定且无语义依赖；历史条数受 history_limit（<=100）约束。
	for i := 1; i < len(lines); i++ {
		cur := lines[i]
		j := i - 1
		for j >= 0 && historyBefore(cur, lines[j]) {
			lines[j+1] = lines[j]
			j--
		}
		lines[j+1] = cur
	}
}

func historyBefore(a, b renderedHistory) bool {
	if a.time.Equal(b.time) {
		return false
	}
	if a.time.IsZero() {
		return false
	}
	if b.time.IsZero() {
		return true
	}
	return a.time.Before(b.time)
}

// estimateTextTokens 是保守、确定性的 token 估算（按 UTF-8 字节 / 3 + 消息开销），
// 仅在 Provider 未返回 usage 或预算预留时使用，不依赖外部 tokenizer。
func estimateTextTokens(text string) int64 {
	if text == "" {
		return 0
	}
	return int64((len(text)+2)/3) + 1
}

func estimateRequestTokens(req coreai.Request) int64 {
	total := int64(0)
	for _, msg := range req.Messages {
		total += 1
		if msg.Content != "" {
			total += estimateTextTokens(msg.Content)
		}
		for _, part := range msg.Parts {
			if part.Text != "" {
				total += estimateTextTokens(part.Text)
			} else {
				total++
			}
		}
		for _, call := range msg.ToolCalls {
			total += estimateTextTokens(call.Name)
			total += estimateTextTokens(string(call.Arguments))
		}
	}
	if total < defaultPromptEstimate {
		total = defaultPromptEstimate
	}
	return total
}

func (p *Plugin) registerMetrics(reg *plugin.MetricsRegistrar) error {
	if reg == nil || p == nil {
		return nil
	}
	families := []plugin.MetricFamily{
		{
			Name: "session_storage_errors", Help: "会话/策略/预算存储降级错误次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.storageErrors.Load())}}, nil
			},
		},
		{
			Name: "session_corrupt_records", Help: "忽略/重置的损坏或不兼容会话记录数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.corruptRecords.Load())}}, nil
			},
		},
		{
			Name: "budget_denied", Help: "因 token/费用预算不足被拒绝的请求数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.budgetDenied.Load())}}, nil
			},
		},
		{
			Name: "rate_limited", Help: "因会话限速被拒绝的请求数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.rateLimited.Load())}}, nil
			},
		},
		{
			Name: "session_commands", Help: "会话控制命令执行次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.sessionCommands())}}, nil
			},
		},
		{
			Name: "account_quota_denied", Help: "因账号级 AI 配额不足被拒绝的请求/工具调用次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.quotaDenied.Load())}}, nil
			},
		},
		{
			Name: "account_quota_overrun", Help: "结算时超过账号配额预留而拒绝结果的次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.quotaOverrun.Load())}}, nil
			},
		},
		{
			Name: "account_quota_storage_errors", Help: "账号配额存储降级/失败次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.quotaStorageErrors.Load())}}, nil
			},
		},
		{
			Name: "account_quota_corrupt_records", Help: "账号配额损坏/不兼容记录次数", Type: plugin.MetricCounter,
			Collect: func(context.Context) ([]plugin.MetricSample, error) {
				return []plugin.MetricSample{{Value: float64(p.metrics.quotaCorrupt.Load())}}, nil
			},
		},
	}
	var errs []error
	for _, family := range families {
		if err := reg.Add(family); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
