# v2 架构总览

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的目标是「多账号 × 多实例」：每个账号有独立的运行时、spool、outbox 和 state；同一账号在任一时刻只由一个持有 lease 的节点消费。本文覆盖当前 `go list ./...` 中的主要包与事件/效果/运维路径；实现细节以源码为准。

## 1. 包地图

| 包 | 职责 |
|---|---|
| `identity` | `AccountRef`/`InstanceID` 标识；opt-in 租户级跨平台身份图（`User`/`Link`/`Graph`/`Hub`、一次性关联码、CAS link/unlink/bind/erase） |
| `event` | 不可变 wire 事件、`DedupKey`、`Seq`、Segment/Chat/User、命令文本提取 |
| `effect` | 效果模型、幂等键、`Emitter`、`Outbox`；`effect/fileoutbox` 与 `effect/redisoutbox`（重试、`sent:` 去重、DLQ） |
| `transport` | `Source`/`Codec`/`Sink`、`Capabilities`、management 接口、`ErrNotSupported`、`As[T]`；平台适配器 `onebot`/`telegram`/`milky`/`satori`/`discord`/`qq`/`wechat`/`terminal`/`webhook`/`mock`；`transport/conformance` 一致性套件 |
| `delivery` | spool 与 transport 共享的中立投递 wire 类型（`Delivery`/`Receipt`/`Pos`/`RawEvent`/`Cursor`）；`transport` 通过类型别名保持公共 API 兼容（#627） |
| `spool` | 入口持久化队列；`spool/wal`（组提交 + 历史归档 `Historian`）、`spool/redisstream`、`memory`；只依赖 `delivery`，配额错误通过后端中立 `spool.ErrQuotaExceeded`/`QuotaExceeded()` 分类（#626/#627） |
| `lease` | 账号租约与 fencing epoch；`memory`/`file`/`redis`/`etcd`/`k8s` 后端 |
| `state` | 通用状态 `Get/Put/CAS/Delete/List`、TTL、`Scoped`；`memory`/`filestore`/`sqlitestore`/`redisstore`、dedup/sent 辅助 |
| `runtime` | `Runtime`（账号运行时，按 ingress/dispatch/emit/drain 等职责拆分文件与窄端口：`DependencyStatus`/`MediaPreparer`/`QuotaClassifier`/`Lifecycle`/`PluginConfigReloader`）、`AccountManager`（reconcile/接管/lease/drain 编排/placement）、`ChatRunnerSet`（同 chat 串行 + interactive/bulk 调度）、健康与单一 owner drain 状态快照；不导入 `plugin` 或具体 `spool/wal`/`spool/redisstream`（#626/#627） |
| `engine` / `command` / `fsm` / `scheduler` / `job` / `middleware` / `i18n` | 同步 COW 匹配/执行引擎、命令定义与 `Argument`/`Bind`/`Validated`、多步会话（缓存/世代 CAS/墓碑）、定时与 cron、后台作业（重试/退避/链式/历史）、中间件（Dedup/Cooldown）、locale 模板与热重载 |
| `qos` | 每账号入口令牌桶/日配额、Redis outbox shard 的平滑加权轮询（SWRR）、interactive/bulk 分类与权重、`GuardedSpool`（使用 `delivery` 中立 wire 类型，不依赖 `transport`，#675）；可选 `WithState` 持久化 daily_used/token bucket/throttle 统计并用 lease epoch fencing（#630） |
| `media` | 内容寻址（sha256）媒体缓存：分片文件、LRU/TTL/上限/GC、AES-GCM 可选加密、上传缓存 `(platform, account, hash)`、`PrepareEffect` 与 `Uploader`/`Fetcher`/`Resolver`；所有 URL 下载统一委托 `transport.HTTPMediaDownload`（#628），上传缓存通过 `transport.MediaUploadCache` 注入端口解耦适配器 |
| `interaction` | 按钮回调 token 持久化注册表与 `Router`：绑定 chat/user/TTL、单次消费 CAS、去重、`AwaitChoice`/`ApplyTextChoice` |
| `egress` | 出站事件/效果订阅：版本化 `Envelope`、过滤、HMAC+timestamp 签名、重试与 JSONL DLQ；`egress/redis` 可选 Redis Stream sink |
| `connector` | 非平台入站连接器 SDK：`Source` 契约/错误分类/状态、`Codec` 包装、模板映射、`conformance` 一致性套件；`connector/webhook`（HMAC+timestamp 签名 webhook）与 `connector/poll`（RSS/Atom 条件轮询，ETag/Last-Modified、退避与持久游标） |
| `observability` | OpenTelemetry OTLP/HTTP tracing、span/属性辅助、受保护 pprof 与 coredump dump hook（Prometheus 仍由 `control` 暴露） |
| `doctor` | 启动前只读自检（11 项检查：config/data-dir/state/lease/spool/outbox/admin/platform-credentials/plugins/plugin-installations/clock-skew）与 JSON 报告 |
| `ai` | 框架级 AI 原语：`Provider`（echo/OpenAI/Anthropic 兼容）、`Tool`/`Registry`（权限检查与原子 `Replace`）、`MCPClient`（Streamable HTTP/旧版 SSE/stdio、分页、通知与重连）、`EmbeddingProvider`（none/fake/OpenAI 兼容）与 `VectorIndex`（in-state 版本化索引）、`KnowledgeBase`（state 确定性分块/嵌入/BM25+向量混合检索，默认无嵌入回退关键词） |
| `plugin/core` | 轻量 leaf 核心：`Manifest`/`Scope`/`Capability`/`ConfigSchema`/`ValidateConfig`/`Version`/`Dependency`/标识校验；不依赖 engine/fsm/scheduler/AI/state/lease，供 manifest-only 工具（pkgmgr/scaffold/pluginlint）使用（#627） |
| `plugin` | `Descriptor`/`Registry`/`Host`/`Context`、`Bus`、`Reload`、Leader/`LeaderFence`、依赖 generation/revision；通过兼容别名继续暴露 `plugin/core` 的公共类型 |
| `plugin/wasm` | wazero 沙箱运行时：JSON ABI（`alloc`/`handle`）、`remilia_host.host_log|host_now`、内存/超时/响应/模块大小限制、事件桥接、`external_plugins` |
| `plugin/trust` | 插件供应链：`plugin.lock`、manifest/artifact sha256、ed25519 签名、密钥撤销、`require_signature`、CI `pluginlint` 漂移校验 |
| `plugin/pkgmgr` | 插件包管理器：本地/HTTPS 注册表 schema 1、semver/通道解析、签名/校验和/归档安全、事务 journal 原子提交/恢复、有界回滚、离线 verify/list/outdated、审计与 SBOM（#427） |
| `control` | admin HTTP API：只读视图（accounts/leases/shards/connectors/health/ready/metrics/doctor/logs）+ RBAC 写端点（插件/FSM/job/drain/config reload/config write）、幂等、审计、pprof（owner） |
| `dlq` | handler 失败持久化死信日志（JSONL） |
| `chaos` | drain/接管等故障注入测试辅助 |
| `internal/app` | 配置解析/校验（严格字段）、默认值、插件 registry 校验、transport/runtime/control/egress/media/identity/doctor/replay wiring；`BuildRuntimeWithOptions` 使用 cleanup stack 保证部分构建失败逆序释放资源（#626）；node/cluster 持久化状态与 scope 前缀（`@node/<id>`、`@cluster`）校验/打开（#629）；`node.id` 严格规范校验（ASCII `[A-Za-z0-9._-]`、首尾字母数字、≤128、无 `..`）与无损 `@node/<id>` 映射（#700） |
| `internal/archtest` | 可执行的架构依赖检查：禁止 manifest/tooling 重依赖、runtime 窄导入、与 `tools/archlint` 共享 `internal/archlint` 的全模块顶层包组图/任意长度循环语义（#626/#627/#675） |
| `internal/archlint` | `tools/archlint` 与 `internal/archtest` 共享的包组映射、确定性 Tarjan SCC 循环检测与包级边证据（#675） |
| `internal/jsonx` / `internal/logbuf` / `internal/replay` / `internal/ttlmap` | JSON v2 封装、日志环形缓冲、离线回放报告/diff、TTL map |
| `cmd/remilia` | 发行版入口：`--check`、`doctor`、`drain`、`plugin`（安装/更新/回滚/移除/列表/过期/离线校验/恢复）、`--version`、服务启动与信号处理 |
| `cmd/remilia-dlq` / `cmd/remilia-import` / `cmd/remilia-replay` | DLQ 列表/重放、v1 数据导入、离线历史回放与基线 diff |
| `cmd/plugin-sign` / `cmd/transport-matrix` / `tools/pluginlint` | 插件签名/验签、能力矩阵生成与校验、插件 Manifest/状态/锁文件 lint |

