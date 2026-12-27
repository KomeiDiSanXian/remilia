# v2 插件测试指南（Plugin Testing Kit）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

本文说明原生 Go 插件如何用公开包 `plugin/plugintest` 完成单元测试与插件集成测试。该包属于 Extension API，**不导入任何 `internal/` 包**，不需要真实平台适配器、Redis 或 etcd，也不依赖框架主仓库的测试辅助代码。

## 1. 测试分层

- **单元测试**：直接测试纯函数、配置解码、命令参数处理或业务逻辑，不必创建 Host。可以只构造 `engine.Context`、`event.Event`、`effect.Message`，或用 `state.NewMemory()`/`engine.New()` 验证局部行为。
- **插件集成测试（Level 1 / Level 2 边界）**：
  - **Level 1 — Plugin Unit / Host Test**：使用 `plugintest.New(t)` 创建 `Environment`。它组合真实的内存 `state.Store`、`engine.Engine`、`plugin.Registry`、`plugin.Host` 与 `plugin.Bus`，走真实生命周期（`Setup`/`Activate`/`Deactivate`/`Teardown`/`Reload`）、`ConfigSchema` 校验与默认值填充、依赖解析、`DisablePlugin`/`EnablePlugin`、Bus 生命周期通知和 generation 语义；默认单 Host/单账号，不包含真实 WAL/Outbox/多账号/多 Scope Runtime。
  - **Level 2 — Plugin Runtime Integration**：多个账号、Account Scope 与 Node/Cluster Scope、真实 `runtime.AccountManager`/`Runtime`、WAL Spool、file outbox、SQLite State、Scheduler 与 Engine/Host 组合的集成测试放在 `integration/`，但**不放进 `plugintest`**。当前发布门禁证据为 `integration/plugin_scope_runtime_test.go` 的 `TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819`（两账号并发事件与隔离、account→node→cluster 依赖解析/刷新、node/cluster 事件分发、required/optional 依赖生命周期、虚拟时钟调度、多账号配置重载与失败回滚、并发 reload/disable、Shutdown 清理与 SQLite 状态持久化重启）。
  - **Level 3 — Distribution / Cluster Fault Test**：真实 Spool/Outbox/Lease/Fencing、崩溃/断连/分区/租约过期/多实例竞争与恢复仍由现有 `runtime`/`integration`/`cmd/remilia` 专项故障测试和夜间/Release 验证负责，不塞进 `plugintest`，也不由单机 Level 2 测试替代。
- **WASM 沙箱测试**：仍使用 `plugin/wasm/harness`（真实 wazero 沙箱、fixture、capability 拒绝捕获）。`plugin/plugintest` 面向进程内 Native Go 插件，不模拟 WASM 沙箱。

## 2. 快速开始

```go
import (
    "testing"

    "github.com/KomeiDiSanXian/remilia/v2/event"
    "github.com/KomeiDiSanXian/remilia/v2/plugin"
    "github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
)

func TestHelloPlugin(t *testing.T) {
    env := plugintest.New(t,
        plugintest.WithConfig("hello", map[string]any{"greeting": "hi"}),
        plugintest.WithService("platform", fakePlatform),
    )
    if err := env.Install(hello.New()); err != nil { // 或 env.Register(hello.Factory)
        t.Fatalf("Install: %v", err)
    }
    if err := env.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }

    if err := env.SendMessage("/hello Remilia"); err != nil {
        t.Fatalf("SendMessage: %v", err)
    }
    env.AssertReply("hi, Remilia")
    if !env.Outbox().HasMessageContaining("Remilia") {
        t.Fatal("reply missing")
    }

    env.Outbox().Reset()
    if err := env.ReloadConfig("hello", map[string]any{"greeting": "welcome"}); err != nil {
        t.Fatalf("ReloadConfig: %v", err)
    }
    env.AssertNoReplies()
    // env.Close() 由 New 注册的 t.Cleanup 自动调用，也可显式调用。
}
```

`New(t, opts...)` 默认创建：

