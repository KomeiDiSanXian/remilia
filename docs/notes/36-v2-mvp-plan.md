# 36 — v2 MVP 实施计划

> **状态：当前**（v2 设计笔记：pre-promotion 历史计划；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> **历史说明**：旧 `v2/` 目录/go.work/cmd/bot 布局已不存在，本文仅作历史计划参考。
> **关联**：[34 缺陷审计](34-v2-defect-audit.md)、[35 接口决策](35-v2-interface-decisions.md)
> **范围**：A1（账号内聚）+ 两阶段入站 + spool + 账号租约 + 同 chat 串行 + Effect/outbox + Scope 模型 + 原生插件
> **非目标**：A2 chat 分片、WASM 运行时、全部插件移植、控制面 UI、多租户 SaaS

## 0. MVP 定义

MVP 不是“v1 全功能迁移”，而是**证明四个命题**：

1. 一个账号可以在两个节点上 active-passive 接管，不丢消息、不重复回复；
2. 多账号可以按租约分布到多个节点；
3. 同 chat 的事件严格串行，跨 chat 并行；
4. 插件按 `Account/Node/Cluster` 作用域运行，依赖方向可控。

### 0.1 完成标准

| # | 标准 | 验收 |
|---|---|---|
| 1 | 2 账号 × 3 节点，kill 掉 active | 接管 < 2s；无重复回复；无消息丢失 |
| 2 | webhook 在 append 前/后崩溃 | 前者平台重投；后者 replay；均不丢 |
| 3 | 重复投递同一事件 3 次 | 只产生一个 Effect |
| 4 | 同 chat 两条消息触发 FSM 连续转移 | 串行；状态不丢不重 |
| 5 | Account 插件跨账号读状态 | 命名空间隔离，读不到 |
| 6 | Node 插件依赖 Account 插件 | 注册期拒绝 |
| 7 | v1 与 v2 并存 | 同一账号不同时跑 v1/v2；回滚可切回 v1 |

### 0.2 不在 MVP 内

- Discord/QQ 官方/微信/Satori/Milky 适配器；MVP 只接 **OneBot 反向 WS** + **一个 webhook 参考源**（Telegram 或测试源）。
- AI、图片、统计、消息日志等重插件；MVP 只移植 `ping`、`permission`、一个命令插件。
- WASM 运行时；Manifest 先支持 `Native`。
- 自动扩缩、A2、控制面 UI、插件市场。

## 1. 代码布局

建议 `v2/` 独立 Go module，v1 保持冻结（只做关键修复）：

```
v2/
├── go.mod                 # module github.com/KomeiDiSanXian/remilia/v2
├── event/                 # Event, DedupKey, Seq, Codec
├── transport/             # Source, Codec, Sink, Delivery, Shard
│   ├── mock/
│   ├── webhook/           # 通用 HTTP 入口 + 验签钩子
│   └── onebot/            # 反向 WS 参考适配器
├── spool/                 # Spool 接口
│   ├── wal/               # 本地 WAL
│   └── redisstream/       # Redis Streams
├── lease/                 # Lease 接口
│   ├── filelease/         # 单机文件锁（gofrs/flock）
│   ├── redislease/
│   ├── etcdlease/
│   └── k8slease/
├── state/                 # StateStore + CAS + 命名空间
├── effect/                # Effect, Emitter, outbox, ReplyPolicy
├── runtime/               # AccountManager, AccountRuntime, ChatRunner
├── engine/                # 从 v1 移植的 COW 引擎 + 中间件
├── plugin/                # Manifest, Registry, Scope, 生命周期
├── control/               # 配置、admin API、metrics
├── cmd/remilia/           # v2 入口（all-in-one / node）
└── tests/                 # 集成、chaos、benchmark
tools/pluginlint/          # 可选 AST 检查
```

加入 `go.work`；`cmd/bot` 继续用 v1，新建 `v2/cmd/remilia`，避免一次性改坏现有入口。

## 2. 里程碑

### M0 — 骨架与事件（约 1 周）

**交付物**

- `v2/go.mod` + `go.work` + CI job；
- `v2/event`：`Event`、`DedupKey`、`Seq`、`Caps/Refs`；
- `v2/transport`：`Delivery`、`Source/Codec/Sink` 接口 + mock；
- `v2/spool`：接口 + 内存实现；
- `v2/lease`：接口 + 内存实现；
- `v2/state`：接口 + 内存实现。

**验收**

- Event JSON golden test（含未知字段、空 `nativeID`、超长 payload）；
- mock source 能 `Append → Read → Commit → Replay`；
- lease 内存实现通过 fencing epoch 单测。

**风险**

- `Caps/Refs` 的字段一开始不要收得太窄；平台扩展用 `map[string]json.RawMessage` + 版本。

