// Package hello 是最小原生 Go 插件示例（#743）。
//
// 它在 plugin.Descriptor 的 Manifest 中声明插件元数据，并在 Setup 中校验
// Engine 后注册 /hello [name] 命令；完整 Host/Engine 测试见 hello_test.go。
package hello

import (
	"errors"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	pluginName = "hello"
	version    = "1.0.0"
)

// Plugin 是 hello 插件的运行时实例（无可变状态）。
type Plugin struct{}

// New 返回 hello 插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        pluginName,
			Version:     version,
			Description: "最小原生插件示例：回复 /hello [name]",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceNative,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, errors.New("hello: engine is required")
			}
			def := command.Definition{
				Name:     "hello",
				Usage:    "/hello [name]",
				Summary:  "打招呼",
				Category: "示例",
			}
			handler := func(c *engine.Context) error {
				name := "world"
				if args := c.Args(); len(args) > 0 {
					name = args[0]
				}
				return c.Reply(event.Segment{Type: event.SegmentText, Text: "hello, " + name})
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).ID("hello/" + string(kind)).Handle(handler)
			}
			return &Plugin{}, nil
		},
	}
}
