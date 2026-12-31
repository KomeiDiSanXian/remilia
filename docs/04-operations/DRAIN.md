# 账号 drain、放置与滚动升级（#236）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

本文描述 v2 的计划内账号移交（planned handover）：如何把一个热账号从当前节点迁走、
接管需要多久、哪些情况下会出现重复效果，以及节点放置策略和滚动升级步骤。

相关设计取舍见 `docs/notes/45-v2-drain-placement.md`。

## 1. 适用场景

- **滚动升级**：逐节点 drain 账号，再重启/替换进程，不需要等 `lease.ttl` 过期。
- **热迁移/缩容**：把某个账号从 A 节点移到 B 节点，A 节点继续服务其他账号。
- **维护窗口**：先 drain 再停进程，保证 spool 已提交、outbox 已发送完毕。

crash（kill -9、断电、网络分区）仍然走被动接管：`lease.ttl + reconcile 间隔`。
drain 不能替代 lease 的故障检测，也不承诺在崩溃场景小于 TTL 接管。

## 2. 状态机与执行顺序

```
running ──Drain──▶ draining ──排空成功──▶ drained ──Release+Stop──▶ stopped
                      │
                      └── ctx 到期/错误 ──▶ 保持 draining（partial drain）
```

1. **stop intake**：取消 source 读取循环；不再接收新连接/新 delivery。
   `Runtime.Ready()` 立即变为 false，`/readyz` 会让该账号不健康。
2. **排空 dispatch**：source 退出后关闭 `dispatch` 队列；已 durable 写入 spool 的事件
   继续进入 chat 队列，不因 source ctx 取消而丢弃。
3. **排空 chat**：等待所有 per-chat 队列和 in-flight handler 完成（`ChatRunnerSet.WaitIdle`）。
   期间 `Emit` 仍然可用，回复不会因为 drain 被拒绝。
4. **排空 spool**：等待 spool 权威 pending 归零；`Redis Stream` 通过共享 `PendingCount` 反映重启/接管前未提交条目，查询错误不会当作 0。handler 成功提交后才算处理完（#636）。
5. **排空 outbox**：等待 outbox 实现的可选 `effect.IdleWaiter`。
   - `MemoryOutbox`/`fileoutbox`：等待本进程待发送/重试项清空。
   - `redisoutbox`：等待本实例无在途 shard 且账号 active 集合为空；剩余共享积压由接任者继续。
6. **释放租约**：先停止并等待续租协程退出，再调用 `Release`（携带 `lease.Reason = "drained"`），不等待 TTL（#635）。
   etcd/K8s 的瞬态 KeepAlive/Revoke/PUT 错误保持可重试错误而不是 `ErrStale`；K8s Release 409 会重新 GET 校验同 owner/epoch 后重试，未确认的释放返回错误且不计 handover 成功。
   接任者下一次 `Acquire` 递增 fencing epoch；drain 结果记录释放前的 epoch 和预期 next epoch。
   并发 `startOne`/Reconcile 竞态由 drain 意图与 Start 后复查围栏（#637）：Drain 取消并等待启动清理后返回 stopped，不会误报 `ErrNotOwned` 或留下 active 账号。
7. **关闭资源**：`Runtime.Stop` 关闭 source/outbox/lifecycle。drain 期间续租保持有效，
   所以“排空 → Release”之间不会出现两个 owner。

### 部分 drain（ctx 到期）

`Runtime.Drain` / `Manager.Drain` 在 ctx 到期时返回类型化错误：

```go
res, err := mgr.Drain(ctx, account)
var incomplete *runtime.DrainIncompleteError
if errors.As(err, &incomplete) {
    // incomplete.Stage: sources | dispatch | chats | spool | outbox
    // res.SpoolPending / res.OutboxPending 是当时的积压
}
```

此时 intake 已停止、租约仍由本节点持有（不会误让接任者提前接管），运行时仍可：

- **重试 `Drain`**：从剩余阶段继续；已停止的 intake 不会恢复。
- **`Stop`**：放弃 handover，正常关闭进程；租约按正常 Stop 流程释放。

