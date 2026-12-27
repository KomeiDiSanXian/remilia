# v2 插件开发体验（Plugin DX）审计与验收

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

Plugin DX 是 v2 发布前的关键目标（跟踪 issue #792，Milestone **M — Plugin Developer Experience**）。本文记录对现有插件开发链路的体验审计、每个发现对应的实现 issue/PR/测试证据，以及端到端 Plugin DX Acceptance Test 的验收结果。

## 1. 审计方法与结论

审计方法：从“创建插件 → 声明依赖/能力 → 读写配置 → 注册事件/命令 → 使用服务/状态 → 测试 → 本地调试 → 构建/校验 → 交付/运行/Reload”逐步走查，记录需要阅读源码、手动装配、依赖内部 API 或缺少自动化验证的步骤。

结论：Remilia v2 已有 Manifest/Descriptor、Host/Registry、Scope、Capability、ConfigSchema、Dependencies、Bus/Services、Reload/generation、Builtin/Native/WASM、签名/lockfile/PkgMgr 等基础设施；主要缺口不是“功能不足”，而是：
1. Native Go 插件缺少可离线创建/测试/校验/交付的完整工作流；
2. 配置 Schema 与 Go 配置结构重复，Services 访问无类型/无刷新语义；
3. 生命周期资源释放依赖手写协议；
4. 缺少公开的 Plugin Testing Kit；
5. 诊断/校验分散、错误不可操作；
6. 文档与验收示例没有把上述能力串成端到端闭环。

## 2. 体验审计映射

| 阶段 | 审计发现（#792） | 实现 issue | PR | 验证/测试 | 状态 |
|---|---|---|---|---|---|
| Create | `plugin new` 仅生成 WASM 项目；Native 需复制示例并手工装配 Host/Engine/Account | #797 | #806 | `plugin/scaffold/native_scaffold_test.go`、`cmd/remilia/plugin_dev_test.go`（生成项目离线 `GOWORK=off go test ./...`、pluginlint、gofmt、非法 `--type`、`init` 别名） | 已完成 |
| Configure | ConfigSchema 与 Go Config 结构双维护；builtin 使用 `pctx.Config[key].(T)` 类型断言 | #793 | #801 | `plugin/config_typed_test.go`（派生/标签/默认值/约束/secret 脱敏/与 ValidateConfig、Registry、Host Setup/Reload 接受拒绝一致） | 已完成 |
| Services | `pctx.Services["name"].(T)` 与手动订阅 `TopicPluginDependencyChanged` + `ResolveDep`，键/类型/scope/刷新语义隐式 | #794 | #802 | `plugin/services_typed_test.go`（Require/Optional/Watch 缺失/错类型/typed nil/未声明错误，Host 依赖 Reload/Disable/Enable，PluginName 全生命周期） | 已完成 |
| Lifecycle / Resources | Setup→Activate→Deactivate→Teardown 契约存在，但 goroutine/closer/cancel/回滚需手写，Reload 清理易错 | #795 | #803 | `plugin/resources_test.go`（standby 延后、Stop deadline/cancel、LIFO、错误聚合、幂等、并发、Host Reload/Disable 泄漏检查） | 已完成 |
| Test | 无公开 Native 测试工具；`examples/plugins/hello` 手工装配 Registry/Host/Engine/Emitter | #796 | #804 | `plugin/plugintest/plugintest_test.go`（假平台、事件注入、Outbox diff、State namespace、依赖/生命周期/Reload、race/并发/泄漏）；`examples/plugins/hello/hello_test.go` | 已完成 |
| Commands | 多事件命令注册在 builtin 中复制，缺少校验/稳定 ID 辅助 API | #798 | #805 | `plugin/commands_test.go`（校验表、多事件/回复/ID、选项与手写链一致、Host Disable/Enable/Reload、跨插件隔离、Setup 失败回滚） | 已完成 |
| Diagnose / Validate | 无交付前统一校验；错误缺 stage/reason/action；Native/WASM 能力边界不醒目 | #799 | #807 | `plugin/diagnose_test.go`、`cmd/remilia/plugin_validate_test.go`（WASM 各阶段失败/路径逃逸/secret 脱敏/信任签名/哈希漂移/吊销/无效签名；Native 导入边界/go test/取消/生成脚手架） | 已完成 |
| Deliver / Docs | Quick Start 需手工装配；生命周期/Reload 语义分散；无独立 module 端到端验收 | #800 | #808 | `cmd/remilia/plugin_dx_acceptance_test.go`、`examples/plugins/dx-acceptance`（独立 module、unit+plugintest+Distribution 嵌入/Reload、validate） | 已完成 |

对应的体验文档：

