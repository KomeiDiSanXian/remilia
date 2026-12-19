package ai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	deniedToolReply           = "工具调用被拒绝：当前用户没有所需权限，工具未执行。"
	removedToolReply          = "工具不存在或已移除，未执行。"
	canceledToolReply         = "工具调用已取消。"
	maxCommandToolOutputBytes = 16 << 10
	maxCommandToolOutputRunes = 4000
	maxCommandToolEffects     = 64
)

type toolSource int

const (
	toolSourceRegistry toolSource = iota
	toolSourceHub
	toolSourceCommand
)

type resolvedTool struct {
	Tool               coreai.Tool
	Source             toolSource
	Command            *engine.CommandToolInfo
	upstreamPermission string
}

type toolCallOutcome struct {
	Content   string
	Parts     []coreai.ContentPart
	Status    string
	AuditErr  error
	AuditMeta map[string]any
}

type toolArgumentsError struct {
	msg string
}

func (e *toolArgumentsError) Error() string { return e.msg }

func isToolArgumentsError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := errors.AsType[*toolArgumentsError](err)
	return ok
}

// listTools 返回当前事件可见的全部工具（内置/MCP注册表、插件工具目录、显式
// opt-in 命令工具）的合并排序快照（#435）。同名冲突按确定性优先级：
// 内置/MCP/直接注册工具 > 插件工具 > 命令工具；插件工具与命令工具受
// tools.allowed 白名单与 tools.permissions 权限覆盖约束。
func (p *Plugin) listTools(kind event.Kind) []coreai.Tool {
	if p == nil {
		return nil
	}
	byName := make(map[string]coreai.Tool)
	if p.registry != nil {
		for _, tool := range p.registry.List() {
			byName[tool.Name] = tool
		}
	}
	if p.toolHub != nil {
		for _, tool := range p.toolHub.List() {
			if !p.toolAllowedName(tool.Name) {
				continue
			}
			if _, exists := byName[tool.Name]; exists {
				continue
			}
			tool.Permission = p.toolPermissionFor(tool.Name, tool.Permission)
			byName[tool.Name] = tool
		}
	}
	if p.engine != nil {
		for _, info := range p.engine.CommandTools(kind) {
			resolved, ok := p.commandToolFromInfo(info)
			if !ok {
				continue
			}
			if _, exists := byName[resolved.Tool.Name]; exists {
				continue
			}
			byName[resolved.Tool.Name] = resolved.Tool
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]coreai.Tool, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func (p *Plugin) commandToolFromInfo(info engine.CommandToolInfo) (resolvedTool, bool) {
	name := strings.TrimSpace(info.Name)
	if name == "" {
		name = info.Definition.ToolName()
	}
	if name == "" || !p.toolAllowedName(name) {
		return resolvedTool{}, false
	}
	schema, err := info.Definition.ToolSchema()
	if err != nil {
		return resolvedTool{}, false
	}
	copyInfo := info
	copyInfo.Name = name
	tool := coreai.Tool{
		Name:             name,
		Description:      info.Definition.ToolDescription(),
		Schema:           schema,
		Permission:       p.toolPermissionFor(name, info.Definition.ToolPermission()),
		RequiresApproval: info.Definition.ToolRequiresApproval(),
		Timeout:          info.Definition.ToolTimeout(),
	}
	return resolvedTool{Tool: tool, Source: toolSourceCommand, Command: &copyInfo}, true
}

func (p *Plugin) resolveTool(kind event.Kind, name string) (resolvedTool, error) {
	name = strings.TrimSpace(name)
	if p == nil || name == "" {
		return resolvedTool{}, fmt.Errorf("%w: %s", coreai.ErrToolNotFound, name)
	}
	if p.registry != nil {
		if tool, ok := p.registry.Get(name); ok {
			return resolvedTool{Tool: tool, Source: toolSourceRegistry}, nil
		}
	}
	if p.toolHub != nil {
		if tool, ok := p.toolHub.Get(name); ok {
			if !p.toolAllowedName(name) {
				return resolvedTool{}, fmt.Errorf("%w: %s", coreai.ErrToolNotFound, name)
			}
			upstream := tool.Permission
			tool.Permission = p.toolPermissionFor(name, tool.Permission)
			return resolvedTool{Tool: tool, Source: toolSourceHub, upstreamPermission: upstream}, nil
		}
	}
	if p.engine != nil {
		for _, info := range p.engine.CommandTools(kind) {
			if strings.TrimSpace(info.Name) != name {
				continue
			}
			resolved, ok := p.commandToolFromInfo(info)
			if !ok {
				return resolvedTool{}, fmt.Errorf("%w: %s", coreai.ErrToolNotFound, name)
			}
			return resolved, nil
		}
	}
	return resolvedTool{}, fmt.Errorf("%w: %s", coreai.ErrToolNotFound, name)
}

// checkToolPermissions 同时校验工具权限串与（命令工具时的）命令自身权限；
// 两者任一不满足都在执行 handler 前拒绝（#435）。
func (p *Plugin) checkToolPermissions(ctx context.Context, ev event.Event, resolved resolvedTool, authorizer coreai.Authorizer) error {
	if permission := strings.TrimSpace(resolved.Tool.Permission); permission != "" {
		if authorizer == nil || !authorizer.Authorize(ctx, permission) {
			return fmt.Errorf("%w: tool %s requires %s", coreai.ErrToolDenied, resolved.Tool.Name, permission)
		}
	}
	if resolved.Source == toolSourceCommand && resolved.Command != nil && len(resolved.Command.Permissions) > 0 {
		if p.engine == nil || !p.engine.Authorize(ctx, ev, resolved.Command.Permissions...) {
			return fmt.Errorf("%w: command %s requires %v", engine.ErrCommandDenied, resolved.Command.Definition.Name, resolved.Command.Permissions)
		}
	}
	return nil
}

func (p *Plugin) runToolCall(ctx context.Context, c *engine.Context, call coreai.ToolCall, authorizer coreai.Authorizer) toolCallOutcome {
	outcome := p.dispatchToolCall(ctx, c, call, authorizer)
	p.auditTool(c, call, outcome)
	return outcome
}

func (p *Plugin) dispatchToolCall(ctx context.Context, c *engine.Context, call coreai.ToolCall, authorizer coreai.Authorizer) toolCallOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return toolCallOutcome{Content: canceledToolReply, Status: "error", AuditErr: errors.New("tool execution canceled")}
	}
	if p == nil || c == nil {
		return toolCallOutcome{Content: removedToolReply, Status: "error", AuditErr: fmt.Errorf("%w: %s", coreai.ErrToolNotFound, call.Name)}
	}
	ev := c.Event()
	var capture *kbSearchAudit
	if call.Name == kbSearchToolName {
		capture = newKBSearchAudit(p.kbScopeContext(ev))
		var parsedArgs struct {
			Query string `json:"query"`
		}
		if len(call.Arguments) > 0 && jsonx.Unmarshal(call.Arguments, &parsedArgs) == nil {
			capture.setQuery(parsedArgs.Query)
		}
		ctx = withKBCallState(ctx, &kbCallState{scope: capture.caller, capture: capture})
	}
	finish := func(outcome toolCallOutcome) toolCallOutcome {
		if capture == nil {
			return outcome
		}
		if outcome.AuditMeta == nil {
			outcome.AuditMeta = make(map[string]any)
		}
		maps.Copy(outcome.AuditMeta, capture.auditMeta(p.kbPolicyVisibility()))
		return outcome
	}
	resolved, err := p.resolveTool(ev.Kind, call.Name)
	if err != nil {
		return finish(toolCallOutcome{Content: removedToolReply, Status: "error", AuditErr: err})
	}
	if err := p.checkToolPermissions(ctx, ev, resolved, authorizer); err != nil {
		return finish(toolCallOutcome{Content: deniedToolReply, Status: "denied", AuditErr: err})
	}
	if resolved.Tool.RequiresApproval {
		return finish(p.requestToolApproval(ctx, c, resolved, call.Arguments, authorizer))
	}
	result, execErr := p.executeResolvedTool(ctx, ev, resolved, call.Arguments, authorizer)
	return finish(p.mapToolExecutionResult(result, execErr, ctx))
}

