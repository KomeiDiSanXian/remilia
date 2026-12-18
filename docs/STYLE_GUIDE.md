# 文档写作与验收规范

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文定义 Remilia 文档的状态标记、写作规则和验收标准。所有新增或修改的文档都必须满足这里的检查项。

## 1. 文档状态

每个页面必须在标题下声明状态，三选一：

| 状态 | 含义 | 要求 |
|---|---|---|
| **当前** | 与 `master` 的代码一致 | 写明适用的 framework/distribution 版本和最后验证日期 |
| **计划中** | 功能尚未实现 | 写明对应 issue（如 `#186`）和当前可用的替代方案 |
| **历史（v1）** | 只描述 `v1-archived` | 顶部加历史 banner，放在导航的「v1 历史文档」分组 |

示例：

```markdown
> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）
```

```markdown
> **状态：计划中**（对应 #NNN；当前替代方案/已实现子集说明）
```

```markdown
> **状态：历史（v1）**。本文描述 `v1-archived`，不适用于 `master`/v2。
> v2 文档见 [文档首页](../README.md)。
```

## 2. 版本线

文档中必须区分三条版本线：

- **Framework**：`v2.x.y`，tag `v2.x.y`，只描述 Go module/API/语义。
- **Distribution**：`remilia-v2.x.y`，tag `remilia-v2.x.y`，描述 binary、内置插件、配置。
- **Plugin**：`plugin.Manifest.Version`，不占仓库 tag。

禁止把插件变更写成 framework minor 的理由；版本规则见 [41 — v2 版本模型](notes/41-v2-versioning.md)。

## 3. 准确性

- 命令、参数、配置键、端口、路径必须从当前仓库验证，不得凭记忆编写。
- 配置键必须出现在 `config.example.yaml` 或代码中；示例必须能通过 `--check`。
- 平台能力必须与 `transport/capabilities.go`、`transport/management.go` 和适配器实现对齐。
  生成的矩阵见 `docs/notes/44-capability-matrix.md`（`go run ./cmd/transport-matrix -check`
  校验漂移）；手工摘要须标注日期，并与生成矩阵一致。
- 不得把「计划中」的功能写成可用；计划中功能必须链接 issue，并说明当前替代方案。
- 历史文档中的 v1 代码路径不要伪装成当前路径；必要时链接 `v1-archived` 分支。

## 4. 链接与导航

- 使用相对链接；不要链接不存在的 `examples/` 等目录。
- 新增页面必须同时更新：
  - `mkdocs.yml` 的 `nav`
  - `docs/README.md` 的导航
  - 所在目录的 `README.md`（如有）
- 删除或移动页面时，必须修复所有入链；`mkdocs build --strict` 必须通过。
- 历史页面放在 `mkdocs.yml` 的「v1 历史文档」分组，不出现在「v2 当前文档」中。

## 5. 历史文档

- v1 设计笔记与用户指南有历史价值，**默认保留**，不直接删除。
- 顶部加历史 banner；banner 后的第一段说明 v2 的替代页面。
- 如果整篇已被 v2 页面取代，在 `docs/notes/README.md` 或目录索引中标记 `superseded by ...`。
- 只有确认无引用、无历史价值、内容重复时才删除，并在 PR 说明中列出删除理由。

## 6. 验收清单

每个文档 PR 必须逐项确认：

- [ ] 页面状态、适用版本、最后验证日期已写
- [ ] 命令可复制执行；配置示例能通过 `--check`
- [ ] 配置键/端口/路径与仓库一致
- [ ] 相对链接可解析；无死链
- [ ] `mkdocs build --strict` 通过
- [ ] `mkdocs.yml` 导航与 `docs/README.md` 已更新
- [ ] 计划中功能链接了 issue，并写了当前替代方案
- [ ] 历史页面有 banner，且不在「当前」分组
- [ ] 用户文档/设计笔记为中文；issue/PR/release notes 为英文

## 7. CI 与发布门禁

- `.github/workflows/docs.yml` 必须运行 `mkdocs build --strict`。
- 修改 `docs/**`、`mkdocs.yml`、`README.md` 的 PR 必须触发文档构建。
- 发布 `remilia-v2.x.y` 前，v2 文档必须通过本规范检查；文档缺口应作为发布说明中的已知限制。
- 发布流水线按 `docs/04-operations/RELEASE_RUNBOOK.md` 运行 release verification，并把 CI run、verification workflow 与证据 artifact 链接追加到 CHANGELOG 派生的 Release notes；CHANGELOG/Issue/PR 中记录的证据必须来自实际执行的检查。
- 自动化（CI/nightly/release workflow 脚本）只检查流程与证据完整性，不以正则判断文档/测试内容正确性；文档验收的最终 sign-off 由文档跟踪 issue 统一记录。

## 8. 页面模板

```markdown
# 页面标题

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：YYYY-MM-DD）

一句话说明这个页面解决什么问题。

## 前置条件

## 步骤 / 说明

## 验证

## 相关文档
```
