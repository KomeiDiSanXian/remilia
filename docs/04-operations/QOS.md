# QoS、配额与公平调度（#241）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文说明 v2 节点上多账号共享 Redis spool/outbox 时的公平调度、事件优先级与
入口配额。目标是让一个 noisy account 或 noisy shard 不能无限推迟其他账号/
shard，并让交互命令在批量流量下仍然得到响应。

相关背景：#210（固定 `2*Workers` 扫描窗口导致 shard 饿死）、#213（spool 配额）、
#236（drain/handover）。本文只描述运行期行为，不改变 spool/outbox 的
at-least-once 与 commit 水位语义。

## 1. 术语与边界

| 术语 | 含义 |
| --- | --- |
| account | `tenant/platform/account`；每个账号有独立 Runtime、chat worker 与令牌桶 |
| shard | Redis outbox 的效果分片（`effect.MakeShardKey`，通常按 chat） |
| chat | `ChatRunnerSet` 的串行单元；同一 chat 的事件必须有序 |
| interactive | 命令/交互类事件，目标是低延迟 |
| bulk | 批量、通知、成员变动等可延后事件 |

节点上真正共享的是 Redis、CPU 与网络。账号 Runtime 之间没有全局 worker 池，
因此**跨账号公平**由两点保证：

1. 每个账号的入口令牌桶限制它占用共享 Redis/入口带宽的比例；
2. 每个账号有独立的 source/dispatch/chat worker，不会排队在另一个账号的
   handler 后面。

**账号内部公平**由 Redis outbox 的 shard 加权轮询与 chat 的两档优先级队列保证。
`qos.weights` 作用于 outbox shard（键可以是完整 shard key 或 chat ID），不是
账号权重。

## 2. 配置与默认值

```yaml
qos:
  enabled: true             # 公平调度总开关；false 退回旧批处理且配额不生效
  workers: 8                # Redis outbox 并发 shard 数
  default_weight: 1         # 未配置权重时的 shard 权重
  weights:                  # shard 权重表：完整 shard key 或 chat ID
    "123456": 4
  max_batch: 64             # 单个 shard 一轮最多处理的效果数
  shard_idle_ttl: 5m        # 未观测 shard 的淘汰安全窗口
  dispatch_batch: 32        # 单个 chat 一轮最多处理的事件数
  interactive_weight: 4     # interactive:bulk 调度权重
  bulk_weight: 1
  per_second: 0             # 每账号入口令牌桶速率；0 关闭速率限制；必须为有限非负值（拒绝 NaN/±Inf 与 burst 溢出）
  burst: 0                  # 令牌桶容量；0 时取 max(1, ceil(per_second))（ceil 溢出时归一化饱和到 MaxInt）
  daily_quota: 0            # 每账号每天（UTC）入口条数；0 不限制
  over_quota: wait          # wait | reject
```

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `true` | 关闭后 Redis outbox 使用 #210 的旧分页批次，入口配额也不生效 |
| `workers` | 8 | 同时处理的 outbox shard 数；与 `max_batch` 共同决定吞吐 |
| `default_weight` | 1 | shard 没有显式权重时使用 |
| `weights` | 空 | shard key / chat ID → 权重（1–1000）；越大越常被调度 |
| `max_batch` | 64 | 单个 shard 单轮效果数上限；用尽后重新排队 |
| `shard_idle_ttl` | 5m | 超过该时间未在 active 集合中观测到就淘汰 |
| `dispatch_batch` | 32 | 单个 chat 单轮事件数上限；用尽后让出 worker |
| `interactive_weight` | 4 | interactive 每轮获得的调度信用 |
| `bulk_weight` | 1 | bulk 每轮获得的调度信用 |
| `per_second` | 0（关闭） | 每账号入口令牌桶补充速率；有限非负值，NaN/±Inf 被拒绝（`#681`），`ceil(per_second)` 必须不超过 `int` 上限 `MaxInt`（#895） |
| `burst` | 0 | 令牌桶容量；0 时自动取 `max(1, ceil(per_second))`；`ceil` 超过 `MaxInt` 时 `Normalize` 饱和到 `MaxInt`，`Validate`/`NewLimiter`/`--check` 拒绝该配置（#895） |
| `daily_quota` | 0（关闭） | 每账号每个 UTC 日允许的入口条数 |
| `over_quota` | `wait` | `wait` 阻塞等待；`reject` 立即返回 `ErrQuotaExceeded` |

