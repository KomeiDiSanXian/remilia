package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

type chatTurnOptions struct {
	prompt       string
	parts        []coreai.ContentPart
	appendUser   bool
	skipLastUser bool
	userEntryID  string
	prepareRetry bool
}

type turnOutcome struct {
	finalContent string
	usageTokens  int64
	entries      []SessionEntry
	stopped      bool
	maxRounds    bool
	providerErr  error
	budgetErr    error
	quotaErr     error
}

func (p *Plugin) handleChatRequest(c *engine.Context, prompt string, parts []coreai.ContentPart) error {
	if p.provider == nil {
		return p.replyText(c, "AI 提供方未初始化。")
	}
	ev := c.Event()
	policy, stored := p.effectivePolicy(c.Context(), ev.Chat.ID)
	_, err := p.runChatTurn(c, ev.Chat.ID, policy, stored, chatTurnOptions{
		prompt:      prompt,
		parts:       parts,
		appendUser:  true,
		userEntryID: ev.ID + ":user",
	})
	return err
}

func (p *Plugin) buildRequestWithHistory(model, prompt string, parts []coreai.ContentPart, history []coreai.Message, kind event.Kind) coreai.Request {
	messages := make([]coreai.Message, 0, len(history)+2)
	if system := strings.TrimSpace(p.systemPrompt); system != "" {
		messages = append(messages, coreai.Message{Role: coreai.RoleSystem, Content: system})
	}
	messages = append(messages, history...)
	messages = append(messages, coreai.Message{Role: coreai.RoleUser, Content: prompt, Parts: parts})
	req := coreai.Request{
		Model:     model,
		Messages:  messages,
		Tools:     p.listTools(kind),
		MaxTokens: p.maxTokens,
	}
	if p.reasoningEffort != "" {
		req.Reasoning = &coreai.ReasoningConfig{Effort: p.reasoningEffort}
	}
	return req
}

