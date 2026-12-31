# 35 — v2 接口决策（ADR）

> **状态：当前**（v2 接口决策 ADR；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> **说明**：部分实现漂移，以当前 `plugin/`/`transport/` 源码为准；验收见 #243。
> **基线**：v1.83.1（`77f8a1a3`）
> **关联**：[34 v2 缺陷审计](34-v2-defect-audit.md)、[36 v2 MVP 实施计划](36-v2-mvp-plan.md)
> **目标**：在“同账号 active-passive + 多账号 × 多实例”的前提下，冻结 v2 的接口语义；active-active 只做预留，不进入 MVP。
>
> 本文记录**决策与理由**，不记录实现细节。缺陷编号（D01–D50）引用 34 号文档。

## 0. 决策摘要

| 编号 | 决策 | 状态 |
|---|---|---|
| D-01 | 拓扑采用 A1：账号是所有权单位；账号 owner 同时持有连接与 worker；A2（chat 分片）只预留接口 | 已接受 |
| D-02 | 入站采用两阶段：`Append/Ack`（durable 后回 200）与 `Commit`（处理完成）；webhook 先写本地/远程 spool 再回 200；`Cursor` 可选 | 已接受 |
| D-03 | HA 配置化：`standalone` / `process` / `node` 三种模式；跨节点默认 `remote` spool | 已接受 |
| D-04 | 事件是具体 wire 结构；去重键是确定性平台身份，`EventID` 在 claim 后生成，`Seq` 在 spool 追加时由 spool 后端分配并持久化 | 已接受 |
| D-05 | `Source` / `Codec` / `Sink` 是 `AccountRuntime` 内部件；插件只看到 `Emitter` | 已接受 |
| D-06 | 效果以 `DedupKey` 幂等、按 `ShardKey` 保序；同 chat FIFO + 有界重试 + DLQ；不做多效果原子性 | 已接受 |
| D-07 | 插件作用域采用模型 C：`Account` 默认、`Node` 基础设施、`Cluster` 全局任务；依赖方向单向 | 已接受 |
| D-08 | 原生 Go 插件为编译期链接、同进程、可信；不承诺隔离；允许第三方，接受该前提 | 已接受 |
| D-09 | 原生插件禁止可变包级状态；以文档 + Review + 可选 AST 检查约束 | 已接受 |
| D-10 | 被动回复过期策略由部署配置决定；核心只返回 typed error；默认 `fail` | 已接受 |
| D-11 | wire 用 JSON + schema 版本（经 `infra/jsonx`）；插件 API 用 Go module major version；WASM ABI 独立协商 | 已接受 |
| D-12 | Engine 是纯同步组件：`Process` 在调用方 goroutine 内执行；并发归 ChatRunner，出站归 outbox/gateway；不移植 ExecPool/OutboundDispatcher/ExecProfile | 已接受 |

> 运维与边界决策 Q1–Q7 见 §6，已全部接受。


## 1. 背景与边界

### 1.1 目标

- 单账号：一个 owner，active-passive 热备；跨机接管可配置。
- 多账号：账号作为放置单位，按租约分布到多个实例。
- 未来：单账号多 worker（A2）时，不重写事件与效果契约。

### 1.2 非目标

- MVP 不做 chat 级分片、不做跨实例 per-chat FIFO、不做多效果分布式事务。
- MVP 不要求原生插件隔离；原生插件是可信代码。
- MVP 不引入 protobuf/IDL；JSON + schema 足够。

### 1.3 讨论结论（背景取舍）

| 议题 | 结论 | 理由 |
|---|---|---|
| 拓扑 | 先 A1，A2 预留 | 当前单账号吞吐足够，多账号是主要需求 |
| HA | 同机进程重启 + 跨机接管都要，配置化 | 不同部署的安全/成本要求不同 |
| 入站 | 可接受本地 spool 先落盘再回 200 | 平台超时是秒级，fsync/组提交可满足 |
| 插件 | 原生 Go 可信；WASM/子进程补充 | 自托管用户可自行编译；隔离交给 WASM/Process |
| 回复过期 | 由部署策略决定 | 不同平台/业务的主动消息策略不同 |

## 2. 决策详情

### 2.1 拓扑：A1（账号内聚）

```go
type AccountRuntime struct {
    Account AccountRef
    Sources []Source // 平台级 shard，通常 1 个
    Spool   Spool
    Sink    Sink
    Engine  *Engine
    Plugins *PluginHost
    State   *AccountState
}
```

一个 `AccountRuntime` 持有该账号的连接、spool、engine、插件实例与状态命名空间。多账号由 `AccountManager` 调度：读取账号列表 → 获取租约 → 启动/停止 `AccountRuntime`。

**A1 不省略同 chat 串行**：v1 的 ExecPool 会让同一 chat 的两条消息并发执行（D05）。v2 在 worker 层引入 `ChatRunner`：

- 每个 chat 一个 actor 数据结构 + 有界 ready FIFO；同一 chat 由单个 worker 串行 drain；
- 跨 chat 并行，活跃 chat 数受固定 worker 池限制；空闲 chat 不占 goroutine；
- 队列满 = 背压：不丢、不 `Commit`，由 dispatch 层等待/重试；
- 慢 handler 阻塞该 chat，这是正确性换吞吐；
- 只对显式声明 `Stateless` 的 matcher 允许并行（后续能力，MVP 不做）。

