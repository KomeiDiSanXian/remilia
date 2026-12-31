# v2 运维与故障排查

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20）

本文对应 v2 当前实现（OneBot/Telegram/Milky/Satori/Discord/QQ/WeChat/Terminal；接口与迁移背景见 [40 — 功能对齐审计](../notes/40-v1-v2-parity-audit.md) 与 [35 — 接口决策](../notes/35-v2-interface-decisions.md)）。
先确认 `config.v2.yaml` 的 `version`、`ha.mode`、`ha.profile` 与后端组合合法；
可用 `remilia --config=config.v2.yaml --check` 做严格校验（未知字段会直接报错），
再用 `remilia doctor --config=config.v2.yaml` 检查目录、后端、凭据与插件依赖
（见 [启动前自检（doctor）](DOCTOR.md)）。预发布配置别名 `plugins.lang`/`admin.token` 已在 v2.0 前移除（改用 `plugins.i18n` 与 `admin.tokens`），旧键会让校验/启动/热加载直接失败；v2.0 前 beta/RC/dev 数据不保证兼容，v1 数据迁移兼容独立保留，详见 [v2 预发布兼容性策略](../v2/pre-release-compatibility.md) 与 [v2 兼容性矩阵](../v2/compatibility.md)。

## 1. 快速检查

```bash
# 启动前/切换前自检（离线；--online 才探测平台凭据）
remilia doctor --config=config.v2.yaml
remilia doctor --config=config.v2.yaml --json --online

# 进程与账号状态（需要 admin.listen）
curl -s http://127.0.0.1:8090/healthz
curl -s http://127.0.0.1:8090/readyz
curl -s http://127.0.0.1:8090/api/v1/accounts
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_TOKEN" http://127.0.0.1:8090/api/v1/doctor
curl -s http://127.0.0.1:8090/metrics | grep remilia_v2
```

- 管理面健康与就绪：`/healthz` 只看进程存活并暴露 `config_reload`；`/readyz` 检查本节点持有账号的
  source/适配器健康与跨 scope stale，未就绪时返回 503 并在 `error` 中带 `health.reason`/`health.last_error`。
  `admin.listen` 绑定非回环地址时必须至少配置一条 `admin.tokens` 规则，否则启动会被拒绝。
  `remilia doctor` 可在启动前离线检查目录/后端/凭据/插件/时钟偏差。
  详见 [管理 API](API_SERVER.md)、[doctor](DOCTOR.md)、[配置热加载](CONFIG_RELOAD.md) 与 [可观测性](OBSERVABILITY.md)。

`/api/v1/accounts` 关键字段：

| 字段 | 含义 |
|---|---|
| `owner` | 当前持有账号 lease 的节点 |
| `epoch` | fencing epoch，接管后单调递增 |
| `lease_expires` | 租约观测过期时间 |
| `ready` | 该账号 runtime 已启动、未停止且 source/适配器入口健康 |
| `health` | 健康诊断：`reason`、`last_error`、`last_error_at`、`source_errors` |
| `spool.pending` | 已 append、未 commit 的事件数 |

## 2. 收不到回复 / `/ping` 无响应

1. **OneBot 反向 WS 是否连上**：检查 OneBot 侧反向 WS 地址是否为
   `ws://<v2-host>:<onebot.listen>/<path>`，token 与 `accounts[].onebot.token` 一致。
   若返回 `403` 且客户端来自浏览器，请检查 `Origin`：默认只允许同源与无 `Origin`
   的非浏览器客户端；需要跨源浏览器接入时把完整 origin 加入 `onebot.allowed_origins`
   （#902）。
2. **账号是否 ready**：`/api/v1/accounts` 中该账号存在且 `ready: true`。
   若账号不存在，说明本节点没抢到 lease（standby 正常）或 lease 后端不可用。
3. **spool 是否在涨**：`spool.pending` 持续增长说明 handler/outbox 卡住。
   看日志中的 `[runtime ...]` / `[outbox ...]` 错误。
4. **outbox DLQ**：Redis outbox 的重试耗尽效果在
   `{a:<tenant>/<platform>/<account>}:ob:dlq`（Redis Stream）。
   ```bash
   redis-cli XRANGE '{a:default/onebot/10001}:ob:dlq' - + COUNT 10
   ```
   字段 `json` 是原始 `Effect`，`error` 是最后一次错误；可用 `remilia-dlq --list/--requeue` 人工确认后重放。

   人工重放（会重置 dedup marker、attempts 与 notbefore）：

   ```bash
   # 发布产物自带 remilia-dlq；源码构建时用 `go run ./cmd/remilia-dlq`
   ./remilia-dlq \
     --redis=redis://127.0.0.1:6379/0 \
     --account=default/onebot/10001 \
     --list

   ./remilia-dlq \
     --redis=redis://127.0.0.1:6379/0 \
     --account=default/onebot/10001 \
     --requeue=<stream-id>
   ```

   重放前先确认平台/outbox 已恢复，否则会再次进入 DLQ。
