package ai

// #559：AI 敏感工具审批的持久化状态与可恢复 handler 描述符。
//
// token 记录只保存最小描述符（kind=ai.approval + request_key/decision），
// 审批请求（工具名、参数、基础事件、TTL/状态）单独持久化在既有 interaction
// namespace 的 approval: 前缀 key 下并带 TTL；重启后 Router 按描述符重建 handler，
// 重新加载请求、重新校验权限并保持单次消费/去重语义。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// ApprovalHandlerKind 是内置 AI 审批可恢复 handler 的稳定 kind。
	ApprovalHandlerKind = "ai.approval"

	approvalDescriptorParamRequest  = "request_key"
	approvalDescriptorParamDecision = "decision"

	approvalRecordSchemaVersion = 1
	approvalRecordKeyPrefix     = "approval:"
	maxApprovalRecordBytes      = 256 << 10
)

var errApprovalRecordCorrupt = errors.New("ai: approval state corrupt or incompatible")

type persistedApproval struct {
	SchemaVersion        int              `json:"schema_version"`
	RequestKey           string           `json:"request_key"`
	Tool                 string           `json:"tool"`
	Chat                 string           `json:"chat"`
	User                 string           `json:"user"`
	Expires              time.Time        `json:"expires,omitzero"`
	Status               string           `json:"status"`
	Arguments            jsonx.RawMessage `json:"arguments,omitempty"`
	BaseEvent            *event.Event     `json:"base_event,omitempty"`
	HandledInteractionID string           `json:"handled_interaction_id,omitempty"`
}

func newApprovalRequestKey() (string, error) {
	key, err := interaction.NewToken()
	if err != nil {
		return "", fmt.Errorf("ai: generate approval request key: %w", err)
	}
	return key, nil
}

func approvalStorageKey(requestKey string) string {
	return approvalRecordKeyPrefix + requestKey
}

func approvalDescriptor(requestKey string, approve bool) engine.InteractionHandlerDescriptor {
	decision := "deny"
	if approve {
		decision = "approve"
	}
	return engine.InteractionHandlerDescriptor{
		Version: engine.InteractionHandlerDescriptorVersion,
		Kind:    ApprovalHandlerKind,
		Params: map[string]string{
			approvalDescriptorParamRequest:  requestKey,
			approvalDescriptorParamDecision: decision,
		},
	}
}

func parseApprovalDescriptor(desc engine.InteractionHandlerDescriptor) (requestKey string, approve bool, err error) {
	if err := desc.Validate(); err != nil {
		return "", false, err
	}
	if desc.Kind != ApprovalHandlerKind {
		return "", false, fmt.Errorf("%w: unexpected kind %q", engine.ErrInteractionDescriptorInvalid, desc.Kind)
	}
	if len(desc.Params) != 2 {
		return "", false, fmt.Errorf("%w: approval descriptor requires exactly 2 params", engine.ErrInteractionDescriptorInvalid)
	}
	requestKey = desc.Params[approvalDescriptorParamRequest]
	if !validApprovalRequestKey(requestKey) {
		return "", false, fmt.Errorf("%w: approval request_key is invalid", engine.ErrInteractionDescriptorInvalid)
	}
	switch desc.Params[approvalDescriptorParamDecision] {
	case "approve":
		return requestKey, true, nil
	case "deny":
		return requestKey, false, nil
	default:
		return "", false, fmt.Errorf("%w: approval decision is invalid", engine.ErrInteractionDescriptorInvalid)
	}
}

