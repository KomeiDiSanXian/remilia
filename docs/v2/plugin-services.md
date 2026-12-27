# v2 插件服务与依赖的类型化访问

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x）

插件通过 `plugin.Context.Services` 获取框架服务与同 scope 依赖实例。为了减少字符串键与类型断言的样板代码，并提供清晰的“一次性快照 / 实时依赖”区分，Go 1.27 泛型方法提供以下公共入口：

```go
func (ctx *plugin.Context) RequireService[T any](name string) (T, error)
func (ctx *plugin.Context) OptionalService[T any](name string) (T, bool)
func (ctx *plugin.Context) WatchDependency[T any](name string) (*plugin.DependencyHandle[T], error)
func (ctx *plugin.Context) DecodeConfig[T any]() (T, error)
func (s plugin.ServiceInstance) As[T any]() (T, bool)

// 兼容包装（保留既有包级 API；新代码优先使用方法形式）
func RequireService[T any](ctx *plugin.Context, name string) (T, error)
func OptionalService[T any](ctx *plugin.Context, name string) (T, bool)
func WatchDependency[T any](ctx *plugin.Context, name string) (*plugin.DependencyHandle[T], error)
func DecodeConfig[T any](raw map[string]any) (T, error)
```

> `plugin.Dependency` 已经是 Manifest 依赖约束（`name@constraint`）的公共类型别名，因此实时依赖句柄命名为 `plugin.DependencyHandle[T]`，两者不要混淆。`Context.DecodeConfig[T]()` 解码 `Context.Config`，包级 `DecodeConfig[T](raw)` 继续用于任意原始配置 map（Reload、`--check`、测试）。

## 快照与实时依赖的区别

| 入口 | 数据来源 | 更新语义 | 适用场景 |
|---|---|---|---|
| `Context.Services[name]` | Setup 时注入的 map 快照 | 永不自动更新；依赖插件 reload/disable/enable 后仍是旧引用 | 读取进程级只读服务（版本、调度器默认配置等）或自行缓存 |
| `Context.RequireService[T](name)` | 同一个 `Context.Services` 快照 | 同上；返回值是带类型的快照引用 | 必选服务/同 scope 依赖在 Setup 时解析一次 |
| `Context.OptionalService[T](name)` | 同一个 `Context.Services` 快照 | 同上；缺失或类型不匹配返回 `(zero, false)` | 可选服务探测，不因缺失阻塞 Setup |
| `Context.WatchDependency[T](name)` | `Manifest.Deps` / `Manifest.OptionalDeps` 声明的依赖 | `Current()` 每次通过 `Context.ResolveDep` 解析当前 generation/实例；`Stale()` 对应 `Context.DepStale` | 需要跟随依赖 reload/disable/enable 的场景 |
| `Context.DecodeConfig[T]()` | `Context.Config` | 与 `plugin.DecodeConfig[T](raw)` 相同的校验/默认值/脱敏规则 | Setup/Reload 解码类型化配置 |
| `ServiceInstance.As[T]()` | 解析到的服务实例值 | 非 nil 且类型匹配返回 `(value, true)`；缺失/错误类型/typed nil 返回 `(zero, false)` | 手动处理 `ResolveDep` 结果时安全提取类型 |

`Context.WatchDependency` 只接受在 `Manifest.Deps` 或 `Manifest.OptionalDeps` 中声明的依赖名；未声明的名字会在创建句柄时立即返回错误，并列出已声明的依赖。包级 `RequireService`/`OptionalService`/`WatchDependency` 是方法形式的兼容包装，行为完全一致。

`Current()` 解析到新实例并不代表 Setup 时注入的 `Context.Services` 快照被替换：`Stale()` 仍会报告 `true`，直到依赖方自身重新 Setup。这是刻意保留的只读快照语义。

## 使用示例

### 必选服务（快照）

```go
func Setup(pctx *plugin.Context) (any, error) {
    cfg, err := pctx.RequireService[scheduler.ServiceConfig](plugin.ServiceScheduler)
    if err != nil {
        return nil, err
    }
    return &Plugin{defaults: cfg}, nil
}
```

