package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// handleSessionCommand 处理 /ai reset|undo|retry|stop|summary。
// 所有会话控制命令都要求 ai.use 权限并写入 ai.session 审计（含 denied）。
func (p *Plugin) handleSessionCommand(c *engine.Context, sub string) error {
	sub = strings.ToLower(strings.TrimSpace(sub))
	if !p.allowed(c, permissionUse) {
		p.auditSession(c, sub, "denied", map[string]any{"reason": "permission"})
		return p.replyText(c, "权限不足：需要 ai.use 权限。")
	}
	ev := c.Event()
	switch sub {
	case "reset":
		return p.handleSessionReset(c, ev.Chat.ID)
	case "undo":
		return p.handleSessionUndo(c, ev.Chat.ID)
	case "retry":
		return p.handleSessionRetry(c, ev.Chat.ID)
	case "stop":
		return p.handleSessionStop(c, ev.Chat.ID)
	case "summary":
		return p.handleSessionSummary(c, ev.Chat.ID)
	default:
		p.auditSession(c, sub, "error", map[string]any{"error": "unknown_subcommand"})
		return p.replyText(c, "未知会话命令："+sub)
	}
}

func (p *Plugin) handleSessionReset(c *engine.Context, chatID string) error {
	if p.sessions == nil {
		p.auditSession(c, "reset", "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话存储不可用。")
	}
	result, err := p.sessions.Reset(c.Context(), chatID)
	if err != nil {
		p.handleSessionReadError("reset", err)
		p.auditSession(c, "reset", "error", map[string]any{"error": sessionErrorCode(err)})
		return p.replyText(c, sessionCommandErrorReply(err))
	}
	p.metrics.resets.Add(1)
	p.auditSession(c, "reset", "ok", map[string]any{"removed": result.RemovedEntries})
	if result.RemovedEntries == 0 {
		return p.replyText(c, "会话已重置（当前没有记录）。")
	}
	return p.replyText(c, fmt.Sprintf("会话已重置（已清除 %d 条记录）。", result.RemovedEntries))
}

func (p *Plugin) handleSessionUndo(c *engine.Context, chatID string) error {
	if p.sessions == nil {
		p.auditSession(c, "undo", "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话存储不可用。")
	}
	removed, err := p.sessions.Undo(c.Context(), chatID)
	if err != nil {
		if errors.Is(err, ErrNothingToUndo) || errors.Is(err, ErrSessionNotFound) {
			p.auditSession(c, "undo", "error", map[string]any{"error": "nothing_to_undo"})
			return p.replyText(c, "当前会话没有可撤销的用户消息。")
		}
		p.handleSessionReadError("undo", err)
		p.auditSession(c, "undo", "error", map[string]any{"error": sessionErrorCode(err)})
		return p.replyText(c, sessionCommandErrorReply(err))
	}
	p.metrics.undos.Add(1)
	p.auditSession(c, "undo", "ok", map[string]any{"removed": removed})
	return p.replyText(c, fmt.Sprintf("已撤销最近一轮对话（%d 条记录）。", removed))
}

func (p *Plugin) handleSessionRetry(c *engine.Context, chatID string) error {
	if p.sessions == nil {
		p.auditSession(c, "retry", "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话存储不可用。")
	}
	policy, stored := p.effectivePolicy(c.Context(), chatID)
	status, err := p.runChatTurn(c, chatID, policy, stored, chatTurnOptions{prepareRetry: true})
	p.metrics.retries.Add(1)
	if status == "nothing_to_retry" {
		p.auditSession(c, "retry", "error", map[string]any{"error": "nothing_to_retry"})
		return err
	}
	if err != nil {
		p.auditSession(c, "retry", "error", map[string]any{"error": "reply_failed"})
		return err
	}
	switch status {
	case "ok", "max_rounds":
		p.auditSession(c, "retry", "ok", map[string]any{"outcome": status})
	case "stopped":
		p.auditSession(c, "retry", "error", map[string]any{"error": "stopped"})
	case "provider_error":
		p.auditSession(c, "retry", "error", map[string]any{"error": "provider_error"})
	case "budget_denied", "rate_limited", "budget_storage", "budget_corrupt", "budget_busy",
		"quota_denied", "quota_storage", "quota_corrupt", "quota_busy":
		p.auditSession(c, "retry", "error", map[string]any{"error": status})
	case "unavailable":
		p.auditSession(c, "retry", "error", map[string]any{"error": "unavailable"})
	default:
		p.auditSession(c, "retry", "ok", map[string]any{"outcome": status})
	}
	return err
}

func (p *Plugin) handleSessionStop(c *engine.Context, chatID string) error {
	stopped := p.stopActiveRuns(chatID)
	cancelledApprovals := p.cancelApprovalsForChat(chatID)
	p.metrics.stops.Add(1)
	p.auditSession(c, "stop", "ok", map[string]any{"stopped": stopped, "cancelled_approvals": cancelledApprovals})
	if stopped == 0 && cancelledApprovals == 0 {
		return p.replyText(c, "当前会话没有进行中的请求。")
	}
	if cancelledApprovals > 0 && stopped == 0 {
		return p.replyText(c, fmt.Sprintf("已取消 %d 个待审批的工具调用。", cancelledApprovals))
	}
	if cancelledApprovals > 0 {
		return p.replyText(c, fmt.Sprintf("已停止 %d 个进行中的请求，并取消 %d 个待审批的工具调用。", stopped, cancelledApprovals))
	}
	return p.replyText(c, fmt.Sprintf("已停止 %d 个进行中的请求。", stopped))
}

