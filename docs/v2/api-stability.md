# v2 API 稳定性承诺与包清单

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

本文定义 Remilia v2 Go API 的稳定性等级、兼容/弃用规则，以及当前顶层包组的归类。它补充 [v2 架构总览](architecture.md)、[v2 兼容性矩阵](compatibility.md) 与 [v2 插件 API](plugin-api.md)：前者描述依赖方向，后者描述 wire/持久化格式，本文描述 **Go 导入面与符号承诺**。

## 1. 稳定性等级

| 等级 | 面向对象 | 兼容承诺 | 允许的变化 |
|---|---|---|---|
| **Public API** | 外部 Go 框架使用者（非插件场景的嵌入/扩展/运维工具） | 在 v2.x 内遵守只增不改：不删除/不改名/不改变既有导出语义；新增字段/方法必须可选或带默认值 | 新增可选 API（minor）；bug 修复（patch）；弃用需保留至少一个 minor 并告警 |
| **Extension API** | 第三方插件作者（native Go / WASM 桥接 / Host 嵌入） | 与 Public API 同等兼容承诺；这是插件作者可依赖的最小稳定集合，插件完成常见能力不需要导入框架内部包 | 新增可选字段/能力（minor）；行为修复（patch）；弃用保留至少一个 minor；破坏性语义变更需 v3 |
| **Experimental API** | 愿意跟随变化的早期采用者/内部集成 | 不承诺 v2.x 内兼容；变更需在文档/注释中显式标注 `Experimental` 与迁移说明 | 任意变更（minor/patch），但必须保留可观察错误/拒绝，不得静默破坏数据 |
| **Internal API** | 框架内部、发行版内置插件、工具与测试 | 不承诺兼容，外部代码不得依赖 | 任意变更；由 `internal/` 可见性、`tools/archlint`/`internal/archtest` 与 `pluginlint` 约束 |

通用规则：

1. 公开包（非 `internal/`、非 `cmd/`）的导出签名不得引用 `internal/` 包类型；跨包共享的 JSON 片段、日志缓冲等必须提供公开别名/接口（例如 `plugin.LogBuffer`、`ai.RawMessage`、`event.RawMessage`、`command.RawMessage`、`egress.RawMessage`，见 #748）。
2. 已发布 API 的弃用必须带 `Deprecated:` 文档注释、迁移替代与至少一个 minor 的窗口；预发布（beta/RC/dev）不建立弃用窗口。
3. 插件与框架的兼容闸门：`Manifest.APIVersion` 必须精确等于 `v2`；不兼容的插件在 Manifest/Registry/WASM/pkgmgr/`--check` 阶段明确拒绝加载。
4. 版本/发布规则见 [41 — v2 版本模型](../notes/41-v2-versioning.md) 与 [发布 runbook](../04-operations/RELEASE_RUNBOOK.md)。
5. 新增顶层包组必须先更新本文清单（`internal/archtest` 的文档覆盖测试会阻止遗漏）。

## 2. Extension API 最小集合

插件作者通常只需要以下公共入口（均属于 Extension API）：

