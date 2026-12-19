# 42. v2 历史回放与影子执行（#231）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #231、#441）
> 依赖 #213 的已提交记录回收；为 #171 的最终切换门禁
> 提供“按账号回放验证”的证据。

## 1. 问题

v2 把入口事件持久化在 WAL / Redis Streams，但 `spool.Spool.Replay` 的语义是
**崩溃恢复**：只返回未提交记录。记录一旦提交，就可能被压缩回收，#213 的
回收策略让这一点成为常态。结果是：

- 切换前无法回答“最近 N 天这个账号的事件，v2 会回复什么？”；
- 插件升级后无法对比 handler/effect 行为；
- `/ping`、dashboards 和日志只能证明“进程活着”，不能证明“语义一致”。

## 2. 设计概览

```
spool history (read-only)  ──►  account Codec  ──►  engine.Process
                                                        │
                                                        ▼
                                             replay.Recorder（内存）
                                                        │
                                                        ▼
                                        report.json / diff.json（+ summary）
```

- **历史读取**与 `Spool.Replay` 分离：新增可选接口 `spool.Historian`，
  `History(ctx, from, to)` 不会推进 commit 水位、不会 trim、不会写状态。
- **离线账号**复用生产 wiring（`internal/app` 抽取），但不构造 source/lease/
  sink/outbox；插件只 `Prepare`（注册 matcher），不 `Activate`（不启动 scheduler）。
- **效果**进入 `replay.Recorder`：只记录 action/chat/target/消息摘要/去重键，
  没有任何发送路径。CLI 不存在 `--send` 开关。
- **报告**是确定性 JSON；`--baseline` 对比两次回放，输出 added/removed/changed
  的 effect 与 handler 集合差异。`--fail-on-diff` 返回退出码 3，便于 CI。

## 3. spool 历史

### 3.1 入口时间

`transport.Delivery` 新增 `received_at`（`omitzero`，UTC）。`Append` 在为零时
填充：

- WAL：`flushChunk` 在序列化前填充，随记录持久化；
- Redis Streams：`Append` 填充；旧消息在 decode 时用 Stream ID 的毫秒部分
  近似（`decodeMessage`）。

旧版本写入的记录没有该字段，历史时间窗口无法定位它们；只有在 `from`/`to`
都为零（读取全部）时才返回，并在报告中保留零时间。

### 3.2 WAL 归档

`spool/wal` 新增：

```go
type Config struct {
    Dir              string
    HistoryDir       string        // 零值 = <Dir>/history；"-" = 禁用
    HistoryRetention time.Duration // 0 = 默认 14 天；负值 = 永久
    Now              func() time.Time
}
func OpenConfig(cfg Config) (*WAL, error)
func Open(dir string) (*WAL, error)          // 默认启用归档
func OpenHistory(cfg HistoryConfig) (*HistoryReader, error) // 只读
```

压缩（`compactLocked`）在把未提交记录重写到 `wal.log.tmp` 之前，先把即将被
回收的已提交记录按 UTC 日期追加到 `history/<YYYY-MM-DD>.jsonl`（每行一个
`transport.Delivery` JSON）。顺序是“归档 → fsync → 换入新日志”：

- 归档写入/fsync 失败会中止本次压缩，记录继续留在 `wal.log`，宁可暂缓回收
  也不丢历史；
- 崩溃可能导致同一记录同时存在于归档和 `wal.log`，`History` 按 `receipt`
  去重；
- 归档是追加写，不做原地修改；保留窗口只在 `Open` 和压缩成功后清理整个
  过期 UTC 日文件（`*.jsonl`），不会删除窗口边缘的文件。

`WAL.History` 合并“当前内存记录 + 归档”，按 `ReceivedAt`（零值排最后）再按
`Seq` 排序；它不调用 prune、不写 `commit.json`，也不改变 `wal.log`。

`HistoryReader` 是给离线/影子回放用的只读视图：直接读取 `wal.log` 快照
（容忍未写完的尾部，不截断）加归档。它不持有写句柄，可以在生产进程仍在写入
时运行。归档文件最后一行若因崩溃/并发追加而不完整会被忽略；中间行损坏会
报错，避免静默漏事件。