`drain_duration_seconds` 按每次尝试记录；`handover_total{result="incomplete"}` 也会计数。

> #626 起 drain 执行状态（phase/started/finished/error/pending）由 `Runtime` 独占并通过
> 不可变 `Runtime.DrainSnapshot()` 暴露；`AccountManager.Status()` / `Draining()` /
> `Drain()` 只查询该快照，不再保存第二份 phase/时间/错误。直接调用 `Runtime.Drain`
> 与通过 manager 观察在并发、abort、resume、重试的每个观察点保持一致。

### 进程关闭预算与并发 Stop（#565、#571）

`cmd/remilia` 收到退出信号后按阶段使用彼此独立的 context 预算，长度固定且不与前一阶段共享：

| 阶段 | 预算 | 到期行为 |
| --- | --- | --- |
| admin HTTP（含 SSE/pprof） | 5s | `Shutdown` 先优雅等待；到期或取消时强制 `Close` 活动连接并取消 handler 请求上下文 |
| 独立 pprof server | 5s | 同上，30s profile/trace 等长请求不会阻塞后续阶段 |
| `AccountManager.Stop` | 20s | 获得完整独立预算；超时/错误不会让租约释放收到已过期 context |

- `Runtime.Stop` 与 `AccountManager.Stop` 是一次共享清理（singleflight）：一旦 Stop 开始，所有并发调用者等待同一完成信号并观察相同结果/错误，不会在资源或租约仍活动时提前返回 `nil`；清理完成后重复调用返回同一结果且不重复执行关闭钩子。
- 每个调用者的 `ctx` 只限制其**等待时间**：调用者超时/取消会返回对应 `context` 错误，但不会中止正在进行的共享清理；其他调用者仍等待并观察清理最终结果。
- `AccountManager.Stop` 会尝试停止所有账号 runtime；即使某个账号停止失败或某个租约释放报错，也会继续逐一释放其余租约，每个租约使用独立的 5s 非过期有界 context，最后用 `errors.Join` 合并上报全部错误。租约释放发生在 Stop 报告成功之前。
- admin/pprof 阶段错误记录日志后继续后续阶段；manager 的停止/租约释放错误通过 `runWith` 返回，进程以非零退出码反映未释放资源。

## 3. 接管延迟与 fencing epoch

正常 drain 的接管时间由“排空耗时 + Release”决定，实测为亚秒级（测试断言 < 2s），
与 `lease.ttl` 无关。crash takeover 才是 `lease.ttl + reconcile 间隔`。

- Release 后租约记录被删除/置空；接任节点的 `Acquire` 得到 `epoch = drainedEpoch + 1`
  （单调递增后端，如 memory/file/redis）。etcd 使用 revision、k8s 使用
  `leaseTransitions`，具体值由后端定义，drain 结果中的 `next_epoch` 仅作提示。
- `remilia_v2_handover_total{result="success"}` 表示一次完整 handover。
- 旧 owner 的续租协程在 Release 前已取消；即使有一次在途 Renew，也只会在 Release
  后返回 `ErrStale`，不会产生第二个 owner。

## 4. 至少一次与重复窗口

语义仍然是 **at-least-once**：

- spool 记录只有在 handler 成功后才 `Commit`。drain 等待 pending 归零，因此正常
  drain 不会重放已处理事件。
- outbox 效果可能已经发送、但 commit 标记还没落盘时进程崩溃（尤其 file outbox），
  接任者会重发同一条 `DedupKey`。这是文档化的重复窗口。
- 干净 drain（Release 前 outbox 已 idle）不会进入该窗口；测试
  `TestDrainDuringTraffic` / `TestDrainHandoverFileLease` 断言效果恰好一次。

重复窗口上限由去重保留期决定，而不是 drain 本身：