func (p *Plugin) runChatTurn(c *engine.Context, chatID string, policy ChatPolicy, stored bool, opts chatTurnOptions) (string, error) {
	if p == nil || c == nil {
		return "error", errors.New("ai: plugin context is required")
	}
	if p.provider == nil {
		return "unavailable", p.replyText(c, "AI 提供方未初始化。")
	}
	runCtx, runID, cleanupActive := p.beginActiveRun(c, chatID)
	defer cleanupActive()
	unlock, lockErr := p.runLocks.Lock(runCtx, strings.TrimSpace(chatID))
	if lockErr != nil {
		return "stopped", p.replyText(c, "已停止当前回复。")
	}
	defer unlock()
	if err := runCtx.Err(); err != nil {
		return "stopped", p.replyText(c, "已停止当前回复。")
	}
	var retryEntries []SessionEntry
	retryPrepared := false
	if opts.prepareRetry {
		if p.sessions == nil {
			return "error", p.replyText(c, "会话存储不可用。")
		}
		rec, lerr := p.sessions.Load(runCtx, chatID)
		if lerr != nil {
			if errors.Is(lerr, ErrSessionNotFound) {
				return "nothing_to_retry", p.replyText(c, "当前会话没有可重试的用户消息。")
			}
			p.handleSessionReadError("retry", lerr)
			return "error", p.replyText(c, sessionCommandErrorReply(lerr))
		}
		idx := lastUserEntryIndex(rec.Entries)
		if idx < 0 {
			return "nothing_to_retry", p.replyText(c, "当前会话没有可重试的用户消息。")
		}
		opts.prompt = rec.Entries[idx].Content
		retryEntries = append([]SessionEntry(nil), rec.Entries[:idx]...)
		opts.appendUser = false
		opts.skipLastUser = false
		retryPrepared = true
	}
	history := p.buildHistoryMessages(runCtx, c, chatID, policy, stored, opts.skipLastUser, retryEntries, retryPrepared)
	model := p.resolveModel(policy)
	req := p.buildRequestWithHistory(model, opts.prompt, opts.parts, history, c.Event().Kind)
	if p.reasoningEffort != "" {
		req.Reasoning = &coreai.ReasoningConfig{Effort: p.reasoningEffort}
	}

	var reservation *BudgetReservation
	var quotaReservation *AccountQuotaReservation
	settleCtx := context.WithoutCancel(runCtx)
	promptTokens := estimateRequestTokens(req)
	if p.budgets != nil {
		var rerr error
		reservation, rerr = p.budgets.Reserve(runCtx, chatID, runID, policy, promptTokens, req.MaxTokens, p.sessionCfg.costPer1KTokens, p.nowTime(), p.reservationProviderTTL())
		if rerr != nil {
			if errors.Is(rerr, context.Canceled) && runCtx.Err() != nil {
				return "stopped", p.replyText(c, "已停止当前回复。")
			}
			return p.replyReserveError(c, rerr)
		}
		if reservation != nil && reservation.MaxTokens > 0 && reservation.MaxTokens != req.MaxTokens {
			req.MaxTokens = reservation.MaxTokens
		}
	}
	if p.quotas != nil {
		var qerr error
		quotaReservation, qerr = p.quotas.Reserve(runCtx, runID, p.providerName, req.Model, promptTokens, req.MaxTokens, p.sessionCfg.costPer1KTokens, p.nowTime(), p.reservationProviderTTL())
		if qerr != nil {
			if reservation != nil {
				if _, rerr := reservation.Release(settleCtx); rerr != nil {
					p.handleBudgetSettleError(rerr)
				}
			}
			if errors.Is(qerr, context.Canceled) && runCtx.Err() != nil {
				return "stopped", p.replyText(c, "已停止当前回复。")
			}
			return p.replyQuotaReserveError(c, qerr)
		}
		if quotaReservation != nil && quotaReservation.MaxTokens > 0 && quotaReservation.MaxTokens != req.MaxTokens {
			req.MaxTokens = quotaReservation.MaxTokens
		}
	}
	if (reservation != nil || quotaReservation != nil) && req.Reasoning != nil && p.providerName == providerAnthropic {
		budget := coreai.AnthropicReasoningBudget(req.Reasoning.Effort, req.Reasoning.BudgetTokens)
		if req.MaxTokens <= budget {
			if reservation != nil {
				if _, rerr := reservation.Release(settleCtx); rerr != nil {
					p.handleBudgetSettleError(rerr)
				}
			}
			if _, qerr := quotaReservation.Release(settleCtx); qerr != nil {
				p.handleQuotaSettleError("turn_release", qerr)
			}
			p.metrics.budgetDenied.Add(1)
			return "budget_denied", p.replyText(c, fmt.Sprintf("预算不足：当前可用 token 上限 %d 无法满足推理预算 %d（需要 max_tokens > %d）。", req.MaxTokens, budget, budget))
		}
	}
	settleFailed := func() {
		if quotaReservation != nil {
			if _, err := quotaReservation.Release(settleCtx); err != nil {
				p.handleQuotaSettleError("turn_release", err)
			}
		}
		if reservation != nil {
			if _, err := reservation.Release(settleCtx); err != nil {
				p.handleBudgetSettleError(err)
			}
		}
	}

	if retryPrepared {
		// 预算/限速预留通过后再原子移除旧助手/工具轮；预留被拒绝时保留原回复。
		if _, perr := p.sessions.PrepareRetry(runCtx, chatID); perr != nil {
			settleFailed()
			if errors.Is(perr, ErrNothingToRetry) {
				return "nothing_to_retry", p.replyText(c, "当前会话没有可重试的用户消息。")
			}
			p.handleSessionReadError("retry", perr)
			return "error", p.replyText(c, sessionCommandErrorReply(perr))
		}
	}
	if policy.Enabled && opts.appendUser {
		ev := c.Event()
		entryID := opts.userEntryID
		if entryID == "" {
			entryID = ev.ID + ":user"
		}
		p.appendSessionEntries(runCtx, chatID, SessionEntry{
			ID:      entryID,
			EventID: ev.ID,
			Role:    roleUser,
			Content: opts.prompt,
			UserID:  ev.Sender.ID,
			Time:    p.nowTime(),
		})
	}

	outcome := p.runProviderLoop(runCtx, c, req, chatID, policy, runID, reservation, quotaReservation)
	if outcome.quotaErr != nil {
		settleFailed()
		return p.replyQuotaReservationError(c, outcome.quotaErr)
	}
	if outcome.budgetErr != nil {
		settleFailed()
		return p.replyReservationError(c, outcome.budgetErr)
	}
	if outcome.stopped || runCtx.Err() != nil {
		settleFailed()
		p.metrics.stops.Add(1)
		return "stopped", p.replyText(c, "已停止当前回复。")
	}
	if outcome.providerErr != nil {
		redactedErr := p.redactErrorForRequest(outcome.providerErr, req)
		if p.logger != nil {
			p.logger.Warn("ai: provider call failed", "provider", p.providerName, "error", redactedErr)
		}
		settleFailed()
		return "provider_error", p.replyText(c, "AI 调用失败："+redactedErr)
	}

	var settlement BudgetSettlement
	if reservation != nil {
		actualCost := costForTokens(outcome.usageTokens, p.sessionCfg.costPer1KTokens)
		var serr error
		settlement, serr = reservation.Settle(settleCtx, outcome.usageTokens, actualCost)
		if serr != nil {
			p.handleBudgetSettleError(serr)
		}
	}
	var quotaSettlement AccountQuotaSettlement
	if quotaReservation != nil {
		actualCost := costForTokens(outcome.usageTokens, p.sessionCfg.costPer1KTokens)
		var qserr error
		quotaSettlement, qserr = quotaReservation.Settle(settleCtx, outcome.usageTokens, actualCost)
		if qserr != nil {
			p.handleQuotaSettleError("turn_settle", qserr)
		}
	}
	if settlement.Recovered {
		p.metrics.budgetSettledExpired.Add(1)
	}
	if quotaSettlement.Recovered {
		p.metrics.quotaSettledExpired.Add(1)
	}
	if quotaSettlement.Overrun {
		p.metrics.quotaOverrun.Add(1)
		p.auditQuota(c, "turn", "denied", map[string]any{"operation": "settle", "error": "overrun"})
		return "quota_denied", p.replyText(c, p.accountQuotaOverrunReply())
	}
	if settlement.Overrun {
		p.metrics.budgetDenied.Add(1)
		return "budget_denied", p.replyText(c, p.budgetOverrunReply(policy))
	}

	if policy.Enabled && len(outcome.entries) > 0 {
		p.appendSessionEntries(settleCtx, chatID, outcome.entries...)
	}
	if outcome.maxRounds {
		return "max_rounds", p.replyText(c, fmt.Sprintf("已达到工具调用上限（%d 轮），本轮工具调用未执行。", p.maxToolRounds))
	}
	return "ok", p.replyMarkdown(c, outcome.finalContent)
}