func validApprovalRequestKey(key string) bool {
	if key == "" || len(key) > 256 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func approvalBaseEventZero(ev event.Event) bool {
	return ev.Schema == 0 && ev.ID == "" && ev.Kind == "" &&
		ev.Tenant == "" && ev.Platform == "" && ev.Account == "" &&
		ev.Chat.ID == "" && ev.Sender.ID == "" && len(ev.Segments) == 0 &&
		ev.OccurredAt.IsZero() && ev.ReceivedAt.IsZero()
}

// persistApproval 写入或更新审批请求状态（带剩余 TTL）。终态记录会清空参数与
// 基础事件，只保留状态/请求 key 以支持跨重启重放审计；过期则删除记录。
func (p *Plugin) deleteApprovalRecordLocked(req *approvalRequest) {
	if p == nil || req == nil || req.requestKey == "" || p.store == nil {
		return
	}
	_ = p.store.Delete(context.Background(), interaction.Namespace, approvalStorageKey(req.requestKey))
}

func (p *Plugin) deleteApprovalTokenRecords(ctx context.Context, tokens ...string) {
	if p == nil || p.store == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, token := range tokens {
		if token == "" {
			continue
		}
		_ = p.store.Delete(context.WithoutCancel(ctx), interaction.Namespace, interaction.Key(token))
	}
}

func (p *Plugin) persistApproval(ctx context.Context, req *approvalRequest) error {
	if p == nil || req == nil || req.requestKey == "" {
		return nil
	}
	store := p.store
	if store == nil {
		return errors.New("ai: approval state store unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := approvalStorageKey(req.requestKey)
	ttl := req.expires.Sub(p.nowTime())
	if ttl <= 0 {
		_ = store.Delete(context.WithoutCancel(ctx), interaction.Namespace, key)
		return nil
	}
	rec := persistedApproval{
		SchemaVersion:        approvalRecordSchemaVersion,
		RequestKey:           req.requestKey,
		Tool:                 req.tool,
		Chat:                 req.chat,
		User:                 req.user,
		Expires:              req.expires,
		Status:               req.status,
		Arguments:            append(jsonx.RawMessage(nil), req.args...),
		HandledInteractionID: req.handledInteractionID,
	}
	if req.status != approvalStatusPending && req.status != approvalStatusInitializing {
		rec.Arguments = nil
	} else if !approvalBaseEventZero(req.baseEvent) {
		ev := req.baseEvent
		rec.BaseEvent = &ev
	}
	raw, err := jsonx.Marshal(rec)
	if err != nil {
		return fmt.Errorf("ai: encode approval state: %w", err)
	}
	if len(raw) > maxApprovalRecordBytes {
		return errors.New("ai: approval state exceeds size limit")
	}
	if err := store.Put(ctx, interaction.Namespace, key, raw, state.WithTTL(ttl)); err != nil {
		return err
	}
	return nil
}

func (p *Plugin) loadPersistedApproval(ctx context.Context, requestKey string) (*approvalRequest, error) {
	if p == nil || p.store == nil {
		return nil, errors.New("ai: approval state store unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := p.store.Get(ctx, interaction.Namespace, approvalStorageKey(requestKey))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxApprovalRecordBytes {
		return nil, errApprovalRecordCorrupt
	}
	var rec persistedApproval
	if err := jsonx.Unmarshal(raw, &rec); err != nil {
		return nil, errApprovalRecordCorrupt
	}
	if rec.SchemaVersion != approvalRecordSchemaVersion || rec.RequestKey != requestKey || rec.Tool == "" ||
		rec.Expires.IsZero() {
		return nil, errApprovalRecordCorrupt
	}
	switch rec.Status {
	case approvalStatusPending, approvalStatusApproved, approvalStatusDenied, approvalStatusCancelled, approvalStatusExpired:
	default:
		return nil, errApprovalRecordCorrupt
	}
	if len(rec.Arguments) > 0 && !rec.Arguments.IsValid() {
		return nil, errApprovalRecordCorrupt
	}
	req := &approvalRequest{
		requestKey:           rec.RequestKey,
		tool:                 rec.Tool,
		chat:                 rec.Chat,
		user:                 rec.User,
		expires:              rec.Expires,
		status:               rec.Status,
		handledInteractionID: rec.HandledInteractionID,
	}
	if rec.Status == approvalStatusPending {
		if rec.BaseEvent == nil || rec.BaseEvent.Chat.ID != rec.Chat || rec.BaseEvent.Sender.ID != rec.User {
			return nil, errApprovalRecordCorrupt
		}
		if len(rec.Arguments) > 0 {
			req.args = append(jsonx.RawMessage(nil), rec.Arguments...)
		}
		req.baseEvent = *rec.BaseEvent
	}
	return req, nil
}

// loadApprovalRequestForToken 在重启后的进程中从持久化 token 描述符定位审批请求。
// 记录缺失/损坏/非审批描述符返回 (nil, errApprovalRecordCorrupt/state.ErrNotFound)。
func (p *Plugin) loadApprovalRequestForToken(ctx context.Context, token string) (*approvalRequest, error) {
	if p == nil || p.store == nil || token == "" {
		return nil, state.ErrNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rawToken, err := p.store.Get(ctx, interaction.Namespace, interaction.Key(token))
	if err != nil {
		return nil, err
	}
	var record interaction.Record
	if err := jsonx.Unmarshal(rawToken, &record); err != nil {
		return nil, errApprovalRecordCorrupt
	}
	if record.HandlerDescriptor == nil {
		return nil, state.ErrNotFound
	}
	requestKey, _, err := parseApprovalDescriptor(*record.HandlerDescriptor)
	if err != nil {
		return nil, errApprovalRecordCorrupt
	}
	return p.loadPersistedApproval(ctx, requestKey)
}

// unregisterApprovalTokenHandlers 解除旧实例在 Router 上的进程内审批 handler 闭包，
// 使关闭/重载/禁用后点击走持久化描述符解析（新实例或已取消安全路径），#559。
func (p *Plugin) unregisterApprovalTokenHandlers() {
	if p == nil || p.engine == nil {
		return
	}
	unregister, ok := p.engine.InteractionService().(interface{ Unregister(string) })
	if !ok || unregister == nil {
		return
	}
	p.approvalMu.Lock()
	tokens := make([]string, 0, len(p.approvalTokens))
	for token := range p.approvalTokens {
		tokens = append(tokens, token)
	}
	p.approvalMu.Unlock()
	for _, token := range tokens {
		unregister.Unregister(token)
	}
}

func (p *Plugin) registerApprovalHandler() {
	if p == nil || p.engine == nil {
		return
	}
	// 注册工厂失败只在非法配置时发生；保持构建好的插件可用且审批走 fail-closed。
	_ = p.engine.RegisterResumableInteractionHandler(ApprovalHandlerKind, p.approvalResumableFactory)
}

func (p *Plugin) approvalResumableFactory(ctx context.Context, desc engine.InteractionHandlerDescriptor) (engine.InteractionHandler, error) {
	requestKey, approve, err := parseApprovalDescriptor(desc)
	if err != nil {
		return nil, err
	}
	// 先校验持久化请求存在且未损坏：损坏/缺失记录按描述符无效安全拒绝，不消费 token。
	if _, err := p.loadPersistedApproval(ctx, requestKey); err != nil {
		if errors.Is(err, errApprovalRecordCorrupt) {
			return nil, fmt.Errorf("%w: approval state corrupt", engine.ErrInteractionDescriptorInvalid)
		}
		if errors.Is(err, state.ErrNotFound) {
			return nil, fmt.Errorf("%w: approval state missing", engine.ErrInteractionDescriptorInvalid)
		}
		return nil, err
	}
	wantValue := "deny"
	if approve {
		wantValue = "approve"
	}
	return engine.InteractionHandler(func(ic *engine.Context, chosen string) error {
		if ic == nil {
			return errors.New("ai: approval click context is nil")
		}
		if chosen != wantValue {
			return interaction.ErrChoiceStale
		}
		current, err := p.loadPersistedApproval(ic.Context(), requestKey)
		if err != nil {
			if errors.Is(err, state.ErrNotFound) || errors.Is(err, errApprovalRecordCorrupt) {
				// 解析后被 TTL 清理/损坏：不执行任何工具，按无操作安全结束。
				_ = ic.Reply(event.Segment{Type: event.SegmentText, Text: "审批状态已失效，工具未执行。"})
				return nil
			}
			return err
		}
		p.handleApprovalDecision(ic, current, approve)
		return nil
	}), nil
}

// observePersistedApprovalInteraction 在重启后进程内 map 为空时，按 token 描述符
// 加载持久化审批记录并完成拒绝原因审计/过期清理（不执行工具）。
func (p *Plugin) observePersistedApprovalInteraction(c *engine.Context, ev event.Event, token, iid string, now time.Time) error {
	req, err := p.loadApprovalRequestForToken(c.Context(), token)
	if err != nil {
		return nil
	}
	if req.handledInteractionID == iid {
		return nil
	}
	statusToAudit := ""
	auditEvent := req.baseEvent
	toolName := req.tool
	persist := false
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
			persist = true
		case ev.Sender.ID != req.user:
			statusToAudit = "approval_wrong_user"
			auditEvent = ev
		case ev.Chat.ID != req.chat:
			statusToAudit = "approval_wrong_chat"
			auditEvent = ev
		}
	case approvalStatusApproved, approvalStatusDenied, approvalStatusExpired, approvalStatusCancelled:
		req.handledInteractionID = iid
		statusToAudit = "approval_replayed"
		auditEvent = ev
		persist = true
	default:
		req.handledInteractionID = iid
		persist = true
	}
	if persist {
		_ = p.persistApproval(context.Background(), req)
	}
	if auditEvent.Account == "" && auditEvent.Tenant == "" && auditEvent.Platform == "" {
		auditEvent = ev
	}
	if statusToAudit != "" {
		p.auditToolForEvent(auditEvent, toolName, statusToAudit, nil)
	}
	return nil
}
