# 出站事件订阅（egress，#237）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的 ingress（webhook / WS）把平台事件规范化后进入 spool 与 handler；egress 是它的
另一半：把**已解码、已派发的事件**和**已成功发送的效果**以版本化 JSON 信封推送给外部
系统。外部审计、检索、告警、数据仓库不再需要抓日志、轮询 metrics 或从插件代码里发
HTTP 请求。

egress 默认关闭。未配置 `egress.enabled: true` 时不会创建 dispatcher、不启动 goroutine，
入口与消息发送路径完全不变。

## 1. 语义

| 环节 | 语义 |
| --- | --- |
| 发布（runtime → dispatcher） | **非阻塞、best-effort**。每个订阅独立有界队列；队列满按策略丢弃并计数。 |
| 投递（dispatcher → webhook） | **at-least-once**。失败按指数退避重试；重试耗尽/不可重试写入 DLQ。 |
| 事件发布时机 | 事件成功提交给 chat actor 之后（`PublishEvent`）。handler 失败不会撤销发布。 |
| 效果发布时机 | 平台发送成功之后（`PublishEffect`）。发送失败不发布；被 `DedupSend` 抑制的重复发送不会重复发布。 |
| 关闭 | `Close` 先停止接收，再排空队列；超时后剩余项写 DLQ（`reason=shutdown`，attempts=0）。 |

因此：

- egress 停机、接收方挂起或网络故障**不会**回压 ingress、spool、handler 或消息发送；
  症状是 `remilia_v2_egress_dropped_total` / `queue_depth` 增长。
- 运维通过 `remilia-dlq` 重新入队的信封不会因队列已满而触发 `drop_policy` 丢弃：
  导入只填充当前可用队列槽位，未入队条目保留在 requeue 文件等待下次启动。
- 需要“绝不丢失”的消费者应直接消费 spool/outbox；egress 是外部推送通道，不是第二份
  durable 事件日志。
- 由于进程崩溃、队列丢弃、订阅被移除，发布侧是 best-effort；投递侧的重试与 DLQ 只保证
  已入队的信封至少尝试到一次成功或进入 DLQ。
- 重放/接管/发送去重过期后重试可能让同一 `id` 出现多次；接收方应按
  `X-Remilia-Delivery`/`id` 做幂等。

## 2. 配置

```yaml
egress:
  enabled: false              # 默认关闭
  queue_size: 256             # 每个订阅的队列上限
  workers: 1                  # 每个订阅的并发投递 worker 数（1 保持顺序）
  drop_policy: drop_oldest    # drop_oldest | drop_newest
  dlq_dir: data/v2/egress/dlq # JSONL 死信目录
  # 有界保留/轮转（#648；默认 256MiB / 100000 条 / 720h / 3 个归档）
  # dlq_retention:
  #   max_bytes: 268435456
  #   max_records: 100000
  #   max_age: 720h
  #   archive_dir: ""        # 非空时裁剪记录归档，按 max_archives 保留最新
  #   max_archives: 3
  # dlq_max_list_records: 10000
  subscriptions:
    - name: audit             # 唯一；[A-Za-z0-9][A-Za-z0-9._-]{0,63}
      url: "https://audit.example.com/remilia/events"
      secret: "${EGRESS_AUDIT_SECRET}"
      secret_previous: "${EGRESS_AUDIT_SECRET_OLD}"   # 轮换期间可选
      timeout: 10s
      retry:
        max: 5                # 最大尝试次数（含首次）
        backoff: 500ms        # 首次退避，之后指数翻倍
        max_backoff: 30s      # 单次退避上限
      filters:
        tenants: [default]
        platforms: [onebot, telegram]
        accounts: ["default/onebot/10001"]   # tenant/platform/account
        kinds: [group_message, private_message]
        types: [event]        # event | effect
```