func (p *Plugin) mapToolExecutionResult(result coreai.ToolResult, execErr error, parent context.Context) toolCallOutcome {
	if execErr == nil {
		return toolCallOutcome{Content: result.Content, Parts: result.Parts, Status: "ok"}
	}
	switch {
	case errors.Is(execErr, coreai.ErrToolDenied), errors.Is(execErr, engine.ErrCommandDenied):
		return toolCallOutcome{Content: deniedToolReply, Status: "denied", AuditErr: execErr}
	case errors.Is(execErr, coreai.ErrToolNotFound), errors.Is(execErr, engine.ErrCommandToolNotFound):
		return toolCallOutcome{Content: removedToolReply, Status: "error", AuditErr: execErr}
	case isToolArgumentsError(execErr):
		return toolCallOutcome{
			Content:  "工具参数无效：" + p.redact(execErr.Error()),
			Status:   "error",
			AuditErr: errors.New("invalid tool arguments"),
		}
	case errors.Is(execErr, context.DeadlineExceeded):
		return toolCallOutcome{Content: "工具执行超时，未返回结果。", Status: "error", AuditErr: errors.New("tool execution timeout")}
	case errors.Is(execErr, context.Canceled), parent != nil && errors.Is(parent.Err(), context.Canceled):
		return toolCallOutcome{Content: canceledToolReply, Status: "error", AuditErr: errors.New("tool execution canceled")}
	case errors.Is(execErr, ErrAccountQuotaExceeded):
		content := "工具调用被拒绝：账号配额不足。"
		if quotaErr, ok := errors.AsType[*AccountQuotaExceededError](execErr); ok {
			content = "工具调用被拒绝：" + formatAccountQuotaDeniedMessage(quotaErr)
		}
		return toolCallOutcome{Content: content, Status: "quota_denied", AuditErr: errors.New("account quota exceeded")}
	case errors.Is(execErr, ErrAccountQuotaCorrupt), errors.Is(execErr, ErrAccountQuotaIncompatible):
		return toolCallOutcome{Content: "工具执行失败：账号配额状态损坏或不兼容，请联系管理员调整 /ai quota。", Status: "error", AuditErr: errors.New("account quota corrupt or incompatible")}
	case errors.Is(execErr, ErrAccountQuotaStorage), errors.Is(execErr, ErrAccountQuotaBusy), errors.Is(execErr, ErrAccountQuotaConflict):
		return toolCallOutcome{Content: "工具执行失败：账号配额存储暂时不可用，请稍后重试。", Status: "error", AuditErr: errors.New("account quota storage unavailable")}
	default:
		return toolCallOutcome{Content: "工具执行失败：" + p.redact(execErr.Error()), Status: "error", AuditErr: execErr}
	}
}

