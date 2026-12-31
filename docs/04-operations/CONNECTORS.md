# 通用入站连接器（connector/source SDK，#439）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的平台适配器（OneBot/Telegram/Satori/...）面向聊天平台；外部 CI、监控告警、RSS/Atom 订阅等**非聊天入站事件**过去需要再写一个平台适配器。`connector` 提供通用的入站连接器/source SDK 与两个内置实现：

- **webhook**：带 HMAC + 时间戳防重放的签名 HTTP 入站；
- **poll**：RSS/Atom 条件 HTTP 轮询（`ETag`/`Last-Modified` + 指数退避 + 持久游标）。

连接器事件使用**标准 `event.Event` wire**，由账号 Runtime 的普通 `Source → Spool → Ack/CommitCursor → Codec → Engine → Plugin/Outbox` 路径处理；平台适配器、Source/Spool 契约与事件/效果 wire 均不改变。连接器是 `egress`（#237，出站）的入站对应物，不包含工作流/动作引擎、托管 webhook 中继或代理。

## 1. 连接器契约（SDK）

`connector.Source` 在现有 `transport.Source` 与 `transport.CursorCommitter` 之上增加名称、类型、就绪与状态快照：

```go
type Source interface {
    transport.Source              // Identity/Connect/Recv/Ack/Nack/Shard/Close
    transport.CursorCommitter     // CommitCursor（webhook 无游标）
    Name() string
    Type() Type                   // webhook | poll
    Ready() bool
    Status() Stats
    LastError() error             // 持久性入口错误（驱动 /readyz）
    LastErrorAt() time.Time
}
```

### 1.1 生命周期与确认顺序

1. **Connect**：校验并加载必要资源（webhook 开始监听；poll 加载 `state.Store` 游标/健康状态）。重复 Connect 返回 `connector.ErrAlreadyConnected`；未 Connect 调用 Recv 返回 `ErrNotConnected`。
2. **Recv**：返回一条或多条 `transport.Delivery`。Delivery 的 `Raw.Payload` 是标准 `event.Event` JSON，`Raw.Headers[connector.HeaderConnector]` 仅为连接器名标记（原始 HTTP 头/secret 绝不写入 spool/历史），`Receipt` 等于事件的确定性 `DedupKey`。
3. **Spool append → Ack**：Runtime 先把 Delivery durable 写入 spool；成功后才调用 `Source.Ack`。
   - webhook 的 HTTP handler 在入队后等待对应 `Receipt` 的 `Ack` 才返回 `200`；spool 配额/故障导致 append 失败时 Runtime 调用 `Nack`，handler 返回 `503` 让上游重试。
   - poll 只有 `Ack` 过的 Delivery 才从待确认队列移除；`Nack` 保留 Delivery 以便下次 Recv 重试。
4. **CommitCursor**：Runtime 在 Append/Ack 之后调用 `CommitCursor(ctx, cursor)`；poll 在此把 Seen 集合、`ETag`/`Last-Modified` 与健康状态持久化到账号作用域 `state.Store`。webhook 没有游标，返回 `ErrInvalidCursor`。
5. **Close**：幂等；关闭后 `Ready=false`，Recv/Connect 返回 `ErrClosed`。

> 连接器不自行猜测“平台 ACK”。其 `Ack` 只由 Runtime 在 durable spool append 之后调用；`CommitCursor` 使用去取消的持久化上下文，保证 shutdown 竞态中已确认事件的游标更新不会丢失。

### 1.2 确定性事件身份

事件由 `connector.MakeDedupKey(account, sourceName, chatID, nativeID)` 生成确定性去重键：

- 哈希输入包含账号租户/账号、账号 platform + 连接器名（platform 维度 `<account.platform>/connector/<name>`）、`chatID` 与 `nativeID`；
- 同一账号下不同连接器、不同账号/平台、重启/重放后同一入站身份都不会碰撞；相同入站重试得到相同 `DedupKey`；
- `Delivery.Receipt = Event.DedupKey`，`Event.ID = connector:<name>:<dedupKey>`；
- 同一事件在 spool 按 Receipt 去重，Runtime worker-side `Dedup.Claim(receipt, epoch)` 抑制重复处理；插件效果 `DedupKey` 继承事件键；
- 事件仍携带账号的 `Tenant/Platform/Account`，因此现有引擎 matcher、插件账号作用域与 egress 过滤保持不变。

### 1.3 错误分类

所有连接器错误包装 `connector` 哨兵错误，HTTP/状态映射与运维告警可以稳定分类：