配置校验在 `--check`/热加载阶段完成：负值/负零、`qos.per_second` 的非有限浮点
（`.nan`/`.inf`/`-.inf`）、`ceil(per_second)` 超出 `int` 上限 `MaxInt` 的溢出速率、
`burst` 没有 `per_second`、非法 `over_quota`、非法时长都会拒绝启动。
`burst: 0` 的自动值使用 `max(1, ceil(per_second))`；`Normalize` 对超大有限速率
饱和到 `MaxInt` 而不发生 `int` 溢出回绕，`Validate` 使用同一上界显式拒绝。
`qos.enabled: false` 时其余字段仍会校验，避免重新开启后行为突变。
库调用方直接构造 `qos.NewLimiter`/`qos.Config.Validate` 也会独立拒绝非有限
`per_second` 与溢出速率，不会静默关闭限流、绕过配额或产生截断后的 burst。

## 3. 公平调度（Redis outbox shards）

### 3.1 算法

开启后 `dispatchOnce` 不再固定扫描前 `2*Workers` 个 shard，而是：

1. **增量发现**：每个调度周期只 `ZRANGE` 一页 active 集合（64–512 个），
   注册到平滑加权轮询（SWRR）调度器；一轮扫描结束后用 `Retain` 删除已经
   不在 active 集合里的 shard。
2. **加权选择**：只给本轮真正可调度的 shard 增加 `weight` 信用，选择信用最高
   的 shard 并减去本轮总权重。等权时就是严格轮转；`weights: {"123456": 4}`
   时该 shard 每 5 次获得 4 次。
3. **批次上限**：worker 单轮最多处理 `max_batch` 条效果；用尽后 shard 留在
   active 集合，下一轮继续。记录本身不删除、不跳过，commit 水位语义不变。
4. **退避不占信用**：in-flight 或重试退避未到期的 shard 被 `skip`，不累计
   信用，恢复后不会获得突发补偿。
5. **空 shard 不占轮次**：worker 发现 list 为空时执行 `emptyShardScript` 并从
   调度器移除；扫描结束的 `Retain` 也会清理已消失 shard。

### 3.2 饥饿上界

设可调度 shard 的权重和为 `W = Σw_i`，单轮批次上限为 `B = max_batch`：

- 任意连续 `W` 次调度中，每个 shard 至少被选中一次（SWRR 性质）；
- 一个就绪 shard 的等待上界是 `W` 次调度，即 **`W × B` 条效果**；
- 等权、`N` 个 shard 时等待上界是 `N × B` 条效果（`N=4, B=64` → 256 条）；
  当 `N <= workers` 时等价于 `workers × max_batch`，当 `N > workers` 时单轮只能
  服务 `workers` 个 shard，因此上界随活跃 shard 数线性增长。

这正是 #210 的回归保证：退避或巨大积压的 shard 不再把后面的 shard 挤出
扫描窗口。新增 `shard_idle_ttl` 只用于清理异常残留，不参与上界计算。

注意：上界针对“仍在 active 集合中的就绪 shard”。某个 shard 被排空后会立即
移出调度集合，此后其他 shard 连续获得轮次是正常行为，不是饥饿；同样，SWRR
只保证权重比例的长期公平，不要求相邻轮次严格交替（等权两 shard 的稳态序列
是 A/B 交替，但新 shard 加入时的 credit 相位可能让它先等一轮）。

### 3.3 吞吐与发现延迟

- 每轮最多派发 `workers` 个 shard，每个最多 `max_batch` 条，因此单轮吞吐上限
  是 `workers × max_batch`。
- active 集合大于一页时，新 shard 需要若干轮才会被发现；发现延迟最多为
  `ceil(active_shards / page_size) × poll_interval`。极端大集合（> 10 万活跃
  shard）应同时提高 `workers` 或缩短 `outbox.poll_interval`（当前为内部默认
  200ms，不在 `qos` 中暴露）。

## 4. 优先级：interactive vs bulk

### 4.1 分类规则

`qos.ClassOf` 使用廉价、保守的分类（解码后判断，不额外解析命令行）：

| 条件 | 类别 |
| --- | --- |
| `interaction`、`request`、`private_message` | interactive |
| `group_message`/`guild_message` 且 `caps.directed_at_bot`（@ 机器人） | interactive |
| 首条文本段以 `/` 或 `!` 开头 | interactive |
| 其他（notice、reaction、成员变动、消息编辑/撤回、system 等） | bulk |

插件自定义命令前缀不在内置规则内；这类事件会按 bulk 调度。需要严格优先级时
可以让命令走独立 chat，或调大 `interactive_weight`。

### 4.2 两档调度与上界

`ChatRunnerSet` 维护 interactive/bulk 两个就绪 FIFO：