func (p *Plugin) handleBudgetSettleError(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if errors.Is(err, ErrBudgetCorrupt) || errors.Is(err, ErrBudgetIncompatible) {
		p.metrics.corruptBudgets.Add(1)
		p.logBounded("budget_corrupt", "ai: budget record corrupt or incompatible", "operation", "budget_settle")
		return
	}
	p.metrics.storageErrors.Add(1)
	p.logBounded("budget_storage", "ai: budget settlement failed; will expire", "operation", "budget_settle")
}

func (p *Plugin) handleQuotaSettleError(operation string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if errors.Is(err, ErrAccountQuotaCorrupt) || errors.Is(err, ErrAccountQuotaIncompatible) {
		p.metrics.quotaCorrupt.Add(1)
		p.logBounded("quota_corrupt", "ai: account quota record corrupt or incompatible", "operation", operation)
		return
	}
	p.metrics.quotaStorageErrors.Add(1)
	p.logBounded("quota_storage", "ai: account quota settlement failed; will expire", "operation", operation)
}

func (p *Plugin) replyQuotaReserveError(c *engine.Context, err error) (string, error) {
	meta := map[string]any{"operation": "reserve"}
	if quotaErr, ok := errors.AsType[*AccountQuotaExceededError](err); ok {
		p.metrics.quotaDenied.Add(1)
		meta["resource"] = quotaErr.Resource
		meta["limit"] = quotaErr.Limit
		meta["used"] = quotaErr.Used
		meta["requested"] = quotaErr.Requested
		p.auditQuota(c, "turn", "denied", meta)
		return "quota_denied", p.replyText(c, formatAccountQuotaDeniedMessage(quotaErr))
	}
	switch {
	case errors.Is(err, ErrAccountQuotaCorrupt), errors.Is(err, ErrAccountQuotaIncompatible):
		p.metrics.quotaCorrupt.Add(1)
		p.logBounded("quota_corrupt", "ai: account quota record corrupt or incompatible", "operation", "quota_reserve")
		meta["error"] = "corrupt_or_incompatible"
		p.auditQuota(c, "turn", "error", meta)
		return "quota_corrupt", p.replyText(c, "账号配额状态损坏或不兼容，请联系管理员执行 /ai quota reset 后重试。")
	case errors.Is(err, ErrAccountQuotaBusy):
		p.logBounded("quota_busy", "ai: too many concurrent account quota reservations", "operation", "quota_reserve")
		meta["error"] = "busy"
		p.auditQuota(c, "turn", "error", meta)
		return "quota_busy", p.replyText(c, "账号配额并发请求过多，请稍后重试。")
	case errors.Is(err, ErrAccountQuotaConflict):
		p.metrics.quotaStorageErrors.Add(1)
		p.logBounded("quota_storage", "ai: account quota storage unavailable; request rejected", "operation", "quota_reserve")
		meta["error"] = "conflict"
		p.auditQuota(c, "turn", "error", meta)
		return "quota_storage", p.replyText(c, "账号配额存储暂时不可用，请稍后重试。")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "stopped", p.replyText(c, "已停止当前回复。")
	default:
		p.metrics.quotaStorageErrors.Add(1)
		p.logBounded("quota_storage", "ai: account quota storage unavailable; request rejected", "operation", "quota_reserve")
		meta["error"] = "storage_unavailable"
		p.auditQuota(c, "turn", "error", meta)
		return "quota_storage", p.replyText(c, "账号配额存储暂时不可用，请稍后重试。")
	}
}