字段说明：

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `false` | 关闭时不校验/不创建 dispatcher（但配置了的订阅仍会做格式校验）。 |
| `queue_size` | `256` | 单订阅队列；队列满只丢弃并计数，不阻塞发布方。 |
| `workers` | `1` | 单订阅并发投递数；>1 时同一订阅内不保证顺序。 |
| `drop_policy` | `drop_oldest` | 队列满时丢最旧（保留新事件）或丢最新。 |
| `dlq_dir` | `data/v2/egress/dlq` | 死信目录；启用时必填（默认值由配置解析填充）。 |
| `dlq_retention.*` | 有界默认（256 MiB / 100000 条 / 720h / 3 归档） | 见 §5.1；显式 `disabled: true` 才关闭全部限制；负数/0s 关闭对应维度（无界需显式配置）。 |
| `dlq_max_list_records` | `10000` | 运维列表默认上限；超出返回 typed limit 错误，避免大文件无界内存。 |
| `name` | — | 订阅名，唯一，进入 metrics label 与 DLQ 文件名。 |
| `url` | — | 只允许 `https`；`http` 仅允许 `localhost`/回环 IP。URL 不得内嵌 `user:pass@`。默认客户端不会跟随跨源、降级或会改写签名 POST 的重定向，详见第 5 节。 |
| `secret` | — | HMAC 密钥，必填；只用于签名，不写日志/metrics。 |
| `secret_previous` | 空 | 轮换期间的旧密钥；发送端仍用 `secret` 签名。 |
| `timeout` | `10s` | 单次 HTTP 请求超时（`context.WithTimeout`）。 |
| `retry.max` | `5` | 最大尝试次数（含首次），必须 ≥1。 |
| `retry.backoff` | `500ms` | 首次退避；第 N 次重试约为 `backoff * 2^(N-1)`。 |
| `retry.max_backoff` | `30s` | 单次退避上限；`Retry-After` 也会被截断。 |
| `filters.*` | 空 | 空列表表示不限制；所有维度是 AND 关系。 |

`filters` 语义：

- `tenants` / `platforms`：精确匹配 `event.tenant` / `event.platform`。
- `accounts`：匹配 `tenant/platform/account` 完整键（不是裸 account id）。
- `kinds`：事件的 `Kind`（`group_message` 等）或效果的 `Action`（`send`/`edit`/…）。
- `types`：`event` 或 `effect`。

订阅名、URL、secret 与 filter 都在 `--check` / 启动时校验；未知字段由
`yaml.KnownFields(true)` 拒绝，避免拼写错误静默失效。

`egress` 不在 `logging.*` 热加载子集内：修改配置（包括 secret 轮换）后需要重启进程
才能生效。

## 3. Wire schema 与脱敏

每个请求体是一个 `Envelope`（`schema=1`）：

```json
{
  "schema": 1,
  "id": "01J...",
  "type": "event",
  "tenant": "default",
  "platform": "onebot",
  "account": "10001",
  "kind": "group_message",
  "occurred_at": "2026-12-13T10:00:00Z",
  "trace_id": "4bf92f...",
  "event": {
    "schema": 1,
    "id": "01J...",
    "dedup_key": "sha256:...",
    "native_id": "12345",
    "kind": "group_message",
    "occurred_at": "2026-12-13T10:00:00Z",
    "received_at": "2026-12-13T10:00:00.120Z",
    "chat": {"id": "987654", "is_group": true},
    "sender": {"id": "42", "display_name": "..."},
    "segments": [
      {"type": "text", "text": "hello"},
      {"type": "image", "url": "https://cdn.../a.png", "media_hash": "sha256:...", "mime": "image/png", "size": 1234}
    ],
    "caps": {}
  }
}
```

- `type=effect` 时使用 `effect` 字段，`kind` 是 `Effect.Action`（如 `send`）；
  `occurred_at` 表示发送成功的时刻（effect 本身没有事件时间）。