func (p *Plugin) effectiveToolTimeout(override time.Duration) time.Duration {
	timeout := override
	if timeout <= 0 {
		timeout = p.toolTimeout
	}
	if timeout <= 0 {
		timeout = defaultToolTimeout
	}
	if timeout > maxToolTimeout {
		timeout = maxToolTimeout
	}
	return timeout
}

func (p *Plugin) acquireToolSlot(ctx context.Context) error {
	if p == nil || p.toolSem == nil {
		return nil
	}
	select {
	case p.toolSem <- struct{}{}:
		return nil
	default:
	}
	if p.onToolSlotBlocked != nil {
		p.onToolSlotBlocked()
	}
	select {
	case p.toolSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Plugin) releaseToolSlot() {
	if p == nil || p.toolSem == nil {
		return
	}
	select {
	case <-p.toolSem:
	default:
	}
}

func (p *Plugin) executeResolvedTool(parent context.Context, ev event.Event, resolved resolvedTool, args jsonx.RawMessage, authorizer coreai.Authorizer) (coreai.ToolResult, error) {
	if parent == nil {
		parent = context.Background()
	}
	if kbCallStateFromContext(parent) == nil {
		parent = withKBCallState(parent, &kbCallState{scope: p.kbScopeContext(ev)})
	}
	timeout := p.effectiveToolTimeout(resolved.Tool.Timeout)
	ctx := parent
	cancel := func() {}
	if timeout > 0 {
		if p.toolTimeoutCtx != nil {
			ctx, cancel = p.toolTimeoutCtx(parent, timeout)
		} else {
			ctx, cancel = context.WithTimeout(parent, timeout)
		}
		if ctx == nil {
			ctx = parent
			cancel = func() {}
		}
	}
	defer cancel()
	if err := p.acquireToolSlot(ctx); err != nil {
		return coreai.ToolResult{}, err
	}
	defer p.releaseToolSlot()
	if err := ctx.Err(); err != nil {
		return coreai.ToolResult{}, err
	}
	var toolQuota *AccountQuotaToolReservation
	if p.quotas != nil {
		quotaID := fmt.Sprintf("tool:%s:%d:%s", ev.ID, p.toolQuotaSeq.Add(1), resolved.Tool.Name)
		quotaReservation, qerr := p.quotas.ReserveTool(ctx, quotaID, p.nowTime(), p.reservationToolTTL())
		if qerr != nil {
			p.handleToolQuotaReserveError(ev, resolved.Tool.Name, qerr)
			return coreai.ToolResult{}, qerr
		}
		toolQuota = quotaReservation
	}
	usedToolQuota := true
	if toolQuota != nil {
		defer func() {
			settleCtx := context.WithoutCancel(ctx)
			if err := toolQuota.Settle(settleCtx, usedToolQuota); err != nil {
				p.handleQuotaSettleError("tool_settle", err)
			}
		}()
	}
	type execOutcome struct {
		result coreai.ToolResult
		err    error
	}
	ch := make(chan execOutcome, 1)
	go func() {
		out := execOutcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				out = execOutcome{err: fmt.Errorf("ai: tool executor panic: %v", recovered)}
			}
			ch <- out
		}()
		switch resolved.Source {
		case toolSourceRegistry:
			if p.registry == nil {
				out.err = fmt.Errorf("%w: %s", coreai.ErrToolNotFound, resolved.Tool.Name)
				return
			}
			out.result, out.err = p.registry.ExecuteResult(ctx, resolved.Tool.Name, args, authorizer)
		case toolSourceHub:
			if p.toolHub == nil {
				out.err = fmt.Errorf("%w: %s", coreai.ErrToolNotFound, resolved.Tool.Name)
				return
			}
			hubAuthorizer := authorizer
			if resolved.upstreamPermission != "" && resolved.upstreamPermission != resolved.Tool.Permission {
				effective := resolved.Tool.Permission
				hubAuthorizer = coreai.AuthorizerFunc(func(authCtx context.Context, permission string) bool {
					if permission == resolved.upstreamPermission {
						return authorizer != nil && authorizer.Authorize(authCtx, effective)
					}
					return authorizer != nil && authorizer.Authorize(authCtx, permission)
				})
			}
			out.result, out.err = p.toolHub.ExecuteResult(ctx, resolved.Tool.Name, args, hubAuthorizer)
		case toolSourceCommand:
			out.result, out.err = p.executeCommandTool(ctx, ev, resolved, args)
		default:
			out.err = fmt.Errorf("%w: %s", coreai.ErrInvalidTool, resolved.Tool.Name)
		}
	}()
	select {
	case out := <-ch:
		if out.err != nil {
			if errors.Is(out.err, context.Canceled) {
				usedToolQuota = false
			}
			return coreai.ToolResult{}, out.err
		}
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				usedToolQuota = false
			}
			return coreai.ToolResult{}, err
		}
		usedToolQuota = true
		return out.result, nil
	case <-ctx.Done():
		usedToolQuota = false
		return coreai.ToolResult{}, ctx.Err()
	}
}