| 哨兵错误 | 含义 |
| --- | --- |
| `ErrInvalidConfig` | 配置/模板/URL/secret_file 非法 |
| `ErrNotConnected` / `ErrAlreadyConnected` / `ErrClosed` | 生命周期错误 |
| `ErrNotReady` | webhook 未监听/已关闭，请求返回 503 |
| `ErrInvalidSignature` | 签名缺失、格式错误或不匹配（401） |
| `ErrTimestampOutsideWindow` | 时间戳缺失/非法/超出防重放窗口（401） |
| `ErrBodyTooLarge` | 请求/响应体超过大小上限（webhook 413） |
| `ErrUnsupportedMediaType` | Content-Type 不在允许列表（415） |
| `ErrInvalidPayload` | JSON/feed 等原始 payload 无法解析（webhook 400） |
| `ErrMapping` | payload→Event 模板映射失败或时间格式非法（webhook 400） |
| `ErrUpstream` | 轮询上游 HTTP 非 2xx、超时或网络失败 |
| `ErrParse` | RSS/Atom XML 解析失败 |
| `ErrState` | 游标/健康状态读写失败或 schema 不兼容 |
| `ErrBackpressure` / `ErrSpoolUnavailable` | 入口队列/spool 背压 |
| `ErrInvalidCursor` | 游标格式非法或不属于当前连接器 |
| `ErrListen` / `ErrInvalidRequest` | webhook 监听失败 / HTTP 方法非法 |

错误文本、状态、日志、audit 与 `/api/v1/connectors` 均不包含 secret、`Authorization` 头值或 URL 凭据；`connector.RedactString` 在写入状态前统一脱敏。

## 2. 一致性套件（conformance）

`connector/conformance` 是可复用测试套件，不依赖任何平台适配器。新增连接器实现只需提供 `Subject`（构造 `connector.Source` + 入站触发器 `Driver`）：

```go
import (
    "testing"

    "github.com/KomeiDiSanXian/remilia/v2/connector"
    "github.com/KomeiDiSanXian/remilia/v2/connector/conformance"
)

func TestMyConnectorConformance(t *testing.T) {
    conformance.Run(t, conformance.Subject{
        Name:    "my-source",
        Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "a"},
        New: func(tb testing.TB, env conformance.Env) (connector.Source, conformance.Driver, error) {
            src, err := myconnector.New(myConfig(env.Name, env.Account, env.State))
            return src, myDriver(src), err
        },
    })
}
```

套件验证：

- **生命周期/就绪/错误分类**：Connect 前后 `Ready`、重复 Connect → `ErrAlreadyConnected`、未连接 Recv → `ErrNotConnected`、关闭后 Recv/Connect → `ErrClosed`、Close 幂等、非法游标 → `ErrInvalidCursor`、未知 Receipt 的 Ack/Nack 幂等；
- **delivery 契约**：Connector 标记头等于连接器名、payload 可被 `connector.Codec` 解码为合法 `event.Event`、`Receipt == DedupKey`、账号身份一致；
- **确定性去重身份**：独立的新 source/state 重放同一逻辑入站事件得到相同 Receipt/DedupKey，spool 第二次 Append 计入 Deduped；
- **Append/Ack/游标**：按 Append→Ack→CommitCursor 顺序驱动，Ack/CommitCursor 幂等；带游标的连接器重启后可用同一 state 继续提交；
- **取消/关闭**：已取消/超时 context 的 Recv 返回 `context.Canceled`/`context.DeadlineExceeded`。

套件自身的测试使用无网络、无平台适配器的假 source（`connector/conformance/conformance_test.go`）；内置 webhook 与 poll 也运行同一套件。运行：

```bash
go test -count=1 -race -shuffle=on ./connector/...
```

## 3. 配置与账号作用域

连接器配置位于 `accounts[].connectors`（每个账号一组，名称账号内唯一；`enabled` 省略默认 `true`，显式 `false` 时仍做静态校验但不启动源）。未知字段由 `yaml.KnownFields(true)` 严格拒绝；`--check` 与启动路径共用同一校验（模板预编译、URL/头/时长/枚举校验）。