### M1 — 入站与 spool（约 2 周）

**交付物**

- `v2/spool/wal`：append/fsync/组提交/commit/replay/配额；`Pos` 与平台 `Cursor` 分离；
- `v2/spool/redisstream`：Lua 原子 dedup+seq+XADD；自定义 `XRANGE`/`XREAD` 游标；连续 commit 水位 + `done` ZSET 支持乱序提交；
- `v2/transport/webhook`：验签钩子、`Append` 后 200、503 背压、per-account readiness；
- 两层去重：`Spool.Append` 原子去重 + `DedupStore.Claim`；claim key 嵌入 lease epoch；`Append` 返回 `Stored{Receipt,Seq,Pos}`，调用方用它填充事件/效果位置；
- 崩溃恢复：启动时扫描/重放。

**验收**

- AT-02/03/04；
- 进程在 Append 前、Append 后 Commit 前 kill -9，重启不丢不重；
- 磁盘满/Redis 不可用返回 503；无静默 drop；
- 本地 WAL 在 Windows/Linux 上 fsync 行为有测试记录；
- Redis 乱序 commit / 重启 replay / `SET` 失败补偿 / 并发 Append 测试通过。

**风险**

- Windows `fsync` 慢；组提交窗口与 200 延迟要实测；
- Redis Lua 的 `SET` 失败需要 `XDEL + DECR` 补偿；`XADD` 失败只留 seq 空洞，不写 dedup；
- Redis 必须 ≥ 6.2、`noeviction`；副本确认/`WAIT` 与 `EVAL` 同连接。

### M2 — 账号运行时与出站（约 3 周）

**交付物**

- `v2/runtime`：`AccountManager`、`AccountRuntime`、有界 worker 池 + per-chat `ChatRunnerSet`、ingest/dispatch 拆分、`DedupStore.Claim`；
- `v2/engine`：同步 `Process`、COW matcher/middleware/命令匹配；不移植 ExecPool/OutboundDispatcher；
- `v2/effect`：`Effect`、`Emitter`、outbox、同 chat FIFO、有界重试、DLQ；内存实现 + 本地 `fileoutbox`（Enqueue fsync、commit 帧、重启 replay）+ HA `redisoutbox`（共享 shard LIST、epoch turn fencing、DLQ）；
- `v2/transport/onebot`：反向 WS source + sender；M2 只接 message 事件与 send_group_msg/send_private_msg（text/image/reply/mention）；notice/request 后置；
- 一个命令插件（如 `ping`）+ 一个 `permission` 插件。

**验收**

- AT-11（同 chat 串行）；
- ChatRunner 队列满不丢消息、不 Commit；`SubmitWait` 背压可恢复；
- handler panic 只产生 `HandlerError`/OnError，不杀 chat actor；
- 同一事件重放两次产生相同的 Effect DedupKey 集合；
- 两个账号的 Engine/Matcher/Effect 身份完全隔离；
- 重复 Effect 只发送一次；
- outbox 在进程重启后继续重试；
- OneBot 反向 WS 断线重连后继续消费；
- worker 的 `DedupStore.Claim` key 包含 lease epoch；只有 `done` 终态 claim 的重复投递（`Claim=false` 且状态为 done）可以 `Commit` spool，`in_progress`/`failed` 保持 pending 可重放（#886）。

**风险**

- 引擎移植的语义偏差；需要把 v1 的 matcher/middleware 测试一起搬；
- OneBot `Sender` 绑定连接；worker 只能通过 Effect 出站，不能直接拿 Sink。

### M3 — 租约与 HA（约 3 周）

**交付物**

- `v2/lease/filelease`（`gofrs/flock` + epoch 文件）、`v2/lease/redislease`、`v2/lease/etcdlease`（默认 strict）、`v2/lease/k8slease`（薄 in-cluster REST，httptest fake 测试）；Redis 仅 `standard` profile；
- `ha.mode`/`ha.profile` 校验：`standalone` / `process` / `node`，node 默认 strict，Redis lease 需显式 `allow_unsafe_redis`；
- `AccountManager` 租约续期循环：`RenewInterval` 默认 `LeaseTTL/3`；续租失败先在 `SelfFenceGrace` 内重试，超过后 self-fence；
- `Prepare/Activate/Deactivate`（Runtime 级；`mode: node` 下 `StandbyPrepare` 预建账号，fileoutbox 两阶段 Open/Start）；
- self-fencing：租约丢失 → 停 intake/发送/连接；
- per-account readiness + owner/epoch 指标；
- standby 不连接、不起定时器。

**验收**