func (p *Plugin) executeCommandTool(ctx context.Context, ev event.Event, resolved resolvedTool, raw jsonx.RawMessage) (coreai.ToolResult, error) {
	if p == nil || p.engine == nil || resolved.Command == nil {
		return coreai.ToolResult{}, fmt.Errorf("%w: %s", coreai.ErrToolNotFound, resolved.Tool.Name)
	}
	info := *resolved.Command
	inv, err := info.Definition.BuildToolInvocation(raw)
	if err != nil {
		return coreai.ToolResult{}, &toolArgumentsError{msg: err.Error()}
	}
	execEvent := ev
	execEvent.Segments = []event.Segment{{Type: event.SegmentText, Text: renderCommandToolLine(info.Definition, inv)}}
	capture := &commandCaptureEmitter{}
	if err := p.engine.InvokeCommandTool(ctx, ev.Kind, execEvent, info.Name, inv, capture); err != nil {
		return coreai.ToolResult{}, err
	}
	text := capture.Text()
	if strings.TrimSpace(text) == "" {
		text = "（命令已执行，无文本输出）"
	}
	return coreai.ToolResult{Content: text}, nil
}

func renderCommandToolLine(def command.Definition, inv command.Invocation) string {
	prefix := def.Prefix
	switch prefix {
	case "-":
		prefix = ""
	case "":
		prefix = "/"
	}
	parts := []string{prefix + def.Name}
	if len(inv.Flags) > 0 {
		keys := make([]string, 0, len(inv.Flags))
		for key := range inv.Flags {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			parts = append(parts, "--"+key+"="+quoteToolValue(inv.Flags[key]))
		}
	}
	for _, arg := range inv.Args {
		parts = append(parts, quoteToolValue(arg))
	}
	return strings.Join(parts, " ")
}