func (p *Plugin) handleSessionSummary(c *engine.Context, chatID string) error {
	if p.sessions == nil {
		p.auditSession(c, "summary", "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话存储不可用。")
	}
	rec, err := p.sessions.Load(c.Context(), chatID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			p.auditSession(c, "summary", "ok", map[string]any{"entries": 0})
			return p.replyText(c, "当前会话没有可总结的对话。")
		}
		p.handleSessionReadError("summary", err)
		p.auditSession(c, "summary", "error", map[string]any{"error": sessionErrorCode(err)})
		return p.replyText(c, sessionCommandErrorReply(err))
	}
	if len(rec.Entries) == 0 {
		p.auditSession(c, "summary", "ok", map[string]any{"entries": 0})
		return p.replyText(c, "当前会话没有可总结的对话。")
	}
	var userCount, assistantCount, toolCount int
	var lastUser, lastAssistant, lastTool string
	for _, entry := range rec.Entries {
		switch entry.Role {
		case roleUser:
			userCount++
			if snippet := summarySnippet(p, entry); snippet != "" {
				lastUser = snippet
			}
		case roleAssistant:
			assistantCount++
			if snippet := summarySnippet(p, entry); snippet != "" {
				lastAssistant = snippet
			}
		case roleTool:
			toolCount++
			if snippet := summarySnippet(p, entry); snippet != "" {
				if entry.ToolName != "" {
					lastTool = entry.ToolName + "：" + snippet
				} else {
					lastTool = snippet
				}
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "会话摘要（chat=%s）\n记录数=%d（user=%d assistant=%d tool=%d）",
		chatID, len(rec.Entries), userCount, assistantCount, toolCount)
	if lastUser != "" {
		fmt.Fprintf(&b, "\n最近用户：%s", lastUser)
	}
	if lastAssistant != "" {
		fmt.Fprintf(&b, "\n最近助手：%s", lastAssistant)
	}
	if lastTool != "" {
		fmt.Fprintf(&b, "\n最近工具：%s", lastTool)
	}
	p.metrics.summaries.Add(1)
	p.auditSession(c, "summary", "ok", map[string]any{
		"entries": len(rec.Entries), "user": userCount, "assistant": assistantCount, "tool": toolCount,
	})
	return p.replyText(c, b.String())
}

func summarySnippet(p *Plugin, entry SessionEntry) string {
	text := strings.TrimSpace(p.redact(entry.Content))
	if text == "" {
		return ""
	}
	if newHistoryFilter().unsafe(text) {
		return "[已过滤]"
	}
	return truncateRunes(text, 160)
}

func sessionErrorCode(err error) string {
	switch {
	case isSessionRecordError(err):
		return "corrupt_or_incompatible"
	case errors.Is(err, ErrSessionConflict):
		return "conflict"
	case errors.Is(err, ErrInvalidChatID):
		return "invalid_chat"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "storage_unavailable"
	}
}

func sessionCommandErrorReply(err error) string {
	switch {
	case isSessionRecordError(err):
		return "会话记录损坏或不兼容；已忽略，可执行 /ai reset 重置。"
	case errors.Is(err, ErrSessionConflict):
		return "会话状态并发更新冲突，请重试。"
	case errors.Is(err, ErrInvalidChatID):
		return "当前会话 ID 无效。"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "会话操作已取消。"
	default:
		return "会话存储暂时不可用，请稍后重试。"
	}
}

func (p *Plugin) auditSession(c *engine.Context, sub, status string, meta map[string]any) {
	if p == nil || p.audit == nil || c == nil {
		return
	}
	ev := c.Event()
	recordMeta := p.redactedMeta(meta)
	recordMeta["subcommand"] = sub
	recordMeta["status"] = status
	p.audit(plugin.AuditRecord{
		Time:    p.nowTime(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "ai.session",
		Content: sub,
		Account: ev.AccountRef().Key(),
		Meta:    recordMeta,
	})
}

func (p *Plugin) auditPolicy(c *engine.Context, sub, status string, meta map[string]any) {
	if p == nil || p.audit == nil || c == nil {
		return
	}
	ev := c.Event()
	recordMeta := p.redactedMeta(meta)
	recordMeta["subcommand"] = sub
	recordMeta["status"] = status
	p.audit(plugin.AuditRecord{
		Time:    p.nowTime(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "ai.policy",
		Content: sub,
		Account: ev.AccountRef().Key(),
		Meta:    recordMeta,
	})
}

func (p *Plugin) auditQuota(c *engine.Context, sub, status string, meta map[string]any) {
	if p == nil || p.audit == nil || c == nil {
		return
	}
	p.auditQuotaEvent(c.Event(), sub, status, meta)
}

func (p *Plugin) auditQuotaEvent(ev event.Event, sub, status string, meta map[string]any) {
	if p == nil || p.audit == nil {
		return
	}
	recordMeta := p.redactedMeta(meta)
	recordMeta["subcommand"] = sub
	recordMeta["status"] = status
	p.audit(plugin.AuditRecord{
		Time:    p.nowTime(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "ai.quota",
		Content: sub,
		Account: ev.AccountRef().Key(),
		Meta:    recordMeta,
	})
}

func (p *Plugin) handleToolQuotaReserveError(ev event.Event, toolName string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	meta := map[string]any{"operation": "tool_reserve", "tool": strings.TrimSpace(toolName)}
	if quotaErr, ok := errors.AsType[*AccountQuotaExceededError](err); ok {
		p.metrics.quotaDenied.Add(1)
		meta["resource"] = quotaErr.Resource
		meta["limit"] = quotaErr.Limit
		meta["used"] = quotaErr.Used
		meta["requested"] = quotaErr.Requested
		p.auditQuotaEvent(ev, "tool", "denied", meta)
		return
	}
	switch {
	case errors.Is(err, ErrAccountQuotaCorrupt), errors.Is(err, ErrAccountQuotaIncompatible):
		p.metrics.quotaCorrupt.Add(1)
		p.logBounded("quota_corrupt", "ai: account quota record corrupt or incompatible", "operation", "quota_tool_reserve")
		meta["error"] = "corrupt_or_incompatible"
	case errors.Is(err, ErrAccountQuotaBusy):
		meta["error"] = "busy"
		p.logBounded("quota_busy", "ai: too many concurrent account quota reservations", "operation", "quota_tool_reserve")
	default:
		p.metrics.quotaStorageErrors.Add(1)
		p.logBounded("quota_storage", "ai: account quota storage unavailable; tool rejected", "operation", "quota_tool_reserve")
		meta["error"] = "storage_unavailable"
	}
	p.auditQuotaEvent(ev, "tool", "error", meta)
}

func (p *Plugin) redactedMeta(meta map[string]any) map[string]any {
	out := make(map[string]any, len(meta)+2)
	for key, value := range meta {
		if text, ok := value.(string); ok {
			out[key] = p.redact(text)
		} else {
			out[key] = value
		}
	}
	return out
}

func policySnapshotMeta(policy ChatPolicy) map[string]any {
	meta := map[string]any{
		"enabled":       policy.Enabled,
		"history_mode":  policy.HistoryMode,
		"history_limit": policy.HistoryLimit,
		"budget_tokens": policy.BudgetTokens,
		"budget_cost":   policy.BudgetCost,
		"rate_limit":    policy.RateLimit,
		"rate_window":   policy.RateWindow,
	}
	if policy.Model != "" {
		meta["model"] = policy.Model
	}
	return meta
}

func policyErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrModelNotAllowed):
		return "model_not_allowed"
	case errors.Is(err, ErrInvalidPolicy):
		return "invalid_policy"
	case errors.Is(err, ErrPolicyStorage):
		return "storage_unavailable"
	case errors.Is(err, ErrPolicyConflict):
		return "conflict"
	case errors.Is(err, ErrInvalidChatID):
		return "invalid_chat"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "error"
	}
}

func policyCommandErrorReply(p *Plugin, err error) string {
	switch {
	case errors.Is(err, ErrModelNotAllowed):
		return "模型不在管理员 allowed_models 白名单中；请先在配置 session.allowed_models 加入后 reload/重启。"
	case errors.Is(err, ErrInvalidPolicy):
		return "会话策略无效：" + p.redactError(err)
	case errors.Is(err, ErrPolicyStorage), errors.Is(err, ErrPolicyConflict):
		return "会话策略存储暂时不可用，请稍后重试。"
	case errors.Is(err, ErrInvalidChatID):
		return "当前会话 ID 无效。"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "会话策略操作已取消。"
	default:
		return "会话策略更新失败，请稍后重试。"
	}
}

const policyUsageText = "/ai policy [show|enable|disable|history <mode> <limit>|history-limit <n>|model <name|default>|budget <tokens> [cost]|budget-tokens <n>|budget-cost <x>|rate <limit> [window]|rate-window <window>|usage|reset|reset-usage|cleanup|erase]"

// handlePolicy 处理管理员按会话策略命令（权限由 handleAdmin 校验）。
func (p *Plugin) handlePolicy(c *engine.Context, args []string) error {
	ev := c.Event()
	chatID := ev.Chat.ID
	sub := "show"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	switch sub {
	case "", "show", "status":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		return p.handlePolicyShow(c, chatID)
	case "usage", "stats":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		return p.handlePolicyUsage(c, chatID)
	case "enable":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.Enabled = true
			return nil
		}, func(policy ChatPolicy) string {
			return "会话策略已启用（enabled=true）；后续 /ai 对话将按策略持久化/注入历史。"
		})
	case "disable":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.Enabled = false
			return nil
		}, func(policy ChatPolicy) string {
			return "会话策略已停用（enabled=false）；该会话不再持久化或注入会话历史（/ai stop 仍可用）。"
		})
	case "history", "history-mode", "mode":
		if len(rest) < 1 || len(rest) > 2 {
			return p.policyUsageError(c, sub, "usage")
		}
		mode, err := normalizeHistoryMode(rest[0])
		if err != nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "历史模式必须是 session|messagelog|hybrid|off。")
		}
		limit := -1
		if len(rest) == 2 {
			parsed, perr := strconv.Atoi(strings.TrimSpace(rest[1]))
			if perr != nil || parsed < 0 || parsed > maxHistoryLimit {
				p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
				return p.replyText(c, fmt.Sprintf("history_limit 必须是 0..%d 的整数。", maxHistoryLimit))
			}
			limit = parsed
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.HistoryMode = mode
			if limit >= 0 {
				policy.HistoryLimit = limit
			}
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话历史策略已更新：mode=%s limit=%d", policy.HistoryMode, policy.HistoryLimit)
		})
	case "limit", "history-limit":
		if len(rest) != 1 {
			return p.policyUsageError(c, sub, "usage")
		}
		limit, err := strconv.Atoi(strings.TrimSpace(rest[0]))
		if err != nil || limit < 0 || limit > maxHistoryLimit {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, fmt.Sprintf("history_limit 必须是 0..%d 的整数。", maxHistoryLimit))
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.HistoryLimit = limit
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话历史注入上限已更新：limit=%d", policy.HistoryLimit)
		})
	case "model":
		if len(rest) != 1 {
			return p.policyUsageError(c, sub, "usage")
		}
		name := strings.TrimSpace(rest[0])
		lower := strings.ToLower(name)
		clear := lower == "default" || lower == "reset" || lower == "none" || lower == "clear"
		if !clear {
			if name == "" || len([]rune(name)) > maxSessionModelNameRunes {
				p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
				return p.replyText(c, "模型名无效。")
			}
			if !p.modelAllowed(name) {
				p.auditPolicy(c, sub, "error", map[string]any{"error": "model_not_allowed"})
				return p.replyText(c, policyCommandErrorReply(p, ErrModelNotAllowed))
			}
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			if clear {
				policy.Model = ""
				return nil
			}
			if !p.modelAllowed(name) {
				return fmt.Errorf("%w: %s", ErrModelNotAllowed, name)
			}
			policy.Model = name
			return nil
		}, func(policy ChatPolicy) string {
			if policy.Model == "" {
				return "已清除会话模型覆盖（使用配置/运行期模型）。"
			}
			return "会话模型覆盖已设置：" + policy.Model
		})
	case "budget":
		if len(rest) < 1 || len(rest) > 2 {
			return p.policyUsageError(c, sub, "usage")
		}
		tokens, err := parseBudgetTokens(rest[0])
		if err != nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "预算 token 必须是非负整数（0=不限）。")
		}
		cost := 0.0
		if len(rest) == 2 {
			parsed, cerr := parseBudgetCost(rest[1])
			if cerr != nil {
				p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
				return p.replyText(c, "预算费用必须是非负有限数值（0=不限）。")
			}
			cost = parsed
		}
		if cost > 0 && p.sessionCfg.costPer1KTokens <= 0 {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "未配置 session.cost_per_1k_tokens，无法启用费用预算。")
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.BudgetTokens = tokens
			policy.BudgetCost = cost
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话预算已更新：tokens=%d cost=%.4f", policy.BudgetTokens, policy.BudgetCost)
		})
	case "budget-tokens", "tokens":
		if len(rest) != 1 {
			return p.policyUsageError(c, sub, "usage")
		}
		tokens, err := parseBudgetTokens(rest[0])
		if err != nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "预算 token 必须是非负整数（0=不限）。")
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.BudgetTokens = tokens
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话 token 预算已更新：%d", policy.BudgetTokens)
		})
	case "budget-cost", "cost":
		if len(rest) != 1 {
			return p.policyUsageError(c, sub, "usage")
		}
		cost, err := parseBudgetCost(rest[0])
		if err != nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "预算费用必须是非负有限数值（0=不限）。")
		}
		if cost > 0 && p.sessionCfg.costPer1KTokens <= 0 {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, "未配置 session.cost_per_1k_tokens，无法启用费用预算。")
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.BudgetCost = cost
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话费用预算已更新：%.4f", policy.BudgetCost)
		})
	case "rate", "rate-limit":
		if len(rest) < 1 || len(rest) > 2 {
			return p.policyUsageError(c, sub, "usage")
		}
		limit, err := strconv.Atoi(strings.TrimSpace(rest[0]))
		if err != nil || limit < 0 || limit > maxSessionRateLimit {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, fmt.Sprintf("rate_limit 必须是 0..%d 的整数（0=不限）。", maxSessionRateLimit))
		}
		window := ""
		if len(rest) == 2 {
			parsed, werr := parseRateWindowArg(rest[1])
			if werr != nil {
				p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
				return p.replyText(c, fmt.Sprintf("rate_window 必须是 (0, %s] 的时长（如 30s/1m）。", maxSessionRateWindow))
			}
			window = parsed.String()
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.RateLimit = limit
			if window != "" {
				policy.RateWindow = window
			}
			return nil
		}, func(policy ChatPolicy) string {
			return fmt.Sprintf("会话限速已更新：limit=%d window=%s", policy.RateLimit, policy.RateWindow)
		})
	case "rate-window", "window":
		if len(rest) != 1 {
			return p.policyUsageError(c, sub, "usage")
		}
		window, err := parseRateWindowArg(rest[0])
		if err != nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "invalid_policy"})
			return p.replyText(c, fmt.Sprintf("rate_window 必须是 (0, %s] 的时长（如 30s/1m）。", maxSessionRateWindow))
		}
		return p.updatePolicy(c, sub, nil, func(policy *ChatPolicy) error {
			policy.RateWindow = window.String()
			return nil
		}, func(policy ChatPolicy) string {
			return "会话限速窗口已更新：" + policy.RateWindow
		})
	case "reset", "defaults":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		if p.policies == nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "unavailable"})
			return p.replyText(c, "会话策略存储不可用。")
		}
		if _, err := p.policies.Reset(c.Context(), chatID); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.metrics.storageErrors.Add(1)
				p.logBounded("policy_storage", "ai: policy storage unavailable", "operation", "policy_reset")
			}
			p.auditPolicy(c, sub, "error", map[string]any{"error": policyErrorCode(err)})
			return p.replyText(c, policyCommandErrorReply(p, err))
		}
		p.metrics.policyUpdates.Add(1)
		p.auditPolicy(c, sub, "ok", map[string]any{"reset": true})
		return p.replyText(c, "会话策略已恢复全局默认。")
	case "reset-usage", "clear-usage":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		if p.budgets == nil {
			p.auditPolicy(c, sub, "error", map[string]any{"error": "unavailable"})
			return p.replyText(c, "会话预算存储不可用。")
		}
		if _, err := p.budgets.Reset(c.Context(), chatID); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.metrics.storageErrors.Add(1)
				p.logBounded("budget_storage", "ai: budget storage unavailable", "operation", "budget_reset")
			}
			p.auditPolicy(c, sub, "error", map[string]any{"error": "storage_unavailable"})
			return p.replyText(c, "会话预算存储暂时不可用，请稍后重试。")
		}
		p.auditPolicy(c, sub, "ok", map[string]any{"reset": true})
		return p.replyText(c, "会话预算/限速用量已重置。")
	case "cleanup":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		outcome, err := p.CleanupExpired(c.Context())
		if err != nil {
			p.metrics.storageErrors.Add(1)
			p.logBounded("cleanup", "ai: session retention cleanup incomplete", "operation", "cleanup_command")
			p.auditPolicy(c, sub, "error", map[string]any{"error": "storage_unavailable"})
			return p.replyText(c, "会话保留清理未完成（存储暂时不可用），可稍后重试。")
		}
		p.auditPolicy(c, sub, "ok", map[string]any{
			"sessions_deleted": outcome.Sessions.SessionsDeleted,
			"corrupt_deleted":  outcome.Sessions.CorruptDeleted,
			"budget_deleted":   outcome.Budget.Deleted,
		})
		return p.replyText(c, fmt.Sprintf("会话保留清理完成：sessions=%d corrupt=%d budgets=%d",
			outcome.Sessions.SessionsDeleted, outcome.Sessions.CorruptDeleted, outcome.Budget.Deleted))
	case "erase":
		if len(rest) > 0 {
			return p.policyUsageError(c, sub, "usage")
		}
		if err := p.EraseChatData(c.Context(), chatID); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.metrics.storageErrors.Add(1)
				p.logBounded("session_storage", "ai: erase chat data incomplete", "operation", "policy_erase")
			}
			p.auditPolicy(c, sub, "error", map[string]any{"error": "storage_unavailable"})
			return p.replyText(c, "擦除当前会话数据未完成，请稍后重试。")
		}
		p.auditPolicy(c, sub, "ok", map[string]any{"erased": true})
		return p.replyText(c, "已擦除当前会话数据（会话、策略与预算记录）。")
	default:
		return p.policyUsageError(c, sub, "unknown_subcommand")
	}
}

