# 34 — v2 缺陷审计：从单进程 bot 到可水平扩展运行时

> **状态：当前**（v2 设计笔记：v1.83.1 基线审计；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> **历史说明**：本文审计对象为 v1.83.1 基线，不是当前 v2 实现状态；v2 实现状态见 [40](40-v1-v2-parity-audit.md)。
> **基线**：v1.83.1（`77f8a1a3`）。文中的文件:行号以该提交为准，符号名优先于行号。
> **目标场景**：同一账号多实例（HA / 分片）、多账号 × 多实例（放置 / 均衡）。
> **关联笔记**：[00 架构演进](00-evolution.md)、[15 Per-Channel Engine（已归档）](15-per-channel-engine.md)、[17 依赖热重载](17-service-proxy.md)、[21 出站调度](21-outbound-dispatcher.md)、[24 Bot 装配](24-bot-assembly.md)、[32 出站 HTTP 策略](32-outbound-policy.md)、[35 v2 接口决策](35-v2-interface-decisions.md)。
>
> 本文只审“集群化会放大”的结构性缺陷，不审 UI、文案、单机性能，也不把 v1 的合理取舍当成 bug（见 §8）。

## 0. 结论摘要

- 共记录 **50 条缺陷**，分 9 个域；其中 **P0 17 条、P1 28 条、P2 5 条**。
- 这些缺陷不是零散的，收敛为 **v1 缺失的三层**：
  1. **投递语义层**：ack / cursor / 重试 / DLQ / 幂等；
  2. **状态所有权层**：分区键 / owner / CAS / 租户；
  3. **控制面层**：期望状态 / 版本 / 租约 / 可观测。
- v2 的正确顺序是**先补三层，再拆节点**。否则只是把进程级缺陷复制成分布式缺陷。
- v2 MVP 只做 9 件事（§5.2）：wire 事件、入站 ack/游标、按 chat 串行、入口去重、租约/fencing、reply-by-reference、outbox、StateStore 分区、最小可观测维度。

## 1. 评审口径

### 1.1 目标

| 模式 | 语义 | 对系统的要求 |
|---|---|---|
| 同账号 active-passive | 一个账号一个 owner，挂了由备实例接管 | 连接唯一、游标、租约、快速移交 |
| 同账号 active-active（仅广播型传输） | 多实例都收，按 chat 分片处理 | 事件去重、会话所有权、出站回 owner |
| 多账号 × 多实例 | 账号是分片单位，按负载分配 | 账号模型、放置、租约、账号级限流 |

### 1.2 严重度与工作量

| 级别 | 定义 |
|---|---|
| **P0** | 直接导致丢消息、重复用户可见效果、脑裂，或让 MVP 无法成立 |
| **P1** | 不阻塞 MVP，但会在扩容/接管/排障时持续放大成本 |
| **P2** | 技术债或优化项，可以延后 |

工作量是相对量级：**S** ≤ 3 天，**M** 1–2 周，**L** 2–4 周，**XL** > 1 个月。

### 1.3 什么不算缺陷

- 单进程内为性能做的取舍：COW、无锁读、ExecPool、per-chat 出站 FIFO。
- 为自托管做的取舍：单二进制、嵌入式存储、单一 API key、本地日志。
- 这些在单机定位下是正确设计；只有在“多实例”目标下才转为约束（§8）。

## 2. 缺陷总览

| 域 | 编号 | 数量 | P0 | P1 | P2 |
|---|---|---:|---:|---:|---:|
| A 事件与投递语义 | D01–D10 | 10 | 7 | 3 | 0 |
| B 适配器与传输 | D11–D15 | 5 | 2 | 2 | 1 |
| C 所有权与放置 | D16–D19 | 4 | 3 | 1 | 0 |
| D 状态与一致性 | D20–D25 | 6 | 3 | 3 | 0 |
| E 出站与效果 | D26–D29 | 4 | 2 | 2 | 0 |
| F 插件运行时 | D30–D34 | 5 | 0 | 4 | 1 |
| G 控制面与配置 | D35–D41 | 7 | 0 | 7 | 0 |
| H 可观测性 | D42–D45 | 4 | 0 | 3 | 1 |
| I 安全 / 可靠性 / 工程 | D46–D50 | 5 | 0 | 3 | 2 |
| **合计** | | **50** | **17** | **28** | **5** |