- 插件契约：`plugin.Manifest`、`plugin.Descriptor`、`plugin.Registry`、`plugin.HostConfig`/`plugin.Context`（含 `PluginName`）、`plugin.Factory`、`plugin.Bus`、`plugin.LogBuffer`（`plugin.NewLogBuffer`）、`plugin.Scope`、`plugin.Capability`、`plugin.VersionInfo`。
- 插件 DX 扩展 API（plugin DX）：类型化配置 `plugin.SchemaFor[T]`/`MustSchemaFor[T]`/`DecodeConfig[T]` 与 `(*plugin.Context).DecodeConfig[T]()`；类型化服务与依赖 `(*plugin.Context).RequireService[T]`/`OptionalService[T]`/`WatchDependency[T]`（包级同名函数保留为兼容包装）、`DependencyHandle[T]`、`ServiceInstance.As[T]`；资源作用域 `plugin.NewResources`/`Resources`/`ErrResourcesClosed`/`ErrResourcesActive`；命令辅助 `RegisterCommand`/`RegisterCommandWith`/`CommandOptions`；诊断 `Diagnostic`/`DiagnoseDescriptor`/`DiagnoseConfig`/`HasDiagnosticError`。
- 插件轻量核心：`plugin/core`（Manifest/ConfigSchema/标识校验/公开常量），供 manifest-only 工具与外部 host 使用。
- 插件测试：`plugin/plugintest`（`New`/`Environment`、假平台账号与服务、确定性事件注入、Outbox 断言、状态与依赖 fixture；面向 Native 插件，不导入 `internal/`，WASM 沙箱测试使用 `plugin/wasm/harness`）。
- Native 开发 Runner：`plugin/nativedev`（`NewSession`/`Session`、`ProcessEventSpec`/`Reload`/`StartWatcher`/`Close`、`EventSpec`/`Result`、`LoadProject`/`LoadPluginConfig`；临时独立 Go module Runner + 子进程，不动态加载 Go plugin，进程内可信而非沙箱）。
- CLI 交付校验：`remilia plugin validate`、`remilia plugin new/init --type native|wasm` 属于 distribution CLI 契约（参数/JSON 报告字段稳定；不属于 Go API）。
- 事件与效果：`event`（`Event`、`Segment`、`RawMessage`、`DedupKey` 生成）、`effect`（`Effect`、`Emitter`、`Outbox` 契约）。
- 状态：`state`（`Store`、`Scoped`、`TTLCAS`/`CondDelete` 可选扩展、`DedupStore`）。
- 消息管线与命令：`engine`（`Engine`、`Context`、`Matcher`、`Authorizer`）、`command`（`Definition`、`Argument`、`RawMessage`）、`middleware`。
- 定时/会话/调度：`scheduler`、`fsm`、`job`。
- 平台与传输抽象：`transport`（`Source`/`Codec`/`Sink`、`As[T]`、`ErrNotSupported`、能力与管理接口）。
- 身份/国际化/时间原语：`identity`、`i18n`、`clock`。
- AI 原语：`ai`（`Tool`、`RawMessage`、`ToolExecutorFunc`、`Registry`、`Provider`、`MCPClient`、`KnowledgeBase`）。
- 工作流表达式/规则（实验性）：`workflow` 当前为 **Experimental API**。

插件不需要、也不应导入 `internal/*`、`cmd/*`、`builtin/*`、具体后端实现（如 `state/sqlitestore`、`spool/wal`、`effect/fileoutbox`）来完成上述能力——这些由账号 Host 通过 `plugin.Context`/`plugin.Context.Services` 注入，或通过配置装配。Runtime / AccountManager / AccountRuntime 的职责边界与已批准窄依赖见 [v2 架构总览 §1.2](architecture.md)。

## 3. 包稳定性清单

下表覆盖 `go list ./...` 的所有顶层包组；`internal/archtest` 会验证每个新增顶层包组出现在本表。子包继承其顶层组的等级，除非该子包文档/注释显式声明其他等级。