- 示例中的 `event` 省略了与信封重复的 `tenant`/`platform`/`account` 等字段；实际载荷
  是完整的规范化事件。
- `schema` 只增不改；接收方必须拒绝 `schema > 1`（不要猜测未来字段）。
- `id` 优先取 `Event.ID`/`Effect.ID`，为空时回落到 `DedupKey`，用于接收方幂等与排障。
- `trace_id` 只对事件存在；可直接接入现有 OpenTelemetry 链路。

### 脱敏 规则

信封只包含规范化字段。发布前**强制剥离**：

- `event.refs`：平台扩展/原始 payload，可能包含平台凭据或用户原始数据。
- `segment.extra`（事件与效果都适用）：适配器私有字段，可能包含本机 `file_path`、
  上传句柄或平台 token。

保留的媒体引用只有 `media_hash`、`url`、`media_id`、`mime`、`size`；**不包含媒体字节、
本地路径或原始平台响应**。URL 中的 userinfo（`user:pass@host`）会被去掉，`Sender`、
`Caps.Mentions` 与效果段的 URL 同样处理。注意 `url` 可能是平台临时 CDN 链接（可能带
临时签名），接收方应把它当作敏感/不可信输入；egress 不会替接收方代理/缓存媒体。

secret、Authorization、平台 token 不属于 envelope 字段，也不会写日志或 metrics。

## 4. 签名与防重放

请求头：

| Header | 值 |
| --- | --- |
| `X-Remilia-Timestamp` | Unix 秒 |
| `X-Remilia-Signature` | `sha256=HMAC-SHA256(secret, timestamp + "." + body)` |
| `X-Remilia-Event` | `<type>.<kind>`，如 `event.group_message`、`effect.send` |
| `X-Remilia-Delivery` | `Envelope.ID` |
| `X-Remilia-Schema` | `Envelope.Schema` |
| `Content-Type` | `application/json` |

接收方校验顺序（Go 示例）：

```go
body, _ := io.ReadAll(r.Body)
err := egress.VerifySignature(
    r.Header.Get(egress.HeaderSignature),
    r.Header.Get(egress.HeaderTimestamp),
    body,
    time.Now(),
    5*time.Minute,           // 防重放窗口；前后各 5 分钟
    currentSecret,
    previousSecret,          // 轮换期间同时接受
)
if err != nil { http.Error(w, "bad signature", http.StatusUnauthorized); return }
```

- 先校验时间窗口，再以常量时间比较签名；两者都失败时统一返回 401。
- 窗口外的时间戳必须拒绝（重放攻击）；建议接收方同时按 `X-Remilia-Delivery` 做幂等。
- 2xx 视为成功；否则按第 5 节分类。

### 重定向策略

默认 HTTP webhook Sink（`HTTPConfig.Client == nil`）不会跟随任意重定向（#562）：

- 只允许停留在与初始请求及每个已访问跳同源的地址（scheme、host、有效端口一致；
  省略端口按 scheme 默认端口归一化），目标必须是 `https` 或回环 `http`；拒绝跨主机/
  跨端口、HTTPS→HTTP 降级、非 `http(s)` scheme、userinfo 与超过 10 跳的循环。
- `301`/`302`/`303` 会把签名 POST 改写为无 body 的 GET，无法保持签名语义，因此即使
  同源也拒绝；只有同源 `307`/`308` 会被跟随，并保留 POST 方法、原始请求体与
  `X-Remilia-*` 签名头（HMAC 仍对应原 timestamp/body）。
- 未被跟随或策略拒绝的 3xx、缺少 `Location` 的 3xx、畸形 `Location` 都视为失败：
  不会向重定向目标发送请求、签名头或请求体；作为不可重试失败计入
  `failed_total` 并写入 DLQ。DLQ `status` 为原 3xx（畸形 `Location` 无可用状态码时为
  0），`reason` 只包含固定的 `redirect rejected` 分类原因，不包含 secret、URL/Location
  或响应正文。