func (p *Plugin) policyUsageError(c *engine.Context, sub, code string) error {
	p.auditPolicy(c, sub, "error", map[string]any{"error": code})
	return p.replyText(c, "用法："+policyUsageText)
}

func (p *Plugin) updatePolicy(c *engine.Context, sub string, meta map[string]any, mutate func(*ChatPolicy) error, reply func(ChatPolicy) string) error {
	if p.policies == nil {
		p.auditPolicy(c, sub, "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话策略存储不可用。")
	}
	ev := c.Event()
	updated, err := p.policies.Update(c.Context(), ev.Chat.ID, func(policy *ChatPolicy) error {
		if err := mutate(policy); err != nil {
			return err
		}
		policy.UpdatedBy = ev.Sender.ID
		return nil
	})
	if err != nil {
		if !errors.Is(err, ErrInvalidPolicy) && !errors.Is(err, ErrModelNotAllowed) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			p.metrics.storageErrors.Add(1)
			p.logBounded("policy_storage", "ai: policy storage unavailable", "operation", "policy_update")
		}
		p.auditPolicy(c, sub, "error", map[string]any{"error": policyErrorCode(err)})
		return p.replyText(c, policyCommandErrorReply(p, err))
	}
	p.metrics.policyUpdates.Add(1)
	auditMeta := policySnapshotMeta(updated)
	maps.Copy(auditMeta, meta)
	p.auditPolicy(c, sub, "ok", auditMeta)
	return p.replyText(c, reply(updated))
}