| 组件 | 保留窗口 | 说明 |
| --- | --- | --- |
| gateway 发送去重 | 24h | 跨节点重复发送的最终兜底 |
| `MemoryOutbox.DoneRetention` | 24h | 进程内 done 标记 |
| `fileoutbox` | 24h（DoneRetention） | commit 帧 + 压缩保留 |
| `redisoutbox` | `DedupTTL`（默认 24h） | 共享 Redis 去重 |
| spool dedup | 后端决定 | Redis Streams / WAL replay |

交互按钮在跨重启/重载后的恢复（`AwaitChoice` 与 AI 审批等，#559）依赖共享 state
后端中的 schema 版本化 handler 描述符；drain 期间已持久化的待处理按钮可在新 owner
点击时恢复执行一次，但普通 `OnInteraction` 进程内闭包、无描述符旧 token、未加载
插件/工具与未注册 kind 仍返回 `no_handler` 安全拒绝（详见
[交互回调与按钮路由](./INTERACTIONS.md)）。drain/lease 仍保证同一事件只有一个活跃
owner；跨节点执行要求共享 state 后端，不提供任意闭包序列化。

因此“重复窗口”定义为：**发送成功与 commit 标记 durable 之间的崩溃窗口**，
重复消息最多出现一次（每条 `DedupKey`），并在上述保留期内可被下游去重。
drain 不改变这个窗口；它只是把窗口尽量缩小到“outbox 已 idle”。

## 5. 运维入口

### CLI

```bash
remilia drain -account default/onebot/10001 -config config.v2.yaml
remilia drain -account default/onebot/10001 -admin 127.0.0.1:8090 -token "$TOKEN" -timeout 30s
remilia drain-all --config config.v2.yaml --timeout 60s
remilia resume --account default/onebot/10001 --config config.v2.yaml
# 可选：--idempotency-key 让网络重试复用首次结果（#430）
```

CLI 通过 admin API 触发，不直接操作租约，避免绕过程序内“先排空再释放”的顺序。
退出码：`0` 成功、`1` drain 失败/超时（drain-all 为部分/全部失败）、`2` 用法或配置错误。
未传 `-token` 时会回退首条 `admin.tokens` operator/owner 命名 token。
`remilia top`（只读）与 `--json` 快照见 [TOP_TUI.md](./TOP_TUI.md)。

### Admin API

```http
POST /api/v1/accounts/{tenant}/{platform}/{account}/drain
Authorization: Bearer <admin.tokens token>
```

- 需要 `operator` 或 `owner` 角色；token/回环规则与其余端点一致，详见
  [写 API 与 RBAC](../02-user-guides/WRITE_API.md)。
- 支持 `Idempotency-Key`：重试同一个 key 会返回首次的 drain 结果，不会重复执行。
- 成功 `200`，返回 `runtime.DrainResult`（phase/epoch/next_epoch/duration/spool_pending）。
- `409`：账号不由本节点持有（`ErrNotOwned`）或 manager 已关闭。
- `408`：drain 超时（partial drain，可重试）。
- `500`：Release/Stop 等错误。
- 每次请求（含参数错误、401/403）都会写审计：默认
  `data/admin-audit.jsonl`，未配置 store 时退回 `[audit] {...}` 标准日志。

#430 追加两个受 RBAC/幂等/审计保护的运维端点和文档化流程：

```http
POST /api/v1/accounts/drain-all                 # operator：节点级 drain 本节点持有账号
POST /api/v1/accounts/{t}/{p}/{a}/resume        # operator：恢复已 drain 账号
POST /api/v1/placement/reload                   # owner：重载最新已接受配置的 placement 策略
POST /api/v1/placement/rebalance?dry_run=false  # operator：显式执行一次再平衡（默认 dry-run=true）
POST /api/v1/placement/rebalance                 # 也支持 JSON body {"dry_run":false}；query/body 冲突返回 400（#919）
```

- `drain-all` 按账号 key 升序依次执行既有 `Drain` 状态机，返回 `{results,count,errors?,error?}`；
  单个失败不阻塞其余账号，成功 `200`、超时 `408`、有失败 `500`、manager closed `409`。
