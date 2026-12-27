# v1 → v2 迁移与灰度手册

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20）

> 完整差距、决策与实施进度见 [37 — v1→v2 迁移差距](../notes/37-v1-v2-migration-gap.md)；本文只覆盖可操作的单账号灰度步骤。跨版本兼容矩阵、旧记录迁移/未来版本拒绝与回滚规则见 [v2 兼容性矩阵](../v2/compatibility.md)。

v2 已成为仓库根模块（`github.com/KomeiDiSanXian/remilia/v2`），v1 冻结在
`v1-archived` 分支。迁移按「单账号灰度 → 观察 → 扩量 → 回滚」推进，任何一步都不要求停机迁移数据。

## 1. 前置条件

- Go 1.27（从源码构建时）。
- 发布流水线已实现（framework `v2.x.y` / distribution `remilia-v2.x.y`，见 [发布 runbook](../04-operations/RELEASE_RUNBOOK.md)），当前尚无 v2 正式 tag；发布后推荐使用发布产物 `remilia` 或镜像 `ghcr.io/komeidisanxian/remilia`，现阶段从源码运行。
- 平台连接：OneBot（反向/正向 WS、`http_post`）、Telegram（polling/webhook）、Milky（WS+HTTP）、Satori（WS/webhook）、Discord（gateway/interactions）、QQ 官方（webhook/WS gateway）、企业微信（长连接/ webhook）、Terminal。
- v2 配置：复制 `config.example.yaml` 为 `config.v2.yaml`；支持 `${ENV}` 展开与 `--check` 校验。
- v2 数据目录（`spool_dir` / `outbox_dir` / `state_dir`）必须与 v1 的 `data/` 分开，例如
  `data/v2/{tenant}/{platform}/{account}/`。
- HA 模式额外需要 Redis；strict lease 需要 etcd 或 Kubernetes Lease 权限。

## 2. 单账号映射

v1 的一个平台账号对应 v2 的一个 `AccountRef`：

| v1 | v2 |
|---|---|
| `bot.onebot` 的账号/连接配置 | `accounts[].onebot` + `accounts[].account`（`mode: reverse|forward|http_post`） |
| `bot.telegram` | `accounts[].telegram`（`platform: telegram`） |
| `bot.milky` | `accounts[].milky`（`platform: milky`） |
| 全局 `data/` | `accounts[].spool_dir` / `outbox_dir` / `state_dir` |
| `plugins:` map | `plugins.<name>`（配置/日志/启停）；当前 30 个内置插件见 [v2 内置插件](../v2/builtin-plugins.md) |
| 权限/ACL | `plugins.permission` 的 `owners/admins/trusted`、自定义 `roles` + `/perm`；群主/群管理员只获得当前会话的 `chat-admin`，账号级 admin 需配置、角色或 `/perm grant` |
| 插件状态 | `state.backend: memory|file|sqlite|redis`；持久化推荐 `sqlite`，大状态/HA 用 Redis；node 模式必须 Redis |
| v1 messagelog（`data/db/messagelog.db`） | v2 `plugins.messagelog.dir`/`backend`；历史记录由 `remilia-import -types messagelog` 导入（#453） |

示例（单账号、单进程）：

```yaml
node:
  id: node-a

accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
      token: ""
    spool_dir: data/v2/default/onebot/10001/spool
    outbox_dir: data/v2/default/onebot/10001/outbox
    state_dir: data/v2/default/onebot/10001/state

state:
  backend: sqlite          # memory|file|sqlite|redis；大状态/HA 用 redis

plugins:
  permission:
    owners: ["10000"]
  ping:
    enabled: true

ha:
  lease:
    backend: memory       # 单进程
  spool:
    backend: wal
```

- 预发布别名 `plugins.lang`/`admin.token` 已在 v2.0 前移除：`plugins.lang` 使用 `plugins.i18n`，`admin.token` 使用 `admin.tokens` 的显式 `{name, role}` 规则；`--check`/doctor/启动/热加载会直接拒绝旧键。v2 beta/RC/dev 数据不保证与 2.0 兼容，详见 [v2 预发布兼容性策略](../v2/pre-release-compatibility.md) 与 [v2 兼容性矩阵](../v2/compatibility.md)。
- `node.id` 规范（#700）：显式 ID 必须为 1–128 字节 ASCII `[A-Za-z0-9._-]`，以字母/数字开头和结尾，且不含 `..`；合法 ID（如 `node-a`、`node-1`、UUID）逐字映射 `@node/<node.id>`，不做清洗/大小写折叠。`node.id` 含 `/`、`@`、空白、Unicode、首尾 `_`/`.`/`-`、超长或显式空值时会在 `--check`/doctor/启动/热加载/备份前报 `config: node.id ...` 并停止，不会静默落到其他节点的 namespace。省略 `node.id` 使用确定性保留回退 `_auto-<主机名hex>`（显式配置不能以 `_` 开头，故不会与任何显式 ID 碰撞）。旧预发布部署若曾使用被旧版有损清洗的 `node.id`（如 `node/a`、`a.`、`@node/x`），升级前停机核对旧 `@node/<sanitized>` 记录：可把 `node.id` 改成与旧清洗前缀一致的合法 ID（`node_a`、`a`、`node_x`）直接继承旧记录，或先显式导出/迁移记录后再切换；无法构成合法规范 ID 的旧前缀不会被新二进制读取。详见 [兼容性矩阵](../v2/compatibility.md) #700 行与 [故障排查](V2_TROUBLESHOOTING.md)。

