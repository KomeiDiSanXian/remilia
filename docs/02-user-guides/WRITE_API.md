# v2 写 API 与 RBAC

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的 admin 控制面在只读视图（账号/租约/分片/指标）之外，提供了一组**受鉴权、
可幂等、可审计**的运维写端点（#187）：插件 reload/enable/disable、FSM 会话取消、
定时任务 run/cancel、账号 drain、per-account resume 与节点级 drain-all（#430），
以及 owner-only 的配置管理端点：`POST /api/v1/config/reload`、持久化配置写入
（`PUT /api/v1/config`，#452）、owner-only 配置读取/校验/回滚
（`GET /api/v1/config`、`POST /api/v1/config/validate`、`POST /api/v1/config/rollback`，
#555）和 placement 策略重载（`POST /api/v1/placement/reload`，#430）。

配置写入/热重载支持通用插件热加载与声明式 `scheduler.jobs` 原子替换（#554）：声明
`Descriptor.Reload` 的账号级插件按插件跨账号热应用，多插件/多账号失败逆序回滚；无
`Reload` 钩子的插件在 `restart_required_plugins` 中报告；仅 `scheduler.jobs[]` 变化
可原子替换作业集合，其余 `scheduler.*` 字段仍需重启。

本文同时给出 **headless-first 决策**：本次变更不附带 Dashboard/Desktop/Android
客户端，GUI 不是 v2 的交付物；写 API 是稳定契约，未来客户端直接基于它实现。

## 启用与鉴权

```yaml
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: viewer,   token: "viewer-token",   role: viewer}
    - {name: operator, token: "operator-token", role: operator}
    - {name: owner,    token: "owner-token",    role: owner}
  audit_path: "data/admin-audit.jsonl"          # 默认值
  idempotency_path: "data/admin-idempotency.json" # 默认值
  idempotency_ttl: 24h                          # 默认值
```

- 配置了 `admin.tokens` 时，除 `/healthz`、`/readyz` 外的所有端点
  都要求 `Authorization: Bearer <token>`。每条规则必须显式提供 `name`/`role`；
  预发布单 token 字段 `admin.token` 已在 v2.0 前移除（未知字段会被 `--check` 拒绝）。
- 绑定非回环地址时必须至少配置一条 token 规则；只绑定回环且不配 token 时沿用
  “本地免鉴权”模式，所有请求以 `actor=loopback`、`role=owner` 运行。
- 管理面不会把配置的 token 写入响应、`/api/v1/logs` 或审计文件。匹配前先做
  SHA-256，再用常量时间比较。
- 未知/缺失 token 返回 `401`；token 有效但角色不足返回 `403`。
- 修改 `admin.*` 需要重启；`POST /api/v1/config/reload` 不会应用 `admin.*` 变更。

### 角色矩阵

| 能力 | viewer | operator | owner |
|---|:--:|:--:|:--:|
| GET 账号/租约/分片/指标/健康 | ✅ | ✅ | ✅ |
| GET `/api/v1/logs` 审计查询 | ✅ | ✅ | ✅ |
| GET `/debug/pprof/`（挂在 admin listener 时） | ❌ | ❌ | ✅ |
| 插件自定义 admin 路由（`/api/v1/plugins/<plugin>/...`） | 按路由声明 | 按路由声明 | 按路由声明 |
| 插件 reload/enable/disable | ❌ | ✅ | ✅ |
| FSM 会话取消 | ❌ | ✅ | ✅ |
| 任务 run/cancel | ❌ | ✅ | ✅ |
| 账号 drain | ❌ | ✅ | ✅ |
| 账号 resume（#430） | ❌ | ✅ | ✅ |
| 节点级 drain-all（#430） | ❌ | ✅ | ✅ |
| placement rebalance（#430） | ❌ | ✅ | ✅ |
| placement reload（#430） | ❌ | ❌ | ✅ |
| `POST /api/v1/config/reload` | ❌ | ❌ | ✅ |
| `PUT /api/v1/config` 持久化配置写入（#452）与带 `If-Match` 的写入 | ❌ | ❌ | ✅ |
| `GET /api/v1/config` 配置快照读取、`POST /api/v1/config/validate` 校验/diff、`POST /api/v1/config/rollback` 回滚（#555） | ❌ | ❌ | ✅ |
| `GET /api/v1/logs` 及 `config.read`/`config.validate`/`config.rollback` 审计查询 | ✅ | ✅ | ✅ |
| #430 新增分页只读端点与 GET SSE（`/api/v1/events`） | ✅ | ✅ | ✅ |

> 除明确的 owner-only 端点外，任何新的非 GET 端点默认要求 operator；未声明角色的
> 写端点会 fail-closed。

## 端点

所有路径都在 `/api/v1/` 下，读写端点可以共用同一个 admin listener。