- 通过 `WithHTTPClient` 或 `HTTPConfig.Client` 注入的自定义 `HTTPDoer` 保留调用方自己的
  重定向策略与错误处理，不受默认策略覆盖。

### secret 轮换

发送端始终用 `secret` 签名。轮换步骤：

1. 接收方同时接受新旧密钥（例如上面的 `VerifySignature(..., current, previous)`）。
2. 配置 `secret_previous: <旧引用/旧值>`、`secret: <新引用/新值>`；
   密钥引用（`secret:file/...@v2`）变更可由配置热加载原子应用到发送端，无需重启；
   此后所有请求都用新密钥签名。
3. 观察接收方旧密钥命中归零（至少覆盖最长重试窗口 + 队列排空时间）后，删除
   `secret_previous`，接收方删除旧密钥。

`secret_previous` 只影响接收方校验示例/文档，不改变发送端签名；配置里保留它是为了
让轮换状态在单一配置中可见、可审计。引用解析失败/超时会拒绝整份配置并保留旧密钥。
密钥引用/provider 与轮换详见 [密钥引用与信封加密](SECRETS.md)。

## 5. 重试与 DLQ

单次投递结果分类：

| 结果 | 行为 |
| --- | --- |
| 2xx | 成功，`delivered_total++` |
| 同源 307/308 | 按重定向策略跟随（最多 10 跳，保留 POST/body/签名头）；按最终响应分类 |
| 3xx 未跟随/策略拒绝/无或畸形 `Location` | 不可重试，直接 DLQ（`status` 为原 3xx；畸形 `Location` 为 0），不向目标转发请求/签名头/body |
| 429 / 5xx | 可重试；按指数退避 + ±20% 抖动重试，尊重 `Retry-After`（上限 `max_backoff`） |
| 408/425/其他 4xx | 不可重试，直接 DLQ |
| 网络错误、超时、连接重置 | 可重试 |
| 重试次数达到 `retry.max` | 写 DLQ |
| 进程关闭 | 在途项/剩余队列写 DLQ（`reason=shutdown`） |

每次失败尝试都会增加 `remilia_v2_egress_failed_total`；只有最终写入 DLQ 才增加
`remilia_v2_egress_dlq_total`。

### DLQ 布局

```text
<dlq_dir>/
  audit.jsonl             # 每个订阅一个 JSONL；一行一条死信
  audit.requeue.jsonl     # remilia-dlq 手动 requeue 的待重新入队信封
```

死信记录：

```json
{
  "time": "2026-12-13T10:00:05Z",
  "subscription": "audit",
  "delivery_id": "01J...",
  "type": "event",
  "kind": "group_message",
  "attempts": 5,
  "status": 503,
  "reason": "egress: receiver returned 503 Service Unavailable",
  "body_hash": "sha256:...",
  "body": { "...": "原始 Envelope" }
}
```

- `body_hash` 是原始信封 JSON 的 sha256，requeue 时校验完整性。
- `reason` 只含错误文本，不含 secret 或响应正文。
- 文件权限 `0600`，目录 `0700`；**不支持多个进程共享同一 `dlq_dir`**。

### 列出与重新入队

```bash
# 列出某个订阅的死信（JSON 数组）
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-list

# 把一条死信移入 requeue 文件，下一次 dispatcher 启动时重新入队
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-requeue 01J...
```

重新入队语义：

1. `-egress-requeue` 从 `audit.jsonl` 移除该记录，并把原始信封追加到
   `audit.requeue.jsonl`。
2. 重启进程时 `egress.New` 读取 requeue 文件，按订阅当前 filter 重新入队。
   导入只写入队列当前可用槽位，**不走实时发布的 `drop_policy` 丢弃路径**，
   因此 requeue 导入不会增加 `remilia_v2_egress_dropped_total`。