失败信息包含插件名、服务键、期望类型和当前可用键，例如：

```
plugin "jobs": required service "scheduler" is not available (want scheduler.ServiceConfig; available: ai.tools, version)
```

类型不匹配或值为 nil（包括接口中保存的 typed nil）同样会返回明确错误，不会静默降级。

### 可选服务

```go
if cache, ok := pctx.OptionalService[myCache]("media"); ok {
    p.cache = cache
}
```

`OptionalService` 对缺失、错误类型、nil 与 nil `*plugin.Context` receiver 都返回 `(zero, false)`，不会 panic。

### 持续观察依赖

```go
type Plugin struct {
    storage *plugin.DependencyHandle[Storage]
}

func Setup(pctx *plugin.Context) (any, error) {
    storage, err := pctx.WatchDependency[Storage]("storage")
    if err != nil {
        return nil, err
    }
    return &Plugin{storage: storage}, nil
}

func (p *Plugin) handle(ctx context.Context) error {
    current, err := p.storage.MustCurrent()
    if err != nil {
        return fmt.Errorf("storage 暂时不可用: %w", err)
    }
    stale, _ := p.storage.Stale()
    if stale {
        p.logger.Debug("已切换到新依赖实例")
    }
    return current.Save(ctx, data)
}
```

- `Current() (T, bool)`：依赖当前不可用、被停用或类型不匹配时返回 `(zero, false)`。
- `MustCurrent() (T, error)`：与 `Current()` 相同，但显式返回缺失/nil/类型不匹配错误。
- `Stale() (stale, known bool)`：与 `Context.DepStale(name)` 完全一致，报告 Setup 时注入的引用相对当前实例是否已过期。
- `Name() string`：返回句柄监视的依赖名。

依赖变化通知仍通过 `Context.Bus` 的 `TopicPluginDependencyChanged` 发布；需要事件驱动刷新时在 Setup/Activate 订阅即可。

## 常用服务键

| 常量 | 键名 | 值类型 / 说明 |
|---|---|---|
| `plugin.ServiceScheduler` | `scheduler` | `scheduler.ServiceConfig`，调度器默认配置与声明式作业 |
| `plugin.ServiceVersion` | `version` | `plugin.VersionInfo`，运行期版本信息 |
| `plugin.ServiceShutdown` | `shutdown` | `func()`，请求进程优雅退出 |
| `plugin.ServiceDraining` | `draining` | `func() bool` 或 `bool`，drain 状态 |
| `plugin.ServiceOffline` | `offline` | `bool`，离线回放进程 |
| `plugin.ServiceMedia` | `media` | `*media.Cache`，节点级媒体缓存 |
| `plugin.ServiceInteractions` | `interactions` | `*interaction.Router`，账号级交互回调路由 |
| `plugin.ServiceAITools` | `ai.tools` | `*ai.ToolHub`，Host 共享插件 AI 工具目录 |
| `plugin.ServiceHTTPClient` | `http_client` | 外部 HTTP 客户端提供者（见 `Context.HTTPClient`） |

同 scope 依赖插件会以插件名作为服务键注入，例如依赖 `storage` 后可用 `pctx.RequireService[*Storage]("storage")` 或 `pctx.WatchDependency[*Storage]("storage")` 访问。

内置插件的典型用法可直接参考：`builtin/identity`、`builtin/permission`、`builtin/moderation` 用 `pctx.OptionalService` 读取 `identity`；`builtin/jobs` 用 `pctx.OptionalService[scheduler.ServiceConfig]` 读取调度器配置；`builtin/ai` 与 `builtin/workflow` 用 `pctx.WatchDependency` 跟踪同 scope 的可选依赖（`messagelog`/`ai`），并在依赖缺失、错误类型或 typed nil 时安全降级；`builtin/updater`、`builtin/auditlog`、`builtin/messagelog` 用 `pctx.OptionalService[bool]` 检测离线回放。`builtin/about` 的双类型版本格式化等特殊适配仍保留独立辅助函数。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- v2 插件类型化配置：见 `docs/v2/plugin-config.md`（#793）
