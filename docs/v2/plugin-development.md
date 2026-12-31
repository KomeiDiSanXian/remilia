# v2 插件开发指南

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

v2 插件是**函数式 Descriptor**：一个 `plugin.Factory` 返回全新的 `*plugin.Descriptor`，由 `plugin.Registry` 注册、`plugin.Host` 按 scope 管理生命周期。没有 v1 的 `SetupContext`、`ctx.Service[T]`、`EventBus`、`Privileged`。

> **第一次开发插件？** 先看 [v2 插件 Quick Start](plugin-quickstart.md)：`remilia plugin new my-plugin --type native --sdk /path/to/remilia` 会生成可离线编译/测试/校验的独立 Go module 模板；仓库中的端到端验收示例是 `examples/plugins/dx-acceptance`。

## 0. 面向开发者的 API 分类

插件作者只需要公共扩展 API（`plugin`、`plugin/plugintest`、`engine`、`event`、`command`、`state` 等），不需要导入 `internal/`/`cmd/`，也不需要阅读 Host 内部实现。

| 类型 | 用途 | 主要入口 | 文档 |
|---|---|---|---|
| **Plugin Metadata** | 声明插件身份、版本、scope、来源、依赖、能力与状态命名空间 | `plugin.Manifest`、`plugin.Descriptor`、`plugin.Factory` | 本文第 2 节、[插件 API](plugin-api.md) |
| **Lifecycle** | 初始化、启动、停止、拆除与可选原位重载 | `Descriptor.Setup/Activate/Deactivate/Teardown/Reload` | 本文第 3 节 |
| **Resources** | 生命周期绑定的 goroutine、取消、closer 与清理 | `plugin.NewResources`、`Resources.Go/AddCloser/AddCleanup/AddCancel/Start/Stop/Close` | [资源作用域](plugin-resources.md) |
| **Config** | 单一类型化配置定义生成 ConfigSchema 并解码 | `plugin.MustSchemaFor[T]`、`plugin.SchemaFor[T]`、`(*plugin.Context).DecodeConfig[T]()`/`plugin.DecodeConfig[T]`；兼容旧 `ConfigSchema` | [类型化配置](plugin-config.md)、本文 4.1 |
| **Event** | 接收消息/事件并回复或发出效果 | `plugin.RegisterCommand`、`Context.Engine.OnDefinition/OnCommand/OnRegex/...`、`engine.Context.Reply/Emit` | 本文第 6 节、[命令系统](command-system.md) |
| **Services / Dependencies** | 获取框架服务、同 scope 依赖快照与实时依赖句柄 | `(*Context).RequireService[T]`、`OptionalService[T]`、`WatchDependency[T]`、`ServiceInstance.As[T]`、`Context.PluginName`、`Context.ResolveDep`/`DepStale` | [服务与依赖](plugin-services.md)、本文 4.2 |
| **State** | 持久化插件自己的状态，遵守 namespace 所有权 | `Context.State`（`state.Store`）、`Manifest.StateNamespaces`、`StateSchemaVersion` | 本文第 5 节、[插件 API](plugin-api.md) |
| **Capability** | 声明能力需求（WASM 强制执行；Native/Builtin 仅元数据） | `Manifest.Capabilities`、`plugin.Capability*` | 本文第 2 节、[WASM 运行时](../06-plugins/WASM_RUNTIME.md) |
| **Commands** | 一次注册到多个事件类型并生成稳定 ID | `plugin.RegisterCommand`、`plugin.RegisterCommandWith`、`plugin.CommandOptions` | [命令注册辅助](plugin-commands.md) |
| **Testing** | 不启动完整 Bot/平台/Redis/etcd 测试业务与 Host 交互 | `plugin/plugintest.New`、`Install/Start/SendMessage/Outbox/AssertReply/ReloadConfig/PluginState` | [插件测试指南](plugin-testing.md) |
| **Diagnostics / Validate** | 交付前检查 Manifest/依赖/能力/配置/打包/信任并给出修复建议 | `plugin.DiagnoseDescriptor`、`plugin.DiagnoseConfig`、`remilia plugin validate` | [交付前校验](plugin-validation.md) |

