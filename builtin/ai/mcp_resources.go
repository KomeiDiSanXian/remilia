package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	maxMCPResourceToolOutputBytes = 16 << 10
	maxMCPPromptArgumentValue     = 4096
	maxMCPPromptCommandArgs       = 32
)

func (p *Plugin) executeMCPResourceTool(ctx context.Context, r *mcpRuntime, entry mcpResourceExposeConfig) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.client == nil {
		return "", fmt.Errorf("ai: mcp resource client unavailable")
	}
	uri := strings.TrimSpace(entry.URI)
	if uri == "" {
		uri = r.resourceURIByName(strings.TrimSpace(entry.Name))
		if uri == "" {
			return "", fmt.Errorf("ai: mcp resource %q is unavailable", entry.Name)
		}
	}
	if !mcpResourceURIAllowed(r.cfg.resources, uri) {
		return "", fmt.Errorf("ai: mcp resource uri is not allowed by policy")
	}
	result, err := r.client.ReadResource(ctx, uri)
	if err != nil {
		return "", err
	}
	return p.redact(coreai.RenderMCPResourceContents(result.Contents, maxMCPResourceToolOutputBytes)), nil
}

func (p *Plugin) auditMCP(c *engine.Context, sub, status string, meta map[string]any) {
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
		Action:  "ai.mcp",
		Content: sub,
		Account: ev.AccountRef().Key(),
		Meta:    recordMeta,
	})
}

func (p *Plugin) mcpRuntimeByName(name string) *mcpRuntime {
	name = strings.TrimSpace(name)
	if p == nil || name == "" {
		return nil
	}
	p.mcpMu.Lock()
	servers := append([]*mcpRuntime(nil), p.mcpServers...)
	p.mcpMu.Unlock()
	for _, r := range servers {
		if r != nil && r.cfg.name == name {
			return r
		}
	}
	return nil
}

func mcpErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, coreai.ErrMCPTimeout):
		return "timeout"
	case errors.Is(err, coreai.ErrMCPLimit):
		return "limit"
	case errors.Is(err, coreai.ErrMCPProtocol):
		return "protocol"
	case errors.Is(err, coreai.ErrMCPClosed):
		return "closed"
	case errors.Is(err, coreai.ErrMCPTransport):
		return "transport"
	case errors.Is(err, coreai.ErrMCPToolError):
		return "tool_error"
	case errors.Is(err, coreai.ErrMCPNotInitialized):
		return "not_initialized"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return "error"
	}
}

func (p *Plugin) handleMCP(c *engine.Context, args []string) error {
	sub := "prompt"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	switch sub {
	case "prompt":
		return p.handleMCPPrompt(c, rest)
	case "list", "status":
		return p.handleMCPList(c, rest)
	default:
		p.auditMCP(c, sub, "error", map[string]any{"error": "unknown_subcommand"})
		return p.replyText(c, "用法：/ai mcp prompt <server> <name> [key=value ...] | /ai mcp list [server]")
	}
}