3. 只有实际入队（以及 filter 已不匹配而跳过）的信封才会从 requeue 文件移除；
   队列已满或已关闭时，当前及后续匹配信封按原顺序原子写回
   `audit.requeue.jsonl`，留待下次启动继续导入。任何情况下都不会在未投递且
   未写入 DLQ 时清空 requeue 文件。
4. filter 已不再匹配的信封会被跳过（不再投递）。
5. 实时发布（`PublishEvent`/`PublishEffect`）队列满时仍按 `drop_policy` 丢弃并
   计数；requeue 不是“绕过背压”的通道——它通过保留未导入条目等待容量，
   不会无限占用内存队列。

运行中的进程不会热加载 requeue 文件；如果不想重启，可先把节点从负载摘除，执行
requeue 后再恢复。

### 5.1 有界保留、轮转与清理（#648）

- 每个订阅 `audit.jsonl` 的写入在进程内锁保护下按 `dlq_retention` 执行裁剪：`max_bytes`（单条记录本身超限时返回 typed `ErrRecordTooLarge` 且不改写旧文件）、`max_records`、`max_age`（按记录 `time` 字段，假时钟/测试可注入）；默认有界，只有显式 `disabled: true` 或对应维度负值才关闭。被裁剪的完整记录追加到 `archive_dir`（如配置），归档数按 `max_archives` 保留最新，旧归档删除。
- 轮转使用同目录临时文件 + fsync + rename 原子替换；读取/列表/requeue 期间轮转不会丢帧或破坏记录；末尾残缺（torn tail）在下次写入/裁剪时修复并保留此前有效帧；写/fsync/归档失败会返回错误且不改写活跃文件。
- 运维 CLI（兼容既有 `--list`/`--requeue`）：

```bash
# 查看 subscription 文件统计（records/malformed/torn_tail/bytes/oldest/newest）
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-stats

# 有界列出（默认/显式上限，超过返回 typed limit 错误，避免整文件读入内存）
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit -egress-list -egress-limit 100

# 手工裁剪（可覆盖保留策略；输出 before/after 统计；与运行中写入互斥）
remilia-dlq -egress-dir data/v2/egress/dlq -egress-subscription audit \
  -egress-prune -egress-max-bytes 104857600 -egress-max-records 50000 -egress-max-age 168h
```

- **logrotate / 磁盘建议**：优先依赖内置保留/归档，将 `dlq_dir` 放在有容量告警的独立数据卷；若使用外部 logrotate 清理历史文件，停写或使用 `copytruncate` 且仅针对已过期轮转文件，**不要直接删除/截断运行中的 `<subscription>.jsonl`**（会破坏 offset/撕裂尾与 requeue 去重假设）。监控 `remilia_v2_egress_dlq_total`、文件大小与 `remilia-dlq -egress-stats`；磁盘写满/只读时 `Append` 返回错误并计入失败，不静默丢弃。Redis Streams 后端不使用 JSONL 保留配置（由 Stream `MAXLEN`/消费组管理）。

## 6. 背压与容量规划

- 发布路径只做一次 JSON 序列化和每订阅入队；不等待网络、不等待 worker。
- 每个订阅独立队列与 worker，互相隔离；一个慢订阅者不会影响其他订阅或 ingress。
- 队列满时的丢弃策略（仅作用于实时发布；requeue 导入按第 5 节保留未入队条目）：
  - `drop_oldest`（默认）：保留最新事件，适合“只要最新状态”的消费者。
  - `drop_newest`：保留队列中已有事件，适合严格 FIFO 但不能丢失已接受事件的场景
    （仍然可能丢新事件）。
- 容量建议：`queue_size` 覆盖“接收方最长可接受中断时间 × 事件速率”。
  例如 200 events/s、允许 30s 抖动，至少需要 6000。队列越大，内存与重启排空时间越高。
- `timeout` 应小于接收方的网关超时；`workers` > 1 会并行投递同一订阅，可能乱序。

