# v2 测试分类、行为契约与质量门禁规范

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文定义 Remilia v2 的测试责任、测试分类、行为契约、确定性、隔离性、测试有效性验证、覆盖率约束和执行门禁。它与 [Issue / PR 验收与验证规范](./acceptance.md) 配套：Issue 定义问题与行为契约，PR 证明实现满足契约，测试提供可复核的行为证据，Milestone 按风险验收整体交付。

本文的目标不是让代码“跑过测试”，而是让测试能够证明实现满足设计约束。

## 1. 核心原则

1. 测试必须证明实现满足设计约束，而不仅仅证明代码能够运行。
2. 每个测试都必须能够回答：测试对象是什么、输入条件是什么、预期行为是什么、验证了什么不变量、哪种错误实现会导致测试失败。
3. 测试必须按类别和风险分级执行；单元测试、组件契约测试、集成测试、系统与故障测试、性能与长期稳定性测试不应全部塞进每次 PR，但现有的全量 `-race` 门禁不得因耗时被降级。
4. 状态变化功能必须按适用性验证正常、异常、边界、并发、取消、恢复和幂等行为；不适用项必须有明确理由。
5. 禁止通过削弱断言、扩大超时、跳过测试等方式掩盖真实问题。确实无法在当前环境复现时，记录原因、风险和后续处理方式。
6. 自动化只能检查流程完整性，不能用正则表达式或脚本判断测试是否真正正确；正确性由代码审查、测试有效性验证和专项证据负责。

## 2. 五类测试

| 类别 | 责任 | 典型内容 | 执行频率 | 门禁属性 |
|---|---|---|---|---|
| 单元测试（Unit Test） | 验证单个函数、组件、状态转换和边界条件 | Matcher 匹配结果、Event 路由、State CAS、Command 参数解析、AI Provider 请求序列化 | 每次 PR | 基础门禁 |
| 组件契约测试（Component Contract Test） | 验证模块遵守公开接口与架构约定 | State 后端语义一致、Transport 消息转换一致、Plugin Factory 生命周期、Outbox 持久化与重试语义 | 相关模块 PR 必须通过 | 基础门禁 |
| 集成测试（Integration Test） | 验证多个组件组合后的行为 | Transport→Spool→Dedup→ChatRunner、Plugin→Engine→Effect、Runtime/AccountManager→Lease→State、AI→Context→Provider→Tool | 相关模块 PR 必须通过 | 基础门禁 |
| 系统与故障测试（System and Fault Test） | 验证真实运行环境中的可靠性 | 进程突然退出、Redis 断开、网络分区、Lease 过期、插件热重载失败、多实例竞争 | 风险驱动；夜间/Release 专项 | 风险驱动门禁 |
| 性能与长期稳定性测试（Performance and Long-Term Stability Test） | 验证负载和持续运行下的约束 | 并发吞吐、延迟分布、内存增长、Goroutine 泄漏、队列积压与恢复 | 夜间/Release 专项 | 专项门禁 |

职责边界：

- 单元测试、组件契约测试和集成测试主要证明功能正确性。
- 系统与故障测试证明故障条件下的可靠性、恢复能力和隔离性。
- 性能与长期稳定性测试证明性能、资源使用和长期稳定性约束。
- 高风险模块（state/persistence、spool/outbox、lease/runtime/HA、plugin host/lifecycle、platform adapter、AI/MCP/KB）的专项验证矩阵以 [acceptance.md](./acceptance.md) 第 4 节为准。
- **多账号/多 Scope 插件 Runtime 集成门禁（#819）**：v2 发布前必须以集成测试证明插件在真实多账号、多 Scope 拓扑中工作，而不仅是单 Host 的 `plugin/plugintest`。门禁证据为 `integration/plugin_scope_runtime_test.go` 的 `TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819`：两账号经真实 `runtime.AccountManager`/`Runtime`（真实 WAL spool、file outbox、SQLite state、`runtime`/Host 生命周期、确定性虚拟时钟 Scheduler）运行 account Host，并通过生产等价 dispatcher 分发到共享 node/cluster Host；验证 per-account 命令/State/Effect 隔离、account→node→cluster 依赖解析与 node Reload 刷新、node/cluster 事件分发、required 依赖拒绝禁用、optional 依赖变更通知、配置重载有效/失败回滚、并发事件与 reload/disable、Shutdown 清理及 SQLite 状态重启续存。`plugin/plugintest` 仅覆盖 Level 1 单 Host/单账号；Level 3 Spool/Outbox/Lease/Fencing 故障与集群恢复仍由现有专项故障/夜间测试覆盖，不能用本集成测试替代。

> 对外文档、Issue 和 PR 中统一使用上述测试类别名称描述测试责任与证据，不使用内部编号简称。

## 3. 测试行为契约

每个测试都应显式或可追溯到以下五个问题：

| 问题 | 说明 |
|---|---|
| 测试对象 | 被测函数、组件、状态转换或组合链路 |
| 输入条件 | 初始状态、事件/请求、并发度、取消或故障注入条件 |
| 预期行为 | 可观察的输出、状态变化、错误类型或副作用 |
| 不变量 | 在所有路径下都必须成立的性质（例如同一 receipt 只有一条有效记录、旧 epoch 不能提交） |
| 能抓住的错误实现 | 删除关键检查、绕过并发控制、忽略错误或过早提交时，测试必须失败 |