func (p *Plugin) handleMCPList(c *engine.Context, args []string) error {
	if !p.allowed(c, permissionAdmin) {
		p.auditMCP(c, "list", "denied", map[string]any{"reason": "permission"})
		return p.replyText(c, "权限不足：需要 admin 权限。")
	}
	if len(args) > 1 {
		p.auditMCP(c, "list", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai mcp list [server]")
	}
	var filter string
	if len(args) == 1 {
		filter = strings.TrimSpace(args[0])
	}
	p.mcpMu.Lock()
	servers := append([]*mcpRuntime(nil), p.mcpServers...)
	p.mcpMu.Unlock()
	var b strings.Builder
	count := 0
	for _, r := range servers {
		if r == nil {
			continue
		}
		if filter != "" && r.cfg.name != filter {
			continue
		}
		count++
		resources, templates := r.resourceSnapshot()
		prompts := r.promptSnapshot()
		tools := r.toolsSnapshot()
		fmt.Fprintf(&b, "MCP %s（tools=%d resources=%d templates=%d prompts=%d）\n",
			p.redact(r.cfg.name), len(tools), len(resources), len(templates), len(prompts))
		appendMCPNames := func(label string, names []string) {
			if len(names) == 0 {
				return
			}
			if len(names) > 10 {
				names = append(names[:10], fmt.Sprintf("…(+%d)", len(names)-10))
			}
			fmt.Fprintf(&b, "  %s: %s\n", label, p.redact(strings.Join(names, ", ")))
		}
		var toolNames, resourceNames, templateNames, promptNames []string
		for _, item := range tools {
			toolNames = append(toolNames, item.Name)
		}
		for _, item := range resources {
			resourceNames = append(resourceNames, item.Name+"="+item.URI)
		}
		for _, item := range templates {
			templateNames = append(templateNames, item.Name+"="+item.URITemplate)
		}
		for _, item := range prompts {
			promptNames = append(promptNames, item.Name)
		}
		appendMCPNames("tools", toolNames)
		appendMCPNames("resources", resourceNames)
		appendMCPNames("templates", templateNames)
		appendMCPNames("prompts", promptNames)
	}
	if count == 0 {
		p.auditMCP(c, "list", "ok", map[string]any{"servers": 0})
		return p.replyText(c, "没有可用的 MCP 服务器。")
	}
	p.auditMCP(c, "list", "ok", map[string]any{"servers": count})
	return p.replyText(c, strings.TrimSpace(b.String()))
}

func parseMCPPromptArguments(tokens []string, maxArgs int) (map[string]string, string) {
	if len(tokens) > maxArgs {
		return nil, "too_many_arguments"
	}
	if len(tokens) == 0 {
		return nil, ""
	}
	out := make(map[string]string, len(tokens))
	for _, token := range tokens {
		key, value, ok := strings.Cut(token, "=")
		if !ok {
			return nil, "invalid_arguments"
		}
		key = strings.TrimSpace(key)
		if !validMCPPromptArgumentName(key) {
			return nil, "invalid_argument_name"
		}
		if _, exists := out[key]; exists {
			return nil, "duplicate_argument"
		}
		if !validMCPPromptArgumentValue(value) {
			return nil, "invalid_argument_value"
		}
		out[key] = value
	}
	return out, ""
}

func validMCPPromptArgumentName(name string) bool {
	if name == "" || len(name) > 128 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func validMCPPromptArgumentValue(value string) bool {
	if len(value) > maxMCPPromptArgumentValue || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r == 0 || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validateMCPPromptDefinitionArgs(def coreai.MCPPrompt, args map[string]string) string {
	defined := make(map[string]bool, len(def.Arguments))
	for _, arg := range def.Arguments {
		defined[arg.Name] = true
	}
	for name := range args {
		if !defined[name] {
			return "unknown_argument"
		}
	}
	for _, arg := range def.Arguments {
		if arg.Required {
			if _, ok := args[arg.Name]; !ok {
				return "missing_argument"
			}
		}
	}
	return ""
}

func (p *Plugin) lookupMCPPrompt(ctx context.Context, r *mcpRuntime, name string) (coreai.MCPPrompt, bool, error) {
	for _, prompt := range r.promptSnapshot() {
		if prompt.Name == name {
			return prompt, true, nil
		}
	}
	if !r.promptsEnabled() {
		return coreai.MCPPrompt{}, false, nil
	}
	if err := p.refreshMCPPrompts(ctx, r); err != nil {
		return coreai.MCPPrompt{}, false, err
	}
	for _, prompt := range r.promptSnapshot() {
		if prompt.Name == name {
			return prompt, true, nil
		}
	}
	return coreai.MCPPrompt{}, false, nil
}

func (p *Plugin) handleMCPPrompt(c *engine.Context, args []string) error {
	if !p.allowed(c, permissionUse) {
		p.auditMCP(c, "prompt", "denied", map[string]any{"reason": "permission"})
		return p.replyText(c, "权限不足：需要 ai.use 权限。")
	}
	if len(args) < 2 {
		p.auditMCP(c, "prompt", "error", map[string]any{"error": "usage"})
		return p.replyText(c, "用法：/ai mcp prompt <server> <name> [key=value ...]")
	}
	serverName := strings.TrimSpace(args[0])
	promptName := strings.TrimSpace(args[1])
	if serverName == "" || promptName == "" || len(promptName) > 128 {
		p.auditMCP(c, "prompt", "error", map[string]any{"error": "invalid_target"})
		return p.replyText(c, "服务器名或提示词名无效。")
	}
	r := p.mcpRuntimeByName(serverName)
	if r == nil || r.client == nil {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "error": "server_unavailable"})
		return p.replyText(c, "MCP 服务器不存在或不可用。")
	}
	if !mcpPromptAllowed(r.cfg.prompts, promptName) {
		p.auditMCP(c, "prompt", "denied", map[string]any{"server": serverName, "prompt": promptName, "reason": "prompt_not_allowed"})
		return p.replyText(c, "该提示词未启用或未被 prompts.allow 允许。")
	}
	maxArgs := r.cfg.prompts.MaxArguments
	if maxArgs <= 0 {
		maxArgs = defaultMCPPromptArguments
	}
	if maxArgs > maxMCPPromptCommandArgs {
		maxArgs = maxMCPPromptCommandArgs
	}
	argMap, argCode := parseMCPPromptArguments(args[2:], maxArgs)
	if argCode != "" {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": argCode})
		switch argCode {
		case "too_many_arguments":
			return p.replyText(c, fmt.Sprintf("提示词参数过多（最多 %d 个）。", maxArgs))
		case "invalid_arguments":
			return p.replyText(c, "提示词参数格式应为 key=value。")
		case "duplicate_argument":
			return p.replyText(c, "提示词参数不能重复。")
		default:
			return p.replyText(c, "提示词参数名或值无效。")
		}
	}
	ctx := c.Context()
	def, found, err := p.lookupMCPPrompt(ctx, r, promptName)
	if err != nil {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": mcpErrorCode(err)})
		return p.replyText(c, "获取提示词失败："+p.redactError(err))
	}
	if !found {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": "prompt_not_found"})
		return p.replyText(c, "提示词不存在或服务器未提供。")
	}
	if code := validateMCPPromptDefinitionArgs(def, argMap); code != "" {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": code})
		switch code {
		case "missing_argument":
			return p.replyText(c, "缺少提示词要求的必填参数。")
		case "unknown_argument":
			return p.replyText(c, "提示词参数不被该提示词定义允许。")
		default:
			return p.replyText(c, "提示词参数无效。")
		}
	}
	result, err := r.client.GetPrompt(ctx, promptName, argMap)
	if err != nil {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": mcpErrorCode(err)})
		return p.replyText(c, "获取提示词失败："+p.redactError(err))
	}
	rendered, err := coreai.RenderMCPPromptMessages(result)
	if err != nil {
		p.auditMCP(c, "prompt", "error", map[string]any{"server": serverName, "prompt": promptName, "error": "invalid_prompt"})
		return p.replyText(c, "提示词内容无效或过大。")
	}
	rendered = p.redact(rendered)
	ev := c.Event()
	policy, stored := p.effectivePolicy(c.Context(), ev.Chat.ID)
	status, runErr := p.runChatTurn(c, ev.Chat.ID, policy, stored, chatTurnOptions{
		prompt:      rendered,
		appendUser:  true,
		userEntryID: ev.ID + ":user",
	})
	auditMeta := map[string]any{
		"server":    serverName,
		"prompt":    promptName,
		"arguments": len(argMap),
		"messages":  len(result.Messages),
		"outcome":   status,
	}
	if runErr != nil {
		auditMeta["error"] = "reply_failed"
		p.auditMCP(c, "prompt", "error", auditMeta)
		return runErr
	}
	auditStatus := "ok"
	switch status {
	case "ok", "max_rounds":
	case "quota_denied", "budget_denied", "rate_limited", "quota_corrupt", "quota_storage", "quota_busy":
		auditStatus = "denied"
	default:
		auditStatus = "error"
	}
	p.auditMCP(c, "prompt", auditStatus, auditMeta)
	return nil
}