func (p *Plugin) handlePolicyShow(c *engine.Context, chatID string) error {
	policy, stored := p.effectivePolicy(c.Context(), chatID)
	usage, usageErr := p.Usage(c.Context(), chatID)
	auditMeta := policySnapshotMeta(policy)
	auditMeta["stored"] = stored
	auditMeta["allowed_models"] = len(p.sessionCfg.allowedModels)
	p.auditPolicy(c, "show", "ok", auditMeta)
	var b strings.Builder
	source := "global-default"
	if stored {
		source = "stored"
	}
	fmt.Fprintf(&b, "会话策略（chat=%s，来源=%s）\n", chatID, source)
	fmt.Fprintf(&b, "enabled=%t\nhistory_mode=%s history_limit=%d\n", policy.Enabled, policy.HistoryMode, policy.HistoryLimit)
	fmt.Fprintf(&b, "model=%s effective_model=%s allowed_models=%d\n", displayOrDash(policy.Model), p.resolveModel(policy), len(p.sessionCfg.allowedModels))
	fmt.Fprintf(&b, "budget_tokens=%d budget_cost=%.4f cost_per_1k_tokens=%.4f\n",
		policy.BudgetTokens, policy.BudgetCost, p.sessionCfg.costPer1KTokens)
	fmt.Fprintf(&b, "rate_limit=%d rate_window=%s\n", policy.RateLimit, policy.RateWindow)
	if usageErr != nil {
		b.WriteString("usage=unavailable\n")
	} else {
		fmt.Fprintf(&b, "usage_tokens=%d usage_cost=%.4f rate_window_count=%d pending=%d\n",
			usage.TokensUsed, usage.CostUsed, usage.WindowCount, usage.PendingCount)
	}
	return p.replyText(c, strings.TrimSpace(b.String()))
}