启动（当前从源码；v2.0.0 发布后使用 `./remilia`）：

```bash
# 校验配置（严格字段 + ${ENV} 展开）
go run ./cmd/remilia --config=config.v2.yaml --check

go run ./cmd/remilia --config=config.v2.yaml
```

systemd / 容器示例见 `deploy/v2/remilia.service` 与
`deploy/v2/docker-compose.yaml`，使用说明、容器内监听地址与 `admin.tokens` 配置见
仓库中的 `deploy/v2/README.md`。镜像为
`ghcr.io/komeidisanxian/remilia`，不要复用 v1 镜像。

把 OneBot 的反向 WS 地址从 v1 改到 `ws://127.0.0.1:8080/`，在群里发送
`/ping`，确认收到 `pong`。`/help` 可查看当前已注册命令。

### 2.1 权限与角色模型

v2 的权限由三部分组成，按并集生效：

1. **内置等级**：`owner`(3) > `admin`(2) > `trusted`(1)，来自
   `plugins.permission.owners/admins/trusted`，也可以用 `/perm role assign` 动态分配。
2. **自定义角色**：`Role{name, level, permissions}`。权限串支持
   `resource:action`、`resource:*` 和全局 `*`；等级越高，可管理的角色越高。
3. **直接授权**：`/perm grant <user> <permission>` 写入的权限串。

有效等级 = `max(内置配置等级, 已分配角色的最高 level)`；有效权限 =
等级对应的 rank 权限 + 所有已分配角色的 `permissions` 并集 + 直接授权。
群主/群管理员仍然只获得当前会话的 `chat-admin`，不会提升账号级等级。

配置支持 list 与 map 两种写法（内置名 `owner/admin/trusted` 不能重定义）：

```yaml
plugins:
  permission:
    owners: ["10000"]
    admins: ["10001"]
    roles:
      - name: moderator
        level: 1
        permissions: ["chat-admin", "message:delete", "user:mute"]
      - name: support
        level: 0
        permissions: ["command:weather:*"]
    # 也可以写成 map：
    # roles:
    #   moderator:
    #     level: 1
    #     permissions: ["chat-admin", "message:delete"]
```

管理命令：

```text
/perm role list
/perm role define <name> <level> <perm,perm,...>
/perm role delete <name>
/perm role assign <user> <role>
/perm role revoke <user> <role>
/perm roles                    # 等价于 /perm role list
```

提权防护：操作者只能定义/分配不高于自己等级的角色；等级 >= owner 或
权限包含 `owner`/`owner:*`/`*`/`*:*` 的角色只有 owner 级可以定义/分配；
不能修改等级高于自己的用户（owner 级除外）。角色定义来源优先级固定为
**config > shared > local**（#687）：`plugins.permission.roles` 声明的同名角色
在启动和所有刷新入口（`ListRoles`/`RoleLevel`/`lookupRole`/`Authorize`）始终
优先，不会被共享旧记录覆盖，也不会因共享记录缺失/损坏/读取失败被删除；冲突
共享记录被忽略且不会被刷新写回。运行时 `/perm role define` 仍持久化到
`role:<name>`（identity 启用时也写租户共享存储），重启后 config 同名定义重新
优先；shared-only 自定义角色继续在账号间刷新降级/删除，显式删除会清理租户内
分配，重启或配置加载后 config 定义重新生效。用户角色分配持久化到
`roles:<user>`（`usr_` 主体分配写入租户共享存储）；共享主体写入（授权/角色
分配）以共享存储为权威，先读取合并再 CAS 写回并重试冲突（#686），只有权威
集合为空才删除 key，失败/取消/损坏不修改共享字节和本地缓存。角色邀请码
`/perm code redeem` 也分配给解析后的主体；`/perm list` 会同时显示直接授权和
角色名。

## 3. 灰度步骤