func (p *Plugin) replyQuotaReservationError(c *engine.Context, err error) (string, error) {
	if errors.Is(err, ErrAccountQuotaReservationExpired) {
		p.metrics.quotaDenied.Add(1)
		p.auditQuota(c, "turn", "denied", map[string]any{"operation": "renew", "error": "reservation_expired"})
		return "quota_denied", p.replyText(c, "账号配额预留已过期或已重置，本次请求已取消，请重试。")
	}
	if errors.Is(err, ErrAccountQuotaCorrupt) || errors.Is(err, ErrAccountQuotaIncompatible) {
		p.metrics.quotaCorrupt.Add(1)
		p.logBounded("quota_corrupt", "ai: account quota record corrupt or incompatible", "operation", "quota_renew")
		p.auditQuota(c, "turn", "error", map[string]any{"operation": "renew", "error": "corrupt_or_incompatible"})
		return "quota_corrupt", p.replyText(c, "账号配额状态损坏或不兼容，请联系管理员执行 /ai quota reset 后重试。")
	}
	p.handleQuotaSettleError("turn_renew", err)
	p.auditQuota(c, "turn", "error", map[string]any{"operation": "renew", "error": "storage_unavailable"})
	return "quota_storage", p.replyText(c, "账号配额存储暂时不可用，请稍后重试。")
}

func (p *Plugin) accountQuotaOverrunReply() string {
	return "账号配额不足：本次模型用量超过账号配额预留上限，结果未写入会话，请联系管理员调整 /ai quota。"
}

