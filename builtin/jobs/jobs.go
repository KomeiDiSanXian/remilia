// Package jobs 暴露账号级 scheduler 的只读列表与手动触发命令。
package jobs

import (
	"fmt"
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
			Name:        "jobs",
			Version:     "2.0.0",
			Description: "查看/手动触发账号级 scheduler 任务",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, fmt.Errorf("jobs: engine is required")
			}
			sched := pctx.Scheduler
			def := command.Definition{
				Name:        "job",
				Usage:       "/job <list|run> [name]",
				Summary:     "查看或手动触发定时任务",
				Category:    "管理",
				Permissions: []string{"admin"},
			}
			handler := func(c *engine.Context) error {
				if sched == nil {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "scheduler 未启用。"})
				}
				args := c.Args()
				if len(args) == 0 {
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
				}
				switch args[0] {
				case "list":
					names := sched.Jobs()
					if len(names) == 0 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "暂无定时任务。"})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "定时任务：" + strings.Join(names, ", ")})
				case "run":
					if len(args) < 2 {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：/job run <name>"})
					}
					if err := sched.RunNow(c.Context(), args[1]); err != nil {
						return c.Reply(event.Segment{Type: event.SegmentText, Text: err.Error()})
					}
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "已执行 " + args[1] + "。"})
				default:
					return c.Reply(event.Segment{Type: event.SegmentText, Text: "未知子命令：" + args[0]})
				}
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).
					ID("jobs/" + string(kind)).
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
