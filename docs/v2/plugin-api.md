# v2 插件 API 参考

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

本文只列插件作者最常用的 v2 符号；以 `plugin/` 源码为准。

## plugin.Manifest

```go
type Manifest struct {
    APIVersion  string
    Name        string
    Version     string
    Description string
    Scope       Scope
    Source      SourceKind
    Isolation   Isolation
    Deps        []string
}
```

`Validate()` 校验 name/scope/source/isolation 组合。`SourceBuiltin`/`SourceNative` 必须是 `IsolationInProc`；`SourceWASM` 必须是 `IsolationSandbox`；`SourceProcess` 必须是 `IsolationProcess`。

## plugin.Descriptor / Factory

```go
type Descriptor struct {
    Manifest   Manifest
    Setup      func(*Context) (any, error)
    Activate   func(*Context) error
    Deactivate func(*Context) error
    Teardown   func(*Context) error
}

type Factory func() *Descriptor
```

- `Setup` 返回插件实例（`any`），可被其他插件通过依赖解析使用。
- `Setup` 在 standby 也会执行；`Activate` 只在拿到租约后执行。
- `Factory` 每次返回新 Descriptor；不得捕获共享可变状态。

## plugin.Registry

| 方法 | 说明 |
|---|---|
| `NewRegistry() *Registry` | 创建空注册表 |
| `Register(Factory) error` | 调用一次工厂校验 Manifest；重名/非法组合报错 |
| `Names() []string` | 排序后的插件名 |
| `Manifest(name) (Manifest, bool)` | 查询已注册 Manifest |

## plugin.Host

```go
host, err := plugin.NewHost(plugin.HostConfig{
    Scope:    plugin.ScopeAccount,
    Account:  &account,
    Registry: reg,
    Engine:   eng,
    State:    store,
    Emitter:  emitter,
    Config:   map[string]map[string]any{"hello": {"greeting": "hi"}},
})
```

| 方法 | 说明 |
|---|---|
| `Prepare(ctx)` | 按依赖顺序执行 `Setup`，不 `Activate` |
| `Activate(ctx)` | 执行 `Activate`；通常由 runtime 在拿到 lease 后调用 |
| `Start(ctx)` | `Prepare` + `Activate` |
| `Stop(ctx)` | `Deactivate` + `Teardown` |
| `Get(name)` | 获取插件实例 |
| `Generation()` | 当前 Host incarnation |
| `ResolveGeneration(scope, name)` | 解析依赖的 generation |
| `DependencyStatus()` | 依赖状态（stale/present） |
| `ReloadPlugin(ctx, name)` | 同 scope 运行期 reload |
| `DisablePlugin(ctx, name)` / `EnablePlugin(ctx, name)` | 运行期启停 |

`HostConfig` 关键字段：`Scope`、`Account`、`Registry`、`Emitter`、`State`、`Engine`、`FSM`、`Scheduler`、`I18n`、`Config`、`Services`、`Disabled`、`Logger`、`Resolver`、`SetupTimeout`。

## plugin.Context

| 字段 | 类型/说明 |
|---|---|
| `Ctx` | `context.Context` |
| `Account` | `*identity.AccountRef` |
| `Scope` | `plugin.Scope` |
| `Emitter` | `effect.Emitter` |
| `State` | `state.Store`（账号隔离） |
| `Engine` | `*engine.Engine` |
| `Services` | `map[string]any`；账号 Host 注入 `platform` |
| `FSM` | `*fsm.Manager` |
| `Scheduler` | `*scheduler.Scheduler` |
| `I18n` | `*i18n.Bundle` |
| `Logs` | `*logbuf.Buffer` |
| `Config` | `map[string]any`（`plugins.<name>`） |
| `Logger` | `*slog.Logger` |
| `PluginNames` | `func() []string` |
| `ReloadPlugin` / `DisablePlugin` / `EnablePlugin` | `func(name string) error` |
| `Resolver` | `plugin.Resolver` |
| `Generation` / `Generations` | `plugin.Generation` / `map[string]Generation` |

## Scope / Source / Isolation

```go
plugin.ScopeAccount  // account
plugin.ScopeNode     // node
plugin.ScopeCluster  // cluster

plugin.SourceBuiltin // builtin
plugin.SourceNative  // native
plugin.SourceWASM    // wasm（运行时未实现，#186）
plugin.SourceProcess // process（运行时未实现，#186）

plugin.IsolationInProc
plugin.IsolationSandbox
plugin.IsolationProcess
```

依赖方向：Account → Account/Node/Cluster；Node → Node/Cluster；Cluster → Cluster。

## state.Store

```go
type Store interface {
    Get(ctx, namespace, key string) ([]byte, error)
    Put(ctx, namespace, key string, value []byte, opts ...Opt) error
    CAS(ctx, namespace, key string, old, new []byte) (bool, error)
    Delete(ctx, namespace, key string) error
    List(ctx, namespace, prefix string, limit int) ([]KV, error)
}
```

后端：`state.NewMemory()`、`state/filestore`、`state/sqlitestore`、`state/redisstore`；`state.Scoped` 做账号隔离。值是 `[]byte`，JSON 用 `internal/jsonx`。

## effect

```go
type Emitter interface {
    Emit(ctx context.Context, e Effect) error
}
```

`Effect` 的关键字段：`DedupKey`、`GroupID`、`Ordinal`、`ShardKey`、`Seq`、`Epoch`、`ReplyTo`、`Target`、`Action`、`Chat`、`Message`。插件通常通过 `engine.Context.Reply/Emit` 构造，不要手填 `DedupKey`。

## engine.Context

| 方法 | 说明 |
|---|---|
| `Event() event.Event` | 当前事件 |
| `Reply(...event.Segment) error` | 回复当前会话 |
| `Emit(action, effect.Message) error` | 发效果到当前会话 |
| `EmitTo(chat, action, msg) error` | 发到指定会话 |
| `Args() []string` | 位置参数 |
| `Flag(name) (string, bool)` / `BoolFlag(name)` | flag |
| `Invocation() (command.Invocation, bool)` | 完整解析结果 |
| `Definition() (command.Definition, bool)` | 命中定义 |
| `Get(key) (any, bool)` / `Set(key, value)` | 请求内扩展 |
| `Context() context.Context` | 标准 context |
| `HandlerID()` / `MatcherGroup()` | 稳定标识/插件分组 |

## scheduler.Scheduler

| 方法 | 说明 |
|---|---|
| `Every(name, interval, fn) error` | 固定间隔任务 |
| `After(name, delay, fn) error` | 一次性延迟任务 |
| `Remove(name)` / `RemoveByPrefix(prefix)` | 删除 |
| `RunNow(ctx, name) error` | 立即执行 |
| `Jobs() []string` / `Names() []string` | 查看 |

账号 scheduler 在 `Activate` 后启动；`fn` 应使用 `pctx.Emitter` 发效果。

## transport 可选接口

插件通过 `pctx.Services["platform"]` 获取账号适配器，用 `transport.As[T]` 探测：

```go
gm, ok := transport.As[transport.GroupManager](pctx.Services["platform"])
```

接口：`GroupManager`、`AutoModerator`、`GroupInfoProvider`、`UserInfoProvider`、`SessionNotifier`、`MessageHistoryProvider`、`TypingNotifier`、`MediaUploader`、`MediaResolver`。不支持时返回 `transport.ErrNotSupported`。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 命令系统](command-system.md)
- [v2 平台能力](../02-user-guides/PLATFORM_CAPABILITIES.md)
- `plugin/manifest.go`、`plugin/host.go`、`plugin/registry.go`