1. **停 v1 的单账号入口**：停止 v1 进程，或在 OneBot 侧断开该账号连接。
2. **启动 v2 单账号**：先用 `ha.lease.backend: memory` / `file` + `spool: wal`，
   确认入站、命令、出站、日志都正常。
3. **观察**：至少 1–2 天，检查：
   - 无重复回复（v1 与 v2 不要同时消费同一账号）；
   - spool 积压（admin API 的 `/api/v1/accounts` 或日志）不持续增长；
   - 进程重启后 `/ping` 仍可用。
4. **扩量**：按账号逐个切换；多账号可用同一 v2 进程的 `accounts[]` 列表，
   或每账号一个进程。
5. **HA**：需要跨机接管时，再切到 `lease: etcd|k8s` + `spool: redis` +
   Redis `DedupStore`；见第 5 节。
6. **AI 账号**：使用 v1 AI/MCP/知识库的账号需先阅读
   [AI 迁移闸门](../04-operations/AI.md)：v2 已实现 OpenAI/Anthropic/echo provider、
   MCP Streamable HTTP/旧版 SSE/stdio（分页、通知刷新、重连与子进程清理）、
   state/filestore 关键词/混合知识库、按会话 opt-in 的 messagelog 历史注入、
   多模态引用消息、流式回复与工具权限；技能、待办/计划/审批及部分 `/ai` 子命令尚未移植。

演练脚本、真实账号检查清单与回滚记录模板见
[`V2_CUTOVER_DRILL.md`](V2_CUTOVER_DRILL.md)。本地进程级演练已于 2026-12-12 PASS，
可随时重复；真实平台账号/HA 演练尚未记录（#171），必须由操作人持有测试账号并记录证据。

## 4. 回滚

1. 停 v2（SIGINT/SIGTERM），等待 lease 释放、outbox 排空。
2. 确认 v2 进程退出（`ps`/服务管理器）。
3. 把 OneBot 反向 WS 指回 v1，启动 v1。
4. 不要把 v2 的 `spool_dir`/`outbox_dir` 指给 v1；两边数据格式不同。
5. 如果 v2 写入了业务状态（插件 State），回滚前确认 v1 不依赖这些 key；
   v2 状态 key 带 `v2` 前缀/独立命名空间时可直接保留。

v2 的 at-least-once 语义意味着崩溃窗口内可能重复回复；OneBot 侧没有 gateway
`DedupKey` 去重时，回滚后看到重复消息属于预期，不是数据损坏。

## 5. HA 模式

两台及以上节点（完整可解析示例见 `config.example.yaml` 末尾的 node 模式块以及 `deploy/v2/ha/node-a.yaml`/`node-b.yaml`；`state` 是顶层字段，完整配置还需要上面的 `accounts[]`）。双模式支持矩阵、依赖清单与切换成本见 [v2 部署模式](../v2/deployment-modes.md)：

```yaml
state:
  backend: redis              # node 模式必须 redis；不能留在 memory/file
  addr: "10.0.0.20:6379"      # 必须显式且与 ha.spool.addr 一致

ha:
  mode: node
  profile: strict
  cluster_leader: true        # 需要 Cluster 插件时
  lease:
    backend: etcd             # 或 k8s；严格 fencing
    endpoints: ["10.0.0.10:2379"]
    username: "${ETCD_USERNAME}" # 只用于 etcd/k8s 租约，绝不会发送给 Redis
    password: "${ETCD_PASSWORD}"
    ttl: 10s                  # ttl > 0，renew > 0 且 renew < ttl，grace >= 0 且 grace < ttl
    renew: 3s
    grace: 0s
  spool:
    backend: redis
    addr: "10.0.0.20:6379"    # 必须显式、非回环；所有共享 Redis 地址必须与它一致
    username: "${REDIS_USERNAME}" # 所有共享 Redis 消费方统一使用这份凭据
    password: "${REDIS_PASSWORD}"
  outbox:
    backend: redis
    addr: "10.0.0.20:6379"    # 显式写出以匹配 ha.spool.addr / state.addr
```

使用前把 `10.0.0.10/10.0.0.20` 与凭据换成实际值（凭据可保持 `${ENV}` 并用环境变量/`secret:` 注入），
再执行 `remilia --config=config.v2.yaml --check`；`state.backend` 不是 `redis`、任一共享地址缺失/回环
或不一致都会被 `--check`/启动拒绝。

- node 模式下 `state.addr`、`ha.outbox.addr`、`identity.addr`（启用 redis 时）必须与
  `ha.spool.addr` 一致；显式 `ha.spool.username/password` 统一用于
  spool/state/outbox/dedup/sent/identity。etcd/k8s 租约凭据只用于租约服务，
  不会发送给 Redis；仅当 `lease.backend: redis` 且地址相同时才回退复用租约凭据。