## 1.1 依赖方向与架构约束（#626/#627）

- **leaf 核心**：`delivery`（投递 wire）、`event`、`identity`、`plugin/core`、`plugin/trust` 不依赖上层运行时/插件宿主。`plugin/pkgmgr`、`plugin/scaffold`、`tools/pluginlint` 只依赖 `plugin/core`/`plugin/trust` 等轻量包，不得传递依赖 `engine`/`fsm`/`scheduler`/`ai`/`state`/`lease`。
- **runtime 窄端口（#778 扩展守卫）**：`runtime` 不导入 `plugin`/`plugin/...`、具体后端（`effect/fileoutbox`、`effect/redisoutbox`、`spool/wal`、`spool/redisstream`、`state/filestore`、`state/sqlitestore`、`state/redisstore`、`state/encrypted`、`lease/filelease`、`lease/etcdlease`、`lease/k8slease`、`lease/redislease`、`media/cache`、`connector/...` 子包）或上层编排包（`internal/app`、`control`、`doctor`、`builtin/...`、`cmd/...`、`tools/...`）；依赖快照为自有 `runtime.DependencyStatus`，配额分类通过 `Config.QuotaClassifier` 默认 `spool.IsQuotaExceeded`；媒体预处理通过 `Config.MediaPreparer` 注入。`internal/archtest` 的 `runtimeImportViolations` 同时被实际依赖检查与 synthetic 守卫测试覆盖。drain 状态唯一所有者是 `Runtime.drainState`，对外只读不可变 `DrainSnapshot`；`AccountManager` 不保存第二份 drain phase/时间/错误。
- **组级无环**：`media` 只依赖 `transport`，transport 适配器通过 `transport.MediaUploadCache` 注入上传缓存（不再导入 concrete `media`）；`spool` 只依赖 `delivery` 与 `transport` 无关的语义类型（不再导入 `transport`），transport 适配器可依赖 `spool`；`qos.GuardedSpool` 直接使用 `delivery` 中立 wire 类型（`transport` 通过类型别名保持 API 兼容），使 `qos` 不依赖 `transport`，解除历史上的 `effect -> qos -> transport -> effect` 三组循环（#675）；`secret/backup` 不再导入 `state`，state 快照/恢复能力迁到 `backup` 包（`SnapshotState`/`RestoreState`）。
- **自动检查**：`internal/archtest` 在常规 `go test ./...` 中执行 `go list` 依赖检查，复用 `internal/archlint` 的全模块顶层包组图与任意长度 SCC 检测，与 `tools/archlint` 使用同一套分组/循环策略（不会分歧）；任何新增禁止边或顶层包组循环都会失败；`make test` / `make arch` / CI 自动覆盖。
- **node/cluster 状态归属**：账号状态前缀为 `<tenant>/<platform>/<account>/`；node 插件状态使用 `@node/<node-id>/`，cluster 插件状态使用 `@cluster/`（共享 state 后端），由 `cmd/remilia` 打开并校验。存在 node/cluster 插件时 `state.backend=memory` 或缺少 `state.dir` 的 file/sqlite 配置被 `--check`/启动/doctor 拒绝；cluster Host 的 durable scheduler 绑定 `plugin.LeaderFence`（leader lease epoch），失租即 fencing。node/cluster 状态不在账号备份范围内，`remilia backup create` 在 manifest excluded 中显式报告。`node.id` 在配置校验阶段严格校验（#700）：合法 ID 逐字映射 `@node/<node.id>`（安全 ID `node-a`/`node-1`/UUID 布局不变），非法/空/碰撞风险 ID 在打开状态前拒绝；省略 `node.id` 使用保留的确定性 `_auto-<主机名 hex>`，显式配置不可占用该前缀。
- **插件 AI 工具目录**：node/cluster Host 共享一个 `ai.ToolHub`，账号 Host 通过 `HostConfig.AIToolCatalogs` 聚合父目录并保持本地工具隔离；冲突确定性拒绝，生命周期移除仅清理本 owner（#631）。