- 账号 `test/test/test`（可用 `WithAccount` 覆盖）；
- 账号作用域（可用 `WithScope(plugin.ScopeNode|plugin.ScopeCluster)` 覆盖）；
- 使用确定性时钟（固定起点 `2026-01-01T00:00:00Z` 的虚拟时钟）、固定种子随机源与 ID 生成器的 `clock.Source`（可用 `WithPrimitives` 覆盖，未设置的字段自动补默认值）；
- 默认内存 `state.Store`（可用 `WithState` 注入已有 Store；传入 `nil` 仍用默认内存 Store）；
- 捕获式 Emitter/`Outbox` 与进程内 `plugin.Bus`（用于 Host 生命周期与依赖变化通知）；
- 默认丢弃输出的 `slog.Logger`（可用 `WithLogger` 注入）；
- `HostConfig.SetupTimeout = -1`（不限制单个 Setup/Activate/Reload 钩子超时，钩子同步执行，生命周期 context 保持到 Stop/Close；可用 `WithSetupTimeout` 覆盖）；
- 幂等 `t.Cleanup(func(){ _ = env.Close() })`。

## 3. 选项

| 选项 | 说明 |
|---|---|
| `WithConfig(pluginName, map[string]any)` | 设置 `plugins.<name>` 原始配置；Host 在 Start/Reload 时按 `Descriptor.ConfigSchema`/`ValidateConfig` 校验并填充默认值。同一插件多次调用以最后一次为准。 |
| `WithService(name, value)` | 注入 `HostConfig.Services`，插件通过 `Context.Services[name]` 读取；`env.Service(name)` 可反查。 |
| `WithState(store)` | 注入自定义 `state.Store`；`nil` 忽略并使用默认内存 Store。 |
| `WithAccount(identity.AccountRef)` | 设置假平台账号；必须是合法 `AccountRef`，否则 `Start` 返回错误。 |
| `WithPrimitives(clock.Source)` | 注入时间/随机/ID 原语；零字段补齐确定性默认值。虚拟时钟不会自动推进。 |
| `WithLogger(*slog.Logger)` | 设置 Host 与插件 `Context.Logger` 的 logger；`nil` 使用静默默认值。 |
| `WithScope(plugin.Scope)` | 设置 Host scope（`account`/`node`/`cluster`）；非法值在 `Start` 返回错误。 |
| `WithSetupTimeout(time.Duration)` | 设置 `HostConfig.SetupTimeout`；默认 `-1` 不限制超时（钩子同步执行，生命周期 context 保持到 Stop/Close），正值启用 Host 超时，`0` 交由 Host 使用默认 10s。 |

选项校验错误不会让 `New` 返回 error（`New` 只返回 `*Environment`），而是延迟到 `Start()` 返回；方便在表驱动测试中直接检查启动失败。

## 4. 假平台边界与事件注入

| 方法/字段 | 说明 |
|---|---|
| `Account() identity.AccountRef` | 当前假账号；注入事件的默认 `Tenant/Platform/Account` 来源。 |
| `Engine() *engine.Engine` | 环境共享的真实引擎（可检查 matcher 注册、`Process` 行为等）。 |
| `Host() *plugin.Host` | 环境的真实 Host。 |
| `Registry() *plugin.Registry` | 环境的真实 Registry。 |
| `Bus() *plugin.Bus` | Host 使用的进程内总线，可订阅 `TopicPluginDependencyChanged` 等主题。 |
| `Service(name) (any, bool)` | 查询通过 `WithService` 注入的服务。 |
| `SendMessage(text)` | 向默认群聊注入一条 `group_message` 文本事件。 |
| `SendGroupMessage(chatID, text)` | 注入群消息；`chatID` 为空时使用默认聊天 ID。 |
| `SendPrivateMessage(chatID, text)` | 注入私聊消息（`IsDM=true`）。 |
| `Emit(event.Event)` | 注入任意事件并同步执行 Engine matcher 与 Host `EventReceiver` 分发。 |