- `ha.lease.ttl/renew/grace` 非法值（`ttl <= 0`、`renew <= 0`、`grace < 0`、
  `renew >= ttl`、`grace >= ttl` 或非法 duration）会被 `remilia --check`/启动拒绝；
  默认值为 `10s/3s/0s`。
- node 模式默认必须 `ha.outbox.backend: redis`（文件 outbox 在崩溃接管时会丢失未发送
  效果）；仅明确接受数据丢失风险时可显式 `ha.outbox.allow_unsafe_file: true`，启动与
  doctor 会告警。多账号的 `spool_dir`/`outbox_dir`/`state_dir` 必须互不相同且不嵌套；
  仅明确接受并发数据损坏风险时可显式 `ha.allow_unsafe_shared_dirs: true`。重复监听
  地址（账号平台 reverse/webhook、启用的 webhook connector、admin、独立 pprof）
  一律在 `--check`/启动/doctor 拒绝（`pprof.listen` 复用 `admin.listen` 除外）。
- Redis outbox 新增账号级持久 epoch 水位 key `{a:<tenant>/<platform>/<account>}:ob:epoch`
  （无 TTL，只增不减），用于在 TURN 释放/过期后继续 fencing 旧 epoch；旧 keyspace
  升级时首次 claim/enqueue 自动初始化，无需迁移数据。仅在账号停用且所有实例停止后
  整体删除该账号 outbox 前缀时一并清理；不要单独删除水位 key。

- 账号 lease key 为 `account/{tenant}/{platform}/{account}`；`epoch` 随接管
  单调递增，并注入 `DedupStore.Claim` 与 `Effect`。
- standby 周期性 `Reconcile`；owner 崩溃后接管时间 = lease TTL + 轮询间隔。
- 计划内移交（planned handover）：先 drain 停 intake、排空 chats/spool/outbox，再立即
  释放 lease（#236 已实现），快路径目标 < 2s；运维步骤见
  `docs/04-operations/DRAIN.md`。crash takeover 仍为 `lease.ttl + reconcile`。
- **outbox**：HA 使用 `ha.outbox.backend: redis`，效果随账号迁到新 owner；
  本地 `file` 后端仍有跨机丢失/重复窗口。即使使用 Redis outbox，跨 owner 的
  重复发送仍需 OneBot gateway 按 `DedupKey` 去重；exactly-once 目前不是
  端到端保证。

## 6. 已知差异与限制

- 媒体上传：OneBot/Telegram/Discord 支持 `file_path` 本地文件；Telegram 支持图片/音频/视频/文件；Discord 单条消息可混合文本、URL 媒体与多个本地附件（单条最多 10 个本地文件，超限返回 typed `ErrNotSupported`，缺失/空路径在发请求前失败）；QQ 官方支持 `/files` 直传（≤5MB）与 `upload_prepare` 分片上传（≤200MB，图片/视频/语音/文件），以 `msg_type=7` 富媒体消息发送；Milky 文件走 `upload_*_file`；企业微信长连接支持 512KB 分片上传换 `media_id`（图片 10MB / 语音 2MB / 视频 10MB / 文件 20MB），webhook 模式不支持媒体上传。
- 平台：OneBot/Telegram/Milky/Satori/Discord/QQ/WeChat/Terminal 均已适配；QQ 支持 webhook 与 WebSocket gateway，WeChat 支持长连接与 webhook，Telegram/Satori 支持 polling/WS 与 webhook，Discord 支持 gateway 与 interactions。
- 插件：启动时可通过 `plugins.<name>.enabled: false` 禁用；运行期支持 `/admin reload|disable|enable` 与 `/plugin off|on`（按会话）。
- 权限：已接入命令分发鉴权，支持 owner/admin/trusted、自定义角色/等级、群角色、
  授权通配与持久化；v1 的 Provider（外部权限源）尚未移植，自定义角色需在
  `plugins.permission.roles` 中给出等价定义（详见 2.1 与 40 审计）。群主/群管理员只获得当前会话的
  chat-admin；welcome/verifycode/keywordfilter/antispam/customcommands/autoresponder 的配置仍是
  账号级 state，因此其管理命令保持账号级 admin（#259）。
- ACL：已支持 `disabled`/`blacklist`/`whitelist` 三种模式；v1 白名单账号迁移后
  保持白名单，未列出用户被拒绝（#165）。
- 消息与审计：messagelog 支持 JSONL/SQLite、`/msglog tail|query|stats`、附件元数据与保留；
  auditlog 支持 SQLite/JSONL、结构化查询与保留。v1 messagelog 历史由
  `remilia-import -types messagelog` 导入 v2 JSONL/SQLite（#453）；timestamp、chat/user/event ID、
  text、direction（v1 出站记录保留为 `direction=out`）与附件元数据可迁移，v1 的 request/reply 链、
  撤回/编辑墓碑、出站发送状态与 mentions 在报告中显式列出（不中止有效记录）。在线出站捕获仍不在
  #167 范围内。