Engine 本身不再拥有 ExecPool / 后台 goroutine：`Process(ctx, event.Event)` 在调用方 goroutine 内同步执行完所有命中的 handler；并发只存在于 ChatRunner 的跨 chat 层。

**为 A2 预留**：`Effect` 从第一天带 `ShardKey`（chat）与 `Seq`；`Emitter` 有本地/路由两种实现；但 MVP 只实现本地。A2 的触发阈值与分片算法见 Open Questions。

### 2.2 入站：两阶段与 spool

```go
type Delivery struct {
    Receipt string   // 幂等键：hash(tenant, platform, account, chat, nativeID)
    Seq     uint64   // Spool.Append 分配；Replay 不重新分配
    Pos     Pos      // spool 内部位置，不透明；WAL seq / Redis Stream ID
    Raw     RawEvent
    Cursor  *Cursor  // 平台游标（Telegram offset 等），有序流才有
}

type Stored struct {
    Receipt Receipt
    Seq     uint64
    Pos     Pos
}

type Spool interface {
    Append(ctx context.Context, d Delivery) (Stored, error) // 返回前必须 durable
    Read(ctx context.Context, from Pos) ([]Delivery, error)
    Commit(ctx context.Context, receipt string) error
    Replay(ctx context.Context) (<-chan Delivery, error)
    Stats() SpoolStats
}
```

语义：

- **webhook**：解析/验签 → 构造 `Delivery` → `Spool.Append` → 返回 200。`Append` 返回前必须根据配置完成本地 fsync 或远程持久化；失败返回 503，让平台重投。`Seq`/`Pos` 由 spool 后端分配并持久化：本地 WAL 是单写者，远程 spool 用 stream ID / sequence。`Append` 必须返回 `Stored{Receipt,Seq,Pos}`，调用方用它填充 `Event.Seq`/`Effect.Seq`；只返回 receipt 会让效果排序失去位置。
- **polling/WS**：读取 → `Spool.Append` → `Source.Ack`（推进平台游标）→ 处理 → `Spool.Commit`。`Cursor` 是平台 offset；`Pos` 是 spool 位置，两者不能混用。
- **重复投递**：`Append` 必须以 `Receipt` 为唯一键**原子去重**（唯一索引 / SETNX / Lua）；已存在直接返回成功（webhook 返回 200），不重复写、不重新分配 `Seq`。
- **两层去重**：入口去重由 `Spool.Append` 负责；处理去重由 worker 在 `Append` 之后调用 `DedupStore.Claim` 负责。顺序不能反：先 claim 再 append，一旦 append 失败，重试会被误判为“已收”而丢消息。
- **claim 键**：`DedupStore.Claim` 的 key 必须嵌入 lease epoch，例如 `receipt + "/" + epoch`；否则崩溃重放会被死亡实例仍存活的 claim 抑制。`claim_ttl`、去重保留窗口、spool 审计窗口是三个独立参数。处理阶段 claim 必须区分 `in_progress` / `done` / `failed`：只有 `done` 终态才允许 `Claim=false` 路径 `Commit` spool；in_progress 或 failed 必须保持 pending 可重放（#886）。旧 `DedupStore` 仍兼容，但 `Claim=false` 无法证明 done 时保守不提交，实现 `state.ClaimStatusStore` 可选扩展可获得跨重启终态语义。
- **处理完成**：效果进入 outbox 后 `Spool.Commit`，表示“已接受处理”，不表示“已发送”。本地 WAL 用连续水位；远程 Redis 用“连续 commit 水位 + done ZSET”支持乱序提交，replay = `XRANGE(commit, +]` 减去 done。发送失败由 outbox 重试。
- **背压**：spool 有每账号配额；磁盘满/远程不可用返回 503；禁止静默 drop。
- **顺序**：spool 是到达顺序，不等于 chat 顺序；chat 顺序由 `ChatRunner` 保证。

本地 spool 默认参数：组提交窗口 2ms、单条上限 1MB、每账号默认 1GiB、提交后按段回收。远程 spool 默认写成功后才返回 200。

### 2.3 HA：配置矩阵

```yaml
ha:
  default:
    mode: node                  # standalone | process | node
    profile: strict             # mode: node 默认 strict；process/standalone 默认 standard
    lease:
      backend: etcd             # strict: etcd | k8s；standard: redis
      ttl: 10s
      renew: 3s
      self_fence_grace: 5s
    spool:
      backend: remote           # local | shared | remote
      driver: redis-stream      # driver 由实现决定
      url: "redis://..."
      max_size: 1GiB
    standby:
      prepare: true
      activate_timeout: 10s
  accounts:
    qq-main:
      mode: process
      spool: {backend: local, dir: "data/spool/qq-main"}
```

| mode | lease | spool | 恢复范围 |
|---|---|---|---|
| `standalone` | 无 | local/shared/remote | 无接管 |
| `process` | local/redis/etcd/k8s | local 即可 | 同机进程重启 |
| `node` | etcd/k8s 默认；redis 需显式降级 | **remote 默认**；shared 可选 | 跨节点接管 |
| `multi-active`（未来 A2） | chat shard lease | remote bus/log | 分片迁移 |