| 方法 | 路径 | 角色 | 说明 |
|---|---|---|---|
| GET | `/healthz`、`/readyz` | 公开 | 存活/就绪 |
| GET | `/api/v1/accounts`、`/leases`、`/shards` | viewer | 只读视图，语义不变 |
| GET | `/api/v1/doctor` | operator | 启动前自检（含目录探针/本地 state 打开，viewer 不可调用，#354） |
| GET | `/metrics` | viewer | Prometheus |
| GET | `/api/v1/logs` | viewer | 审计查询（需配置 audit store） |
| GET | `/api/v1/plugins/health` | viewer | 插件上报的结构化健康状态（`healthy`/`degraded`/`unhealthy` + 脱敏原因，仅上报过的插件；#426） |
| * | `/api/v1/plugins/<plugin>/<relative>` | 路由声明 | 插件注册的 RBAC admin 路由；account scope 前缀为 `/accounts/<tenant>/<platform>/<account>`；方法/路径/角色在注册时校验（#426）；非读方法统一走审计/幂等 mutation 路径（#920），GET/HEAD 保持只读 |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/drain` | operator | 账号 handover（#236） |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/resume` | operator | 恢复本节点已 drain 账号（#430）；未知账号 404、非法转换/放置拒绝 409 |
| POST | `/api/v1/accounts/drain-all` | operator | 节点级 drain 本节点持有账号（#430），逐账号返回结果 |
| POST | `/api/v1/placement/rebalance` | operator | placement 评估/再平衡（#430）；默认 `dry_run=true`，支持 query `dry_run` 或 JSON body `{"dry_run":bool}`；两者冲突/未知字段/非法类型返回 400，`dry_run=false` 才执行 drain（#919） |
| POST | `/api/v1/placement/reload` | owner | 从最新已接受配置原子重载 placement 策略（#430）；不自动驱逐，按 watch/阈值收敛 |
| POST | `/api/v1/plugins/{name}/reload?account=t/p/a` | operator | 重新 Setup/Activate 账号插件 |
| POST | `/api/v1/plugins/{name}/enable?account=t/p/a` | operator | 重新启用被停用插件 |
| POST | `/api/v1/plugins/{name}/disable?account=t/p/a` | operator | 停用并移除 matcher |
| POST | `/api/v1/fsm/{tenant}/{platform}/{account}/{machine}/{chat}/{user}/cancel` | operator | 取消多步会话 |
| POST | `/api/v1/jobs/{tenant}/{platform}/{account}/{job...}` | operator | 最后一段为 `run` 或 `cancel` |
| GET | `/api/v1/jobs/{tenant}/{platform}/{account}/list` | viewer | 列出账号 scheduler/job 任务状态（含持久化记录，#431） |
| GET | `/api/v1/jobs/{tenant}/{platform}/{account}/{job...}/status` | viewer | 查看任务状态（`next`/`missed_policy` 等，#431） |
| GET | `/api/v1/jobs/{tenant}/{platform}/{account}/{job...}/history?limit=N` | viewer | 查询持久化历史，默认 20、上限 500，受 retention 约束（#431） |
| POST | `/api/v1/config/reload` | owner | 重新读取并应用配置文件（热加载子集见下） |
| GET | `/api/v1/config` | owner | 返回脱敏配置快照、revision/ETag、secret-ref 元数据与最近重载状态（#555） |
| POST | `/api/v1/config/validate` | owner | 校验候选 YAML 并返回脱敏 diff、热应用/重启段与 per-plugin 分类；不持久化、不触达运行期（#555） |
| PUT | `/api/v1/config` | owner | 校验并原子持久化完整配置，支持 `If-Match` revision 乐观并发；应用热加载子集并报告 `applied_*`/`restart_*`（#452/#554/#555） |
| POST | `/api/v1/config/rollback` | owner | 校验并原子恢复 `<config>.bak`，支持 `If-Match`/幂等/审计；保存 `<config>.bad` 并报告 `applied_*`/`restart_*`（#555） |

### 账号 key 与特殊字符

- 账号统一是 `tenant/platform/account` 三段，路径里也保持三段，避免代理重新解码
  `%2F`（与 #236 drain 的约定一致）。预发布 v1 风格的单段转义账号别名已移除（#679），
  旧路径不再匹配。
- FSM 的 `{user}` 在 chat-scope 会话没有 user 时写 `-`（空占位符）。
- 任务名允许包含 `/`（插件通常用 `<plugin>/<job>` 前缀），因此 jobs 端点用尾部
  通配捕获，最后一段作为动作：
  `.../jobs/default/onebot/10001/reminder/tick/run` 表示任务 `reminder/tick`。
- `cancel` 只移除调度并标记 `removed/canceled`，不会中断正在执行的那一次任务
  （与 `scheduler.Remove` 的语义一致）。持久化模式下终态会落盘，重启后未重新注册同名任务时不会自动恢复；
  同名重新注册会清除终态并按新定义重新激活。
- 读接口路径尾部为 `list`/`status`/`history` 动作；`history` 的 `limit` 超过 500 会被钳制并在响应 `retention.max_returned` 说明。任务 run/cancel 优先作用于 `jobs` 插件管理的后台作业，其次 scheduler 任务。持久化 schema、missed policy、cluster-singleton epoch fencing 与指标见 [持久化调度器与作业](../04-operations/SCHEDULER.md)。

### 状态码

| 状态 | 含义 |
|---|---|
| 200 | 操作完成；响应包含操作后的状态快照 |
| 400 | 路径/查询/幂等键非法 |
| 401 | 缺少或未知 token |
| 403 | token 有效但角色不足 |
| 404 | 账号/插件/FSM 会话/任务/端点不存在，或未配置对应回调（#430 未知账号 resume 也返回 404）；`POST /config/rollback` 无 `<config>.bak` 备份 |
| 408 | 操作超时（写操作默认 30s 上限；drain/drain-all/resume 使用同一量级的上限） |
| 409 | 当前状态不允许：插件被依赖、插件已停用、任务正在运行、配置被拒绝、幂等冲突；#430 resume 的非法转换/放置拒绝/closed、placement 策略被拒绝；配置 `If-Match` 过期/不匹配返回 `revision_conflict` |
| 413 | 带 Idempotency-Key 的请求体超过 1MiB，或插件 admin 路由请求体超过 1MiB（配置写入/校验请求体超过 1MiB 同样 413 `request_too_large`） |
| 500 | 内部错误（回调 panic/插件路由 panic 也会被捕获为 500，插件路由错误码 `plugin_panic`） |
| 502 | 插件 admin 路由响应超过 256KiB（`plugin_response_too_large`） |
| 504 | 插件 admin 路由超过声明的超时（默认 10s，最大 30s；客户端取消映射 408） |