**Native 与 WASM 的能力/信任模型不同**：Native/Builtin 是进程内可信代码，`Manifest.Capabilities` 只是声明元数据，**不提供沙箱级权限隔离**；只有 WASM 沙箱强制执行默认拒绝的能力约束。需要权限隔离时使用 WASM 插件。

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
            APIVersion:  "v2",
            Name:        "hello",
            Version:     "1.0.0",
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
```

仓库内的完整可运行最小示例是 `examples/plugins/hello`（`hello.go` + `hello_test.go`，测试使用
`plugin/plugintest`）；其中 `SourceNative` 用于外部原生 Go 插件，内置插件使用 `SourceBuiltin`。
要直接创建独立 Go module 插件，使用 `remilia plugin new my-plugin --type native`（`remilia plugin init` 是别名），
生成的项目包含类型化配置、命令注册、资源作用域、`plugintest` 测试与 README，见 [v2 插件 Quick Start](plugin-quickstart.md)。
端到端验收插件示例见 `examples/plugins/dx-acceptance`（独立 `go.mod`，含必选依赖/可选依赖缺失、Capability、State、Reload 与 Distribution 嵌入）。

注册：

```go
reg := plugin.NewRegistry()
if err := reg.Register(hello.New); err != nil {
    // manifest/依赖错误
}
```

`cmd/remilia/main.go` 负责内置插件的 `Registry` + `Host` 装配；自定义二进制可参考
`plugin.HostConfig` 与 `examples/plugins/hello/hello_test.go` 的 Host/Engine 装配，运行与
验证命令见第 7 节。

## 2. Manifest

| 字段 | 说明 |
|---|---|
| `APIVersion` | 固定 `v2` |
| `Name` | 唯一插件名；共享标识符规则（1..100 字节，首字符 ASCII 字母/数字，其余字母/数字/`_`/`.`/`-`，禁止 `..`，保留 `trust`/`registry`）；配置键 `plugins.<name>` 用的就是它（#609） |
| `Version` | 插件 semver，独立于 framework/distribution |
| `Description` | 帮助/展示 |
| `Scope` | `account` / `node` / `cluster` |
| `Source` | `builtin` / `native` / `wasm` / `process` |
| `Isolation` | `inproc` / `sandbox` / `process`；builtin/native 必须 `inproc`，wasm 必须 `sandbox` |
| `Deps` | 必选依赖（支持 `name@constraint` 版本约束），缺失/禁用/版本不满足时拒绝启动 |
| `OptionalDeps` | 可选依赖；存在时先于本插件启动并注入，缺失/禁用不阻塞 |
| `Capabilities` | 显式能力声明（`state`/`config`/`scheduler`/`audit`/`http`/`media`/`i18n`）；默认空表示未声明。**仅 WASM 沙箱强制执行默认拒绝；Native/Builtin 仅为元数据，无沙箱隔离** |
| `StateNamespaces` (`state_namespaces`) | 显式声明插件拥有的 state namespace（#650）；未声明的 native/builtin 插件默认落在 `plugin/<name>/` 隔离前缀；核心保留 namespace、跨插件冲突或重复声明在 Manifest/Registry/pluginlint 阶段拒绝 |
| `RebuildableStateNamespaces` (`rebuildable_state_namespaces`) | 声明可重建缓存 namespace（#650）；备份默认排除，显式 `--include-cache` 才包含；命名规则与冲突校验同 `state_namespaces` |
| `StateSchemaVersion` (`state_schema_version`) | 持久化运行时状态的 schema 版本（#649）；`0`/省略表示未版本化的原始字节语义，builtin/native `>0` 时写入带 `schema_version` 的 JSON 记录并可配合 `Descriptor.MigrateState` 迁移旧记录；WASM 只支持 `0`/省略，`>0` 在 Manifest/Registry/WASM loader/pkgmgr/`--check` 阶段显式拒绝（#676） |

依赖方向只能向更宽 scope：Account → Node/Cluster，Node → Cluster，Cluster 只能依赖 Cluster。

`Deps` 是必选依赖：`Prepare` / `EnablePlugin` / `ReloadPlugin` 都会校验闭包，缺失或依赖被停用时
操作失败（#306）。`OptionalDeps` 只影响启动顺序，缺失、停用都不会阻止操作。同 scope 依赖在
`Setup` 时注入 `Context.Services`，不会随依赖 reload 自动更新；需要持续访问时订阅
`plugin.TopicPluginDependencyChanged` 并用 `Context.ResolveDep` 重新解析（#308）。依赖仍有
必选依赖方加载时，reload/disable 会被显式拒绝。详见 [v2 插件 API 参考](plugin-api.md) 的“依赖生命周期”章节与类型化服务/依赖访问 API（`RequireService`/`OptionalService`/`WatchDependency`）。

> **Native/Builtin vs WASM 的能力与信任边界（重要）**
>
> - **Native / Builtin** 是编译进分发版、同进程运行的可信代码。`Manifest.Capabilities`
>   只是声明/审核元数据，**不会**在运行时拒绝未声明的能力调用，也不提供权限隔离；插件代码必须自行做权限校验。
> - **WASM** 插件由 `plugin/wasm` 在 wazero 沙箱中加载，使用独立 JSON ABI 与 `external_plugins` 配置；
>   宿主能力**默认全部拒绝**，必须在 Manifest/`external_plugins` 显式声明 `Capabilities`。见
>   [WASM 运行时](../06-plugins/WASM_RUNTIME.md) 与 [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)。
> - `source: process` 未实现，Manifest 校验会明确拒绝（`process runtime not implemented (use wasm)`）。

## 3. 生命周期与资源管理

### 3.1 阶段契约

`Descriptor` 的钩子按固定顺序调用；Host 用 `opMu` 串行化 `Prepare/Activate/Stop/Reload/Disable/Enable`：

| 钩子/阶段 | 调用时机与次数 | 允许的行为 | 禁止/注意 |
|---|---|---|---|
| `ConfigSchema` + `ValidateConfig` | 每个插件 `Setup` 之前（以及 `--check`/`Reload` 校验）；每次配置变更校验一次 | 声明配置字段、默认值、约束与语义校验 | 校验失败时插件不会进入 Setup；不得在校验中执行 IO/副作用 |
| `Setup` → 返回实例 | Prepare（standby 也执行），每次安装/代次一次 | 解析 `pctx.Config`、构造实例、注册命令/matcher、登记资源（`plugin.NewResources`）、一次性读取服务快照 | **不要**连接平台、启动定时器/goroutine、发消息、阻塞等待外部系统；Setup 失败或超时会回滚本次注册（matcher/扩展/调度任务/Bus 订阅） |
| `Activate` | `Setup` 成功后调用一次；node/cluster 在成为 leader/拿到租约后 | 启动 `Resources.Start`、连接、定时器、后台 worker | 不重复注册 Setup 已完成的 matcher；失败会回滚已激活实例并触发 Deactivate/Teardown |
| `Deactivate` | Stop/Disable/Reload 拆除前或失去租约时 | 停止接收新任务、`Resources.Stop` 取消 worker、等待退出/关闭连接 | 之后不应再接受新事件；`Stop` 必须尊重传入 context 的截止时间 |
| `Teardown` | 实例卸载/Stop 时一次 | `Resources.Close` 释放全部资源、发送最后一条消息（如需要） | 幂等；资源关闭失败会聚合返回但不阻止其它清理 |
| `Reload(prev, ctx)` | `ReloadPlugin` 且 `Descriptor.Reload != nil` 时；否则走 Teardown + Setup | 校验/解码新配置；原地更新或返回新实例；返回 error 表示失败 | 失败时 Host 保留旧实例、旧配置与旧资源；不得泄漏新代次的 matcher/Bus 订阅/资源 |

- `Factory` 每次调用必须返回新的 `Descriptor`；不要在包级变量里保存可变状态（`pluginlint` 会检查）。
- 生命周期回调收到的 `plugin.Context.PluginName` 始终等于 Manifest `Name`（Setup/Activate/Deactivate/Teardown/Reload 都填充）。
- Host 注入的 `Context.Ctx` 是本次操作/生命周期 context：`Setup`/`Activate` 超时 context 在钩子返回后取消，长期后台任务应通过 `plugin.Resources` 显式管理取消（其基础 context 保留 Values、取消权归 `Stop`/`Close`）。

### 3.2 资源所有权

插件启动后创建的资源归插件实例所有，推荐全部通过 `plugin.NewResources(pctx)` 登记，由 Host 生命周期驱动：

```go
func Setup(pctx *plugin.Context) (any, error) {
    resources := plugin.NewResources(pctx)
    resources.Go(func(ctx context.Context) { /* 后台 worker，Setup 只登记，Start 后才运行 */ })
    resources.AddCloser(client)
    resources.AddCleanup("flush-cache", func() error { return nil })
    resources.AddCancel(cancel)
    return &Plugin{resources: resources}, nil
}