Issue 的 Acceptance Criteria 必须能映射到具体测试或验证证据。测试命名应表达被验证的行为，例如 `TestLeaseStaleOwnerCannotRenewAfterTakeover`，而不是 `TestLease2`。

### 3.1 状态变化功能的行为矩阵

每个涉及状态变化的功能，至少应考虑下表；不适用项必须在 Issue / PR 中写明 `N/A — <reason>`：

| 类型 | 需要验证的行为 |
|---|---|
| 正常 | 输入正确时行为符合预期 |
| 异常 | 依赖失败、输入错误、权限不足或存储失败时行为正确 |
| 边界 | 空值、空切片、极限值、容量上限、TTL 边界 |
| 并发 | 多个调用同时操作时不丢更新、不重复、不死锁 |
| 取消 | Context 取消后不会留下不可回收的状态，错误可识别 |
| 恢复 | 重启或失败后能够按约定语义恢复 |
| 幂等 | 重复执行是否产生额外副作用；at-least-once 场景必须说明允许重复的窗口 |

不是所有功能都适用全部七项，但“不适用”本身必须有清晰理由，不能静默跳过。

## 4. 确定性与隔离性

### 4.1 确定性

PR 门禁中的测试禁止依赖不确定时间。推荐使用：

- Channel 同步。
- `sync.WaitGroup`。
- Context 取消。
- Fake Clock 或注入的 `now func() time.Time`。
- 显式 Barrier / Hook。
- 可控的收发信号或可观察事件序列。
- 标准库 `testing/synctest`（Go 1.27）：纯内存且所有同步原语都在 bubble 内的并发、超时、退避、重试测试优先使用 `synctest.Test` + 虚拟时钟 + `synctest.Wait()`；详见 §4.3。

禁止：

- 用 `time.Sleep` 猜测后台任务何时完成。
- 用 `time.Now()` / `time.Since()` 的紧阈值判断调度或性能；如确需验证超时，应使用可控时钟或明确的时间边界，并将其归入相应的测试类别（通常是系统与故障测试或性能与长期稳定性测试）。
- 依赖机器性能、CI 负载或调度时机，导致同一代码随机失败。
- 为了让测试通过而单纯放大超时或放宽断言。

已有计时敏感测试的治理按测试覆盖缺口 Issue 跟踪；新增和修改的测试必须满足本节要求。修复 flaky 测试时必须先证明确实覆盖了原始风险，不能只删除断言或跳过测试。

### 4.2 隔离性

- 测试不能依赖其他测试先运行，也不能依赖固定的执行顺序。
- 不允许共享可变的全局测试状态。
- 测试结束后必须通过 `t.Cleanup` 等方式释放 Goroutine、连接、文件、监听器和其他临时资源。
- 临时数据必须使用 `t.TempDir()` 或独立目录/独立命名空间。
- 并行测试不能污染其他测试的数据；对外部 Redis/etcd 等共享后端必须使用唯一前缀并在清理阶段删除自己的 key。
- `-shuffle=on` 是很好的基础，但不能替代资源隔离。
- 避免直接修改被测对象私有字段来模拟时序；优先使用注入时钟、依赖或测试 Hook。确需内部测试时，必须说明不会掩盖真实行为。

### 4.3 确定性测试基础设施与真实时间边界（#402）