- `resume` 仅允许恢复本节点期望配置中、当前处于 drained/stopped 的账号；未知账号 `404`、
  运行中/正在 draining 等非法转换或放置策略/容量拒绝 `409`、非法账号 `400`；失败不会
  影响其他账号，成功时立即尝试重新获取租约并返回 `result.owned/phase/epoch`。
- 两者都支持 `Idempotency-Key` 重放/冲突与审计动作 `drain_all`/`resume`；详见
  [WRITE_API.md](../02-user-guides/WRITE_API.md)。
- 只读视图 `GET /api/v1/placement`、`GET /api/v1/spool` 与 `remilia top` 可观测 drain/outbox/
  placement 状态；字段稳定性与完整示例见 [TOP_TUI.md](./TOP_TUI.md)。

### 插件保护

节点 Host 注入 `plugin.ServiceDraining`（`func() bool`）。updater 在任一账号处于
`draining` 时拒绝 `/update apply` 与 `/update rollback`，避免在 drain 窗口内重启。

## 6. 放置策略（placement）

配置示例：

```yaml
placement:
  node_labels:
    zone: edge-a
    pool: hot
  capacity: 4                 # 0/省略 = 不限制；只限制新接管，不驱逐已持有账号
  accounts:
    "default/onebot/10001":
      labels:
        tier: hot
  affinity:                   # 全部 selector 都匹配才参与
    - match_node_labels:
        zone: edge-a
      match_account_labels:
        tier: hot
  anti_affinity:              # 任意一个 selector 匹配就跳过
    - tenants: [spam]
```

语义：

- `tenants` / `platforms` / `accounts`：命中任意一个值即可；同一个 selector 内
  多个字段是 AND。
- `match_node_labels`：必须与 `placement.node_labels` 的每个键值相等。
- `match_account_labels`：必须与 `placement.accounts.<key>.labels` 的每个键值相等；
  账号没有配置对应标签时视为不匹配。
- 空 selector 会匹配所有账号，配置校验会拒绝，防止 anti-affinity 误拒全部账号。
- `capacity` 是**软容量**：已持有账号始终保留并占用名额；新账号按 key 排序填充剩余名额。
  它不保证跨节点总数，也不做驱逐。
- 没有候选账号时：节点不抢任何租约、保持空转，不报错；每个被跳过的账号写日志
  （原因变化时）并在 `/api/v1/accounts` 的 `placement.reason` 中可见。

可观测性：

- `GET /api/v1/accounts` 每行包含 `placement.allowed/reason/labels`。
- `GET /api/v1/placement`（#430，viewer）返回 `policy`、`watch` 与逐账号
  `allowed/reason/labels/drain_phase/owned/ready/epoch`；支持过滤与 cursor 分页。
- `remilia_v2_account_placeable{node,tenant,platform,account}` 为 1/0
  （由账号状态推导；跳过的账号为 0）。
- 日志：`[placement] skip account <key>: affinity|anti_affinity|capacity`。

### 可选 placement watch / rebalance（#430）

默认 `placement.watch.enabled: false`，`Reconcile` 行为与之前完全一致（不驱逐已持有账号）。

```yaml
placement:
  watch:
    enabled: true
    dry_run: false          # true 时只记录/返回计划，不执行 drain
    interval: 5s
    hysteresis: 3           # 连续违反策略样本阈值
    min_violation_duration: 0s
    cooldown: 5m            # 同一账号两次迁移动作最小间隔
    max_moves_per_cycle: 1  # 每轮最多 drain 数
```

- watch loop 订阅 lease 归属变化并周期性评估；后端错误/通道关闭时记录
  `watch_backend_errors` 并在后续周期重试，不阻塞 Reconcile 或核心运行时。
- 仅评估本节点 `owned && ready && 非 draining` 账号；**永不移动 draining/unready 账号**。
  违规来源为 affinity/anti-affinity 或容量超额（容量按 key 降序选择超额账号），需连续达到
  `hysteresis`、最小违规持续时间与 `cooldown` 才会计划 `drain`；每轮动作受
  `max_moves_per_cycle` 限制，避免抖动/雷群。
