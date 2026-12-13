# v2 配置快速参考

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

完整示例见仓库根目录 [`config.example.yaml`](https://github.com/KomeiDiSanXian/remilia/blob/master/config.example.yaml)。修改后用 `--check` 做严格校验；未知字段会直接报错。

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
```

## 顶层结构

| 键 | 说明 |
|---|---|
| `version` | 固定为 `1` |
| `node` | 节点标识：`id` |
| `logging` | 日志：`level`、`format`、`file`、`add_source`（支持热加载） |
| `reload` | 配置轮询：`enabled`、`interval`（最小 1s） |
| `admin` | 管理面：`listen`、`token`、`tokens`、`audit_path`、`idempotency_path`、`idempotency_ttl`（[写 API](WRITE_API.md)） |
| `accounts[]` | 账号列表；每个账号一个 `AccountRef` |
| `state` | `backend: memory|file|sqlite|redis`，可选 `dir`/`addr` |
| `dlq` | handler 死信日志：`enabled`、`dir` |
| `i18n` | locale bundle：`dir`、`fallback` |
| `plugins` | 插件配置 map；键是插件 manifest 名 |
| `external_plugins[]` | WASM 外部插件：`name`、`path`、可选 `version`/`scope`/`events`（#186） |
| `ha` | `mode`、`profile`、`cluster_leader`、`lease`、`spool`、`outbox` |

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

数据目录必须与 v1 的 `data/` 隔离；不要复用 v1 的 DB/LevelDB/状态文件。

## 平台配置

| `platform` | 关键字段 |
|---|---|
| `onebot` | `mode`、`listen`/`path`（reverse）、`ws_url`（forward）、`api_url`/`secret`（http_post）、`token`、`enrich_quote` |
| `telegram` | `token`、`mode: polling|webhook`、`poll_timeout`、`listen`/`path`/`webhook_secret` |
| `milky` | `base_url`、`access_token` |
| `satori` | `server_url`、`token`、`version`、`mode: ws|webhook`、`platform`/`user_id`（原生 internal 调用） |
| `discord` | `token`、`mode: gateway|interactions`、`public_key`（interactions） |
| `qq` | `app_id`、`app_secret`、`mode: webhook|ws`、`listen`/`path`、`intents` |
| `wechat` | `bot_id`、`mode: ws|webhook`、`secret`（ws）、`token`/`encoding_aes_key`（webhook） |
| `terminal` | `chat_id`、`prompt` |

各平台的完整示例见 `config.example.yaml` 中被注释的块。

## 状态

```yaml
state:
  backend: sqlite            # memory | file | sqlite | redis
  # dir: data/v2/state       # file/sqlite 默认目录
  # addr: 127.0.0.1:6379    # redis
```

- `memory`：仅单进程、重启丢失，适合测试。
- `file`：原子快照，大 namespace 有写放大；小状态可用。
- `sqlite`：单行更新，推荐的单机持久化后端。
- `redis`：HA/多节点共享；node 模式强制 Redis。

## HA

```yaml
ha:
  mode: process              # standalone | process | node
  profile: standard          # node 默认 strict
  cluster_leader: false
  lease:
    backend: memory          # memory | file | redis | etcd | k8s
    ttl: 10s
    renew: 3s
    grace: 0s
  spool:
    backend: wal             # wal | redis
    # username: redis-user   # #305：Redis spool 显式凭据；留空时复用 ha.lease
    # password: "${REDIS_PASSWORD}"
    # history_retention: 336h # WAL 已提交记录归档保留窗口（默认 14 天，#231）
  outbox:
    backend: file            # file | redis（HA 推荐 redis）
```

- 单进程：`lease: memory` + `spool: wal` + `outbox: file`。
- 单机多进程：`lease: file`；数据目录必须按进程/账号隔离。
- 跨机 HA：`lease: etcd|k8s` + `spool: redis` + `outbox: redis`。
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

只有 `logging.*` 可以热加载；账号、HA、state、spool、transport、admin、插件配置
都需要重启。完整清单与 `/healthz` 的 `config_reload` 字段见
[配置热加载与日志配置](CONFIG_RELOAD.md)。

## 插件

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
```

- 插件键是 manifest 名，不是目录名（例如 `builtin/lang` 的 manifest 是 `i18n`）。
- `plugins.<name>.enabled: false` 可禁用插件。
- 当前 25 个内置插件的命令/配置入口见 [v2 内置插件](../v2/builtin-plugins.md)。

## 环境变量与校验

- 配置支持 `${ENV}` 展开；secrets 建议通过环境变量注入。
- `--check` 只校验配置，不启动平台连接。
- 非回环 `admin.listen` 必须设置 `admin.token`。

## 常见错误

| 现象 | 原因 |
|---|---|
| `field ... not found` | v1 配置键（`bot/log/retry/api/...`）或拼写错误；v2 使用严格字段 |
| OneBot 连不上 | `onebot.listen`/`path`/token 不一致，或反向 WS 指向了 v1 |
| 账号不 ready | lease 被其他节点持有、后端不可用，或账号配置被禁用 |
| 数据混在一起 | `spool_dir`/`outbox_dir`/`state_dir` 指向了 v1 `data/` |
| admin 启动被拒绝 | 非回环监听没有配 `admin.token` |

## 相关

- [v2 快速开始](../v2/getting-started.md)
- [v2 迁移](V2_MIGRATION.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- [v2 管理 API](API_SERVER.md)
