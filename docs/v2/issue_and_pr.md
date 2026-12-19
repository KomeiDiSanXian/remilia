# Remilia Issue / PR / Milestone 完整验收体系建设执行方案

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

**文档类型：** 工程治理与仓库改造执行文档  
**适用范围：** Remilia `master`（V2）  
**目标：** 建立从问题提出到修复验收的完整质量闭环  
**核心原则：** 不以代码提交、PR 合并或 CI 通过作为问题解决的唯一依据。

> 现行规范：Issue / PR 验收执行规则见 [acceptance.md](./acceptance.md)；测试分类（单元测试、组件契约测试、集成测试、系统与故障测试、性能与长期稳定性测试）、行为契约、确定性/隔离性、测试有效性、覆盖率与质量门禁见 [testing.md](./testing.md)。本文保留体系背景与分阶段执行计划。

---

## 一、背景与问题定义

### 1.1 背景

Remilia V2 已经从原有的单体消息处理框架演进为具有独立 Runtime、持久化投递、HA、插件管理和多平台适配能力的系统。

随着架构复杂度提升，问题的修复不再只是修改某个函数或模块。

一个问题可能涉及：

- 多个模块之间的职责和状态转换。
- 并发执行与资源竞争。
- 持久化和进程重启恢复。
- 多实例接管与 Lease / Epoch fencing。
- 消息投递的幂等性和重复处理。
- 插件加载、卸载和失败回滚。
- 不同平台、后端之间的行为一致性。
- 安全、权限和敏感数据保护。

这些场景容易产生一种风险：开发者解决了问题的主要表现，却没有覆盖问题产生的全部条件。

最终出现：

1. 正常路径已经修复，但异常路径仍然存在问题。
2. 当前模块已经修复，但依赖模块仍然存在不一致。
3. 单元测试通过，但并发或重启后仍然失败。
4. 原问题得到缓解，但原本承诺的功能范围被缩小。
5. PR 合并后，Issue 被关闭，但没有足够证据证明问题已经解决。

本次改造就是为了解决这些问题。

### 1.2 当前仓库状态

目前仓库已有以下机制：

| 文件或 Issue | 当前作用 |
|---|---|
| `.github/ISSUE_TEMPLATE/bug_report.md` | Bug 报告 |
| `.github/ISSUE_TEMPLATE/feature_request.md` | 功能请求 |
| `.github/PULL_REQUEST_TEMPLATE.md` | PR 描述和基本检查 |
| `AGENTS.md` | 项目开发约定、测试和验收规则 |
| Issue #243 | Milestone 验收门槛、依赖关系、通用 DoD |

现有模板主要收集问题描述、复现步骤、预期行为、环境、修改说明和测试状态。

#243 已经定义了较完整的通用 Definition of Done，包括：

- Behavior
- Persistence
- HA
- Platform
- Migration
- Ops
- Security
- Tests
- Docs
- Rollback

目前的主要不足不是缺少所有质量要求，而是：

**缺少把通用质量要求转化为每个具体 Issue 的可验证验收标准，以及要求 PR 逐条证明这些标准已经完成的机制。**

因此，本次工作不是推翻现有体系，而是完善现有体系的执行闭环。

---

## 二、建设目标

建立四层相互关联的质量管理体系。

| 层级 | 核心职责 | 必须回答的问题 |
|---|---|---|
| Issue | 定义问题和修复范围 | 我们究竟要解决什么？ |
| PR | 证明实现符合要求 | 我们具体做了什么？ |
| Test / Evidence | 提供验证证据 | 如何证明问题已经解决？ |
| Milestone | 验证整体交付质量 | 整个版本是否达到交付条件？ |

四层之间必须能够追溯。

```text
                 Milestone
                     |
              系统级验收条件
                     |
                  Issue
                     |
             问题定义与验收标准
                     |
                    PR
                     |
              实现与验证映射
                     |
             Tests / Evidence
                     |
                验证结果
                     |
                Issue Close
                     |
             Milestone Acceptance
```

### 2.1 必须实现的目标