`Emit` 会为调用方省略的字段补齐确定性默认值：`Schema`、`Tenant/Platform/Account`、`Sender.ID`、`Chat.ID`、`Kind`（默认群消息）、`OccurredAt/ReceivedAt`（确定性时钟当前时间）、单调 `Seq`（从 1 开始）、`ID`（`evt-<seq>`）、`NativeID`（`native-<seq>`）和由 `event.MakeDedupKey` 生成的 `DedupKey`。调用方已提供的字段会保留；补齐后仍不合法的事件（例如未来 schema 版本）返回 `invalid event` 错误。未 `Start` 或已关闭时注入返回错误。

注入完全同步：`SendMessage`/`Emit` 返回前，命中 handler 产生的效果已全部进入 `Outbox()`；不启动真实平台连接、网络或后台投递 goroutine。

## 5. Outbox 与断言

`env.Outbox()` 返回并发安全的 `*plugintest.Outbox`（同时实现 `effect.Emitter`）：

| 方法 | 说明 |
|---|---|
| `Effects() []effect.Effect` | 按产生顺序返回捕获效果副本。 |
| `Texts() []string` | 每个效果的文本投影：拼接 `Message.Segments` 的 text 段；无文本段时按 `effect.Message.WithTextFallback()` 从 Markdown/ARK 生成纯文本；非文本效果为空串。 |
| `HasMessage(text) bool` | 是否存在文本**恰好等于** `text` 的效果。 |
| `HasMessageContaining(substr) bool` | 是否存在文本包含 `substr` 的效果。 |
| `Reset()` | 清空已捕获效果。 |

断言方法同时提供在 `Environment` 与 `Outbox` 上：

- `AssertReply(text)`：恰好一条回复，文本等于 `text`；
- `AssertReplies(want ...string)`：回复文本序列与 `want` 完全一致（数量、顺序、文本）；
- `AssertNoReplies()`：没有捕获到任何回复/效果。

断言失败通过 `testing.TB.Errorf` 输出可读 diff（期望/实际数量、逐条引用文本、首个不匹配位置），不会在辅助函数内部自行 `panic` 或吞掉错误。需要注入假 `testing.TB` 验证失败输出时，使用嵌入 `testing.TB` 并覆盖 `Helper`/`Errorf`/`Cleanup` 的测试替身。

## 6. 状态 fixtures

- `env.State()` 返回底层原始 `state.Store`（默认 `*state.Memory`，或 `WithState` 注入的 Store），用于直接检查/预设原始 namespace。
- `env.PluginState(pluginName)` 返回按插件 namespace 归属规则映射的 `state.Store` 视图，与插件在 `Context.State` 中看到的语义一致：
  - 未声明 `StateNamespaces` 的 Native 插件：逻辑 namespace `ns` 映射到 `plugin/<pluginName>/<ns>`；
  - 声明了 `StateNamespaces`/`RebuildableStateNamespaces` 的插件：只允许访问声明拥有的 namespace（含子 namespace），映射到原始 namespace；
  - 核心保留 namespace（`fsm`、`qos`、`plugin`、`wasm`、`connector`、`identity` 等）、其它插件拥有的 namespace 返回包装 `plugin.ErrStateNamespaceForbidden` 的错误，不会绕过所有权检查；
  - 框架共享的 `interaction` namespace 沿用 Host 行为放行；
  - 支持底层 Store 可选的 `state.TTLCAS`/`state.CondDelete` 能力。

```go
ctx := context.Background()
// 声明 StateNamespaces: ["demo.data"] 的插件
if err := env.PluginState("demo").Put(ctx, "demo.data", "k", []byte("v")); err != nil { /* ... */ }
raw, _ := env.State().Get(ctx, "demo.data", "k") // 原始 namespace 为 "demo.data"

// 未声明 namespace 的插件写入逻辑 namespace "prefs" -> 原始 "plugin/demo/prefs"
err := env.PluginState("demo").Put(ctx, "prefs", "theme", []byte("dark"))
_, err = env.PluginState("demo").Get(ctx, "qos", "bucket") // ErrStateNamespaceForbidden
```

