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
4. **排空 spool**：等待 `spool.Stats().Pending` 归零；handler 成功提交后才算处理完。
5. **排空 outbox**：等待 outbox 实现的可选 `effect.IdleWaiter`。
   - `MemoryOutbox`/`fileoutbox`：等待本进程待发送/重试项清空。
   - `redisoutbox`：等待本实例无在途 shard 且账号 active 集合为空；剩余共享积压由接任者继续。
6. **释放租约**：`Release` 携带 `lease.Reason = "drained"`，不等待 TTL。
   接任者下一次 `Acquire` 递增 fencing epoch；drain 结果记录释放前的 epoch 和预期 next epoch。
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

因此“重复窗口”定义为：**发送成功与 commit 标记 durable 之间的崩溃窗口**，
重复消息最多出现一次（每条 `DedupKey`），并在上述保留期内可被下游去重。
drain 不改变这个窗口；它只是把窗口尽量缩小到“outbox 已 idle”。

## 5. 运维入口

### CLI

```bash
remilia drain -account default/onebot/10001 -config config.v2.yaml
remilia drain -account default/onebot/10001 -admin 127.0.0.1:8090 -token "$TOKEN" -timeout 30s
```

CLI 通过 admin API 触发，不直接操作租约，避免绕过程序内“先排空再释放”的顺序。
退出码：`0` 成功、`1` drain 失败/超时、`2` 用法或配置错误。未传 `-token` 时会回退
`admin.token` 或首条 operator/owner 命名 token。

### Admin API

```http
POST /api/v1/accounts/{tenant}/{platform}/{account}/drain
Authorization: Bearer <admin.token>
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
- `remilia_v2_account_placeable{node,tenant,platform,account}` 为 1/0
  （由账号状态推导；跳过的账号为 0）。
- 日志：`[placement] skip account <key>: affinity|anti_affinity|capacity`。

## 7. 指标

| 指标 | 类型 | 说明 |
| --- | --- | --- |
| `remilia_v2_accounts_draining{node,tenant,platform,account}` | gauge | 1 表示账号处于 draining |
| `remilia_v2_drain_duration_seconds{...}` | histogram | 每次 drain 尝试耗时（秒） |
| `remilia_v2_handover_total{...,result}` | counter | result = success / incomplete / error / not_owned |

`/api/v1/accounts` 的 `drain` 字段还包含 phase、epoch、next_epoch、spool_pending、
outbox_pending、error，便于排障。

## 8. 滚动升级 runbook

1. 确认目标节点 admin 可达，记录 `GET /api/v1/leases` 与 `/metrics` 基线。
2. 对该节点每个账号执行 `remilia drain -account ...`（或调用 admin API）。
3. 确认响应 phase=`stopped`、`err` 为空；`remilia_v2_accounts_draining` 回到 0，
   `handover_total{result="success"}` 增加。
4. 观察接任节点 `GET /api/v1/accounts`：`owned=true`、`drain.phase` 不再是 draining，
   spool pending 回落到 0。
5. 升级/重启本节点。重启后 `drained` 标记清空，节点会重新参与配置中的账号竞争；
   如果账号已被其他节点持有，会保持 standby。
6. 重复下一个节点。全程不需要等待 lease TTL。

注意：

- 不要同时 drain 同一账号的两个节点（第二个会返回 `409 not_owned`）。
- drain 成功后如果立即重启本节点，重启前请确认接任者已持有租约，避免出现短暂空窗。
- 若 drain 超时：先查 `drain.error`/pending；修复慢 handler 或下游后重试；
  不可恢复时 `Stop` 进程并按 crash takeover 处理。
