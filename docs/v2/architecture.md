# v2 架构总览

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

v2 的目标是「多账号 × 多实例」：每个账号有独立的运行时、spool、outbox 和 state；同一账号在任一时刻只由一个持有 lease 的节点消费。

## 1. 包地图

| 包 | 职责 |
|---|---|
| `identity` | `AccountRef`、`InstanceID` |
| `event` | 不可变 wire 事件、`DedupKey`、`Seq`、Segment/Chat/User |
| `effect` | 效果模型、幂等键、`Emitter`；`memory`/`fileoutbox`/`redisoutbox` |
| `transport` | `Source`/`Codec`/`Sink`、capabilities、management 接口；平台适配器 |
| `spool` | 入口持久化队列；`memory`/`wal`/`redisstream` |
| `lease` | 账号租约；`memory`/`file`/`redis`/`etcd`/`k8s` |
| `state` | 通用状态；`memory`/`filestore`/`sqlitestore`/`redisstore`、`Scoped` |
| `runtime` | `Runtime`、`AccountRuntime`、`AccountManager`、`ChatRunnerSet` |
| `engine` / `command` / `fsm` / `scheduler` / `middleware` | 命令/匹配/会话/定时/中间件 |
| `plugin` | Manifest/Registry/Scope/Host、插件 Context |
| `control` | 只读 admin API + Prometheus |
| `dlq` | handler/效果死信辅助 |
| `cmd/remilia` | 发行版入口与装配 |

## 2. 事件路径

```text
平台
  │  Source.Recv
  ▼
Delivery ──Codec.Decode──▶ event.Event
  │
  ▼
Spool.Append（WAL/Redis，durable）
  │
  ▼
dispatchLoop ──▶ ChatRunnerSet（同 chat 串行、不同 chat 并行）
  │
  ▼
engine.Process
  │  handler: Context.Reply/Emit/EmitTo
  ▼
Runtime.Emit
  ├─ Outbox != nil ──▶ Outbox.Enqueue（file/Redis）
  └─ Outbox == nil ──▶ Codec.Encode ──▶ Sink.Send
  │
  ▼
Outbox worker ──Codec.Encode──▶ Sink.Send ──▶ mark/commit
```

- `Spool.Commit` 表示事件已处理、效果已进入 outbox（或已发送），不是“平台已收到”。
- 同 chat 串行由 `ChatRunnerSet` 保证；不同 chat 可并行。
- 事件是 at-least-once：崩溃窗口可能重放；`DedupKey` 是最终去重依据。

## 3. HA 与租约

- 每个账号一把 lease；key 形如 `account/{tenant}/{platform}/{account}`。
- `epoch` 随接管单调递增，注入 `Effect` 与 dedup claim；旧 owner 的续租失败后 self-fence，停止发送。
- `AccountManager` 负责续租、reconcile、接管；`Runtime` 只在持有 lease 时 Activate。
- 计划内 handover 先 drain（停 intake、排空 spool/outbox）再立即 Release，不 wait TTL；
  crash takeover 仍是 `lease.ttl + reconcile`。账号放置策略见 `placement.*`（#236）。
- 多节点必须使用严格 lease（etcd/k8s）+ Redis spool/outbox。

## 4. 状态

- `state.Store`：`Get/Put/CAS/Delete/List`，按 `namespace/key` 隔离。
- `state.Scoped` 做账号/租户 namespace 隔离。
- 单机推荐 `sqlite`；小状态可用 `file`；HA 用 `redis`。
- FSM 会话、scheduler 任务、permission/ACL、插件状态都走 `state.Store`。

## 5. 插件宿主

- `plugin.Factory` 返回全新 `Descriptor`；`Registry` 校验 Manifest/依赖；`Host` 按 scope 管理实例。
- 生命周期：`Setup(Prepare) → Activate → Deactivate → Teardown`。
- `Setup` 可在 standby 执行（只构造，不连接）；`Activate` 只在拿到 lease 后执行。
- Scope：Account → Node → Cluster；依赖只能向更宽 scope。
- 插件通过 `plugin.Context` 访问 Engine/State/Emitter/FSM/Scheduler/Config/Logger/Services。

详见 [v2 插件开发指南](plugin-development.md)。

## 6. 失败语义

- **入站**：spool durable append 成功后才 ack 平台；平台侧可能重投，`DedupKey` 去重。
- **处理**：handler 失败可写 handler DLQ（`dlq.enabled`）；不要静默吞错。
- **出站**：outbox 重试；Redis outbox 用 `sent:` 去重抑制“已发送但 commit 丢失”的重放；`Send→Mark` 之间崩溃仍可能重复。
- **被动回复**：过期默认进 DLQ（`reply_policy: fail`），不会自动改主动消息；`fallback_active` 是显式策略。
- **exactly-once**：当前不是端到端保证；文档和验收都按 at-least-once 描述。

## 7. 可观测性

- `control` 提供 `/healthz`、`/readyz`、`/api/v1/accounts|leases|shards`、`/metrics`。
- 指标包括账号 owned/ready、lease epoch、spool pending、事件/效果计数、被动回复过期、跨 scope stale。
- 日志用 `slog` + 进程内环形缓冲；`logging.*` 支持 level/format/file 配置与热加载
  （[配置热加载](../02-user-guides/CONFIG_RELOAD.md)）。OpenTelemetry/pprof/coredump 见
  [可观测性](../02-user-guides/OBSERVABILITY.md)。

## 8. 设计文档

- [34 — v1 基线缺陷审计](../notes/34-v2-defect-audit.md)（历史）
- [35 — v2 接口决策（ADR）](../notes/35-v2-interface-decisions.md)
- [36 — pre-promotion MVP 计划](../notes/36-v2-mvp-plan.md)（历史）
- [37 — 早期迁移差距](../notes/37-v1-v2-migration-gap.md)（部分过时）
- [40 — v1/v2 功能对齐审计](../notes/40-v1-v2-parity-audit.md)
- [41 — v2 版本模型](../notes/41-v2-versioning.md)