插件 admin 路由（#426）在 `/api/v1/plugins/<plugin>/` 命名空间下注册，注册时拒绝空路径、通配符、路径穿越、保留前缀与 nil handler；派发前再次校验路由声明的 `RequiredRole`（viewer `<` operator `<` owner），非 GET 方法仍受全局 operator 下限约束。响应在独立超时内缓冲并统一脱敏（admin token、插件配置密钥（含 ConfigSchema 任意键名声明的 `ConfigTypeSecret`/`Secret:true` 值，#606）与 Bearer/userinfo/query 凭据形态替换为 `<redacted>`），非法/危险响应头被丢弃。非读方法（POST/PUT/PATCH/DELETE，方法名按大小写规范化）进入与核心写端点相同的 `handleMutation` 路径（#920）：支持 `Idempotency-Key` 重放/冲突，缓冲响应按原始状态码/正文/白名单响应头（含 `Content-Type`）重放；成功、handler 解析/业务失败、角色拒绝、超时、panic、请求/响应超限和未匹配写路由都会产生审计（action `plugin.route.<plugin>`，target `<METHOD> <path>`，含 actor/role/request-id/status/result，密钥统一脱敏且不保存响应原文），5xx/超时不写入幂等记录（与其他写端点一致）。GET/HEAD 读方法保持原只读行为，不要求也不消费幂等键；插件在请求处理期间被禁用/重载时，审计、响应与幂等重放使用请求开始时的路由密钥快照脱敏。插件健康默认不影响 `/readyz`；显式配置 `admin.plugin_health_affects_ready: true` 后，`unhealthy` 插件会让 `/readyz` 返回 503（`degraded` 不阻塞，`/healthz` 不受影响）。

错误响应统一为：

```json
{"error":"plugin \"base\" is required by \"feature\"; disable \"feature\" first","code":"conflict"}
```

## 写响应

插件/FSM/任务/配置端点返回统一信封：

```json
{
  "action": "plugin.disable",
  "target": "plugin/antispam?account=default/onebot/10001",
  "actor": "operator",
  "role": "operator",
  "request_id": "req-1a2b3c4d5e6f7788",
  "plugin": {"name":"antispam","scope":"account","version":"2.1.0","enabled":false,"loaded":false}
}
```

- `actor` 是 token 的 `name`（不是 token 本身）；回环免鉴权模式为 `loopback`。
- `request_id` 复用合法的 `X-Request-Id` 请求头，否则生成 `req-<hex>`；响应头也会返回。
- drain 保持原有 `DrainResponse` 字段，并追加 `actor`/`role`/`request_id`。

## 幂等

写请求可以带 `Idempotency-Key` 请求头：

```bash
KEY=$(uuidgen)
curl -s -X POST -H "Authorization: Bearer $OPERATOR_TOKEN" \
  -H "Idempotency-Key: $KEY" \
  "http://127.0.0.1:8090/api/v1/plugins/antispam/disable?account=default/onebot/10001"
# 网络重试：同一个 key 会返回第一次的状态码和响应体
curl -s -X POST -H "Authorization: Bearer $OPERATOR_TOKEN" \
  -H "Idempotency-Key: $KEY" \
  "http://127.0.0.1:8090/api/v1/plugins/antispam/disable?account=default/onebot/10001"
```

语义：

- 指纹 = HTTP 方法 + 路径 + 排序后的查询参数 + `If-Match` 请求头 + 请求体；不包含
  `Content-Length`/chunked 等传输分帧字段，因此等价的 Content-Length 与 chunked 重试共享
  同一指纹并重放（#919）。同一个 key 但指纹不同返回 `409`，错误码 `idempotency_conflict`。
  带 key 的请求体上限 1MiB，超出返回 `413`。配置校验/写入/回滚的幂等语义相同（见下文）。
- 命中记录时返回原始状态码/脱敏后的响应体，并带 `Idempotency-Replayed: true`；记录保存
  并恢复选定响应头（`ETag`/`Location`/`Retry-After`；插件 admin 路由响应另保留
  `Content-Type`），例如配置写入的 `ETag` 在重放（含重启后）保持不变（#919/#920）。
  `X-Request-Id` 是**当前**请求的 id，响应体里的 `request_id` 保持第一次的值。
- 幂等记录在写入前先对响应 payload 做结构化脱敏，并对序列化字节做 JSON 转义变体兜底
  清洗；记录文件不保存 admin token、配置密钥及其 JSON 转义形式，旧记录重放时也会再次
  清洗在线响应（#919）。
- 记录保留时间默认 24h（`admin.idempotency_ttl`）。只保存确定性结果：2xx 和除
  408/504 之外的 4xx；5xx 与超时不写入，避免把“可能已部分执行”的错误永久缓存。
  401/403 在进入业务处理前就被拒绝，不会写入幂等记录。
- **不带 key 时不去重**，每次都会执行。需要重试安全的客户端必须自己生成并复用 key。
- 同一个 key 的并发请求会串行化：第一个请求执行并落盘，其余请求等待后重放或冲突。
- 幂等记录按 key 全局共享；不同客户端不要复用同一个 key，否则后到的客户端可能拿到
  第一个客户端的响应。建议用 `客户端名/操作/随机 UUID` 组成 key。
- 记录默认写 `data/admin-idempotency.json`（原子替换、0600）；文件损坏时启动告警并
  回退到进程内存储（重启后丢失记录）。

## 审计

每一次到达处理链的写请求都会产生一条审计，包括成功、业务失败、冲突、超时、
角色拒绝（403）、未鉴权（401）和幂等重放。插件 admin 非读路由的审计 action 为
`plugin.route.<plugin>`、target 为 `<METHOD> <path>`（含 actor/role/request-id/
status/result，不记录查询串或秘密）；未匹配写路由记录 `plugin.route` 失败审计
（#920）。默认写入 `data/admin-audit.jsonl`（JSONL、0600、逐条 fsync），也可通过
`admin.audit_path` 覆盖；未配置可写路径时退回标准日志。