说明：`PluginState` 只负责 namespace 映射与所有权校验，不模拟 Host 的 `Manifest.StateSchemaVersion` 迁移/版本写校验；若插件声明了 `state_schema_version > 0`，fixture 写入应在值中包含目标 `schema_version` 的 JSON 记录，否则插件通过 `Context.State` 读取时会按 Host 契约拒绝。

## 7. 配置、生命周期与重载

| 方法 | 对应 Host 行为 |
|---|---|
| `Install(desc *plugin.Descriptor) error` | 以 Factory 形式注册描述符；重复插件名/非法 Manifest/非法 ConfigSchema 立即返回错误。 |
| `Register(factory plugin.Factory) error` | 注册工厂；工厂每次必须返回全新 `Descriptor`。 |
| `Start() error` | 校验当前完整 Registry 的依赖闭包/scope/版本，按 `ConfigSchema`/`ValidateConfig` 校验配置并执行 Prepare+Activate。 |
| `Stop() error` | 逆序 Deactivate/Teardown，取消本轮生命周期 context，清除实例/matcher；可重复调用，State 保留。 |
| `Reload(name) error` | `Host.ReloadPlugin`（支持原地 `Descriptor.Reload`，失败保留旧实例/旧配置）。 |
| `ReloadConfig(name, raw) error` | 校验并应用新配置后重载；`raw=nil` 删除配置；失败保留旧配置/实例。 |
| `Disable(name) error` / `Enable(name) error` | 停用/重新启用插件；停用移除 matcher 与实例但保留 State。 |
| `Instance(name) (any, bool)` | 当前已加载实例。 |
| `Generation() plugin.Generation` | 当前 Host incarnation；未启动/Stop 后为 0，重启后递增。 |
| `DependencyStatus() []plugin.DependencyStatus` | Host 记录的依赖注入/当前 generation/revision 快照（`Present`/`Stale`/`Known` 等）。 |
| `Close() error` | 幂等取消生命周期 context 并停止 Host；重复调用返回第一次结果，不会重复执行 Teardown。 |

- 配置触发 `ConfigSchema` 校验与默认值填充：缺必填键、未知键、类型错误、`ValidateConfig` 失败都会让 `Start`/`ReloadConfig` 返回包含插件名与 `config` 路径的错误；`Start` 失败不会留下实例或 matcher。
- 失败的 `ReloadConfig` 保留旧配置与旧实例继续工作；原地 `Reload` 失败同样保留旧实例。
- `Start` 成功前/`Stop` 后可以继续 `Install`/`Register`；运行中安装会返回错误（先 `Stop`）。关闭后的 `Start`/`Reload`/`ReloadConfig`/`Disable`/`Enable`/`Install` 返回 `closed` 错误，`Stop` 为空操作。
- `Close`/`Stop` 先取消传给插件 `Setup`/`Activate` 的生命周期根 context（默认 `WithSetupTimeout(-1)` 下插件看到的 `pctx.Ctx` 直接是它）再执行 Deactivate/Teardown，因此等待 `<-pctx.Ctx.Done()` 的后台工作可被确定性停止。若显式传入正值 SetupTimeout，Host 会为 `Setup`/`Activate` 派生带超时的子 context 并在钩子返回后 cancel，需要跨钩子存活的生命周期 context 时应使用默认负值或自行管理取消。

## 8. 依赖与 Bus fixture

- 用 `Install`/`Register` 安装依赖描述符/工厂，用 `WithService` 注入假平台服务；同 scope 依赖实例由真实 Host 在 `Setup` 时注入 `Context.Services`，并支持 `Context.ResolveDep(name)` 运行期重新解析。
- 必选依赖（`Manifest.Deps`）缺失或被禁用时 `Start`/`Enable`/`Reload` 失败并带插件名与依赖名；必选依赖方存在时 `Reload`/`Disable` 依赖会被拒绝。
- 可选依赖（`Manifest.OptionalDeps`）缺失、禁用均不阻止启动；存在时按依赖顺序先启动并注入服务。
- Host 已配置 `Bus`：依赖 reload/disable/enable 时向仍加载的依赖方同步发布 `TopicPluginDependencyChanged`（负载 `plugin.DependencyChangedEvent`），插件按 `Plugin`/`Name` 过滤后调用 `ResolveDep` 刷新引用（#308）。可直接 `env.Bus().Subscribe(...)` 观察通知，或在插件 `Setup` 中订阅 `pctx.Bus`。启用 #794 的类型化服务 API（如 `pctx.WatchDependency[T](...)` 方法；包级 `plugin.WatchDependency` 保留为兼容包装）时，它们运行在同一真实 `Context`/Host 上，无需 plugintest 特有适配。