- **唯一命名空间**：`internal/testutil.UniqueName(t, prefix)` 组合清洗后的测试名、进程 PID、进程内原子序号与 `crypto/rand.Text()`，不依赖 `time.Now().UnixNano()`；Redis/etcd/文件集成测试使用它并通过 `t.Cleanup` 删除自己的前缀。
- **可控时钟与 Hook**：`scheduler`（tick/after 注入）、`plugin`（host/leader 超时上下文与时钟/ticker）、`builtin/auditlog`/`messagelog`/`ratelimit`（retention/purge ticker 与触发信号）、`cmd/remilia`（reloader ticker/debounce、shutdown 上下文工厂）、`effect`/`effect/fileoutbox`（outbox 关闭/空闲/落盘 Hook）、`egress`（队列关闭信号、`HTTPConfig.Now`）、`qos`（`WithClock`/等待器注入）、`lease/redislease`（可选 `Config.WatchInterval` 与确定性过期）、`runtime`（ack 超时上下文、manager 时钟/ticker、drain/stop 阶段信号）、`spool/wal`（测试用容量限制 setter）、`transport/telegram`（until_date 编码时钟）均通过默认生产语义不变的注入点验证时序；租约过期接管测试通过撤销 key/lease 而不是等待 TTL。
- **负向并发断言**：`builtin/permission` 的 Grant/Revoke 持久化竞态测试通过包内 `persistGate` 信号量与 `testing/synctest` 的 `synctest.Wait()` 证明 Revoke 在 Grant 持久化期间阻塞，不使用负向 `time.Sleep`。
- **`testing/synctest` 迁移（#729）**：纯内存的并发/超时/退避/重试与负向并发断言统一优先使用 `synctest.Test`：bubble 内 `time.Now`/`Sleep`/`After`/`NewTimer`/`NewTicker` 与 `context.WithTimeout` 使用虚拟时钟，`synctest.Wait()` 等待所有 goroutine 持久阻塞，通道/hook 作为同步屏障。约束：`t.Run`/`t.Parallel`/`T.Deadline` 不能在 bubble 内调用（在叶子子测试回调内建立 bubble）；bubble 内注册的 `t.Cleanup` 在 bubble 返回前执行，需确保 `Stop`/`Close`/goroutine 在 bubble 内退出，阻塞 gate/release 通道需在成功与失败路径都通过 `defer`/`sync.Once` 释放；`leaktest.Check` 保留在 bubble 外层。`httptest.NewRecorder`/`httptest.NewRequest` 或自定义内存 `RoundTripper` 不是真实网络；而 `httptest.NewServer`/真实监听与 WebSocket、Redis/etcd/TCP、子进程与崩溃辅助、wazero `CallTimeout` 等可被外部事件解除阻塞的等待属于真实时间边界，保留在 synctest 外。临时目录上的普通文件 I/O 可在同步点均使用 bubble 内通道/hook/`synctest.Wait()` 且不依赖虚拟定时器打断阻塞 syscall 的前提下包入 bubble（如 `fileoutbox` WaitIdle 测试），worker/文件句柄必须在 bubble 内退出/关闭；阻塞型真实目录、故障注入文件系统等明确故障边界测试仍留在 bubble 外。迁移后审计保留的 `time.Sleep`/`time.After` 必须逐项归类为 bubble 内虚拟定时器、宽裕死锁保护或上述真实时间边界。
- **全局状态恢复**：OTel provider 与 propagator、标准库 `log` 输出/flags、环境变量、`cmd/remilia` 版本变量等都在 `t.Cleanup` 中恢复，测试不依赖进程全局可变状态。
- **明确保留的真实时间边界**（静态 grep 审计时逐项归类，禁止把短睡眠重新当作正确性判据）：
  - 系统与故障测试的子进程阻塞/崩溃模拟（如 `time.Sleep(time.Hour)` 停放子进程）、外部 Redis/etcd 服务断连/恢复、网络分区、`chaos` 信号 kill 等待与外部服务就绪轮询。
  - 等待异步组件完成的**条件轮询**（`waitFor`/`waitRuntimeCond` 等）只保留宽裕死锁保护（3–15 秒），断言条件本身基于可观察状态，不以轮询时长判定性能。
  - 明确的运行时硬超时边界：WASM guest 死循环由 wazero `CallTimeout` 终止、updater Windows 重启脚本的子进程保活 sleep、故障测试子进程驻留；测试只验证错误分类与恢复结果，不断言耗时。
  - `egress` 签名新鲜度测试通过 `HTTPConfig.Now` 注入固定时间，`VerifySignature` 边界测试使用固定时间，不读取墙上时钟作为夹具。

- **可注入运行时原语与确定性回放（#441）**：`clock` 包提供 `Clock`/`Random`/`IDGenerator`/`Source` 接口、真实默认实现 `clock.Real()` 以及可复现实现 `clock.Deterministic(seed)`、`*clock.Virtual`（支持并发定时器、边界触发、取消/Stop 与 ticker 合并）。`engine`（`SetPrimitives`/`SetClock` 与 `engine.Context`）、`scheduler`（`WithPrimitives`/`WithTimeSource`/`RunDue`/`NextDue`）、`plugin.Host`/`plugin.Context`、`runtime.Config` 均接受注入；既有插件使用默认真实实现时行为不变。`remilia-replay -deterministic -seed ... -virtual-start ... -virtual-end ...` 使用虚拟时钟与归一化报告（`generated_at` 为虚拟时间，`duration_ms`/`latency_ms` 为 0，事件时间为 UTC），并在虚拟时间边界同步推进 `Scheduler.RunDue`；相同历史/seed/时区下规范化报告字节一致。外部 HTTP/MCP/AI Provider 调用通过 `cassette` 包按服务录制/回放（`remilia.cassette/v1`，请求指纹匹配、响应/请求大小上限、`fail`/`record`/`passthrough`/`fallback` miss 策略、敏感头/查询/JSON 字段与显式秘密脱敏）；确定性模式未配置 cassette 时安装 reject guard，阻断网络并把每次未录制调用列入报告 `nondeterminism`。`determinism`/`nondeterminism`/`scheduled_effects` 是附加报告字段，默认非确定性回放行为保持不变。