字段：

```json
{
  "action": "plugin.disable",
  "target": "plugin/antispam?account=default/onebot/10001",
  "account": {"tenant":"default","platform":"onebot","account":"10001"},
  "actor": "operator",
  "role": "operator",
  "remote_addr": "127.0.0.1:52344",
  "request_id": "req-1a2b3c4d5e6f7788",
  "result": "success",
  "status": 200,
  "idempotency_key": "b3c1...",
  "duration_ms": 12,
  "error": "",
  "at": "2026-12-13T04:00:00Z"
}
```

- `result`：`success` / `failure` / `denied` / `unauthorized` / `conflict` / `timeout` /
  `replayed`；drain 额外保留 `invalid`/`not_owned`/`closed`/`incomplete`/`error`；
  #430 `resume` 保留 `invalid`/`unknown_account`/`invalid_transition`/`placement_denied`/
  `closed`/`timeout`/`error`，`drain_all` 保留 `closed`/`incomplete`/`partial`/`failure`，
  `placement.rebalance`/`placement.reload` 使用通用结果映射。
- 写入前会用当前 `admin.tokens` 规则表对字符串字段做脱敏，
  token 原文不会出现在文件里。审计只记录 token 的 `name`。
- 审计失败不会改变业务响应，但会写一条 `[audit] append ...` 错误日志，并把该条
  记录退回标准日志，避免完全丢失。
- JSONL 文件不自动轮转；生产环境应使用 logrotate/归档，单次查询上限 64MiB。

### 查询

```bash
curl -s -H "Authorization: Bearer $VIEWER_TOKEN" \
  "http://127.0.0.1:8090/api/v1/logs?actor=operator&action=plugin.disable&result=success&since=2026-12-13T00:00:00Z&limit=50"
```

| 参数 | 说明 |
|---|---|
| `actor` | token name，大小写不敏感 |
| `action` | 精确匹配，如 `plugin.reload`、`fsm.cancel`、`job.run`、`config.reload`、`config.write`、`config.read`、`config.validate`、`config.rollback` |
| `result` | 精确匹配审计结果 |
| `since` / `until` | RFC3339 或 Unix 秒；`+08:00` 需要 URL 编码为 `%2B08:00` |
| `limit` | 1–1000，默认 100 |

响应按最新在前返回：

```json
{"node":"node-a","generated_at":"...","filter":{...},"events":[...]}
```

未配置 audit store 时该端点返回 404（与其他可选端点一致）。

## 配置热重载

`POST /api/v1/config/reload` 是 owner-only 手动触发，即使 `reload.enabled=false` 也可用：

- 重新读取 `--config` 指向的文件并执行与轮询监听完全相同的校验/应用流程；
- 可热加载子集：`logging.*`、仅涉及 egress 订阅密钥（`secret`/`secret_previous`）轮换、
  仅 `jobs[]` 变化的 `scheduler`、声明 `Descriptor.Reload` 的账号级插件（通用插件事务
  与回滚见[配置热加载](CONFIG_RELOAD.md)）。其它段（包括非 jobs 的 `scheduler.*`、
  `replay.*`、`version`、`plugins.trust`/`registry`）在 `restart_required` /
  `restart_required_plugins` 中列出，需要重启；应用成功时响应与 `/healthz` 的
  `config_reload` 同时返回 `applied_sections` / `applied_plugins`；
- 解析/校验失败返回 409（`config_rejected`），旧配置保持不变；应用/回滚失败保留旧配置
  并记录脱敏错误；
- `admin.*` 的任何变更（包括 token 轮换）都需要重启，不能通过该端点生效。
- `config.reload` 写操作审计带脱敏的 `config` 摘要（`applied`/`applied_sections`/
  `applied_plugins`/`restart_required`/`restart_required_plugins`/`restart_diagnostics`），
  成功/失败/冲突/超时/重放均记录。

## 持久化配置写入（#452）

`PUT /api/v1/config` 是 owner-only 的配置写入端点：把请求体中的完整 YAML 配置
校验后原子持久化到 `--config` 指向的配置文件，再走现有热加载路径应用可热加载
子集并报告需要重启的段。请求体与配置文件格式完全相同（schema 不变），不接受任意
其他路径；`POST /api/v1/config/reload` 的既有行为保持不变。

```bash
curl -s -X PUT -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "Content-Type: application/yaml" \
  -H "If-Match: \""$CURRENT_REVISION"\"" \
  -H "Idempotency-Key: $(uuidgen)" \
  --data-binary @config.v2.yaml \
  http://127.0.0.1:8090/api/v1/config
```

### 请求校验与错误

- 请求体上限 1 MiB（超出返回 413 `request_too_large`）；请求体读取失败/为空或仅空白
  返回 400 `invalid`。
- 可选 `If-Match` 请求头（裸 64 位 SHA-256 revision、带引号 ETag、`sha256:<hex>` 或
  `*`；弱 ETag `W/` 拒绝返回 400 `invalid`）与当前磁盘文件 revision 不匹配时返回
  409 `revision_conflict`，不写盘、不创建备份、不触达运行期。无 `If-Match` 时保持
  原有无条件写入兼容语义（并发写入仍按串行锁完整落盘，不丢更新）。
- 写入前执行与 `--check`/启动一致的校验：`ParseConfig` 严格字段（拒绝未知键、
  枚举/类型/默认值/环境变量展开）、`plugins.*` manifest 名校验，以及插件
  `ConfigSchema` 校验。校验失败返回 409 `config_rejected`，磁盘文件、备份、运行期
  配置与 reload health 都保持不变。
- 应用阶段失败（例如新 `logging.file` 无法打开、插件 `Reload` 钩子失败、scheduler.jobs
  替换失败或多账号回滚失败）同样返回 409 `config_rejected`，并把目标文件回滚到
  写入前内容、逆序回滚本次已应用的热加载变更。持久化/回滚 I/O 失败返回
  500 `internal`。
