# v2 命令系统

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

v2 命令由两层组成：

- `command.Definition`：静态元数据（名称/别名/前缀/参数说明/权限/子命令/帮助）。
- `engine.Matcher`：注册到引擎的匹配器；`OnCommand` 适合简单命令，`OnDefinition` 适合需要别名/权限/帮助的命令。

没有 v1 的 `command.NewDef`、`ParseCommandLine`、`command.NewCommandRegistry`。

## Definition

```go
type Definition struct {
    Name        string
    Aliases     []string
    Prefix      string
    Usage       string
    Summary     string
    Description string
    Category    string
    Permissions []string
    Hidden      bool
    Subcommands []Subcommand
}

type Subcommand struct {
    Name        string
    Usage       string
    Summary     string
    Permissions []string
}
```

- `Prefix` 为空：使用引擎默认 `/`。
- `Prefix` 为 `-`：无前缀（`/ping` 和 `ping` 都可命中）。
- `Aliases` 不含前缀。
- `Subcommands` 只用于帮助展示与校验；分发仍由 handler 自己按 `Invocation.Sub`/`Args` 做。
- `Permissions` 是“满足任一即可”的权限列表。

## 注册

```go
def := command.Definition{
    Name:        "note",
    Aliases:     []string{"n"},
    Usage:       "/note <add|del|list> [args]",
    Summary:     "便签",
    Category:    "工具",
    Permissions: []string{"command:note"},
    Subcommands: []command.Subcommand{
        {Name: "add", Usage: "/note add <text>", Summary: "添加"},
        {Name: "del", Usage: "/note del <id>", Summary: "删除"},
        {Name: "list", Usage: "/note list", Summary: "列出"},
    },
}

eng.OnDefinition(event.KindGroupMessage, def).
    ID("note/group").
    Handle(func(c *engine.Context) error {
        inv, _ := c.Invocation()
        switch inv.Sub {
        case "add":
            return c.Reply(event.Segment{Type: event.SegmentText, Text: "added"})
        case "del":
            return c.Reply(event.Segment{Type: event.SegmentText, Text: "deleted"})
        default:
            return c.Reply(event.Segment{Type: event.SegmentText, Text: "usage: " + def.Usage})
        }
    })
```

简单命令：

```go
eng.OnCommand(event.KindGroupMessage, "ping").
    ID("ping/group").
    Handle(func(c *engine.Context) error {
        return c.Reply(event.Segment{Type: event.SegmentText, Text: "pong"})
    })
```

`OnCommand` 按首个 token 匹配，不强制前缀；`OnDefinition` 使用 `Definition.Prefix` 做解析，并参与命令索引/帮助。

## 解析

`command.Parse(content, prefix)` 返回 `Invocation`：

| 字段 | 说明 |
|---|---|
| `Content` | 去掉前缀后的原文 |
| `Name` | 首个 token |
| `Args` | 去掉 flags 后的位置参数 |
| `Flags` | `--key=value`；`--key` 的值为 `"true"` |
| `BoolFlags` | 无值 flag |
| `Sub` | 首个位置参数（子命令） |

- 支持单/双引号与反斜杠转义。
- `--` 之后的 token 不再解析为 flag。
- 负数（`-1`）不当作 flag。

handler 内：

```go
args := c.Args()             // 位置参数
v, ok := c.Flag("count")     // flag
if c.BoolFlag("dry-run") { /* ... */ }
inv, _ := c.Invocation()     // 完整结果
def, _ := c.Definition()     // 命中定义
```

## Matcher 选项

| 方法 | 说明 |
|---|---|
| `ID(string)` | 稳定 handler ID；参与 Effect DedupKey，必须唯一 |
| `Priority(int)` | 匹配优先级 |
| `Group(string)` | 插件分组；Host 注册时设置 |
| `Permissions(...string)` | 额外权限要求 |
| `Block()` | 命中后阻断后续 matcher |
| `Use(...Middleware)` | per-matcher 中间件 |
| `OnDenied(Handler)` | 权限拒绝回调 |
| `Handle(Handler)` | 设置 handler 并注册 |

其他 matcher 构造：`On`、`OnText`、`OnPrefix`、`OnRegex`；规则通过 `Rule` 追加。

## 权限与帮助

- engine 用注入的 `Authorizer` 统一判定 `Definition.Permissions` / `Matcher.Permissions`。
- 群主/群管理员只获得会话级 `chat-admin`；账号级命令需要 owner/admin 配置或 `/perm grant`。
- `builtin/help` 读取 `Engine.Commands()` 的 `Definition` 元数据；`Category`/`Summary`/`Usage`/`Subcommands`/`Hidden` 会直接影响 `/help` 展示。
- 命令名/别名不能含空白；非法正则/定义由 `Engine.Validate()` 返回。

## 从 v1 迁移

| v1 | v2 |
|---|---|
| `command.NewDef(...)` | `command.Definition{...}` |
| `ParseCommandLine` | `command.Parse(content, prefix)` |
| `SetDescription`/`SetBlock` | `Definition.Description` / `Matcher.Block()` |
| `OnCommandDef` | `Engine.OnDefinition(kind, def)` |
| typed args/defaults/validators | 尚未实现（#177）；当前在 handler 内校验 |

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- `command/command.go`、`engine/matcher.go`、`engine/engine.go`