- **控制面只读/SSE/placement watch/TUI（#430）**：`control.Config.Now` 注入固定时钟、`control.Config` 可注入全部只读数据源/回调与有界 SSE 容量/心跳，`SSESubscriberBuffer`/broker 单元与慢订阅者测试不依赖真实网络等待；`runtime.ManagerConfig.PlacementWatch` 配合 `managerHooks`（时钟/可控 ticker）与可注入 lease `Watch` 后端验证阈值/hysteresis/cooldown/dry-run、租约归属变化、后端失败重连与取消；`runtime.AccountManager.ResumeAccount`/`DrainAll` 在真实 manager+lease 上验证状态转换与账号隔离；`cmd/remilia` 的 `runTopWithContext` 接受外部 context/输出 writer 验证 `--json` 确定性快照、只读 GET、缺失端点降级与实时循环取消，CLI HTTP 测试使用 `httptest` 与显式 header 断言。
- **持久化调度器与作业（#431）**：`scheduler`/`job` 的持久化契约测试通过 `WithState`/`WithOwnership`/`WithMissedPolicy`/`WithClock`/`WithPrimitives` 注入，覆盖 memory/file/sqlite/Redis（`REDIS_URL` 未设置时显式跳过）后端的状态/历史/取消恢复、损坏记录隔离、CAS atomic claim、epoch fencing 陈旧提交拒绝、missed skip/run-once/bounded-backfill、历史/作业/claim retention 与虚拟时钟 Stop 定时器释放；#532 追加 Remove/RemoveByPrefix 后同名重新注册/重启、显式取消一次性任务语义、非 owner 预准备激活、持久化失败回滚，以及 workflow 定时器 reload/disable-enable/优雅重启、Host 生命周期与 `job.Manager` Stop/Start/重启恢复测试；#685 追加声明式替换回滚按精确持久字节恢复旧记录（memory/file/sqlite/encrypted，Redis env-gated）、回滚不删除损坏记录且回滚自身失败显式上报；#688 追加 `Cron.Prev` 与 Next 链互逆（秒级/时区/DST/jitter）、>4096 大间隔 run-once/backfill/skip 最近触发选择与精确/截断计数、每作业策略覆盖及取消不推进；#689 追加执行前取消、claim CAS 失败、所有权丢失、RunNow 持久化失败与 finalize 持久化失败保持 pending/不推进/不误移除并可在故障恢复后重试；#703 追加声明式替换回滚按条目追踪本次实际写入归属（仅恢复/删除本次创建或覆盖的持久记录，create-CAS 冲突或 `applyPersistedLocked` 观测的 leader 记录逐字节保留；owner 写后外部更新与删除冲突保留外部字节并上报 `rollback incomplete`）、standby/owner 并发创建与更新竞态、双 Manager 共享 store 的确定性拦截、回滚路径 CAS/Get/Put/Delete/条件删除故障注入及 memory/file/sqlite（Redis env-gated）重开恢复测试；；#704 追加部分 backfill/multi-occurrence 中止（上下文取消、第二触发点 claim CAS 失败、所有权丢失与 claim 后丢失、recordOccurrence 失败、finalize 持久化失败）只释放未提交 claim、保留已完成 claim/历史/计数，重试仅执行原始规划中的未提交触发点或补做 finalize（sync/async、memory/file/sqlite，Redis env-gated）；`runtime.LeaseFence` 与 `AccountManager` 的多实例 failover 集成测试使用可控 lease/clock，不依赖真实 TTL 等待；`internal/app` 校验 `scheduler.jobs` 字段路径与 runtime/plugin/admin 接线；#892 追加 durable retention 仅回收终态记录且保留活跃作业与内存 `persistedRaw` 基线、job orphan 重注册唯一顺序与回滚、瞬时 List 错误重试、共享 Stop 完成屏障及 cron jitter 跨基础点最早触发/NextBase-Prev 一致性回归（memory/file/sqlite，Redis env-gated）。

CI 的 `Test` job 在 `Repeat deterministic timing tests (#402)` 步骤中以 `-count=20 -race -shuffle=on` 重复执行 scheduler、retention、reload、outbox、egress、limiter、runtime 与 Redis/etcd lease 的确定性计时测试集合。

## 5. 测试有效性验证

“测试存在”不等于“测试有效”。对高风险测试必须额外思考：如果故意引入错误实现，测试会失败吗？

例如，测试声称验证 Lease Fencing 时，应检查：

- 删除 Epoch 检查，测试是否失败？
- 允许旧持有者继续提交，测试是否失败？
- Lease 过期后仍允许旧节点写入，测试是否失败？

同样适用于：

| 模块 | 重点变异/错误实现 |
|---|---|
| State | 删除 CAS 比较、允许 TTL 缺失或 CAS 丢失 TTL、错误忽略 nil/empty 语义 |
| Spool / Outbox | 删除 Receipt 去重、跳过持久化先确认、忽略 Reclaim/重试限制 |
| Lease / Runtime / HA | 删除 Epoch fencing、旧 owner 可续约/释放、Drain 未等待在途任务 |
| Plugin Host | 加载失败不回滚、旧 Matcher/订阅未清理、Scope 泄漏 |
| Transport | 声明能力但 Encode 静默丢弃、Unsupported 返回普通 error、错误 receipt/去重 |
| AI / MCP / KB | 工具授权绕过、历史边界泄漏、敏感信息进入 Prompt/日志 |

要求：

- 不需要每个 PR 都运行 Mutation Testing。
- 高风险模块应在夜间、Release 前或专项审查中定期执行 Mutation Testing 或人工变异验证（故意引入错误、运行测试确认失败、恢复代码并记录证据）。
- 如果错误实现仍然能够通过测试，则该测试的证明能力不足，必须加强断言或补测。
- 变异验证证据记录在 Issue / PR 的验证证据中，写明变异点、红/绿结果和未覆盖风险。
- 已执行的高风险模块变异目录、初始红/绿证据、Exception 与重复执行方法见 [变异与故障注入验证规范](./mutation-validation.md)。

## 6. 执行频率与质量门禁

### 6.1 PR 必须通过的门禁