```yaml
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:8080"}
    connectors:
      - name: ci
        type: webhook
        enabled: true
        webhook:
          listen: "127.0.0.1:9001"   # 必须显式配置；对外暴露请置于反向代理后
          path: "/connectors/ci"
          secret: "${CI_WEBHOOK_SECRET}"        # 或 secret_file: /run/secrets/ci-hmac
          secret_previous: ""                   # 轮换期间可同时接受旧密钥
          replay_window: 5m                     # 默认 5m；前后各允许偏差
          max_body_bytes: 1048576               # 默认 4 MiB；超限 413
          content_types: [application/json]     # 默认 application/json
          queue_size: 256                       # 待 Runtime 消费队列上限
          read_header_timeout: 10s
          read_timeout: 30s                     # 请求体读取截止时间（#902）；超时 408
          idle_timeout: 120s                    # keep-alive 空闲连接超时（#902）
          shutdown_timeout: 10s
        mapping:
          kind: notice
          chat_id: "ci/{{ .repo }}"
          chat_name: "{{ .repo }}"
          chat_parent_id: ""
          is_group: true
          is_dm: false
          user_id: "{{ .sender }}"
          user_name: "{{ .sender }}"
          text: "{{ .action }}: {{ .summary }}"
          native_id: "{{ .delivery_id }}"
          occurred_at: "{{ .occurred_at }}"

      - name: feed
        type: poll
        enabled: true
        poll:
          url: "https://example.com/feed.xml"   # https，或回环 http；URL 不允许内嵌凭据
          headers:
            Accept: "application/rss+xml"
          secret: "${FEED_TOKEN}"               # 可选；写入 secret_header
          secret_header: "Authorization"        # 默认 Authorization
          secret_prefix: "Bearer "              # 默认 "Bearer "
          interval: 30s
          timeout: 10s
          max_body_bytes: 4194304
          max_items: 100
          max_seen: 1024
          backoff_initial: 1s
          backoff_max: 30s
          user_agent: "remilia-connector-poll/1"
        mapping:
          kind: notice
          chat_id: "connector:feed"             # 省略/空时默认 connector:<name>
          user_id: "{{ .author }}"              # 空结果回落 connector:<name>
          user_name: "{{ upper .author }}"
          text: "{{ .title }}{{ if .summary }}: {{ .summary }}{{ end }}"
          native_id: "{{ .dedup_id }}"
          occurred_at: "{{ .published }}"
```

### 3.1 Secret 引用

- `secret` 支持现有配置的 `${ENV}`/`$ENV` 展开（`ParseConfig` 统一处理；doctor 会扫描缺失环境变量）。
- `secret_file` 在构造连接器时读取文件内容并去掉末尾换行；`secret` 与 `secret_file` 互斥，文件为空或不可读启动失败。`--check` 只做静态互斥/必填校验，不读取文件；`doctor` 不读取 secret_file 内容并在报告中脱敏配置中的 secret 值。
- poll 的 `headers` 不要把凭据写死；敏感头建议由 `secret`/`secret_file` 写入 `secret_header`，或使用环境变量引用并确保头名包含 `Authorization`/`Token`/`Key` 等以便 doctor 识别脱敏。
- 连接器状态、metrics、错误、日志与响应不会输出 secret、secret 文件内容、请求头值、URL 查询参数或游标内容。

## 4. Webhook 连接器

### 4.1 签名与防重放

入站请求头默认与 egress 出站签名一致，可直接对接 `egress`：

| Header | 值 |
| --- | --- |
| `X-Remilia-Timestamp` | Unix 秒 |
| `X-Remilia-Signature` | `sha256=HMAC-SHA256(secret, timestamp + "." + body)` |
| `Content-Type` | 允许列表之一（默认 `application/json`，可带参数如 `; charset=utf-8`） |

校验顺序（#902）：方法/就绪 → Content-Type → `Content-Length` 上限预检 → 时间戳窗口（前后各 `replay_window`）与签名头格式预检 → 在 `max_body_bytes` 与 `read_timeout` 截止时间内读取 body → 校验时间戳 + 常量时间签名 → 解析 JSON/映射模板 → Runtime spool append → Ack → `200`。缺失/畸形/过期签名头与超限声明在读取 body 前即被拒绝，避免未认证请求触发无界读取；`secret_previous` 在轮换期间同时接受旧密钥，发送端切换新密钥并重启后即可移除旧值。

本地手工验证示例（Python 标准库生成签名）：

