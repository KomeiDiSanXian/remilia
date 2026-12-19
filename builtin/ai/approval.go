package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	approvalStatusInitializing = "initializing"
	approvalStatusPending      = "pending"
	approvalStatusApproved     = "approved"
	approvalStatusDenied       = "denied"
	approvalStatusCancelled    = "cancelled"
	approvalStatusExpired      = "expired"

	maxPendingApprovals        = 64
	maxApprovalTrackerTokens   = 512
	approvalTombstoneRetention = 10 * time.Minute
)

type approvalRequest struct {
	id                   uint64
	requestKey           string
	tool                 string
	chat                 string
	user                 string
	expires              time.Time
	status               string
	handledInteractionID string
	args                 jsonx.RawMessage
	baseEvent            event.Event
}

type approvalToken struct {
	token                string
	approve              bool
	request              *approvalRequest
	seq                  uint64
	handledInteractionID string
}

// requestToolApproval 在交互服务可用时发送批准/拒绝按钮并返回模型安全的
// 待审批结果；交互不可用、发送失败或取消时 fail closed 返回拒绝/取消结果，
// 不执行 handler（#435）。非交互环境（无 interactions 服务/emitter）的
// 策略固定为 deny（配置 tools.approval.fallback=deny）。
func (p *Plugin) requestToolApproval(ctx context.Context, c *engine.Context, resolved resolvedTool, args jsonx.RawMessage, _ coreai.Authorizer) toolCallOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return toolCallOutcome{Content: "工具调用已取消，审批请求未发送。", Status: "approval_cancelled", AuditErr: errors.New("tool approval canceled")}
	}
	if p == nil || c == nil || c.InteractionService() == nil {
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但当前会话不支持交互审批，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("interaction service unavailable"),
		}
	}
	ttl := p.approvalTTL
	if ttl <= 0 {
		ttl = defaultToolApprovalTTL
	}
	expires := p.nowTime().Add(ttl)
	requestKey, err := newApprovalRequestKey()
	if err != nil {
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但当前无法创建审批令牌，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("approval token unavailable"),
		}
	}
	request := &approvalRequest{
		requestKey: requestKey,
		tool:       resolved.Tool.Name,
		chat:       c.Event().Chat.ID,
		user:       c.Event().Sender.ID,
		expires:    expires,
		status:     approvalStatusInitializing,
		args:       append([]byte(nil), args...),
		baseEvent:  approvalBaseEvent(c.Event()),
	}

	p.approvalMu.Lock()
	p.pruneApprovalsLocked(p.nowTime())
	if p.pendingApprovalsLocked() >= maxPendingApprovals {
		p.approvalMu.Unlock()
		return toolCallOutcome{
			Content:  "待审批的工具调用过多，请稍后重试。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("too many pending approvals"),
		}
	}
	p.approvalSeq++
	request.id = p.approvalSeq
	if p.approvalTokens == nil {
		p.approvalTokens = make(map[string]*approvalToken)
	}
	p.approvalMu.Unlock()

	approveToken, err := c.OnInteractionChoiceResumable("approve", approvalDescriptor(requestKey, true), func(ic *engine.Context, _ string) error {
		p.handleApprovalDecision(ic, request, true)
		return nil
	}, ttl)
	if err != nil {
		p.cancelApprovalRequest(request)
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但当前无法创建审批令牌，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("approval token unavailable"),
		}
	}
	denyToken, err := c.OnInteractionChoiceResumable("deny", approvalDescriptor(requestKey, false), func(ic *engine.Context, _ string) error {
		p.handleApprovalDecision(ic, request, false)
		return nil
	}, ttl)
	if err != nil {
		// approve token 已持久化但未发送；标记取消，任何点击都不会执行 handler。
		p.approvalMu.Lock()
		request.status = approvalStatusCancelled
		request.args = nil
		request.baseEvent = event.Event{}
		p.approvalSeq++
		p.approvalTokens[approveToken] = &approvalToken{
			token:   approveToken,
			approve: true,
			request: request,
			seq:     p.approvalSeq,
		}
		_ = p.persistApproval(context.WithoutCancel(ctx), request)
		p.approvalMu.Unlock()
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但当前无法创建审批令牌，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("approval token unavailable"),
		}
	}

	p.approvalMu.Lock()
	p.approvalSeq++
	approveEntry := &approvalToken{token: approveToken, approve: true, request: request, seq: p.approvalSeq}
	p.approvalTokens[approveToken] = approveEntry
	p.approvalSeq++
	denyEntry := &approvalToken{token: denyToken, approve: false, request: request, seq: p.approvalSeq}
	p.approvalTokens[denyToken] = denyEntry
	request.status = approvalStatusPending
	p.approvalMu.Unlock()

	if err := ctx.Err(); err != nil {
		p.cancelApprovalRequest(request)
		return toolCallOutcome{Content: "工具调用已取消，审批请求未发送。", Status: "approval_cancelled", AuditErr: errors.New("tool approval canceled")}
	}
	// 持久化待审批请求；失败时 fail closed、清理刚注册的 token 记录并返回 unavailable。
	if err := p.persistApproval(ctx, request); err != nil {
		p.cancelApprovalRequest(request)
		p.deleteApprovalTokenRecords(context.WithoutCancel(ctx), approveToken, denyToken)
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但当前无法保存审批状态，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("approval state unavailable"),
		}
	}

	prompt := fmt.Sprintf("工具调用需要确认：%s\n请点击下方按钮批准或拒绝（%s 内有效，仅限当前用户在当前会话操作）。",
		p.redact(resolved.Tool.Name), formatHumanDuration(ttl))
	if err := c.Emit(effect.ActionSend, effect.Message{
		Markdown: prompt,
		Buttons: []effect.Button{
			{ID: approveToken, Label: "批准", Style: effect.ButtonPrimary},
			{ID: denyToken, Label: "拒绝", Style: effect.ButtonDanger},
		},
	}); err != nil {
		p.cancelApprovalRequest(request)
		p.deleteApprovalTokenRecords(context.WithoutCancel(ctx), approveToken, denyToken)
		return toolCallOutcome{
			Content:  "该工具需要用户确认，但审批请求发送失败，已拒绝执行。",
			Status:   "approval_unavailable",
			AuditErr: errors.New("approval prompt delivery failed"),
		}
	}
	return toolCallOutcome{
		Content: "该工具需要用户确认，已发送审批请求；批准后将单独执行并回复结果。",
		Status:  "approval_pending",
	}
}