## 3. 缺陷清单

### 3.1 A — 事件与投递语义

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D01 | **事件不是可序列化的事实**：`Event` 是接口，`RawPayload() any` 返回平台结构体，能力靠 `EditableEvent`/`ReplyEvent`/`MentionsEvent` 隐式断言。无法跨进程投递、持久化回放、版本演进。 | `platform/event.go:250`、`:292` | 具体 `Event` 结构 + schema 版本 + 显式能力位；平台原始 payload 只进审计通道 | P0 / L |
| D02 | **事件身份不稳定**：`ID()` 平台相关且可为空；Telegram 的 `message_id` 仅在会话内唯一；去重键靠中间件手拼 `platform:chat:id`。 | `platform/event.go:274`、`middleware/dedup/dedup.go:380` | 入口生成确定性 `DedupKey` + 全局 `EventID`（ULID），与平台 `NativeID` 分离；`Seq` 在 spool 追加时分配并持久化。详见 [35 §2.4](35-v2-interface-decisions.md#24-事件模型) | P0 / M |
| D03 | **入站没有 ack / cursor**：webhook 先回 200 再处理；Telegram offset 是 polling 循环里的局部变量，进程崩溃即丢/重放。 | `platform/telegram/webhook.go:340`、`platform/telegram/adapter.go:223`、`platform/wechat/webhook.go:235` | 先持久化/入队再 ack；游标提交；支持按游标重放 | P0 / M |
| D04 | **入站队列满时静默丢事件**：OneBot 反向 WS 在 `eventCh` 满时只打一条 Warn 就丢弃，没有 nack。 | `platform/onebot/ws_reverse.go:324` | 有界队列 + nack / 503 背压 + 丢弃计数，禁止静默 drop | P1 / S |
| D05 | **同一 chat 的事件可并发处理**：handler 被提交到 ExecPool；per-chat FIFO 只存在于出站 `OutboundDispatcher`，入站没有顺序保证。FSM、冷却、小游戏状态存在竞态。 | `core/engine/process_platform.go:235`、`:256`、`core/engine/dispatcher.go` | 以 `chat` 为 partition key、单消费者串行；跨 chat 并行 | P0 / M |
| D06 | **panic 不交接 DLQ**：handler panic 被 recover 后只记日志；DLQ 中间件只处理“返回的 error”，panic 路径的事件直接消失。 | `core/engine/process.go:160`、`platform/dispatch.go:13` | panic → nack → DLQ，并携带事件 ID 与栈 | P0 / S |
| D07 | **去重的位置和实现都不对**：去重是 matcher 管线的中段中间件，重复事件仍先经过路由/前置逻辑；空 ID 直接放行；`Persister` 只在清理时整包 `Save`，崩溃丢窗口。 | `middleware/dedup/dedup.go:333`、`:276` | 入口幂等层；全局 ID；共享存储；逐条原子写/租约窗口 | P0 / M |
| D08 | **`FutureEvent` 等待者纯内存**：TempManager 的临时 matcher 与等待者没有持久化，重启/接管后交互式会话静默失效。 | `core/engine/temp_manager.go` | 等待者持久化，或显式声明 at-most-once 并给出用户提示 | P1 / M |
| D09 | **没有 trace/correlation 贯穿**：日志缺 event/trace 字段，span 不连接 adapter → engine → effect；跨实例排障只能靠猜。 | `core/engine`、`infra/tracing`（无事件 ID 注入） | 事件携带 trace；入口开 span；效果带 causation/correlation | P1 / S |
| D10 | **被动回复令牌被塞进事件**：QQ 的 `msg_id`/`event_id` 通过 `ChatInfo.Tokens` 流到 `SendRequest.Target.Tokens`，worker 必须懂平台协议，跨进程后令牌易过期/丢失。 | `platform/event.go:209`、`platform/send.go`（`SendRequest.Target`） | reply-by-reference：worker 只产出 `Effect{ReplyTo: event.DedupKey}`，gateway 用短 TTL 票据表执行 | P0 / S |

### 3.2 B — 适配器与传输

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D11 | **Adapter 五合一**：连接、编解码、发送、能力声明、健康检查焊在一个接口里；无法单独替换、无法把发送路由到连接 owner。 | `platform/adapter.go`、`platform/registry.go` | 拆成 `Source`（连接/游标/ack）、`Codec`（解码/编码）、`Sink`（发送/限流） | P0 / L |
| D12 | **Sender 绑定具体连接**：OneBot 的 `wsAPIClient` 持有 `*websocket.Conn`，`Sender` 只能通过这条连接发；worker 无法独立出站。 | `platform/onebot/api.go:44`、`platform/onebot/sender.go:33` | 出站命令通道：worker 产出 Effect，由账号 owner 执行 | P0 / M |
| D13 | **分片半接线、无统一抽象**：Discord 适配器支持 `NumShards/ShardID`，但 `cmd/bot` 只传 token；QQ `WSConn.WithShard` 全仓库没有调用。 | `platform/discord/config.go:86`、`platform/discord/adapter.go:95`、`cmd/bot/platforms.go:146`、`platform/qq/wsconn.go:166` | `Source.Shard()` + 分片协调器；配置/API 暴露 shard 状态 | P1 / M |
| D14 | **重连策略各写一套**：telegram/milky/satori 各自实现重连与退避，没有统一 jitter、上限、熔断语义。 | `platform/telegram/adapter.go`、`platform/milky/adapter.go`、`platform/satori/ws.go` | Transport 统一重连策略 + breaker + 指标 | P1 / M |
| D15 | **readiness 不反映真实连接**：adapter 组件在 `OnRun` 里 `go pa.Start` 后立即返回，lifecycle 认为已就绪。 | `bot.go`（adapter 组件注册） | readiness 以“连接已建立 / 租约已持有 / 游标已就绪”为准 | P2 / S |

### 3.3 C — 所有权与放置

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D16 | **没有租约 / fencing / 账号分配**：全仓库没有 lease 概念；`platform.Registry` 是进程内注册表；“谁处理这个账号”只靠部署约定。 | `platform/registry.go`、`go.mod`（无 etcd/Redis 依赖） | `Assigner`：Acquire/Renew/Release + epoch；状态写入带 fencing | P0 / L |
| D17 | **没有优雅移交/drain**：`lifecycle.Stop` 只做逆序组件停止；没有“先停 intake → flush 在途 → 释放租约”的协议，接管要等 TTL。 | `lifecycle/lifecycle.go`、`bot.go` | drain 协议 + 立即释放 + 继任者热接管 | P0 / M |
| D18 | **没有账号/租户模型**：`config.BotConfig` 每平台一个指针；事件、状态、指标、日志里都没有 `account`/`tenant` 字段。 | `config/config.go:163`、`platform/event.go` | Account 一等公民；TenantID/AccountID 进入事件与所有 key | P0 / L |
| D19 | **插件没有放置/资源声明**：所有节点加载全部插件，无法把图片/AI 插件只放到特定 worker。 | `plugin.Manager`、`cmd/bot/plugins.go` | Manifest 声明 `Placement`、`Resources`、`Effects` | P1 / M |

### 3.4 D — 状态与一致性

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D20 | **存储碎片化**：LevelDB、SQLite、JSON 文件、内存 map 并存，没有统一事务边界、备份/迁移路径。 | `cmd/bot/plugins.go:73`、`infra/kv`、`builtin/storage/plugin.go:33` | 统一 `StateStore` 接口 + 命名空间 + CAS + 迁移 | P0 / L |
| D21 | **嵌入式库不能多进程/共享卷**：LevelDB 文件锁、SQLite WAL 在共享卷上会损坏；当前架构天然只能单实例写。 | `infra/kv`、`builtin/storage/plugin.go:33` | 集群后端（Redis/PG）；单机用内存/本地实现退化 | P0 / M |
| D22 | **数据没有 tenant/account 分区**：`data/` 是全局路径，多账号共享统计、日志、验证码、权限库。 | `cmd/bot/plugins.go:73`、`:109` | 所有 key/path 带 `tenant/account` 前缀；提供迁移 | P0 / M |
| D23 | **权限/冷却没有跨实例失效通道**：权限 Manager 与 cooldown 都是内存态；持久化也不能让其他实例的缓存刷新。 | `core/permission/permission.go`、`builtin/cooldown/cooldown.go:57` | 版本号/失效事件/集中存储；读路径可缓存 | P1 / M |
| D24 | **调度器无持久化/misfire**：`builtin/scheduler` 用 `robfig/cron`，history 是内存环形缓冲；每副本各跑一份。 | `builtin/scheduler/scheduler.go` | 控制面 job + lease + 幂等键 + misfire 策略 | P1 / M |
| D25 | **订阅/统计等后台任务每副本各跑**：`subscription` 挂 `scheduler.Every`；`statistics` 500ms 内存聚合后 flush。扩容即重复推送、重复写库。 | `builtin/subscription/subscription.go:336`、`builtin/statistics/statistics.go:108` | 单 owner 调度；聚合走分区/幂等写 | P1 / S |

### 3.5 E — 出站与效果

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D26 | **出站队列会丢**：队列满返回 `ErrQueueFull`（调用方多忽略）；发送 panic 会清空该 chat 积压；进程退出时未 drain 的回复丢失。 | `docs/notes/21-outbound-dispatcher.md`、`core/engine/dispatcher.go:325` | 持久化 outbox；失败可重试；panic 只影响单条效果 | P0 / M |
| D27 | **没有幂等键/outbox**：`SendRequest` 无 idempotency key，重试或接管会重复发送；有副作用的命令可能执行两次。 | `platform/send.go`（`SendRequest`） | `Effect.DedupKey = event.DedupKey + handlerID + ordinal` + gateway 去重表；状态变更与效果同事务/CAS。详见 [35 §2.5](35-v2-interface-decisions.md#25-传输与效果) | P0 / M |
| D28 | **账号级限流不共享**：限流器在进程内，而平台配额按账号；多实例只会放大 429。 | `middleware/middleware.go`（rate limit 实现） | owner 侧统一令牌桶，或 Redis 配额 | P1 / M |
| D29 | **跨实例 per-chat FIFO 缺失**：出站 FIFO 只在单进程的 `OutboundDispatcher` 内成立。 | `core/engine/dispatcher.go` | chat 分片 owner 保证跨实例顺序；效果带 seq | P1 / S |

### 3.6 F — 插件运行时

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D30 | **原生插件无隔离/配额**：默认 in-process，一个插件死循环/内存泄漏可拖垮整个进程。 | `plugin.Manager`（默认路径）、`plugin/wasm`（仅 WASM 有 sandbox） | Manifest 声明隔离级别与资源配额；不可信插件默认 WASM/子进程 | P1 / L |
| D31 | **`Setup` 没有 ctx/超时**：`Setup func(*SetupContext)` 本身拿不到 context；默认 `Register` 走 `context.Background()`，卡住的插件会卡住启动（`RegisterContext` 只是可选旁路，Setup 仍不可中断）。 | `plugin/core_descriptor.go:207`、`plugin/manager.go:565` | `Setup(ctx)` + deadline + 可取消 | P1 / S |
| D32 | **热重载非原子、依赖通知异步**：`OnDependencyReloaded` 在独立 goroutine 里通知，通知期间旧 handler 可能仍在跑。 | `plugin/manager.go:1249`、`docs/notes/17-service-proxy.md` | generation/epoch；排空后切换；通知纳入同一协调器 | P1 / M |
| D33 | **插件配置无版本/迁移**：有 `config_schema.go`，但没有 schema 版本与迁移链；别名兼容靠手写测试。 | `plugin/config_schema.go`、`plugin/config_alias_test.go` | 插件配置 version + migration + 兼容窗口 | P2 / M |
| D34 | **`ctx.Service[T]` 失败即 panic**：缺失、类型不符、歧义都直接 panic；Setup 期的配置错误升级为进程崩溃。 | `plugin/infra_proxy.go:38`、`:80`、`:84` | 启动期校验 + 运行期返回 error；明确可选依赖 | P1 / S |

### 3.7 G — 控制面与配置

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D35 | **配置无 schema 版本/迁移**：`config.Config` 没有 `version`；82KB 的 YAML 靠字段兼容演进，升级/回滚没有依据。 | `config/config.go`、`config.example.yaml` | 配置 version + migration + 回滚 | P1 / M |
| D36 | **热载只监听本地文件**：副本各自 `fsnotify`，没有来源/版本/确认；控制面下发与本地编辑无法协调。 | `config/watcher.go` | 期望状态 + revision + 下发确认 + 漂移检测 | P1 / M |
| D37 | **API 是单 bot 模型**：`Deps.Bot *remilia.Bot`，`/bots` 只能返回一个；没有账号/分片/租约视图。 | `api/server.go:18`、`api/bot.go:17` | 多账号资源模型 + 分片/租约视图 | P1 / L |
| D38 | **单一静态 API key**：只有 constant-time 比较，没有租户、角色、轮换、审计主体。 | `api/middleware.go:106` | 租户/角色/key 轮换；审计落到控制面 | P1 / M |
| D39 | **写配置直接落本地文件**：`os.WriteFile(config.yaml)`，集群下只有一个节点生效。 | `api/config.go:70` | 写控制面期望状态，由 agent 下发 | P1 / S |
| D40 | **没有 drain/rebalance/接管端点**：只有 start/stop/restart，运维升级只能重启进程。 | `api/bot.go` 路由表 | drain、release、rebalance、ownership 查询 | P1 / M |
| D41 | **密钥与配置同文件明文**：token/secret 在 `config.yaml`；API 有 mask，但文件权限、加密、轮换没有模型。 | `config.yaml`、`api/config.go:218` | Secret 引用/KMS/轮换；配置只存引用 | P1 / S |

### 3.8 H — 可观测性

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D42 | **日志与日志查看都是本地**：`api/logs.go` 读本地文件；`builtin/logviewer` 查的是 auditlog 插件，不是运行日志。集群排障只能逐 pod 看。 | `api/logs.go`、`builtin/logviewer/logviewer.go` | 集中日志 + event/trace/account 字段 | P1 / M |
| D43 | **健康检查是进程内的**：没有“这个账号由谁持有、连接是否健康、租约是否有效”的集群视图。 | `bot_health.go`、`k8s/deployment.yaml` 探针 | ownership/lease/connection 三维健康 | P1 / S |
| D44 | **指标是包级全局注册表**：`prometheus.NewCounterVec` 挂在包变量上，没有 instance/account/shard/tenant 维度；测试只能断言 delta。 | `core/engine/metrics.go:31`、`infra/metrics` | 每节点 registry + 受控标签；chat 不进标签 | P1 / M |
| D45 | **没有事件生命周期/成本指标**：只有 received/internal，缺 claimed/handled/effect_sent/deduped/failed，以及 AI token/图片耗时。 | `core/engine/metrics.go` | 全链路计数 + 延迟 + 成本维度 | P2 / S |

### 3.9 I — 安全 / 可靠性 / 工程

| ID | 缺陷 | 证据（基线） | v2 要求 | 级别 / 工作量 |
|---|---|---|---|---|
| D46 | **管理面无限流，pprof 暴露面不清**：API key 可被暴力尝试；pprof 无认证，默认端口与 health/metrics 相同。 | `api/middleware.go`、`cmd/bot/services.go:17`、`infra/pprof/pprof.go` | 限流/锁定；pprof 独立端口 + 认证/仅内网 | P1 / S |
| D47 | **关闭超时语义不统一**：`Bot.Shutdown` 有默认超时，但内部 `inflight.Wait(context.Background())` 等路径不受该 ctx 约束，仍可无限挂起。 | `core/engine/exec_pool.go:80`、`bot.go:458`、`lifecycle/lifecycle.go` | 全局 stop deadline + 强制取消 + 未完成项记账 | P1 / M |
| D48 | **没有全局 admission**：ExecPool 满时回退同步执行；routing 预算超限直接 panic。 | `core/engine/process_platform.go:256`、`core/engine/routing_strategy.go:106` | 统一 admission/拒绝策略；panic 改 error+降级 | P1 / S |
| D49 | **测试/基准都是单进程**：chaos 只覆盖进程内失败与高并发；没有租约过期、重复投递、网络分区、接管窗口的用例；也没有 wire 契约测试。 | `tests/chaos/chaos_test.go`、`tests/benchmark` | 多实例测试矩阵；wire golden；接管/重复投递基准 | P2 / L |
| D50 | **没有跨版本兼容策略**：wire 尚不存在；WASM ABI 有版本常量且强制相等（`runtime.go:459`），但没有兼容窗口/迁移路径；配置与数据同样没有版本化。 | `plugin/wasm/abi.go:17`、`plugin/wasm/runtime.go:459`、`config/config.go`、`scripts/migrations` | wire/插件/配置/数据各自 version + 兼容窗口 + 迁移/回滚 | P2 / M |

## 4. 根因：三个缺失的层

```
v1 现状                          v2 需要补的层
─────────────────────────────    ─────────────────────────────
adapter → handler（回调）        ① 投递语义：ack/cursor/重试/DLQ/幂等
插件各自存状态                    ② 状态所有权：分区/owner/CAS/租户
config.yaml + 本地 API           ③ 控制面：期望状态/版本/租约/可观测
```

### 4.1 投递语义层

v1 所有适配器都是 `handler func(Event)`：事件交出去就没有下文。由此派生：

- D03 入站无 ack/cursor
- D04 队列满静默丢
- D06 panic 不进 DLQ
- D07 去重位置错误
- D26 出站队列丢
- D27 无幂等/outbox
- D49 无法测“崩溃点”

**v2 的最小闭环**：`Source.Recv → 持久化 → Ack(cursor) → 分区消费 → Effect(outbox) → owner 执行 → 去重记账`。

### 4.2 状态所有权层

v1 的状态是“插件放哪就是哪”，没有分区键与 owner 概念。由此派生：

- D20/D21 存储碎片化、嵌入式库不能多进程
- D22 无租户/账号分区
- D23 权限/冷却不失效
- D24/D25 后台任务每副本各跑
- D16/D17 无租约/移交

**v2 的最小闭环**：每个状态键都有 `(tenant, account, partitionKey)`；owner 在内存缓存，写路径带 `epoch`；rebalance 只迁分片。

### 4.3 控制面层

v1 的“控制面”就是本地 `config.yaml` + 单 bot API + 进程内健康检查。由此派生：

- D35/D36 配置无版本、副本漂移
- D37–D41 单 bot、单 key、本地写配置、无 drain
- D42–D45 本地日志、无 ownership 健康、指标无维度
- D46–D48 安全/关闭/admission

**v2 的最小闭环**：期望状态（revision）+ 下发确认 + 租约视图 + 带维度的可观测。

## 5. 优先级与 MVP

### 5.1 P0（17 条）

| 层 | 编号 |
|---|---|
| 投递 | D01、D02、D03、D05、D06、D07、D10 |
| 传输 | D11、D12 |
| 所有权 | D16、D17、D18 |
| 状态 | D20、D21、D22 |
| 出站 | D26、D27 |

这 17 条不解决，v2 的“多实例”只会得到：丢消息、重复回复、状态分叉、脑裂。

### 5.2 MVP 范围（9 件事）

| # | 内容 | 覆盖缺陷 |
|---|---|---|
| 1 | wire `Event`（schema/ID/Seq/Caps） | D01、D02、D09 |
| 2 | 入站 ack + cursor | D03、D04 |
| 3 | 按 chat 分区、单消费者 | D05、D29 |
| 4 | 入口去重 + 全局 ID | D02、D07 |
| 5 | 租约 + fencing + 优雅移交 | D16、D17 |
| 6 | reply-by-reference + gateway 票据表 | D10、D12 |
| 7 | 持久化 outbox + 幂等键 | D26、D27 |
| 8 | StateStore 分区（内存 + Redis） | D20、D21、D22 |
| 9 | 最小维度指标（instance/account/shard） | D44 |

**MVP 验收**：2 账号 × 3 worker；kill -9 一个 worker 后 < 2s 接管；不丢消息、不重复回复；同 chat 的 FSM 转移不丢不重；handler panic 进 DLQ。

### 5.3 分阶段

| 阶段 | 范围 | 退出条件 |
|---|---|---|
| P0 | wire + ack/cursor + 按 chat 串行 + 入口去重 | 单实例崩溃不丢消息；重复投递只处理一次 |
| P1 | lease/fencing + outbox + reply-by-reference + StateStore | 2 实例接管无重复回复；FSM 状态可恢复 |
| P2 | 账号模型 + Discord/QQ 原生 shard + 控制面 revision | 多账号按租约分布；配置可下发/回滚 |
| P3 | 插件 Manifest/隔离 + 全量可观测 + 迁移工具 | 插件可放置；故障可定位到账号/分片/事件 |

具体任务拆分、里程碑与验收见 [36 v2 MVP 实施计划](36-v2-mvp-plan.md)。

## 6. 验收用例

| 编号 | 场景 | 预期 |
|---|---|---|
| AT-01 | 同一事件投递两次（总线重复） | 只产生一个 Effect；`dedup_dropped` 计数 +1 |
| AT-02 | ack 之后、处理之前 kill -9 | 重启后事件被重放并处理；无丢失 |
| AT-03 | owner 进程被 kill -9 | 租约过期/接管 < 2s；无重复回复；在途 Effect 重试且只落地一次 |
| AT-04 | 同一 chat 连发两条消息，触发 FSM 连续转移 | 串行执行；状态不丢不重；顺序与 Seq 一致 |
| AT-05 | handler panic | 事件进 DLQ，带 event ID/栈；后续事件不受影响 |
| AT-06 | 扩容一个 worker，触发 rebalance | 分片迁移期间同 chat 不重复处理；迁移后顺序保持 |
| AT-07 | Telegram 单账号双实例 | 只有一个 owner 轮询；无 409；offset 持久化；接管不丢更新 |
| AT-08 | Discord shard 0/1 两实例 | 事件不重叠；DM 归 shard 0；发送走对应 shard |
| AT-09 | 插件 Setup 永久阻塞 | 启动在 deadline 内失败；无孤儿 goroutine；错误可定位到插件 |
| AT-10 | 配置 revision 下发后回滚 | 两版配置都可复现；回滚不重启进程 |
| AT-11 | Redis 不可用 | 明确降级/拒绝策略；不出现静默双写；health 变红 |
| AT-12 | 多账号同 chat ID（不同平台） | 状态/去重/指标键不冲突 |

## 7. v2 接口草案（最小集）

> 本节是最初的草案。[35 v2 接口决策](35-v2-interface-decisions.md) 已在此基础上冻结语义（A1、两阶段入站、HA 配置矩阵、Scope 模型 C、原生插件契约）；两处不一致时以 35 为准。

```go
// 事件：不可变、可序列化、带版本
type Event struct {
    Schema   uint32    `json:"schema"`
    ID       string    `json:"id"`        // claim 后生成，仅追踪
    DedupKey string    `json:"dedup_key"` // 入口确定性幂等键
    NativeID string    `json:"native_id"` // 平台消息 ID
    TraceID  string    `json:"trace_id"`
    Tenant   string    `json:"tenant"`
    Platform string    `json:"platform"`
    Account  string    `json:"account"`
    Kind     Kind      `json:"kind"`
    Time     time.Time `json:"time"`
    Seq      uint64    `json:"seq"`       // spool 追加时分配
    Chat     Chat      `json:"chat"`
    Sender   User      `json:"sender"`
    Segments []Segment `json:"segments"`
    Flags    Caps      `json:"flags"`
    Refs     Refs      `json:"refs"`
}

// 传输：连接与编解码、发送分离（详见 35）
type Source interface {
    Identity() AccountRef
    Connect(ctx context.Context) error
    Recv(ctx context.Context) ([]Delivery, error)
    Ack(ctx context.Context, receipt string) error
    Nack(ctx context.Context, receipt string, err error) error
    Shard() (id, total int, ok bool)
    Close(ctx context.Context) error
}

// 所有权：租约 + fencing
type Lease struct {
    Key     string
    Owner   string
    Epoch   uint64
    Expires time.Time
}

// 效果：幂等键 + reply-by-reference
type Effect struct {
    ID       string // ULID，追踪
    DedupKey string // event.DedupKey + handlerID + ordinal
    GroupID  string
    Ordinal  int
    ShardKey string
    ReplyTo  string // 原事件的 DedupKey（稳定），gateway 据此取被动令牌
    Action   Action
    Message  OutboundMessage
}

// 状态：分区 + CAS
type Store interface {
    Get(ctx context.Context, ns, key string) ([]byte, error)
    Put(ctx context.Context, ns, key string, v []byte, opts ...Opt) error
    CAS(ctx context.Context, ns, key string, old, new []byte) (bool, error)
}
```

## 8. v1 的合理取舍（不要一起否定）

| 设计 | v1 的理由 | v2 的处理 |
|---|---|---|
| 单二进制 / 自托管 | 核心产品价值 | 保留为“all-in-one”退化拓扑 |
| 嵌入式 SQLite/LevelDB | 零运维、开箱即用 | 单机实现；集群换后端，接口不变 |
| 单 bot API / 单 key | 单实例管理足够 | v2 扩展为多账号/RBAC，但保留简单模式 |
| 本地日志 / pprof | 单机排障够用 | 集群集中化；单机仍可只看本地 |
| 进程内 cron | 单实例正确 | 控制面 job；单机用本地 lease |
| 内存冷却/权限 | 低延迟 | 保留读缓存；写路径加失效版本 |

## 9. 附录

### A. 原始 12 条与本表映射

| 原始 | 本表 |
|---|---|
| 1 事件不可序列化 | D01 |
| 2 Adapter 五合一 | D11 |
| 3 无所有权/租约/分片 | D16、D13 |
| 4 被动回复令牌 | D10 |
| 5 事件身份不可靠 | D02 |
| 6 状态进程内 | D20、D23 |
| 7 定时任务每副本 | D24 |
| 8 无幂等/outbox | D27、D26 |
| 9 单账号配置/本地热载/控制面耦合 | D18、D36、D37 |
| 10 可观测无集群维度 | D44、D45 |
| 11 插件 DI/放置 | D19、D30、D32 |
| 12 上帝对象/多账号非一等 | D18、D37 |

### B. 证据核对命令

```bash
rg -n "dropping event" platform/onebot
rg -n "Wait\\(context.Background" core/engine
rg -n "NumShards|ShardID|WithShard" platform cmd/bot
rg -n "Setup func\\(\\*SetupContext\\)" plugin
rg -n "os.WriteFile|WriteFile\\(" api/config.go
rg -n "const dataDir" cmd/bot
rg -n "NewCounterVec|MustRegisterOrGet" core/engine infra/metrics
```

### C. 术语

| 术语 | 含义 |
|---|---|
| owner | 某个分片/账号当前唯一的处理者 |
| fencing epoch | 防止旧 owner 迟到写入的单调版本 |
| cursor | 入站投递位置，用于重放 |
| Effect | 处理器产出的“要做的动作”，可幂等执行 |
| outbox | 与状态变更同事务的效果队列 |
| reply-by-reference | 用事件 ID 引用被动回复令牌，而非把令牌传下去 |

### D. 变更记录

| 日期 | 变更 |
|---|---|
| 2026-12-11 | 初稿：基于 v1.83.1 的 50 条缺陷审计、三层根因、MVP 与验收矩阵 |