### 3.3 Redis Streams

`redisstream.Spool.History` 用 `XRANGE` 按 Stream ID 的毫秒时间戳扫描：

- `from`/`to` 零值表示开放边界；
- XRANGE 边界向两侧各放宽 1ms（低端钳制在 0），避免 Redis 把不完整结束
  ID 解释为 `<ms>-0` 时漏掉同毫秒 `seq>0` 的记录，也容忍应用 `ReceivedAt`
  与 Redis 服务器时钟的 1ms 偏差；
- 解码后用 `ReceivedAt` 做闭区间过滤：`!Before(from)` / `!After(to)`，
  等于边界的记录必须保留；
- 只读：不 `XTRIM`、不读/写 `commit`/`done` 键。

Redis 的历史长度最终受 Stream 自身保留策略（`XTRIM`/`MAXLEN`，见 #213 讨论）
限制；没有无限历史。

### 3.4 保留窗口

- WAL：`ha.spool.history_retention`（默认 14 天，负值永久）。归档只增不减，
  直到按天过期删除。
- Redis：由部署方的 Stream 保留策略决定，本仓库不自动 trim。

## 4. 离线账号构造

`internal/app` 从 `cmd/remilia/main.go` 抽出了配置解析与账号级构造，生产入口
行为不变：

- `app.LoadConfig`、`app.Config`/`app.AccountConfig` 及平台配置类型；
- `app.BuildState/Dedup/SentStore/Spool/Transport/Codec/DLQ/Runtime`；
- `app.BuildOffline`：只构造 engine/FSM/scheduler/plugin host，调用
  `Host.Prepare`；不注入 `Services["platform"]`，不构建 spool/outbox；
- `app.OpenHistorian`：WAL 走 `wal.OpenHistory`，Redis 走 `redisstream.History`。

`remilia-replay` 默认使用**进程内 memory state**，避免回放写生产状态。需要
接近生产语义时，显式传 `-state-dir` 指向生产状态目录的**副本**（file store）。
Redis state 不在回放路径中自动打开。`-state-dir` 通过 `app.OpenStateStore` 打开，
因此会按配置套用与生产 `BuildState` 相同的账号作用域信封加密包装（`secrets.encryption`
+ `encrypt_state`）：加密状态在插件 `Get/List` 前解密，密钥缺失/错误明确失败
（#535）。离线 Host 注入 `offline=true`（#345）：
`messagelog`/`auditlog` 使用空存储并跳过保留清理，AI 文件知识库改用内存存储，
插件数据目录不会被创建、修改或删除。

## 5. 确定性与已知非确定性

默认（非确定性）确定性措施：

- 事件 `OccurredAt`/`ReceivedAt` 以入口记录时间覆盖，不使用解码时的墙钟；
- engine/FSM 的 TTL/one-shot/会话时钟按事件时间逐条推进（`Engine.SetClock`/`SetPrimitives`）；
- 不重新生成 `Event.ID`/`DedupKey`：沿用 Codec 结果，缺失时回退到 receipt；
- 默认不启动 scheduler goroutine，不连接 source，不启动 outbox worker；
- effect 摘要使用 `internal/jsonx` 的确定性编码后做 sha256。

#441 新增的 opt-in 确定性模式（`-deterministic -seed N -virtual-start/-virtual-end`）：