func (p *Plugin) Activate(pctx *plugin.Context) error   { return p.resources.Start(pctx.Ctx) }
func (p *Plugin) Deactivate(pctx *plugin.Context) error { return p.resources.Stop(pctx.Ctx) }
func (p *Plugin) Teardown(pctx *plugin.Context) error   { return p.resources.Close(pctx.Ctx) }
```

- `Go` 注册的 worker 在 `Setup`/standby 不启动；`Start` 启动，`Stop` 取消并确定等待退出（尊重 ctx 截止时间），`Close` 先停止 worker 再按 LIFO 执行 `AddCloser`/`AddCleanup`/`AddCancel` 并用 `errors.Join` 合并错误。
- `Stop`/`Close` 幂等；`Close` 之后拒绝新注册且 `Start` 返回 `plugin.ErrResourcesClosed`；并发 `Go/Start/Stop/Close` 无数据竞争。
- Setup 失败会关闭已返回实例（`io.Closer`）并回滚 Host 注册；需要跨失败回滚的资源应在 Setup 结束前检查错误，或把 `Resources` 纳入返回实例由 Host 的 `Close`/Teardown 清理。完整契约与测试见 [资源作用域](plugin-resources.md)。

### 3.3 Reload 与 generation 语义

- **generation**：每次 Host `Prepare` 创建新的 incarnation generation（从 1 递增）；同一 generation 内 `Activate/Deactivate` 不改变 generation，`Stop` 后 generation 无效。依赖注入记录 generation/revision，`Context.Generation`/`Generations` 与 `Context.DepStale` 用于判断引用是否过期。
- **两种 Reload 路径**：
  1. `Descriptor.Reload != nil` → **原地 Reload**（in-place）：Host 先校验新配置（`ConfigSchema` + `ValidateConfig`），再调用 `Reload(prev, ctx)`；返回同一实例或新实例均可。成功时保留 matcher、调度器作业与 Bus 订阅（不重复注册），旧实例在新实例成功提交后按 `io.Closer` 关闭；失败时回滚本次新注册代次并保留旧实例、旧 matcher/订阅与旧配置。
  2. `Descriptor.Reload == nil` → **Teardown + Setup**：Host 先停用并拆除旧实例（`Deactivate` → `Teardown`，关闭旧资源、移除其 matcher/调度作业/Bus 订阅），再以新配置 `Setup` → `Activate` 创建新实例；`state.Store` 持久化状态保留。失败时旧实例已拆除且可能回滚/标记停用，因此需要保留旧状态/旧实例的插件应实现 `Reload` 或保证 Setup 可从 state 恢复。
- **旧实例何时停止接收请求**：原地 Reload 期间 Host 串行化生命周期操作；成功返回后旧实例不再被引用（若返回新实例则旧实例被关闭）。Teardown+Setup 在调用新 `Setup` 前已停止旧实例并移除注册。
- **旧实例正在处理的任务**：事件 handler 由 `Engine.Process` 同步执行；`Deactivate`/`Teardown` 中的 `Resources.Stop` 取消并等待后台 worker 退出；Host 关闭 Bus 订阅时会等待在途 handler 退出（#608）。异步任务/连接必须绑定到插件 `Resources` 或显式 context，Populate/Stop 时取消。
- **资源由谁释放**：原地 Reload 成功由插件 `Reload` 自己决定是否复用资源；若返回新实例，Host 会 `Close` 旧实例（`io.Closer`）。Teardown+Setup/Disable/Stop 调用旧实例的 `Deactivate`/`Teardown`（`Resources.Close`）。Setup 失败由 Host 清理本次注册并关闭返回的 `io.Closer`。
- **失败恢复**：配置校验失败、`Reload` 返回 error 或 `Setup` 失败时，Host 保留旧的已加载配置/实例与 bus 代次；`Context.Services` 是 Setup 快照，依赖方需通过 `WatchDependency`/`ResolveDep` 观察依赖变化（必选依赖方加载时依赖的 reload/disable 被拒绝）。
- **频繁 Reload 无泄漏**：Host 注册分组按代次隔离并在失败/拆除时清理；使用 `Resources` 的 worker/closer 在每次代次结束时回收。测试可用 `plugin/plugintest` 的 `Reload`/`ReloadConfig` 与 goroutine 泄漏断言验证。

## 4. Context 字段

| 字段 | 用途 |
|---|---|
| `Ctx` | 生命周期 context |
| `Account` | `*identity.AccountRef`；node/cluster scope 可能为 nil |
| `Scope` | 当前 Host scope |
| `PluginName` | 当前插件名（等于 Manifest `Name`；Setup/Activate/Deactivate/Teardown/Reload 均填充） |
| `Emitter` | `effect.Emitter`；异步/定时任务发效果 |
| `State` | 账号隔离的 `state.Store` |
| `Engine` | 注册命令/matcher |
| `Services` | 共享服务 map；账号 Host 注入 `platform` 等；同 scope 依赖是 Setup 时快照（刷新见 `ResolveDep`） |
| `FSM` | 账号级 `*fsm.Manager` |
| `Scheduler` | 账号级 `*scheduler.Scheduler`（Activate 后启动） |
| `I18n` | 账号级 `*i18n.Bundle` |
| `Logs` | 进程内日志环形缓冲；账号 Host 拿到仅含本账号条目的隔离视图（#563） |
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
| `AITools` | `*plugin.AIToolRegistrar`（nil-safe）；向 `builtin/ai` 注册/注销工具（名称、描述、JSON Schema、权限、handler、可选审批/超时）；随 Setup/Activate/Reload 原子提交，失败回滚，Disable/Teardown 移除并取消在途调用（#435） |

插件应优先使用 `pctx.Now()`/`c.Now()`、`pctx.NewID`/`c.NewID`、`pctx.RandIntN`/`c.RandIntN`、`pctx.Random`/`c.Random` 以及 `pctx.HTTPClient("openai"|"mcp:<name>"|"subscription"|"http")`，不要直接调用 `time.Now`、`math/rand` 或自建 `http.Client`；这样单元测试和 `remilia-replay -deterministic`/cassette 才能覆盖插件行为。`pctx.HTTPClient` 读取 `Services[plugin.ServiceHTTPClient]`；生产未配置时返回 nil，既有插件继续使用默认客户端。

### 4.1 类型化配置（`ConfigSchema` / `ValidateConfig`）

推荐维护**一份 Go 结构体定义**：`plugin.SchemaFor[T]`/`plugin.MustSchemaFor[T]` 从字段与 `plugin` 标签派生 `ConfigSchema`，`pctx.DecodeConfig[T]()`（或包级 `plugin.DecodeConfig[T](raw)` 处理原始 map）用同一份 schema 校验、填默认值并解码；`--check`、Host Setup、`ReloadPluginConfig`、`Registry.ValidatePluginConfigs` 与插件自身使用完全相同的校验规则。详细标签语法/支持类型/一致性保证见 [类型化配置](plugin-config.md)。

```go
type Config struct {
    Mode    string        `yaml:"mode" plugin:"required;enum=fast,safe;description=运行模式"`
    Timeout time.Duration `yaml:"timeout" plugin:"default=10s"`
    Token   string        `yaml:"token" plugin:"secret;pattern=^tok-"`
    Retries int           `yaml:"retries" plugin:"default=3;min=1;max=5"`
}

