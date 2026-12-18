# v2 插件开发指南

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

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
| `Isolation` | `inproc` / `sandbox` / `process`；builtin/native 必须 `inproc` |
| `Deps` | 同 scope 或更宽 scope 的插件名 |

依赖方向只能向更宽 scope：Account → Node/Cluster，Node → Cluster，Cluster 只能依赖 Cluster。

`Deps` 是必选依赖：`Prepare` / `EnablePlugin` / `ReloadPlugin` 都会校验闭包，缺失或依赖被停用时
操作失败（#306）。`OptionalDeps` 只影响启动顺序，缺失、停用都不会阻止操作。同 scope 依赖在
`Setup` 时注入 `Context.Services`，不会随依赖 reload 自动更新；需要持续访问时订阅
`plugin.TopicPluginDependencyChanged` 并用 `Context.ResolveDep` 重新解析（#308）。依赖仍有
必选依赖方加载时，reload/disable 会被显式拒绝。详见 [v2 插件 API 参考](plugin-api.md#依赖生命周期)。

> WASM 插件由 `plugin/wasm` 在 wazero 沙箱中加载，使用独立的 JSON ABI 与
> `external_plugins` 配置；见 [WASM 运行时](../06-plugins/WASM_RUNTIME.md)。
> `SourceProcess` 未实现，Manifest 校验会明确拒绝。

## 3. 生命周期

`Descriptor` 的四个钩子：

| 钩子 | 执行时机 | 约束 |
|---|---|---|
| `Setup` | Prepare（standby 也会执行） | 只构造状态、注册 matcher；**不要**连接平台、起定时器、发消息 |
| `Activate` | 拿到租约/成为 leader 后 | 启动连接、定时器、后台任务 |
| `Deactivate` | 失去租约/停用前 | 停止定时器/连接 |
| `Teardown` | Host 停止/卸载 | 释放资源；可发送最后一条消息 |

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
| `Config` | `plugins.<name>` 的原始 `map[string]any` |
| `Logger` | `*slog.Logger` |
| `PluginNames` | 当前已启动插件名（实时、排序） |
| `ReloadPlugin` / `DisablePlugin` / `EnablePlugin` | 同 scope 运行期管理 |
| `Resolver` / `Generation` / `ResolveDep` | 依赖解析、generation 与运行期刷新（#308） |

配置没有 typed schema（#180 计划中）：从 `pctx.Config` 读值并做类型断言/默认值。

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
- **FSM**：`pctx.FSM` 是账号级多步会话；用法见 `fsm/` 源码与 `builtin/` 示例（v2 FSM 文档待补，#251）。

## 6. 命令与权限

- 简单命令：`Eng.OnCommand(kind, "ping")`。
- 需要别名/参数/flag/子命令/帮助/权限：`Eng.OnDefinition(kind, command.Definition{...})`。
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

## 8. 常见错误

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
