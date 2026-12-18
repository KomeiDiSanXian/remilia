# 45 · v2 账号 drain、placement 与 handover 指标（#236）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18；实现 #236）
>
> 关联：`runtime/manager.go`、`runtime/drain.go`、`runtime/placement.go`、`effect/outbox.go`、
`effect/fileoutbox`、`effect/redisoutbox`、`control`、`cmd/remilia`、`docs/04-operations/DRAIN.md`。

## 1. 问题

v2 的 `AccountManager` 可以 `Stop` 单个运行时，但没有“计划内移交”协议：

- `Stop` 是进程生命周期的一部分，无法只停一个账号的 intake 而继续排空；
- 被动接管要等 `lease.ttl` 过期，滚动升级会制造分钟级空窗；
- 没有把热账号移到另一节点的手段；
- 节点间如何分配账号没有配置面，所有节点竞争全部账号。

v1 是单进程，没有等价能力，因此这是 v2 独有的 framework 语义。

## 2. 顺序与不变量

```
running -> draining -> drained -> stopped
```

不变量：

1. **租约只在排空完成后释放**：drain 期间续租协程继续运行；接任者无法在 effect 还在
   飞行时 Acquire。
2. **效果通道在排空期间保持可用**：`effectsReady` 直到 `Stop` 才关闭。drain 只停
   source intake，不关闭 outbox。
3. **已 append 的事件必须继续处理**：dispatch 循环不再因 source ctx 取消提前返回；
   `dispatchOne` 用 `context.WithoutCancel` 保留 trace 值但去掉取消信号。否则
   dedup claim/commit 会因 ctx 取消失败，spool pending 永远不归零。
4. **Release 原因可观测**：`lease.Lease.Reason = "drained"`；后端可以忽略。
   epoch 由接任者 Acquire 递增，drain 记录 `epoch` 与 `next_epoch`。
5. **partial drain 不释放租约**：ctx 到期返回 `ErrDrainIncomplete`，保留 intake 已停、
   lease 仍持有的状态；可重试或 Stop。

## 3. 为什么不需要新 lease API

主动 handover 只需要“按 owner/epoch 释放”，现有 `Assigner.Release` 已满足；
“立刻接管”由接任者下一次 `Acquire` 完成，不需要推送或 watch。新 API 反而会让
第三方 Assigner 实现（etcd/k8s/自定义）承担不必要的兼容成本。

`lease.Lease` 只增加可选 `Reason` 字段；JSON 向后兼容，校验仍只看 Owner/Epoch。

## 4. outbox idle 接口

drain 需要“本进程待处理效果清空”，但 outbox 语义差异很大：

- `MemoryOutbox`：pending map；
- `fileoutbox`：本地日志 pending（未 commit）；
- `redisoutbox`：共享队列，积压不属于单个实例。

因此新增可选接口：

```go
type IdleWaiter interface { WaitIdle(ctx context.Context) error }
type PendingReporter interface { Pending() int }
```

- 本地 outbox 等待 pending 归零（含死信/回复窗口终止）。
- Redis outbox 等待本实例无 in-flight/delayed shard 且账号 active 集合为空；
  如果还有其他节点错误地共享账号，ctx 兜底，积压仍留在共享队列。
- 未实现接口的第三方 outbox 视为已 idle；这会让 drain 更快，但可能缩短排空窗口，
  文档要求 outbox 实现 `IdleWaiter` 才能参与严格 handover。

## 5. 重复窗口

drain 不改变 at-least-once：spool 在 handler 成功后 commit；outbox 在发送成功后
写 done/commit 标记。两者之间崩溃会重放一条效果，由 `DedupKey` + 24h 去重兜底。
干净 drain 在 Release 前等待 outbox idle，因此不进入重复窗口。

选择“等待 outbox 完全排空”而不是“入队即释放”的原因：后者会把所有在途发送变成
接任者的重复工作，且 file outbox 的本地日志对另一节点不可见（`mode: node` 必须用
Redis outbox 才能跨节点续传）。运维文档明确了 `mode: node` + `ha.outbox.backend: redis`
才是无丢失迁移的前提；file outbox 的 kill -9 窗口仍然存在。

## 6. placement

放置策略放在 `runtime.PlacementPolicy`，由 distribution 配置 `placement.*` 映射：

- `node_labels`：本节点标签池；
- `accounts.<key>.labels`：账号标签；
- `affinity`：全部 selector 必须匹配；
- `anti_affinity`：任意 selector 匹配即跳过；
- `capacity`：软上限，只限制新接管，不驱逐已持有账号。

判定在 `Manager.Placement` 中完成，`Start`/`Reconcile` 只处理 selected 集合。
被跳过的账号保留在 `desired` 中用于 readiness/观测，但不会 Acquire；原因写入
`AccountStatus.Placement`，并在原因变化时打日志，避免每 2s Reconcile 刷屏。

没有候选账号是正常状态（例如节点只服务 `zone=edge-a`，而所有账号都在 `edge-b`）：
节点空转、不报错。`capacity` 不是强一致配额，跨节点总数可能超过配置值。

## 7. 指标

- `remilia_v2_accounts_draining`：scrape 时按账号状态计算，无需额外状态。
- `remilia_v2_drain_duration_seconds`：`AccountManager` 保存每个账号的
  count/sum/累计 buckets，collector 用 `MustNewConstHistogram` 输出。
- `remilia_v2_handover_total{result}`：success/incomplete/error/not_owned。
- `remilia_v2_account_placeable`：由 `AccountStatus.Placement.Allowed` 推导。

指标保存在 manager 的进程内 map 中，账号释放后仍保留，避免 counter 在 scrape 间消失。

## 8. 测试

- `TestDrainHandoverFileLease`：两个 filelease assigner（node-a/node-b）共享 spool；
  A drain 后 B <2s 接管、epoch=2，A 已提交效果不重复，B 重放 drain 后 pending 记录。
- `TestDrainDuringTraffic`：16 条事件在 handler 处理期间 drain，全部恰好一次。
- `TestRuntimeDrainContextExpiry`：ctx 到期返回 typed error，重试成功后 Stop。
- `TestManagerPlacement*` / `TestPlacementPolicy*`：标签、affinity、anti-affinity、
  capacity、无候选、Resume。
- `chaos/TestDrainDuringTrafficTakeover`：B 在 A drain 期间持续 Reconcile，
  Release 后立即接管，效果恰好一次。
- `control`：token 鉴权、409/408 映射、审计、三项指标。
- Redis 相关测试沿用 `REDIS_URL` skip 约定。

## 9. 未做/后续

- admin API 的 `GET /api/v1/placement`、按账号 `Resume` 端点未做；Resume 目前是
  Go API（`AccountManager.Resume`），重启节点也会清空 drained 标记。
- 节点级 drain（`DrainAll` + 停 intake 后继续服务 admin）没有 CLI 子命令；
  滚动升级按账号执行，或由编排系统调用 admin API。
- 跨节点 outbox 的 handover 依赖共享 Redis；file outbox 仍只适用于单节点/process 模式。
- placement 没有 watch/再平衡；账号只在 Reconcile 时按策略竞争。