| 包组 | 稳定性等级 | 说明 |
|---|---|---|
| `ai` | Extension API | AI Provider/Tool/Registry/MCP/知识库原语；`ai.RawMessage` 为公开别名 |
| `backup` | Public API | `.rbk` 归档创建/校验/恢复与 schema 兼容校验 |
| `builtin` | Internal API | 发行版内置插件；随 distribution 发布，不属于 framework 兼容承诺 |
| `cassette` | Experimental API | HTTP cassette 录制/回放，供 replay/确定性模式使用 |
| `chaos` | Internal API | 故障注入测试辅助包 |
| `clock` | Extension API | 可注入时间/随机/ID 原语 |
| `cmd` | Internal API | `remilia` 及配套 CLI 入口；命令行参数/输出属于发行版契约，非 Go API |
| `command` | Extension API | 命令定义、参数绑定、ToolSchema 与 `command.RawMessage` |
| `compat` | Internal API | golden fixtures 与兼容性测试辅助 |
| `connector` | Public API | 非平台入站连接器 SDK（Source/Codec/conformance）/webhook/poll |
| `control` | Public API | admin HTTP API / RBAC / 指标类型与客户端可复用 DTO |
| `delivery` | Public API | spool/transport 共享中立投递 wire 类型 |
| `dlq` | Public API | handler 失败 DLQ 持久化 |
| `doctor` | Public API | 启动前只读自检报告与检查接口 |
| `effect` | Extension API | 效果模型、幂等键、`Emitter`/`Outbox` 契约 |
| `egress` | Public API | 出站事件订阅、签名、重试、DLQ、Redis sink |
| `engine` | Extension API | 同步 COW 匹配/执行引擎与 `engine.Context` |
| `event` | Extension API | 不可变 wire 事件、`DedupKey`、`event.RawMessage` |
| `examples` | Internal API | 示例插件；可复制学习，但不承诺兼容 |
| `fsm` | Extension API | 多步会话状态机 |
| `i18n` | Extension API | locale bundle 与模板 |
| `identity` | Extension API | AccountRef/InstanceID 与 opt-in 跨平台身份图 |
| `integration` | Internal API | 跨模块集成测试包 |
| `interaction` | Public API | 交互按钮 token 与路由 |
| `internal` | Internal API | 内部实现（jsonx/logbuf/app/archtest 等），不可被外部模块导入 |
| `job` | Extension API | 后台作业（重试/退避/链式/历史） |
| `lease` | Public API | 分布式租约与 fencing epoch 契约及后端 |
| `media` | Public API | 内容寻址媒体缓存与上传/下载抽象 |
| `middleware` | Extension API | 通用中间件（Dedup/Cooldown/Timeout/Retry/CircuitBreaker） |
| `observability` | Public API | OpenTelemetry tracing、pprof/coredump 辅助 |
| `plugin` | Extension API | 插件 Manifest/Registry/Host/Context、Bus、LogBuffer、Leader/Fence 与工具 `plugin/plugintest`/`plugin/nativedev`/`plugin/scaffold` |
| `qos` | Public API | per-account 配额、公平调度与 GuardedSpool |
| `runtime` | Public API | 单账号 Runtime、AccountManager、drain/fencing 协调 |
| `scheduler` | Extension API | 持久化定时/cron 作业与所有权 fencing |
| `secret` | Public API | 密钥解析/脱敏/静态加密信封与旧备份迁移 |
| `spool` | Public API | 入口持久化队列接口；`spool/wal`、`spool/redisstream` 为后端实现 |
| `state` | Extension API | 通用状态 Store、Scoped、Fencing、Dedup/Sent、后端实现子包 |
| `tools` | Internal API | `archlint`/`pluginlint` 等仓库工具 |
| `transport` | Extension API | Source/Codec/Sink、能力声明与管理接口、平台适配器与 conformance |
| `workflow` | Experimental API | 声明式 workflow 引擎与规则；允许在 minor 中调整 |

## 4. 变更流程

1. 修改 Public/Extension API：PR 必须说明兼容性影响、保留的弃用窗口与迁移路径；破坏性变更只能进入 v3 规划。
2. 新增顶层包：更新本文清单并确保 `go test ./internal/archtest` 通过；若属于 Experimental，必须在包文档标注并记录原因。
3. 公开签名引用 `internal/` 类型视为缺陷；优先提供公开接口/别名（如 `plugin.LogBuffer`、`*RawMessage`）。
4. 稳定性争议以 [docs/v2/acceptance.md](acceptance.md)、[docs/v2/compatibility.md](compatibility.md) 与 #243 的发布门槛为准。

## 5. 相关文档

- [v2 架构总览](architecture.md)
- [v2 兼容性矩阵](compatibility.md)
- [v2 插件 Quick Start](plugin-quickstart.md)
- [v2 插件开发指南](plugin-development.md)
- [v2 插件 API 参考](plugin-api.md)
- [v2 插件类型化配置](plugin-config.md)
- [v2 插件服务与依赖](plugin-services.md)
- [v2 插件资源作用域](plugin-resources.md)
- [v2 插件测试指南](plugin-testing.md)
- [v2 插件命令注册辅助](plugin-commands.md)
- [v2 插件交付前校验](plugin-validation.md)
- [v2 插件 DX 审计与验收](plugin-dx-audit.md)
- [v2 预发布兼容性策略](pre-release-compatibility.md)
- [41 — v2 版本模型](../notes/41-v2-versioning.md)