校验规则（启动期拒绝非法组合）：

- `mode: node` 不允许 `spool.backend: local`；
- `mode: node` 不允许 `lease.backend: local`；
- `mode: node` 默认 `profile: strict`；使用 `profile: standard` 必须显式 `lease.allow_unsafe_redis: true` 并告警；
- `mode: process` 允许 `lease.backend: local`（单机文件锁）；
- `mode: standalone` 忽略 lease/standby 配置并告警。

> `mode: node` 默认 `profile: strict` 已确认（§6.2）。

**self-fencing**：续租失败后先在 `self_fence_grace`（必须 < `LeaseTTL`，默认 0）内重试；超过 grace 后旧 owner 立即停止 intake、排空 dispatch/chat、断开连接、标记 not ready；效果携带 `epoch`，gateway 拒绝旧 epoch。不能出现“租约丢了但还在回消息”的僵尸。

**租约 epoch**：`Acquire` 返回的 epoch 必须注入 `Runtime`，并进入 `DedupStore.Claim` key（`receipt/epoch`）；否则接管后的重放会被死亡实例的 claim 抑制。

**优雅移交**：`Stop` 先停 intake 并排空 dispatch/chat/outbox（期间继续续租），最后才 `Release` 租约。planned handover 在 drain 快时目标 <2s；crash takeover = `TTL + poll`，不能承诺 <2s。`mode: node` 使用 `ha.outbox.backend: redis` 时效果存在共享 Redis，接管后继续投递；本地 `file` 后端仍有 kill -9 丢效果窗口。跨 owner 的重复发送依赖 gateway `DedupKey` 兜底。

**standby**：`Prepare` 可加载配置/插件/编译 matcher，但不得连接、起定时器、发消息；`Activate` 在拿到租约后执行。这样备机不是第二个副作用源。`AccountManager.StandbyPrepare` 在 `mode: node` 下预建并 `Runtime.Prepare` 期望账号；fileoutbox 也拆成 `Open`（只加载/排队）与 `Start`（worker）。备机周期性调用 `Reconcile/Acquire`（带 jitter）尝试接管；owner 崩溃后接管时间 = lease TTL + 轮询间隔，不承诺 <2s。

**流量路由**：要区分 spool 形态。

- `remote` spool：**任意节点都可以 `Append` 并回 200**，owner 从同一 spool 消费；LB 不需要感知账号归属，durable 队列在边缘。`Seq` 由远程 spool 分配。
- `local` spool：只有 owner 能接受；standby 收到 webhook 应返回 503 或转发给 active，不能写本地 spool 后不处理。
- polling 平台靠 lease + 409 重试；reverse WS 若上游广播，靠 `Receipt` 去重。

per-account readiness 仍然要暴露，用于 LB 观察“谁在处理”；但 `remote` spool 下它不是 200 的前置条件。

### 2.4 事件模型

```go
type Event struct {
    Schema     uint32    `json:"schema"`
    ID         string    `json:"id"`          // claim 成功后生成的 ULID，仅追踪
    DedupKey   string    `json:"dedup_key"`   // 入口确定性幂等键，重试不变
    NativeID   string    `json:"native_id"`   // 平台消息 ID
    TraceID    string    `json:"trace_id"`
    Tenant     string    `json:"tenant"`
    Platform   string    `json:"platform"`
    Account    string    `json:"account"`
    Kind       Kind      `json:"kind"`
    OccurredAt time.Time `json:"occurred_at"` // 平台时间
    ReceivedAt time.Time `json:"received_at"` // 入口时间
    Seq        uint64    `json:"seq"`         // 每账号单调；每 chat 子序列单调
    Chat       Chat      `json:"chat"`
    Sender     User      `json:"sender"`
    Segments   []Segment `json:"segments"`
    Caps       Caps      `json:"caps"`
    Refs       Refs      `json:"refs"`
}
```

- **去重键**：`DedupKey = hash(tenant, platform, account, chat, nativeID)`。入口由 `Spool.Append` 原子去重；处理前再由 `DedupStore.Claim` 去重。`nativeID` 为空时退回“payload 哈希 + 时间窗”，并记录 `dedup_degraded` 指标。`Delivery.Receipt` 与 `Event.DedupKey` 是同一值：前者用于 spool 索引，后者随事件跨进程传递。
- **幂等边界**：入口去重只保证“事件被接受一次”，不保证 handler 副作用只执行一次。写状态/调用外部副作用仍需 `ctx.Once`/CAS 或 Effect 幂等；长任务要续租 claim，或接受 at-least-once 并靠效果去重兜底。
- **EventID**：claim 成功后生成，不能由多个 gateway 各自生成（D02）；重试时可以变化，不能作为幂等键。
- **Seq**：在 `Spool.Append` 时由 spool 后端分配并随记录持久化，重放不重新分配；本地 WAL 由单写者分配，远程 spool 用 stream ID/sequence。A2 时沿用 stream partition。这样崩溃重放仍保持原顺序。
- **Caps/Refs**：显式能力位与平台扩展，替代 v1 的接口断言与 `RawPayload() any`（D01）。`Caps.MentionAware` 表示 @ 信息是否权威；false 时保留 v1 `OnMentionedBot` 的“平台无法感知则放行”语义。
- **Raw payload**：只进审计/调试存储，不进处理契约；需要平台特有能力的插件走显式 `PlatformAPI` 能力。
- **序列化**：JSON，经 `infra/jsonx`（v2 语义）；`schema` 只增不改，未知字段忽略；golden tests 保障兼容。

