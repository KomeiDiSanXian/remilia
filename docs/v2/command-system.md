# v2 命令系统

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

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
    Arguments   []Argument
    Examples    []string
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

## 类型化参数与校验（#177）

`command.Definition.Arguments` 声明位置参数，`Definition.Bind(inv)` 完成类型转换与校验，
`Bound.Validated()` 报告绑定是否通过全部校验：

```go
minSec, maxSec := 1.0, 3600.0
def := command.Definition{
    Name: "warn",
    Arguments: []command.Argument{
        {Name: "user", Type: command.ArgUser, Required: true, Usage: "目标用户"},
        {Name: "duration", Type: command.ArgDuration, Default: "10m", Min: &minSec, Max: &maxSec},
        {Name: "mode", Type: command.ArgText, Choices: []string{"mute", "kick"}, Default: "mute"},
    },
}
// handler 内：
bound, err := def.Bind(inv) // inv 来自 c.Invocation()
if err != nil {
    return c.Reply(event.Segment{Type: event.SegmentText, Text: err.Error()})
}
if !bound.Validated() {
    return errors.New("command: bound value was not validated")
}
user, _ := bound.String("user")
duration, _ := bound.Duration("duration")
mode, _ := bound.String("mode")
```

- 参数类型：`text`（默认）、`int`（int64）、`float`（float64）、`bool`（true/false、yes/no、on/off、1/0）、`duration`（`time.ParseDuration`，纯数字按秒）、`user`（@ 或用户 ID 文本）。
- 约束：`Required` 与 `Default` 互斥；`Choices` 与 `Pattern` 互斥；`Min`/`Max` 约束数值范围（`int`/`float`/`duration` 秒）或文本字符数（`text`/`user`），`bool` 不允许范围。
- 必填参数必须排在可选参数之前（`Definition.Validate` 拒绝歧义定义）；`Bind` 拒绝未声明的多余位置参数；缺失的可选参数使用 `Default`，否则取类型零值。
- `Bound` 提供 `Validated()`、`Definition()`、`Len()`、`Positional()`、`At(i)`、`Lookup(name)`、`String/Int/Float/Bool/Duration(name)`。
- `/help <command>` 会渲染参数名、类型、必填/可选、默认值、可选值、说明与 `Examples`。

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
- `builtin/help` 读取 `Engine.Commands()` 的 `Definition` 元数据；`Category`/`Summary`/`Usage`/`Subcommands`/`Arguments`/`Examples`/`Hidden` 会直接影响 `/help` 展示。
- 命令名/别名不能含空白；非法正则/定义由 `Engine.Validate()` 返回。

## 内置规则命令：自定义命令与自动回复

`builtin/customcommands`（`/cmd`，v1 别名 `/cc`）与 `builtin/autoresponder`（`/auto`，v1 别名 `/ar`）
是运行期可配置的规则型命令：规则写入 `state.Store`（命名空间同名，键 `rule:<ID>`），
管理命令需要 `chat-admin`，触发本身公开。详细语义见两个包的 package 文档。

### 自定义命令（`/cmd`）

- 语法：`/cmd add <名称> <回复> [--alias=a,b] [--cooldown=30s]`、`/cmd remove <名称|ID>`、
  `/cmd list`、`/cmd show <名称|ID>`（`raw` 同义）、`/cmd cooldown <名称|ID> <时长|off>`。
- 变量在触发时渲染：`{user}`（显示名 → ID → `用户`）、`{group}`/`{chat}`（会话名 → 会话 ID →
  `当前会话`）、`{time}`（本地 `HH:MM`）、`{date}`（本地 `MM-DD`）、`{datetime}`（本地 RFC3339）。
  未知占位符原样保留。
- 冷却按（会话, 用户, 规则）计；首次命中回复并开始冷却，冷却期间静默，不回退到其他规则。
- ID 稳定：运行时新增为 `cc-<unixnano>-<seq>`，删除后不复用；配置规则为 `cc-cfg-<hash>`，
  v1/旧 v2 迁移为 `cc-legacy-<hash>`。

### 自动回复（`/auto`）

- 语法：`/auto add [exact|prefix|regex|contains] <pattern> => <回复> [--cooldown=30s] [--disabled]`、
  `/auto remove <ID|pattern>`、`/auto list`、`/auto cooldown <ID|pattern> <时长|off>`、
  `/auto enable|disable <ID|pattern>`。
- 匹配模式：`exact`（完整）、`prefix`（前缀）、`regex`（编译一次并缓存，非法表达式在写入前拒绝）、
  `contains`（默认，兼容旧关键词行为）。正则中的反斜杠遵循 `command.Parse` 转义规则。
- 优先级：`exact > prefix > regex > contains`；同模式更长的 pattern 优先；再按创建时间、ID 排序。
  首条命中的启用规则决定是否回复，冷却期间静默，不回退到后续规则。
- ID 稳定：运行时 `auto-<unixnano>-<seq>`，配置 `auto-cfg-<hash>`，迁移 `auto-legacy-<hash>`。

### 与 v1 的差异

| 项 | v1 | v2 |
|---|---|---|
| 自定义命令变量 | `{user}` 只取显示名；`{time}`/`{date}` | 保留 `{time}`=`HH:MM`、`{date}`=`MM-DD`；新增 `{datetime}` 与显示名回退 |
| 别名 / 冷却 | 自定义命令无 | `/cmd` 支持别名与按规则冷却 |
| 自动回复模式 | exact/contains/prefix/regex | 相同，默认仍为 contains |
| 匹配策略 | 所有命中规则依次尝试，冷却失败的会被跳过 | 首条命中即决定，冷却期间静默 |
| 规则 ID | 自动回复为自增数字 | 带前缀的稳定 ID；v1 数字 ID 不保留 |
| 重复规则 | 允许重复追加 | 同一（模式, pattern）更新已有规则，保留 ID |
| 停用 | 无 | `/auto disable` + `enabled` 字段 |

v1 数据到 v2 规则的映射由各包的 `MapLegacy` 提供；无法映射的字段/规则（非法名称、空回复、
未知模式、非法正则）会返回带原因的错误，供导入器跳过。

## 从 v1 迁移

| v1 | v2 |
|---|---|
| `command.NewDef(...)` | `command.Definition{...}` |
| `ParseCommandLine` | `command.Parse(content, prefix)` |
| `SetDescription`/`SetBlock` | `Definition.Description` / `Matcher.Block()` |
| `OnCommandDef` | `Engine.OnDefinition(kind, def)` |
| `/cc`、`/ar` | `/cmd`、`/auto`（保留为命令别名） |
| typed args/defaults/validators | 已实现：`Definition.Arguments` + `Definition.Bind` + `Bound.Validated`（#177） |

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- `command/command.go`、`engine/matcher.go`、`engine/engine.go`