- 运维写 API：admin 提供只读视图与受 RBAC（viewer/operator/owner）保护的运维写端点
  （插件 reload/enable/disable、FSM 取消、任务 run/cancel、账号 drain、owner-only
  `POST /api/v1/config/reload`、`GET /api/v1/config`、`POST /api/v1/config/validate`、
  `PUT /api/v1/config` 与 `POST /api/v1/config/rollback`），支持 `If-Match` 乐观并发、
  `Idempotency-Key`、JSONL 审计与 `/api/v1/logs`（#187/#452/#555；见
  [写 API](WRITE_API.md)）。`PUT /api/v1/config` 以 owner-only 校验 schema/插件后原子
  持久化完整配置（临时文件+fsync+rename、保留 `<config>.bak`，校验/应用失败或取消
  回滚），返回 `applied_*`/`restart_*`（含 per-plugin），响应、审计与日志均不暴露
  密钥；幂等记录支持跨重启重放/冲突。回滚端点校验 `.bak`、保留 `.bad` 并支持重复
  幂等回滚。不交付 Dashboard/Desktop/Android GUI（headless-first 决策；GUI/脚本迁移
  按写 API 文档）。
- 配置热加载（#179/#554/#555）已实现：`logging.*`、仅密钥轮换 `egress`、仅
  `scheduler.jobs[]` 变化与声明 `Descriptor.Reload` 的账号级插件（如 `workflow`）
  热应用，失败按逆序回滚；其余配置段/插件在 `restart_required` /
  `restart_required_plugins` 中报告，`/healthz` 暴露 `config_reload` 状态，见
  [配置热加载](CONFIG_RELOAD.md) 与 [配置读取/校验/回滚 API](WRITE_API.md)。
- 可观测性（#233）已实现：OpenTelemetry OTLP/HTTP tracing、受保护的 pprof 与可选
  coredump hook，见 [可观测性](OBSERVABILITY.md)；`observability.*` 修改需重启生效。
- 当前没有 v2 正式 tag；发布流水线与 runbook 已就绪（#245），现阶段从源码运行，
  见 [发布 runbook](../04-operations/RELEASE_RUNBOOK.md)。
- 原生插件必须无包级可变状态；可用 `go run ./tools/pluginlint ./builtin/...`
  做初步检查（可选）。
- 外部插件运行时：WASM 已通过 `plugin/wasm`（wazero）实现并支持 `plugins.trust`
  lockfile/签名校验；`source: process` 未实现，Manifest 校验会明确拒绝（`process runtime not implemented (use wasm)`）。

### 6.1 v1 数据导入

`remilia-import` 可把 v1 permission/ACL 的 SQLite 数据导入 v2 state，也可把 v1
messagelog SQLite 历史导入 v2 JSONL/SQLite 后端（#453）。大账号/推荐的 v2 运行时请使用
`--state-backend sqlite`（file 后端会随 key 数量放大写入）；`--state-backend` 必须与
`config.v2.yaml` 的 `state.backend` 一致，`--state-dir` 必须与该账号运行时目录一致
（`accounts[].state_dir`，或配置了 `state.dir` 时的
`<state.dir>/<tenant>/<platform>/<account>`）。导入到错误后端会让 v2 读不到权限/ACL：

```bash
./remilia-import \
  --db=data/bot.db \
  --account=default/onebot/10001 \
  --state-dir=data/v2/default/onebot/10001/state \
  --state-backend sqlite \
  --roles=roles.yaml \
  --role-level support=1 \
  --dry-run

# 确认后去掉 --dry-run
```

- `--dry-run` 与正式输出都打印目标 `state_backend`/`state_dir`；写入前会拒绝明显冲突的
  目录（file 后端遇到已有 `state.db`，或 sqlite 后端遇到已有 file-state JSON 快照），
  以非零退出且不产生任何 state 写入。
- 也可以加 `--config config.v2.yaml`：importer 会按配置校验/推断 `state.backend` 与
  `accounts[].state_dir`；显式传入不匹配的 `--state-backend`/`--state-dir` 会直接失败。
- 若账号实际使用 `state.backend: file`，则显式传 `--state-backend file` 并指向同一
  `state_dir`；不要混用两种后端目录。切换前后按
  [`V2_CUTOVER_DRILL.md`](V2_CUTOVER_DRILL.md) 记录 dry-run/正式导入与 #171 证据。