func quoteToolValue(value string) string {
	if value == "" || strings.ContainsAny(value, " \t\r\n\"'\\") {
		return strconv.Quote(value)
	}
	return value
}

type commandCaptureEmitter struct {
	mu       sync.Mutex
	builder  strings.Builder
	effects  int
	overflow bool
}

func (e *commandCaptureEmitter) Emit(ctx context.Context, eff effect.Effect) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	text := ""
	msg := eff.Message
	if strings.TrimSpace(msg.Markdown) != "" {
		text = msg.Markdown
	} else {
		var b strings.Builder
		for _, seg := range msg.Segments {
			if seg.Type == event.SegmentText {
				b.WriteString(seg.Text)
			}
		}
		text = b.String()
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.effects >= maxCommandToolEffects || e.builder.Len() >= maxCommandToolOutputBytes {
		e.overflow = true
		return nil
	}
	if e.builder.Len() > 0 {
		e.builder.WriteByte('\n')
	}
	remaining := maxCommandToolOutputBytes - e.builder.Len()
	if remaining <= 0 {
		e.overflow = true
		return nil
	}
	if len(text) > remaining {
		text = text[:remaining]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		e.overflow = true
	}
	e.builder.WriteString(text)
	e.effects++
	return nil
}

func (e *commandCaptureEmitter) Text() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	text := strings.TrimSpace(e.builder.String())
	if e.overflow {
		text = truncateRunes(text, maxCommandToolOutputRunes)
	} else if utf8.RuneCountInString(text) > maxCommandToolOutputRunes {
		text = truncateRunes(text, maxCommandToolOutputRunes)
	}
	return text
}