## 1.2 Runtime / AccountManager / AccountRuntime 职责边界（#778 审计）

本节是 v2 发布前的职责边界审计结论；`internal/archtest` 的 `runtimeImportViolations` 守卫实际检查依赖，避免文档与代码漂移。

| 能力 | 所有者 | Runtime 的职责 | 不负责方 / 协作方式 |
|---|---|---|---|
| 单账号运行实例 / 生命周期 | `runtime.Runtime`（AccountRuntime） | 独立 `Prepare → Start → Drain → Stop`；ingress/dispatch/chat/emit/commit/outbox 协作；持有 `LeaseFence` 视图 | `AccountManager` 不直接操作 spool/outbox/plugin host 内部；通过 `Prepare/Start/Drain/Stop` 驱动 Runtime |
| 账号注册、期望集合、接管编排 | `runtime.AccountManager` | 由 `NewRuntime` 工厂创建 Runtime；Manager 调 `Prepare/Start` 并传入 lease owner/epoch | Manager 拥有 `entries`/`prepared`/`drained`/placement/drain 结果快照；不实现 handler/事件处理/消息发送/状态存储 |
| 租约与 fencing | `lease.Assigner/Lease` + `runtime.LeaseFence` | 拿 lease 后 Activate；失租/self-fence 立即撤销 effects/state 写权限 | Manager 负责 Acquire/Renew/Release 与失败 self-fence；Runtime 不直接调用 lease backend 包 |
| 事件持久化与消费进度 | `spool.Spool`（WAL/Redis 等由 `internal/app` 注入） | 通过窄接口 Append/Replay/Commit/Stats 使用；不导入具体后端 | `internal/app` 负责选择/构建/包装（Quota/DrainGate）；`runtime` 禁止导入 `spool/wal`/`spool/redisstream` |
| 副作用持久化/发送/重试 | `effect.Outbox`（file/Redis 由 `internal/app` 注入） | `Emit` 选择 `Outbox.Enqueue` 或 `Outbox == nil` 时 `Codec.Encode + Sink.Send` 退化路径；维护 effectsReady/所有权门禁 | Outbox 实现负责持久化/重试/去重/DLQ；Runtime 不导入 `effect/fileoutbox`/`effect/redisoutbox` |
| 传输适配器 | `transport.Source/Codec/Sink` 接口 | 连接/读取/ACK/Cursor、Codec 编解码、Sink 发送或注入 Outbox send 链 | 具体平台适配器由 `internal/app` 构建；Runtime 只依赖 `transport` 抽象 |
| 状态与去重 | `state.Store` / `state.DedupStore` / `effect.SentStore` | 通过 `state.Scoped`/`state.Fenced` 注入的窄接口使用；Dedup claim 通过 `Config.Dedup` | 具体后端（file/sqlite/Redis/encrypted）由 `internal/app` 构建；Runtime 不导入具体 state 后端 |
| 插件加载/实例/生命周期 | `plugin.Host`（由 `internal/app` 创建） | 通过 `runtime.Lifecycle` 窄接口 `Prepare/Activate/Stop` 与可选 `PluginConfigReloader`/`SchedulerJobsReloader` 协作；不导入 `plugin` 包 | 插件权限/依赖/Setup/Reload 由 `plugin.Host` 管理；Runtime 只提供单账号运行上下文 |
| 定时任务与持久化作业 | `scheduler` / `job`（经 `plugin.Host` 或外部注入） | 通过 `Lifecycle`/`SchedulerJobsReloader` 与 `LeaseFence`（`scheduler.Ownership`）协作 | 调度/恢复/claim/CAS 由 scheduler/job 实现；Runtime 不持有定时器或作业存储 |
| 控制面/运维观察 | `control` / `doctor` / `cmd/remilia` | 通过 `AccountManager`/`Runtime` 的只读快照（`Status`/`DrainSnapshot`/`Health`/`Stats`）与 admin 回调观察 | Runtime 不导入 `control`/`doctor`/`cmd`；编排与 HTTP/RBAC 不在 Runtime |