### 2.5 传输与效果

```go
// AccountRuntime 内部
type Source interface {
    Identity() AccountRef
    Connect(ctx context.Context) error
    Recv(ctx context.Context) ([]Delivery, error)
    Ack(ctx context.Context, receipt string) error  // 平台游标推进（Spool.Append 成功后）
    Nack(ctx context.Context, receipt string, err error) error
    Shard() (id, total int, ok bool) // 平台级 shard，与 A2 的 chat 分片无关
    Close(ctx context.Context) error
}

type Codec interface {
    Decode(Delivery) (Event, error)
    Encode(Effect) (RawCommand, error)
}

type Sink interface {
    Send(ctx context.Context, cmd RawCommand) (Receipt, error)
    Limits() RateLimits // 账号级配额
}

// 插件/worker 可见
type Emitter interface {
    Emit(ctx context.Context, e Effect) error
}

type Effect struct {
    ID       string // ULID，追踪
    DedupKey string // event.DedupKey + handlerID + ordinal
    GroupID  string // 多效果分组
    Ordinal  int
    ShardKey string // chat key，为 A2 预留
    Seq      uint64
    Epoch    uint64 // 当前 lease fencing epoch，gateway 拒绝旧 owner
    ReplyTo  string // 原事件的 DedupKey（稳定），gateway 据此取被动票据
    Action   Action
    Message  OutboundMessage
}
```

- `Source/Codec/Sink` 不出现在插件 API 中；插件只通过 `Emitter` 产出效果。
- 一个账号可能有多个平台级 shard（Discord/QQ）。`AccountRuntime` 可以持有多个 `Source`；`Spool` 仍是该账号唯一的 `Seq` 分配点。`Shard()` 只描述单个连接，不是 A2 的 chat 分片。
- `Source.Ack` 只推进平台游标（在 `Spool.Append` 成功后）；`Spool.Commit` 表示处理完成，两者不是同一层语义。批量平台可以在内部把多个 receipt 映射到一个 cursor 再一次推进，但语义仍是“已 durable，不会丢”，不是“已处理”。
- `Effect.DedupKey` 是幂等键；`Effect.ID` 只用于追踪。gateway 以 `DedupKey` 去重，重放时即使 `Event.ID` 变化也不会重复发送。
- `Effect.Seq` 就是原事件的 spool `Seq`；排序键是 `(ShardKey, Seq, Ordinal)`，不要另用 per-effect 计数器。
- `handlerID` 必须是稳定标识（插件名 + matcher 声明 ID），不能用指针/运行时序号；否则重载后会重复发送。`Ordinal` 必须由 handler 的确定性 emit 顺序产生（遍历 map 要先排序）。
- 同 chat FIFO；同事件内按 `Ordinal`，跨事件按 `Seq`；有界重试（默认 3 次/30s）后进 DLQ 并继续，避免 head-of-line 阻塞。
- 多效果只保证同 `GroupID` 有序；不做跨效果原子性；部分失败可观测、可重试。
- handler 在 emit 后返回 error/panic：已 emit 的效果仍然发送（副作用已发生），错误只影响日志/DLQ。
- `Outbox`：`Enqueue(Effect)` 按 `ShardKey` 入队，同 shard FIFO、跨 shard 并行；以 `DedupKey` 去重；有界重试（`MaxAttempts`）后进 DLQ。`Runtime.Emit` 优先写 outbox，没有 outbox 时才直接 `Sink.Send`。
- 持久化 outbox：`fileoutbox.Enqueue` 在返回前 fsync 效果帧；发送成功后追加 commit 帧；启动时重放未 commit 效果。它保证 at-least-once；崩溃发生在“已发送、未 commit”时会重发，跨重启的重复发送需要 gateway 用 `DedupKey` 再兜底。
- HA outbox：`redisoutbox` 每个 shard 一个 LIST（队首唯一可发送）、效果 JSON 独立 HASH、`active` ZSET 与 `turn` key。`Enqueue` 用 Lua 原子去重+写入；发送前 `renewTurn` 按 `epoch` fencing；commit/dead-letter 只弹出队首并原子删除效果；重试耗尽写入 Redis Stream DLQ。`Open` 只连接，`Start` 在拿到租约后由 `Runtime` 启动。它仍只保证 at-least-once，跨 owner 的重复发送需要 gateway `DedupKey`。
- 发送侧去重：`effect.DedupSend` 在 `Sink.Send` 前查 `SentStore`，成功后 Mark（默认 24h）；Redis 后端跨进程共享，standalone 用内存。它抑制“已发送但 commit 丢失”的重放；`Send→Mark` 之间崩溃仍可能重复。
- 账号级限流在 `Sink` 侧统一扣减；worker 不各自限流（D28）。

### 2.6 插件作用域：模型 C