```bash
python - <<'PY'
import hashlib, hmac, json, time, urllib.request
secret = b"local-test-secret"
body = json.dumps({"repo":"demo","sender":"alice","action":"push","summary":"hi",
                   "delivery_id":"manual-1","occurred_at":"2026-12-19T11:59:00Z"}).encode()
ts = str(int(time.time())).encode()
sig = "sha256=" + hmac.new(secret, ts + b"." + body, hashlib.sha256).hexdigest()
req = urllib.request.Request("http://127.0.0.1:9001/connectors/ci", data=body, method="POST",
    headers={"Content-Type":"application/json","X-Remilia-Timestamp":ts.decode(),
             "X-Remilia-Signature":sig})
print(urllib.request.urlopen(req).status)
PY
```

### 4.2 响应状态

| 状态 | 含义 |
| --- | --- |
| `200 OK` | Runtime 已 durable spool append 并 Ack；重复身份同样幂等确认（由 spool/Dedup 吸收） |
| `400 Bad Request` | JSON 无法解析或模板映射失败 |
| `401 Unauthorized` | 签名错误/缺失，或时间戳超出重放窗口（响应正文区分 `invalid signature` / `timestamp outside replay window`） |
| `405 Method Not Allowed` | 非 POST |
| `408 Request Timeout` | 请求体读取超过 `read_timeout` / body deadline（#902） |
| `413 Request Entity Too Large` | 请求体超过 `max_body_bytes`（含 `Content-Length` 预检） |
| `415 Unsupported Media Type` | Content-Type 缺失或不在 `content_types` |
| `503 Service Unavailable` | 未就绪、已关闭、队列背压或 spool Append 失败（Runtime Nack）；上游应重试，相同事件由确定性 DedupKey 去重 |

## 5. 轮询连接器（RSS/Atom）

- 支持 RSS 2.0、RSS 1.0 (RDF) 与 Atom 1.0。
- 每次 HTTP GET 携带已知的 `If-None-Match` / `If-Modified-Since`；服务端 `304 Not Modified` 视为成功且不产生事件。
- 新条目按 `guid`/Atom `id` → `link` → 标题/发布时间/摘要/内容摘要 的顺序生成确定性身份 `dedup_id`（`sha256:` 前缀）。默认映射 `native_id: "{{ .dedup_id }}"`，避免把可能带临时查询参数的链接写入事件字段；需要原始 ID 时模板可用 `{{ .id }}` / `{{ .raw_id }}`。
- 游标/健康状态 JSON 写入 `state.Store` 的 namespace `connector:<name>`、key `cursor`（调用方必须传入账号作用域 Store；内置接线已经 `state.Scoped` 到 `tenant/platform/account`）：

```json
{
  "schema_version": 1,
  "etag": "\"v1\"",
  "last_modified": "Sat, 19 Dec 2026 11:00:00 GMT",
  "seen": ["sha256:..."],
  "last_success": "2026-12-19T12:00:00Z",
  "last_error": "",
  "last_error_at": "...",
  "consecutive_failures": 0,
  "backoff_until": "..."
}
```

- **ETag 持久化时机**：200 响应带有新条目时，新 ETag/Last-Modified 只在本次批次所有条目 Ack 且 `CommitCursor` 完成后写入；批次中途崩溃/退出会沿用旧 ETag 重新拉取，由 Seen + spool Receipt 去重。
- **重启/故障切换**：进程重启或 lease failover 后，新 owner 从同一账号作用域 state 加载游标/Seen/错误状态继续轮询；同一 feed 条目不会重复投递（Seen 命中）。若在 `Ack` 后、`CommitCursor` 前崩溃，重启会重拉条目并得到相同 Receipt，由 spool 去重吸收——这是文档化的 at-least-once 重复窗口。
- **Seen 有界**：`seen` 仅保留最近 `max_seen` 个身份（FIFO 淘汰最旧值），状态增长有界；被淘汰的旧条目若仍出现在 feed 中可能再次生成事件（Receipt 相同，spool 仍会按 Receipt 去重），需要更长去重窗口时调大 `max_seen` / `max_items` 或让 feed 使用稳定 ETag/分页。
- **失败与退避**：HTTP 非 2xx、超时/网络错误、响应超限、XML 解析失败或状态读写失败都会记录持久 `last_error`/`last_error_at`/`consecutive_failures`/`backoff_until`；`Recv` 按 `backoff_initial * 2^(n-1)`（上限 `backoff_max`）等待重试，429/503 的 `Retry-After` 会延长等待（仍受 `backoff_max` 上限约束）；成功后清零并更新 `last_success`。`context` 取消/连接器关闭会立即中止在途请求或退避等待，不会把正常取消记为上游错误。
- 响应体总是被关闭；默认客户端对每一跳重定向重新执行端点准入（仅 HTTPS 或回环 HTTP），拒绝跨主机/跨端口/切换 scheme（含 HTTPS→HTTP 降级）并最多跟随 10 跳；拒绝前清除请求头，`Authorization`/`secret_header` 与自定义秘密头不会转发到不同源或明文目标；注入的 `HTTPClient` 保留调用方自身策略。URL 不允许内嵌 `user:pass@`，`headers` 不允许自行设置条件头 `If-None-Match`/`If-Modified-Since`。