审计问题结论：

1. **Runtime 是否直接持有所有具体基础设施实现？** 否。`runtime.Config` 通过 `spool.Spool`、`effect.Outbox`、`transport.Source/Codec/Sink`、`state.DedupStore`、`effect.SentStore`/`Media`、`Lifecycle` 等接口/窄端口协作；`qos.Limiter`/`LeaseFence`/`clock.Source` 是共享策略/原语值，不是后端实现。具体 WAL/Redis/File/SQLite/Plugin Host 由 `internal/app` 构建注入；`archtest` 禁止 `runtime` 导入对应具体后端子包与 `plugin`。
2. **AccountManager 是否同时负责资源创建、运行协调和业务状态？** Manager 只负责账号期望集合、lease acquire/renew/release、placement 过滤、drain/takeover 编排、runtime 工厂调用与 status 快照聚合；不持有事件、spool 记录、outbox 效果、插件实例或业务状态；`Runtime.drainState` 是唯一 drain 状态所有者，Manager 只保存结果快照用于 admin/metrics。
3. **AccountRuntime 是否能独立管理自身生命周期？** 能。`runtime.New(Config{...})` 可直接使用，不依赖 `AccountManager`；`Prepare`（singleflight、无 IO 副作用）、`Start`（连接 source→outbox→Activate→replay→runSource）、`Drain`（停 intake→dispatch/chat→spool→outbox→fence/释放）、`Stop`（共享 singleflight、取消/等待并发 Start、资源恰好清理一次）在 `runtime/runtime_prepare_test.go`、`runtime/runtime_lifecycle`/`start_drain_race_637_test.go`/`stop_concurrency_571_test.go`/`drain_fault_test.go` 与 #764 回归测试覆盖。
4. **模块之间是否通过明确接口协作，而不是通过 Runtime 传递依赖？** 是。插件通过 `plugin.Context`/`Host` 直接获得 Engine/State/FSM/Scheduler/Egress 等能力；`internal/app` 负责 wiring；Control Plane 读取 Runtime/Manager 快照；Scheduler 通过 `Ownership` 接口/`LeaseFence` 协作；`internal/archtest` 检测顶层包组循环禁止反向/环形依赖（当前 allowlist 为空，`go test ./internal/archtest` 与 `tools/archlint` 共同执行）。
5. **是否存在循环依赖，或只有通过 Runtime 才能访问某项能力？** 无顶层包组循环（`TestNoCoreGroupCycles626627` / `archlint`）。插件/调度/状态/传输能力均有独立包与公开接口，Runtime 只是单账号协调者，不是能力唯一入口。

已批准窄依赖清单（新增依赖须更新本节与 `internal/archtest` 评审）：

- `runtime → connector`：仅用于 `ConnectorStatuses` 的 `connector.Stats` 只读状态投影（禁止导入 `connector/webhook` 等具体实现子包）。
- `runtime → qos`：interactive/bulk 分类、SWRR 与 `qos.Limiter` 策略端口。
- `runtime → scheduler`：`SchedulerJobsReloader` 配置类型与服务接口（不创建 scheduler/存储作业）。
- `runtime → engine`：事件处理引擎（单账号 handler 执行）。
- `runtime → media`：仅抽象 `media.Store`/`PrepareEffect` 端口（禁止 `media/cache` 具体实现子包）。
- `runtime → observability`：tracing span 辅助（无 exporter/控制面依赖）。

证据测试：`internal/archtest`（`TestRuntimeImportsAreNarrow626627778`、`TestRuntimeImportGuard778`、`TestNoCoreGroupCycles626627`）、`runtime` 独立生命周期/故障测试、`integration` 崩溃边界与 handoff 测试。

## 2. 事件路径

