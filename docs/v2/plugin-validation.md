# v2 插件交付前校验（`remilia plugin validate`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x）

`remilia plugin validate` 在不部署到运行环境的前提下检查插件项目元数据、依赖、能力、配置 Schema/配置、fixture、打包文件以及（可选的）锁定文件/签名/信任策略。失败项会说明 **哪个插件、哪个阶段、原因、相关细节和修复建议**，退出码非零。

## 用法

```bash
remilia plugin validate [dir] [--dir path] [--json] [--trust-config path] [--lockfile path] [--artifact path] [--no-tests]
```

- 目录可用位置参数或 `--dir` 指定（默认 `.`）。
- `--json` 输出稳定的结构化报告：`dir`、`plugin`、`type`、`ok`、`checks[]`；每项 `checks[]` 字段为 `plugin`、`stage`、`severity`（`error`/`warning`/`info`）、`reason`、`details`、`suggestions`。
- 人类可读输出按固定顺序打印 `PASS`/`WARN`/`INFO`/`FAIL`、阶段、原因、`details` 与 `suggested action`。
- 退出码：`0` 无 error（warning/info 不算失败）；`1` 校验失败；`2` 参数错误。

项目类型从 `plugin.yaml` 的 `type` 自动识别：`native` 走原生 Go 插件检查，其余（缺省/`wasm`）走 WASM 插件检查。未知类型会直接报错。

## WASM 项目检查项

| 阶段（stage） | 检查内容 |
|---|---|
| `project` | `plugin.yaml` schema/name/type，名称与 `manifest.json` 一致性，目录可读 |
| `manifest` / `identifier` / `api_version` / `scope` / `source` / `isolation` | Manifest JSON 语法、插件 ID、API 版本（`v2`）、scope、来源与隔离；WASM 项目必须是 `source=wasm` + `isolation=sandbox` |
| `dependency` | 依赖声明语法与版本约束（离线校验；`DiagnoseDescriptor` 传入 Registry 时还检查可用性、scope 与版本匹配） |
| `capability` | 未知/重复能力；同时报告 Native/Builtin 与 WASM 的能力执行边界 |
| `capability_enforcement` | 明确提示：WASM 沙箱强制执行默认拒绝的能力约束；Native/Builtin 是进程内可信代码，`Manifest.Capabilities` 仅为声明元数据 |
| `config_schema` | `config.schema.json` 存在/可读/JSON 语法与 ConfigSchema 定义有效性 |
| `config` | `config.yaml` 可读/语法与按 ConfigSchema 校验；secret 字段值在错误中脱敏 |
| `fixtures` | fixtures 目录存在且所有 `*.json` fixture 通过加载校验（schema/name/event/clock/capabilities） |
| `package` | 引用的文件路径必须位于项目目录内（拒绝绝对路径与 `..` 逃逸）；必需文件（`go.mod`、Go 源码、引用文件）存在；显式 `--artifact` 可读 |
| `trust` | 未提供 `--trust-config` 时显式输出 info：当前分发模式不要求签名；提供时校验 lockfile、manifest/artifact 哈希、签名、未知/吊销 key |

与信任相关的参数：

- `--trust-config path`：支持完整 Remilia 配置（读取 `plugins.trust`）或只包含 `keys/revoked/lockfile/require_signature` 的独立 YAML。
- `--lockfile path`：覆盖信任配置中的 lockfile 路径。
- `--artifact path`：指定 WASM 产物；缺省使用 `plugin.yaml` 的 `build.output`（默认 `plugin.wasm`）。启用信任校验时必须找到产物。
- 不提供信任配置时不会静默跳过：会输出明确的 info 检查结果。

常见失败修复方向：

- 能力名未知/重复 → 仅使用 `plugin.AllCapabilities()` 返回的唯一名称；
- ConfigSchema 无效/配置校验失败 → 修正 `config.schema.json` 或 `config.yaml` 对应 key；
- 哈希漂移/未签名/吊销/未知 key → 用 `plugin-sign` 重新签名并更新 lockfile，或在信任策略中登记/轮换公钥；
- 路径逃逸 → 将 `plugin.yaml` 中引用的路径改为项目目录内的相对路径。

## Native 项目检查项

Native 插件是编译进分发版同进程运行的 Go 模块，交付检查与 WASM 不同：

| 阶段（stage） | 检查内容 |
|---|---|
| `project` | `plugin.yaml` 的 `schema: 1`、`name` 合法性、`type: native` |
| `package` | `go.mod` 存在、至少有一个 Go 源文件 |
| `imports` | 扫描 Go 源文件（含 `_test.go`）的 import，拒绝 `github.com/KomeiDiSanXian/remilia/v2/internal/...` 与 `.../cmd/...`；只能使用公共扩展 API |
| `tests` | 运行 `go test ./...`（`GOWORK=off`），执行模板/插件自身的 Manifest、ConfigSchema 与行为契约测试；`--no-tests` 跳过并显式报告 |
| `trust` | 显式输出 N/A info：native 插件在编译期进入分发版，属于可信代码，不要求签名/锁定校验 |

Native 项目的 Go Manifest 定义在源码中（而非独立的 `manifest.json`），因此 manifest 合法性由插件测试（调用 `Manifest.Validate()`）与 `go test ./...` 验证；`pluginlint` 可静态扫描 Go 源码中的 `plugin.Manifest` 字面量。信任与能力边界：Native/Builtin 无沙箱，Manifest.Capabilities 不会提供权限隔离；需要沙箱级能力强制时使用 WASM 插件。

## 公共诊断 API

CLI 复用 `plugin` 包中的公共诊断函数，插件作者和测试也可以直接调用：

```go
diags := plugin.DiagnoseDescriptor(desc, registry)
hasErr := plugin.HasDiagnosticError(diags)
diags = plugin.DiagnoseConfig(desc, rawConfig)
```

- `DiagnoseDescriptor(desc, registry)`：Manifest 各字段、依赖（传入 `registry` 时检查存在性/scope/版本，可选依赖缺失为 warning）、能力、ConfigSchema；始终附带 Native/WASM 能力强制执行边界说明。输出顺序稳定。
- `DiagnoseConfig(desc, raw)`：按 ConfigSchema 校验配置并运行 `Descriptor.ValidateConfig` 钩子；错误文本按声明的 secret 字段与启发式敏感键脱敏，诊断不包含配置值。
- `plugin.Diagnostic`：`Plugin`、`Stage`、`Severity`、`Reason`、`Details`、`Suggestions`；`--json` 报告直接使用该结构。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)
- [插件供应链](../06-plugins/SUPPLY_CHAIN.md)
