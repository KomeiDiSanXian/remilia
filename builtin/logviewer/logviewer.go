// Package logviewer 提供 /logs 查看进程内最近日志。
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
			Description: "查看进程最近日志（/logs）",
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
				Name:        "logs",
				Usage:       "/logs [n]",
				Summary:     "查看最近日志",
				Category:    "管理",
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
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).
					ID("logviewer/" + string(kind)).
					OnDenied(func(c *engine.Context) error {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "权限不足：需要 admin 权限。"})
					}).
					Handle(handler)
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
