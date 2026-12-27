# v2 插件命令注册辅助 API

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x）

插件在 `Setup` 中通过 `Context.Engine` 注册命令。对于常见的“同一命令同时支持群聊与私聊”场景，`plugin` 包提供薄封装：

```go
func RegisterCommand(ctx *plugin.Context, def command.Definition, handler engine.Handler, kinds ...event.Kind) error
func RegisterCommandWith(ctx *plugin.Context, def command.Definition, handler engine.Handler, opts plugin.CommandOptions, kinds ...event.Kind) error

type CommandOptions struct {
    Rules    []engine.Rule
    Block    bool
    OnDenied engine.Handler
}
```

这是 `Engine.OnDefinition` 的语法糖，不引入新的 Command DSL，也不限制完整 Engine API。

## 改造前 / 改造后

改造前需要为每个事件类型重复编写 matcher 链，并自行拼稳定 ID：

```go
for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
    pctx.Engine.OnDefinition(kind, def, rules...).
        ID("myplugin/hello/" + string(kind)).
        Block().
        OnDenied(denyHandler).
        Handle(handler)
}
```

改造后：

```go
func Setup(pctx *plugin.Context) (any, error) {
    err := plugin.RegisterCommandWith(
        pctx,
        command.Definition{
            Name:     "hello",
            Usage:    "/hello [name]",
            Summary:  "打招呼",
            Category: "示例",
        },
        p.handleHello,
        plugin.CommandOptions{
            Rules:    []engine.Rule{rule},
            Block:    true,
            OnDenied: p.denyHandler,
        },
        event.KindGroupMessage,
        event.KindPrivateMessage,
    )
    if err != nil {
        return nil, err
    }
    return p, nil
}
```

`RegisterCommand(ctx, def, handler, kinds...)` 等价于 `RegisterCommandWith(..., CommandOptions{}, kinds...)`。

## 语义与保证

- **立即校验**：`Context`/`Engine`/`PluginName` 为空、`handler` 为 nil、`command.Definition.Validate()` 失败、无 kind、空 kind、重复 kind、同一 Setup 内重复注册都会立即返回错误；错误包含插件名、命令名与原因。校验在注册第一个 matcher 之前完成，不会留下部分注册。
- **稳定 ID**：每个 kind 的 matcher ID 为 `<plugin>/<command>/<kind>`（例如 `myplugin/hello/group_message`）。ID 在 Host Reload/Disable/Enable 后保持不变，并随 Host 的插件注册分组自动清理。
- **跨插件隔离**：ID 含插件名；不同插件注册同名命令不会冲突，Disable 一个插件只移除自己的 matcher。
- **选项映射**：`Rules` 透传给 `OnDefinition(kind, def, rules...)`；`Block` 对应 `Matcher.Block()`；`OnDenied` 对应 `Matcher.OnDenied()`；行为与手写链一致。
- **Setup 失败回滚**：如果同一 Setup 中先注册成功、后续返回错误，Host 会按既有注册分组回滚删除本次代次的全部 matcher。

## 何时使用完整 Engine API

以下场景直接使用 `Context.Engine` 的完整接口：

- `OnRegex` / `OnPrefix` / `OnText` / `OnCommand` 等非 `Definition` 路由；
- 需要 `Once`、`TTL`、`Priority`、`Use`（per-matcher 中间件）或自定义 `Group` 的 matcher；
- 需要 `Bind`、复杂参数/Flag 校验，或由配置动态生成 matcher；
- 需要自定义 matcher ID 或动态运行期增删路由。

辅助 API 与直接 Engine 调用可以混用，互不干扰。

## 内置插件采用情况

以下内置插件的群聊/私聊多事件命令注册已改用 `plugin.RegisterCommand`/`RegisterCommandWith`，matcher ID 统一为 `<plugin>/<command>/<kind>`：`about`、`help`、`dice`、`antispam`、`verifycode`、`broadcast`、`subscription`、`stats`、`jobs`、`updater`、`messagelog`、`logviewer`、`ratelimit`、`acl`、`admin`、`pluginctrl`、`remind`、`keywordfilter`、`auditlog`。

仍保留完整 `Engine` API 的内置插件（文档化例外）：`identity`（公开/管理员双 matcher + Block）、`welcome`（按会话/全局作用域规则）、`moderation`（条件 self/target 警告 matcher）、`lang`（优先级与隐藏 reload matcher）、`customcommands`/`autoresponder`（运行期动态注册自定义命令）、`ping`/`interactions`（自定义匹配规则）以及 `workflow`/`ai`（自定义引擎作用域/优先级）。这些插件的命令行为与既有 ID 保持兼容。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- [v2 插件类型化配置](plugin-config.md)
- [v2 插件服务与依赖](plugin-services.md)
