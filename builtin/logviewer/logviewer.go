// Package logviewer 提供 /logs 查看当前账号作用域内的最近日志。
//
// 账号级 Host 注入的是按账号隔离的日志视图（#563），裸 /logs [n] 只返回归属
// 当前账号的条目；结构化审计查询由 auditlog 插件接管。
package logviewer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "logviewer",
			Version:     "2.0.0",
			Description: "查看当前账号最近日志（/logs [n]）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, fmt.Errorf("logviewer: engine is required")
			}
			logs := pctx.Logs
			def := command.Definition{
				Name:     "logs",
				Usage:    "/logs [n]",
				Summary:  "查看当前账号最近日志",
				Category: "管理",
				// 与文档保持一致：裸 /logs [n] 需要账号级 admin；会话级 chat-admin
				// 无权读取账号日志，更不能读取跨账号或进程级日志（#563）。
				Permissions: []string{"admin"},
			}
			handler := func(c *engine.Context) error {
				if logs == nil {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "日志缓冲未启用。"})
				}
				n := 50
				if args := c.Args(); len(args) > 0 {
					if parsed, err := strconv.Atoi(args[0]); err == nil && parsed > 0 {
						n = parsed
					}
				}
				if n > 200 {
					n = 200
				}
				lines := logs.Tail(n)
				if len(lines) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无日志。"})
				}
				return replyChunks(c, strings.Join(lines, "\n"))
			}
			// 只处理裸 /logs 与 /logs <n>：/logs recent|search|user|action|stats|export
			// 由 auditlog 插件接管结构化审计查询（#168）。两个 matcher 不重叠，
			// 避免同一命令被两个插件重复回复（包括权限不足时的重复提示）。
			onlyBareOrNumber := func(c *engine.Context) bool {
				args := c.Args()
				if len(args) == 0 {
					return true
				}
				parsed, err := strconv.Atoi(args[0])
				return err == nil && parsed > 0
			}
			if err := plugin.RegisterCommandWith(pctx, def, handler, plugin.CommandOptions{
				Rules: []engine.Rule{onlyBareOrNumber},
				OnDenied: func(c *engine.Context) error {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要账号级 admin 权限查看本账号日志（会话级 chat-admin 无权读取日志）。"})
				},
			}, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
				return nil, err
			}
			return &Plugin{}, nil
		},
	}
}

// Plugin 是无状态实例。
type Plugin struct{}

func replyChunks(c *engine.Context, text string) error {
	const max = 3000
	for len(text) > 0 {
		chunk := text
		if len(chunk) > max {
			cut := strings.LastIndexByte(text[:max], '\n')
			if cut <= 0 {
				cut = max
			}
			chunk = text[:cut]
			text = strings.TrimLeft(text[cut:], "\n")
		} else {
			text = ""
		}
		if err := c.Reply(event.Segment{Type: event.SegmentText, Text: chunk}); err != nil {
			return err
		}
	}
	return nil
}
