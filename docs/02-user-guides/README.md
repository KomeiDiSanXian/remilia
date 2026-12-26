# v2 用户指南

> **状态：当前索引**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

## 上手与迁移

- [v2 快速开始](../v2/getting-started.md) — 配置、启动、接入 OneBot
- [v1 → v2 迁移与灰度](V2_MIGRATION.md) — 单账号切换、回滚、HA、数据隔离
- [切换/回滚演练](V2_CUTOVER_DRILL.md) — 本地演练与真实账号证据清单

## 运维与配置

- [v2 启动前自检（doctor）](DOCTOR.md) — 配置/目录/后端/凭据/插件/时钟偏差
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md) — lease/spool/outbox/DLQ/doctor/health
- [v2 管理 API](API_SERVER.md) — admin/metrics 端点、只读视图与鉴权
- [v2 写 API 与 RBAC](WRITE_API.md) — 插件/FSM/任务/drain/config 写端点、幂等与审计、headless 决策
- [v2 配置热加载与日志配置](CONFIG_RELOAD.md) — 热加载子集、`logging.*`、`/healthz` 状态
- [v2 可观测性](OBSERVABILITY.md) — OpenTelemetry tracing、受保护 pprof 与 coredump
- [v2 平台能力](PLATFORM_CAPABILITIES.md) — `transport.Capabilities`、可选管理接口与生成矩阵
- [v2 配置快速参考](CONFIGURATION_QUICKREF.md) — `config.example.yaml` 的 v2 字段
- [v2 常见问题](../FAQ.md)

## 插件

- [v2 插件文档索引](../06-plugins/README.md) — 插件开发/API/命令/WASM/供应链
- [v2 内置插件](../v2/builtin-plugins.md) — 当前 30 个 builtin 插件
- [v2 插件开发指南](../v2/plugin-development.md) — Manifest/Descriptor/Host/ConfigSchema/生命周期
- [v2 命令系统](../v2/command-system.md) — Definition/Argument/Bind/Validated/权限/帮助

## v1 历史文档（不适用于 v2）

- [v1 快速开始](../01-getting-started/GETTING_STARTED.md)
- [v1 故障排查](../01-getting-started/TROUBLESHOOTING.md)
- [v1 最佳实践](BEST_PRACTICES.md)
- [v1 Matcher 链式调用](MATCHER_CHAINING_BEST_PRACTICES.md)
- [v1 FSM 指南](FSM_GUIDE.md)
- [v1 工厂函数](FACTORY_FUNCTIONS_GUIDE.md)
- [v1 错误处理](ERROR_HANDLING.md)
- [v1 ACL](access-control-list.md)
- [v1 验证码](verification-code-system.md)
- [v1 配置热更新](CONFIG_HOTRELOAD_QUICKREF.md)（v2 已由 [配置热加载](CONFIG_RELOAD.md) 取代，见 #179）
- [v1 链路追踪](tracing.md)（v2 已由 [可观测性](OBSERVABILITY.md) 取代，见 #233）

## 相关

- [文档首页](../README.md)
- [文档写作与验收规范](../STYLE_GUIDE.md)
- [v2 版本模型](../notes/41-v2-versioning.md)
- [v2 发布 runbook](../04-operations/RELEASE_RUNBOOK.md)
