package app

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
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
// 加载顺序：读取 .wasm → 校验 Manifest（固定 wasm/sandbox，携带显式能力
// 授予）→ 配置了 plugins.trust 时执行 Registry.Verify（manifest + artifact
// 哈希/签名）→ 编译并静态检查 ABI → Registry.Register。任何一步失败都中止
// 启动，错误文本包含插件名与路径，便于直接修复配置。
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
		if err := plugin.ValidatePluginName(name); err != nil {
			return fmt.Errorf("config: external_plugins[%d]: invalid plugin name %q: %w", i, name, err)
		}
		if ep.StateSchemaVersion > 0 {
			return fmt.Errorf("config: external plugin %q: %w", name, plugin.ErrStateSchemaMigrationUnsupported)
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("config: external plugin %q: wasm module %s is not readable: %w (build the module or fix external_plugins[].path)", name, path, err)
		}
		// 校验能力声明并通过共享 RuntimeManifest 构造 manifest，确保安装包
		// lockfile 哈希与运行期 external_plugins 重建结果一致（#424/#427）。
		caps, capErr := plugin.ParseCapabilities(ep.Capabilities)
		if capErr != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, capErr)
		}
		manifest := pkgmgr.RuntimeManifest(pkgmgr.ExternalPlugin{
			Name:               name,
			Path:               path,
			Version:            ep.Version,
			Scope:              ep.Scope,
			Events:             ep.Events,
			Capabilities:       ep.Capabilities,
			StateSchemaVersion: ep.StateSchemaVersion,
		})
		manifest.Capabilities = caps
		kinds, err := wasm.ParseEventKinds(ep.Events)
		if err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
		opts, err := externalPluginOptions(ep, registry, logger, kinds)
		if err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
		factory, err := wasm.Factory(path, manifest, opts)
		if err != nil {
			return fmt.Errorf("config: external plugin %q: %w", name, err)
		}
		if err := registry.Register(factory); err != nil {
			return fmt.Errorf("config: external plugin %q: %w", name, err)
		}
	}
	return nil
}

// externalPluginOptions 把 YAML 限制/HTTP 策略转换为 wasm.Options 并校验。
func externalPluginOptions(ep ExternalPluginConfig, registry *plugin.Registry, logger *slog.Logger, kinds []event.Kind) (wasm.Options, error) {
	if err := plugin.ValidateConfigSchema(ep.ConfigSchema); err != nil {
		return wasm.Options{}, fmt.Errorf("config_schema: %w", err)
	}
	limits := ep.Limits
	if limits.MaxModuleBytes < 0 {
		return wasm.Options{}, fmt.Errorf("limits.max_module_bytes must be >= 0")
	}
	if limits.MaxConcurrency < 0 {
		return wasm.Options{}, fmt.Errorf("limits.max_concurrency must be >= 0")
	}
	if ep.HTTP.MaxRequestBytes < 0 || ep.HTTP.MaxResponseBytes < 0 {
		return wasm.Options{}, fmt.Errorf("http.max_request_bytes/max_response_bytes must be >= 0")
	}
	callTimeout, err := parseOptionalPluginDuration("limits.call_timeout", limits.CallTimeout)
	if err != nil {
		return wasm.Options{}, err
	}
	httpTimeout, err := parseOptionalPluginDuration("http.timeout", ep.HTTP.Timeout)
	if err != nil {
		return wasm.Options{}, err
	}
	opts := wasm.Options{
		MemoryLimitPages: limits.MemoryLimitPages,
		CallTimeout:      callTimeout,
		ResponseSizeMax:  limits.ResponseSizeMax,
		MaxModuleBytes:   limits.MaxModuleBytes,
		MaxConcurrency:   limits.MaxConcurrency,
		Registry:         registry,
		Logger:           logger,
		Events:           kinds,
		ConfigSchema:     append([]plugin.ConfigField(nil), ep.ConfigSchema...),
		HTTPPolicy: wasm.HTTPPolicy{
			AllowedHosts:         append([]string(nil), ep.HTTP.AllowedHosts...),
			AllowedSchemes:       append([]string(nil), ep.HTTP.AllowedSchemes...),
			AllowedMethods:       append([]string(nil), ep.HTTP.AllowedMethods...),
			AllowedHeaders:       append([]string(nil), ep.HTTP.AllowedHeaders...),
			MaxRequestBytes:      ep.HTTP.MaxRequestBytes,
			MaxResponseBytes:     ep.HTTP.MaxResponseBytes,
			Timeout:              httpTimeout,
			Secrets:              cloneStringMap(ep.HTTP.Secrets),
			AllowPrivateNetworks: ep.HTTP.AllowPrivateNetworks,
		},
	}
	if err := wasm.ValidateOptions(opts); err != nil {
		return wasm.Options{}, err
	}
	return opts, nil
}

func parseOptionalPluginDuration(field, raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q: %w", field, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", field)
	}
	return d, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

// validateExternalPlugins 校验 external_plugins 的必填字段、作用域、能力、
// 事件类型、沙箱限制与 HTTP 策略。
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
		if err := plugin.ValidatePluginName(name); err != nil {
			return fmt.Errorf("config: external_plugins[%d]: invalid plugin name %q: %w", i, name, err)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("config: external_plugins[%d]: duplicate plugin name %q", i, name)
		}
		if ep.StateSchemaVersion < 0 {
			return fmt.Errorf("config: external_plugins[%d] (%s): state_schema_version must be >= 0", i, name)
		}
		if ep.StateSchemaVersion > 0 {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, plugin.ErrStateSchemaMigrationUnsupported)
		}
		seen[name] = struct{}{}
		switch scope := plugin.Scope(strings.TrimSpace(ep.Scope)); scope {
		case "", plugin.ScopeAccount, plugin.ScopeNode, plugin.ScopeCluster:
		default:
			return fmt.Errorf("config: external_plugins[%d] (%s): unsupported scope %q (account|node|cluster)", i, name, ep.Scope)
		}
		kinds, err := wasm.ParseEventKinds(ep.Events)
		if err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
		if _, err := plugin.ParseCapabilities(ep.Capabilities); err != nil {
			return fmt.Errorf("config: external_plugins[%d] (%s): %w", i, name, err)
		}
		if _, err := externalPluginOptions(ep, nil, nil, kinds); err != nil {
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