- 取消/超时返回 408 `timeout`，不会产生半写文件或 false success（见下）。

### 原子持久化、备份与回滚

1. 读取当前目标文件与权限位（原文件不存在时新文件权限为 `0600`）。
2. 先把上一份配置暂存为同目录临时备份（权限 `0600`，不覆盖现有 `<config>.bak`）；
   暂存备份写入失败会在触碰目标文件前中止。
3. 在目标文件同目录写临时文件（命名模式 `.<config>.tmp-*`，保留原权限位或 `0600`），
   `fsync` 后 `rename` 原子替换目标文件，并尽力同步目录项。
4. 目标文件替换后调用运行期热加载事务（`logging.*`、仅密钥轮换的 `egress`、仅
   `jobs[]` 变化的 `scheduler`、声明 `Reload` 的账号级插件）。若应用失败或请求在
   提交前被取消，则用原内容原子回滚目标文件（原文件不存在时删除新文件）、丢弃
   暂存备份（已有 `<config>.bak` 保持逐字节不变；此前没有备份时仍保留上一份目标
   配置为 `.bak`）、回滚已应用的插件/作业/日志/egress 变更，并恢复 reloader 的
   运行期状态/健康字段；不会留下半截文件。
5. 只有目标替换且提交成功后才把暂存备份原子发布为 `<config>.bak`。任何失败路径
   都会清理本次临时文件；进程在替换前崩溃可能遗留 `.<config>.tmp-*` 临时文件，
   它是隐藏文件且不被配置加载器读取，可由运维直接删除，后续写入也不会读取它。
   `<config>.bak` 始终是上一份已成功发布的完整配置（含旧密钥，按敏感文件保护）；
   远程回滚使用 `POST /api/v1/config/rollback`（#555，见下节），回滚前会把待恢复
   的当前配置另存为 `<config>.bad`（0600）。

写入、手动 reload（`POST /api/v1/config/reload`）与轮询监听共用同一把串行锁：并发
写入按锁顺序完整落盘，最后一个成功写入生效；`ReloadNow` 与 watcher 持锁后会重读
文件，不会把加锁前的陈旧快照覆盖到刚完成的写入之上；读取方通过原子 rename 只会看到
旧或新的完整文件。

### 响应与重启报告

成功响应沿用统一信封（`action: "config.write"`、`target: "config"`），`config_write`
字段：

```json
{
  "action": "config.write",
  "target": "config",
  "actor": "owner",
  "role": "owner",
  "request_id": "req-...",
  "config_write": {
    "persisted": true,
    "applied": true,
    "revision": "9f2c...64-hex-sha256",
    "changed_sections": ["logging", "accounts", "plugins"],
    "applied_sections": ["logging", "plugins"],
    "applied_plugins": ["workflow"],
    "restart_required": ["accounts"],
    "restart_required_plugins": ["ai"],
    "restart_diagnostics": [
      "accounts: account/transport credentials or connector secrets changed; restart required (runtime transports are not hot-reloaded)",
      "plugins.ai: configuration changed; plugin does not support in-place reload; restart required"
    ],
    "changes": [
      {"path": "logging.level", "previous": "info", "current": "debug"},
      {"path": "accounts[0].onebot.token", "previous": "[redacted]", "current": "[redacted]", "redacted": true}
    ],
    "status": {
      "enabled": false,
      "last_attempt": "2026-12-19T00:00:00Z",
      "last_success": "2026-12-19T00:00:00Z",
      "applied_sections": ["logging", "plugins"],
      "applied_plugins": ["workflow"],
      "restart_required": ["accounts"],
      "restart_required_plugins": ["ai"],
      "restart_diagnostics": ["accounts: ...", "plugins.ai: ..."]
    }
  }
}
```

- `revision` 是新文件字节的 SHA-256（同时作为成功响应的 `ETag: "<revision>"`）。
- `changed_sections` 是所有发生有效变化的顶层配置段；`applied_sections` 是已通过
  热加载路径实际应用的段（`logging`、仅涉及订阅密钥轮换的 `egress`、仅 `jobs[]`
  变化的 `scheduler`，以及至少一个可重载插件应用时的 `plugins`）。`applied_plugins`
  是本次成功原地重载的 account scope 插件名（声明 `Descriptor.Reload`）；未声明
  `Reload`、切换 `plugins.<name>.enabled` 或 node/cluster scope 的插件不做隐式
  Teardown+Setup，而是进入 `restart_required_plugins` 与逐插件诊断。
- `restart_required` 是变化但需要重启的段（`version`、`node`、`reload`、`accounts`、
  `ha`、`state`、`media`、`identity`、`dlq`、`i18n`、`admin`、`observability`、
  `placement`、`tui`、`egress` 非密钥字段、`qos`、`replay`、非 jobs 的 `scheduler`、
  `plugins`（含 `plugins.trust`/`registry` 或不可热重载插件）、`external_plugins`、
  `secrets`）；`restart_required_plugins` 给出插件级名单。`logging`/secret-only
  `egress`/jobs-only `scheduler`/可重载插件不进入对应 restart 列表；`admin.*`（含
  token 轮换）仍需重启。`restart_required` 或 `restart_required_plugins` 非空时响应
  中的 `applied` 仅表示写入/提交被接受，不代表这些段已热加载，运维必须按提示重启。
- 任一插件/scheduler.jobs 应用失败会按逆序回滚此前已应用的插件/作业/日志变更并拒绝
  整份写入；请求超时/取消同样回滚。插件无 `Reload` 钩子不是错误，而是保守报告重启。