func (p *Plugin) handlePolicyUsage(c *engine.Context, chatID string) error {
	usage, err := p.Usage(c.Context(), chatID)
	if err != nil {
		p.auditPolicy(c, "usage", "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "会话预算/限速状态不可用或已损坏，可执行 /ai policy reset-usage。")
	}
	p.auditPolicy(c, "usage", "ok", map[string]any{
		"tokens_used": usage.TokensUsed, "cost_used": usage.CostUsed,
		"window_count": usage.WindowCount, "pending": usage.PendingCount,
	})
	return p.replyText(c, fmt.Sprintf("会话用量：tokens=%d cost=%.4f window_count=%d pending=%d",
		usage.TokensUsed, usage.CostUsed, usage.WindowCount, usage.PendingCount))
}

func displayOrDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func parseBudgetTokens(raw string) (int64, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "unlimited" || value == "none" {
		return 0, nil
	}
	tokens, err := strconv.ParseInt(value, 10, 64)
	if err != nil || tokens < 0 || tokens > maxSessionBudgetTokens {
		return 0, fmt.Errorf("%w: budget_tokens must be in [0, %d]", ErrInvalidPolicy, int64(maxSessionBudgetTokens))
	}
	return tokens, nil
}

func parseBudgetCost(raw string) (float64, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "unlimited" || value == "none" {
		return 0, nil
	}
	cost, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 || cost > maxSessionBudgetCost {
		return 0, fmt.Errorf("%w: budget_cost must be finite and in [0, %v]", ErrInvalidPolicy, maxSessionBudgetCost)
	}
	return cost, nil
}

func parseRateWindowArg(raw string) (time.Duration, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, fmt.Errorf("%w: empty rate_window", ErrInvalidPolicy)
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		if seconds, aerr := strconv.Atoi(value); aerr == nil {
			d = time.Duration(seconds) * time.Second
		} else {
			return 0, fmt.Errorf("%w: invalid rate_window", ErrInvalidPolicy)
		}
	}
	if d <= 0 || d > maxSessionRateWindow {
		return 0, fmt.Errorf("%w: rate_window must be in (0, %s]", ErrInvalidPolicy, maxSessionRateWindow)
	}
	return d, nil
}