Descriptor{
    Manifest:     plugin.Manifest{/* ... */},
    ConfigSchema: plugin.MustSchemaFor[Config](),
    Setup: func(pctx *plugin.Context) (any, error) {
        cfg, err := pctx.DecodeConfig[Config]()
        if err != nil {
            return nil, err
        }
        return &Plugin{cfg: cfg}, nil
    },
}
```

仍可直接声明 `[]plugin.ConfigField`（旧插件与复杂显式 schema 兼容）：Host 会在 `Setup` 之前按 `plugin.ValidateConfig` 校验 `plugins.<name>`，未知键、类型不符、必填缺失都会让插件在激活前失败；默认值会填入 `Context.Config`。`plugins.<name>.enabled` 是保留键，不受未知键校验影响。`Registry.Register` 拒绝非法 schema（重复键、未知类型、`Required` 与 `Default` 同时声明、约束/默认值类型不符）；`remilia --check` 复用同一套校验。

可用类型常量：`ConfigTypeString`、`ConfigTypeInt`、`ConfigTypeFloat`、`ConfigTypeBool`、
`ConfigTypeDuration`、`ConfigTypeStringList`、`ConfigTypeSecret`、`ConfigTypeFilePath`、
`ConfigTypeAny`（空串等价 `any`）。未声明 `ConfigSchema` 的插件保持原始透传，读取时仍需类型断言与默认值回退（新插件不推荐）。

`#425` 扩展了可选校验元数据（YAML/JSON/Go 字段同名，旧的 schema 保持可用）：