导入范围：`user_roles`、`user_permissions`（精确保留 `resource:action`，`{*,*}` 映射为
`*`，不再合成 `resource:*`）、`acl_config_models` 模式与 `acl_entry_models` 名单/备注。
内置 v1 角色会展开为 v2 可识别的权限（如 `superadmin`→`*`、
`moderator`→chat-admin 与 v1 默认权限）。

`-db` 会连同 `-wal`/`-shm`/`-journal` 只读复制到私有临时快照后读取（未 checkpoint 的 WAL
提交可见，源文件不修改且不在源目录创建旁路文件，临时快照自动清理）；路径不存在、空文件或
所选 `-types` 没有任何对应 v1 表时直接失败且不会创建新数据库。仅迁移 KV 类型时不会打开 `-db`。

permission/role/ACL 重跑采用合并且非破坏性语义（#269）：只补充 v2 中缺失的 v1 条目，
保留 v2 新增授权/条目以及调整过的角色定义和 `acl/mode`，已导入后在 v2 撤销/删除的条目不会
复活（导入清单保存在 `permission-import` namespace）。welcome/customcommands/autoresponder
幂等写入，v2 冲突值默认保留并报告，只有 `-force` 才以 v1 覆盖；`-force` 不影响
permission/acl。`-dry-run` 只读加载现有 v2 state（不创建/修改任何文件），逐项输出
`decision: add|skip|overwrite ...`（permission/acl 合并从不删除，`remove=0`）和
`decisions: add=... remove=... skip=... overwrite=... preserved=...` 汇总，便于预演重跑结果。

自定义角色不会被静默丢弃：

- 如果 `-roles` 文件（与 `plugins.permission.roles` 相同的 list/map 形状）
  或 `-role-level name=level` 提供了定义，importer 会写入 `role:<name>`，
  角色分配写入 `roles:<user>`，报告显示 `mapped to level N`。
- 未提供定义时，报告显式列出
  `unmapped (define it in plugins.permission.roles)`，同时保留
  `roles:<user>` 角色分配；之后在 v2 配置中补定义即可生效。自定义角色名
  不会再写成裸权限串，避免 `owner`/`*` 之类的名字被静默提权。
- 与 v2 内置名冲突（`owner/admin/trusted`）或包含通配/空白/`/` 的 v1
  自定义角色无法安全映射，报告会标记 `cannot be imported safely`，需要
  人工改名后重新配置。
- 无论 dry-run 还是实际导入都会打印 `role report: custom=... mapped=...
  unmapped=...` 汇总；任何 `unmapped` 角色（未定义自定义角色或保留名冲突角色）都会使
  正常导入和 `-dry-run` 以非零退出码失败（`role report: unmapped=...`），避免自动化误判为成功。

v1 ACL 的三种模式都会原样映射：`disabled` 保留名单但不拦截，`blacklist`
拒绝名单内用户，`whitelist` 只允许名单内用户；条目 `note` 写成 v2 备注。
v1 没有记录 ACL 模式时不会覆盖 v2 `acl/mode`，历史条目按 unmapped 跳过，
避免它们在新默认模式下变成拒绝项。汇总与 dry-run 中的 `acl_mode=` 始终打印实际生效的
v2 模式；如果现有 v2 `acl/mode` 与 v1 模式不一致（`blacklist`↔`whitelist`/`disabled`），
导入会在写入任何 ACL 条目之前以 `acl mode mismatch` 失败，不会静默反转访问控制。
导入前请停止 v2 进程或确认它没有持有该 state 目录。

#### messagelog 历史导入（#453）

v1 的 messagelog 默认位于 `<v1 data>/db/messagelog.db`（若 v1 配置了 `messagelog.db_path` 则用该路径）。
先停止 v1 bot 并备份 v1 的 `messagelog.db` 与 v2 的 `messages` 目录，然后按账号执行：

```bash
./remilia-import \
  --types messagelog \
  --account=default/onebot/10001 \
  --msglog-db=/srv/v1/data/db/messagelog.db \
  --msglog-dir=data/v2/default/onebot/10001/messages \
  --msglog-backend sqlite \
  --dry-run

# 确认报告后去掉 --dry-run 再执行一次；重复执行是幂等的。
```

- `--msglog-db` 省略时默认取 `--db` 同目录的 `messagelog.db`（或 `--v1-kv-root/db/messagelog.db`；
  若默认路径不存在且 `--db` 本身含 `message_records` 表则回退到 `--db`）；
  源库同样复制到私有临时快照后读取，不写入 v1、不在源目录创建 `-wal`/`-shm` 且结束/失败时
  清理临时目录。v1 与 v2 不要同时运行同一账号。
- `--msglog-dir` 默认 `data/<tenant>/<platform>/<account>/messages`，语义与
  `plugins.messagelog.dir` 相同；`--msglog-backend`（`jsonl` 默认 / `sqlite`）必须与 v2 插件配置一致。