- **可注入运行时原语**：`clock` 包定义 `Clock`/`Random`/`IDGenerator`/`Source`，提供真实默认实现 `clock.Real()` 与可复现实现 `clock.Deterministic(seed)`、`*clock.Virtual`；`engine`、`scheduler`、`plugin.Host`/`plugin.Context`、`fsm.Manager`、`runtime.Config` 接受同一 `Source`。插件 handler/setup 通过 `pctx.Now/NewID/RandIntN/RandFloat64`、`c.Now/NewID/RandIntN/RandFloat64` 使用注入原语；既有插件不改成注入原语时行为不变但仍按真实时间运行。
- **虚拟时间与调度**：确定性模式使用 `clock.Virtual`（UTC，单调前进），在事件时间与 `virtual_end` 边界同步推进 `Scheduler.NextDue`/`RunDue`；`Every`/`After`/cron 任务以及 `remind`/`subscription` 等 Setup 注册任务按虚拟时间确定性执行，效果进入报告的 `scheduled_effects`。`After`/`Timer` 支持取消与 `Stop`，ticker 在一次推进内合并错过的 tick，避免长跨度或慢消费者导致忙循环；虚拟时钟自身不起 goroutine。
- **规范化报告**：`generated_at` 取虚拟终点，`duration_ms`/`latency_ms` 为 0，事件时间统一 UTC，`determinism` 记录 seed/虚拟窗口；同一历史夹具、seed、窗口和时区变化下报告字节一致。`scheduled_effects` 中每个定时任务效果带序号/虚拟时间/效果摘要。
- **显式非确定性边界**：报告的 `nondeterminism` 列出平台 service、插件直接调用 `time.Now`/`math/rand`/`net/http`、未配置 cassette 时的外部 HTTP guard、cassette miss/passthrough/fallback、定时任务错误和无事件上下文的孤儿效果，不静默忽略差异。
- **外部调用 cassette**：`cassette` 包按服务（`openai`、`mcp:<server>`、`subscription` 等）录制/回放 HTTP 请求，使用版本化 `remilia.cassette/v1` 文件、按同一脱敏规则规范化的请求指纹匹配（`redact_headers`/`redact_query` 及敏感头/查询值轮换仍命中）、请求/响应大小限制、`fail|record|passthrough|fallback` miss 策略、敏感头/查询/JSON 字段与显式秘密（含 JSON 转义形态）脱敏；replay 默认不访问网络，录制写盘原子替换并在中断时清理临时文件。确定性模式未配置 cassette 时安装 reject guard，阻断外部调用并在报告中记录 `unrecorded_external_call`。
- **兼容性**：不传 `-deterministic` 且配置未开启时沿用旧路径与报告字段（不输出确定性附加字段）；旧 baseline/diff 与退出码 0/1/2/3 保持兼容。

仍可能出现差异（确定性报告中会显式列出对应边界）：

- 插件内部直接调用 `time.Now()`/`time.Since`/`math/rand` 或自建 `http.Client` 的逻辑不受注入时钟/随机/cassette 控制；
- 依赖平台 service（`Services["platform"]`）的 handler 在离线回放中拿不到适配器，会走降级/报错分支；
- `-state-dir` 指向的状态快照与生产当前状态不同，或 memory state 为空，会改变依赖配置/角色的 handler 结果；
- 未改用注入原语的插件定时器仍按墙钟；虚拟时间只推进通过 `Scheduler` 注册的任务和插件显式使用的 `*clock.Virtual` 定时器；
- 默认非确定性回放中报告 `generated_at`、`duration_ms`、`latency_ms` 是墙钟元数据，diff 不比较它们（确定性模式已归一化）。

## 6. 报告与 diff schema

回放报告（`remilia.replay/v1`）：

```json
{
  "schema": "remilia.replay/v1",
  "account": {"tenant": "default", "platform": "onebot", "account": "10001"},
  "from": "2026-12-01T00:00:00Z",
  "to": "2026-12-13T23:59:59.999999999Z",
  "generated_at": "2026-12-13T12:00:00Z",
  "distribution_version": "2.0.1",
  "framework_version": "v2.0.0",
  "summary": {"events": 2, "handled": 2, "matched": 2, "errors": 0, "effects": 2, "duration_ms": 4},
  "events": [{
    "seq": 1,
    "receipt": "..",
    "event_id": "..",
    "dedup_key": "..",
    "kind": "group_message",
    "chat_id": "..",
    "user_id": "..",
    "occurred_at": "..",
    "received_at": "..",
    "handlers": ["ping/group"],
    "effects": [{
      "action": "send",
      "chat_id": "..",
      "message_digest": "sha256:..",
      "dedup_key": "effect:.."
    }],
    "latency_ms": 0
  }]
}
```

