package ai

import (
	"context"
	"errors"
	"strings"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/workflow"
)

// Complete 实现 workflow.AIService，供声明式工作流 ai 动作调用。
//
// 权限由 workflow 执行器按事件 Authorizer 先检查；这里复用 ai 插件的 Provider、
// 模型/默认系统提示词与秘密脱敏，响应正文不包含配置 API key 或一次性码。
func (p *Plugin) Complete(ctx context.Context, req workflow.AIRequest) (string, error) {
	if p == nil || !p.enabled || p.provider == nil {
		return "", errors.New("ai: service is disabled")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	system := strings.TrimSpace(req.System)
	if system == "" {
		system = strings.TrimSpace(p.systemPrompt)
	}
	messages := make([]coreai.Message, 0, 2)
	if system != "" {
		messages = append(messages, coreai.Message{Role: coreai.RoleSystem, Content: system})
	}
	messages = append(messages, coreai.Message{Role: coreai.RoleUser, Content: req.Prompt})
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.currentModel()
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	resp, err := p.provider.Chat(ctx, coreai.Request{
		Model:     model,
		Messages:  messages,
		MaxTokens: maxTokens,
	})
	if err != nil {
		return "", err
	}
	return p.redact(resp.Message.Content), nil
}

// 编译期接口断言。
var _ workflow.AIService = (*Plugin)(nil)