```go
ConfigSchema: []plugin.ConfigField{
    {Key: "mode", Type: plugin.ConfigTypeString, Default: "fast", Enum: []string{"fast", "safe"}},
    {Key: "timeout", Type: plugin.ConfigTypeDuration, Default: "10s"},
    {Key: "retries", Type: plugin.ConfigTypeInt, Default: 3, Min: plugin.Number(1), Max: plugin.Number(5)},
    {Key: "tags", Type: plugin.ConfigTypeStringList, Min: plugin.Number(0), Max: plugin.Number(8), Pattern: `^[a-z]+$`},
    {Key: "api_token", Type: plugin.ConfigTypeSecret, Secret: true, Pattern: `^tok-[0-9]+$`},
    {Key: "cert_file", Type: plugin.ConfigTypeFilePath, RequiredIf: &plugin.ConfigCondition{Key: "mode", Value: "safe"}},
    {Key: "webhook", Type: plugin.ConfigTypeString, Pattern: `^https://`, When: &plugin.ConfigCondition{Key: "mode", Op: "not_equals", Value: "fast"}},
}
```

- `enum` 支持 string/secret/file_path/int/float/bool；`pattern`/`regex` 二选一（string、secret、
  file_path 及 string_list 元素）；`min`/`max` 为闭区间，作用于数值、字符串 rune 长度或列表长度；
  `ConfigTypeFloat` 只接受有限浮点值（拒绝 `NaN`/`±Inf`，即使未声明 `min`/`max`），默认值同样
  按此校验；
- `type: secret` / `secret: true` 字段在 `--check`、Host 启动与 harness 校验错误、日志、审计中
  脱敏为 `"[REDACTED]"`（`app.CollectConfigSecrets`、`plugin.ConfigSchemaSecrets` 与
  `plugin.ConfigSecretsWithSchema` 收集 schema secret 值；扩展会话据此生成 `Extensions.Secrets()`
  供插件日志/健康/指标/admin 路由/控制面统一脱敏；#606）。Host 在创建插件扩展生命周期会话时同时按
  `ConfigSchema` 声明（`ConfigTypeSecret`/`Secret:true`，任意键名）与键名启发式收集
  `plugin.ConfigSchemaSecrets`/`plugin.ConfigSecretsWithSchema`（#606），因此 `Host.Extensions().Secrets()`、
  插件日志 `pctx.Logger`、控制面插件健康/指标 labels 与 help/admin 路由响应/头、SSE/plugins 列表/审计脱敏
  都会覆盖声明 secret；普通非 secret 配置保持可见，无 schema 插件保持旧启发式，重载/停用后集合随之更新且
  无界不会增长；
- `type: file_path` 校验非空/控制字符/路径形式，可选 `must_exist: true` 要求存在且是普通文件；
- `required_if` 支持 `equals`/`not_equals`/`in`/`not_in`/`non_empty`/`empty` 条件必填；
  `when` 为条件校验（条件不满足时跳过 enum/pattern/min/max，类型转换仍执行）；条件引用必须
  是同一 schema 中声明的其他字段且不能自引用；
- 默认值同样必须满足约束；非法 schema 在 `Registry.Register`/`ValidateConfigSchema`/`--check`
  阶段直接失败；校验错误包含 `plugin: config "<name>": config key "<key>"` 路径与原因。

### 4.2 服务与依赖：快照 vs 实时句柄

插件不要直接做 `pctx.Services["name"].(T)` 断言或沿着一串 Runtime 对象访问内部服务；使用明确的类型化公共入口：

```go
// Setup 时一次性快照：框架服务或同 scope 依赖；错误包含插件名/服务键/期望类型/可用键。
schedulerCfg, err := pctx.RequireService[scheduler.ServiceConfig](plugin.ServiceScheduler)
cache, ok := pctx.OptionalService[myCache]("media") // 缺失/错误类型/nil 返回 (zero,false)

// 持续访问声明依赖：Manifest.Deps / OptionalDeps 中声明的名称才能创建句柄。
dep, err := pctx.WatchDependency[*Storage]("storage")
if err != nil {
    return nil, err // 未声明依赖时立即报错并列出已声明依赖
}
current, err := dep.MustCurrent() // 每次通过 ResolveDep 解析当前 generation/实例
stale, _ := dep.Stale()             // 与 Context.DepStale 一致，判断 Setup 快照是否过期
```

- `(*Context).RequireService[T]` / `OptionalService[T]` 读取 `Context.Services` 快照，**不会**随依赖 Reload/Disable/Enable 自动更新（包级 `plugin.RequireService`/`OptionalService` 是同语义兼容包装）。
- `(*Context).WatchDependency[T]` 返回 `*plugin.DependencyHandle[T]`：`Current() (T,bool)`、`MustCurrent() (T,error)`、`Stale() (bool,bool)`、`Name()`；类型名用 `DependencyHandle` 避免与 Manifest 约束别名 `plugin.Dependency` 冲突。`ServiceInstance.As[T]()` 可安全提取 `ResolveDep` 结果（缺失/错误类型/typed nil 返回 `(zero,false)`）。
- `Context.PluginName` 可在任意生命周期回调中标识当前插件。常用服务常量见 [服务与依赖](plugin-services.md)；依赖变化通知仍通过 `TopicPluginDependencyChanged` 发布。必选依赖方仍加载时，依赖的 Reload/Disable 会被 Host 显式拒绝。

## 5. 状态、效果与调度

- **状态**：`pctx.State` 是账号隔离的 `state.Store`，接口为 `Get/Put/CAS/Delete/List`（`namespace,key`）。大状态用 sqlite/Redis 后端；不要自己开文件。插件只能访问自己声明/默认映射的 namespace；核心或其它插件 namespace 会被拒绝并写审计（#650）。内置/原生 Go 插件需要版本化状态时可在 `Manifest.StateSchemaVersion` 声明目标版本（`>0`）、写入带整数 `schema_version` 的 JSON 记录，并在 `Descriptor.MigrateState` 提供旧版本迁移钩子；未来版本/损坏记录返回 typed error 并保留原字节，不静默重置（#649）。外部 WASM 插件当前没有状态迁移 ABI，`state_schema_version` 必须为 `0`/省略（`>0` 在配置 `--check`/注册/加载/pkgmgr 显式拒绝，#676），状态保持原始字节语义。完整规则见 [插件 API](plugin-api.md) 与 [兼容性矩阵](compatibility.md)。
- **效果**：handler 内用 `engine.Context.Reply/Emit/EmitTo`；异步/定时任务用 `pctx.Emitter.Emit(ctx, effect.Effect{...})`。
- **定时任务**：`pctx.Scheduler.Every(name, interval, fn)` / `After`；在 `Activate` 后才会启动。`fn` 里用 `pctx.Emitter`。
- **FSM**：`pctx.FSM` 是账号级多步会话；用法见 `fsm/` 源码、`builtin/` 示例与 [v2 Cookbook](../07-cookbook/COOKBOOK.md) 的 FSM 配方。

## 6. 命令与权限

- 简单命令：`Eng.OnCommand(kind, "ping")`。
- 需要别名/参数/flag/子命令/帮助/权限/类型化参数校验：`Eng.OnDefinition(kind, command.Definition{...})`，参数声明见 [v2 命令系统](command-system.md)（`command.Argument` / `Definition.Bind` / `Bound.Validated`）。
- 多事件注册辅助：`plugin.RegisterCommand(pctx, def, handler, event.KindGroupMessage, event.KindPrivateMessage)` 或 `plugin.RegisterCommandWith(..., plugin.CommandOptions{Rules, Block, OnDenied}, kinds...)`。立即校验 Context/Engine/PluginName/handler/Definition/kind（空、重复、同 Setup 重复注册），生成稳定 ID `<plugin>/<command>/<kind>`，随 Host 注册分组自动清理；复杂 matcher 仍直接使用完整 Engine API。见 [命令注册辅助](plugin-commands.md)。
- 详细语法见 [v2 命令系统](command-system.md)。
- 权限：`Definition.Permissions` 和 `Matcher.Permissions` 由 engine `Authorizer` 统一判定；群主/群管理员只获得会话级 `chat-admin`。
- Authorizer 所有权：插件实例实现 `engine.Authorizer` 并在 `Setup` 中调用 `Engine.SetAuthorizer(self)` 时，Host 会在停用/卸载/`Stop` 拆除该实例时调用 `Engine.ClearAuthorizer(self)`，清空后 `Engine.Authorize` 按拒绝（fail closed）处理。`permission` 与 `admin`、`pluginctrl` 一样属于受保护核心插件：`/plugin unload` 与 `/admin disable` 都拒绝操作它们。
- 不要自己解析原始文本；用 `c.Args()`、`c.Flag()`、`c.Invocation()`。

## 6.5 Native 与 WASM 插件脚手架

```bash
# Native：独立 Go module 模板（类型化配置/命令辅助/资源作用域/plugintest/README）
remilia plugin new my-plugin --type native --sdk /path/to/remilia
remilia plugin init my-plugin --type native --sdk /path/to/remilia  # 等价别名
cd my-plugin && GOWORK=off go test ./...
# Native 本地开发 Runner：自动识别 type: native，临时 Runner module + 子进程 + 源码/配置热重启
remilia plugin dev --dir . --event '{"kind":"group_message","text":"/hello Remilia"}'
remilia plugin dev --dir . --type native --json --state-dir .remilia-dev/state
remilia plugin validate --dir .