- AT-01/05/06/07；
- 2 节点 + Redis spool + etcd/K8s lease（或 Redis 降级）接管；
- planned handover（排空后 release）drain 快时 <2s；kill -9 crash takeover = `TTL + poll`，不承诺 <2s；
- lease epoch 注入 Runtime/ClaimKey；self_fence_grace 内重试、超过后停止；
- 备机 Prepare 期间无消息/定时器副作用。

**风险**

- etcd/K8s 测试环境；etcd 用 CI service container，K8s 用 httptest fake；不用 embed etcd（依赖过重）；
- Redis lease 的 failover 窗口必须用 fencing 覆盖测试；
- `mode: node` 使用 `ha.outbox.backend: file` 时，kill -9 可能丢效果/重复回复；`ha.outbox.backend: redis` 是跨机 no-loss 的推荐配置，但 exactly-once 仍依赖 gateway `DedupKey`。

### M4 — 插件 Scope（约 2–3 周）

**交付物**

- `v2/plugin`：Manifest、Registry Factory、Scope 校验、依赖方向校验、Account/Node/Cluster Host；
- `Prepare/Activate/Deactivate` 生命周期（Host 分离 Prepare/Activate，Stop 逆序 Deactivate→Teardown）；
- `ServiceResolver`：只允许 Account→Node/Cluster；Resolver 链注入并带 Host `Generation`，`Context.ResolveDep`/`DepStale` 支持运行期重解析与陈旧检测；
- 原生插件注册表（显式 `Register`，不用 `init()`）；已移植 `ping`、最小 `permission`；
- `plugin.Leader`：cluster leader 租约期间启动 Cluster Host，失租即停；cmd 可用 `ha.cluster_leader` 开启；
- `tools/pluginlint` 初版（AST 检查包级可变状态，已接入 v2 CI）。

**验收**

- AT-08/09/10；
- Account 插件状态隔离；
- Node/Cluster 依赖方向违反时启动失败；
- Setup/Activate 有 `SetupTimeout` deadline；插件应响应 `Context.Ctx` 取消。

**风险**

- v1 插件闭包捕获实例；v2 必须用 Factory；
- 第三方原生插件的包级状态只能靠 Review/lint。

### M5 — 运维与灰度（约 2 周）

**交付物**

- `v2/control`：配置加载/校验（`version`/`ha.mode`/`ha.profile`，当前在 `cmd/remilia`）、admin API（accounts/leases/health；shards 待 A2）、Prometheus metrics（含 owner/ready/epoch、spool、事件生命周期计数）；
- `v2/cmd/remilia`：all-in-one / node 两种启动；YAML 配置、多账号 AccountManager、周期性 `Reconcile` 接管；
- 迁移文档：v1 → v2 单账号灰度、回滚（`docs/02-user-guides/V2_MIGRATION.md`，已完成）；
- chaos 测试套件（`v2/chaos`：WAL 重放、epoch 接管、Redis 客户端/TCP 分区、Linux kill -9 进程级重放）+ 性能基线（`docs/05-performance/V2_BASELINE.md`）；
- 运维/排障手册：`docs/02-user-guides/V2_TROUBLESHOOTING.md`（已完成）。

**验收**

- Admin API 能看到账号、owner、epoch、spool 积压；
- 指标带 `instance/account/scope` 维度；
- 单账号从 v1 切到 v2、再切回 v1 有操作手册；
- 1k msg/s/账号的 p99 与 spool 延迟基线。

## 3. 配置草案（MVP）

```yaml
node:
  id: node-a
  instance: remilia-v2

accounts:
  - id: onebot-main
    platform: onebot
    tenant: default
    transport:
      mode: reverse-ws
      listen: ":8080"
    ha:
      mode: process            # MVP 先 process；node 需要 spool/lease 后端
    plugins:
      - ping
      - permission

ha:
  profile: standard            # process 默认；node 默认 strict
  lease:
    backend: redis
    ttl: 10s
    renew: 3s
    self_fence_grace: 5s
  spool:
    backend: local             # node 时改 remote
    dir: data/spool
    max_size: 1GiB

api:
  addr: ":9002"
  key: "change-me"
```

MVP 只支持 `accounts` 列表和 `ha`；插件配置先从简。

## 4. 测试矩阵

| 层 | 用例 |
|---|---|
| 单元 | Event codec、DedupKey、Seq、Lease fencing、State CAS、Effect 去重、ChatRunner 顺序 |
| 集成 | WAL replay、Redis Stream append/commit、webhook 200 前后崩溃、OneBot 重连 |
| HA | 2 节点接管、lease 过期、self-fence、standby 无副作用、Redis 降级告警 |
| 插件 | Account 隔离、Node 依赖 Account 被拒、Setup deadline、Cluster leader-only |
| Chaos | kill -9 在 Append/Commit/发送之间；重复 webhook；网络分区；时钟偏移 |
| 性能 | 1k msg/s/账号、spool fsync 成本、Effect p99、接管时间 |