```text
平台适配器 Source.Recv
  │ Delivery（Receipt/Pos/Cursor/ReceivedAt）
  ▼
qos.Limiter（per_second / daily_quota；wait 或 reject）
  │
  ▼
Spool.Append（WAL/Redis Streams，durable；spool.append span）
  │ 成功后 Source.Ack / CursorCommitter.CommitCursor
  ▼
dispatchLoop ──▶ dispatchOne
  │ Codec.Decode → event.Event（补 Seq/DedupKey/TraceID）
  │ Dedup.Claim（receipt + epoch，fencing）
  │ 若 KindInteraction 且适配器实现 InteractionAcker：先执行平台 ACK（默认 2s 超时）
  │ qos.ClassOf（interactive/bulk）
  │ 非阻塞 SubmitClass 快速路径；满队列时进入 per-chat admission FIFO（#638）
  │ 事件成功交给 chat actor 后：egress PublishEvent（非阻塞）
  ▼
ChatRunnerSet（同 chat 严格串行；不同 chat 并行；interactive/bulk 加权队列与批量上限）
  │
  ▼
engine.Process（同步执行命中 handler/middleware/Authorizer/FSM/交互路由）
  │ handler: Context.Reply/Emit/EmitTo/EmitToTarget/Stream
  ▼
Runtime.Emit
  ├─ media.PrepareEffect（可选：本地媒体入缓存、补 MediaHash；失败仅上报）
  ├─ Markdown 纯文本投影；Epoch 注入；effect.emit span
  ├─ Outbox != nil ──▶ Outbox.Enqueue（file/Redis）
  └─ Outbox == nil ──▶ StreamFallback → Codec.Encode → Sink.Send
  │
  ▼
Outbox worker ──▶ Codec.Encode ──▶ Sink.Send（成功/重试/退避/DLQ；成功后可发布 egress effect）
  │
  ▼
handler 完成 → Spool.Commit(receipt)；handler 失败 → DLQ + 不提交（可重放）
```

- `Spool.Commit` 表示事件已处理、效果已进入 outbox（或已发送），不是“平台已收到”。
- 同 chat 串行由 `ChatRunnerSet` 保证；不同 chat 可并行。interactive/bulk 调度与 `dispatch_batch`/`max_batch` 限制避免慢消费者/大积压饿死其他 chat/shard。某个 chat 队列满时由 Runtime 的 per-chat admission waiter 等待空位，共享 dispatchLoop 与其他 chat 继续前进（#638，见 [QOS §4.4](../04-operations/QOS.md)）；`ChatRunnerSet.Pending`/`WaitIdle` 使用 O(1) 计数器而非扫描 active chat（#639）。
- 事件是 at-least-once：崩溃窗口可能重放；`DedupKey` 是最终去重依据。`Effect.DedupKey = Event.DedupKey + handlerID + ordinal`。
- 交互按钮：`interaction.Router` 按 token 校验会话/用户/TTL、CAS 单次消费并调用 handler；`builtin/interactions` 提供账号级 `KindInteraction` matcher；`OnInteraction`/`OnInteractionChoice` 注册回调，`AwaitChoice`/`ApplyTextChoice` 与 FSM 协作；平台 ACK 在 engine 之前执行。

## 3. QoS、媒体与出站订阅

- **QoS（#241）**：账号入口令牌桶/日配额在 `spool.Append` 前检查；`over_quota: wait` 阻塞反压、`reject` 返回 `qos.ErrQuotaExceeded`（HTTP 入口 503）。账号内部，Redis outbox shard 使用 SWRR 加权调度（`qos.weights`、`max_batch`、`shard_idle_ttl`），chat 队列按 interactive:bulk（默认 4:1，`dispatch_batch`）调度。相关指标：`remilia_v2_account_*`、outbox/spool 积压、queue age。
- **媒体缓存（#238/#432/#557/#583）**：`media.dir` 非空或 `media.backend: object` 时启用。对象按 sha256 存于 `<dir>/ab/cd/<hash>`（或共享对象记录），索引/上传缓存原子写入，LRU/TTL/容量/条目上限与后台 GC；静态加密以 `media.encryption` 多 key（`RMEDIAC2` key id 头）为正式格式；预发布 `encrypt_key`（`RMEDIAC1`）仅作为显式迁移输入，由 `remilia media rekey` 迁移旧 key/明文对象后移除，doctor/metrics 报告 `old_key_objects`。入站媒体经 `transport.MediaDownloader`（Discord/OneBot/Milky/QQ 官方/Telegram/Satori/企业微信）下载/解密后由 `media.InboundDownloader` 内容寻址缓存；`Runtime.Emit` 对发送效果调用 `media.PrepareEffect`，把本地媒体写入缓存并补 `MediaHash`，effect/outbox 只保存 hash/URL/路径，不写媒体字节。`media.Uploader` 复用 `(platform, account, hash)` 上传缓存；Satori/WeChat 适配器自动注入；缓存失败不阻断发送。
- **egress（#237）**：默认关闭；启用后 `PublishEvent` 在事件成功提交给 chat actor 后、`PublishEffect` 在平台发送成功后调用。每个订阅有独立有界队列（`queue_size`、`workers`、`drop_policy`），发布非阻塞 best-effort；投递按 `retry` 指数退避，失败/不可重试/关闭时写 JSONL DLQ（`dlq_dir`）或可选 Redis Stream；HMAC + timestamp 签名与 `secret_previous` 轮换；`Envelope` schema=1 并剥离平台扩展与媒体字节；egress 故障不影响 ingress/发送。

## 4. HA、租约与 drain/placement