- 读取 v1 的 `message_records`、`message_attachments`（旧库兼容 `attachment_records`）与
  `message_mentions`；保留时间戳、chat/user/event ID、`platform_message_id`→`native_id`、kind、text、
  `is_outbound`→`direction`（`in`/`out`）以及附件元数据 `type/url/mime/name/size/media_id`（仅元数据，
  不下载二进制）。缺少 `event_id` 的旧行按平台/消息 ID/会话/用户/时间/正文生成确定性 `v1-msg-*` ID。
- v1 的 request/reply 链、撤回/编辑墓碑、出站发送状态与 `message_mentions` 无法由 v2 record schema
  表达，报告以 `note: unmappable v1 fields: ...` 逐项列出计数与样例行号，不会中止有效记录；
  无法解析的行（例如非法时间戳）计入 `unmapped` 并以非零退出码结束，合法行仍会导入。
- `--dry-run` 只读源库并输出计划与字段报告，不打开/创建目标目录、`messages.db` 或 state。
  实际导入按批原子写入、按 `event_id` 幂等；中断或写入失败后重跑不会产生重复记录或半批数据。
- 导入后的记录可立即由 `/msglog tail|query|stats` 查询，并在重启/重新打开后保留；v2 的
  `plugins.messagelog.retention_days` 仍会按时间清理超过保留窗口的导入记录（含附件元数据），
  迁移近期历史时请按需调整保留天数。

> #264 更新：v1 ACL `whitelist` 已通过 #165 迁移为 v2 whitelist，不再中止导入。

### 6.2 v1 过载控制与中间件配置迁移（#719）

v2 故意将执行模型改为**同步 Engine + 账号级 Runtime QoS/ChatRunner + 持久 spool/outbox**（ADR D-12：`Engine.Process` 在调用方 goroutine 同步执行，不移植 `ExecPool`/`ExecProfile`/`OutboundDispatcher`）。因此 v1 的 admission/backpressure/adaptive limiter/adaptive degradation/hot-reload bridge **不作为 handler 中间件移植**；下面给出每项的 v2 替代、监控项与明确的能力边界。

| v1 能力 | v2 决策 | 替代实现 / 迁移方式 | 观测与限制 |
|---|---|---|---|
| `middleware/admission` cost-class（local/io）预算、`SlowP50`/`MinSamples`、`Matcher.OnReject`/`Cost` | **不移植**（成本分类/ExecProfile 与 D-12 冲突） | 用账号级入口配额 `qos.per_second`/`burst`/`daily_quota`/`over_quota`（`wait` 或 `reject`）约束单账号入口；`qos.dispatch_batch`、`interactive_weight`/`bulk_weight` 控制调度批次与优先级；handler 级超时/重试/熔断用 #710 `middleware.NewTimeout`/`NewRetry`/`NewCircuitBreaker`；`qos.Limiter`/`GuardedSpool` 保证拒绝发生在 spool 写入前 | `remilia_v2_account_throttled_total{reason}`、`remilia_v2_account_queue_age_seconds`、`remilia_v2_spool_pending`、`/api/v1/accounts` 的 `qos` 字段；不再按 handler 动态估时或调用 `OnReject`，需要按 handler 隔离时拆账号或拆 matcher 到独立队列/账号 |
| `middleware.Backpressure`（drop/block/trywait、drop 指标） | **不移植为 handler 中间件** | 入站天然有界：每个 chat 串行队列满时进入该 chat 的 FIFO admission（总量上限 `max(1024, dispatch_queue_size×4)`），共享 `dispatchLoop` 不被单个 chat 阻塞；spool 未提交事件形成端到端背压。入口级“丢弃/拒绝”用 `qos.over_quota: reject`（返回 503/`qos.ErrQuotaExceeded`）；“等待”用默认 `over_quota: wait`；已 append 的 spool 事件不会被静默丢弃 | `remilia_v2_account_throttled_total`、`remilia_v2_account_admission_pending`、`remilia_v2_account_admission_waiting_chats`、`remilia_v2_account_queue_age_seconds`；reject 依赖平台重投且推送型适配器可能丢事件，严格保护后端时需确认平台支持重试 |
| `ratelimit.AdaptiveRateLimiter`（按 CPU/内存/latency 自适应并发、`UpdateConfig`） | **不移植**（跨账号共享主机信号，易震荡且难确定性测试） | 静态、可持久化的账号入口配额（`qos.*`，支持 `state.backend` 为 `file`/`sqlite`/`redis` 时跨重启/HA 连续）；平台侧 429/`Retry-After` 由 outbox 重试退避处理；容量规划用外部监控/编排（systemd/K8s HPA 或增加进程/账号配额），不在 handler 内读取主机 CPU/内存 | 监控 `qos` 配额余量/日用量指标与 outbox retry/DLQ；自适应需要运维手动/外部脚本调整配置并重启（`qos.*` 属重启生效段） |
| `degradation.AdaptiveDegradation`（CPU/内存/goroutine 阈值 0–3 级、按优先级 drop/delay/simplify） | **不移植**（v2 用显式 QoS 优先级、配额、重试/熔断/DLQ 替代隐式全局降级） | `qos.interactive_weight`/`bulk_weight` 保证交互事件优先、bulk 不饿死；`qos.per_second`/`daily_quota` 限制过载入口；handler 级 `Retry`/`CircuitBreaker`（#710）对下游故障快速失败/半开探测；需要业务降级时用插件配置/功能开关，或通过部署层减少账号/流量 | `remilia_v2_events_by_class_total{class}`、`remilia_v2_account_queue_age_seconds`、`remilia_v2_events_handler_errors_total`、outbox retry/DLQ 指标；没有隐式“自动降级级别”，不会因主机压力静默丢弃业务动作 |
| `hotreload.Bridge`（向 limiter/retry/circuit/dedup/degradation/tracing/pprof 推送阈值） | **不移植通用 bridge** | v2 配置按段分类：`logging.*`、`egress` 密钥轮换、仅 `scheduler.jobs[]` 变化与声明 `Descriptor.Reload` 的账号级插件（如 `workflow`）可原子热加载；`qos.*`、`accounts[]`、`ha.*`、`state.*`、`observability.*` 等列为重启生效，`/healthz` 的 `config_reload.restart_required`/`restart_diagnostics` 明确报告；owner-only `PUT /api/v1/config` 提供校验、原子持久化、备份/回滚、幂等与审计 | 热加载失败保留上一份完整配置并回滚已应用段/插件（#607）；健康/指标/pprof 变更需滚动重启；不再运行期修改中间件阈值或 tracing 采样 |

