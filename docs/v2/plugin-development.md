# v2 插件开发指南

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 插件是**函数式 Descriptor**：一个 `plugin.Factory` 返回全新的 `*plugin.Descriptor`，由 `plugin.Registry` 注册、`plugin.Host` 按 scope 管理生命周期。没有 v1 的 `SetupContext`、`ctx.Service[T]`、`EventBus`、`Privileged`。

## 1. 最小插件

```go
package hello

import (
    "errors"

    "github.com/KomeiDiSanXian/remilia/v2/command"
    "github.com/KomeiDiSanXian/remilia/v2/engine"
    "github.com/KomeiDiSanXian/remilia/v2/event"
    "github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type Plugin struct{}

func New() *plugin.Descriptor {
    return &plugin.Descriptor{
        Manifest: plugin.Manifest{
            APIVersion: "v2",
            Name:       "hello",
            Version:    "1.0.0",
            Scope:      plugin.ScopeAccount,
            Source:     plugin.SourceBuiltin, // 外部原生插件用 SourceNative
            Isolation:  plugin.IsolationInProc,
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
            pctx.Engine.OnDefinition(event.KindGroupMessage, def).
                Handle(func(c *engine.Context) error {
                    name := "world"
                    if args := c.Args(); len(args) > 0 {
                        name = args[0]
                    }
                    return c.Reply(event.Segment{Type: event.SegmentText, Text: "hello, " + name})
                })
            return &Plugin{}, nil
        },
    }
}
```

注册：

```go
reg := plugin.NewRegistry()
if err := reg.Register(hello.New); err != nil {
    // manifest/依赖错误
}
```

`cmd/remilia/main.go` 负责 `Registry` + `Host` 的装配；自定义二进制可参考 `plugin.HostConfig`。

## 2. Manifest

| 字段 | 说明 |
|---|---|
| `APIVersion` | 固定 `v2` |
| `Name` | 唯一插件名；配置键 `plugins.<name>` 用的就是它 |
| `Version` | 插件 semver，独立于 framework/distribution |
| `Description` | 帮助/展示 |
| `Scope` | `account` / `node` / `cluster` |
| `Source` | `builtin` / `native` / `wasm` / `process` |
| `Isolation` | `inproc` / `sandbox` / `process`；builtin/native 必须 `inproc`，wasm 必须 `sandbox` |
| `Deps` | 必选依赖（支持 `name@constraint` 版本约束），缺失/禁用/版本不满足时拒绝启动 |
| `OptionalDeps` | 可选依赖；存在时先于本插件启动并注入，缺失/禁用不阻塞 |
| `Capabilities` | 显式能力授予（`state`/`config`/`scheduler`/`audit`/`http`/`media`/`i18n`）；默认空表示不授予任何能力，仅 WASM 强制生效 |

依赖方向只能向更宽 scope：Account → Node/Cluster，Node → Cluster，Cluster 只能依赖 Cluster。