```go
type Scope string

const (
    ScopeAccount Scope = "account" // 每账号一份（默认）
    ScopeNode    Scope = "node"    // 每进程一份
    ScopeCluster Scope = "cluster" // 全集群一份（leader/租约）
)

type Manifest struct {
    APIVersion string
    Name       string
    Version    string
    Scope      Scope
    Source     SourceKind // Builtin | Native | WASM | Process
    Isolation  Isolation  // InProc | Sandbox | Process
    Deps       []Dependency
    State      []StateKey
    Effects    []EffectKind
    Resources  ResourceClass
}
```

**作用域分配**：

| 插件类型 | Scope | 理由 |
|---|---|---|
| AI 对话/决策/会话 | Account | 会话、工具、权限按账号 |
| 命令、FSM、权限、冷却、反垃圾 | Account | 状态按账号/chat |
| storage（连接池）、HTTP client、metrics/logger/tracing | Node | 进程级共享 |
| scheduler、updater、broadcast 协调 | Cluster | 全集群唯一 |
| sendqueue 监控 | Node | 只看本节点 |

**依赖方向**（注册期校验，违反拒绝启动）：

| 依赖方 \ 被依赖 | Account | Node | Cluster |
|---|---|---|---|
| Account | ✅ 同账号 | ✅ | ✅ |
| Node | ❌ | ✅ | ✅ |
| Cluster | ❌ | ❌ | ✅ |

Node 插件如果需要账号行为，只能接收 `AccountRef` 参数，不能持有 Account 实例。

MVP 的跨 scope 依赖在 Host 启动时解析并注入 `Context.Services`；每个 Host incarnation
有进程内单调递增的 `Generation`，注入值同时记录在 `Context.Generations`。插件可在
运行期用 `Context.ResolveDep(name)` 重新解析，或用 `Context.DepStale(name)` 检测
leader/host 替换后的陈旧绑定；`Host.DependencyStatus` 暴露注入/当前 generation 与
stale 标记，admin/metrics 可见。`DynamicResolver` 在 leader 切换时原子替换 host。

**依赖解析**：`SetupContext.Resolve[T](name)` 在 `Prepare` 期解析并校验作用域；缺失、类型不符、方向非法都返回 error，不 panic；解析结果带 generation，依赖重载后重新解析或重新 `Prepare`。

**注册表是工厂**：

```go
type Factory func() *Descriptor

registry.Register("ai", ai.New) // 每个 scope 实例调用一次 New()
```

`New()` 必须无副作用、返回全新的描述符；不得在包级变量里保存可变状态（D-09）。v1 的 `p := &Plugin{}` 捕获模式只有在“每次实例化都调用 `New()`”时才安全。

**生命周期**：

```
Prepare(scope) → Activate(scope) → Deactivate(scope) → Teardown(scope)
```

- Account：拿到租约后 `Activate`，释放租约前 `Deactivate`；
- Node：进程启动后 `Activate`；
- Cluster：成为 leader 后 `Activate`，失去 leader 后 `Deactivate`；
- `Prepare` 不得连接、起定时器、发消息、写业务状态。

**Source 与 Isolation 的合法组合**：

| Source | Isolation | 说明 |
|---|---|---|
| `Builtin` / `Native` | `InProc` | 编译期链接，可信代码 |
| `WASM` | `Sandbox` | wazero + 资源配额 |
| `Process` | `Process` | 独立二进制 + RPC |

**原生插件契约**：

- 编译期链接、同进程、可信；`Source: Native` 必须 `Isolation: InProc`；
- 不承诺 CPU/内存/panic 隔离；不可信代码只能走 `WASM` 或 `Process`；
- `Resources` 对 InProc 只能做超时/并发限制，不能强制 CPU/内存配额；
- 禁止可变包级状态；以文档 + Review + 可选 AST 检查约束；
- 多租户 SaaS 模式下第三方原生插件默认不允许；是否开放见 Open Question Q6。

### 2.7 状态存储

核心用窄接口，插件用带命名空间的 `StateStore`；底层共享一个 KV 实现（内存/Redis/PG）。

```go
type LeaseStore interface {
    Acquire(ctx context.Context, key string, ttl time.Duration) (Lease, error)
    Renew(ctx context.Context, l Lease) error
    Release(ctx context.Context, l Lease) error
    Watch(ctx context.Context) (<-chan Assignment, error)
}

type DedupStore interface {
    Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) // true = 首次
}

type OutboxStore interface {
    Append(ctx context.Context, e Effect) error
    Commit(ctx context.Context, dedupKey string) error
    Replay(ctx context.Context, shard ShardKey) (<-chan Effect, error)
}

type SessionStore interface {
    Get(ctx context.Context, key string) ([]byte, error)
    Put(ctx context.Context, key string, v []byte) error
    CAS(ctx context.Context, key string, old, new []byte) (bool, error)
}

type StateStore interface { // 插件可见，带命名空间
    Get(ctx context.Context, key string) ([]byte, error)
    Put(ctx context.Context, key string, v []byte, opts ...Opt) error
    CAS(ctx context.Context, key string, old, new []byte) (bool, error)
    Delete(ctx context.Context, key string) error
    List(ctx context.Context, prefix string, limit int) ([]KV, error)
}
```

- 状态键格式：`{scope}/{tenant}/{account}/{partition}/{plugin}/{key}`；
- 共享存储是真相，owner 本地只做缓存；权限/配置用版本号失效；
- 只保证单 key 线性一致与 CAS；跨 key 事务通过 outbox + 幂等实现，不引入分布式事务。