```go
pctx.Bus.Subscribe(plugin.TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
    ev := payload.(plugin.DependencyChangedEvent)
    if ev.Plugin != "consumer" || ev.Name != "storage" {
        return nil
    }
    if inst, ok := pctx.ResolveDep("storage"); ok {
        if typed, ok := inst.As[*Storage](); ok {
            storage = typed
        }
    }
    return nil
})
```

## 9. 能力可见性：Native 与 WASM 的强制差异

- `env.Manifest(name)` 返回已注册插件 Manifest 副本（含 `Capabilities`、`StateNamespaces` 等）；`env.HasCapability(name, capability)` 仅反射 Manifest 是否声明了该能力。
- **Native/Builtin 插件是进程内受信代码**：`Manifest.Capabilities` 是元数据/声明，`plugintest` 不会也无法在进程内沙箱中强制拒绝未声明能力；没有声明 `state`/`config` 的 Native 插件仍可使用 Engine、State、Config。测试可以断言声明的能力集合，但不能把 `HasCapability=false` 当作运行时拒绝。
- **WASM 插件** 由 `plugin/wasm/harness` 在 wazero 沙箱中执行，默认拒绝全部宿主能力；未声明/未授权能力调用返回 `wasm.ErrCapabilityDenied` 并记入 `capability_denials`。WASM 沙箱的拒绝语义请用 `plugin/wasm/harness` 验证。

## 10. 并发、取消与清理

- `Outbox` 所有方法互斥保护；并发 `Emit`/`SendMessage` 与并发读取 `Effects()`/`Texts()` 是数据竞争安全的（`go test -race`）。
- 测试应通过 channel、`sync.WaitGroup`、显式 barrier、`testing/synctest`（可控时钟）等确定性原语同步，**避免 `time.Sleep` 与基于真实耗时的阈值**。
- `Environment` 的上下文取消只影响环境生命周期与插件可见 context；不要依赖它强制终止忽略取消信号的插件 goroutine。插件应在 `Deactivate`/`Teardown` 中停止并等待自身后台 goroutine（或使用 #795 资源范围辅助）。
- 重复 `New`+`Close` 不泄漏环境自身资源；`Close` 与 `Stop` 可重复调用。测试应保持隔离：不要修改包级可变状态，使用独立 `Environment` 与唯一 namespace/key。

## 11. 范围与限制

- 不提供真实平台适配器、网络传输模拟、Redis/etcd 后端或 WASM 沙箱 fixture（分别使用真实后端测试、`transport` conformance 与 `plugin/wasm/harness`）。
- `Emit` 只做事件归一化与同步路由，不模拟平台回执、落盘 Spool、Outbox 重试/去重（`effect.MemoryOutbox` 等有独立测试）。
- `PluginState` 不模拟 Host 的 `StateSchemaVersion` 迁移/写入版本校验（见第 6 节）。
- 包与测试均禁止导入 `internal/`。
- 多账号/多 Scope 的 Runtime、真实 WAL/Outbox/SQLite/Scheduler 与依赖 Reload 组合验证属于 Level 2，使用 `integration/` 中的 `TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819`（#819）；`plugintest` 不模拟这些运行时组件，Level 3 故障/集群恢复也不在本包范围内。

## 相关文档

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- [v2 API 稳定性承诺](api-stability.md)
- [v2 测试分类与确定性规范](testing.md)
- [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)
- [v2 架构总览](architecture.md)