diff 报告（`remilia.replay-diff/v1`）要求基线与候选的账号、`from`/`to` 窗口一致，
否则返回错误（#345）；按 `receipt`（缺失时 dedup key/seq）匹配事件，逐事件输出：

- `handlers_changed`（排序后的 handler 集合）；
- `effect_added`/`effect_removed`/`effect_changed`（按序位置）；
- `error_changed`；
- 只在基线出现的事件 `event_removed`，只在候选出现的事件 `event_added`。

消息体不落盘，只保留 `sha256(canonical JSON(effect.Message))`。

确定性模式（#441）在报告 schema 中追加字段（旧字段/旧报告保持兼容）：

```json
{
  "determinism": {
    "enabled": true,
    "seed": "42",
    "virtual_clock": true,
    "virtual_start": "2026-12-01T00:00:00Z",
    "virtual_end": "2026-12-13T23:59:59Z",
    "normalized": true
  },
  "scheduled_effects": [
    {"seq": 1, "at": "2026-12-01T00:00:10Z", "effect": {"action": "send", "chat_id": "..", "message_digest": "sha256:..", "dedup_key": ".."}}
  ],
  "nondeterminism": [
    {"kind": "platform_service", "boundary": "platform", "detail": ".."},
    {"kind": "unrecorded_external_call", "detail": "http GET https://example.invalid/path?token=REDACTED"}
  ]
}
```

## 7. 影子模式

不需要额外 daemon：生产继续运行，另起 `remilia-replay` 进程对同一 WAL 目录
（或 Redis Stream）做只读历史读取。WAL 路径不会打开写句柄、不会恢复/压缩/
trim；Redis 路径只发 `XRANGE`。候选构建的输出与生产基线报告 diff，即为
shadow 对比结果。

注意：WAL 目录的“只读”依赖 `wal.OpenHistory`，**不要**让回放进程调用
`wal.Open`/`app.BuildSpool`，那会执行恢复与压缩。

## 8. 隐私与保留

- 归档/Stream 中的 `Raw.Payload` 包含平台原始事件，可能有消息正文、昵称、
  用户/群 ID、媒体 URL；WAL 归档文件权限 `0600`，目录 `0755`，但不加密。
- 回放报告只含摘要和 ID，不含消息正文；但 report 仍可能包含用户/群 ID，
  应按内部运维数据管理。
- 合规删除：删除 `<spool_dir>/history/` 下对应 UTC 日期文件，或按
  `history_retention` 设置更短窗口；Redis 使用部署方的保留策略。
- 回放进程应使用生产配置的**副本**或只读凭据；不要把 `-state-dir` 指向
  生产目录。
- 不要 `--send`：CLI 不提供该开关，Recorder 也没有发送实现。

## 9. 已知缺口

- WAL 归档只在压缩发生时产生；如果日志长期未达到回收阈值，历史仍只来自
  `wal.log`，关闭进程后未归档记录仍可读，但被截断/手工删除后不可恢复。
- WAL 压缩换入的极短窗口内，`wal.log` 可能暂时不可见，或只读快照读到未写完
  的尾部；该次回放可能漏掉最新记录，重试即可。
- 没有内置的“报告加密/脱敏”后处理；需要时在管道层处理。cassette 仅对进入磁带存储的请求头/查询/JSON 字符串字段与显式 `redact_values`（原始字节及 JSON 转义形态）脱敏，JSON 输出保持合法结构；响应正文仍可能包含业务敏感内容，磁带目录应按内部敏感数据管理（`0600`/`0700`）。
- 默认离线回放不重放 scheduler/后台任务；确定性模式会按虚拟时间推进 `Scheduler` 任务，但媒体上传/平台查询/未注入客户端的外部调用仍不可验证，并在 `nondeterminism` 中提示。
- cassette 只覆盖通过 `plugin.ServiceHTTPClient`/`cassette.Manager.Client`/`egress.WithHTTPClient` 注入的 HTTP 边界；平台 WebSocket/媒体流与直接自建 HTTP 客户端不在录制范围。
- Redis Streams 不提供跨 key 的一致性快照；shadow 读取期间的新事件可能
  落在窗口边缘。