- 每个账号一把 lease；key 形如 `account/{tenant}/{platform}/{account}`。
- `epoch` 随接管单调递增，注入 `Effect` 与 dedup claim；旧 owner 的续租失败后 self-fence，停止发送。Redis outbox 额外维护账号级持久 epoch 水位 key `{a:...}:ob:epoch`（无 TTL，只增不减），enqueue/requeue/claim/renew/finish/重试/dead-letter 均拒绝低于水位的旧 epoch，TURN 释放或 TTL 过期不会解除 fencing；旧 keyspace 首次 claim/enqueue 自动初始化水位。账号共享状态经 `state.Fenced` 绑定同一 `LeaseFence` 与 dispatch epoch：自围栏/失租后 `Put/CAS/CASWithTTL/Delete/DeleteIf` 返回 `state.ErrNotOwned`，旧 dispatch epoch 在新 epoch 下也不能写入（#731）。
- `AccountManager` 负责续租、reconcile、接管、placement 过滤与 drain；`Runtime` 只在持有 lease 时 Activate。`plugin.NewLeader` 与 `runtime.NewAccountManager` 使用同一租约时序不变量：生效后 `TTL > 0`、`0 < RenewInterval < TTL`、`RetryInterval > 0`；零值按文档取默认（TTL 30s、Renew TTL/3、Retry 2s，极小 TTL 默认续约取 1ns 下限后仍需小于 TTL），负值/`RenewInterval >= TTL` 在构造时拒绝，避免租约在续约前过期造成 split leadership（#680）。
- 计划内 handover 先 drain：停 intake → 排空 dispatch/chat → 等待 spool pending 归零 → 等待 outbox idle → 带 `lease.Reason="drained"` 立即 Release（不 wait TTL）→ 停止资源；接任者下一次 Acquire 递增 epoch。crash takeover 仍是 `lease.ttl + reconcile`。放置策略 `placement.*`（node_labels/capacity/accounts/affinity/anti_affinity）在启动/接管前过滤账号。
- 多节点必须使用严格 lease（etcd/k8s）+ Redis spool/outbox；`mode: node` 使用 Redis lease 需显式 `allow_unsafe_redis` 并接受 failover 窗口风险。`--check`/启动/doctor 默认拒绝 `mode: node` + file outbox（`ha.outbox.allow_unsafe_file` 显式 unsafe opt-in 才放行并告警），并拒绝规范化后的重复监听地址以及重叠/嵌套的 per-account `spool_dir`/`outbox_dir`/`state_dir`（`ha.allow_unsafe_shared_dirs` 显式 unsafe opt-in 才放行并告警）；正常不同地址/目录与 `pprof.listen == admin.listen` 复用不受影响。

## 5. 状态与身份

- `state.Store`：`Get/Put/CAS/Delete/List`，按 `namespace/key` 隔离，支持 TTL/CAS；`state.Scoped` 做账号/租户 namespace 隔离；`state.Fenced` 组合 lease ownership/epoch fencing 且保留 `TTLCAS`/`CondDelete` 能力声明。
- 单机推荐 `sqlite`；小状态可用 `file`（写放大，`state.max_entries` 限制单 namespace）；HA 用 `redis`（node 模式强制 Redis）。FSM 会话、scheduler/job（`scheduler`/`jobs` namespace，版本化 JSON 记录、CAS claim 与 epoch fencing，历史/claim/作业数量有界，#431）、permission/ACL、interaction token、插件状态、AI 知识库、auditlog/messagelog 元数据都走 state 或专用持久化。
- `identity`：默认按账号 + 平台 UID 识别。启用 `identity.enabled` 后使用租户级 `Graph`（`User` + `Link`，CAS 写、唯一反向索引）；`/link` 关联码仅在私聊签发/兑换、单次使用、带 TTL，`bind` 是唯一显式合并入口，`erase` 撤销未使用关联码；permission/moderation 通过租户共享存储按主体 ID 共享角色/警告，permission 共享主体写入使用权威读改写 + CAS 重试且角色来源优先级为 config > shared > local（#686/#687），unlink 不删除平台本地状态；`ResolveUser` 供上层按主体解析。

## 6. 插件宿主、WASM 与供应链

- `plugin.Factory` 返回全新 `Descriptor`；`Registry` 校验 Manifest/依赖/ConfigSchema；`Host` 按 scope 管理实例。
- 生命周期：`Setup(Prepare) → Activate → Deactivate → Teardown`；`Setup` 可在 standby 执行（只构造，不连接）；`Activate` 只在拿到 lease 后执行。`Descriptor.Reload` 支持原地重载，失败保留旧实例；`Deps`/`OptionalDeps` 支持版本约束与运行期依赖刷新（`ResolveDep`/`DepStale`/Bus 事件）。
- `ConfigSchema` + `plugin.ValidateConfig`：Host 在 `Setup` 前校验未知键/类型/必填并填默认值；`--check` 复用同一校验。
- Scope：Account → Node → Cluster；依赖只能向更宽 scope。
- 插件通过 `plugin.Context` 访问 Engine/State/Emitter/FSM/Scheduler/I18n/Config/Logger/Bus/Audit/Services；`Services` 包含账号 `platform` 适配器、版本/退出/离线标记、节点级 `media`，以及依赖插件导出的 `identity`/`interactions`/`messagelog`/`jobs` 等服务。
- 原生 Go 插件为编译期链接、同进程可信代码；外部代码通过 `plugin/wasm` 在 wazero 纯 Go 沙箱运行：JSON ABI `alloc`/`handle`、`remilia_host.host_log|host_now`、默认 256 页内存/5s 超时/1MiB 响应/50MiB 模块限制、拒绝 WASI/其他导入；`external_plugins` 在 Setup 时注册 engine matcher，效果只能发到触发事件的会话；`source: process` 被 Manifest 校验拒绝（`process runtime not implemented (use wasm)`；不导出废弃枚举/哨兵，#679）。
- `plugin/trust`：`plugin.lock` 固定 name/version/source/manifest_sha256/artifact_sha256；外部插件 ed25519 签名，`plugins.trust` 配置 keys/revoked/lockfile/require_signature；撤销优先；`Registry.Verify` 在加载 WASM 前校验；`cmd/plugin-sign` 与 `tools/pluginlint -lockfile` 维护 lockfile/CI 漂移。
- `plugin/pkgmgr`（#427）：`remilia plugin` 从本地目录或 HTTPS 注册表索引（schema 1）解析 semver/通道并校验签名/校验和/安全归档；经 `transaction.json` journal 原子提交/回滚 artifact、manifest、`external_plugins`、lockfile 与状态；`--check`/启动恢复挂起事务并拒绝漂移，doctor 新增只读 `plugin-installations` 检查；详见 [插件包管理器](../06-plugins/PACKAGE_MANAGER.md)。