`Deps` 是必选依赖：`Prepare` / `EnablePlugin` / `ReloadPlugin` 都会校验闭包，缺失或依赖被停用时
操作失败（#306）。`OptionalDeps` 只影响启动顺序，缺失、停用都不会阻止操作。同 scope 依赖在
`Setup` 时注入 `Context.Services`，不会随依赖 reload 自动更新；需要持续访问时订阅
`plugin.TopicPluginDependencyChanged` 并用 `Context.ResolveDep` 重新解析（#308）。依赖仍有
必选依赖方加载时，reload/disable 会被显式拒绝。详见 [v2 插件 API 参考](plugin-api.md#依赖生命周期)。

> WASM 插件由 `plugin/wasm` 在 wazero 沙箱中加载，使用独立的 JSON ABI 与
> `external_plugins` 配置；宿主能力默认全部拒绝，需在 Manifest/`external_plugins`
> 显式声明 `Capabilities`。见 [WASM 运行时](../06-plugins/WASM_RUNTIME.md)。
> `SourceProcess` 未实现，Manifest 校验会明确拒绝。

## 3. 生命周期

`Descriptor` 的钩子：

| 钩子 | 执行时机 | 约束 |
|---|---|---|
| `ConfigSchema` | `Setup` 之前由 Host 校验 | 非空时拒绝未知键/类型不符/必填缺失并填入默认值；空表示原始透传 |
| `Setup` | Prepare（standby 也会执行） | 只构造状态、注册 matcher；**不要**连接平台、起定时器、发消息 |
| `Activate` | 拿到租约/成为 leader 后 | 启动连接、定时器、后台任务 |
| `Deactivate` | 失去租约/停用前 | 停止定时器/连接 |
| `Teardown` | Host 停止/卸载 | 释放资源；可发送最后一条消息 |
| `Reload` | `ReloadPlugin` 时（可选） | 原地重载：接收当前实例并返回新实例；失败保留旧实例；matcher/定时器/Bus 订阅保留，需保证幂等 |

`Factory` 必须返回新 Descriptor；不要在包级变量里保存可变状态。

## 4. Context 字段

| 字段 | 用途 |
|---|---|
| `Ctx` | 生命周期 context |
| `Account` | `*identity.AccountRef`；node/cluster scope 可能为 nil |
| `Scope` | 当前 Host scope |
| `Emitter` | `effect.Emitter`；异步/定时任务发效果 |
| `State` | 账号隔离的 `state.Store` |
| `Engine` | 注册命令/matcher |
| `Services` | 共享服务 map；账号 Host 注入 `platform` 等；同 scope 依赖是 Setup 时快照（刷新见 `ResolveDep`） |
| `FSM` | 账号级 `*fsm.Manager` |
| `Scheduler` | 账号级 `*scheduler.Scheduler`（Activate 后启动） |
| `I18n` | 账号级 `*i18n.Bundle` |
| `Logs` | 进程内日志环形缓冲 |
| `Config` | `plugins.<name>` 经 `ConfigSchema` 校验、填充缺省值后的 `map[string]any`；未声明 schema 时原始透传 |
| `Logger` | `*slog.Logger` |
| `Bus` | Host 级事件总线（`HostConfig.Bus` 未配置时为 nil） |
| `Audit` | 结构化审计写入函数（未启用 auditlog 时为空操作） |
| `PluginNames` | 当前已启动插件名（实时、排序） |
| `PluginManifests` | 当前 scope 已注册插件 Manifest（含已停用） |
| `ReloadPlugin` / `DisablePlugin` / `EnablePlugin` | 同 scope 运行期管理 |
| `Resolver` / `Generation` / `Generations` / `ResolveDep` / `DepStale` | 依赖解析、generation 与运行期刷新（#308） |
| `Clock` / `Random` / `IDGenerator` | 可注入的时间/随机/ID 原语（#441）；默认真实实现，测试/确定性回放可注入固定种子或虚拟时钟 |
| `Now()` / `NewID(prefix)` / `RandIntN(n)` / `RandFloat64()` | 原语便捷方法 |
| `HTTPClient(service)` | 获取边界注入的外部 HTTP 客户端（cassette record/replay，#441）；未配置返回 nil，插件应回退到默认客户端 |

插件应优先使用 `pctx.Now()`/`c.Now()`、`pctx.NewID`/`c.NewID`、`pctx.RandIntN`/`c.RandIntN`、`pctx.Random`/`c.Random` 以及 `pctx.HTTPClient("openai"|"mcp:<name>"|"subscription"|"http")`，不要直接调用 `time.Now`、`math/rand` 或自建 `http.Client`；这样单元测试和 `remilia-replay -deterministic`/cassette 才能覆盖插件行为。`pctx.HTTPClient` 读取 `Services[plugin.ServiceHTTPClient]`；生产未配置时返回 nil，既有插件继续使用默认客户端。

### 配置 Schema（`ConfigSchema` / `ValidateConfig`）

v2 支持类型化插件配置（#180）：在 `Descriptor.ConfigSchema` 声明字段后，Host 会在
`Setup` 之前按 `plugin.ValidateConfig` 校验 `plugins.<name>`，未知键、类型不符、必填缺失
都会让插件在激活前失败；默认值会被填入 `Context.Config`。`plugins.<name>.enabled` 是配置层
保留键，不受未知键校验影响。`Registry.Register` 会拒绝非法 schema（重复键、未知类型、
`Required` 与 `Default` 同时声明、默认值类型不符）；`remilia --check` 复用同一套校验。

```go
import "github.com/KomeiDiSanXian/remilia/v2/plugin"

Descriptor{
    Manifest: plugin.Manifest{/* ... */},
    ConfigSchema: []plugin.ConfigField{
        {Key: "mode", Type: plugin.ConfigTypeString, Required: true, Description: "运行模式"},
        {Key: "timeout", Type: plugin.ConfigTypeDuration, Default: "10s"},
        {Key: "limit", Type: plugin.ConfigTypeInt, Default: 100},
        {Key: "allowed", Type: plugin.ConfigTypeStringList},
    },
    Setup: func(pctx *plugin.Context) (any, error) {
        mode, _ := pctx.Config["mode"].(string) // 已校验且填好默认值
        // ...
    },
}
```

可用类型常量：`ConfigTypeString`、`ConfigTypeInt`、`ConfigTypeFloat`、`ConfigTypeBool`、
`ConfigTypeDuration`、`ConfigTypeStringList`、`ConfigTypeAny`（空串等价 `any`）。
未声明 `ConfigSchema` 的插件保持原始透传，读取时仍需类型断言与默认值回退。

```go
func configString(cfg map[string]any, key, def string) string {
    if v, ok := cfg[key].(string); ok && v != "" {
        return v
    }
    return def
}
```

## 5. 状态、效果与调度

- **状态**：`pctx.State` 是账号隔离的 `state.Store`，接口为 `Get/Put/CAS/Delete/List`（`namespace,key`）。大状态用 sqlite/Redis 后端；不要自己开文件。
- **效果**：handler 内用 `engine.Context.Reply/Emit/EmitTo`；异步/定时任务用 `pctx.Emitter.Emit(ctx, effect.Effect{...})`。
- **定时任务**：`pctx.Scheduler.Every(name, interval, fn)` / `After`；在 `Activate` 后才会启动。`fn` 里用 `pctx.Emitter`。
- **FSM**：`pctx.FSM` 是账号级多步会话；用法见 `fsm/` 源码、`builtin/` 示例与 [v2 Cookbook](../07-cookbook/COOKBOOK.md) 的 FSM 配方。

## 6. 命令与权限

- 简单命令：`Eng.OnCommand(kind, "ping")`。
- 需要别名/参数/flag/子命令/帮助/权限/类型化参数校验：`Eng.OnDefinition(kind, command.Definition{...})`，参数声明见 [v2 命令系统](command-system.md)（`command.Argument` / `Definition.Bind` / `Bound.Validated`）。
- 详细语法见 [v2 命令系统](command-system.md)。
- 权限：`Definition.Permissions` 和 `Matcher.Permissions` 由 engine `Authorizer` 统一判定；群主/群管理员只获得会话级 `chat-admin`。
- Authorizer 所有权：插件实例实现 `engine.Authorizer` 并在 `Setup` 中调用 `Engine.SetAuthorizer(self)` 时，Host 会在停用/卸载/`Stop` 拆除该实例时调用 `Engine.ClearAuthorizer(self)`，清空后 `Engine.Authorize` 按拒绝（fail closed）处理。`permission` 与 `admin`、`pluginctrl` 一样属于受保护核心插件：`/plugin unload` 与 `/admin disable` 都拒绝操作它们。
- 不要自己解析原始文本；用 `c.Args()`、`c.Flag()`、`c.Invocation()`。

## 7. 测试与检查

```bash
go test ./builtin/hello -run TestHello -v
go run ./tools/pluginlint ./builtin/hello
```

- 用 `state.NewMemory()`、`engine.New()` 做单元测试；参考 `builtin/ping/ping_test.go`。
- 处理器可能被并发调用；不要共享可变全局状态。
- 注册的 matcher 必须能被 `Engine.Validate()` 校验（命令名、正则等）。

## 8. 运维扩展：指标、健康、doctor 与 admin 路由（#426）

插件可在 `Setup`/`Activate`/`Reload` 中通过 `plugin.Context` 的可选注册器接入运维面；未调用时行为与旧插件完全一致：

- `pctx.Metrics.Add(plugin.MetricFamily{...})`：注册 `remilia_v2_plugin_<plugin>_<name>` 指标族（counter/gauge），自动带 `node/plugin/scope/account` 标签；重复/冲突指标名与敏感标签被拒绝，单次抓取基数/标签长度有界，采集 panic/超时隔离。
- `pctx.Health.Set(state, reason)`：上报 `healthy`/`degraded`/`unhealthy`（后两者必须给原因），暴露于 `GET /api/v1/plugins/health`；默认不影响 `/readyz`，需显式配置 `admin.plugin_health_affects_ready: true` 才让 `unhealthy` 阻塞就绪。
- `pctx.DoctorChecks.Add(plugin.DoctorCheck{...})`：注册带超时（默认 5s、最大 10s）的 doctor 检查，名称稳定为 `plugin.<plugin>.<name>`（account scope 含账号 key）；单项失败/超时/panic 不影响其他检查，输出经过密钥脱敏与长度有界。
- `pctx.AdminRoutes.Add(plugin.AdminRoute{...})`：在 `/api/v1/plugins/<plugin>/<path>`（account scope 带 `/accounts/<tenant>/<platform>/<account>`）注册显式 `RequiredRole`（`viewer`/`operator`/`owner`）路由；拒绝空路径、通配符、穿越、保留前缀与 nil handler，派发带角色复核、请求/响应体上限、超时、panic 恢复和脱敏。

注册只在生命周期成功提交后原子生效：失败的 Setup/Activate/Reload 不留下孤儿注册，失败的 `Reload` 保留旧注册，Disable/Teardown 移除全部注册并使旧实例的 `Health` 句柄失效。示例见 [`examples/plugins/opsstatus`](https://github.com/KomeiDiSanXian/remilia/tree/master/examples/plugins/opsstatus) 与对应测试；完整 API 与限制见 [v2 插件 API 参考](plugin-api.md)。

## 9. 常见错误

| 错误 | 修复 |
|---|---|
| 在 `Setup` 里连接平台/起 goroutine | 移到 `Activate`，在 `Deactivate` 停止 |
| 用 `plugin.Descriptor{SetupContext...}` | 改用 `Manifest` + `Setup(*plugin.Context)` |
| 认为 `ctx.Services["platform"]` 一定存在 | 用类型断言/`transport.As`，处理 `ErrNotSupported` |
| 依赖 account 插件却声明 node scope | 调整 scope；依赖只能向更宽 scope |
| 配置键用目录名 | 用 Manifest `Name`（如 `i18n`，不是 `lang`） |

## 相关

- [v2 插件 API 参考](plugin-api.md)
- [v2 命令系统](command-system.md)
- [v2 内置插件](builtin-plugins.md)
- [v1 插件历史索引](../06-plugins/README.md)