- `changes` 是原始旧文件与新请求体的叶子差异（按路径排序，非敏感值截断到 256 字符）；
  敏感字段（`token`/`secret`/`password`/`*key`/`headers`/`authorization` 等，含未知
  插件配置中的敏感键）的旧值/新值统一显示 `[redacted]` 并带 `redacted: true`。
- 响应、审计文件、`/api/v1/logs` 与无 AuditStore 时的标准日志 fallback 都不包含
  配置密钥或当前 admin token 原文；校验/应用错误文本也会脱敏。

### 幂等

`PUT /api/v1/config` 复用全局 `Idempotency-Key` 语义：指纹包含方法 + 路径 + 查询 +
`If-Match` 请求头 + 请求体（含不同 YAML 字节差异，不包含传输分帧）；相同 key + 相同指纹
重放原始状态码/脱敏响应体并带 `Idempotency-Replayed: true`，同时恢复首次响应的 `ETag`，
不会再次写盘或应用；相同 key + 不同 payload 或不同 `If-Match` 返回 409 `idempotency_conflict`。
可确定的成功（2xx）与失败（校验/冲突等 4xx，除 408/504）写入配置的幂等文件
`admin.idempotency_path`，正文与选定响应头（含 `ETag`）均先脱敏后保存，进程重启后仍可
重放/冲突；5xx 与超时不缓存。幂等记录默认保留 24h（`admin.idempotency_ttl`）。

> 崩溃窗口说明：请求在目标文件已替换、幂等记录尚未落盘之间崩溃时，重启后同一 key 的
> 重试会再次执行写入（幂等语义为至少一次效果；配置校验/应用是幂等的，最终文件内容
> 一致）。需要严格核对时请结合 `/api/v1/logs` 中的 `config.write` 审计记录。

### 审计

每次到达处理链的 `config.write` 请求（成功、校验/应用失败、角色拒绝 403、未鉴权
401 的通用 `http.put` 记录、幂等重放/冲突、超时）都有审计记录。审计事件除通用字段外
还带脱敏的 `config` 摘要：

```json
{
  "action": "config.write",
  "target": "config",
  "actor": "owner",
  "role": "owner",
  "result": "success",
  "status": 200,
  "config": {
    "persisted": true,
    "applied": true,
    "changed_sections": ["logging", "accounts"],
    "applied_sections": ["logging"],
    "restart_required": ["accounts"],
    "changes": [{"path": "accounts[0].onebot.token", "previous": "[redacted]", "current": "[redacted]", "redacted": true}]
  },
  "at": "2026-12-19T00:00:00Z"
}
```

- 可用 `GET /api/v1/logs?action=config.write&result=success|conflict|failure|timeout|replayed|denied`
  查询。
- `result` 在 config.write 上沿用通用映射（`success`/`conflict`/`failure`/`timeout`/
  `replayed`/`denied`）；校验/应用拒绝记录为 `conflict`（HTTP 409）。
- 审计中绝不保存完整配置内容：只保存段名、标记与脱敏后的差异值；`secret` 字段
  永远以 `[redacted]` 出现。当前 admin token 也会在落盘/回退日志前做二次替换。

### 安全与边界

- 端点要求 owner；viewer/operator 返回 403，未鉴权返回 401。
- 只写 `--config` 指向的配置文件，不支持任意路径、自动重启或密钥加密存储（#429）；
  `<config>.bak` 与回滚生成的 `<config>.bad` 可能包含旧密钥，请按敏感文件保护。
- 原子写入要求配置目录可写（需要创建同目录临时文件、`<config>.bak` 并 rename）：
  仓库 `deploy/v2/remilia.service` 通过 `ReadWritePaths` 包含 `/etc/remilia` 且安装步骤让
  目录对 `remilia` 可写；`deploy/v2/docker-compose.yaml` 挂载可写配置目录
  `deploy/v2/config` 到 `/app/config`。单文件只读挂载或只读配置目录会让写入/回滚失败
  并返回 `500 internal`；只读部署应明确采用手工编辑 + 重启流程。
- 配置写入不改变 `POST /api/v1/config/reload` 语义，也不改变只读控制面端点。

## 配置读取、校验与回滚 API（#555）

以下端点全部 **owner-only**、复用现有 Bearer RBAC、`Cache-Control: no-store`、
`X-Request-Id`、审计、超时与日志/响应脱敏；viewer/operator 403、未授权 401 并记录
`config.read`/`config.validate`/`config.rollback` 拒绝审计。

### GET /api/v1/config：脱敏快照与状态

```bash
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  http://127.0.0.1:8090/api/v1/config
```

响应（`ETag: "<revision>"`，`revision` 是磁盘配置原始字节的 64 位十六进制 SHA-256）：

```json
{
  "node": "node-a",
  "generated_at": "2026-12-19T00:00:00Z",
  "revision": "6a4f...64-hex",
  "config_yaml": "logging:\n  level: info\naccounts:\n  - ...\n      token: [redacted]\n",
  "parse_error": "",
  "secret_refs": [
    {"path":"plugins.workflow.secrets.token","provider":"file","name":"token","version":"v1","resolved":true,"local":true}
  ],
  "applied_sections": ["logging"],
  "applied_plugins": ["workflow"],
  "restart_required": ["accounts"],
  "restart_required_plugins": ["ai"],
  "restart_diagnostics": ["accounts: ... restart required", "plugins.ai: ... restart required"],
  "backup_available": true,
  "backup_revision": "9c2e...64-hex",
  "status": {
    "enabled": true,
    "last_attempt": "2026-12-19T00:00:00Z",
    "last_success": "2026-12-19T00:00:00Z",
    "applied_sections": ["logging"],
    "applied_plugins": ["workflow"],
    "restart_required": ["accounts"],
    "restart_required_plugins": ["ai"],
    "restart_diagnostics": ["accounts: ...", "plugins.ai: ..."],
    "error": ""
  }
}
```