### 2.8 被动回复策略

```go
type ReplyPolicy struct {
    OnExpired  ExpiredAction // Fail | FallbackActive | Drop
    MaxAge     time.Duration // 只能比平台上限更严
    MaxReplies int
    Fallback   *OutboundTemplate
}
```

- 平台 `Capabilities` 声明硬上限（QQ 5 分钟/5 条、Discord interaction 3s ack、Telegram 无被动窗口）；
- 账号配置只能收紧，不能放宽；
- `Sink`/ticket store 返回 `effect.ErrReplyWindowExpired`；outbox 按 `reply_policy` 处理：`Fail` 直接 DLQ，`FallbackActive` 清除 `ReplyTo` 改写为主动消息后重试一次；
- 默认 `Fail`；`FallbackActive` 必须显式开启，并受主动消息配额/风控约束；
- 指标：`effect_expired_total{platform, policy}`。

### 2.9 版本与兼容

| 契约 | 机制 |
|---|---|
| wire Event | `schema` + JSON + golden tests；只增不改 |
| 插件 API | Go module major version；Manifest `APIVersion` 仅诊断 |
| WASM ABI | `plugin_abi_version` + capability negotiation；不兼容直接拒绝加载 |
| 配置 | `version` + migration + 回滚 |
| 数据 | 命名空间带版本前缀 + 迁移任务 |

## 3. 合并后的接口骨架

```go
type AccountManager struct {
    Leases   LeaseStore
    Spools   SpoolFactory
    Registry *PluginRegistry
}

type AccountRuntime struct {
    Account AccountRef
    Sources []Source // 平台级 shard，通常 1 个
    Spool   Spool
    Sink    Sink
    Engine  *Engine
    Chats   *ChatRunnerSet
    Plugins *PluginHost
}

type ChatRunnerSet struct { /* 每 chat 一个串行 actor */ }

type PluginHost struct {
    Account  *AccountRef // Node/Cluster 为 nil
    Scope    Scope
    Emitter  Emitter
    State    StateStore
    Config   ConfigView
    Services ServiceResolver // 只解析更宽作用域的依赖
}

type NodeRuntime struct { Plugins *PluginHost }
type ClusterRuntime struct { Plugins *PluginHost; Lease Lease }
```

`AccountRuntime` 只持有 Account 作用域的 `PluginHost`；Node/Cluster 实例由进程级 runtime 持有，Account 插件通过 `Services` 解析后使用。

## 4. 后果与取舍

**收益**

- 单账号 HA 不需要 chat 分片；多账号是自然的放置问题；
- 单机可退化为 `standalone`，不强制 Redis/NATS；
- 原生插件保持性能与编译期类型安全；
- 事件/效果契约预留 A2，未来不用重写。

**代价**

- 单账号吞吐受单进程上限；热 chat 会阻塞该 chat；
- 跨节点 HA 默认多一次远程写（spool），200 延迟增加；
- Account 作用域插件实例数 = 账号数 × 插件数，需要资源预算；
- Manifest/作用域/依赖方向增加注册期复杂度；
- 原生插件是可信代码，没有真正的隔离。

**风险**

- 原生插件包级状态导致跨账号串数据；靠 Review/AST 检查，不能完全杜绝；
- 跨节点 webhook 路由依赖 LB/VIP；两个 owner 同时收到时靠 dedup 兜底；
- 旧 owner 失联但未 self-fence 时，平台可能仍把消息发给它；需要 epoch + readiness 双保险；
- 远程 spool 后端故障会直接阻塞 webhook；需要 503 降级和告警。

## 5. 验收

| 编号 | 场景 | 预期 |
|---|---|---|
| AT-01 | `mode: node` + `spool: local` | 启动期拒绝，错误信息给出合法组合 |
| AT-02 | webhook 在 `Append` 前崩溃 | 客户端收不到 200，平台重投；不丢 |
| AT-03 | webhook 返回 200 后、`Commit` 前 kill -9 | 重启后 `Replay`；不丢、不重复回复 |
| AT-04 | 同一 webhook 重投 3 次 | 只写一条 spool；只产生一个 Effect |
| AT-05 | 两个节点同时收到同一事件 | 共享 `DedupStore` 只允许一个 claim |
| AT-06 | owner 租约丢失超过 grace | 旧 owner 停止 intake/发送，readiness 变红 |
| AT-07 | 备机 `Prepare` 后、未 `Activate` | 不连接、不起定时器、不发消息 |
| AT-08 | Account 插件读另一个账号的状态 | 命名空间隔离；读不到 |
| AT-09 | Node 插件声明依赖 Account 插件 | 注册期拒绝 |
| AT-10 | Cluster 插件在两个节点启动 | 只有 leader 的实例 `Activate` |
| AT-11 | 同 chat 两条消息触发 FSM 连续转移 | 串行；状态不丢不重 |
| AT-12 | 被动票据过期，策略 `Fail` / `FallbackActive` | 分别返回 typed error / 转主动消息；指标正确 |
| AT-13 | planned handover：Stop 排空后释放租约 | 备机 Acquire 成功；无重复回复；drain 快时 <2s |
| AT-14 | crash takeover（kill -9） | 接管时间 = `TTL + poll`；不承诺 <2s；不丢已 ack 事件 |
| AT-15 | 续租短暂失败后恢复 | grace 内不 self-fence；超过 grace 才停止 |
| AT-16 | 接管后的 claim key | 使用新 lease epoch；旧 claim 不会抑制重放 |
| AT-17 | Stop 期间仍有在途效果 | 先 drain 再 release；租约在 drain 期间保持有效 |
| AT-18 | `mode: node` + 本地 fileoutbox | 启动期告警 HA 效果窗口；要求共享 outbox 才能承诺 no-loss |