## 7. Metrics

`/metrics` 新增（label：`node`、`subscription`）：

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `remilia_v2_egress_delivered_total` | counter | 成功投递的信封数 |
| `remilia_v2_egress_failed_total` | counter | 失败的投递尝试数（含重试） |
| `remilia_v2_egress_dropped_total` | counter | 队列满丢弃的信封数 |
| `remilia_v2_egress_queue_depth` | gauge | 当前排队信封数 |
| `remilia_v2_egress_dlq_total` | counter | 写入 DLQ 的信封数 |

排障顺序：

1. `dropped_total` 增长：接收方太慢或 `queue_size` 太小；先看接收方延迟，再扩容。
2. `failed_total` 增长但 `delivered_total` 也增长：接收方间歇性失败，重试在生效。
3. `dlq_total` 增长：检查 DLQ 的 `status`/`reason`；4xx 通常是接收方拒收（鉴权、
   schema、URL），5xx 通常是接收方故障。
4. `queue_depth` 持续接近 `queue_size`：worker 不够或 `timeout` 过大。

## 8. 编程接口与 Redis Streams 后端

`egress` 包对外提供：

```go
type Sink interface {
    Deliver(ctx context.Context, d Delivery) error
    Close(ctx context.Context) error
}

d, err := egress.New(cfg, egress.WithLogger(logger), egress.WithSinkFactory(factory))
d.PublishEvent(ctx, ev)               // 非阻塞
d.PublishEffect(ctx, account, effect) // 非阻塞
stats := d.Stats()
err = d.Close(ctx)
```

默认 HTTP webhook Sink 也支持 `egress.WithHTTPClient(client)` 注入自定义 `HTTPDoer`（例如
`cassette.Manager.Client("egress")`）；用于测试或 #441 外部调用录制/回放时不会改变生产默认
的真实 `http.Client` 行为。默认客户端仅在未注入时创建并强制第 5 节的重定向策略；
注入的客户端保留调用方自身的重定向策略。

默认后端是 HTTP webhook。需要 Redis Streams 时使用 `egress/redis` 适配器（纯编程接口，
YAML 不提供 backend 开关，避免一个订阅同时出现 `url`/`stream`）：

```go
sub := egress.Subscription{
    Name: "stream", URL: "https://egress.internal/redis", Secret: "unused",
    Timeout: time.Second,
    Retry: egress.RetryPolicy{Max: 5, Backoff: 500 * time.Millisecond, MaxBackoff: 30 * time.Second},
}
sink, err := redis.Open(ctx, redis.Config{
    Addr: "127.0.0.1:6379", Stream: "remilia:egress", MaxLen: 100000,
})
d, err := egress.New(egress.Config{
    Enabled: true, DLQDir: "data/v2/egress/dlq", Subscriptions: []egress.Subscription{sub},
}, egress.WithSinkFactory(func(egress.Subscription) (egress.Sink, error) {
    return sink, nil
}))
```

自定义 sink 工厂忽略 `url`/`secret`，但订阅仍会经过统一校验（name/URL/secret/retry/
filters）；URL 使用逻辑占位值即可。

Stream 字段：`schema`、`id`、`type`、`tenant`、`platform`、`account`、`kind`、`body`
（完整 Envelope JSON）。Redis 集成测试只在设置 `REDIS_URL` 时运行。

## 9. 与其它能力的关系

- **spool**：入口的 durable 队列；egress 不替代 spool，也不改变提交语义。
- **outbox**：效果发送的 durable 队列；egress 只在发送成功后发布，不参与重试。
- **handler DLQ**（`dlq.dir`）：handler 失败的死信；与 egress DLQ 是两套文件，
  目录不要混用。检查与重投见 [Handler 死信检查与重投](./DLQ.md)。
- **media**（#238）：egress 只携带 `media_hash`/`url`，不传输字节；需要字节时由接收方
  通过自己的媒体通道获取。