- 两档各自维护当前周期的剩余信用，初始分别为 `interactive_weight` 与
  `bulk_weight`；两档都持续就绪时按
  `interactive×interactive_weight, bulk×bulk_weight` 的周期顺序选择，
  周期信用耗尽后重置（默认 4:1，即 4 个 interactive 后 1 个 bulk）；
- 任一档为空时只选择非空档并重置周期信用：空队列不会被信用阻塞，空闲容量
  不会浪费，也不会在空闲期间积累信用或在恢复后压迫另一档；
- 单个 chat 单轮最多处理 `dispatch_batch` 条，然后重新排到对应队列尾部。

因此稳态（两档都持续积压）下权重比例严格为
`interactive_weight:bulk_weight`（#895）：

- **interactive 相对 bulk**：周期从 interactive 段开始；interactive 保持就绪时
  最坏只在当前周期的 bulk 段等待 **`bulk_weight` 个 bulk 轮次**
  （默认 1 个，即 ≤ `1 × dispatch_batch` 条事件），bulk 的积压长度不影响它；
  若同时有多个 interactive chat 排队，它们之间仍是 FIFO（同优先级不做插队）；
- **bulk 相对 interactive**：最多等待 `interactive_weight` 个 interactive 轮次
  （默认 4 个，即 ≤ `4 × dispatch_batch` 条事件）进入 bulk 段，随后连续获得
  `bulk_weight` 个轮次；bulk 不会被饿死；
- 多 worker（`chat_workers` 默认 16）时按并发度放大，但同一 chat 仍严格串行，
  不会因为优先级打乱事件顺序。

### 4.3 慢消费者

慢消费者由两个批次上限共同约束：

- `dispatch_batch`：一个 chat 的 handler 再慢，也只占一个 worker 的一轮；
- `max_batch`：一个 outbox shard 的发送再慢，也只占一个 outbox worker 的一轮。

`remilia_v2_account_queue_age_seconds` 持续升高说明 handler/outbox 慢于入口；
此时应先看 `remilia_v2_outbox_*`/`remilia_v2_spool_pending`，再考虑调小
`dispatch_batch`/`max_batch` 或增加 worker。

### 4.4 满队列隔离与准入积压（#638）

`dispatchLoop` 是账号内共享的单循环，不能因为某一个 chat 的待处理队列已满而
阻塞在 `SubmitWaitClass` 上：

- 无积压时 `dispatchOne` 走非阻塞 `SubmitClass` 快速路径；
- 目标 chat 队列已满（`ErrQueueFull`）时，事件进入该 chat 专属的 FIFO
  admission 队列，由该 chat 自己的 waiter 在后台调用
  `SubmitWaitClass` 等待空位；共享 `dispatchLoop` 继续处理其他 chat 的事件，
  其他 chat / interactive 事件不会被队头阻塞；
- 每个 chat 同时最多一个 waiter，后续同一 chat 的事件追加到该 chat 的
  FIFO 尾部，因此 **同一 chat 的事件顺序不变**（仍严格串行、FIFO）；
- pending admission 总量由 `max(1024, dispatch_queue_size × 4)` 约束；达到上限时
  `dispatchLoop` 暂时停止消费后续事件形成有界背压。已经 append 到 spool 的
  事件保持未提交，进程重启/回放可重新处理（at-least-once，不静默丢事件）；
- 事件只有在真正交给 chat 队列后才计入 `dispatched`、`interactive/bulk`
  并触发 `PublishEvent`；`QoSStatus` 暴露 `admission_pending` 与
  `admission_waiting_chats`（`GET /api/v1/accounts` 的 `qos` 字段）用于观察
  积压。通道 age/队列等待直方图仍按 spool 入队时间统计；
- `Drain` 在 dispatch 阶段同时等待 dispatch 队列与 admission 队列清空（受
  ctx 限制，可重试）；`Stop` 取消 admission waiter，把尚未交给 chat 的事件
  留在 spool pending 并释放其 worker-side dedup claim，保证重启后可重放；
- 单个 chat 满队列期间只占用自己的队列容量与一个 admission waiter goroutine，
  不占用其他 chat 的队列或 worker 名额；当慢 handler 结束、队列出现空位时，
  `ChatRunnerSet` 用广播式空位信号唤醒对应 waiter，积压按原 FIFO 顺序排空。

`ChatRunnerSet.Pending()`/`WaitIdle` 使用锁内 O(1) 的 `active + queued` 计数器，
不再随 active chat 数扫描 `queues` map（#639）；单账号高 chat 并发下的分派与
等待成本不随 chat 数线性增长。