- `config_yaml` 是磁盘原始 YAML 的脱敏快照：敏感路径（`token`/`secret`/`password`/
  `*key`/`headers`/`authorization` 等，含 `secret:` 引用）统一替换为 `[redacted]`，
  同时兜底抹除配置解析得到的密钥值；非敏感结构与字段名保留。磁盘文件 YAML 非法时
  `config_yaml` 为空并给出脱敏的 `parse_error`（仍返回 200 供定位/回滚）。
- `secret_refs` 只包含引用元数据（路径/provider/name/version/resolved/pending/local），
  **绝不含密钥值**；`backup_available`/`backup_revision` 报告 `<config>.bak` 状态。
- `applied_*`/`restart_*` 与 `/healthz` 的 `config_reload` 状态一致；`status.error`
  为脱敏后的最近失败原因。
- 成功读取审计 `config.read`（`result: success`）；拒绝记录 `denied`。

### POST /api/v1/config/validate：只校验与 diff

```bash
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "Content-Type: application/yaml" \
  -H "If-Match: \""$CURRENT_REVISION"\"" \
  -H "Idempotency-Key: $(uuidgen)" \
  --data-binary @candidate.yaml \
  http://127.0.0.1:8090/api/v1/config/validate
```

- 请求体上限/空体规则与 `PUT /api/v1/config` 相同；执行完整 `ParseConfig` +
  `ValidatePluginNames` + 插件 `ConfigSchema`/`ValidateConfig` 校验（与写入/启动一致），
  但**不写盘、不改 `.bak`、不调用运行期应用、不更新 reload health**。
- 可选 `If-Match` 与当前磁盘 revision 不匹配返回 409 `revision_conflict`；弱 ETag 返回
  400 `invalid`。校验失败返回 400 `config_invalid`，错误文本按配置密钥值脱敏且给出
  字段路径（如 `scheduler.jobs[0].schedule`）。
- 成功响应统一写信封（`action: "config.validate"`、`config_validate`）：

```json
{
  "action": "config.validate",
  "target": "config",
  "actor": "owner",
  "role": "owner",
  "request_id": "req-...",
  "config_validate": {
    "valid": true,
    "revision": "6a4f...64-hex",
    "changed_sections": ["logging", "plugins"],
    "applied_sections": ["logging", "plugins"],
    "applied_plugins": ["workflow"],
    "restart_required": ["accounts"],
    "restart_required_plugins": ["ai"],
    "restart_diagnostics": ["accounts: ...", "plugins.ai: ..."],
    "changes": [
      {"path":"logging.level","previous":"info","current":"debug"},
      {"path":"accounts[0].onebot.token","previous":"[redacted]","current":"[redacted]","redacted":true}
    ]
  }
}
```

- `revision` 是候选配置所针对的当前磁盘 revision（响应同时设置 `ETag`）；
  `changes` 为当前磁盘原始 YAML 到候选的脱敏叶子差异（敏感值固定 `[redacted]`）；
  分类与写入/热加载使用同一 `ClassifyConfigChanges`，因此 `applied_sections`/
  `restart_required`/`applied_plugins`/`restart_required_plugins` 与真实应用一致。
- 支持 `Idempotency-Key`：相同指纹重放原始响应与头，不重新校验；相同 key 不同请求
  返回 409 `idempotency_conflict`。审计 `config.validate` 带脱敏 `config` 摘要
  （`persisted: false`、差异与分类；不保存完整配置）。

### POST /api/v1/config/rollback：校验并恢复最近备份

```bash
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "If-Match: \""$CURRENT_REVISION"\"" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/config/rollback
```

恢复与安全策略：

1. 在 `applyMu` 写锁内读取当前目标文件与 `<config>.bak`；若提供 `If-Match`，与当前
   磁盘 revision 不匹配返回 409 `revision_conflict`（不触碰文件、不创建 `.bad`）。
2. 备份不存在返回 404 `not_found`（`config backup not found`）；读取失败返回 500
   `internal`。备份先按与写入相同的 `ParseConfig` + 插件校验完整校验；非法备份返回
   409 `config_rejected`，当前配置、备份与运行期均保持不变。
3. 若当前目标与备份内容不同，先把待恢复的当前配置原子保存为 `<config>.bad`（0600，
   同目录临时文件 + fsync + rename），再原子替换目标为备份内容；保留当前文件权限位。
   应用失败/取消时回滚目标并删除本次 `.bad`。
4. 替换后通过同一热加载事务应用备份配置（插件/scheduler.jobs/logging/egress），并在
   同一把锁内检查/提交；成功后 `<config>.bak` 保留且内容与恢复后的目标一致，重复调用
   回滚为幂等成功（不会把 `.bad` 中的坏配置换回来，也不会覆盖 `.bad`）。
5. 校验/应用失败返回 409 `config_rejected`，持久化/I/O 失败 500 `internal`，超时/取消
   408 `timeout`；所有错误文本按当前/备份配置的密钥值脱敏。

成功响应 `action: "config.rollback"` 的 `config_rollback` 字段包含与 `config.write`
相同的 `persisted`/`applied`/`revision`/`changed_sections`/`applied_sections`/
`applied_plugins`/`restart_required`/`restart_required_plugins`/`restart_diagnostics`/
`changes`/`status`，并额外包含 `previous_revision`（回滚前 revision）；响应头
`ETag: "<revision>"` 为恢复后的 revision。`changes` 是回滚前磁盘文件到备份的脱敏差异。

- 支持 `Idempotency-Key`：重放返回首次状态/响应体并带 `Idempotency-Replayed: true`，
  不会重复恢复/应用；相同 key 不同请求（含不同 `If-Match`）409
  `idempotency_conflict`。
- 审计 `config.rollback` 记录脱敏 `config` 摘要（`rolled_back: true`、`persisted`/
  `applied`、段/插件分类与差异）；失败/冲突/超时/重放均有审计，不包含密钥值或完整配置。
