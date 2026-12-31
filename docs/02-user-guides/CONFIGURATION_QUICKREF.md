# v2 配置快速参考

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

完整示例见仓库根目录 [`config.example.yaml`](https://github.com/KomeiDiSanXian/remilia/blob/master/config.example.yaml)。修改后用 `--check` 做严格校验；未知字段会直接报错，`--check` 也会按插件的 `ConfigSchema` 校验 `plugins.<name>`。

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
```

## 顶层结构

`internal/app.Config` 使用严格字段校验，顶层只接受以下键：

| 键 | 说明 |
|---|---|
| `version` | 固定为 `1` |
| `node` | 节点标识：`id` |
| `logging` | 日志：`level`、`format`、`file`、`add_source`（支持热加载） |
| `reload` | 配置轮询：`enabled`、`interval`（最小 1s） |
| `tui` | `remilia top` 终端默认配置：`interval`、`width`（#430） |
| `secrets` | 密钥 provider 引用与可选信封加密：`timeout`、`providers`、`encryption`（[密钥引用与信封加密](../04-operations/SECRETS.md)，#429） |
| `admin` | 管理面：`listen`、`tokens`（命名 `{name, token, role}` 规则）、`audit_path`、`idempotency_path`、`idempotency_ttl`（[写 API](WRITE_API.md)）；预发布 `admin.token` 已移除 |
| `placement` | 节点放置策略：`node_labels`、`capacity`、`accounts`（`labels`）、`affinity`/`anti_affinity`（`match_node_labels`/`match_account_labels`、`tenants`/`platforms`/`accounts`）（#236） |
| `observability` | `tracing`、`pprof`、`coredump`（[可观测性](OBSERVABILITY.md)） |
| `egress` | 出站事件订阅：`enabled`、`queue_size`、`workers`、`drop_policy`、`dlq_dir`、`dlq_retention`（#648 有界保留/轮转）、`dlq_max_list_records`、`subscriptions[]`（#237） |
| `accounts[]` | 账号列表；每个账号一个 `AccountRef`，可选 `connectors[]` 配置账号级入站连接器（#439） |
| `state` | `backend: memory\|file\|sqlite\|redis`，可选 `dir`/`addr`/`max_entries` |
| `media` | 媒体缓存：`backend: local|object`、`dir`、`max_bytes`、`max_entries`、`ttl`、`upload_ttl`、`gc_interval`、`encryption`（多 key 轮换）、仅作预发布缓存迁移输入的 `encrypt_key`（RMEDIAC1 + `remilia media rekey`），以及 `object_store`（S3-compatible endpoint/bucket/region/凭据/重试，#238/#432） |
| `identity` | 跨平台身份图：`enabled`、`backend`、`dir`、`addr`、`max_entries`（#234） |
| `dlq` | handler 死信日志：`enabled`、`dir`、`retention`（#648；默认有界 256MiB/100000 条/720h/3 归档） |
| `i18n` | locale bundle：`dir`、`fallback` |
| `plugins` | 插件配置 map；键是插件 manifest 名；保留键 `plugins.trust`（#239）与 `plugins.registry`（#427）；预发布别名 `plugins.lang` 已移除，使用 `plugins.i18n`（见 [预发布兼容性策略](../v2/pre-release-compatibility.md)） |
| `external_plugins[]` | WASM 外部插件：`name`、`path`、可选 `version`/`scope`/`events`/`capabilities`/`config_schema`/`limits`/`http`（含 `http.allow_private_networks`，默认 false，#683）；`state_schema_version` 仅允许 `0`/省略（>0 显式拒绝，#676；#186/#649） |
| `qos` | 公平调度与入口配额：`enabled`、`workers`、`weights`、`max_batch` 等（[QoS](../04-operations/QOS.md)） |
| `scheduler` | 持久化调度器/作业（#431）：`timezone`、`jitter`、`missed_policy`、`max_backfill`、`history_limit`、`history_retention`、`max_jobs`、`claim_retention`、`jobs[]`（[调度器](../04-operations/SCHEDULER.md)） |
| `replay` | 仅 `remilia-replay` 读取的可选默认配置：`deterministic`、`seed`、`virtual_start`、`virtual_end`、`cassette`（`dir`、`mode`、`miss_policy`、大小上限/脱敏列表，#441） |
| `ha` | `mode`、`profile`、`cluster_leader`、`lease`、`spool`、`outbox` |

### 插件包管理器（#427）

`plugins.registry` 是可选保留键，用于 `remilia plugin` CLI 的注册表源与管理目录：
`sources[]`（`name`/`type: directory|https`/`path`/`url`/`token_env`/`ca_file`）、`install_dir`、
`state_dir`、`channel`（`stable|rc|beta`）、`allow_prerelease`、`allow_downgrade`、`retries`（0..5）、
`timeout`、`max_index_bytes`、`max_artifact_bytes`、`max_extract_bytes`、`max_extract_files`。
未配置时手工 `external_plugins` + `plugin.lock` 工作流不变；格式、命令与安全语义见
[插件包管理器与注册表 CLI](../06-plugins/PACKAGE_MANAGER.md)。

## 账号

```yaml
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse          # reverse | forward | http_post
      listen: "127.0.0.1:8080"
      path: "/"
      token: ""
      enrich_quote: false    # true 时用 get_msg 回查引用消息附件（每条引用多一次 API）
    spool_dir: data/v2/default/onebot/10001/spool
    outbox_dir: data/v2/default/onebot/10001/outbox
    state_dir: data/v2/default/onebot/10001/state
    reply_policy: fail       # fail | fallback_active
```

数据目录必须与 v1 的 `data/` 隔离；不要复用 v1 的 DB/LevelDB/状态文件。示例显式配置 `data/v2/...`；若省略 `spool_dir`/`outbox_dir`/`state_dir`，默认按账号生成 `data/v2/<tenant>/<platform>/<account>/{spool,outbox,state}`（#761），也可显式指定独立目录。
- `tenant` 必填且不得包含 `/` 或 NUL；`@node` 与 `@cluster` 是 node/cluster 插件作用域保留根，不能作为账号 tenant（配置校验、`--check` 与 `doctor` 在运行前拒绝并提示改名）。`plugin`、`wasm`、`connector` 以及非保留的 `@` 前缀（如 `@tenant`）仍是合法 tenant，规范四段 `tenant/platform/account/<logical>` 路径中的已知状态记录照常解析并校验 schema（#702）。

### 账号连接器（#439）

每个账号可在 `connectors[]` 下附加非平台入站源（`type: webhook` 或 `type: poll`）；事件使用标准 `event.Event` wire 并进入普通 spool/engine 路径。`enabled` 省略默认启用，`secret` 支持 `${ENV}` 展开，也可用 `secret_file`（互斥）。完整字段、签名头、映射模板、游标与回滚见 [通用入站连接器](../04-operations/CONNECTORS.md)。

```yaml
    connectors:
      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:9001"
          path: "/connectors/ci"
          secret: "${CI_WEBHOOK_SECRET}"
          replay_window: 5m
          max_body_bytes: 1048576
          content_types: [application/json]
        mapping:
          kind: notice
          chat_id: "ci/{{ .repo }}"
          user_id: "{{ .sender }}"
          text: "{{ .action }}: {{ .summary }}"
          native_id: "{{ .delivery_id }}"
          occurred_at: "{{ .occurred_at }}"
      - name: feed
        type: poll
        poll:
          url: "https://example.com/feed.xml"
          headers: {Accept: "application/rss+xml"}
          interval: 30s
          backoff_initial: 1s
          backoff_max: 30s
          max_seen: 1024
        mapping:
          kind: notice
          chat_id: "connector:feed"
          user_id: "{{ .author }}"
          text: "{{ .title }}"
          native_id: "{{ .dedup_id }}"
          occurred_at: "{{ .published }}"
```

## 平台配置

| `platform` | 关键字段 |
|---|---|
| `onebot` | `mode`、`listen`/`path`（reverse）、`ws_url`（forward）、`api_url`/`secret`（http_post）、`token`、`allowed_origins`（反向 WS 跨源 Origin 白名单，默认拒绝跨源浏览器）、`api_timeout`（默认 `10s`）、`enrich_quote`、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `telegram` | `token`、`base_url`、`mode: polling|webhook`、`poll_timeout`、`listen`/`path`/`webhook_secret`、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `milky` | `base_url`、`access_token` |
| `satori` | `server_url`、`token`、`version`、`mode: ws|webhook`、`listen`/`path`、`platform`/`user_id`（原生 internal 调用）、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `discord` | `token`、`mode: gateway|interactions`、`listen`/`path`、`public_key`（interactions）、`replay_window`（默认 `5m`）、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `qq` | `app_id`、`app_secret`、`mode: webhook|ws`、`base_url`、`token_url`、`listen`/`path`、`intents`、`shard_id`/`shard_count`（ws 分片，默认 0/1）、`replay_window`（默认 `5m`）、`trusted_media_hosts`（默认只信任 QQ 官方媒体域名，额外 host/host:port/*.domain）、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `wechat` | `bot_id`、`mode: ws|webhook`、`secret`（ws）、`token`/`encoding_aes_key`（webhook）、`endpoint`、`listen`/`path`、`reconnect_delay`、`max_reconnect`、`dial_timeout`、`replay_window`（默认 `5m`）、`read_header_timeout`/`read_timeout`/`idle_timeout`（默认 `10s`/`30s`/`120s`） |
| `terminal` | `chat_id`、`prompt` |

各平台的完整示例见 `config.example.yaml` 中被注释的块。

- **OneBot `http_post` API 超时（#678）**：`onebot.api_timeout`（默认 `10s`）同时约束 WS API 调用与 HTTP POST 请求上下文；未注入 `HTTPClient` 时使用带该超时的默认客户端，注入客户端保留调用方的传输/TLS/代理/重定向策略。停滞的 OneBot API 会让发送返回可重试错误并最终进入 DLQ，而不是永久占用 outbox worker。
- **入站 webhook 签名时间戳防重放（#682）**：Discord interactions、QQ 官方 webhook 与企业微信 POST 回调会校验签名时间戳（Unix 秒）落在 `replay_window` 前后对称窗口内（默认前后各 `5m`），缺失、畸形、溢出、过早或过晚的请求在解析/解密/spool append/入队前直接返回 `401`（WeChat 为 `403`）。服务器时钟偏移接近窗口上限时请校准 NTP，或在明确风险下调整 `replay_window`（必须 `> 0`）。企业微信 GET URL 校验仅验签并返回 `echostr`，不要求时间戳新鲜度。
- **入站 webhook 返回 401/403 排查**：先核对服务器时钟与签名平台时间是否在 `replay_window` 内；Discord `X-Signature-Timestamp`、QQ `X-Signature-Timestamp`、企业微信 query `timestamp` 必须是 Unix 秒十进制数字，不能使用毫秒或带符号/空格。
- **入站端点加固（#902）**：OneBot 反向 WS 默认拒绝跨源浏览器 `Origin` 握手（无 `Origin` 的 OneBot 客户端与同源/`allowed_origins` 白名单放行，token 鉴权不绕过 Origin 检查）；所有入站 HTTP 服务器（OneBot/Telegram/Satori/QQ/WeChat/Discord/connector webhook）统一设置 `ReadHeaderTimeout`（默认 `10s`）、`ReadTimeout`（默认 `30s`）、`IdleTimeout`（默认 `120s`）与 `1 MiB` 请求头上限，请求体读取同时受各自大小上限与 `read_timeout` 截止时间约束，超限返回 `413`、读超时返回 `408`；QQ 入站媒体只有可信官方/白名单主机（HTTPS；回环 HTTP 仅用于本地）才携带 `QQBot` token，任意 `Segment.URL` 或转发记录 URL 返回 `ErrMediaInvalid` 且不请求 token 端点。

## 状态

```yaml
state:
  backend: sqlite            # memory | file | sqlite | redis
  # dir: ""                 # 可选根目录：配置后 sqlite 写入 <dir>/<tenant>/<platform>/<account>/state.db；
  #                         # 留空时 sqlite 用账号 <state_dir>/state.db，账号状态默认目录为 data/v2/<tenant>/<platform>/<account>/state
  # addr: 127.0.0.1:6379    # redis
  # max_entries: 1000       # 仅 file：单 namespace 条目上限，0 不限制
```

- `memory`：仅单进程、重启丢失，适合测试。
- `file`：原子快照，大 namespace 有写放大；小状态可用，可用 `max_entries` 快速失败。账号状态目录使用账号 `state_dir`（未配置时默认 `data/v2/<tenant>/<platform>/<account>/state`）。
- `sqlite`：单行更新，推荐的单机持久化后端。配置 `state.dir` 时数据库为 `<state.dir>/<tenant>/<platform>/<account>/state.db`；留空时为账号 `<state_dir>/state.db`。
- `redis`：HA/多节点共享；node 模式强制 Redis。

## 持久化调度与作业（#431）

```yaml
scheduler:
  # timezone: Asia/Shanghai  # 默认 IANA 时区；空值沿用旧行为
  jitter: 0s                 # 默认 cron 确定性抖动（0..24h）
  missed_policy: skip        # skip | run-once | backfill
  max_backfill: 1            # backfill 单次恢复上限
  history_limit: 20          # 每作业历史条数上限
  history_retention: 0s      # 历史时间保留窗口，0 仅按条数
  max_jobs: 256              # 持久化作业记录上限
  claim_retention: 24h       # 幂等 claim 记录保留窗口
  jobs:                      # 可选声明式命名心跳调度，--check 校验字段路径
    - name: heartbeat
      schedule: "CRON_TZ=Asia/Shanghai 0 9 * * *"
      singleton: true
      missed_policy: run-once
```

- cron 支持 5 段、6 段（含秒）、`@daily` 等命名描述符、IANA 时区（`CRON_TZ=`/`TZ=` 或 `timezone`）与确定性 jitter；DST gap 跳过、fold 触发两次。
- 状态写入账号作用域 state 的 `scheduler`/`jobs` namespace；损坏记录隔离并上报；历史/claim/作业数量有界；详见 [持久化调度器与作业](../04-operations/SCHEDULER.md)。

## 放置、媒体、身份与 QoS

```yaml
placement:
  node_labels:
    zone: edge-a
  capacity: 4
  accounts:
    "default/onebot/10001":
      labels: {tier: hot}
  affinity: []               # 所有 selector 匹配才允许
  anti_affinity: []          # 任一 selector 匹配即跳过

media:
  backend: local             # local（默认）| object（共享 S3-compatible）
  dir: data/v2/media         # local 必填；object 时忽略旧本地目录
  max_bytes: 268435456       # 0 使用默认 256MiB
  max_entries: 10000
  ttl: 168h
  upload_ttl: 24h
  gc_interval: 1h
  encrypt_key: ""            # 仅预发布缓存迁移输入（RMEDIAC1；支持 hex:/base64:/raw:，无前缀 hex→base64→原文）；新部署用 encryption + remilia media rekey 迁移
  # encryption:              # 可选：多 key 媒体加密轮换（#583；新写入为 RMEDIAC2）
  #   active_key_id: "2026-12"
  #   keys:
  #     - {id: "2026-11", key: "${MEDIA_ENCRYPT_OLD_KEY}"}
  #     - {id: "2026-12", key: "${MEDIA_ENCRYPT_NEW_KEY}"}
  # object_store:            # 仅 backend: object
  #   endpoint: "https://s3.example.com" # 必须 https（回环/显式 allow_insecure_http 例外）
  #   bucket: "remilia-media"
  #   region: "us-east-1"
  #   prefix: "remilia-media"
  #   access_key: "${MEDIA_S3_ACCESS_KEY}"
  #   secret_key: "${MEDIA_S3_SECRET_KEY}"
  #   timeout: 30s
  #   max_retries: 3
  #   retry_backoff: 200ms
  #   max_backoff: 5s

identity:
  enabled: false             # 默认关闭；启用后 /link 注册
  backend: memory            # memory | file | redis；node 模式必须 redis
  # dir: data/v2/identity
  # addr: 127.0.0.1:6379
  # max_entries: 1000

qos:
  enabled: true
  workers: 8
  default_weight: 1
  # weights: {"123456": 4}
  max_batch: 64
  shard_idle_ttl: 5m
  dispatch_batch: 32
  interactive_weight: 4
  bulk_weight: 1
  per_second: 0              # 0 关闭入口速率限制；必须为有限非负值（拒绝 NaN/±Inf）
  burst: 0
  daily_quota: 0
  over_quota: wait           # wait | reject
```

字段语义与指标见 [账号 drain](../04-operations/DRAIN.md)、[媒体缓存](../04-operations/MEDIA_CACHE.md)、[跨平台身份](../04-operations/IDENTITY.md)、[QoS](../04-operations/QOS.md)。

## 可观测性与出站订阅

```yaml
observability:
  tracing:
    enabled: false
    endpoint: "http://127.0.0.1:4318"
    service_name: remilia
    sample_ratio: 1.0        # 0..1 的有限数；NaN/±Inf 始终被校验拒绝
    insecure: true
    headers: {}
  pprof:
    enabled: false
    listen: ""
    token: ""
  coredump:
    enabled: false
    dir: ""

egress:
  enabled: false
  queue_size: 256
  workers: 1
  drop_policy: drop_oldest   # drop_oldest | drop_newest
  dlq_dir: data/v2/egress/dlq
  # dlq_retention: {max_bytes: 268435456, max_records: 100000, max_age: 720h, archive_dir: "", max_archives: 3}
  # dlq_max_list_records: 10000
  subscriptions: []          # 每项含 name/url/secret/secret_previous/timeout/retry/filters
```

`secrets`（provider 引用与可选信封加密）见 [密钥引用与信封加密](../04-operations/SECRETS.md)：

```yaml
secrets:
  timeout: 5s
  providers:
    file: {dir: data/secrets}
    vault: {url: "https://vault.example.com/v1/secret/data", token: "${VAULT_TOKEN}"}
  encryption:
    enabled: false             # 可选 AES-256-GCM 信封加密；默认关闭
    active_key_id: ""
    keys: []
```

`observability.*` 修改需要重启；只有 `logging.*` 支持热加载。egress 默认关闭，订阅校验、签名与 DLQ 见 [出站事件订阅](../04-operations/EGRESS.md)。

## HA

```yaml
ha:
  mode: process              # standalone | process | node
  profile: standard          # node 默认 strict
  cluster_leader: false
  lease:
    backend: memory          # memory | file | redis | etcd | k8s
    # addr / username / password / endpoints / namespace / prefix / dir
    # #768：node 模式 etcd 必须显式非回环 endpoints（省略/回环/0.0.0.0 均拒绝）
    # allow_unsafe_redis: false
    # #536：ttl > 0、renew > 0 且 renew < ttl、grace >= 0 且 grace < ttl；默认 10s/3s/0s
    ttl: 10s
    renew: 3s
    grace: 0s
  spool:
    backend: wal             # wal | redis
    # addr: redis.internal:6379
    # #305/#536：显式凭据统一用于 spool/state/outbox/dedup/sent/identity；
    # 留空时仅 lease.backend=redis 且地址一致才复用 ha.lease；etcd/k8s 凭据绝不发给 Redis
    # username: redis-user
    # password: "${REDIS_PASSWORD}"
    # history_retention: 336h # WAL 已提交记录归档保留窗口（默认 14 天，#231）
  outbox:
    backend: file            # file | redis（HA 推荐 redis）
    # addr: redis.internal:6379
```

- 单进程：`lease: memory` + `spool: wal` + `outbox: file`。
- 单机多进程：`lease: file`；数据目录必须按进程/账号隔离。
- 跨机 HA：`lease: etcd|k8s` + `spool: redis` + `outbox: redis`；node 模式下
  `spool/state/outbox/identity` 的共享 Redis 地址必须一致，共享凭据通过
  `ha.spool.username/password` 配置（etcd/k8s 租约凭据不发送给 Redis）；
  `lease: etcd` 必须显式填写非回环 `ha.lease.endpoints`（省略不会回退共享本地默认）。
- `file` outbox 在 kill -9 下仍有跨机丢失/重复窗口；exactly-once 不是端到端保证。

## 日志与热加载

```yaml
logging:
  level: info                # debug | info | warn | error
  format: text               # text | json
  file: ""                   # 非空时同时写文件（0600，目录自动创建）
  add_source: false

reload:
  enabled: true
  interval: 2s               # 最小 1s
```

热加载子集：`logging.*`、仅 egress 订阅密钥（`secret`/`secret_previous`）轮换、仅
`scheduler.jobs[]` 变化（#554），以及声明 `Descriptor.Reload` 的账号级插件配置
（通用插件配置热加载与失败回滚，#554）。未声明 `Reload` 的插件、`plugins.trust`/
`registry`、其他 `scheduler.*` 字段、账号、HA、state、spool、transport、admin、
external_plugins、observability、placement、tui、egress 非密钥字段、media、identity、
qos、version、replay、connectors 以及密钥 provider/加密配置仍需要重启
（`config_reload` 会给出 `applied_sections`/`applied_plugins` 与
`restart_required`/`restart_required_plugins`/`restart_diagnostics`，并逐个账号事务
回滚失败变更）。密钥引用/加密配置见 [密钥引用与信封加密](../04-operations/SECRETS.md)，
完整清单与 `/healthz` 的 `config_reload` 字段见
[配置热加载与日志配置](CONFIG_RELOAD.md)，配置读取/校验/回滚 API 见
[写 API 与 RBAC](WRITE_API.md)。

## 插件与外部插件

```yaml
plugins:
  permission:
    owners: ["10000"]
    admins: ["10001"]
  customcommands:
    commands:
      hello: "world"
  autoresponder:
    rules:
      ping: "pong"
  welcome:
    enabled: true
    message: "欢迎 {user} 加入 {chat}！"
  acl:
    deny_users: ["10086"]
    allow_chats: []
  i18n: {}                   # manifest 名是 i18n；命令 /lang
  trust:                     # 保留键，不是插件名（#239）
    keys:
      - id: deploy-2026
        public_key: "base64-ed25519-public-key"
    revoked: []
    lockfile: plugin.lock
    require_signature: true

external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    version: 1.0.0
    scope: account           # account | node | cluster
    events: [group_message, private_message]
```

- 插件键是 manifest 名，不是目录名（例如 `builtin/lang` 的 manifest 是 `i18n`）。
- `plugins.<name>.enabled: false` 可禁用插件。
- 插件 `ConfigSchema` 声明了配置字段时，Host 在 `Setup` 前校验未知键、类型与必填项并填入默认值；`plugins.<name>.enabled` 是配置层保留键。
- 当前 30 个内置插件的命令/配置入口见 [v2 内置插件](../v2/builtin-plugins.md)；`plugins.workflow` 的声明式规则、热重载与 dry-run/回放报告见 [声明式工作流](../04-operations/WORKFLOW.md)（#440）。
- 外部 WASM 插件的 ABI、沙箱限制与信任策略见 [WASM 运行时](../06-plugins/WASM_RUNTIME.md) 与 [插件供应链](../06-plugins/SUPPLY_CHAIN.md)。

## 环境变量与校验

- 配置支持 `${ENV}` 展开；secrets 建议通过环境变量注入；连接器还支持 `secret_file`（与 `secret` 互斥）。
- 账号级 `connectors[]` 的合法性与 --check 共用同一严格校验；未知字段、非法模板/URL/头/时长会在启动前失败。详见 [通用入站连接器](../04-operations/CONNECTORS.md)。
- `--check` 只校验配置（含插件 `ConfigSchema` 与 `ValidateConfig` 深层钩子，例如 `plugins.workflow` 规则/模板/表达式/秘密引用路径错误），不启动平台连接；`qos.per_second` 与 `observability.tracing.sample_ratio` 的 `.nan`/`.inf`/`-.inf` 等非有限值会被明确拒绝（错误含字段路径）。
- 启动路径、`--check`、插件信任策略解析与热加载写 API 复用同一 `ParseConfig` 校验，因此非法 `qos.per_second`/`observability.tracing.sample_ratio` 同样不会在热加载时被接受。
- 非回环 `admin.listen` 必须至少配置一条 `admin.tokens` 命名规则。
- `remilia doctor --config=config.v2.yaml` 额外检查目录、后端、凭据、插件与时钟偏差（[doctor](DOCTOR.md)）。

## 常见错误

| 现象 | 原因 |
|---|---|
| `field ... not found` | v1 配置键（`bot/log/retry/api/...`）或拼写错误；v2 使用严格字段 |
| OneBot 连不上 | `onebot.listen`/`path`/token 不一致，或反向 WS 指向了 v1 |
| 账号不 ready | lease 被其他节点持有、后端不可用，或账号配置被禁用 |
| 数据混在一起 | `spool_dir`/`outbox_dir`/`state_dir` 指向了 v1 `data/` |
| admin 启动被拒绝 | 非回环监听没有配 `admin.tokens` 命名规则 |
| 提示 tenant `...` is reserved | 账号使用了 `@node`/`@cluster`（node/cluster 插件作用域保留根）；改用其他 tenant 名（如 `default` 或 `@tenant`） |

## 相关

- [v2 快速开始](../v2/getting-started.md)
- [v2 迁移](V2_MIGRATION.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- [v2 管理 API](API_SERVER.md)
- [v2 写 API 与 RBAC](WRITE_API.md)
