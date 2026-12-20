# 41 — v2 版本模型与发布线

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

Remilia 仓库有两条发布线，外加每个插件自己的版本。三者的变更理由不同，不能混用。

## 1. 三条版本线

| 版本线 | 版本/tag | 何时升级 |
|---|---|---|
| **Framework** | `v2.x.y` / `v2.x.y` | 公共 Go API、配置 schema、event/effect wire、state 语义变化 |
| **Distribution** | `remilia-v2.x.y` / `remilia-v2.x.y` | binary、内置插件、配置/wiring；**minor 跟随 framework minor，patch 独立** |
| **Plugin** | `plugin.Manifest.Version` | 插件行为/API 变化；不占仓库 tag |

规则：

- 插件-only 变更打 `remilia-v2.x.PATCH`，不推 framework minor。
- framework 变更先打 `v2.x.y`；distribution 发布必须 bundle 对应 minor。
- distribution tag 前检查：`git diff <framework-tag>..HEAD -- ':!builtin' ':!cmd'` 必须为空；否则先打 framework tag。
- `--version`、`/health`、`/metrics`、启动日志同时输出 `distribution_version` 和 `framework_version` — 已实现（#245），见[发布 runbook](../04-operations/RELEASE_RUNBOOK.md)。
- 破坏性变更需要 framework `v3` + distribution `remilia-v3.0.0`。

## 2. 为什么不是一套版本

v1 曾经把 `cmd/bot` 和 framework 放在同一套 `v1.x.y` tag 下。结果是：加一个插件也要升 minor，而 framework 本身没有变化。v2 把版本线拆开：

- framework 只对库消费者负责；
- distribution 对部署者负责，插件/配置变化只推 patch；
- 插件版本由 manifest 自己声明。

## 3. 预发布与发布通道

| 通道 | 示例 | 说明 |
|---|---|---|
| Framework beta | `v2.3.0-beta.1` | API 基本冻结，允许已知问题 |
| Framework RC | `v2.3.0-rc.1` | code freeze，只修 blocker |
| Distribution beta | `remilia-v2.3.0-beta.1` | 迁移预览 |
| Distribution RC | `remilia-v2.3.0-rc.1` | 只修 blocker；不更新 `latest` |
| Nightly | `remilia-v2.4.0-nightly.YYYYMMDD` | main 快照，不作为正式发布 |

`latest` / Docker `latest` 只跟随 distribution stable；RC 不得覆盖。流水线实现与操作步骤见
[发布 runbook](../04-operations/RELEASE_RUNBOOK.md)。

## 4. 兼容承诺

**预发布边界**：v2.0.0 尚未发布；beta/RC/nightly/dev 预发布数据格式不保证与 2.0 兼容，除非在
[v2 预发布兼容性策略](../v2/pre-release-compatibility.md) 中明确列为 v1 迁移兼容；预发布别名不建立弃用窗口。

v2.0 起正式版本在 v2.x 内：

- 插件 Go API 只增不改；破坏性变更必须 deprecate 一个 minor，再进 v3。
- 配置只加可选键且带默认值；新增必填键需要自动迁移或显式报错。
- event/effect wire 只加字段；state 迁移必须可回滚。
- admin API/CLI 只增不改；已发布废弃项保留至少一个 minor。

## 5. 与里程碑的关系

规划使用 **distribution 里程碑** `remilia v2.x.0`，每个里程碑描述里写 `Framework: v2.x.0`、插件集合和退出条件。

当前序列：

| Distribution | Framework | 主题 |
|---|---|---|
| `remilia v2.0.0` | `v2.0.0` | 迁移核心 |
| `remilia v2.1.0` | `v2.1.0` | v1 功能对齐 |
| `remilia v2.2.0` | `v2.2.0` | 平台完整 |
| `remilia v2.3.0` | `v2.3.0` | 运维与集成 |
| `remilia v2.4.0` | `v2.4.0` | 交互与身份 |
| `remilia v2.5.0` | `v2.5.0` | 管理面 |
| `remilia v2.6.0` | `v2.6.0` | AI 与知识库 |

验收闸门与依赖顺序见 #243；发布流水线实现见 #245。

## 6. 相关文档

- [v2 预发布兼容性策略](../v2/pre-release-compatibility.md)
- [v2 发布 runbook](../04-operations/RELEASE_RUNBOOK.md)
- [文档规范](../STYLE_GUIDE.md)
- [v1 → v2 迁移与灰度](../02-user-guides/V2_MIGRATION.md)
- [v2 运维与故障排查](../02-user-guides/V2_TROUBLESHOOTING.md)