以下检查适用于每次 PR；现有全量 Race Test 必须保留：

| 检查 | 适用范围 | 要求 |
|---|---|---|
| `go fmt` / `go fix` | 全部 | 必须通过；PR 漂移由 `ci.yml` fmt job 硬失败，push 保留自动修复 PR |
| `go vet ./...` | 全部 | 必须通过 |
| `golangci-lint run ./...` | 全部 | 必须通过 |
| 单元测试 | 全部 | 必须通过 |
| `go test -race` | 全部 | 必须通过；不以耗时为理由降级 |
| 组件契约测试 | 相关模块 | 必须通过；Linux/Windows 均运行 transport conformance |
| 集成测试 | 相关模块 | 必须通过 |
| `go build ./...` / 支持平台构建 | 全部 | 必须通过；`Build` job 对 PR 与 push 均运行 |
| pluginlint | 插件/配置相关 | 必须通过；Linux Test 与 Windows job 均运行 |
| 覆盖率与服务测试证据 | 全部 | coverage profile 必须有效；配置 Redis/etcd services 时服务测试不得跳过 |

CI 门禁落地（`.github/workflows/ci.yml`）：

- **Linux 全量测试**：`Test` job 启动 Redis 7 与 etcd v3.5.20 service containers，通过 `scripts/run-go-test.mjs` 执行 `go test -count=1 -race -shuffle=on -p 4 -coverprofile=coverage.out -covermode=atomic -timeout 300s ./...`；随后 `scripts/check-test-quality.mjs --require-services` 校验覆盖率 profile 与测试证据，若 Redis/etcd 服务测试被跳过、测试结果含失败或无法解析事件则阻塞并列出跳过原因。该 job 还保留 pluginlint、版本检查、`go mod tidy` 检查和重复确定性测试（#333/#343/#402），上传 `linux-test-evidence` artifact。
- **Windows 矩阵**：`Test (Windows)` job 运行同一全量 `-race -shuffle=on -p 4` 测试集、pluginlint、transport conformance 与 #333 重复测试，并执行 Makefile Windows 构建与 `--version` 检查；失败时上传 `windows-test-logs`。Go 1.27 在 windows/amd64 支持 `-race`；GitHub Actions 的 Linux service containers 无法运行在 Windows runner 上，因此 Redis/etcd 集成测试在 Windows 上按约定跳过，由 Linux `Test` job 的 `--require-services` 保证真实执行。这是明确的矩阵例外（不是把跳过算作 Windows 通过）。
- **其他必需 job**：`go vet`、`golangci-lint`、`Adapter conformance`（含 capability matrix 漂移检查）、`Release config`（Node 脚本检查与单元测试）、`Governance scripts`（PR/Issue 治理脚本测试）、`Makefile build checks`、`Local docker build` 与 `Build`（PR 与 push 均运行 `go build ./...` 及跨平台交叉编译）。
- **格式门禁**：PR 的 `fmt` job 在 `go fmt`/`go fix` 产生差异时打印 diff 并退出 1；push 分支保留自动创建/更新 `auto/fmt-fix` PR 的修复流程。后续调整门禁必须保持或增强这些约束，不能静默删除或降级全量 `-race`。

### 6.2 夜间测试

夜间任务用于执行不适合每次 PR 都运行的风险驱动测试：

- 更大规模并发压力测试。
- Chaos / 故障注入。
- Redis / etcd 故障。
- 多节点竞争与接管。
- 长时间运行与 Soak 测试。
- Goroutine 泄漏检测。
- Fuzz Testing。
- 性能基准和历史趋势对比。

`nightly.yml` 只负责 nightly 快照构建，不等同于夜间测试；夜间测试由独立的 `.github/workflows/nightly-tests.yml` 每天 01:00 UTC（也支持 `workflow_dispatch`）运行：

