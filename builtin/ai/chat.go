package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	maxPromptRunes       = 8000
	historyEntryMaxRunes = 500
	maxToolCallsPerRound = 8
)

func (p *Plugin) handleChat(c *engine.Context, prompt string) error {
	if !p.allowed(c, permissionUse) {
		return p.replyText(c, "权限不足：需要 ai.use 权限。")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return p.replyText(c, "用法："+defUsage(c))
	}
	if utf8.RuneCountInString(prompt) > maxPromptRunes {
		return p.replyText(c, fmt.Sprintf("提示词过长（上限 %d 字符）。", maxPromptRunes))
	}
	return p.run(c, p.buildRequest(c, prompt))
}

func (p *Plugin) buildRequest(c *engine.Context, prompt string) coreai.Request {
	messages := make([]coreai.Message, 0, p.historyLimit+2)
	if system := strings.TrimSpace(p.systemPrompt); system != "" {
		messages = append(messages, coreai.Message{Role: coreai.RoleSystem, Content: system})
	}
	messages = append(messages, p.historyMessages(c)...)
	messages = append(messages, coreai.Message{Role: coreai.RoleUser, Content: prompt})
	return coreai.Request{
		Model:     p.currentModel(),
		Messages:  messages,
		Tools:     p.registry.List(),
		MaxTokens: p.maxTokens,
	}
}

// historyMessages 从 messagelog 读取最近对话并过滤当前事件。
//
// 读取失败只降级为“无历史”，不阻断本轮对话；历史正文按条截断，避免单条
// 长消息把提示词挤出预算。
func (p *Plugin) historyMessages(c *engine.Context) []coreai.Message {
	if p.historyLimit <= 0 {
		return nil
	}
	source := p.historySource()
	if source == nil {
		return nil
	}
	ev := c.Event()
	entries, err := source.RecentHistory(c.Context(), ev.Chat.ID, p.historyLimit)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("ai: load message history failed", "chat", ev.Chat.ID, "error", err)
		}
		return nil
	}
	out := make([]coreai.Message, 0, len(entries))
	for _, entry := range entries {
		if entry.EventID == ev.ID {
			continue
		}
		text := strings.TrimSpace(entry.Text)
		if text == "" {
			continue
		}
		text = truncateRunes(text, historyEntryMaxRunes)
		if entry.UserID != "" {
			text = "用户 " + entry.UserID + "：" + text
		}
		out = append(out, coreai.Message{Role: coreai.RoleUser, Content: text})
	}
	return out
}

func (p *Plugin) historySource() historyProvider {
	if p.resolveHistory != nil {
		return p.resolveHistory()
	}
	return p.history
}

func (p *Plugin) run(c *engine.Context, req coreai.Request) error {
	if p.provider == nil {
		return p.replyText(c, "AI 提供方未初始化。")
	}
	authorizer := coreai.AuthorizerFunc(func(ctx context.Context, permission string) bool {
		if p.engine == nil {
			return false
		}
		return p.engine.Authorize(ctx, c.Event(), permission)
	})
	for round := 0; ; round++ {
		resp, err := p.complete(c.Context(), c, req, fmt.Sprintf("ai-%d", round))
		if err != nil {
			if p.logger != nil {
				p.logger.Warn("ai: provider call failed", "provider", p.providerName, "error", err)
			}
			return p.replyText(c, "AI 调用失败："+err.Error())
		}
		if len(resp.Message.ToolCalls) == 0 {
			return p.replyMarkdown(c, resp.Message.Content)
		}
		if round >= p.maxToolRounds {
			return p.replyText(c, fmt.Sprintf("已达到工具调用上限（%d 轮），本轮工具调用未执行。", p.maxToolRounds))
		}
		req.Messages = append(req.Messages, coreai.Message{
			Role:      coreai.RoleAssistant,
			Content:   resp.Message.Content,
			ToolCalls: append([]coreai.ToolCall(nil), resp.Message.ToolCalls...),
		})
		for i, call := range resp.Message.ToolCalls {
			if i >= maxToolCallsPerRound {
				req.Messages = append(req.Messages, coreai.Message{
					Role:       coreai.RoleTool,
					Name:       call.Name,
					ToolCallID: call.ID,
					Content:    "超过单轮工具调用上限，未执行。",
				})
				continue
			}
			output, execErr := p.registry.Execute(c.Context(), call.Name, call.Arguments, authorizer)
			status := "ok"
			content := output
			switch {
			case execErr == nil:
			case errors.Is(execErr, coreai.ErrToolDenied):
				status = "denied"
				content = "工具调用被拒绝：当前用户没有所需权限，工具未执行。"
			default:
				status = "error"
				content = "工具执行失败：" + execErr.Error()
			}
			p.auditTool(c, call, status, execErr)
			req.Messages = append(req.Messages, coreai.Message{
				Role:       coreai.RoleTool,
				Name:       call.Name,
				ToolCallID: call.ID,
				Content:    content,
			})
		}
	}
}

// complete 走流式或非流式补全。
//
// 流式只发送累计快照（engine.Context.Stream 的契约），并在最后发送 Final；
// 工具调用回合不发送正文分片，等下一轮拿到最终回答后再开流。平台未声明
// Stream 能力时直接走 Chat，把整条回复作为普通消息发送。
func (p *Plugin) complete(ctx context.Context, c *engine.Context, req coreai.Request, id string) (coreai.Response, error) {
	if !p.stream || !p.streamSupported {
		return p.provider.Chat(ctx, req)
	}
	var text strings.Builder
	seq := 0
	var resp coreai.Response
	err := p.provider.Stream(ctx, req, func(delta coreai.Delta) error {
		if delta.Content != "" {
			text.WriteString(delta.Content)
			if err := c.Stream(id, seq, false, text.String()); err != nil {
				return err
			}
			seq++
		}
		if len(delta.ToolCalls) > 0 {
			resp.Message.ToolCalls = append([]coreai.ToolCall(nil), delta.ToolCalls...)
		}
		if delta.Usage != nil {
			resp.Usage = *delta.Usage
		}
		return nil
	})
	if err != nil {
		return coreai.Response{}, err
	}
	resp.Message.Role = coreai.RoleAssistant
	resp.Message.Content = text.String()
	resp.Model = req.Model
	if len(resp.Message.ToolCalls) == 0 {
		if seq == 0 {
			text.WriteString("（模型没有返回内容）")
		}
		if err := c.Stream(id, seq, true, text.String()); err != nil {
			return coreai.Response{}, err
		}
	} else if seq > 0 {
		// 模型同时给了正文与工具调用：先结束本条流，下一轮使用新的流 ID。
		if err := c.Stream(id, seq, true, text.String()); err != nil {
			return coreai.Response{}, err
		}
	}
	return resp, nil
}

func (p *Plugin) auditTool(c *engine.Context, call coreai.ToolCall, status string, execErr error) {
	if p.audit == nil {
		return
	}
	ev := c.Event()
	meta := map[string]any{"tool": call.Name, "status": status}
	if execErr != nil {
		meta["error"] = execErr.Error()
	}
	p.audit(plugin.AuditRecord{
		Time:    time.Now().UTC(),
		UserID:  ev.Sender.ID,
		ChatID:  ev.Chat.ID,
		Action:  "ai.tool",
		Content: call.Name,
		Account: ev.AccountRef().Key(),
		Meta:    meta,
	})
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + "…"
}