1. 每个 Issue 都有明确的问题范围。
2. 每个需要验收的 Issue 都有可观察、可验证的 Acceptance Criteria。
3. 每个 PR 都必须关联对应 Issue。
4. PR 必须逐条说明 Acceptance Criteria 的实现和验证情况。
5. Bug 修复必须有能够防止问题复发的回归测试。
6. 高风险模块必须验证适用的并发、异常、恢复和故障场景。
7. 未完成的工作不能通过缩小描述或关闭 Issue 掩盖。
8. Milestone 必须基于证据验收，而不只是根据 Issue 关闭数量判断。

### 2.2 非目标

本次建设不意味着：

- 所有 Issue 都必须进行完整的故障注入测试。
- 所有 PR 都必须运行所有后端的集成测试。
- 每个 Issue 都必须涉及 HA、迁移和安全验证。
- 为了满足模板而编写没有实际意义的测试。
- 用大量重复的 Checklist 替代工程判断。

所有验证要求必须与问题的实际影响范围和风险等级匹配。

---

## 三、第一层：Issue 规范

### 3.1 Issue 的职责

Issue 是问题契约。

它需要明确：

- 问题是什么。
- 影响哪些模块。
- 预期行为是什么。
- 本次修复的范围是什么。
- 哪些行为必须得到验证。
- 什么条件下才允许关闭。

Issue 不能只描述需要修改的代码或实现方案。

### 3.2 Bug Report 模板改造

修改：

`.github/ISSUE_TEMPLATE/bug_report.md`

建议采用以下结构：

#### Problem

描述实际问题，尽可能说明问题表现及其触发条件。

#### Impact

说明影响范围：

- 受影响的模块。
- 受影响的功能或用户。
- 是否影响数据完整性。
- 是否影响消息投递。
- 是否存在安全或权限风险。
- 是否影响已有兼容性。

#### Reproduction

提供复现条件和步骤。

如果无法稳定复现，应说明已观察到的条件和频率。

#### Expected Behavior

明确正确行为。

不能只写“应该正常工作”，必须尽可能描述可观察结果。

#### Scope

明确本次修复的范围：

- In Scope：本次必须解决的问题。
- Out of Scope：明确不在本次处理范围内的事项。
- Dependencies：依赖的其他模块或 Issue。

#### Acceptance Criteria

使用可验证的结果定义验收标准。

例如：

- [ ] 同一 Receipt 并发 Append 不产生重复记录。
- [ ] 合法 Delivery 不会因为并发处理而丢失。
- [ ] 进程重启后能够正确恢复未完成记录。
- [ ] 原有幂等语义保持不变。
- [ ] 添加能够复现原问题的回归测试。

Acceptance Criteria 必须根据具体问题填写，不能直接复制通用 Checklist 代替。

#### Verification Plan

说明如何验证：

- Unit Tests
- Integration Tests
- Race Tests
- Restart / Recovery Tests
- Chaos / Fault Injection
- Manual Verification

只填写适用项目，并说明必要的特殊验证方式。

#### Additional Context

日志、堆栈、性能数据、相关 Issue、设计文档等。

### 3.3 Feature Request 模板改造

修改：

`.github/ISSUE_TEMPLATE/feature_request.md`

建议采用以下结构：

#### Problem / Motivation

要解决什么实际问题？

#### Proposed Behavior

希望新增或改变什么行为？

#### Scope

明确：

- 本次包含的功能。
- 明确不包含的功能。
- 对现有 API、配置和行为的影响。

#### Acceptance Criteria

用可观察的结果定义完成条件。

例如：

- [ ] 新功能能够在指定配置下正常工作。
- [ ] 不影响已有功能。
- [ ] 无权限时拒绝执行。
- [ ] 不支持的能力有明确错误返回。
- [ ] 相关配置和文档已更新。

#### Compatibility

评估：

- Public API。
- Config Schema。
- Event / Effect Wire。
- State Semantics。
- Plugin API。
- Existing Data。

#### Dependencies

列出依赖的模块、Issue 和 Milestone。

#### Verification Plan

明确测试和验证方式。

### 3.4 Issue 验收标准的编写规则

Acceptance Criteria 必须满足：

1. **可观察**：能够从系统行为中判断是否满足。
2. **可验证**：存在明确的测试或其他验证方式。
3. **有边界**：知道本次需要覆盖哪些情况。
4. **可追溯**：可以关联到实现和测试。
5. **不含糊**：不能只使用“优化”“完善”“修复”等无法直接验收的描述。

不推荐：

- [ ] 完善 Outbox。
- [ ] 修复并发问题。
- [ ] 提高系统稳定性。