func approvalBaseEvent(ev event.Event) event.Event {
	ev.Segments = nil
	return ev
}

func (p *Plugin) pendingApprovalsLocked() int {
	seen := make(map[*approvalRequest]bool)
	for _, token := range p.approvalTokens {
		if token != nil && token.request != nil && token.request.status == approvalStatusPending {
			seen[token.request] = true
		}
	}
	return len(seen)
}

// pruneApprovalsLocked 删除超过保留期的终态/过期 token 墓碑并在数量超限时按
// 确定性顺序淘汰终态记录；待审批记录不会被静默淘汰（上限在创建时拒绝）。
func (p *Plugin) pruneApprovalsLocked(now time.Time) {
	if len(p.approvalTokens) == 0 {
		return
	}
	for token, entry := range p.approvalTokens {
		if entry == nil || entry.request == nil {
			delete(p.approvalTokens, token)
			continue
		}
		req := entry.request
		if req.status == approvalStatusPending || req.status == approvalStatusInitializing {
			if !req.expires.IsZero() && !now.Before(req.expires) {
				req.status = approvalStatusExpired
				req.args = nil
				req.baseEvent = event.Event{}
				p.metrics.approvalsExpired.Add(1)
				_ = p.persistApproval(context.Background(), req)
			}
			continue
		}
		if !req.expires.IsZero() && now.After(req.expires.Add(approvalTombstoneRetention)) {
			delete(p.approvalTokens, token)
			p.deleteApprovalRecordLocked(req)
		}
	}
	if len(p.approvalTokens) <= maxApprovalTrackerTokens {
		return
	}
	var terminal []*approvalToken
	for _, entry := range p.approvalTokens {
		if entry != nil && entry.request != nil && entry.request.status != approvalStatusPending && entry.request.status != approvalStatusInitializing {
			terminal = append(terminal, entry)
		}
	}
	for len(p.approvalTokens) > maxApprovalTrackerTokens && len(terminal) > 0 {
		oldestIdx := 0
		for i := 1; i < len(terminal); i++ {
			if terminal[i].seq < terminal[oldestIdx].seq {
				oldestIdx = i
			}
		}
		delete(p.approvalTokens, terminal[oldestIdx].token)
		terminal = append(terminal[:oldestIdx], terminal[oldestIdx+1:]...)
	}
}

func (p *Plugin) cancelApprovalRequest(request *approvalRequest) {
	if p == nil || request == nil {
		return
	}
	p.approvalMu.Lock()
	status := request.status
	if status == approvalStatusPending || status == approvalStatusInitializing {
		request.status = approvalStatusCancelled
		request.args = nil
		request.baseEvent = event.Event{}
		_ = p.persistApproval(context.Background(), request)
		status = approvalStatusCancelled
	}
	p.approvalMu.Unlock()
	_ = status
}

