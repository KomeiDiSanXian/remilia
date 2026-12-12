// Package about 提供 /about 版本信息。
package about

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"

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
			Name:        "about",
			Version:     "2.0.0",
			Description: "版本与运行环境信息",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: func(pctx *plugin.Context) (any, error) {
			if pctx.Engine == nil {
				return nil, errors.New("about: engine is required")
			}
			def := command.Definition{
				Name:     "about",
				Aliases:  []string{"version"},
				Usage:    "/about",
				Summary:  "查看版本信息",
				Category: "通用",
			}
			handler := func(c *engine.Context) error {
				return c.Reply(event.Segment{Type: event.SegmentText, Text: text()})
			}
			for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
				pctx.Engine.OnDefinition(kind, def).ID("about/" + string(kind)).Handle(handler)
			}
			return &Plugin{}, nil
		},
	}
}

// Plugin 是无状态插件实例。
type Plugin struct{}

func text() string {
	version := "dev"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	return fmt.Sprintf("Remilia v2\n版本：%s\nGo：%s\n平台：%s/%s", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
