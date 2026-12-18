package app

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
)

// DefaultExternalPluginVersion 是未配置 version 时使用的 manifest 版本。
//
// 配置 plugins.trust 时必须把它改成签名时使用的版本，否则 lockfile 的
// version drift 检查会失败。
const DefaultExternalPluginVersion = pkgmgr.DefaultExternalPluginVersion

// RegisterExternalPlugins 编译并注册 external_plugins 声明的 WASM 插件。
//
// 加载顺序：读取 .wasm → 校验 Manifest（固定 wasm/sandbox）→ 配置了
// plugins.trust 时执行 Registry.Verify（manifest + artifact 哈希/签名）→
// 编译并静态检查 ABI → Registry.Register。任何一步失败都中止启动，错误
// 文本包含插件名与路径，便于直接修复配置。
//
// 该方法只编译、不实例化；guest 的 start 段要等 Host Setup 才会执行。
func (c *Config) RegisterExternalPlugins(registry *plugin.Registry, logger *slog.Logger) error {
	if len(c.ExternalPlugins) == 0 {
		return nil
	}
	if registry == nil {
		return errors.New("config: external_plugins requires a plugin registry")
	}
	for i, ep := range c.ExternalPlugins {
		name := strings.TrimSpace(ep.Name)
		path := strings.TrimSpace(ep.Path)
		if name == "" || path == "" {
			return fmt.Errorf("config: external_plugins[%d] requires name and path", i)
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("config: external plugin %q: wasm module %s is not readable: %w (build the module or fix external_plugins[].path)", name, path, err)
		}
		// 与包管理器使用同一 manifest 构造函数，保证安装后的 lockfile
		// manifest 哈希在启动加载时仍然一致（#427）。
		manifest := pkgmgr.RuntimeManifest(pkgmgr.ExternalPlugin{
			Name:    name,
			Path:    path,
			Version: ep.Version,
			Scope:   ep.Scope,
			Events:  ep.Events,
		})
		kinds, err := wasm.ParseEventKinds(ep.Events)
		if err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
		factory, err := wasm.Factory(path, manifest, wasm.Options{Registry: registry, Logger: logger, Events: kinds})
		if err != nil {
			return fmt.Errorf("config: external plugin %q: %w", name, err)
		}
		if err := registry.Register(factory); err != nil {
			return fmt.Errorf("config: external plugin %q: %w", name, err)
		}
	}
	return nil
}

// validateExternalPlugins 校验 external_plugins 的必填字段、作用域与重名。
//
// 路径是否存在、WASM 是否可编译、信任策略是否放行都在注册阶段检查；这里
// 只做不依赖文件系统的静态校验，保证 --check 的配置解析稳定。
func (c *Config) validateExternalPlugins() error {
	seen := make(map[string]struct{}, len(c.ExternalPlugins))
	for i, ep := range c.ExternalPlugins {
		name := strings.TrimSpace(ep.Name)
		if name == "" {
			return fmt.Errorf("config: external_plugins[%d]: name is required", i)
		}
		if strings.TrimSpace(ep.Path) == "" {
			return fmt.Errorf("config: external_plugins[%d] (%s): path is required", i, name)
		}
		if name == "trust" || name == "registry" {
			return fmt.Errorf("config: external_plugins[%d]: %q is reserved for plugins.%s", i, name, name)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("config: external_plugins[%d]: duplicate plugin name %q", i, name)
		}
		seen[name] = struct{}{}
		switch scope := plugin.Scope(strings.TrimSpace(ep.Scope)); scope {
		case "", plugin.ScopeAccount, plugin.ScopeNode, plugin.ScopeCluster:
		default:
			return fmt.Errorf("config: external_plugins[%d] (%s): unsupported scope %q (account|node|cluster)", i, name, ep.Scope)
		}
		if _, err := wasm.ParseEventKinds(ep.Events); err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
	}
	return nil
}

func externalVersion(raw string) string {
	if version := strings.TrimSpace(raw); version != "" {
		return version
	}
	return DefaultExternalPluginVersion
}

func externalScope(raw string) plugin.Scope {
	if scope := plugin.Scope(strings.TrimSpace(raw)); scope != "" {
		return scope
	}
	// 事件桥接需要 Host 提供 Engine；分发版目前只有 account Host 持有
	// engine，因此默认 account，避免“加载成功但永远收不到事件”。
	return plugin.ScopeAccount
}