- [插件 Quick Start](plugin-quickstart.md)
- [插件类型化配置](plugin-config.md)
- [插件服务与依赖](plugin-services.md)
- [插件资源作用域](plugin-resources.md)
- [插件测试指南](plugin-testing.md)
- [命令注册辅助](plugin-commands.md)
- [交付前校验](plugin-validation.md)
- [插件开发指南](plugin-development.md) · [插件 API 参考](plugin-api.md) · [API 稳定性承诺](api-stability.md)

## 3. Plugin DX Acceptance Test

验收对象：**没有参与 Remilia 开发的 Go 开发者**，只根据文档与模板完成闭环。仓库中落地为独立 Go module 插件 `examples/plugins/dx-acceptance`（own `go.mod`、相对本地 replace、`GOWORK=off`，无 `internal/`/`cmd/` 导入）与根测试 `TestPluginDXAcceptanceIndependentModule800`。

| # | 验收步骤 | 落地 | 验证 | 结果 |
|---|---|---|---|---|
| 1 | 从模板创建新插件 | `remilia plugin new --type native` / `init` 别名，`plugin/scaffold` Native renderer | `TestNativeScaffoldGeneratedProjectAndOfflineTests797`、`TestRemiliaPluginNewNativeAndInitAlias797` | Pass |
| 2 | 声明一个必要依赖和一个 Capability | 验收插件 Manifest `Deps:["storage"]`、`OptionalDeps:["metrics"]`、`Capabilities:[config,state]` | `TestConfigAndManifestUnit`、`TestRequiredDependencyMissingFailsStart`、`TestPluginIntegrationWithPlugintest`（optional 缺失容忍） | Pass |
| 3 | 定义并读取插件配置 | 单一 `Config` 结构体 + `MustSchemaFor[Config]` + `DecodeConfig[Config]`（验收插件与模板） | `TestConfigAndManifestUnit`、`plugin/config_typed_test.go` | Pass |
| 4 | 订阅一个消息事件 | `plugin.RegisterCommand` 在 `group_message`/`private_message` 注册 `/dx` | `TestPluginIntegrationWithPlugintest`、`TestDistributionStyleEmbeddingAndReload` | Pass |
| 5 | 通过框架提供的接口发送回复 | handler `engine.Context.Reply` + `eng.Process(WithEmitter(...))`；Outbox 断言 | `TestPluginIntegrationWithPlugintest`、`TestDistributionStyleEmbeddingAndReload` | Pass |
| 6 | 使用 Plugin Testing Kit 完成单元与集成测试 | 验收插件 `plugin_test.go` 纯单元配置/Manifest 测试 + `plugintest.New/Install/Start/SendMessage/AssertReply/PluginState/ReloadConfig/Disable` | 独立 module `GOWORK=off GOPROXY=off go test -race ./...` | Pass |
| 7 | 验证 Manifest 和兼容性 | `remilia plugin validate --dir . --json`：Native 检查 plugin.yaml/依赖语法/导入边界/go test/签名 N/A | `TestPluginDXAcceptanceIndependentModule800`、`TestPluginValidateNativeProject799/generated_native_scaffold` | Pass |
| 8 | 在示例 Distribution 中运行插件 | `examples/plugins/dx-acceptance/distribution_test.go` 使用公共 `Registry`/`Host`/`Engine`/`State`/`Emitter` 嵌入并加载 `examples/config.yaml` 中的 `plugins.<name>` | `TestDistributionStyleEmbeddingAndReload` | Pass |
| 9 | 修改配置并完成一次受支持的 Reload | in-place `Reload` 重解码配置；Host `ReloadPluginConfig` 成功改回复、失败保留旧配置/旧实例，State 保留 | `TestDistributionStyleEmbeddingAndReload`、`TestPluginIntegrationWithPlugintest` | Pass |

最终验收结论：开发者不需要修改 Framework 源码、不需要访问 `internal/` 包、也不需要通过阅读 Host 实现来猜测行为；上述 9 步由自动化测试和独立 `go test ./...`、`remilia plugin validate` 验证。

## 4. 依赖与后续（不在本次范围）

- 已完成的前置基础：Runtime/核心架构边界审计（#778）、typed config（#793）、typed services（#794）、resources（#795）、plugintest（#796）、native scaffold（#797）、command helpers（#798）、validate/diagnostics（#799）。
- 明确推迟（v2 发布后）：Process Plugin Runtime、Native 动态安装、完整 SDK/IDE 插件、插件市场/自动分发、把 AI 拆成独立子系统或为统一接口抹平 Native/WASM 能力差异。
- 不把大型 `builtin/ai` 作为普通插件模板；它保留自身的子系统划分，DX 设计以普通插件为基准，再由 `examples/plugins/dx-acceptance` 验证真实独立 module 闭环。
