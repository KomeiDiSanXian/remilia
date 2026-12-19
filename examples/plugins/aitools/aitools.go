// Package aitools 是 #435 的示例插件：展示如何通过 plugin.Context.AITools
// 注册插件 AI 工具，并用 command.Definition.Tool 显式 opt-in 暴露类型化命令工具。
//
// 该插件默认只注册工具，不发起网络或消息副作用；示例命令 /example 需要
// command:example 权限，对应 AI 工具需要 ai.tool.example.cmd 权限，二者在
// 每次工具调用前都会检查。工具名为 plugin_aitools_lookup 与 cmd_example。
package aitools

import (
	"context"
	"fmt"
	"strings"

	coreai "github.com/KomeiDiSanXian/remilia/v2/ai"
	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// New 返回示例插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "aitools",
			Version:     "1.0.0",
			Description: "Example plugin AI tool provider and opt-in command-as-tool",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceNative,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("aitools: engine is required")
	}
	if pctx.AITools == nil {
		return nil, fmt.Errorf("aitools: AI tool registrar is missing")
	}
	if err := pctx.AITools.Register(coreai.Tool{
		Name:        "lookup",
		Description: "示例插件工具：按关键词返回本地演示结果（无网络请求）",
		Schema: jsonx.RawMessage(`{
			"type":"object",
			"properties":{
				"query":{"type":"string","description":"关键词"},
				"limit":{"type":"integer","minimum":1,"maximum":5,"default":1}
			},
			"required":["query"],
			"additionalProperties":false
		}`),
		Permission: "ai.tool.example.lookup",
	}, coreai.ToolExecutorFunc(func(ctx context.Context, raw jsonx.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := jsonx.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("aitools: invalid lookup arguments")
		}
		query := strings.TrimSpace(args.Query)
		if query == "" {
			return "", fmt.Errorf("aitools: query is required")
		}
		limit := args.Limit
		if limit <= 0 {
			limit = 1
		}
		if limit > 5 {
			limit = 5
		}
		items := make([]string, 0, limit)
		for i := 1; i <= limit; i++ {
			items = append(items, fmt.Sprintf("%d:%s", i, query))
		}
		return "示例工具结果：" + strings.Join(items, ", "), nil
	})); err != nil {
		return nil, fmt.Errorf("aitools: register AI tool: %w", err)
	}

	minCount, maxCount := float64(1), float64(3)
	example := command.Definition{
		Name:        "example",
		Usage:       "/example <topic> [count] [mode] [--verbose]",
		Summary:     "示例命令（可显式 opt-in 为 AI 工具）",
		Description: "演示类型化参数与 flag 映射到 AI 工具 schema",
		Category:    "示例",
		Permissions: []string{"command:example"},
		Arguments: []command.Argument{
			{Name: "topic", Type: command.ArgText, Required: true, Usage: "主题"},
			{Name: "count", Type: command.ArgInt, Default: "1", Min: &minCount, Max: &maxCount, Usage: "数量"},
			{Name: "mode", Type: command.ArgText, Default: "brief", Choices: []string{"brief", "full"}, Usage: "模式"},
		},
		Flags: []command.Argument{
			{Name: "verbose", Type: command.ArgBool, Default: "false", Usage: "输出详细信息"},
		},
		Tool: &command.ToolSpec{
			Name:        "cmd_example",
			Description: "示例 opt-in 命令工具：按主题/数量/模式生成演示输出",
			Permission:  "ai.tool.example.cmd",
		},
	}
	handler := func(c *engine.Context) error {
		def, ok := c.Definition()
		if !ok {
			return fmt.Errorf("aitools: command definition missing")
		}
		inv, ok := c.Invocation()
		if !ok {
			return fmt.Errorf("aitools: command invocation missing")
		}
		bound, err := def.Bind(inv)
		if err != nil {
			return err
		}
		if _, err := def.BindFlags(inv); err != nil {
			return err
		}
		topic, _ := bound.String("topic")
		count, _ := bound.Int("count")
		mode, _ := bound.String("mode")
		verbose, _ := c.Flag("verbose")
		return c.Reply(event.Segment{
			Type: event.SegmentText,
			Text: fmt.Sprintf("example: topic=%s count=%d mode=%s verbose=%s", topic, count, mode, verbose),
		})
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		pctx.Engine.OnDefinition(kind, example).ID("aitools/example/" + string(kind)).Handle(handler)
	}

	// 未设置 Tool 的命令保持不暴露（opt-in 语义）。
	internal := command.Definition{
		Name:        "example_internal",
		Usage:       "/example_internal",
		Summary:     "未 opt-in 的命令（不会成为 AI 工具）",
		Permissions: []string{"admin"},
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		pctx.Engine.OnDefinition(kind, internal).ID("aitools/internal/" + string(kind)).Handle(func(c *engine.Context) error {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "internal"})
		})
	}
	return &Plugin{}, nil
}

// Plugin 是示例插件实例。
type Plugin struct{}