func formatAccountQuotaDeniedMessage(err *AccountQuotaExceededError) string {
	if err == nil {
		return "账号配额不足：账号配额已用完，请联系管理员调整 /ai quota。"
	}
	switch err.Resource {
	case "cost":
		return fmt.Sprintf("账号配额不足：当前账号费用配额 %.4f，已用 %.4f，本次至少需要 %.4f，请联系管理员调整 /ai quota。",
			err.Limit, err.Used, err.Requested)
	case "requests":
		return fmt.Sprintf("账号配额不足：当前账号请求配额每窗口最多 %.0f 次，已用 %.0f 次，请联系管理员调整 /ai quota。",
			err.Limit, err.Used)
	case "tool_calls":
		return fmt.Sprintf("账号工具调用配额不足：每窗口最多 %.0f 次，已用 %.0f 次，请联系管理员调整 /ai quota。",
			err.Limit, err.Used)
	default:
		return fmt.Sprintf("账号配额不足：当前账号 token 配额 %.0f，已用 %.0f，本次至少需要 %.0f，请联系管理员调整 /ai quota。",
			err.Limit, err.Used, err.Requested)
	}
}

func (p *Plugin) replyReservationError(c *engine.Context, err error) (string, error) {
	if errors.Is(err, ErrBudgetReservationExpired) {
		p.metrics.budgetDenied.Add(1)
		return "budget_denied", p.replyText(c, "会话预算预留已过期，本次请求已取消，请重试。")
	}
	p.handleBudgetSettleError(err)
	return "budget_storage", p.replyText(c, "会话预算存储暂时不可用，请稍后重试。")
}

// reservationProviderTTL 覆盖单次 provider 调用的超时+重试退避上界；多轮/工具
// 循环会在每轮操作前 Renew 延长，崩溃进程的遗留预留仍有界过期。
func (p *Plugin) reservationProviderTTL() time.Duration {
	timeout := p.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	attempts := p.retry.maxAttempts
	if attempts <= 0 {
		attempts = defaultRetryMaxAttempts
	}
	if attempts > maxRetryAttempts {
		attempts = maxRetryAttempts
	}
	maxDelay := p.retry.maxDelay
	if maxDelay <= 0 {
		maxDelay = defaultRetryMaxDelay
	}
	maxRetryAfter := p.retry.maxRetryAfter
	if maxRetryAfter <= 0 {
		maxRetryAfter = defaultRetryMaxRetryAfter
	}
	wait := max(maxDelay, maxRetryAfter)
	ttl := time.Duration(attempts)*timeout + time.Duration(attempts)*wait + time.Minute
	return max(ttl, defaultReservationTTL)
}

func (p *Plugin) reservationToolTTL() time.Duration {
	timeout := p.toolTimeout
	if timeout <= 0 {
		timeout = defaultToolTimeout
	}
	if timeout > maxToolTimeout {
		timeout = maxToolTimeout
	}
	return max(timeout+time.Minute, defaultReservationTTL)
}

func (p *Plugin) replyReserveError(c *engine.Context, err error) (string, error) {
	if rateErr, ok := errors.AsType[*RateLimitError](err); ok {
		p.metrics.rateLimited.Add(1)
		msg := fmt.Sprintf("速率限制：当前会话每 %s 最多 %d 次请求，请在 %s 后重试。",
			formatHumanDuration(rateErr.Window), rateErr.Limit, formatHumanDuration(rateErr.RetryAfter))
		return "rate_limited", p.replyText(c, msg)
	}
	if budgetErr, ok := errors.AsType[*BudgetExceededError](err); ok {
		p.metrics.budgetDenied.Add(1)
		return "budget_denied", p.replyText(c, formatBudgetDeniedMessage(budgetErr))
	}
	switch {
	case errors.Is(err, ErrBudgetCorrupt), errors.Is(err, ErrBudgetIncompatible):
		p.metrics.corruptBudgets.Add(1)
		p.logBounded("budget_corrupt", "ai: budget record corrupt or incompatible", "operation", "budget_reserve")
		return "budget_corrupt", p.replyText(c, "会话预算状态损坏或不兼容，请联系管理员执行 /ai policy reset-usage 后重试。")
	case errors.Is(err, ErrBudgetBusy):
		p.logBounded("budget_busy", "ai: too many concurrent reservations", "operation", "budget_reserve")
		return "budget_busy", p.replyText(c, "当前会话并发请求过多，请稍后重试。")
	case errors.Is(err, context.Canceled):
		return "stopped", p.replyText(c, "已停止当前回复。")
	default:
		p.metrics.storageErrors.Add(1)
		p.logBounded("budget_storage", "ai: budget storage unavailable; request rejected", "operation", "budget_reserve")
		return "budget_storage", p.replyText(c, "会话预算存储暂时不可用，请稍后重试。")
	}
}