## 7. 可观测性、doctor 与控制面

- **Tracing/pprof/coredump（#233）**：`observability.Setup` 按配置安装 OTLP/HTTP exporter；未启用时 helper 走 no-op。span 链：`spool.append → event.ingest → engine.process → effect.emit → outbox.send`，属性含 event/effect/account 与 dedup key；`Event.TraceID` 跨持久化关联。pprof 默认关闭，挂 admin listener 时要求 owner token，独立 listener 需 token；coredump 在 SIGQUIT/SIGABRT 写 goroutine/heap dump（Windows 仅 Interrupt）。
- **doctor（#232）**：`remilia doctor [--json] [--online] [--account] [--timeout]` 与 `GET /api/v1/doctor`（operator/owner）；11 项独立只读检查（含 `plugin-installations` 外部插件安装健康）、脱敏输出、稳定 JSON、fail 退出码 1；`/api/v1/doctor` 有 fail 时返回 503。
- **control admin API**：`/healthz`（存活 + `config_reload`）、`/readyz`（持有账号健康 + stale 依赖，未就绪 503）；只读视图 `/api/v1/accounts|leases|shards|logs`、`/metrics`（Prometheus）；RBAC admin write API（viewer/operator/owner）：插件 reload/enable/disable、FSM 取消、job run/cancel、账号 drain、owner-only `POST /api/v1/config/reload`（仅 `logging.*` 热加载子集）与 `PUT /api/v1/config`（#452：schema/插件校验 + 原子持久化/`<config>.bak` 备份/失败回滚 + 脱敏差异与 `restart_required`，与 reload 串行化），带 `Idempotency-Key`、JSONL 审计、`X-Request-Id` 与脱敏；`/debug/pprof/` 仅 owner。Dashboard/Desktop/Android GUI 不交付（headless-first 决策），配置管理由写 API 提供。
- **配置热加载（#179）**：`reload.enabled` 轮询 + 防抖；只有 `logging.*` 可热加载，其余段变化在 `/healthz` 的 `restart_required` 中列出；失败保留旧配置且不影响 `/readyz`。`PUT /api/v1/config` 复用同一校验/应用路径并原子替换配置文件。

## 8. AI 与知识库

- `ai` 框架包只提供与账号/插件无关的原语：`Provider`（`EchoProvider` 离线、`OpenAIProvider`、`AnthropicProvider`）、`Tool`/`Registry`（执行前经 `Authorizer` 权限检查，`Replace` 原子替换）、`MCPClient`（Streamable HTTP/旧版 SSE/stdio：initialize/分页 tools/list/tools/call、`tools/list_changed` 通知与有界重连）、`EmbeddingProvider`（none/fake/OpenAI 兼容嵌入）与 `VectorIndex`（in-state 版本化向量索引）、`KnowledgeBase`（state/filestore 文档存储 + 确定性分块/嵌入/BM25+向量混合检索，默认无嵌入回退关键词）。
- `builtin/ai` 组装账号级配置、`/ai` 命令、按会话 opt-in 的 messagelog 历史与会话记忆（默认关闭；过滤命令/敏感信息/PII；会话控制 reset/undo/retry/stop/summary、每会话策略/模型白名单/预算/限速与保留清理/擦除）、工具权限（`ai.use`/`ai.tool.<server>.<tool>`）、流式回复（`Capabilities.Stream` 或回退）、审计（`ai.session`/`ai.policy`/`ai.tool`/`ai.kb`）、知识库与会话指标（`plugin.StatsProvider`）与离线回放强制 echo；详见 [AI 运维](../04-operations/AI.md)。

## 9. 失败语义与就绪

