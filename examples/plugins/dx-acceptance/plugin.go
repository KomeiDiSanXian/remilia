// Package dxacceptance 是 Plugin DX Acceptance Test 的独立 Go module 验收插件。
//
// 它演示第三方开发者仅使用公共扩展 API（无 internal/、无 cmd/、不读取 Host 内部状态）
// 完成：类型化配置、声明必选/可选依赖与能力、订阅消息事件并回复、拥有 State 与
// 资源作用域、单元/集成测试、Manifest 校验以及 Distribution 公共 API 嵌入与 Reload。
package dxacceptance

import (
	"context"
	"fmt"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	PluginName = "dx-acceptance"
	Version    = "1.0.0"
)

// Plugin 是验收插件运行期实例。
type Plugin struct {
	mu        sync.RWMutex
	cfg       Config
	state     state.Store
	storage   *plugin.DependencyHandle[*Storage]
	resources *plugin.Resources
}

// New 返回验收插件 Descriptor。
func New() *plugin.Descriptor {
	var current *Plugin
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:   "v2",
			Name:         PluginName,
			Version:      Version,
			Description:  "Plugin DX Acceptance Test reference plugin",
			Scope:        plugin.ScopeAccount,
			Source:       plugin.SourceNative,
			Isolation:    plugin.IsolationInProc,
			Deps:         []string{StoragePluginName},
			OptionalDeps: []string{"metrics"},
			Capabilities: []plugin.Capability{
				plugin.CapabilityConfig,
				plugin.CapabilityState,
			},
		},
		ConfigSchema: plugin.MustSchemaFor[Config](),
		Setup: func(pctx *plugin.Context) (any, error) {
			cfg, err := plugin.DecodeConfig[Config](pctx.Config)
			if err != nil {
				return nil, err
			}
			// 必选依赖：一次性类型化快照 + 可跟随 Reload/Disable/Enable 的实时句柄。
			if _, err := plugin.RequireService[*Storage](pctx, StoragePluginName); err != nil {
				return nil, err
			}
			storage, err := plugin.WatchDependency[*Storage](pctx, StoragePluginName)
			if err != nil {
				return nil, err
			}
			// 可选依赖缺失必须被容忍（本验收 Distribution 未安装 metrics）。
			_, _ = plugin.OptionalService[any](pctx, "metrics")

			resources := plugin.NewResources(pctx)
			resources.Go(func(ctx context.Context) {
				<-ctx.Done()
			})
			current = &Plugin{cfg: cfg, state: pctx.State, storage: storage, resources: resources}
			def := command.Definition{
				Name:     "dx",
				Usage:    "/dx [name]",
				Summary:  "Plugin DX acceptance greeting",
				Category: "示例",
			}
			if err := plugin.RegisterCommand(pctx, def, current.handleDX, event.KindGroupMessage, event.KindPrivateMessage); err != nil {
				return nil, err
			}
			return current, nil
		},
		Activate: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Start(pctx.Ctx)
		},
		Deactivate: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Stop(pctx.Ctx)
		},
		Teardown: func(pctx *plugin.Context) error {
			if current == nil {
				return nil
			}
			return current.resources.Close(pctx.Ctx)
		},
		Reload: func(prev any, pctx *plugin.Context) (any, error) {
			p, ok := prev.(*Plugin)
			if !ok {
				return nil, fmt.Errorf("%s: unexpected instance type %T", PluginName, prev)
			}
			cfg, err := plugin.DecodeConfig[Config](pctx.Config)
			if err != nil {
				return nil, err
			}
			p.setConfig(cfg)
			return p, nil
		},
	}
}

func (p *Plugin) config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func (p *Plugin) setConfig(cfg Config) {
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
}