## 6. 开放问题决议

> 以下决议已全部接受，可直接进入实现计划。

| # | 问题 | 决议 | 状态 |
|---|---|---|---|
| Q1 | 远程 spool 默认驱动 | Redis Streams 默认；NATS JetStream 可选；PG 后续 | 已接受 |
| Q2 | 账号/Cluster lease 后端 | `process/standalone` 默认 Redis；`mode: node` 默认 etcd/K8s Lease | 已接受 |
| Q3 | A2 触发与 chat 分片 | 手动开启；chat 为 shard；rendezvous + bounded loads | 已接受 |
| Q4 | 插件包级状态 AST 检查 | 可选 `tools/pluginlint`，先扫一方插件目录 | 已接受 |
| Q5 | Node/Cluster 注册聊天命令 | 不允许；命令一律 Account 作用域 | 已接受 |
| Q6 | SaaS 第三方原生插件 | 禁止；只允许 WASM/Process | 已接受 |
| Q7 | Node/Cluster 注入中间件/后台任务 | 可选接口 + `AccountRegistry` + 不可变快照 | 已接受 |

### 6.1 Q1：默认 Redis Streams，NATS/PG 作为可选

**决定**：`spool.driver` 默认 `redis-stream`。

理由：

- Redis 同时覆盖 spool、dedup、lease、session，HA 部署只多一个依赖；
- Streams 天然支持 `XADD`/`XRANGE`/`XTRIM`、ID 单调、按 ID 重放；
- Lua 可以把“Receipt 去重 + Seq 分配 + XADD”做成一个原子操作；
- Redis Cluster 下用 `{a:<account>}` hash tag 保证同账号 key 同槽。

实现要点：

```lua
-- 所有 key 使用同一个 hash tag {a:<account>}，且必须全部放进 KEYS。
-- KEYS[1] = dedup:{a:<account>}:{receipt}
-- KEYS[2] = seq:{a:<account>}
-- KEYS[3] = stream:{a:<account>}
-- 返回 {duplicate, seq, stream_id}
local existing = redis.call('GET', KEYS[1])
if existing then
  local id, seq = string.match(existing, '^(.*)|(%d+)$')
  return {1, tonumber(seq), id}
end
local seq = redis.call('INCR', KEYS[2])
local ok, id = pcall(redis.call, 'XADD', KEYS[3], '*', 'seq', seq, 'payload', ARGV[2])
if not ok then
  redis.call('DECR', KEYS[2]) -- 只留下 seq 空洞，不留下 dedup 记录
  return redis.error_reply(id)
end
local setok = pcall(redis.call, 'SET', KEYS[1], id .. '|' .. seq, 'PX', ARGV[1])
if not setok then
  redis.call('XDEL', KEYS[3], id)
  redis.call('DECR', KEYS[2])
  return redis.error_reply('dedup set failed')
end
return {0, seq, id}
```

- 写入顺序是 `INCR → XADD → SET`；只有 `SET` 失败才需要 `XDEL + DECR` 补偿。不要在 `XADD` 失败时删 dedup——此时 dedup 还没写。
- 读取用自定义 `XRANGE`/`XREAD` 游标，不用 `XREADGROUP`/`XAUTOCLAIM`：一个账号只有一个 owner，PEL 会和 `Commit` 形成第二套真相。
- `commit:{account}` 只存**连续水位**；乱序提交的 Stream ID 进 `done:{account}` ZSET。replay = `XRANGE (commit, +]` 减去 done；`Commit` 幂等。
- 保留：`XTRIM MINID ~ (commit - audit_window)`，以 commit 为界，不用 `MAXLEN`。
- Redis Cluster：所有 key 同一个 `{a:<account>}` hash tag；不得用 ARGV 拼 key。
- 持久化：Redis ≥ 6.2，`maxmemory-policy noeviction`；`appendfsync everysec` 起步，`strict` 用 `always` + `min-replicas-to-write 1`；`WAIT`/副本确认必须与 `EVAL` 在同一连接。
- NATS JetStream 作为高吞吐可选驱动；PG 作为“已有 PG”部署的可选驱动。
- 不把 Redis 当唯一真相的强一致存储，跨节点正确性靠 lease/fencing（见 Q2）。

### 6.2 Q2：默认 Redis lease，`strict` 用 etcd/K8s

**决定**：`ha.profile` 分两档。

| profile | lease | spool | 适用 |
|---|---|---|---|
| `standard` | Redis `SET NX PX` + `INCR` epoch | Redis Streams | `standalone` / `process`，可接受 Redis failover 的极小窗口 |
| `strict` | etcd Lease 或 K8s Lease | Redis Streams | `mode: node` 默认；要求账号所有权线性一致、不能接受双 owner |