- `watch.dry_run: true` 使用**独立的预览追踪器**累计连续 dry-run 评估样本（首次可基于同名
  真实追踪器副本模拟），因此从空状态也能达到 `hysteresis` / `min_violation_duration` 并
  返回带准确 `samples`/`since` 的 `planned` 动作，但**绝不执行 drain**，也不修改真实追踪器、
  `last_move` 冷却、指标/所有权/租约。预览遵循已有真实冷却；真实评估会清空预览追踪器，
  预览观测不会提前触发真实动作；`GET /api/v1/placement` 在 `watch.dry_run: true` 时显示
  预览追踪器的 `pending_samples` 进度。
- placement 策略重载流程：编辑配置 / `PUT /api/v1/config`（owner）→
  `POST /api/v1/config/reload` 接受配置（`restart_required` 包含 `placement`）→
  `POST /api/v1/placement/reload`（owner）原子应用最新策略 → `GET /api/v1/placement`
  查看判定 → `POST /api/v1/placement/rebalance`（默认 dry-run）对比计划 →
  `?dry_run=false` 或 body `{"dry_run":false}` 显式执行或启用 watch 自动收敛。
  query 与 body 同时提供时必须一致，冲突/未知字段/非布尔值返回 400（#919）。策略校验
  失败不会替换旧策略，也不会自动迁移账号。
- 指标：`remilia_v2_placement_watch_enabled/running`、`..._evaluations_total`、
  `..._moves_total{result}`、`..._move_errors_total`、`..._backend_errors_total`、
  `..._skipped_total{reason}`（label 固定低基数，契约只增不改）。

## 7. 指标

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `remilia_v2_accounts_draining{node,tenant,platform,account}` | gauge | 1 表示账号处于 draining |
| `remilia_v2_drain_duration_seconds{...}` | histogram | 每次 drain 尝试耗时（秒） |
| `remilia_v2_handover_total{...,result}` | counter | result = success / incomplete / error / not_owned |

`/api/v1/accounts` 的 `drain` 字段还包含 phase、epoch、next_epoch、spool_pending、
outbox_pending、error，便于排障。

## 8. 滚动升级 runbook

1. 确认目标节点 admin 可达，记录 `GET /api/v1/leases`、`GET /api/v1/accounts`、
   `remilia top --json`（或 `remilia top`）与 `/metrics` 基线。
2. 对该节点执行 `remilia drain-all`（或 `POST /api/v1/accounts/drain-all`，带
   `Idempotency-Key`）；也可对单账号继续使用 `remilia drain -account ...`。
3. 确认响应逐账号 phase=`stopped`、error 为空；`remilia_v2_accounts_draining` 回到 0，
   `handover_total{result="success"}` 增加。
4. 观察接任节点 `GET /api/v1/accounts`/`GET /api/v1/spool`/`remilia top`：`owned=true`、
   `drain.phase` 不再是 draining，spool pending/outbox pending 回落到 0。
5. 升级/重启本节点。重启后 `drained` 标记清空，节点会重新参与配置中的账号竞争；
   如果账号已被其他节点持有，会保持 standby。
6. 回滚或维护后如需恢复此前主动 drain 的账号，使用
   `remilia resume --account ...`（或 `POST /api/v1/accounts/{t}/{p}/{a}/resume`，
   operator + 幂等键）；未知账号/非法转换失败且不影响其他账号。
7. 重复下一个节点。全程不需要等待 lease TTL。placement 策略变更按上文
   “placement 策略重载流程”先 dry-run 再执行/启用 watch。

注意：

- 不要同时 drain 同一账号的两个节点（第二个会返回 `409 not_owned`）。
- drain 成功后如果立即重启本节点，重启前请确认接任者已持有租约，避免出现短暂空窗。
- 若 drain 超时：先查 `drain.error`/pending；修复慢 handler 或下游后重试；
  不可恢复时 `Stop` 进程并按 crash takeover 处理。
