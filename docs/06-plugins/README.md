# 插件文档

> **状态：当前索引**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

## v2 当前文档

- [v2 插件 Quick Start](../v2/plugin-quickstart.md) — Native/WASM 插件创建、配置、测试、校验与运行
- [v2 插件开发指南](../v2/plugin-development.md) — 开发者 API 分类、Manifest/Descriptor/Host/Context/生命周期、ConfigSchema、Reload、资源所有权
- [v2 插件 API 参考](../v2/plugin-api.md) — 常用符号与接口（类型化配置/服务/资源/命令辅助/plugintest/诊断）
- [v2 插件类型化配置](../v2/plugin-config.md) · [服务与依赖](../v2/plugin-services.md) · [资源作用域](../v2/plugin-resources.md) · [命令注册辅助](../v2/plugin-commands.md) · [测试指南](../v2/plugin-testing.md) · [交付前校验](../v2/plugin-validation.md) · [DX 审计与验收](../v2/plugin-dx-audit.md)
- [WASM 运行时](WASM_RUNTIME.md) — wazero 沙箱、ABI、限制、生命周期、engine 事件桥接与 `external_plugins`
- [WASM 插件开发](wasm-plugin-development.md) — Go guest SDK、`remilia plugin new/dev/test/inspect` 脚手架与本地测试 harness、fixture 契约、ConfigSchema 扩展、Rust/C 最小示例与签名/校验工作流（#424/#425）
- [v2 命令系统](../v2/command-system.md) — Definition/Argument/Bind/Validated/Parse/OnDefinition/权限/帮助
- [v2 内置插件](../v2/builtin-plugins.md) — 当前 30 个 builtin 插件（命令/配置/源码链接）
- [插件供应链：lockfile、签名与信任策略](SUPPLY_CHAIN.md) — builtin 豁免、外部插件签名、密钥轮换与 CI 校验
- [插件包管理器与注册表 CLI](PACKAGE_MANAGER.md) — `remilia plugin` 安装/更新/回滚/验证、注册表 schema 1、事务恢复与审计（#427）

## v1 历史文档（不适用于 v2）

以下页面描述 `v1-archived` 的插件 API，仅用于迁移/历史参考：

- [v1 插件开发指南](PLUGIN_DEVELOPMENT_GUIDE.md)
- [v1 插件接口速查](PLUGIN_OPTIONAL_INTERFACES.md)
- [v1 插件增强能力](PLUGIN_ENHANCEMENTS_GUIDE.md)
- [v1 命令系统](COMMAND_SYSTEM.md)
- [v1 infra 工具包](INFRA_TOOLKIT.md)
- [v1 插件帮助系统](PLUGIN_HELP_SYSTEM.md)
- [v1 插件最佳实践](plugin-best-practices.md)
- [v1 内置插件指南](BUILTIN_PLUGINS.md)
- [v1 应用级插件](APP_PLUGINS.md)
- [v1 AI 插件](AI_PLUGIN.md) — v2 AI/MCP/知识库见 [AI 运维](../04-operations/AI.md)

## 相关

- [文档首页](../README.md)
- [v2 平台能力](../02-user-guides/PLATFORM_CAPABILITIES.md)
- [v2 内置插件清单](../v2/builtin-plugins.md)
