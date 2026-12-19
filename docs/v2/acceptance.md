# Issue / PR 验收与验证规范

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文是 Remilia v2 质量闭环的执行规范：Issue 是问题契约，PR 是实现证明，Test / Evidence 是行为证据，Milestone 是系统级验收。四层必须可追溯。测试分类（单元测试、组件契约测试、集成测试、系统与故障测试、性能与长期稳定性测试）、行为契约、确定性与测试有效性规则见 [v2 测试分类、行为契约与质量门禁规范](./testing.md)；建设背景与分阶段执行计划见 [Issue / PR / Milestone 完整验收体系建设执行方案](./issue_and_pr.md)；版本级门槛与跨 Issue 依赖以 [#243](https://github.com/KomeiDiSanXian/remilia/issues/243) 为准。

核心原则：**代码提交、PR 合并、CI 通过都不等于问题已解决，关闭是验收结果而不是开发进度。**

## 1. 四层职责

| 层级 | 核心职责 | 必须回答的问题 |
|---|---|---|
| Issue | 定义问题和修复范围 | 我们究竟要解决什么？ |
| PR | 证明实现符合要求 | 我们具体做了什么？ |
| Test / Evidence | 提供验证证据 | 如何证明问题已经解决？ |
| Milestone | 验证整体交付质量 | 整个版本是否达到交付条件？ |

## 2. Issue 规范

Issue 模板位于 `.github/ISSUE_TEMPLATE/`：

- Bug：Problem、Impact、Reproduction、Expected Behavior、Scope、Acceptance Criteria、Verification Plan、Additional Context。
- Feature：Problem / Motivation、Proposed Behavior、Scope、Acceptance Criteria、Compatibility、Dependencies、Verification Plan。

### 2.1 Acceptance Criteria 编写规则

每条验收标准必须满足：

1. **可观察**：能从系统行为中判断是否满足。
2. **可验证**：存在明确的测试或其他验证方式。
3. **有边界**：知道本次需要覆盖哪些情况。
4. **可追溯**：能关联到实现和测试。
5. **不含糊**：不能只用“优化”“完善”“修复”等不可直接验收的描述。

| 不推荐 | 推荐 |
|---|---|
| `- [ ] 完善 Outbox。` | `- [ ] 并发 Append 同一 Receipt 时只产生一条有效记录。` |
| `- [ ] 修复并发问题。` | `- [ ] Context 取消后，不会留下不可回收的任务状态。` |
| `- [ ] 提高系统稳定性。` | `- [ ] 超出容量限制时返回明确错误，不会静默丢弃合法数据。` |

Acceptance Criteria 必须针对具体问题填写，不能用通用 Checklist 代替。不适用项可以标记 N/A，但必须写明理由；不能通过静默省略来获得“完整”状态。

### 2.2 Verification Plan 与测试类别

每个 Issue 的 `## Verification Plan` 必须明确测试类别与覆盖范围，不能只写“添加测试”：

- 按适用性声明单元测试、组件契约测试、集成测试、系统与故障测试、性能与长期稳定性测试中哪些需要执行；不适用项写 `N/A — <reason>`。
- 对涉及状态变化的功能，说明正常、异常、边界、并发、取消、恢复、幂等行为中哪些适用、哪些不适用及理由。
- 列出具体测试名称或场景、验证命令，以及高风险模块所需的故障、恢复、Race 和有效性证据。
- 测试必须证明显式行为约束和不变量，而不仅是代码可以运行；确定性、隔离性和测试有效性要求见 [testing.md](./testing.md)。

### 2.3 Issue 状态与关闭规则

优先复用现有 GitHub Project 状态字段，不重复建字段：

| 状态 | 含义 |
|---|---|
| Open | 问题尚未解决或范围尚未确认 |
| In Progress | 正在实现 |
| Review | 实现完成，等待审查和验证 |
| Blocked | 依赖或外部条件阻塞 |
| Closed | 验收标准全部满足 |

`.github/workflows/stale.yml` 只对长期不活跃的 Issue 添加 `stale` 标记，**不会自动关闭 Issue**；关闭只能基于验收结果。

以下情况不允许关闭 Issue：

- 代码已提交或 PR 已合并，但验收标准没有完成。
- 只修复正常路径，异常路径仍未处理。
- 原始问题未解决，只是改变了表现。
- 通过缩小范围规避剩余工作。
- 没有说明某项验收条件不适用的原因。
- 依赖的关键 Issue 未完成，却声称整体链路已验收。

允许拆分 Issue，但必须：明确原 Issue 的已完成范围与剩余工作、建立关联 Issue、说明原 Issue 是否仍满足调整后的目标、确认拆分不会掩盖未解决的原始问题。

## 3. PR 规范

PR 模板位于 `.github/PULL_REQUEST_TEMPLATE.md`，必须包含 Description、Related Issues、Acceptance Criteria Verification、Regression Tests、Verification Evidence、Compatibility、Limitations、Documentation。

### 3.1 关联 Issue 与逐项验收

- 每个 PR 必须关联至少一个 Issue。
- 只有完成了某 Issue 的全部验收标准时才使用 `Fixes #N`；Issue 需要多个 PR 时使用 `Refs #N`，并在 Issue 中保留整体验收状态。
- Acceptance Criteria Verification 必须逐条映射：

| Criterion | Test Category / Scope | Implementation | Verification | Result |
|---|---|---|---|---|
| AC-1 | 单元 / 组件契约 / 集成… | 对应实现 | `TestXXX` | Pass |
| AC-2 | 系统与故障（或 N/A） | 对应实现 | Manual verification | N/A — 原因 |

- 每项 Acceptance Criteria 都必须有对应结果；无法验证的项目不能标记为 Pass；不适用项必须说明原因（`N/A — <reason>`）。
- 不允许省略未完成项目，也不允许把未完成项移到 Limitations 后仍然关闭原 Issue。

### 3.2 回归测试与验证证据

- Bug 修复必须包含能复现原问题的回归测试；确有不适合添加测试的情况，必须在 Regression Tests 中保留 `Exception: <reason>` 说明。
- Regression Tests 必须说明测试类别（单元、组件契约、集成、系统与故障、性能与长期稳定性）、行为矩阵覆盖（正常/异常/边界/并发/取消/恢复/幂等）和历史问题；高风险管理需说明哪种错误实现会导致测试失败，以及是否执行了变异/故障注入验证。
- Verification Evidence 必须如实填写实际运行的检查（`go test ./...`、`go test -race`、契约测试、集成测试、Redis/etcd 测试、故障注入、`go vet`、`golangci-lint`、pluginlint 等），不能勾选未运行的检查。现有全量 `-race` 门禁不得因耗时降级。涉及覆盖率时必须区分实际执行与跳过：未设置 `REDIS_URL` / `ETCD_ENDPOINTS` 或其他原因跳过的 Redis/etcd 测试不能表述为已通过；CI 通过 `scripts/check-test-quality.mjs --require-services` 校验服务测试未跳过，并生成包含高风险模块分区参考的覆盖率摘要。
- 仅测试存在或 CI 绿色不足以证明行为正确；高风险模块的可观察行为、异常/恢复路径、确定性和测试有效性证据必须可追溯。测试类别的执行频率与门禁要求见 [testing.md](./testing.md)。
- Compatibility 必须说明对 Public API、Config Schema、Event/Effect、State、Plugin、Platform Adapter、Existing Data 的影响。
- Limitations 必须披露未解决项、已知边界、延期内容和后续 Issue。PR 合并不自动代表 Issue 验收完成。

## 4. 风险驱动验证矩阵

验证强度必须与问题的实际影响范围和风险匹配，不要求每个 Issue 执行全部维度，但每个适用维度必须有明确验证结果，不适用项需说明原因。

### 4.1 通用验证维度

| 验证维度 | 主要目标 | 适用情况 |
|---|---|---|
| Happy Path | 正常行为正确 | 所有功能 |
| Error Path | 错误处理正确 | 所有涉及错误返回的功能 |
| Permission | 权限和授权正确 | 权限、安全、管理功能 |
| Concurrency | 并发状态正确 | 并发共享状态 |
| Cancellation | 取消后状态正确 | Context、任务和异步执行 |
| Persistence | 持久化语义正确 | State、Spool、Outbox |
| Recovery | 重启后能够恢复 | 持久化任务和运行时状态 |
| HA / Fencing | 多实例接管正确 | Lease、Runtime、Drain |
| Resource Exhaustion | 资源耗尽时行为正确 | 队列、缓存、Spool、连接池 |
| Compatibility | 不破坏已有行为 | API、协议、配置和平台适配 |

### 4.2 高风险模块专项矩阵

| 模块 | 必验重点 |
|---|---|
| State / Persistence | CAS 语义、并发读写、TTL 与过期、后端语义一致性（Memory / File / SQLite / Redis）、重启恢复、数据损坏与错误处理 |
| Spool / Outbox | 并发 Append、Receipt 去重、Delivery 完整性、重试与 Reclaim、进程崩溃、重启恢复、配额耗尽、死信处理、at-least-once 及重复窗口 |
| Lease / Runtime / HA | 正常获取与续约、Lease 过期、多实例竞争、旧持有者继续执行、Epoch fencing、Drain、Takeover、任务恢复、旧实例不能提交非法状态变更 |
| Plugin Host / Lifecycle | 正常/重复加载、Disable、Reload、加载失败、Reload 失败回滚、Matcher 与 Bus 订阅清理、资源释放、依赖失效、Scope 隔离 |
| Platform Adapter | 能力声明、Unsupported 行为、错误返回、消息转换、媒体能力、Cursor / ACK、重连、平台一致性 |
| AI / MCP / Knowledge Base | 工具授权、历史消息边界、敏感信息泄露、Context 注入隔离、多模态内容传递、Provider 行为差异、工具调用失败恢复、审计记录 |

特别注意：

- 不能因为 Memory 后端通过测试，就默认其他后端行为正确。
- Remilia 的 at-least-once 不能被误认为 exactly-once，必须明确允许重复的条件和范围。
- Lease 不能只测试获取成功，还必须测试旧持有者失效后的行为。
- 插件不能只验证正常加载，还必须验证加载失败时系统能否回到一致状态。
- 不能因为一个 Adapter 通过测试，就推断所有平台实现正确。
- AI 功能必须把安全与权限验证作为实际验收条件，不能只测试模型调用成功。

## 5. Milestone 验收

#243 是版本验收门槛和跨 Issue 依赖管理的核心。Milestone 只有同时满足以下条件才能关闭：

1. 计划范围内的必需 Issue 已完成。
2. 所有必需 Issue 均已满足自身 Acceptance Criteria。
3. 已关闭的 Bug 均有对应回归测试。
4. 相关依赖已完成或明确豁免。
5. 高风险路径已完成所需验证并关联证据。
6. 不存在未处理的阻断性 Bug。
7. 文档和版本信息已更新。
8. 发布和回滚要求已经验证。
9. 必要的运行验证和证据已经关联。

CI 全绿只是其中一项条件，不是 Milestone 的充分条件。跨模块依赖、阻塞关系、验收证据和延期决定记录在 #243 或相关 Tracking Issue 中；底层语义未验证时，不能用上层功能测试通过认定整条链路完成。

后续测试或生产运行发现原问题仍存在时：重新打开原 Issue 或建立明确关联的后续 Issue，记录此前验收遗漏的场景，补充回归测试，检查同模块是否存在类似问题，必要时重新评估相关 Milestone 的交付状态。

## 6. 自动化边界

- `.github/workflows/pr-governance.yml` 调用 `scripts/check-pr-governance.mjs` 进行轻量检查：PR 是否关联**开放** Issue、关联 Issue 是否包含 `## Scope` / Acceptance Criteria / `## Verification Plan`、模板必需章节是否存在、验收映射表是否填写结果、Bug 修复是否包含测试文件变更或 `Exception: <reason>`。
- 使用 `Fixes/Closes/Resolves #N` 时，关联 Issue 的验收复选框必须全部勾选；否则必须使用 `Refs #N` 保持 Issue 开放。高风险模块（state、spool/effect、lease/runtime、plugin、transport、AI）的 Go 变更必须勾选 `go test -race` 证据。
- 机器人 PR 及带 `auto-fix` / `dependencies` 标签的 PR 豁免检查。
- `.github/workflows/issue-closure.yml` 调用 `scripts/check-issue-closure.mjs` 在 Bug Issue 被关闭（`issues: [closed]`）时检查：Issue 必须有 Scope / Acceptance Criteria / Verification Plan、验收项全部勾选，且仓库测试文件引用该 Issue 编号或 Issue 命名的 `Test...` 函数（或 Issue 中保留显式 `Exception: <reason>`）。不合规的关闭会被自动 reopen 并留言说明缺失证据。
- 自动化可以检查模板字段、Issue 关联、验收映射和证据勾选等流程完整性，但不能用正则表达式或脚本判断测试是否真实验证了业务行为、是否覆盖异常/恢复路径、是否具有确定性或是否能抓住错误实现；这些由代码审查、专项验证和变异/故障注入证据负责。不得通过削弱断言、扩大超时或跳过测试使自动化变绿。
- `.github/workflows/ci.yml` 的覆盖率高风险分区摘要与 `--require-services` 服务测试跳过检查、`.github/workflows/nightly-tests.yml` 的 nightly 历史 artifact 汇总、`scripts/check-release-ci.mjs` 的 tagged-commit CI 门禁校验与 `release-verify.yml` 的 checklist/证据 manifest 均只检查流程与证据完整性（必需 job/checklist 项/artifact 文件/命令记录是否存在，服务测试是否被跳过），不解析测试源码或用正则判断测试断言是否正确；测试正确性仍由代码审查、专项验证和变异/故障注入证据负责。
- 本地运行脚本测试：`node --test scripts/pr-governance.test.mjs`、`node --test scripts/issue-closure.test.mjs`、`node --test scripts/test-quality.test.mjs`、`node --test scripts/benchmark-compare.test.mjs`、`node --test scripts/perf/parity.test.mjs`、`node --test scripts/release-evidence.test.mjs`、`node --test scripts/nightly.test.mjs`、`node --test scripts/workflow-gates.test.mjs`；发布前可用 `node scripts/check-release-evidence.mjs --manifest ... --require-ci` 校验本地证据 manifest。
- 自动化只能检查流程完整性，不能自动证明业务行为正确；不能把模板中存在 Checklist 视为验收完成。代码审查、人工复核证据和 Milestone 人工验收仍不可替代。

## 7. 相关文档

- [v2 测试分类、行为契约与质量门禁规范](./testing.md)
- [v2 变异与故障注入验证规范](./mutation-validation.md)
- [v2 发布 runbook](../04-operations/RELEASE_RUNBOOK.md)
- [Issue / PR / Milestone 完整验收体系建设执行方案](./issue_and_pr.md)
- [文档写作与验收规范](../STYLE_GUIDE.md)
- [版本模型](../notes/41-v2-versioning.md)