- **suite**：配置 Redis/etcd services，执行全量 `-race -shuffle=on -p 4` + coverage，并通过 `--require-services` 校验服务测试未跳过。
- **fault**：重复执行 `./chaos/...`（`-count=5`）、#333 runtime trace 确定性重复（`-count=50`）与 #343 Redis outbox 公平调度重复（`-count=100`），保留测试 JSONL 与摘要。
- **fuzz**：运行 `go test -run '^Fuzz'` seed corpus，并由 `scripts/fuzz-smoke.mjs` 对发现的 Go 原生 Fuzz 目标执行短时 fuzz；若当前没有 Fuzz 目标则记录 `status=no-targets`，明确表示“尚未配置”而非通过。
- **benchmark**：执行规范化负载：`go test -run '^$' -bench . -benchmem -count=3 -benchtime=300ms -cpu=1 -p 1 -timeout 900s ./...`（隔离包执行、固定 CPU/时长/重复次数），保留原始 `benchmarks.txt`；`scripts/benchmark-summary.mjs` 生成 schema 2 `benchmark-summary.json`（含 package、完整 benchmark 名、commit、Go/OS/arch/CPU、benchtime/count、ns/op/B/op/allocs/op/MB/s 与每个 series 的 count/min/median/max，重名 benchmark 按 package 区分）。同时运行有界端到端负载 smoke（`go run ./cmd/remilia-bench --suite smoke --out nightly-artifacts/load-smoke.json`，覆盖单/多账号、高 chat 数、backlog/recovery、WAL/fileoutbox 持久化，Redis 场景在 `REDIS_URL` 未配置时显式记录 skipped）。job 通过 `scripts/benchmark-paired.mjs` 在同一 runner 的同一 job 内顺序运行旧版本 baseline commit（优先取最近成功 nightly 的 `nightly-benchmark-baseline` artifact 元数据 commit，不可获取时回退 `HEAD^`）与当前 HEAD 的规范化 benchmark workload，从而消除跨 runner CPU/环境差异；支持 `--order ab|ba|abba`（nightly 默认 `ab` 并可通过 workflow_dispatch 输入选择 `abba`，release 验证使用 `abba`）与 `--warmup`（每侧测量前先跑一次 `-benchtime=1x` 预热），并把实际执行顺序、每轮耗时与完成状态记录到 `paired-benchmark-status.json`；随后用 `scripts/benchmark-compare.mjs` 做噪声感知比较（默认 10% tolerance + baseline/current 最小-最大散布；标记 regression/improvement/noise/unchanged/incomparable/new/removed；环境元数据不一致时耗时类指标标记 incomparable 且不计入 regression/improvement，B/op、allocs/op 等分配类指标仍可比较；报告保留每项样本数、min/max、相对散布、range overlap、paired 协议（order/warmup/passes）并自动列出 regression/improvement 的原始样本），输出 `benchmark-comparison.json`/`.md` 并上传当前版本新 baseline；baseline commit 不可用时发布新基线而不做跨环境比较。比较策略为 advisory trend gate（不因共享 runner 单次噪声硬失败，可使用 `--fail-on-regression` 显式启用失败门禁）。`--allow-missing-baseline` 处理首次无基线运行。同一 job 在有 `v1-archived` ref 时运行有界 v1/v2 parity smoke（`scripts/perf/run-parity.mjs --subset command,permission --benchtime 100ms --count 1`，创建并清理临时 detached worktree，输出 `parity-report.json`/`parity-summary.md`，相对中位数变化超过 ±25% 的配对项列入“需人工复核的显著差异”仅作提示，以及显式 N/A 项；ref 不可用时写 `parity-status.txt` 而非伪装通过）。
- **report**：即使部分 job 失败也运行（`if: always()`），聚合各 job 状态、测试/覆盖/fuzz/benchmark（含 paired 协议/环境信息和 comparison warning/incomparable 计数）与 parity flagged 结果及失败频率基础数据，生成 `nightly-summary.json`。

所有 nightly artifact（suite/fault/fuzz/benchmark/summary）保留 90 天，记录历史失败频率、失败场景与性能趋势，并作为 Release 与 Milestone 验收证据的一部分。

### 6.3 Release 前测试

Release 前在 PR 门禁基础上额外执行（由 `release-framework.yml` / `release-distribution.yml` 在发布前调用 `release-verify.yml` 执行并记录证据）：

- 全量测试（`-race -shuffle=on` + coverage profile + service-skip 校验）。
- 支持平台构建（linux/amd64、linux/arm64、linux/arm、windows/amd64、darwin/amd64、darwin/arm64 的四个发布二进制）。
- State 后端契约测试（Memory / File / SQLite / Redis）。
- Transport Conformance 与 capability matrix 漂移检查。
- 持久化恢复测试与数据迁移测试（importer/replay/WAL/chaos）。
- 备份/恢复与版本兼容矩阵测试（`./backup/...`、`./state/migrate/...`、`./compat/...` 与 `./cmd/remilia` 的 backup/restore/migrate/plugin-scope 专项测试；使用 `-count=1 -race -shuffle=on` 并保留 `backup-restore-compat-summary.json` / `backup-restore-compat-cli-summary.json` 证据）。
- 关键链路 E2E。
- 高风险模块专项测试与测试有效性检查（有效性证据由 PR/Issue/Release 记录）。
- 性能回归检查（规范化 benchmark workload + `benchmark-summary.json` schema 2 元数据 + 下载最近 nightly baseline 的 `benchmark-compare.mjs` 相对中位数/噪声分类报告 `benchmark-comparison.json`/`.md`，并运行 `cmd/remilia-bench --suite smoke` 有界负载烟雾；Release 基线与证据 artifact 保留 90 天，详见 `docs/05-performance/README.md`）；`v1-archived` 可获取时还执行有界 v1/v2 parity smoke 并归档到 `release-artifacts/parity`（不可获取时显式记录跳过）。
- 发布与回滚验证（updater 与 importer 回滚路径测试）。

发布工作流先由 `scripts/check-release-ci.mjs` 校验被发布 tag 指向的提交存在成功的默认分支 push CI run 且全部必需 job 成功；publish 模式缺少/未完成即阻塞，dry-run 模式（合成 tag/API 不可用等）只告警并记录 `ci_verified=false`，不伪装成已验证。随后 `verify` job 在 Redis/etcd services 下执行上述清单，生成并校验 `release-evidence.json`（tag、commit、CI run URL、verification workflow URL、每个 checklist 项的 commands/artifacts/status），上传 `release-evidence-<tag>` artifact（保留 90 天）；发布步骤把 CI run、verification workflow 与证据 artifact 链接追加到 CHANGELOG 派生的 Release notes。脚本只检查流程/证据字段完整性，不判断测试断言是否正确。