5. **scheduler/插件 handler 失败**：`dlq.enabled: true` 时，事件级 handler
   错误写入 `handler.jsonl`（默认 `data/<tenant>/<platform>/<account>/dlq/handler.jsonl`，
   `dlq.dir` 非空时为 `<dlq.dir>/<tenant>/<platform>/<account>/handler.jsonl`；
   每行一条 JSON，含事件与错误）。用 `remilia dlq handlers list --config config.v2.yaml`
   脱敏查看，确认修复后以 `remilia dlq handlers redrive --config config.v2.yaml --id <id> --offline`
   安全重投；详见 [Handler 死信检查与重投](../04-operations/DLQ.md)。
   文件默认按 `dlq.retention`（256 MiB / 100000 条 / 720h）有界轮转；用
   `remilia dlq handlers stats|prune` 查看/清理，egress DLQ 用 `remilia-dlq -egress-stats|-egress-prune`
   及 `-egress-limit`（见 [EGRESS.md](../04-operations/EGRESS.md)）。磁盘告警/写失败会返回错误，
   不要直接截断运行中的 JSONL；logrotate 使用 `copytruncate` 或仅处理过期归档。
6. **存储健康/损坏尾**：用 `remilia storage inspect --config config.v2.yaml --json` 只读查看
   WAL/outbox/filestore/sqlite 健康，`--repair` 仅允许在停机/持租约时执行安全恢复；见
   [统一存储检查与修复](../04-operations/STORAGE.md)。
7. **密钥轮换残留旧密文**：按 [SECRETS.md](../04-operations/SECRETS.md) 的
   `remilia state reencrypt --dry-run` → 迁移 → `doctor` 流程处理。
8. **被动回复过期**：`Sink` 返回 `effect.ErrReplyWindowExpired` 时默认直接进
   DLQ（策略 `fail`），不会改为主动消息。

9. **其他平台**：
   - Telegram：`telegram.token` 是否正确、Bot 是否被踢出群；long polling 不需要公网。
   - Milky：`milky.base_url` 可访问、`access_token` 一致；事件走 WS，发送走 HTTP。
   - Satori：`satori.server_url`/`token`/`version` 与 SDK 一致；WS 断线会按 SN 续传。
   - Discord：token 与 intents（message content 需要在 Developer Portal 开启）。
   - QQ：WS 模式默认 `qq.intents` 包含 INTERACTION（1<<26，`defaultIntents=1191182339`），回调按钮依赖它；账号缺少 INTERACTION 权限时 gateway 会以 4014 关闭，在配置里显式设置 `qq.intents` 去掉 1<<26（如 `1124073475`）并按含 4014 的错误提示排查。QQ 消息按钮仅在 Markdown 消息渲染：纯文本+按钮会自动升级为 `msg_type=2` Markdown，卡片/媒体/ARK/流式+按钮在发送前返回 `ErrNotSupported`。
   - OneBot `http_post`：检查 `onebot.api_url` 可达与 `api_timeout`（默认 `10s`）；停滞 API 会超时返回错误并由 outbox 重试/进 DLQ，不会永久卡住 worker。
   - 入站 webhook 401/403：Discord/QQ/企业微信 POST 的签名时间戳必须落在 `replay_window`（默认前后各 5 分钟，Unix 秒十进制）内；核对服务器时钟/NTP，排查抓到旧请求或毫秒/畸形时间戳；企业微信 GET URL 校验不检查新鲜度。

## 3. 账号接管 / 双 owner

- 接管时间：计划内移交先 drain 停 intake、排空 chats/spool/outbox 再释放 lease（#236
  已实现，快路径 < 2s）；crash takeover = `lease.ttl + reconcile 间隔`（cmd 默认 2s）。
  drain 用 `remilia drain` 或 `POST /api/v1/accounts/{tenant}/{platform}/{account}/drain`，
  步骤见 [账号 drain 与滚动升级](../04-operations/DRAIN.md)。
- `epoch` 每次接管递增；旧 owner 的下一次 `Renew`/`renewTurn` 失败后停止发送。
- Redis outbox 为每个账号维护持久 epoch 水位 key `{a:<tenant>/<platform>/<account>}:ob:epoch`
  （无 TTL，只增不减）：`enqueue`/`requeue`/`claim turn`/`renewTurn`/`finish`/重试状态/
  dead-letter 都会拒绝低于水位的旧 epoch。即使 TURN key 已释放或 TTL 过期，旧 epoch
  也不能再 claim 发送；升级旧 keyspace 时首次 claim/enqueue 会从现存 TURN/调用方
  epoch 初始化水位。只有账号停用并停止所有实例后、整体删除该账号 outbox 前缀时才
  清理水位 key；不要单独删除 `...:ob:epoch`（否则旧实例可能重新获得发送权）。