## 5. 入口配额

### 5.1 语义

- 每个账号一个令牌桶：按 `per_second` 补充，容量 `burst`；
- 可选 `daily_quota`：按 UTC 日累计入口条数，跨日零点重置；
- 检查点在 `spool.Append` **之前**；被拒绝的 delivery 不会写入 spool；
- `BuildRuntimeWithOptions` 在构造传输适配器前按 `over_quota` 模式用
  `qos.GuardedSpool` 包装账号 spool，并把**同一个** guard 同时交给 runtime
  与直接 append 的 webhook 适配器（OneBot http_post、Telegram/Satori/QQ/
  WeChat webhook、Discord interactions）；runtime 收到同一 receipt 时只做
  内层去重，不再重复扣配额（#533）；
- 配额是**进程/租约 owner 级**的：handover 后新 owner 的令牌桶从满额开始，
  计数不跨节点共享（入口反压仍是端到端的）。

### 5.2 wait 与 reject

`over_quota: wait`（默认）：

- 直接 append 的 webhook 适配器在返回 2xx 前阻塞在 `GuardedSpool.Append`
  的配额等待中；请求 context 取消/超时返回 `Append` 错误并映射为 503，不会
  提前返回成功或留下未处理记录；
- runtime 拉取型入口同样在 `spool.Append` 前阻塞等待令牌；等待期间不再从
  source 读取，平台适配器的有界队列填满后自然形成端到端反压；
- **不会丢事件**，at-least-once 保持；每次等待序列只记一次 throttled。

`over_quota: reject`：

- 立即返回 `*qos.QuotaError`（`errors.Is(err, qos.ErrQuotaExceeded)`），
  并 Nack 当前 delivery；HTTP 入口映射为 503；
- 共享的 `GuardedSpool` 让直接 append 的 webhook 适配器在返回 204/200/
  deferred ACK 前就得到配额错误并返回可重试 503，不会出现平台已 ACK 但
  spool 记录一直 pending、等待重启回放的情况；
- 拉取型平台（Telegram polling）下一轮会重投；推送型适配器的 `Nack` 是
  no-op，事件可能丢失，只有平台侧重投才能找回；
- 需要严格保护后端、且平台支持重投时使用。

需要“失败即 503”的自定义非 runtime 入口，可以用
`qos.Guard(spool, limiter, account)`（reject）或
`qos.GuardWithMode(spool, limiter, account, qos.OverQuotaWait)` 包装 spool；
`transport/webhook` 会把任意 `Append` 错误映射为 503。

### 5.3 配额与优先级的关系

配额在解码之前执行，此时只有 account 维度，无法可靠区分 interactive/bulk。
优先级只影响**已进入 spool 之后**的调度顺序。因此：

- bulk 不能通过配额抢占 interactive 的调度名额；
- 若配额本身被 bulk 打满，interactive 的入口也会被限流（这是账号级硬上限）；
  需要区分时应给交互命令单独账号/机器人，或提高配额并依赖调度优先级。

### 5.4 持久化与 HA / fencing（#630）

- `BuildRuntimeWithOptions` 把账号 scoped `state.Store` 注入 `qos.NewLimiter(..., qos.WithState(st, fence))`；
  `daily_used`、令牌桶余量/上次填充时间、allowed/throttled/byReason 统计以
  `qos/bucket/<tenant>/<platform>/<account>` 记录在 `qos` namespace（`state.Scoped` 账号前缀内），
  每次入口判定使用 state CAS 原子更新。drain/resume/stop-start 或 lead 迁移后新 Runtime
  重建 Limiter 会读取同一记录，不再获得满额 burst/清零日配额。
- 记录携带 lease epoch：旧 owner 在租约丢失（`Owned=false`）时返回 `qos.ErrNotOwner`，
  epoch 低于记录值时返回 `qos.ErrStaleOwner`；旧/新 owner 并发写入由 CAS 串行化，
  不会超发配额。UTC 日切换确定性清零 `daily_used`，令牌桶按经过时间补充到 burst。
- `state.backend=memory` 时配额状态仅在进程内有效，drain/resume/重启都会重置，启动日志与
  doctor 会明确告警；需要跨重启/HA failover 连续配额时应配置 `state.backend=file|sqlite|redis`
  （node 模式要求 Redis）。
- 持久化记录损坏或状态后端读写失败时 fail closed（返回 `qos.ErrQuotaStateUnavailable`），
  不会静默放行或把配额重置为 0；重复读取统计（`Stats`）不修改记录。Redis 集成测试在
  未设置 `REDIS_URL` 时显式 skipped，由 CI service 执行。