- 与 `PUT /api/v1/config`、`POST /api/v1/config/reload` 及轮询监听共用串行锁：并发
  写/回滚按锁顺序完整执行；携带同一旧 `If-Match` 的并发请求只有一个成功，其余返回
  409 `revision_conflict`，不会产生部分文件或丢失更新。

### 日志查询动作补充

`GET /api/v1/logs?action=...` 支持 `config.reload`、`config.write`、`config.read`、
`config.validate`、`config.rollback`；`config.read` 成功事件不含配置内容，其余配置
写操作事件的 `config` 摘要仅含脱敏差异/分类。审计、响应与持久化幂等文件均不出现
密钥原文。

## #430 只读 API、SSE 与运维流程

#430 新增的分页只读端点（`/api/v1/plugins`、`/jobs`、`/fsm`、`/spool`、`/dlq`、
`/egress`、`/media/entries`、`/identity`、`/placement`）对 viewer 开放，统一使用
`schema_version: 1`、`limit` 1–200（默认 50）、不透明 cursor 与严格 `400`
错误（非法 cursor/limit/过滤/未知参数）；`GET /api/v1/events` 提供同 RBAC 的 SSE
控制事件/日志流（有界订阅/背压/取消清理/脱敏）。契约与字段稳定性见
[只读控制面、SSE 与 remilia top](../04-operations/TOP_TUI.md)。

新写端点的常用流程（均支持 `Idempotency-Key` 与审计）：

```bash
# 单账号恢复（resume）
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/default/onebot/10001/resume
remilia resume --account default/onebot/10001 --config config.v2.yaml

# 节点级 drain-all
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/drain-all
remilia drain-all --config config.v2.yaml

# placement 策略重载 + dry-run 评估 + 显式执行
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  http://127.0.0.1:8090/api/v1/placement/reload
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  "http://127.0.0.1:8090/api/v1/placement/rebalance?dry_run=true"
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Content-Type: application/json" -d '{"dry_run":false}' \
  "http://127.0.0.1:8090/api/v1/placement/rebalance"
```

`POST /api/v1/placement/rebalance` 的 `dry_run` 优先级（#919）：默认 `true`；query
`dry_run=true|false`（兼容空值/`1`/`0`/`yes`/`no`，重复参数 400）与 JSON body
`{"dry_run":bool}` 均支持；两者同时提供时必须一致，冲突返回 400 `invalid`，不会静默
选择其中之一；body 仅允许 `dry_run` 字段，未知字段、非对象、非布尔值、重复/畸形 JSON
返回 400，超过 64KiB 返回 413 `request_too_large`，所有校验失败都发生在执行再平衡之前。

`remilia drain`/`resume`/`drain-all` CLI 退出码一致：`0` 成功、`1` 失败/部分失败、
`2` 用法或配置错误；未传 `--token` 时回退配置中的首条 `admin.tokens` operator/owner
命名 token（`remilia top` 回退 viewer 优先）。placement watch 默认关闭；`placement.watch`
配置、阈值/冷却与恢复流程见 [TOP_TUI.md](../04-operations/TOP_TUI.md) 与
[DRAIN.md](../04-operations/DRAIN.md)。

## 安全建议

- 写 API 默认只绑定回环；对外提供服务时使用 HTTPS 反向代理并配置 token。
- 为自动化系统分配最小角色：只读监控用 viewer，日常运维用 operator，配置变更用 owner。
- 为每个客户端分配独立 token，便于审计和轮换：先加新 token，确认客户端切换后再删除旧 token。
- 不要把 token 放进 URL/查询串；只使用 `Authorization` 头。
- 审计文件包含操作者与目标，按敏感运维日志保护；不要把它提交到仓库。
- 本 API 不发送 CORS 头：浏览器 Dashboard 应同源部署或通过反向代理转发；桌面/Android
  客户端直接使用 Bearer token。

## Headless-first 决策（GUI）

本次变更**不交付** Dashboard/Desktop/Android 客户端，理由：

1. v1 的 GUI 与 v1 的 `api/` 内部模型强耦合；v2 的账号、插件 Host 和 FSM 生命周期
   是 per-account、可热重载的，直接复用会让 GUI 变成第二个状态源。
2. 写 API 已覆盖 GUI 的核心操作（插件管理、FSM 取消、任务、drain、配置写入、审计查询），
   并提供了稳定的 JSON 契约、RBAC、幂等和审计；先固定 API 比先固定 GUI 更可持续。
3. 维护三套原生 GUI 的成本远高于收益；v2 的运维路径是 CLI（`remilia drain`、
   `remilia drain-all`、`remilia resume`、只读 `remilia top` / `--json`）、
   curl/SSE 脚本、Prometheus 和审计日志。

因此验收项“至少一个 GUI 客户端可用，或记录决策”按**记录决策**满足。未来 Dashboard/
Desktop/Android 客户端应只依赖本文端点，不读取进程内状态；需要新增能力时先扩展
API（owner-only 持久化配置写入已通过 #452 提供）。

从 v1 GUI 迁移时：

- 用本文端点替换 GUI 操作；账号同一时间只能运行在 v1 或 v2 之一。
- `remilia drain` CLI 仍是脚本化 drain 的推荐入口。
- 需要人工确认的破坏性操作，在脚本里使用 `Idempotency-Key` 并保留 `X-Request-Id`，
  便于与审计文件对账。

## 相关

- [v2 管理 API（只读视图与 RBAC 写端点）](API_SERVER.md)
- [账号 drain 与滚动升级](../04-operations/DRAIN.md)
- [只读控制面、SSE 与 remilia top](../04-operations/TOP_TUI.md)
- [配置热加载与日志配置](CONFIG_RELOAD.md)
- [v1 → v2 迁移](V2_MIGRATION.md)