- `standard` 不实现 Redlock；用单 key `SET NX PX` + self-fence + effect epoch。Redis 主从切换可能丢 lease，必须靠 fencing 拒绝旧 owner 的 effect。
- `strict` 用 etcd `Grant/KeepAlive` + key `CreateRevision` 作为 epoch，或 K8s `Lease.leaseTransitions` 作为 epoch；lease 失联立即 self-fence。K8s 实现用薄 in-cluster REST client（`coordination.k8s.io/v1`，不引 client-go），ServiceAccount 需要 leases 的 get/create/update 权限。
- Cluster singleton（cron/updater）复用同一 lease 后端；job 必须幂等。
- **`mode: node` 默认 `strict`**；如果要用 Redis lease，必须显式 `profile: standard` + `lease.allow_unsafe_redis: true`，启动时告警“Redis failover 可能短暂双 owner”。
- 一体化候选：NATS JetStream 的 Stream + KV 可以同时承载 spool/lease，少一个依赖；但 KV 的 TTL/CAS/fencing 语义需要单独验证，MVP 不默认。

```yaml
ha:
  mode: node
  profile: strict          # mode: node 默认 strict；process/standalone 默认 standard
  lease:
    backend: etcd          # strict: etcd | k8s；standard: redis
    endpoints: ["https://etcd-1:2379"]
    ttl: 10s
    renew: 3s
    self_fence_grace: 5s
  spool:
    backend: remote
    driver: redis-stream
```

```yaml
# 显式降级到 Redis lease（跨节点双 owner 窗口由 fencing 兜底）
ha:
  mode: node
  profile: standard
  lease:
    backend: redis
    allow_unsafe_redis: true
```

### 6.3 Q3：A2 手动开启，chat 为 shard，rendezvous + bounded loads

**决定**：

- `a2.enabled: false` 默认；按账号手动开启，不做自动扩缩；
- shard 单位是 **chat**：`ShardKey = tenant/platform/account/chat`；
- 分配算法用 rendezvous hashing（HRW），按 worker 容量加权；用 bounded loads 限制单 worker 的 shard 数/负载偏移；
- 触发条件只作为“建议开启”的指标：账号事件队列等待 p99、CPU 饱和度、每账号消息速率；不自动改配置。

注意：如果单账号的负载集中在**一个热 chat**，A2 不会提升吞吐（chat 不可再拆）；这种情况只能优化 handler 或降级。

```yaml
a2:
  enabled: false
  algorithm: rendezvous
  max_load_skew: 1.5
  max_shards_per_worker: 256
```

### 6.4 Q4：可选 `tools/pluginlint`，先扫一方插件

**决定**：

- 新增 `tools/pluginlint`（`go/analysis`），检查包级可变状态与 `init()` 副作用；
- 先扫 `builtin/**` 与 `cmd/bot/plugins/**`；第三方插件可选接入；
- CI 以 `make lint-plugins` 单独运行，不阻塞主 CI；稳定后再并入；
- 规则：
  - 禁止包级 `var` 为 `map`/`slice`/指针/`chan`/可变结构体；
  - 允许 `error`、`*regexp.Regexp`、函数值、`const`、`sync.Once` 等只读/安全类型；
  - 例外用 `//pluginlint:allow <reason>` 标注并说明理由；
  - 禁止在 `init()` 里注册命令/启动 goroutine/改全局状态；用显式注册表。

局限：AST 只能覆盖包级变量与直接 `init()` 副作用，无法发现全局 HTTP client、logger、第三方库内部单例；Review 仍然是主防线。

### 6.5 Q5/Q6：命令作用域与 SaaS 边界

- **Q5**：Node/Cluster 插件不允许注册聊天命令。命令、别名、帮助、权限都按账号隔离；Node/Cluster 需要触达用户时，通过 `AccountRegistry` 产出 effect，或由 Account 插件适配成命令。
- **Q6**：SaaS/多租户模式禁止第三方原生插件；只允许 WASM/Process。原生插件是 host 代码，租户无法编译，也不应获得跨租户内存权限。单租户可信部署可以继续用原生。

### 6.6 Q7：Node/Cluster 注入中间件与后台任务

**决定**：用可选接口 + `AccountRegistry`，不引入全局可变中间件注册表。

```go
type EngineMiddlewareProvider interface {
    Middlewares() []core.Middleware // 只读快照
}

type BackgroundProvider interface {
    Start(ctx context.Context, accounts AccountRegistry) error
}

type AccountRegistry interface {
    List() []AccountRef
    Get(AccountRef) (*AccountHandle, bool)
    Emit(AccountRef, Effect) error
}
```

- `AccountManager` 创建 `AccountRuntime` 时，把 Node 的 `Middlewares()` 快照组合进 engine；
- 账号增删时只对新 engine 应用快照；变更走 generation/COW，不直接改运行中的 engine；
- Cluster 任务通过 `AccountRegistry` 找账号/发 effect，不持有 `AccountRuntime` 指针；
- Account 插件不能反向依赖 Node/Cluster 的账号实例；只能解析服务。

## 7. 变更记录

| 日期 | 变更 |
|---|---|
| 2026-12-11 | 初稿：A1、两阶段入站、HA 配置矩阵、Scope 模型 C、原生插件契约、ReplyPolicy |