## 5. 灰度与迁移

1. **v1/v2 并存**：不同账号可以分别跑 v1 和 v2；同一账号不能同时跑。
2. **单账号灰度**：先把一个低风险账号切到 v2，观察 1–2 天。
3. **回滚**：停 v2 owner → 释放 lease → 启动 v1；v2 spool 保留审计窗口。
4. **插件顺序**：ping → permission → 命令 → storage → AI（后置）。
5. **数据**：v2 使用 `data/v2/{tenant}/{account}/`，不直接复用 v1 的全局 `data/`；迁移单独脚本。

## 6. 风险与缓解

| 风险 | 缓解 |
|---|---|
| 引擎移植语义偏差 | 把 v1 的 matcher/middleware 测试整体搬过来，先跑通再优化 |
| 插件 API 破坏 | v2 独立 module；v1 冻结；先移植少量一方插件 |
| 原生插件包级状态 | Review + `pluginlint`；第三方默认 Account 作用域 |
| Windows fsync 慢 | 组提交 + 实测；必要时用单独的 spool 目录/磁盘 |
| Redis/etcd 运维成本 | 单机默认本地实现；集群按 profile 选择 |
| LB/VIP 路由错误 | remote spool 任意节点可 Append；local spool + readiness；dedup 兜底 |
| Scope 蔓延 | MVP 明确不移植 AI/图片/统计；先证明运行时 |

## 7. 首批 PR 列表

| # | PR | 依赖 |
|---|---|---|
| 1 | `v2/go.mod` + go.work + CI | — |
| 2 | `v2/event` + golden codec | 1 |
| 3 | `v2/spool` 接口 + WAL + crash 测试 | 2 |
| 4 | `v2/spool/redisstream` + Lua 集成测试 | 3 |
| 5 | `v2/lease` 接口 + local/redis + fencing 测试 | 1 |
| 6 | `v2/transport` 接口 + mock + webhook | 2 |
| 7 | `v2/runtime` AccountManager/ChatRunner | 3,6 |
| 8 | `v2/engine` 移植 COW + middleware | 7 |
| 9 | `v2/effect` outbox + ReplyPolicy | 8 |
| 10 | `v2/transport/onebot` 反向 WS | 6,9 |
| 11 | `v2/plugin` Manifest/Scope + ping | 7 |
| 12 | `v2/cmd/remilia` all-in-one + admin/metrics | 9,10,11 |
| 13 | chaos + benchmark + 迁移文档 | 12 |

## 8. 人力与时间（粗估）

1–2 名熟悉仓库的开发者：

| 里程碑 | 人周（1 人） | 说明 |
|---|---|---|
| M0 | 1 | 骨架/接口/内存实现 |
| M1 | 2 | WAL/Redis/崩溃恢复 |
| M2 | 3 | 引擎/运行时/OneBot |
| M3 | 3 | lease/HA/接管 |
| M4 | 2–3 | 插件 Scope/移植 |
| M5 | 2 | 运维/灰度/测试 |
| **合计** | **13–14 人周** | 不含 A2、WASM、全部插件 |

这是工程估算，不是承诺；M2/M3 的适配器与 HA 测试最容易超期。

## 9. Definition of Done

- [ ] 2 账号 × 3 节点接管测试通过；
- [ ] webhook/WAL/Redis 三种崩溃点测试通过；
- [ ] 同 chat 串行、Effect 幂等测试通过；
- [ ] Scope 隔离与依赖方向测试通过；
- [ ] Admin API/metrics 能看到 account/owner/epoch/spool；
- [ ] v1/v2 灰度与回滚手册；
- [ ] `go test -race`、`go vet`、`golangci-lint` 通过；
- [ ] 文档：34/35/36 与配置示例同步。

## 10. 实现期待定问题

| # | 问题 | 建议 |
|---|---|---|
| I1 | 第一个真实适配器选 OneBot 还是 Telegram？ | OneBot 反向 WS（本地、无 TLS），webhook 先用测试源；Telegram 作为第二个 |
| I2 | 引擎移植方式：复制 vs 抽共享包？ | MVP 复制到 `v2/engine`，v1 冻结；稳定后再收敛 |
| I3 | 原生插件 API 是否提供 v1 兼容 shim？ | 不提供；v2 插件用新 Manifest/Factory，一方插件直接移植 |
| I4 | Redis 集成测试怎么跑？ | CI service container + `REDIS_URL`；本地 docker compose |
| I5 | etcd/K8s lease 测试 | `embed etcd` + fake K8s client；没有环境时 skip |
| I6 | Windows fsync 基线 | 单独 benchmark；必要时文档建议 spool 放单独卷 |
| I7 | Admin API 形态 | 先只读 accounts/leases/spool/health；写操作后置 |