- `qos` 是框架核心保留 state namespace（#673）：插件 Manifest 不得声明
  `state_namespaces: [qos]`（Manifest/Registry/pluginlint 拒绝），插件 `Context.State`
  访问 `qos` 或其前缀返回 `plugin.ErrStateNamespaceForbidden` 并写 `plugin.state.denied`
  审计；核心保留表与核心常量由漂移测试锁定，插件子命名空间/名称包含 `qos` 子串不受影响。

## 6. 指标与状态

Prometheus（labels 均含 `node`、`tenant`、`platform`、`account`）：

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `remilia_v2_account_throttled_total{reason}` | counter | 入口配额拒绝/等待次数；`reason=rate\|daily_quota`（含 webhook 直接 append 被拒绝；每次等待序列只计一次） |
| `remilia_v2_account_queue_age_seconds` | gauge | 最近一条已调度事件在 spool 中的等待时长 |
| `remilia_v2_event_queue_wait_seconds` | histogram | spool→handler 等待时间分布（桶 10ms–60s） |
| `remilia_v2_account_admission_pending` | gauge | 已解码但等待 chat 队列空位的事件数（#638，受 `max(1024, dispatch_queue_size×4)` 约束） |
| `remilia_v2_account_admission_waiting_chats` | gauge | 当前存在 per-chat admission waiter 的 chat 数（#638） |
| `remilia_v2_account_quota_tokens` | gauge | 当前令牌桶余量（仅启用配额时暴露） |
| `remilia_v2_account_quota_used_today` | gauge | 当前 UTC 日已放行入口条数 |
| `remilia_v2_events_by_class_total{class}` | counter | 按 interactive/bulk 分派的累计事件数 |

`GET /api/v1/accounts` 的每个账号包含 `qos` 字段：配额配置、令牌余量、当日
用量、throttled 明细、队列年龄与直方图、两档分派计数、以及 #638 的
`admission_pending`（已解码但等待 chat 队列空位的事件数）、
`admission_waiting_chats`（当前存在 admission waiter 的 chat 数）；
`dispatchLoop` 在某个 chat 满队列时不再全局阻塞。入口限流明细以
`Limiter.Stats` 为单一来源，与 `remilia_v2_account_throttled_total` 一致。

## 7. 运维调优

**一个账号拖慢其他账号**

1. 看 `remilia_v2_account_throttled_total`：如果该账号没有限流，先配置
   `per_second`/`daily_quota`；
2. 看 `remilia_v2_account_queue_age_seconds` 与 `spool_pending`：持续升高说明
   该账号 handler/outbox 慢，先排查下游平台限流，而不是继续加 worker；
3. 必要时把该账号的 `qos.weights` 调低（只影响它自己的 outbox shard 之间，
   不影响其他账号；跨账号请用配额）。

**交互命令变慢**

1. 确认事件被分类为 interactive（私聊、@、`/`/`!` 前缀）；
2. 看 `remilia_v2_events_by_class_total` 是否 interactive 占比异常低；
3. 检查是否所有 interactive 事件都挤在同一个 chat（同一 chat 必须串行），
   或多个账号共享同一平台限流；
4. 调大 `interactive_weight` 会增加 bulk 的等待轮次上限，调小 `bulk_weight`
   可缩短 interactive 在 bulk 段的最大等待轮次；真正有效的是降低 handler 耗时
   或拆分 chat。

**Redis outbox 积压**

1. 看 active shard 数与每个 shard 的积压；`max_batch` 过小会放大 Redis RTT，
   过大会让单个 shard 长时间占用 worker；
2. 默认 8 workers / 64 batch 适合大多数节点；大节点可同步提高两者；
3. `weights` 用于让重要 chat 获得更多发送机会，但总吞吐仍受 `workers` 限制。

## 8. 已知边界

- 入口配额状态按配置的 state 后端持久化（#630）：file/sqlite/Redis 支持跨进程重启与
  failover 连续；`state.backend=memory` 为进程内易失（启动日志告警）。spool/outbox 调度
  队列仍从当前持久队列重建，不影响至少一次语义。
- `qos.weights` 是 outbox shard 权重，不是账号权重；账号间公平依赖配额。
- active shard 的发现是增量的；极大的 active 集合会增加新 shard 的发现延迟，
  但不会让已发现 shard 超过第 3.2 节的上界。
- 每日配额按 UTC 零点重置，不是按自然日或滚动 24h。
- `enabled: false` 是回退开关：此时 `max_batch`/`weights`/配额都不生效，行为
  与 #210 修复后的旧实现一致。
