package plugintest

import (
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Option 配置 Environment。选项在 New 中按顺序应用；选项校验错误会延迟到
// Start 返回（New 不返回 error）。
type Option func(*config) error

type config struct {
	account      identity.AccountRef
	scope        plugin.Scope
	configs      map[string]map[string]any
	services     map[string]any
	state        state.Store
	primitives   clock.Source
	logger       *slog.Logger
	setupTimeout time.Duration
	err          error
}

func defaultConfig() *config {
	return &config{
		account: identity.AccountRef{
			Tenant:   defaultTenant,
			Platform: defaultPlatform,
			Account:  defaultAccount,
		},
		scope:        plugin.ScopeAccount,
		configs:      make(map[string]map[string]any),
		services:     make(map[string]any),
		setupTimeout: -1,
	}
}

// WithConfig 设置插件 plugins.<name> 的原始配置。
//
// 配置在 Host 启动/重载时按 Descriptor.ConfigSchema 与 ValidateConfig 校验并
// 填充默认值，插件通过 Context.Config 读取校验后的结果。同一插件多次调用时
// 以最后一次为准；传入 nil 等价于空配置。
func WithConfig(pluginName string, cfg map[string]any) Option {
	return func(c *config) error {
		name := strings.TrimSpace(pluginName)
		if name == "" {
			return fmt.Errorf("plugintest: WithConfig: plugin name is required")
		}
		c.configs[name] = cloneMap(cfg)
		if c.configs[name] == nil {
			c.configs[name] = map[string]any{}
		}
		return nil
	}
}

// WithService 注入共享服务（等价于 HostConfig.Services）。
//
// 插件通过 Context.Services[name] 读取。服务名不能为空；同一名称多次设置时
// 以最后一次为准。
func WithService(name string, value any) Option {
	return func(c *config) error {
		key := strings.TrimSpace(name)
		if key == "" {
			return fmt.Errorf("plugintest: WithService: service name is required")
		}
		if c.services == nil {
			c.services = make(map[string]any)
		}
		c.services[key] = value
		return nil
	}
}

// WithState 使用调用方提供的 state.Store 替换默认的内存 Store。
//
// 传入 nil 时忽略该选项并使用默认内存 Store。自定义 Store 不会被 plugintest
// 克隆或重置，适合注入已有数据或在测试后检查底层存储。
func WithState(store state.Store) Option {
	return func(c *config) error {
		if store != nil {
			c.state = store
		}
		return nil
	}
}

// WithAccount 设置测试账号（默认 test/test/test）。
//
// 账号必须通过 identity.AccountRef.Validate；非法账号会让 Start 返回错误。
// 注入事件的 Tenant/Platform/Account 默认取自该账号。
func WithAccount(account identity.AccountRef) Option {
	return func(c *config) error {
		c.account = account
		return nil
	}
}

// WithPrimitives 注入时间、随机与 ID 原语。
//
// 未设置的字段由 plugintest 补齐为确定性默认值（固定起点的虚拟时钟、固定种子
// 的随机源与 ID 生成器）。传入 clock.Deterministic 或自定义 clock.Source 可
// 覆盖全部/部分原语；注意虚拟时钟不会自动推进，需要调用方持有并手动推进。
func WithPrimitives(primitives clock.Source) Option {
	return func(c *config) error {
		c.primitives = primitives
		return nil
	}
}

// WithLogger 设置注入到 Host 与插件 Context.Logger 的 slog.Logger。
//
// 传入 nil 时使用丢弃输出的默认 logger。
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) error {
		if logger != nil {
			c.logger = logger
		}
		return nil
	}
}

// WithScope 设置 Host 作用域（account/node/cluster，默认 account）。
//
// 非法作用域会让 Start 返回错误。scope 为 account 时 Host 必须携带账号，
// Environment 始终提供通过校验的账号。
func WithScope(scope plugin.Scope) Option {
	return func(c *config) error {
		c.scope = scope
		return nil
	}
}

// WithSetupTimeout 设置 HostConfig.SetupTimeout（覆盖单个 Setup/Activate/Reload
// 钩子的超时）。
//
// 默认 -1 表示不限制超时：钩子同步执行，插件在 Setup/Activate 中观察到的
// pctx.Ctx 是环境生命周期根 context，会保持到 Stop/Close 才取消。传入正值
// 时启用 Host 的 Setup 超时（派生带 deadline 的子 context，并在钩子返回后
// cancel）；传入 0 交由 Host 使用其默认 10s。需要测试超时分支时传入较小正值
// 并配合可控时钟/同步原语，不要依赖真实时间等待。
func WithSetupTimeout(timeout time.Duration) Option {
	return func(c *config) error {
		c.setupTimeout = timeout
		return nil
	}
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	maps.Copy(out, src)
	return out
}