推荐：

- [ ] 并发 Append 同一 Receipt 时只产生一条有效记录。
- [ ] Context 取消后，不会留下不可回收的任务状态。
- [ ] 进程崩溃后，未完成任务可以按照既定语义恢复。
- [ ] 超出容量限制时能够返回明确错误，不会静默丢弃合法数据。

---

## 四、第二层：PR 规范

### 4.1 PR 的职责

PR 是实现证明。

它不能仅仅说明修改了哪些文件，还必须证明修改满足原 Issue 的验收标准。

修改：

`.github/PULL_REQUEST_TEMPLATE.md`

### 4.2 PR 必须包含的内容

#### Description

简要说明修改内容和设计思路。

必须关联对应 Issue。

#### Acceptance Criteria Verification

逐条映射 Issue 的验收标准。

建议使用以下结构：

| Criterion | Implementation | Verification | Result |
|---|---|---|---|
| AC-1 | 对应实现 | TestXXX | Pass |
| AC-2 | 对应实现 | TestYYY | Pass |
| AC-3 | 对应实现 | Integration Test | Pass |

要求：

- 每项 Acceptance Criteria 都必须有对应结果。
- 无法验证的项目不能标记为 Pass。
- 不适用的项目必须说明原因。
- 不允许通过省略未完成项目来获得完整验收状态。

#### Regression Tests

说明：

- 新增了哪些测试。
- 原有测试是否需要更新。
- 测试覆盖了哪些历史问题。
- 是否覆盖并发和异常情况。

Bug 修复必须包含能够复现原问题的回归测试，除非有明确且合理的例外说明。

#### Verification Evidence

根据修改范围填写：

- [ ] `go test ./...`
- [ ] `go test -race`（适用时）
- [ ] Integration Tests（适用时）
- [ ] Redis / etcd Tests（适用时）
- [ ] Chaos / Fault Injection（适用时）
- [ ] `go vet ./...`
- [ ] `golangci-lint run ./...`
- [ ] `go run ./tools/pluginlint ./builtin/... ./plugin`（插件相关修改）

必须如实填写结果，不能仅勾选未实际运行的检查。

#### Compatibility

说明是否影响：

- Public API。
- Config Schema。
- Event / Effect。
- State。
- Plugin。
- Platform Adapter。
- Existing Data。

#### Limitations

说明：

- 尚未解决的问题。
- 已知边界条件。
- 有意延期的内容。
- 需要单独建立的 Issue。

不得把尚未完成的原始验收项直接转移到 Limitations，然后仍然关闭原 Issue。

只有在经过明确的范围调整后，才可以将剩余工作拆分出去。

#### Documentation

说明是否需要更新：

- User Guide。
- Design Notes。
- Config Example。
- CHANGELOG。
- Migration Notes。
- Operations Runbook。

### 4.3 PR 与 Issue 的关系

必须遵循：

- 一个 PR 可以解决多个相关 Issue，但必须逐一说明。
- 一个 Issue 可以由多个 PR 完成，但必须保留整体验收状态。
- PR 合并不自动代表 Issue 验收完成。
- 如果一个 Issue 分成多个 PR，必须确认所有必需部分都已完成。
- 不能因为其中一个 PR 已经合并就关闭整个 Issue。

---

## 五、第三层：风险驱动的验证体系

Remilia 的模块特征决定了普通单元测试不足以覆盖全部风险。

因此需要引入风险驱动的测试矩阵。

### 5.1 通用验证维度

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

不要求每个 Issue 全部执行，但每个适用维度必须有明确验证结果。

### 5.2 Remilia 高风险模块专项矩阵

#### State / Persistence

重点验证：

- CAS 语义。
- 并发读写。
- TTL 和过期行为。
- 后端之间的语义一致性。
- 重启恢复。
- 数据损坏和错误处理。

适用后端：

- Memory
- File
- SQLite
- Redis

不能因为 Memory 后端通过测试，就默认其他后端行为正确。

#### Spool / Outbox

重点验证：

- 并发 Append。
- Receipt 去重。
- Delivery 完整性。
- 重试和 Reclaim。
- 进程崩溃。
- 重启恢复。
- 配额耗尽。
- 死信处理。
- 至少一次投递语义及其重复窗口。

特别注意：

Remilia 的 at-least-once 语义不能被误认为 exactly-once。