const quotaUsageText = "/ai quota [show|usage|enable|disable|limits <tokens> <cost> <requests> <tool_calls> [window]|tokens <n>|cost <x>|requests <n>|tools <n>|window <w>|reset|reset-limits|reset-usage|cleanup|erase]"

func quotaSnapshotMeta(policy AccountQuotaPolicy) map[string]any {
	return map[string]any{
		"enabled":        policy.Enabled,
		"window":         policy.Window,
		"max_tokens":     policy.MaxTokens,
		"max_cost":       policy.MaxCost,
		"max_requests":   policy.MaxRequests,
		"max_tool_calls": policy.MaxToolCalls,
	}
}

func quotaUsageMeta(status AccountQuotaStatus) map[string]any {
	meta := quotaSnapshotMeta(status.Policy)
	meta["policy_source"] = status.PolicySource
	meta["tokens_used"] = status.Usage.TokensUsed
	meta["cost_used"] = status.Usage.CostUsed
	meta["requests_used"] = status.Usage.RequestsUsed
	meta["tool_calls_used"] = status.Usage.ToolCallsUsed
	meta["pending"] = status.Usage.PendingCount
	return meta
}

func quotaErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrInvalidAccountQuota):
		return "invalid_quota"
	case errors.Is(err, ErrAccountQuotaCorrupt):
		return "corrupt"
	case errors.Is(err, ErrAccountQuotaIncompatible):
		return "incompatible"
	case errors.Is(err, ErrAccountQuotaStorage):
		return "storage_unavailable"
	case errors.Is(err, ErrAccountQuotaConflict):
		return "conflict"
	case errors.Is(err, ErrAccountQuotaExceeded):
		return "exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "error"
	}
}

func quotaCommandErrorReply(p *Plugin, err error) string {
	switch {
	case errors.Is(err, ErrInvalidAccountQuota):
		return "账号配额配置无效：" + p.redactError(err)
	case errors.Is(err, ErrAccountQuotaCorrupt), errors.Is(err, ErrAccountQuotaIncompatible):
		return "账号配额状态损坏或不兼容，请执行 /ai quota reset 或 /ai quota reset-usage 后重试。"
	case errors.Is(err, ErrAccountQuotaStorage), errors.Is(err, ErrAccountQuotaConflict):
		return "账号配额存储暂时不可用，请稍后重试。"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "账号配额操作已取消。"
	default:
		return "账号配额操作失败，请稍后重试。"
	}
}

func (p *Plugin) quotaUsageError(c *engine.Context, sub, code string) error {
	p.auditQuota(c, sub, "error", map[string]any{"error": code})
	return p.replyText(c, "用法："+quotaUsageText)
}