func (p *Plugin) cancelAllApprovals() {
	if p == nil {
		return
	}
	type cancelled struct {
		tool  string
		event event.Event
	}
	p.approvalMu.Lock()
	seen := make(map[*approvalRequest]bool)
	var out []cancelled
	for _, entry := range p.approvalTokens {
		if entry == nil || entry.request == nil || seen[entry.request] {
			continue
		}
		req := entry.request
		seen[req] = true
		if req.status != approvalStatusPending && req.status != approvalStatusInitializing {
			continue
		}
		req.status = approvalStatusCancelled
		out = append(out, cancelled{tool: req.tool, event: req.baseEvent})
		req.args = nil
		req.baseEvent = event.Event{}
		_ = p.persistApproval(context.Background(), req)
	}
	p.approvalTokens = make(map[string]*approvalToken)
	p.approvalMu.Unlock()
	for _, item := range out {
		p.auditToolForEvent(item.event, item.tool, "approval_cancelled", nil)
	}
}

func (p *Plugin) cancelApprovalsForChat(chatID string) int {
	if p == nil {
		return 0
	}
	normalized := strings.TrimSpace(chatID)
	type cancelled struct {
		tool  string
		event event.Event
	}
	p.approvalMu.Lock()
	seen := make(map[*approvalRequest]bool)
	var out []cancelled
	for _, entry := range p.approvalTokens {
		if entry == nil || entry.request == nil || seen[entry.request] {
			continue
		}
		req := entry.request
		seen[req] = true
		if strings.TrimSpace(req.chat) != normalized {
			continue
		}
		if req.status != approvalStatusPending && req.status != approvalStatusInitializing {
			continue
		}
		req.status = approvalStatusCancelled
		out = append(out, cancelled{tool: req.tool, event: req.baseEvent})
		req.args = nil
		req.baseEvent = event.Event{}
		_ = p.persistApproval(context.Background(), req)
	}
	p.approvalMu.Unlock()
	for _, item := range out {
		p.auditToolForEvent(item.event, item.tool, "approval_cancelled", nil)
	}
	return len(out)
}

// handleApprovalDecision 处理一次已通过 Router 绑定/TTL/单次校验的批准或拒绝点击。
// 审批结果以请求状态 + 锁保证单次决策；执行前重新解析工具、重新检查工具/命令
// 权限并重新进入超时/并发/panic/审计管道；任何异常都不会执行未授权 handler。
func (p *Plugin) handleApprovalDecision(ic *engine.Context, request *approvalRequest, approve bool) {
	if p == nil || ic == nil || request == nil {
		return
	}
	ev := ic.Event()
	iid := interaction.InteractionID(ev)
	now := p.nowTime()

	p.approvalMu.Lock()
	if request.status != approvalStatusPending {
		prev := request.status
		request.handledInteractionID = iid
		_ = p.persistApproval(context.Background(), request)
		p.approvalMu.Unlock()
		switch prev {
		case approvalStatusApproved, approvalStatusDenied:
			p.auditToolForEvent(ev, request.tool, "approval_replayed", nil)
			_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "该审批已处理，不会重复执行。"})
		case approvalStatusExpired:
			p.auditToolForEvent(baseEventOr(ev, request.baseEvent), request.tool, "approval_expired", nil)
			_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "审批已过期，工具未执行。"})
		case approvalStatusCancelled:
			_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "审批已取消，工具未执行。"})
		}
		return
	}
	if !request.expires.IsZero() && !now.Before(request.expires) {
		request.status = approvalStatusExpired
		request.handledInteractionID = iid
		toolName := request.tool
		baseEvent := request.baseEvent
		request.args = nil
		request.baseEvent = event.Event{}
		p.metrics.approvalsExpired.Add(1)
		persistErr := p.persistApproval(ic.Context(), request)
		p.approvalMu.Unlock()
		if persistErr != nil && p.logger != nil {
			p.logger.Warn("ai: persist approval state failed")
		}
		p.auditToolForEvent(baseEvent, toolName, "approval_expired", nil)
		_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "审批已过期，工具未执行。"})
		return
	}
	if ev.Chat.ID != request.chat || ev.Sender.ID != request.user {
		toolName := request.tool
		baseEvent := request.baseEvent
		status := "approval_wrong_user"
		if ev.Chat.ID != request.chat {
			status = "approval_wrong_chat"
		}
		p.approvalMu.Unlock()
		p.auditToolForEvent(baseEventOr(ev, baseEvent), toolName, status, nil)
		return
	}
	request.handledInteractionID = iid
	if approve {
		request.status = approvalStatusApproved
	} else {
		request.status = approvalStatusDenied
	}
	toolName := request.tool
	args := append([]byte(nil), request.args...)
	baseEvent := request.baseEvent
	request.args = nil
	request.baseEvent = event.Event{}
	persistErr := p.persistApproval(ic.Context(), request)
	p.approvalMu.Unlock()
	if persistErr != nil {
		if p.logger != nil {
			p.logger.Warn("ai: persist approval decision failed")
		}
		p.auditToolForEvent(baseEvent, toolName, "error", errors.New("approval state unavailable"))
		_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "审批状态保存失败，工具未执行。"})
		return
	}

	if !approve {
		p.auditToolForEvent(baseEvent, toolName, "approval_denied", nil)
		_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "已拒绝工具调用：" + p.redact(toolName) + "。"})
		return
	}

	approvalCtx, _, releaseRun := p.beginActiveRun(ic, request.chat)
	defer releaseRun()
	authorizer := coreai.AuthorizerFunc(func(authCtx context.Context, permission string) bool {
		if p.engine == nil {
			return false
		}
		return p.engine.Authorize(authCtx, baseEvent, permission)
	})
	resolved, err := p.resolveTool(baseEvent.Kind, toolName)
	if err != nil {
		p.auditToolForEvent(baseEvent, toolName, "error", err)
		_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: removedToolReply})
		return
	}
	if err := p.checkToolPermissions(approvalCtx, baseEvent, resolved, authorizer); err != nil {
		p.auditToolForEvent(baseEvent, toolName, "denied", err)
		_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: deniedToolReply})
		return
	}
	result, execErr := p.executeResolvedTool(approvalCtx, baseEvent, resolved, args, authorizer)
	outcome := p.mapToolExecutionResult(result, execErr, approvalCtx)
	p.auditToolForEvent(baseEvent, toolName, outcome.Status, outcome.AuditErr)
	if outcome.Status == "ok" {
		content := p.redact(outcome.Content)
		if strings.TrimSpace(content) == "" {
			content = "（工具没有返回文本结果）"
		}
		content = truncateRunes(content, 4000)
		_ = ic.Emit(effect.ActionSend, effect.Message{
			Markdown: fmt.Sprintf("工具 %s 执行结果：\n%s", p.redact(toolName), content),
		})
		return
	}
	content := p.redact(outcome.Content)
	if strings.TrimSpace(content) == "" {
		content = "工具执行失败。"
	}
	_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: truncateRunes(content, 2000)})
}