必须明确允许重复发生的条件和范围。

#### Lease / Runtime / HA

重点验证：

- 正常获取和续约。
- Lease 过期。
- 多实例竞争。
- 旧持有者继续执行。
- Epoch fencing。
- Drain。
- Takeover。
- 任务恢复。
- 旧实例不能继续提交不合法的状态变更。

不能只测试 Lease 获取成功，还必须测试旧持有者失效后的行为。

#### Plugin Host / Lifecycle

重点验证：

- 正常加载。
- 重复加载。
- Disable。
- Reload。
- 加载失败。
- Reload 失败后的回滚。
- Matcher 清理。
- Bus Subscription 清理。
- 资源释放。
- 插件依赖失效。
- Scope 隔离。

不能只验证插件能够加载，还必须验证插件无法正常加载时系统能否恢复到一致状态。

#### Platform Adapter

重点验证：

- 能力声明。
- Unsupported 行为。
- 错误返回。
- 消息转换。
- 媒体能力。
- Cursor / ACK。
- 重连。
- 平台一致性。

不能因为一个 Adapter 通过测试就推断所有平台实现正确。

#### AI / MCP / Knowledge Base

重点验证：

- 工具授权。
- 历史消息边界。
- 敏感信息泄露。
- Context 注入隔离。
- 多模态内容传递。
- Provider 之间的行为差异。
- 工具调用失败和恢复。
- 审计记录。

AI 相关功能必须将安全与权限验证作为实际验收条件，而不能只测试模型调用成功。

---

## 六、第四层：Milestone 验收机制

### 6.1 Milestone 的职责

Milestone 是系统级交付验收。

它不仅统计 Issue 完成数量，还必须证明整个版本满足预定目标。

现有 #243 继续作为版本验收门槛和跨 Issue 依赖管理的核心，不另建一套互相冲突的体系。

### 6.2 Milestone 关闭条件

一个 Milestone 只有满足以下条件才能关闭：

1. 计划范围内的必需 Issue 已完成。
2. 所有必需 Issue 均已满足自身 Acceptance Criteria。
3. 已关闭的 Bug 均有对应回归测试。
4. 相关依赖已经完成或明确豁免。
5. 高风险路径已完成所需验证。
6. 不存在未处理的阻断性 Bug。
7. 文档和版本信息已更新。
8. 发布和回滚要求已经验证。
9. 必要的运行验证和证据已经关联。

CI 全绿只是其中一项条件，不是 Milestone 的充分条件。

### 6.3 依赖关系

对于跨模块问题，应当在 #243 或相关 Tracking Issue 中记录：

- 上游依赖。
- 下游依赖。
- 阻塞关系。
- 验收证据。
- 延期决定。

例如：

```text
State CAS
    |
    v
Spool / Outbox
    |
    v
ChatRunner
    |
    v
Runtime / AccountManager
    |
    v
Drain / Takeover
    |
    v
Real-account Cutover
```

如果底层语义没有得到验证，就不能仅凭上层功能测试通过认定整个链路已经完成。

### 6.4 关闭后的处理

如果在后续测试或生产运行中发现原问题仍然存在：

- 重新打开原 Issue，或者建立明确关联的后续 Issue。
- 记录此前验收遗漏的场景。
- 补充回归测试。
- 检查相同模块是否存在类似问题。
- 必要时重新评估相关 Milestone 的交付状态。

不能只修复新的表现，而不追查此前验收为什么没有发现问题。

---

## 七、Issue 状态与关闭规则

建议明确以下状态语义：

| 状态 | 含义 |
|---|---|
| Open | 问题尚未解决或范围尚未确认 |
| In Progress | 正在实现 |
| Review | 实现完成，等待审查和验证 |
| Blocked | 依赖或外部条件阻塞 |
| Closed | 验收标准全部满足 |

如果 GitHub Project 当前已有状态字段，优先复用现有状态，不为了这套规则重复建立字段。

### 7.1 禁止的关闭方式

以下情况不允许直接关闭 Issue：

- 代码已经提交，但验收标准没有完成。
- PR 已合并，但没有完成必要测试。
- 只修复正常路径，异常路径仍然没有处理。
- 原始问题没有解决，只是改变了问题表现。
- 通过缩小修复范围规避剩余工作。
- 没有说明为什么某项验收条件不适用。
- 依赖的关键 Issue 尚未完成，却声称整体链路已经验收。