不能只看 CI 是否绿色；还要检查本次 Release 实际变更范围是否都有对应验证证据。操作步骤见 [发布 runbook](../04-operations/RELEASE_RUNBOOK.md)。

### 6.4 覆盖率约束

不设定全仓库统一的 80%/90% 硬指标。覆盖率与测试证据按以下三个维度管理（实现见 `codecov.yml`、`scripts/check-test-quality.mjs` 与发布 runbook）：

1. **整体覆盖率（趋势、advisory）**：`codecov.yml` 的 `project` 状态使用 `target: auto`、`threshold: 3%` 且 `informational: true`，仅作趋势观察；CI 生成 `coverage-summary.json` artifact（含高风险模块分区行覆盖率参考）。不得用单一全仓百分比替代行为契约测试。
2. **变更代码覆盖率（patch、受控门禁）**：`codecov.yml` 的 `patch` 状态为 `informational: false`（`target: auto`、`threshold: 10%`）；仓库分支保护把 `codecov/patch` 设为 required 后即成为合并阻塞项（管理员需在 GitHub 分支保护中确认，工作流本身无法修改分支保护）。主仓库 push/同仓 PR 的 Codecov 上传使用 `fail_ci_if_error: true`，fork PR 无 secrets 时使用 tokenless 上传并保持 advisory。CI 同时由 `scripts/check-test-quality.mjs` 阻塞校验 coverage profile 存在且包含可执行语句。
3. **关键行为覆盖率（人工证据）**：每个高风险模块的架构不变量必须有明确的测试证明，不以行覆盖率代替。`coverage-summary.json` 仅提供 State / Spool/Outbox / Lease/Runtime / Plugin / Transport / AI 等分区行覆盖率参考；关键行为必须由 PR/Issue 中的组件契约、故障/恢复、并发/幂等证据和测试有效性验证证明。

典型关注点：

| 模块 | 更值得关注的行为覆盖 |
|---|---|
| State | CAS、TTL、并发、恢复 |
| Spool | 去重、重试、崩溃恢复 |
| Runtime | 串行化、隔离、Drain |
| Plugin | 生命周期、失败回滚 |
| Transport | 协议转换、错误、能力差异 |
| AI | Context 隔离、权限、工具执行 |

服务测试跳过处理：Linux CI 的 `Test`、nightly `suite` 与 release `verify` 在 Redis/etcd services 已配置时传入 `--require-services`；若相关测试被跳过（如 `REDIS_URL`/`ETCD_ENDPOINTS` 未设置或 Redis/etcd 不可用），校验失败并在日志中列出跳过项与原因。本地 `make coverage` 不传 `--require-services`，但仍会统计并报告跳过的服务测试；任何报告/Issue/PR 都不得把跳过表示为已通过。未配置状态也要显式记录（例如 nightly fuzz 的 `no-targets`）。

反对通过大量 Getter、过度 Mock 内部实现或只验证 Mock 调用来提高覆盖率。整体覆盖率数据可参考 `codecov.yml` 与 CI 上传结果，但不得用单一阈值替代行为契约测试。

## 7. Fuzz Testing

高风险解析与编解码入口应逐步引入 Go 原生 `testing.F`：

- Event / Effect wire 解析。
- 配置解析与校验。
- 序列化与反序列化。
- Command 参数解析。
- Transport 协议解析与消息转换。
- AI Provider 响应解析。
- Plugin Manifest / 配置校验。

规则：

- Fuzz 发现的有效失败用例必须固化到确定性回归测试或 seed corpus 中，不能只保留一次随机失败记录。
- seed corpus 随仓库提交，PR 中运行 seed 用例；扩展 fuzz 执行安排在夜间或专项任务。
- Fuzz 测试本身不得依赖本机性能或不确定时间。

当前执行入口（#403）：

- `make fuzz-seed` 或 `go test -count=1 -run '^Fuzz' ./...`：以确定性方式运行全部 `Fuzz*` 的 `f.Add` 种子与 `testdata/fuzz/<FuzzName>/` 回归语料，PR/push 门禁使用。
- `make fuzz-nightly FUZZ_TIME=15s` 或 `node scripts/run-fuzz.mjs`：逐包逐目标限时执行 `go test -fuzz=^FuzzX$ -fuzztime=...`，每个目标附带 Go test 超时与子进程硬截止时间；失败输入由 Go 写入对应包的 `testdata/fuzz/<FuzzName>/`。
- `.github/workflows/fuzz.yml`：PR/push 运行种子语料；夜间定时与手动触发按包矩阵运行扩展 fuzz，并在失败时上传日志与语料制品。

## 8. 测试代码规范

| 规则 | 约束 |
|---|---|
| 命名 | 使用明确的 `TestXxx`，表达被验证的行为 |
| 断言 | 必须验证实际结果、状态或错误，不允许只检查没有 Panic |
| 并发 | 验证并发语义时必须有确定性的同步机制，不能靠 sleep 碰运气 |
| 外部依赖 | 必须有明确的依赖配置和跳过原因，例如 `REDIS_URL` / `ETCD_ENDPOINTS` 未设置时跳过并说明 |
| 清理 | 使用 `t.Cleanup` 等方式释放资源，避免 Goroutine、连接、文件和监听器泄漏 |
| 隔离 | 不允许依赖测试执行顺序或共享可变全局状态 |
| 回归 | Bug 修复必须覆盖原始失败条件，并关联 Issue 编号或明确测试名 |
| Mock | 只 Mock 外部边界，不应过度 Mock 被测模块内部；优先验证真实组件语义 |
| Benchmark | 必须说明负载、并发度和测量对象，结果不得被当作正确性证明 |
| Fuzz | 发现的有效失败用例必须固化为回归测试 |
| 代码审查 | 高风险模块必须检查断言、负路径、并发、取消、恢复和测试有效性证据 |