# WASM：默认 type=wasm（#425）
remilia plugin new echo --sdk /path/to/remilia   # 生成可离线构建的项目骨架
remilia plugin test --dir echo                   # 真实 wasm 沙箱执行 fixtures（失败非零退出 + diff）
remilia plugin dev  --dir echo                   # 重建/热重载 + mock 平台 + 确定性时钟/状态
remilia plugin inspect --dir echo
```

- **Native 模板**生成 `go.mod`（可选 `go.sum` 本地 replace）、`plugin.yaml`（`type: native`）、`config.go`、`plugin.go`、`handler.go`、`plugin_test.go`、`examples/config.yaml`、`docs/README.md`；只导入公共 API（`plugin`/`engine`/`event`/`command`/`state`/`plugin/plugintest`），不含 `internal/`/`cmd/`，模板测试覆盖默认值/覆盖、命令回复、State、成功/失败 Reload。`remilia plugin dev` 对 Native 项目自动识别 `type: native`（也可显式 `--type native`），由 `plugin/nativedev` 生成临时独立 Go module Runner 并编译为子进程，装载真实 `plugin.Registry`/`plugin.Host`/`engine.Engine` 与文件 State，处理 `--event`/stdin 事件并捕获效果/State/日志/错误；源码与配置变化触发重建/重启，失败时回滚旧 Runner 与配置，`--state-dir` 跨会话保留测试数据。Native Runner 是进程内可信代码，不是 WASM 沙箱。Quick Start 见 [v2 插件 Quick Start](plugin-quickstart.md)，完整验收示例见 `examples/plugins/dx-acceptance`。
- **WASM 生成项目**包含 `manifest.json`、`config.schema.json`、`plugin.go`（`plugin/wasm/sdk` 声明）、`fixtures/*.json`、`remilia.yaml` 与锁定 lockfile/sign/verify/pluginlint/--check 流程的 README。`plugin/wasm/sdk` 是纯 Go guest SDK（确定性构建符合 v2 ABI 的 `.wasm`，无需 TinyGo/Rust/wat2wasm）；`plugin/wasm/harness` 提供确定性虚拟时钟（默认 `2026-01-01T00:00:00Z`）、种子化 ID、账号/插件隔离状态、mock 平台、效果/宿主调用/能力拒绝捕获与默认拒绝网络的 HTTP 客户端。fixture 断言 `effects`/`host_calls`（子集匹配）、`capability_denials`（子集匹配）与 `state`（严格匹配），失败输出路径化 diff。完整 fixture 格式、热重载/失败回滚/清理语义与签名工作流见 [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)；`pluginlint` 同时扫描外部项目的 `manifest.json` 并校验 lockfile/签名漂移。

## 7. 测试与检查

```bash
# 最小原生插件示例：go test 验证 Host/Engine 装配与 /hello [name] 命令
go test ./examples/plugins/hello -run TestHello -v
go run ./tools/pluginlint ./examples/plugins/hello

# 原生插件公开测试工具（Plugin Testing Kit，真实 Host + 假平台/出站/状态/依赖 fixture）
go test ./plugin/plugintest -v

# Plugin DX 端到端验收示例（独立 Go module，GOWORK=off + 本地 replace）
(cd examples/plugins/dx-acceptance && GOWORK=off go test ./... -v)

# 外部 WASM 插件（#425）
remilia plugin test --dir <plugin-dir>

# 交付前统一校验（Native 运行 go test；WASM 校验 manifest/schema/config/fixtures/package/trust）
remilia plugin validate --dir <plugin-dir> [--json] [--trust-config path] [--lockfile path] [--artifact path] [--no-tests]
```

- **测试层级**：纯 handler/配置逻辑用单元测试（`engine.Context`、`event.Event`、`state.NewMemory()` 或 `plugin.DecodeConfig`）；需要真实 Host 生命周期、配置校验、依赖刷新、`Disable`/`Enable`、`Reload`、State namespace 或 Outbox 断言时使用 Plugin Integration Test 层 `plugin/plugintest`：`env := plugintest.New(t)` + `Install`/`Start` + 事件注入 + `AssertReply`/`AssertReplies`/`AssertNoReplies` + `PluginState`/`ReloadConfig`。WASM 沙箱用 `plugin/wasm/harness`。详见 [v2 插件测试指南](plugin-testing.md)。
- 测试只需公共包：插件不需要依赖 Framework 主仓库的内部测试工具；参考 `examples/plugins/hello/hello_test.go` 与 `examples/plugins/dx-acceptance`（独立 `go.mod`，演示 unit + `plugintest` + Distribution 嵌入/Reload）。
- 也可用 `state.NewMemory()`、`engine.New()` 做更底层的单元测试；参考 `builtin/ping/ping_test.go`（完整 Host 启动与命令处理）。
- 处理器可能被并发调用；不要共享可变全局状态。
- 注册的 matcher 必须能被 `Engine.Validate()` 校验（命令名、正则等）。
- 测试保持确定性：用 channel/`sync.WaitGroup`/barrier/可控时钟同步，不要用 `time.Sleep` 或真实耗时阈值。
- 交付前运行 `remilia plugin validate --dir <plugin-dir>`：失败输出包含 `stage`/`reason`/`details`（含 expected/available）与 `suggested action`；`--json` 输出稳定结构化检查。Native 模式报告签名要求 N/A（编译期可信），WASM 模式在无信任配置时显式提示当前分发模式不要求签名，而非静默跳过。详见 [交付前校验](plugin-validation.md)。

### 7.1 诊断辅助 API

CLI 复用的公共诊断函数也可在插件测试/CI 中直接调用：

```go
diags := plugin.DiagnoseDescriptor(desc, registry) // Manifest/依赖/能力/ConfigSchema + Native/WASM 能力边界说明
if plugin.HasDiagnosticError(diags) { /* 处理 */ }
diags = plugin.DiagnoseConfig(desc, rawConfig)      // 同 ValidateConfig + ValidateConfig 钩子；secret 脱敏
```

`plugin.Diagnostic{Plugin, Stage, Severity, Reason, Details, Suggestions}` 为稳定结构；依赖诊断按名称排序，可选依赖缺失为 warning，Native/Builtin 始终附带“Capabilities 仅元数据、不提供沙箱隔离”的 warning，WASM 附带沙箱默认拒绝 enforced info。完整阶段列表、JSON 字段与信任校验流程见 [交付前校验](plugin-validation.md)。

## 8. 运维扩展：指标、健康、doctor 与 admin 路由（#426）

插件可在 `Setup`/`Activate`/`Reload` 中通过 `plugin.Context` 的可选注册器接入运维面；未调用时行为与旧插件完全一致：

- `pctx.Metrics.Add(plugin.MetricFamily{...})`：注册 `remilia_v2_plugin_<plugin>_<name>` 指标族（counter/gauge），自动带 `node/plugin/scope/account` 标签；重复/冲突指标名与敏感标签被拒绝，单次抓取基数/标签长度有界，采集 panic/超时隔离。
- `pctx.Health.Set(state, reason)`：上报 `healthy`/`degraded`/`unhealthy`（后两者必须给原因），暴露于 `GET /api/v1/plugins/health`；默认不影响 `/readyz`，需显式配置 `admin.plugin_health_affects_ready: true` 才让 `unhealthy` 阻塞就绪。
- `pctx.DoctorChecks.Add(plugin.DoctorCheck{...})`：注册带超时（默认 5s、最大 10s）的 doctor 检查，名称稳定为 `plugin.<plugin>.<name>`（account scope 含账号 key）；单项失败/超时/panic 不影响其他检查，输出经过密钥脱敏与长度有界。
- `pctx.AdminRoutes.Add(plugin.AdminRoute{...})`：在 `/api/v1/plugins/<plugin>/<path>`（account scope 带 `/accounts/<tenant>/<platform>/<account>`）注册显式 `RequiredRole`（`viewer`/`operator`/`owner`）路由；拒绝空路径、通配符、穿越、保留前缀与 nil handler，派发带角色复核、请求/响应体上限、超时、panic 恢复和脱敏。非读方法进入控制面审计/幂等 mutation 路径（`Idempotency-Key` 重放/冲突、缓冲响应重放），GET/HEAD 保持只读行为（#920）。

注册只在生命周期成功提交后原子生效：失败的 Setup/Activate/Reload 不留下孤儿注册，失败的 `Reload` 保留旧注册，Disable/Teardown 移除全部注册并使旧实例的 `Health` 句柄失效。示例见 [`examples/plugins/opsstatus`](https://github.com/KomeiDiSanXian/remilia/tree/master/examples/plugins/opsstatus) 与对应测试；完整 API 与限制见 [v2 插件 API 参考](plugin-api.md)。

## 8.1 插件 AI 工具与显式命令工具（#435）

内置/原生插件可通过 `plugin.Context.AITools` 向 `builtin/ai` 提供工具，或在 `command.Definition`
上显式 opt-in 把类型化命令暴露为 AI 工具。默认不注册任何插件工具，也绝不自动暴露所有命令。

```go
// Setup 中：注册插件工具（逻辑名 lookup -> 暴露名 plugin_<plugin>_lookup）
pctx.AITools.Register(ai.Tool{
    Name:        "lookup",
    Description: "示例工具",
    Schema:      ai.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`),
    Permission:  "ai.tool.demo.lookup",
}, ai.ToolExecutorFunc(func(ctx context.Context, args ai.RawMessage) (string, error) {
    return "ok", nil
}))
// 需要用户确认的敏感工具设置 RequiresApproval: true（使用 interaction token 单次审批）

// 命令显式 opt-in（Definition.Tool 为 nil 时永不出现在 /ai tools）
def := command.Definition{
    Name:        "weather",
    Permissions: []string{"command:weather"},
    Arguments:   []command.Argument{{Name: "city", Type: command.ArgText, Required: true}},
    Flags:       []command.Argument{{Name: "verbose", Type: command.ArgBool, Default: "false"}},
    Tool:        &command.ToolSpec{Name: "cmd_weather", Permission: "ai.tool.cmd.weather"},
}
```

- 插件工具暴露名为 `plugin_<sanitized-plugin>_<sanitized-name>`，同生命周期重复/跨插件同名冲突
  确定拒绝（`ai.ErrToolConflict`）；单插件上限 `ai.MaxToolsPerOwner`（128）。
- 工具注册属于生命周期会话：Setup/Activate/Reload 成功后才原子发布；失败/超时无孤儿工具，
  失败 Reload 保留旧工具；Disable/Teardown 移除并取消进行中调用，旧调用结果被拒绝。
- `builtin/ai` 对每次工具调用检查工具权限（命令工具还检查命令自身权限）、工具超时
  （`tools.timeout`/`ai.Tool.Timeout`）、并发槽位（`tools.max_concurrency`）、每轮/最大轮数、
  panic 恢复，并写 `ai.tool` 审计（仅工具名/状态/脱敏错误，不含参数）；`tools.allowed` 与
  `tools.permissions` 对插件/命令工具同样生效，`kb_search`/MCP 默认权限保持兼容。
- 命令工具 schema 由 `Arguments`/`Flags` 的类型、必填、默认值、Choices、Pattern、Min/Max
  确定性生成；`Definition.BuildToolInvocation` 严格解码并拒绝未知/错误类型参数；
  `Definition.BindFlags` 校验 flags；`engine.CommandTools/InvokeCommandTool` 提供发现与权限化执行。
- 敏感工具设置 `RequiresApproval`/`RequireApproval`: 发送带“批准/拒绝”按钮的 interaction
  token（单次、绑定用户/会话、TTL 默认 5m），点击批准后重新检查权限再执行并回复结果；拒绝/
  过期/错用户/错会话/重放/取消均不执行 handler 且审计；无交互服务时固定拒绝
  （`tools.approval.fallback: deny` 是唯一支持值）。参数不落 state/审计。
- 完整契约、审计状态、非交互 fallback、WASM 限制（等待 #424 ABI）与示例见
  [v2 插件 API 参考](plugin-api.md) 和
  [`examples/plugins/aitools`](https://github.com/KomeiDiSanXian/remilia/tree/master/examples/plugins/aitools)。

## 9. 常见错误

| 错误 | 修复 |
|---|---|
| 在 `Setup` 里连接平台/起 goroutine | 移到 `Activate`，用 `plugin.Resources` 启动并在 `Deactivate` 停止 |
| 用 `plugin.Descriptor{SetupContext...}` | 改用 `Manifest` + `Setup(*plugin.Context)` |
| 认为 `ctx.Services["platform"]` 一定存在 | 用 `ctx.RequireService[T]`/`ctx.OptionalService[T]`（或 `transport.As`），处理缺失/类型错误/`ErrNotSupported` |
| 手写 `pctx.Config["key"].(T)` 与默认值 | 用单一 Go `Config` + `plugin.MustSchemaFor[T]` + `pctx.DecodeConfig[T]()` |
| 认为 Native 声明 `Capabilities` 就有沙箱隔离 | Native/Builtin 是进程内可信代码，`Capabilities` 仅元数据；需要隔离使用 WASM |
| 依赖 reload 后仍使用 `Context.Services` 旧引用 | 用 `pctx.WatchDependency[T]`（`Current`/`MustCurrent`/`Stale`）或订阅依赖变化事件 |
| 依赖 account 插件却声明 node scope | 调整 scope；依赖只能向更宽 scope |
| 配置键用目录名 | 用 Manifest `Name`（如 `i18n`，不是 `lang`） |

## 相关

- [v2 插件 Quick Start](plugin-quickstart.md)
- [v2 插件 API 参考](plugin-api.md)
- [v2 插件类型化配置](plugin-config.md)
- [v2 插件服务与依赖](plugin-services.md)
- [v2 插件资源作用域](plugin-resources.md)
- [v2 插件测试指南](plugin-testing.md)
- [v2 插件命令注册辅助](plugin-commands.md)
- [v2 插件交付前校验](plugin-validation.md)
- [v2 插件 DX 审计与验收](plugin-dx-audit.md)
- [v2 兼容性矩阵](compatibility.md)（旧状态迁移、APIVersion 校验、降级/回滚）
- [v2 架构约束](architecture.md)（依赖方向、禁止导入与可执行 archlint）
- [v2 命令系统](command-system.md)
- [v2 内置插件](builtin-plugins.md)
- [v1 插件历史索引](../06-plugins/README.md)