func baseEventOr(primary, fallback event.Event) event.Event {
	if primary.Account != "" || primary.Tenant != "" || primary.Platform != "" {
		return primary
	}
	return fallback
}

// observeApprovalInteraction 在交互路由（priority -900）之后运行：对属于 AI
// 工具的 token 的拒绝（过期/错用户/错会话/重放）做结构化审计，不执行 handler，
// 也不改变仍可用的待审批 token 状态（#435）。
func (p *Plugin) observeApprovalInteraction(c *engine.Context) error {
	if p == nil || c == nil {
		return nil
	}
	ev := c.Event()
	if ev.Kind != event.KindInteraction {
		return nil
	}
	token := interaction.TokenFromEvent(ev)
	if token == "" {
		return nil
	}
	iid := interaction.InteractionID(ev)
	now := p.nowTime()

	p.approvalMu.Lock()
	entry, ok := p.approvalTokens[token]
	if !ok || entry == nil || entry.request == nil {
		p.approvalMu.Unlock()
		return p.observePersistedApprovalInteraction(c, ev, token, iid, now)
	}
	req := entry.request
	if req.handledInteractionID == iid || entry.handledInteractionID == iid {
		p.approvalMu.Unlock()
		return nil
	}
	statusToAudit := ""
	var auditEvent = req.baseEvent
	toolName := req.tool
	switch req.status {
	case approvalStatusPending:
		switch {
		case !req.expires.IsZero() && !now.Before(req.expires):
			req.status = approvalStatusExpired
			req.handledInteractionID = iid
			statusToAudit = "approval_expired"
			req.args = nil
			req.baseEvent = event.Event{}
			p.metrics.approvalsExpired.Add(1)
			_ = p.persistApproval(context.Background(), req)
		case ev.Sender.ID != req.user:
			statusToAudit = "approval_wrong_user"
			auditEvent = ev
		case ev.Chat.ID != req.chat:
			statusToAudit = "approval_wrong_chat"
			auditEvent = ev
		default:
			// 可能是交互存储暂时不可用或 Router 已关闭：保持 pending 允许重试。
		}
	case approvalStatusApproved, approvalStatusDenied, approvalStatusExpired, approvalStatusCancelled:
		entry.handledInteractionID = iid
		statusToAudit = "approval_replayed"
		auditEvent = ev
	default:
		entry.handledInteractionID = iid
	}
	p.approvalMu.Unlock()

	if auditEvent.Account == "" && auditEvent.Tenant == "" && auditEvent.Platform == "" {
		auditEvent = ev
	}
	if statusToAudit != "" {
		p.auditToolForEvent(auditEvent, toolName, statusToAudit, nil)
	}
	return nil
}