- **入站**：spool durable append 成功后才 ack 平台；平台侧可能重投，`DedupKey` 去重。Redis dedup/sent keyspace 按账号隔离（`dedup:<tenant>/<platform>/<account>:...`、`sent:<tenant>/<platform>/<account>:...`，#632）；升级后旧全局 `dedup:*`/`sent:*` 键不再复用，可删除或等待 TTL。配额 reject 返回 `ErrQuotaExceeded`（HTTP 503）；spool 配额背压会阻塞重试并反映到 readiness。
- **处理**：handler 失败写 handler DLQ（`dlq.enabled`）且不提交 spool，事件可重放；不要静默吞错。Emit 失败即使 handler 返回 nil 也按失败处理（emitTracker）。lease 丢失自围栏立即撤销所有权、取消 in-flight handler 上下文并 fence Emit/spool commit（#633）。
- **出站**：outbox 重试；Redis outbox 用 `sent:` 去重抑制“已发送但 commit 丢失”的重放，finish/failure/dead-letter Lua 脚本原子校验当前 turn token（#634）；`Send→Mark` 之间崩溃仍可能重复。被动回复过期默认进 DLQ（`reply_policy: fail`），`fallback_active` 是显式策略。
- **就绪**：`/readyz` 检查本节点持有账号的 source/适配器健康（Recv/Connect 错误、永久鉴权/轮询错误、WS gateway 故障等）与跨 scope stale 依赖；drain 期间账号不 ready，恢复后自动回到 200。
- **exactly-once**：当前不是端到端保证；文档和验收都按 at-least-once 描述。

## 10. 可执行架构约束（#651）

规则由 `tools/archlint` 静态检查（`go list` 纯文本模板，不依赖 `encoding/json`），记录在 `make arch`、`make all` 与 CI（`.github/workflows/ci.yml` 的 vet/Test job）：

- **JSON 边界**：除 `internal/jsonx` 外禁止直接导入 `encoding/json`（`encoding-json-ban`）；项目统一使用 Go 1.27 `encoding/json/v2` 封装。
- **入口隔离**：非 `cmd/` 包不得导入 `cmd/` 包（`cmd-not-imported`），库代码不得依赖可执行入口。
- **核心抽象不依赖具体实现**：`clock/identity/event/effect/state/spool/lease/transport/plugin/trust` 根包不得导入 `builtin/cmd/runtime/engine/...`、具体 store/lease/outbox/wasm/pkgmgr 实现（`core-no-concrete-backends`）。
- **manifest-core 隔离**：`plugin/trust`、`plugin/scaffold`、`plugin/wasm/sdk` 不得依赖 `engine/fsm/scheduler/job/ai/state/lease/runtime/...`（`manifest-core-isolation`）。
- **依赖方向**：低层抽象根包（`clock/identity/event/effect/state/spool/lease/transport`）不得依赖应用编排层组（`runtime/engine/command/fsm/scheduler/job/middleware/workflow/ai/builtin/cmd/control/doctor/observability/interaction/connector/qos`）（`core-layer-direction`）。具体后端子包可依赖上层策略，但根包保持抽象边界。
- **顶层包组循环**：`tools/archlint` 与 `internal/archtest` 共享 `internal/archlint` 的全模块顶层包组图（仅生产 `Imports`，子包边归并到顶层组，`internal/<subpkg>` 各自成组），用确定性 Tarjan SCC 检测任意长度循环（2、3、4+ 节点与自环），finding 按固定顺序输出并带确定性包级边证据（如 `a imports b via pkg`）。新增循环必须修复；历史循环只能通过 `DefaultAllowedCycles` 显式 allowlist，且必须写明 owner、跟踪 Issue 与移除计划；修复后必须删除条目，否则 `stale-cycle-allowlist` 使检查失败。`#627` 已解除 `media <-> transport` 与 `spool <-> transport` 组级循环，`#675` 通过让 `qos.GuardedSpool` 使用 `delivery` 类型解除 `effect -> qos -> transport -> effect` 三组循环；当前生产图无顶层包组循环、allowlist 为空。未来若需暂存历史循环，必须显式记录 owner/跟踪 Issue/移除计划，不允许用 pair-only 检查或子集检查绕过。
- **状态 namespace 拥有权**：核心保留 namespace 与插件声明由运行时（`plugin.ErrStateNamespaceForbidden`，`tools/pluginlint` 校验 manifest 声明）强制执行；archlint 静态关注包依赖，不替代 plugin/namespace 规则。

工具自身有 fixtures 与单元测试（`go test ./tools/archlint/... ./internal/archtest/...`），覆盖禁止导入、2/3/4 节点与自环/无环合成图、子包边证据、allowlist 命中/过期、`internal` 子包分组、`go list` 输出容错与稳定性。新增顶层包或调整导入关系后运行 `go run ./tools/archlint -root .` 或 `make arch`。

## 11. 设计文档

- [34 — v1 基线缺陷审计](../notes/34-v2-defect-audit.md)（历史基线）
- [35 — v2 接口决策（ADR）](../notes/35-v2-interface-decisions.md)
- [40 — v1/v2 功能对齐审计](../notes/40-v1-v2-parity-audit.md)
- [41 — v2 版本模型](../notes/41-v2-versioning.md)
- [42 — 历史回放](../notes/42-v2-replay.md)、[43 — 出站流式](../notes/43-outbound-streaming.md)、[44 — 能力矩阵](../notes/44-capability-matrix.md)、[45 — drain/placement](../notes/45-v2-drain-placement.md)
- [v2 兼容性矩阵](compatibility.md)
- [v2 API 稳定性承诺与包清单](api-stability.md)
- [v2 插件开发指南](plugin-development.md)、[WASM 运行时](../06-plugins/WASM_RUNTIME.md)、[插件供应链](../06-plugins/SUPPLY_CHAIN.md)、[插件包管理器](../06-plugins/PACKAGE_MANAGER.md)