禁止通过以下方式让门禁变绿：

- 删除或削弱关键断言。
- 无条件放大超时时间。
- 跳过测试而不说明原因、风险与后续处理。
- 将失败用例移出测试或只保留随机失败日志。
- 用 Mock 返回成功来替代对真实组件契约的验证。

## 9. 与 Issue / PR / Milestone 体系结合

### 9.1 Issue

每个 Issue 的 `## Verification Plan` 必须明确：

- 适用的测试类别：单元测试、组件契约测试、集成测试、系统与故障测试、性能与长期稳定性测试；不适用项写 `N/A — <reason>`。
- 测试覆盖范围与行为矩阵（正常 / 异常 / 边界 / 并发 / 取消 / 恢复 / 幂等）。
- 具体测试名称或场景及验证命令。
- 对高风险模块的故障、恢复和测试有效性证据要求。

模板已包含 `Test Categories and Coverage Scope`、`Behavior Matrix` 与 `Concrete Verification` 字段。Issue 的 Acceptance Criteria 必须可观察、可验证、有边界、可追溯且不含糊；验收标准不能只写“完善测试”“提高覆盖率”。

### 9.2 PR

- 每个 PR 必须关联 Issue；`Fixes #N` 只在关联 Issue 的全部验收项完成后使用，否则使用 `Refs #N` 保持 Issue 开放。
- Acceptance Criteria Verification 表必须逐条映射实现、测试类别/范围、验证方式和结果；未验证不能标 `Pass`，不适用必须写 `N/A — <reason>`。
- Regression Tests 必须说明测试类别、行为矩阵覆盖情况和验证的历史问题；Bug 修复必须提供能复现原问题的回归测试，或显式 `Exception: <reason>`。
- Verification Evidence 必须如实记录实际运行过的检查（仅勾选真正运行的项），高风险模块至少提供 `-race` 证据和适用的故障/恢复/有效性证据。
- PR 合并不等于 Issue 验收完成；未完成项不能移入 Limitations 后关闭原 Issue。

自动化边界：

- `.github/workflows/pr-governance.yml` 检查流程完整性（关联开放 Issue、模板章节、验收映射、Bug 回归测试、高风险 `-race` 勾选等）。
- `.github/workflows/issue-closure.yml` 检查 Bug 关闭时的契约、验收项勾选和测试引用关系。
- 测试是否真正覆盖异常/恢复路径、是否具有确定性、是否能抓住错误实现，由代码审查、专项验证和 Mutation/Fault 注入证据负责，不由正则表达式自动判定。

### 9.3 Milestone

Milestone 验收必须检查：

- 计划范围内必需 Issue 的验收标准全部满足。
- 已关闭 Bug 均有有效回归测试和证据。
- 高风险模块专项验证证据覆盖本次实际变更范围。
- 测试分类证据、夜间趋势与 Release 前专项测试已关联。
- 测试缺口或未覆盖场景有明确 Issue、风险评估和后续处理，不得用 CI 绿色掩盖。

详细验收门槛、Issue 状态和关闭规则见 [acceptance.md](./acceptance.md)；历史执行方案见 [issue_and_pr.md](./issue_and_pr.md)。

## 10. 当前基线说明

- 本地环境未设置 `REDIS_URL` / `ETCD_ENDPOINTS` 时，Redis/etcd 相关测试会按约定跳过；CI 通过服务容器运行这些集成测试。评估覆盖率时必须区分“测试跳过”和“没有测试”。
- 2026-12-18 的本地全量测试（不含 Redis/etcd 服务）语句覆盖率约为 71.5%，该数字只作为趋势参考，不是硬性门禁。
- PR/Windows/覆盖率高风险分区/夜间测试/release verification 门禁已接线（#405）；测试内容本身的剩余缺口（故障/恢复覆盖、计时敏感测试、Fuzz 目标、benchmark/soak、测试有效性验证固化等）仍按 Issue 模板登记并以 [#408](https://github.com/KomeiDiSanXian/remilia/issues/408) 跟踪，以 #243 作为版本验收关联入口。
- 2026-12-19 的本地负载/持久化/parity 复测结果与运行方式见
  [`docs/05-performance/V2_LOAD_PERSISTENCE_2026-12.md`](../05-performance/V2_LOAD_PERSISTENCE_2026-12.md)；
  其中 Redis 后端基准与 `cmd/remilia-bench` Redis 场景在本地未设置 `REDIS_URL`
  时显式跳过，不计为通过，由 CI services 执行。
- 新增或修改测试时，以本规范为准；发现失效或遗漏的验收证据时，应重新打开相关 Issue 或建立关联后续 Issue，并补充回归测试和专项证据。