## 6. 事件映射模板

`mapping` 各字段是 Go `text/template` 表达式，配置加载/`--check` 时预编译；未知字段（`missingkey=error`）会在映射阶段返回明确错误而不是输出 `<no value>`。

模板可用数据：

- `.payload`：webhook 解码后的 JSON 值，或 poll feed item 视图 map；
- `.headers`：规范化（Canonical MIME）的请求头 map，例如 `{{ index .headers "X-Remilia-Delivery" }}`；
- `.connector` / `.type` / `.account_key` / `.now`；
- webhook 的 JSON 对象顶层字段同时扁平暴露（如 `{{ .action }}`）；
- poll item 字段：`title`、`link`、`summary`、`content`、`author`、`published`（RFC3339 或空）、`updated`、`feed_title`、`id`、`raw_id`、`dedup_id`、`published_at`。

内置函数：`toJSON`、`trim`、`lower`、`upper`。时间字段 `occurred_at` 支持 RFC3339/RFC3339Nano 或 Unix 秒（13 位毫秒也可识别）；为空时使用接收时间。

字段默认与回落：

- `kind` 默认 `notice`；渲染为空报 `ErrMapping`；
- `chat_id` / `user_id` 渲染为空时默认 `connector:<name>`；
- `text` 默认为 `{{ toJSON .payload }}`（webhook）或 `{{ .title }}{{ if .summary }}: {{ .summary }}{{ end }}`（poll）；为空时不产生文本段；
- `native_id` webhook 默认取 `X-Remilia-Delivery` 请求头，为空时使用原始 body 的 `sha256:` 摘要；poll 默认使用稳定身份摘要 `{{ .dedup_id }}`；
- `is_group` / `is_dm` 为静态 bool（默认 false）。

webhook（GitHub/CI 风格）：

```yaml
mapping:
  kind: notice
  chat_id: "ci/{{ .repo }}"
  chat_name: "{{ .repo }}"
  is_group: true
  user_id: "{{ .sender }}"
  user_name: "{{ .sender }}"
  text: "{{ .action }}: {{ .summary }}"
  native_id: "{{ .delivery_id }}"
  occurred_at: "{{ .occurred_at }}"
```

poll（RSS/Atom）：

```yaml
mapping:
  kind: notice
  chat_id: "feed/{{ .feed_title }}"
  chat_name: "{{ .feed_title }}"
  user_id: "{{ .author }}"
  user_name: "{{ .author }}"
  text: "{{ .title }} {{ .link }}"
  native_id: "{{ .dedup_id }}"
  occurred_at: "{{ .published }}"
```

## 7. Metrics、健康与管理状态

### 7.1 Prometheus 指标

`/metrics` 新增（label：`node`、`tenant`、`platform`、`account`、`connector`、`type`）：

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `remilia_v2_connector_ready` | gauge | 连接器已连接且无持久错误（1/0） |
| `remilia_v2_connector_intake_total` | counter | 入站请求/新条目总数（webhook 请求数；poll 新生成 delivery 数） |
| `remilia_v2_connector_accepted_total` | counter | 已 durable 确认的 delivery 数（webhook 200 响应；poll Ack） |
| `remilia_v2_connector_rejected_total` | counter | 被拒绝/失败的入站请求或条目数 |
| `remilia_v2_connector_duplicates_total` | counter | 重复/已见身份被跳过或幂等确认的次数（poll Seen 命中） |
| `remilia_v2_connector_errors_total` | counter | 处理错误（签名/时间戳/映射/上游/状态等） |
| `remilia_v2_connector_backpressure_total` | counter | spool 不可用/配额/队列满/Nack 背压次数 |
| `remilia_v2_connector_queue_depth` | gauge | 当前等待 Runtime 消费/待确认的 delivery 数 |
| `remilia_v2_connector_last_success_timestamp_seconds` | gauge | 最近一次成功入站/轮询的 Unix 时间（0 表示尚无成功） |
| `remilia_v2_connector_nacks_total` | counter | spool append 失败后的 Nack 次数 |
| `remilia_v2_connector_cursor_errors_total` | counter | 游标/健康状态持久化失败次数 |