func formatBudgetDeniedMessage(err *BudgetExceededError) string {
	if err == nil {
		return "预算不足：当前会话预算已用完，请联系管理员调整 /ai policy budget。"
	}
	if err.Resource == "cost" {
		return fmt.Sprintf("预算不足：当前会话费用预算 %.4f，已用 %.4f，本次至少需要 %.4f，请联系管理员调整 /ai policy budget。",
			err.Limit, err.Used, err.Requested)
	}
	return fmt.Sprintf("预算不足：当前会话 token 预算 %.0f，已用 %.0f，本次至少需要 %.0f，请联系管理员调整 /ai policy budget。",
		err.Limit, err.Used, err.Requested)
}

func (p *Plugin) budgetOverrunReply(policy ChatPolicy) string {
	if policy.BudgetCost > 0 {
		return "预算不足：本次模型用量超过会话费用预留上限，结果未写入会话，请联系管理员调整 /ai policy budget。"
	}
	return "预算不足：本次模型用量超过会话 token 预留上限，结果未写入会话，请联系管理员调整 /ai policy budget。"
}

func formatHumanDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	rounded := d.Round(time.Millisecond)
	if rounded >= time.Second {
		rounded = rounded.Round(time.Second)
	}
	return rounded.String()
}

func estimateRoundTokens(req coreai.Request, resp coreai.Response) int64 {
	if resp.Usage.TotalTokens > 0 {
		return int64(resp.Usage.TotalTokens)
	}
	if resp.Usage.PromptTokens+resp.Usage.CompletionTokens > 0 {
		return int64(resp.Usage.PromptTokens + resp.Usage.CompletionTokens)
	}
	total := estimateRequestTokens(req) + estimateTextTokens(resp.Message.Content)
	for _, call := range resp.Message.ToolCalls {
		total += estimateTextTokens(call.Name) + estimateTextTokens(string(call.Arguments)) + 1
	}
	if total < 1 {
		total = 1
	}
	return total
}

func finalDisplayText(content string) string {
	if strings.TrimSpace(content) == "" {
		return "（模型没有返回内容）"
	}
	return content
}