func (p *Plugin) handleQuota(c *engine.Context, args []string) error {
	sub := "show"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	if p.quotas == nil {
		p.auditQuota(c, sub, "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "账号配额存储不可用。")
	}
	ctx := c.Context()
	switch sub {
	case "", "show", "status", "usage":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		status, err := p.quotas.Snapshot(ctx)
		if err != nil {
			if errors.Is(err, ErrAccountQuotaCorrupt) || errors.Is(err, ErrAccountQuotaIncompatible) {
				p.metrics.quotaCorrupt.Add(1)
				p.logBounded("quota_corrupt", "ai: account quota record corrupt or incompatible", "operation", "quota_show")
			} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.metrics.quotaStorageErrors.Add(1)
				p.logBounded("quota_storage", "ai: account quota storage unavailable", "operation", "quota_show")
			}
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			if errors.Is(err, ErrAccountQuotaCorrupt) || errors.Is(err, ErrAccountQuotaIncompatible) {
				return p.replyText(c, "账号配额状态损坏或不兼容，请执行 /ai quota reset 或 /ai quota reset-usage 后重试。")
			}
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		p.auditQuota(c, sub, "ok", quotaUsageMeta(status))
		windowStart := "-"
		if !status.Usage.WindowStart.IsZero() {
			windowStart = status.Usage.WindowStart.UTC().Format(time.RFC3339)
		}
		return p.replyText(c, fmt.Sprintf("账号配额（来源=%s enabled=%t window=%s）\n限制：tokens=%d cost=%.4f requests=%d tool_calls=%d\n用量：tokens=%d cost=%.4f requests=%d tool_calls=%d window_start=%s pending=%d",
			status.PolicySource, status.Policy.Enabled, status.Policy.Window,
			status.Policy.MaxTokens, status.Policy.MaxCost, status.Policy.MaxRequests, status.Policy.MaxToolCalls,
			status.Usage.TokensUsed, status.Usage.CostUsed, status.Usage.RequestsUsed, status.Usage.ToolCallsUsed,
			windowStart, status.Usage.PendingCount))
	case "enable", "disable":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		enabled := sub == "enable"
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.Enabled = enabled
			return nil
		}, func(policy AccountQuotaPolicy) string {
			if enabled {
				return "账号配额已启用：window=" + policy.Window
			}
			return "账号配额已停用（不再检查或写入账号配额用量）。"
		})
	case "limits":
		if len(rest) < 4 || len(rest) > 5 {
			return p.quotaUsageError(c, sub, "usage")
		}
		tokens, err := parseBudgetTokens(rest[0])
		if err != nil {
			return p.quotaInputError(c, sub, "invalid tokens", "token 限额必须是非负整数（0=不限）。")
		}
		cost, err := parseBudgetCost(rest[1])
		if err != nil {
			return p.quotaInputError(c, sub, "invalid cost", "费用限额必须是非负有限数值（0=不限）。")
		}
		if cost > 0 && p.sessionCfg.costPer1KTokens <= 0 {
			return p.quotaInputError(c, sub, "cost_requires_pricing", "未配置 session.cost_per_1k_tokens，无法启用账号费用配额。")
		}
		requests, err := parseQuotaCounter(rest[2], maxAccountQuotaRequests)
		if err != nil {
			return p.quotaInputError(c, sub, "invalid requests", fmt.Sprintf("请求限额必须是非负整数（0=不限，最大 %d）。", maxAccountQuotaRequests))
		}
		toolCalls, err := parseQuotaCounter(rest[3], maxAccountQuotaToolCalls)
		if err != nil {
			return p.quotaInputError(c, sub, "invalid tools", fmt.Sprintf("工具调用限额必须是非负整数（0=不限，最大 %d）。", maxAccountQuotaToolCalls))
		}
		window := ""
		if len(rest) == 5 {
			window, err = parseQuotaWindowArg(rest[4])
			if err != nil {
				return p.quotaInputError(c, sub, "invalid window", "窗口必须是 hour|day|month 或 (0, 366d] 的时长。")
			}
		}
		return p.updateQuotaPolicy(c, sub, map[string]any{"limits": true}, func(policy *AccountQuotaPolicy) error {
			policy.MaxTokens = tokens
			policy.MaxCost = cost
			policy.MaxRequests = requests
			policy.MaxToolCalls = toolCalls
			if window != "" {
				policy.Window = window
			}
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return fmt.Sprintf("账号配额限制已更新：tokens=%d cost=%.4f requests=%d tool_calls=%d window=%s enabled=%t",
				policy.MaxTokens, policy.MaxCost, policy.MaxRequests, policy.MaxToolCalls, policy.Window, policy.Enabled)
		})
	case "tokens":
		if len(rest) != 1 {
			return p.quotaUsageError(c, sub, "usage")
		}
		tokens, err := parseBudgetTokens(rest[0])
		if err != nil {
			return p.quotaInputError(c, sub, "invalid tokens", "token 限额必须是非负整数（0=不限）。")
		}
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.MaxTokens = tokens
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return fmt.Sprintf("账号 token 配额已更新：%d", policy.MaxTokens)
		})
	case "cost":
		if len(rest) != 1 {
			return p.quotaUsageError(c, sub, "usage")
		}
		cost, err := parseBudgetCost(rest[0])
		if err != nil {
			return p.quotaInputError(c, sub, "invalid cost", "费用限额必须是非负有限数值（0=不限）。")
		}
		if cost > 0 && p.sessionCfg.costPer1KTokens <= 0 {
			return p.quotaInputError(c, sub, "cost_requires_pricing", "未配置 session.cost_per_1k_tokens，无法启用账号费用配额。")
		}
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.MaxCost = cost
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return fmt.Sprintf("账号费用配额已更新：%.4f", policy.MaxCost)
		})
	case "requests":
		if len(rest) != 1 {
			return p.quotaUsageError(c, sub, "usage")
		}
		requests, err := parseQuotaCounter(rest[0], maxAccountQuotaRequests)
		if err != nil {
			return p.quotaInputError(c, sub, "invalid requests", fmt.Sprintf("请求限额必须是非负整数（0=不限，最大 %d）。", maxAccountQuotaRequests))
		}
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.MaxRequests = requests
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return fmt.Sprintf("账号请求配额已更新：%d", policy.MaxRequests)
		})
	case "tools", "tool-calls":
		if len(rest) != 1 {
			return p.quotaUsageError(c, sub, "usage")
		}
		toolCalls, err := parseQuotaCounter(rest[0], maxAccountQuotaToolCalls)
		if err != nil {
			return p.quotaInputError(c, sub, "invalid tools", fmt.Sprintf("工具调用限额必须是非负整数（0=不限，最大 %d）。", maxAccountQuotaToolCalls))
		}
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.MaxToolCalls = toolCalls
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return fmt.Sprintf("账号工具调用配额已更新：%d", policy.MaxToolCalls)
		})
	case "window":
		if len(rest) != 1 {
			return p.quotaUsageError(c, sub, "usage")
		}
		window, err := parseQuotaWindowArg(rest[0])
		if err != nil {
			return p.quotaInputError(c, sub, "invalid window", "窗口必须是 hour|day|month 或 (0, 366d] 的时长。")
		}
		return p.updateQuotaPolicy(c, sub, nil, func(policy *AccountQuotaPolicy) error {
			policy.Window = window
			return nil
		}, func(policy AccountQuotaPolicy) string {
			return "账号配额窗口已更新：" + policy.Window
		})
	case "reset", "defaults":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		if _, err := p.quotas.ResetPolicy(ctx); err != nil {
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		if _, err := p.quotas.ResetUsage(ctx); err != nil {
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		p.metrics.quotaUpdates.Add(1)
		p.auditQuota(c, sub, "ok", map[string]any{"reset": true})
		return p.replyText(c, "账号配额覆盖与用量已重置（恢复配置默认）。")
	case "reset-limits":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		if _, err := p.quotas.ResetPolicy(ctx); err != nil {
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		p.metrics.quotaUpdates.Add(1)
		p.auditQuota(c, sub, "ok", map[string]any{"reset_limits": true})
		return p.replyText(c, "账号配额限制覆盖已清除（恢复配置默认限制）。")
	case "reset-usage", "clear-usage":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		changed, err := p.quotas.ResetUsage(ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				p.metrics.quotaStorageErrors.Add(1)
				p.logBounded("quota_storage", "ai: account quota storage unavailable", "operation", "quota_reset_usage")
			}
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		p.auditQuota(c, sub, "ok", map[string]any{"reset_usage": true, "changed": changed})
		return p.replyText(c, "账号配额用量已重置。")
	case "cleanup":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		outcome, err := p.CleanupExpired(ctx)
		if err != nil {
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, "账号配额清理未完成（存储暂时不可用），可稍后重试。")
		}
		p.metrics.quotaCleanupReleased.Add(uint64(outcome.Quota.ReleasedPending))
		p.auditQuota(c, sub, "ok", map[string]any{
			"released_pending": outcome.Quota.ReleasedPending,
			"deleted":          outcome.Quota.Deleted,
			"corrupt_deleted":  outcome.Quota.CorruptDeleted,
		})
		return p.replyText(c, fmt.Sprintf("账号配额清理完成：released=%d deleted=%d corrupt=%d",
			outcome.Quota.ReleasedPending, outcome.Quota.Deleted, outcome.Quota.CorruptDeleted))
	case "erase":
		if len(rest) > 0 {
			return p.quotaUsageError(c, sub, "usage")
		}
		n, err := p.quotas.Erase(ctx)
		if err != nil {
			p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
			return p.replyText(c, quotaCommandErrorReply(p, err))
		}
		p.auditQuota(c, sub, "ok", map[string]any{"erased": n})
		return p.replyText(c, fmt.Sprintf("账号配额记录已擦除（%d 条）。", n))
	default:
		return p.quotaUsageError(c, sub, "unknown_subcommand")
	}
}