### 7.2 Admin 状态与健康

- `GET /api/v1/connectors` 返回 `{node, generated_at, connectors: [connector.Stats...]}`；每项包含 `name`、`type`、`account`、`health`（`ready`、`last_error`、`last_error_at`、`last_success`、`consecutive_failures`、`backoff_until`）、`intake`、`accepted`、`rejected`、`duplicates`、`errors`、`backpressure`、`queue_depth`、`nacks`、`cursor_errors`。响应不含 URL、请求头、secret 或游标内容。
- `/api/v1/accounts` 的账号项新增可选的 `connectors` 字段（同一份快照）。
- **`/readyz` 与健康**：poll 的持久错误（上游/解析/状态失败）通过 `Source.LastError/LastErrorAt` 使所属账号 Runtime `Ready=false`；下一次成功轮询或 304 自动清除并恢复就绪。webhook 的监听失败会使 Connect 失败；单次请求验签/映射错误只计入状态/指标，不会让整个账号长期不 ready。Runtime 启动/config 错误（如缺失 secret_file、模板非法）在 `--check`/启动阶段快速失败。
- 排障顺序：`rejected_total/errors_total` 增长看 `health.last_error`（已脱敏）；`backpressure_total/nacks_total` 增长看 spool 配额/下游处理；`last_success_timestamp_seconds` 停滞看 poll 上游与 `backoff_until`；`cursor_errors_total` 增长检查 `state.Store` 后端可写性。

## 8. 背压、容量与运维边界

- **Webhook**：handler 在入队后等待 Ack；队列 `queue_size` 满或 Runtime 正在等待 spool 配额时，handler 阻塞并尊重请求 context 取消（客户端超时返回/断开，不假装成功）。spool Append 返回配额/故障错误时 Runtime Nack，HTTP 返回 `503`，不丢已确认事件（未得到 2xx 的上游会重试并由 DedupKey 去重）。
- **Poll**：`max_items` 限制单次返回条目数，剩余新条目下次轮询继续；`max_seen` 限制状态长度；`max_body_bytes` 限制单次响应大小；`timeout` 通过请求 context 控制单次 GET。
- 连接器事件走账号现有 QoS/入口配额与 spool 持久化；慢 engine/插件 handler 只影响后续派发，已返回 200 的事件已 durable 写入 spool 并会在恢复后继续处理/提交。
- 多个账号/多个连接器互相隔离：每个连接器源属于一个账号 Runtime，poll state 位于账号作用域 namespace。

### 禁用/回滚（移除 source）

1. 在配置中把目标连接器的 `enabled` 设为 `false`（最平滑；配置仍会被校验，但不会创建 source/监听/轮询）或直接从 `accounts[].connectors` 删除该连接器。
2. 重启进程（连接器配置不在 `logging.*` 热加载子集内）。Runtime 停止时会关闭所有 source，webhook 停止监听并优雅关闭在途 HTTP 请求。
3. 已 durable 在 spool 中的事件仍由 spool 正常处理/历史保留；需要清理该 poll 连接器的游标时，可删除账号作用域 state 中 namespace `connector:<name>` 的 `cursor` key（下次重新启用会从头拉取 feed，spool 仍按 Receipt 去重）。
4. 回滚到旧版本：省略 `connectors` 字段即可，旧配置与平台适配器路径无需迁移；本功能不修改平台事件 wire、spool 格式与既有 state namespace。

## 9. 与现有能力的关系

- **egress（#237）**：egress 出站签名与本 webhook 入站签名使用同一 `X-Remilia-*` 头与 HMAC 方案；egress 仍负责已派发事件/已发送效果的出站推送，不替代 spool。
- **Spool / Dedup**：连接器只生成标准 Delivery；去重依赖 Receipt/DedupKey 的 spool 去重与 Runtime worker claim，at-least-once 语义不变，不承诺 exactly-once。
- **插件**：连接器事件按普通 `event.Kind`（如 `notice`）进入 Engine，插件用现有 matcher 与 `Context.Reply/Emit` 处理；插件账号作用域、权限与 egress 过滤保持不变。连接器元数据通过 `/api/v1/connectors` 与 metrics 暴露，不新增平台适配器专用类型。
- **Egress 文档**：[出站事件订阅（egress）](./EGRESS.md)；**QoS 文档**：[QoS、入口配额与公平调度](./QOS.md)。