func toolResultSessionText(content string, parts []coreai.ContentPart) string {
	if strings.TrimSpace(content) != "" {
		return content
	}
	var texts []string
	for _, part := range parts {
		if part.Type == coreai.PartText && strings.TrimSpace(part.Text) != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (p *Plugin) runProviderLoop(ctx context.Context, c *engine.Context, req coreai.Request, chatID string, policy ChatPolicy, runID string, reservation *BudgetReservation, quotaReservation *AccountQuotaReservation) turnOutcome {
	authorizer := coreai.AuthorizerFunc(func(authCtx context.Context, permission string) bool {
		if p.engine == nil {
			return false
		}
		return p.engine.Authorize(authCtx, c.Event(), permission)
	})
	ev := c.Event()
	outcome := turnOutcome{}
	appendEntry := func(entry SessionEntry) {
		outcome.entries = append(outcome.entries, entry)
	}
	for round := 0; ; round++ {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				outcome.stopped = true
				return outcome
			}
			outcome.providerErr = err
			return outcome
		}
		if reservation != nil {
			if err := reservation.Renew(ctx, p.reservationProviderTTL()); err != nil {
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						outcome.stopped = true
						return outcome
					}
					outcome.providerErr = ctx.Err()
					return outcome
				}
				outcome.budgetErr = err
				return outcome
			}
		}
		if quotaReservation != nil {
			if err := quotaReservation.Renew(ctx, p.reservationProviderTTL()); err != nil {
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						outcome.stopped = true
						return outcome
					}
					outcome.providerErr = ctx.Err()
					return outcome
				}
				outcome.quotaErr = err
				return outcome
			}
		}
		resp, err := p.complete(ctx, c, req, fmt.Sprintf("ai-%d", round))
		if err != nil {
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				outcome.stopped = true
				return outcome
			}
			outcome.providerErr = err
			return outcome
		}
		outcome.usageTokens += estimateRoundTokens(req, resp)
		if len(resp.Message.ToolCalls) == 0 {
			outcome.finalContent = resp.Message.Content
			display := finalDisplayText(p.redact(resp.Message.Content))
			appendEntry(SessionEntry{
				ID:      runID + ":assistant",
				EventID: ev.ID,
				Role:    roleAssistant,
				Content: display,
				Time:    p.nowTime(),
			})
			return outcome
		}
		if round >= p.maxToolRounds {
			outcome.maxRounds = true
			return outcome
		}
		assistantMessage := coreai.Message{
			Role:           coreai.RoleAssistant,
			Content:        resp.Message.Content,
			Reasoning:      resp.Message.Reasoning,
			ToolCalls:      append([]coreai.ToolCall(nil), resp.Message.ToolCalls...),
			ThinkingBlocks: append([]coreai.ThinkingBlock(nil), resp.Message.ThinkingBlocks...),
		}
		req.Messages = append(req.Messages, assistantMessage)
		if content := strings.TrimSpace(p.redact(resp.Message.Content)); content != "" {
			appendEntry(SessionEntry{
				ID:      fmt.Sprintf("%s:round:%d:assistant", runID, round),
				EventID: ev.ID,
				Role:    roleAssistant,
				Content: content,
				Time:    p.nowTime(),
			})
		}
		for i, call := range resp.Message.ToolCalls {
			if err := ctx.Err(); err != nil {
				if errors.Is(err, context.Canceled) {
					outcome.stopped = true
					outcome.entries = nil
					return outcome
				}
				outcome.providerErr = err
				outcome.entries = nil
				return outcome
			}
			if i >= maxToolCallsPerRound {
				req.Messages = append(req.Messages, coreai.Message{
					Role:       coreai.RoleTool,
					Name:       call.Name,
					ToolCallID: call.ID,
					Content:    "超过单轮工具调用上限，未执行。",
				})
				continue
			}
			if reservation != nil {
				if err := reservation.Renew(ctx, p.reservationToolTTL()); err != nil {
					outcome.entries = nil
					if ctx.Err() != nil {
						if errors.Is(ctx.Err(), context.Canceled) {
							outcome.stopped = true
							return outcome
						}
						outcome.providerErr = ctx.Err()
						return outcome
					}
					outcome.budgetErr = err
					return outcome
				}
			}
			if quotaReservation != nil {
				if err := quotaReservation.Renew(ctx, p.reservationToolTTL()); err != nil {
					outcome.entries = nil
					if ctx.Err() != nil {
						if errors.Is(ctx.Err(), context.Canceled) {
							outcome.stopped = true
							return outcome
						}
						outcome.providerErr = ctx.Err()
						return outcome
					}
					outcome.quotaErr = err
					return outcome
				}
			}
			toolOutcome := p.runToolCall(ctx, c, call, authorizer)
			content := p.redact(toolOutcome.Content)
			parts := p.redactParts(toolOutcome.Parts)
			req.Messages = append(req.Messages, coreai.Message{
				Role:       coreai.RoleTool,
				Name:       call.Name,
				ToolCallID: call.ID,
				Content:    content,
				Parts:      parts,
			})
			if err := ctx.Err(); err != nil {
				outcome.entries = nil
				if errors.Is(err, context.Canceled) {
					outcome.stopped = true
					return outcome
				}
				outcome.providerErr = err
				return outcome
			}
			if toolContent := strings.TrimSpace(toolResultSessionText(content, parts)); toolContent != "" {
				appendEntry(SessionEntry{
					ID:         fmt.Sprintf("%s:tool:%d:%d", runID, round, i),
					EventID:    ev.ID,
					Role:       roleTool,
					ToolName:   call.Name,
					ToolCallID: call.ID,
					Content:    toolContent,
					Time:       p.nowTime(),
				})
			}
		}
	}
}