**v1 配置 → v2 配置示例（示意；v1 键名以 `v1-archived` 为准）：**

```yaml
# v1（历史，不再由 v2 读取）
middleware:
  admission:
    local: {limit: 8, queue: 32, wait_timeout: 100ms}
  backpressure: {limit: 128, policy: drop}
  degradation_cpu_threshold: 80.0
  degradation_memory_threshold: 85.0
# 依赖 hotreload.Bridge 推送 retry/circuit/degradation 阈值
```

```yaml
# v2：显式 QoS + 持久入口配额 + 重启生效边界
qos:
  enabled: true
  per_second: 50              # 账号入口速率
  burst: 100                  # 令牌桶容量；0 时自动取 ceil(per_second)
  daily_quota: 500000         # 每 UTC 日入口上限；0 不限
  over_quota: reject          # wait | reject；reject 返回 503/qos.ErrQuotaExceeded
  dispatch_batch: 32          # 单 chat 单轮最多事件数
  interactive_weight: 4       # interactive:bulk 调度权重
  bulk_weight: 1
  workers: 8                  # Redis outbox 并发 shard 数
  max_batch: 64               # 单 shard 单轮效果数
  weights:                    # outbox shard/chat 权重（不是账号权重）
    "123456": 4
reload:
  enabled: true
  interval: 2s                # 仅 logging.*/egress 密钥/scheduler.jobs/可重载插件会热应用
# 修改 qos.* 后观察 /healthz config_reload.restart_required，并按滚动重启应用
```

**v1 handler 中间件 → v2 中间件映射：**

```go
// v1：middleware.Timeout / resilience.Retry / resilience.CircuitBreaker
// v2（#710）：middleware.NewTimeout / NewRetry / NewCircuitBreaker
timeoutMW, _ := middleware.NewTimeout(2 * time.Second)
retryMW, _ := middleware.NewRetry(middleware.RetryConfig{
    MaxAttempts: 3, BackoffBase: 100 * time.Millisecond, BackoffMax: time.Second,
})
cb, _ := middleware.NewCircuitBreaker(middleware.CircuitBreakerConfig{
    FailureThreshold: 5, SuccessThreshold: 2,
    ResetTimeout: 30 * time.Second, HalfOpenMaxRequests: 2,
})
eng.Use(timeoutMW, retryMW, cb.Middleware())
```

迁移检查顺序：先按 `docs/04-operations/QOS.md` 设置账号配额/优先级并确认 `--check`；再删除对 v1 `middleware.Backpressure`/`adaptive`/`degradation`/`hotreload.Bridge` 的依赖；最后把 `hotreload.Bridge` 能热改但 v2 重启生效的配置纳入滚动重启流程，并在切换演练中记录 `/healthz config_reload` 与上述指标。