- **不要**让两个节点使用同一个 `node.id`：文件 lease 会互斥，但 Redis lease
  的 owner 标识会混淆排障。`node.id` 必须是 1–128 字节 ASCII `[A-Za-z0-9._-]`、以字母/数字开头结尾且不含 `..`（#700）；含 `/`、`@`、空白、Unicode、首尾 `_`/`.`/`-`、超长或显式空值会令 `--check`/doctor/启动/备份以 `config: node.id ...` 失败，且不会打开状态。省略 `node.id` 使用确定性保留回退 `_auto-<主机名hex>`，显式配置不可使用 `_` 开头。旧版曾被清洗成其他前缀（如 `node/a`→`@node/node_a`、`a.`→`@node/a`）的部署先停机按 [兼容性矩阵](../v2/compatibility.md) #700 迁移说明处理旧 `@node/<sanitized>` 记录后再升级。
- **监听/目录拓扑校验（#646）**：会实际绑定监听的账号 reverse/webhook、启用的
  webhook connector、`admin.listen` 与独立的 `observability.pprof.listen` 在规范化后
  （通配地址/`localhost`/回环别名/端口数值）不得同端口冲突；`pprof.listen` 等于
  `admin.listen` 时复用 admin mux 允许。不同账号/字段的 `spool_dir`/`outbox_dir`/
  `state_dir` 不得相同或嵌套（尾斜杠/点段/Windows 大小写按平台规范化）；冲突会在
  `--check`/启动/`doctor` 失败并点名双方账号、字段与路径。仅在明确接受并发数据
  损坏风险时可显式设置 `ha.allow_unsafe_shared_dirs: true`（启动与 doctor 会告警/
  记录豁免）。
- `mode: node` 使用 Redis lease 必须显式：
  ```yaml
  ha:
    mode: node
    profile: standard
    lease:
      backend: redis
      allow_unsafe_redis: true
  ```
  启动时会打印告警；Redis failover 窗口内无法保证严格 fencing。
- 如果 standby 一直不接管：确认 `mode`/lease 后端、网络、`Reconcile` 日志，
  以及账号是否被同一节点的另一个进程持有。

## 4. 重复回复 / 丢回复

v2 是 **at-least-once**：

- 发送成功但 commit 前崩溃 → 发送侧 `sent:` 去重会抑制重放（Redis 后端）；
- 旧 owner 在 `Send→Mark` 之间崩溃 → 新 owner 仍可能重发一次。

处理：

1. 确认 gateway/OneBot 侧是否按 `Effect.DedupKey` 去重；没有的话只能接受
   `Send→Mark` 窗口内的重复。
2. `mode: node` 默认必须用 `ha.outbox.backend: redis`；`file` 后端在跨机接管时
   会丢失未发送效果，且 `sent:` 只能用本进程内存，`--check`/启动/doctor 默认拒绝
   （显式 `ha.outbox.allow_unsafe_file: true` 才放行，启动与 doctor 会告警数据丢失风险）。
3. 不要手工删除 Redis 的 `...:ob:q:*` / `...:ob:e:*` / `...:ob:turn:*` /
   `...:ob:epoch`，除非确认对应账号已停；否则可能造成效果丢失、重复或旧 epoch
   重新取得发送权。账号停用并删除整个 outbox 前缀时水位 key 一并清理即可。

## 5. Lease / 存储故障

| 现象 | 排查 |
|---|---|
| `lease: already held` | 正常：其他 owner 持有；standby 应周期性 Reconcile |
| `lease: stale owner or epoch` | 本节点已失租；检查 TTL/网络/时钟；runtime 会自停 |
| `wal: sync` / `fileoutbox: sync` 失败 | 磁盘满/只读；停止进程并检查数据目录 |
| Redis `NOAUTH`/超时 | 检查 `addr/username/password`、网络、Redis `maxmemory` 策略（应 `noeviction`） |
| etcd lease 失败 | 检查 endpoints、证书、`CreateRevision` 权限 |
| K8s lease 403 | ServiceAccount 需要 `coordination.k8s.io` leases get/create/update |

## 6. 插件

- Setup/Activate 默认 10s deadline；插件应使用 `plugin.Context.Ctx`，超时后
  Host 会回滚已启动插件并返回错误。
- 插件不得有可变包级状态；CI 会跑：
  ```bash
  go run ./tools/pluginlint ./builtin/... ./plugin
  ```
- `Cluster` 插件只在 `plugin.Leader` 持有 `cluster/leader` 租约时启动；
  开启 `ha.cluster_leader: true`。
- 跨 scope 依赖在 Host 启动时静态注入；leader 变更不会热替换已注入实例。

## 7. 本地测试环境

```bash
make test

# 集成测试
REDIS_URL=redis://127.0.0.1:6379/0 \
ETCD_ENDPOINTS=127.0.0.1:2379 \
make test
```

Redis 集成测试需要 Redis ≥ 6.2（`XTRIM MAXLEN ~`）；未设置 `REDIS_URL`
时相关用例自动 skip。
