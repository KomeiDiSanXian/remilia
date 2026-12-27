# v2 插件类型化配置（Typed Config）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

插件配置只需要维护**一份 Go 结构体定义**：`plugin.SchemaFor[T]` 从字段与标签派生 `ConfigSchema`，`pctx.DecodeConfig[T]()`（或包级 `plugin.DecodeConfig[T](raw)` 解码任意原始 map）用同一份 schema 校验并解码配置。`remilia --check`、Host Setup、`ReloadPluginConfig` 与插件自身读取配置共享同一套校验规则。

## 最小示例

```go
package example

import (
    "time"

    "github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type Config struct {
    Mode    string        `yaml:"mode" plugin:"required;enum=fast,safe;description=运行模式"`
    Timeout time.Duration `yaml:"timeout" plugin:"default=10s"`
    Retries int           `yaml:"retries" plugin:"default=3;min=1;max=5"`
    Token   string        `yaml:"token" plugin:"secret;pattern=^tok-"`
    Tags    []string      `yaml:"tags" plugin:"default=demo;min=1;max=8"`
}

func New() *plugin.Descriptor {
    return &plugin.Descriptor{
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
}
```

`MustSchemaFor` 在结构体定义非法时 panic（仅适合 Descriptor 字面量）；需要返回错误的场景使用 `SchemaFor[T]() ([]ConfigField, error)`。

## 字段键与类型

- 配置键：优先 `yaml` 标签，其次 `json` 标签，否则把 Go 字段名转换为 `snake_case`（如 `MaxTokens` → `max_tokens`）。
- `plugin:"-"` 或 `yaml:"-"` 跳过字段。
- 支持的类型：
  - `string` → `string`（`secret` 标记为 `secret`；`file_path` 标记为 `file_path`）
  - 有符号/无符号整数 → `int`
  - `float32`/`float64` → `float`（拒绝 `NaN`/`±Inf`）
  - `bool` → `bool`
  - `time.Duration` → `duration`（YAML 字符串如 `10s`）
  - `[]string` → `string_list`
  - `any` / `interface{}` → `any`
  - 指向上述标量类型的指针：键缺失时保持 `nil`，存在时解引用赋值。
- 嵌套结构体、map、其它 slice、多级指针与匿名嵌入字段会返回明确错误（当前 schema 是扁平键集合）。
- 未导出的字段会被忽略。

## `plugin` 标签语法

`plugin` 标签由 `;` 分隔选项：

| 选项 | 说明 |
|---|---|
| `required` | 必填；不能与 `default` 同时使用 |
| `secret` | 敏感值；错误、日志、审计中脱敏 |
| `file_path` | string 字段按文件路径校验 |
| `must_exist` | 仅 `file_path`：要求文件存在且为普通文件 |
| `description=<text>` | 面向用户的说明 |
| `default=<value>` | 默认值（按字段类型解析；`string_list` 用逗号分隔） |
| `enum=a,b,...` | 枚举约束 |
| `pattern=<re2>` / `regex=<re2>` | 正则约束（二选一） |
| `min=<number>` / `max=<number>` | 闭区间；数值、字符串 rune 长度或列表长度 |
| `required_if=<key>:<op>[:<value>]` | 条件必填；`op` 为 `equals`/`not_equals`/`in`/`not_in`/`non_empty`/`empty` |
| `when=<key>:<op>[:<value>]` | 条件校验；条件不满足时跳过 enum/pattern/min/max |

`in`/`not_in` 的值用逗号分隔，例如 `required_if=mode:in:fast,safe`。

## 校验一致性

`DecodeConfig[T]` 的行为与既有 `ValidateConfig` 一致：

- 未知键、类型错误、必填缺失、约束失败都会返回带 `config key "<key>"` 路径的错误；
- 默认值会被填充；
- `plugins.<name>.enabled` 是保留键，`DecodeConfig` 会忽略它而不报未知键；
- 不会修改传入的 `raw` map；
- secret 字段的值不会出现在错误文本中（脱敏为 `[REDACTED]`）。

`SchemaFor[T]` 的返回值同样经过 `ValidateConfigSchema` 校验，非法标签、重复键、无效默认值、条件引用未知字段等会在 `Registry.Register` / `--check` 前失败。

## 复杂内置插件的例外

`builtin/identity`、`ratelimit`、`updater`，以及 `antispam`、`dice`、`verifycode`、`broadcast`、`keywordfilter`、`moderation`、`welcome`、`subscription`、`customcommands`、`autoresponder`、`permission`、`auditlog`、`messagelog` 已统一使用单一 Go `Config` 结构体派生 `ConfigSchema` 并优先通过 `pctx.DecodeConfig[Config]()` 解码（原始 map 路径使用包级 `plugin.DecodeConfig[Config](raw)`；历史容错型字段保留 `any`/宽松解析语义）。`builtin/ai` 与 `builtin/workflow` 的配置包含嵌套规则/供应商/会话策略文档，仍保留显式 `ConfigSchema` + 自定义 `ValidateConfig`/`loadConfig` 解析器，不强行套用扁平结构体；普通插件仍应优先使用 `SchemaFor`/`DecodeConfig`。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- `ConfigSchema` 参考实现：`plugin/core/config_schema.go`
