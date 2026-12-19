// Package about 提供 /about 版本信息。
package about

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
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
				return c.Reply(event.Segment{Type: event.SegmentText, Text: text(pctx.Services)})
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

func text(services map[string]any) string {
	info, ok := debug.ReadBuildInfo()
	return formatAbout(services, resolveVersion(info, ok))
}

// versionFromServices 提取 Host 注入的运行期版本服务，兼容值/指针两种形式（#578）。
func versionFromServices(services map[string]any) (plugin.VersionInfo, bool) {
	if services == nil {
		return plugin.VersionInfo{}, false
	}
	switch v := services[plugin.ServiceVersion].(type) {
	case plugin.VersionInfo:
		return v, true
	case *plugin.VersionInfo:
		if v == nil {
			return plugin.VersionInfo{}, false
		}
		return *v, true
	default:
		return plugin.VersionInfo{}, false
	}
}

// formatAbout 优先使用注入的分布版/框架版本信息；服务缺失或未提供版本字段时
// 回退到构建信息解析结果，保证测试/开发构建输出稳定。
func formatAbout(services map[string]any, fallbackVersion string) string {
	info, ok := versionFromServices(services)
	if !ok {
		return formatText(fallbackVersion)
	}
	distribution := strings.TrimSpace(info.Distribution)
	framework := strings.TrimSpace(info.Framework)
	commit := strings.TrimSpace(info.Commit)
	built := strings.TrimSpace(info.Built)
	if distribution == "" && framework == "" {
		if commit == "" && built == "" {
			return formatText(fallbackVersion)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Remilia v2\n版本：%s\n", fallbackVersion)
		if commit != "" {
			fmt.Fprintf(&b, "提交：%s\n", commit)
		}
		if built != "" {
			fmt.Fprintf(&b, "构建时间：%s\n", built)
		}
		fmt.Fprintf(&b, "Go：%s\n平台：%s/%s", runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return b.String()
	}
	var b strings.Builder
	b.WriteString("Remilia v2\n")
	if distribution != "" {
		fmt.Fprintf(&b, "发行版本：%s\n", distribution)
	}
	if framework != "" {
		fmt.Fprintf(&b, "框架版本：%s\n", framework)
	}
	if commit != "" {
		fmt.Fprintf(&b, "提交：%s\n", commit)
	}
	if built != "" {
		fmt.Fprintf(&b, "构建时间：%s\n", built)
	}
	fmt.Fprintf(&b, "Go：%s\n平台：%s/%s", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return b.String()
}

// resolveVersion 从构建信息解析展示版本；开发构建或非主模块时回退 dev。
func resolveVersion(info *debug.BuildInfo, ok bool) string {
	if ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// formatText 生成无注入版本服务时的 /about 回复文本。
func formatText(version string) string {
	return fmt.Sprintf("Remilia v2\n版本：%s\nGo：%s\n平台：%s/%s", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