### 7.2 允许拆分 Issue 的条件

可以拆分，但必须：

1. 明确原 Issue 的已完成范围。
2. 明确剩余工作。
3. 建立关联 Issue。
4. 说明原 Issue 是否仍然满足其调整后的目标。
5. 确认拆分不会掩盖未解决的原始问题。

---

## 八、仓库改造执行计划

本次改造分为五个阶段。

### Phase 1：模板改造

目标：让新建 Issue 和 PR 从一开始就遵循新的验收规范。

任务：

- [ ] 重构 `.github/ISSUE_TEMPLATE/bug_report.md`。
- [ ] 重构 `.github/ISSUE_TEMPLATE/feature_request.md`。
- [ ] 重构 `.github/PULL_REQUEST_TEMPLATE.md`。
- [ ] 明确 Acceptance Criteria 的填写规则。
- [ ] 明确 PR 与 Acceptance Criteria 的逐项映射要求。
- [ ] 保留适用性判断，避免所有项目强制填写。

验收：

- 新 Bug Issue 能够明确问题范围和验收标准。
- 新 Feature Issue 能够明确预期行为和完成条件。
- 新 PR 能够证明每项验收标准的实现情况。

### Phase 2：开发规范改造

目标：使项目开发约定与模板一致。

修改 `AGENTS.md`：

- [ ] 增加 Issue Definition of Done。
- [ ] 增加 PR Definition of Done。
- [ ] 明确 Bug 必须具有回归测试。
- [ ] 明确验收标准必须逐项映射到验证证据。
- [ ] 明确不适用项目需要说明理由。
- [ ] 明确未完成事项不能通过 PR 合并或 Issue 关闭掩盖。
- [ ] 明确高风险模块需要专项验证。

同时检查：

- [ ] 是否存在与新规则冲突的旧约定。
- [ ] 是否有重复、矛盾或过于宽泛的规则。
- [ ] 是否需要在其他开发文档中同步说明。

### Phase 3：#243 验收机制完善

目标：将通用 DoD 和 Milestone 验收规则落实到实际执行。

- [ ] 补充 Issue 级 Acceptance Criteria 的要求。
- [ ] 补充 PR 验收证据要求。
- [ ] 明确 Milestone 关闭条件。
- [ ] 明确跨 Issue 依赖的验证要求。
- [ ] 明确 Bug 关闭与回归测试之间的关系。
- [ ] 明确延期和拆分 Issue 的规则。
- [ ] 将高风险模块专项验证纳入对应 Workstream。

注意：#243 已经包含较完整的通用 DoD，本阶段应以补充执行细节为主，不重复堆叠相同内容。

### Phase 4：现有 Issue 对账

目标：避免只让新 Issue 遵循新体系，而遗留问题仍然存在验收缺口。

优先级：

**P0：数据完整性和系统一致性**

- [ ] State / CAS。
- [ ] Spool / Outbox。
- [ ] Receipt 去重。
- [ ] Delivery 丢失风险。
- [ ] Lease / Epoch fencing。
- [ ] Runtime Drain / Takeover。
- [ ] 崩溃恢复。

**P1：生命周期与平台一致性**

- [ ] Plugin Host / Reload。
- [ ] Platform Adapter。
- [ ] Scheduler / Job。
- [ ] Event / Effect。
- [ ] 多后端语义一致性。

**P2：功能与安全**

- [ ] AI 工具授权。
- [ ] AI 历史记录与敏感信息。
- [ ] MCP / Knowledge Base。
- [ ] 管理 API。
- [ ] 可观测性和运维能力。

对每个现有 Open Issue：

- [ ] 检查是否有明确 Scope。
- [ ] 检查是否有 Acceptance Criteria。
- [ ] 检查是否有验证计划。
- [ ] 检查是否存在跨模块依赖。
- [ ] 检查是否需要专项故障场景矩阵。
- [ ] 检查是否已经有回归测试要求。

对已关闭的高风险 Bug：

- [ ] 检查是否存在关联回归测试。
- [ ] 检查测试是否真正复现原问题。
- [ ] 检查测试是否覆盖原始问题的触发条件。
- [ ] 检查是否存在遗漏的异常或并发场景。