func (p *Plugin) quotaInputError(c *engine.Context, sub, code, reply string) error {
	p.auditQuota(c, sub, "error", map[string]any{"error": code})
	return p.replyText(c, reply)
}

func (p *Plugin) updateQuotaPolicy(c *engine.Context, sub string, meta map[string]any, mutate func(*AccountQuotaPolicy) error, reply func(AccountQuotaPolicy) string) error {
	if p.quotas == nil {
		p.auditQuota(c, sub, "error", map[string]any{"error": "unavailable"})
		return p.replyText(c, "账号配额存储不可用。")
	}
	ev := c.Event()
	updated, err := p.quotas.UpdatePolicy(c.Context(), func(policy *AccountQuotaPolicy) error {
		if err := mutate(policy); err != nil {
			return err
		}
		policy.UpdatedBy = ev.Sender.ID
		return nil
	})
	if err != nil {
		if !errors.Is(err, ErrInvalidAccountQuota) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			p.metrics.quotaStorageErrors.Add(1)
			p.logBounded("quota_storage", "ai: account quota storage unavailable", "operation", "quota_update")
		}
		p.auditQuota(c, sub, "error", map[string]any{"error": quotaErrorCode(err)})
		return p.replyText(c, quotaCommandErrorReply(p, err))
	}
	p.metrics.quotaUpdates.Add(1)
	auditMeta := quotaSnapshotMeta(updated)
	maps.Copy(auditMeta, meta)
	p.auditQuota(c, sub, "ok", auditMeta)
	return p.replyText(c, reply(updated))
}

func parseQuotaCounter(raw string, maxValue int64) (int64, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "unlimited" || value == "none" {
		return 0, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || n > maxValue {
		return 0, fmt.Errorf("%w: counter must be in [0, %d]", ErrInvalidAccountQuota, maxValue)
	}
	return n, nil
}

func parseQuotaWindowArg(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("%w: empty quota window", ErrInvalidAccountQuota)
	}
	window, err := normalizeAccountQuotaWindow(value)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidAccountQuota, err)
	}
	return window, nil
}
