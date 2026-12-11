// Package ping 是 v2 的最小内置插件：/ping -> pong。
package ping

import (
	"errors"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 是无状态插件实例。
type Plugin struct{}

// New 返回 ping 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       "ping",
			Version:    "1.0.0",
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceBuiltin,
			Isolation:  plugin.IsolationInProc,
		},
		Setup: func(ctx *plugin.Context) (any, error) {
			if ctx.Engine == nil {
				return nil, errors.New("ping: engine is required")
			}
			handler := func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
			}
			ctx.Engine.OnCommand(event.KindGroupMessage, "ping").ID("ping/group").Handle(handler)
			ctx.Engine.OnCommand(event.KindPrivateMessage, "ping").ID("ping/private").Handle(handler)
			return &Plugin{}, nil
		},
	}
}