如果发现历史 Issue 的验收证据不足，不应直接假设其修复无效，也不应仅凭关闭状态认为其已经完全验证。应当记录为待验证事项，并按风险决定是否补测、重新打开或建立专项审查 Issue。

### Phase 5：流程验证与正式启用

目标：通过实际 Issue 和 PR 验证规则是否可执行。

- [ ] 选择一个普通 Bug Issue 进行试运行。
- [ ] 选择一个高风险模块 Issue 进行试运行。
- [ ] 使用新 PR 模板提交对应修复。
- [ ] 检查验收标准与测试是否能够逐条对应。
- [ ] 检查是否存在过度填写或重复填写。
- [ ] 根据试运行结果调整模板。
- [ ] 正式启用新规则。

---

## 九、自动化与强制检查的边界

第一阶段以模板和开发规范为主，不建议立即开发复杂的自动验收系统。

但可以考虑逐步增加自动化。

### 第一阶段：人工验收

- Issue 模板引导。
- PR 模板映射。
- 代码审查检查。
- Milestone 人工验收。

### 第二阶段：轻量自动化

可以考虑：

- PR 必须关联 Issue。
- PR 描述必须包含验收映射章节。
- Bug PR 必须提供测试变更或明确例外说明。
- CI 检查必要的测试和静态分析。
- Milestone 关闭前检查未关闭的阻断性 Issue。

### 第三阶段：质量治理自动化

如果实际使用中确实有必要，再考虑：

- 自动检查 Issue 是否缺少 Acceptance Criteria。
- 自动检查 PR 是否遗漏验收项。
- 自动生成 Issue 到测试的追溯关系。
- 自动汇总 Milestone 的验证状态。
- 识别已关闭 Bug 缺少回归测试的情况。

注意：自动化可以检查流程完整性，但不能自动证明业务行为正确。

不能将模板中存在一个 Checklist 视为验收已经完成。

---

## 十、最终 Definition of Done

本次体系建设完成时，必须满足以下条件：

### Issue 层

- [ ] Bug 模板包含问题影响范围、Scope、Acceptance Criteria 和 Verification Plan。
- [ ] Feature 模板包含预期行为、Scope、Acceptance Criteria 和 Compatibility。
- [ ] 验收标准必须可观察、可验证。
- [ ] 允许按实际情况声明不适用项目。

### PR 层

- [ ] PR 模板包含验收标准逐项映射。
- [ ] PR 必须说明实现与验证证据。
- [ ] Bug 修复必须有回归测试或经过说明的例外。
- [ ] 未完成项目必须明确披露。
- [ ] PR 合并不自动意味着 Issue 完成。

### Test / Evidence 层

- [ ] 明确通用验证维度。
- [ ] 明确高风险模块的专项验证要求。
- [ ] 并发、持久化、HA、资源耗尽等场景按适用性验证。
- [ ] 测试结果能够追溯到对应 Acceptance Criteria。

### Milestone 层

- [ ] #243 包含完整的验收执行规则。
- [ ] Milestone 关闭条件明确。
- [ ] 依赖关系和验证证据可以追溯。
- [ ] 不允许仅凭 CI 通过或 Issue 关闭数量判断版本完成。

### 项目规范层

- [ ] `AGENTS.md` 与模板保持一致。
- [ ] 不存在互相矛盾的开发约定。
- [ ] 新规则经过真实 Issue / PR 试运行。

---

## 十一、设计原则总结

本体系最终遵循以下原则：

**1. Issue 是问题契约**

必须明确问题、范围和完成条件。

**2. PR 是实现证明**

必须说明每项验收标准是如何实现的。

**3. Test 是行为证据**

必须通过测试或其他可核验手段证明系统行为正确。

**4. Milestone 是系统级验收**

必须证明整个版本的交付目标已经实现。

**5. 关闭是验收结果，而不是开发进度**

代码完成、PR 合并、CI 通过都不能单独作为问题解决的充分依据。

**6. 按风险验证，不搞形式主义**

不同模块承担不同风险，验证强度必须与风险相匹配。

最终形成：

> 问题定义 → 范围确认 → 验收标准 → 实现 → 逐项验证 → 证据关联 → Issue 关闭 → Milestone 验收

这套机制的目标不是让每个 Issue 都变得复杂，而是让每个被关闭的 Issue 都有充分理由证明：它确实完成了自己承诺要解决的事情