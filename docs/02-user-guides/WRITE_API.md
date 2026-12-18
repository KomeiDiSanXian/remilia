# v2 写 API 与 RBAC

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 的 admin 控制面在只读视图（账号/租约/分片/指标）之外，新增了一组**受鉴权、
可幂等、可审计**的运维写端点（#187）：插件 reload/enable/disable、FSM 会话取消、
定时任务 run/cancel、账号 drain，以及 owner-only 的配置热重载。

本文同时给出 **headless-first 决策**：本次变更不附带 Dashboard/Desktop/Android
客户端，GUI 不是 v2 的交付物；写 API 是稳定契约，未来客户端直接基于它实现。

## 启用与鉴权

```yaml
admin:
  listen: "127.0.0.1:8090"
  # 单 token 兼容旧配置：等价于 name=admin、role=owner。
  token: ""
  tokens:
    - {name: viewer,   token: "viewer-token",   role: viewer}
    - {name: operator, token: "operator-token", role: operator}
    - {name: owner,    token: "owner-token",    role: owner}
  audit_path: "data/admin-audit.jsonl"          # 默认值
  idempotency_path: "data/admin-idempotency.json" # 默认值
  idempotency_ttl: 24h                          # 默认值
```

- 配置了 `admin.token` 或 `admin.tokens` 时，除 `/healthz`、`/readyz` 外的所有端点
  都要求 `Authorization: Bearer <token>`。
- **单 token 配置保持向后兼容**：`admin.token` 被规范化为 `name=admin` 的 owner 规则。
- 绑定非回环地址时必须至少配置一个 token；只绑定回环且不配 token 时沿用旧的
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
| 插件 reload/enable/disable | ❌ | ✅ | ✅ |
| FSM 会话取消 | ❌ | ✅ | ✅ |
| 任务 run/cancel | ❌ | ✅ | ✅ |
| 账号 drain | ❌ | ✅ | ✅ |
| `POST /api/v1/config/reload` | ❌ | ❌ | ✅ |
| 持久化配置写入（未实现，已从 #187 拆分为后续 #452；当前替代：owner `POST /api/v1/config/reload`，仅 `logging.*` 热加载子集） | ❌ | ❌ | ✅ |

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
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/drain` | operator | 账号 handover（#236） |
| POST | `/api/v1/plugins/{name}/reload?account=t/p/a` | operator | 重新 Setup/Activate 账号插件 |
| POST | `/api/v1/plugins/{name}/enable?account=t/p/a` | operator | 重新启用被停用插件 |
| POST | `/api/v1/plugins/{name}/disable?account=t/p/a` | operator | 停用并移除 matcher |
| POST | `/api/v1/fsm/{tenant}/{platform}/{account}/{machine}/{chat}/{user}/cancel` | operator | 取消多步会话 |
| POST | `/api/v1/jobs/{tenant}/{platform}/{account}/{job...}` | operator | 最后一段为 `run` 或 `cancel` |
| POST | `/api/v1/config/reload` | owner | 重新读取并应用配置文件 |

### 账号 key 与特殊字符

- 账号统一是 `tenant/platform/account` 三段，路径里也保持三段，避免代理重新解码
  `%2F`（与 #236 drain 的约定一致）。
- 兼容 v1 风格的单段账号路径：`/api/v1/fsm/{account}/...` 与
  `/api/v1/jobs/{account}/...`，其中 `{account}` 必须是 URL 转义后的
  `tenant%2Fplatform%2Faccount`。规范的三段形态仍推荐使用；部分代理会解码 `%2F`，
  导致单段形态无法路由。
- FSM 的 `{user}` 在 chat-scope 会话没有 user 时写 `-`（空占位符）。
- 任务名允许包含 `/`（插件通常用 `<plugin>/<job>` 前缀），因此 jobs 端点用尾部
  通配捕获，最后一段作为动作：
  `.../jobs/default/onebot/10001/reminder/tick/run` 表示任务 `reminder/tick`。
- `cancel` 只移除调度并标记 `removed/canceled`，不会中断正在执行的那一次任务
  （与 `scheduler.Remove` 的语义一致）。

### 状态码

| 状态 | 含义 |
|---|---|
| 200 | 操作完成；响应包含操作后的状态快照 |
| 400 | 路径/查询/幂等键非法 |
| 401 | 缺少或未知 token |
| 403 | token 有效但角色不足 |
| 404 | 账号/插件/FSM 会话/任务/端点不存在，或未配置对应回调 |
| 408 | 操作超时（写操作默认 30s 上限；drain 使用同一量级的上限） |
| 409 | 当前状态不允许：插件被依赖、插件已停用、任务正在运行、配置被拒绝、幂等冲突 |
| 413 | 带 Idempotency-Key 的请求体超过 1MiB |
| 500 | 内部错误（回调 panic 也会被捕获为 500） |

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

- 指纹 = HTTP 方法 + 路径 + 排序后的查询参数 + 请求体；同一个 key 但指纹不同返回
  `409`，错误码 `idempotency_conflict`。带 key 的请求体上限 1MiB，超出返回 `413`。
- 命中记录时返回原始状态码/响应体，并带 `Idempotency-Replayed: true`；`X-Request-Id`
  是**当前**请求的 id，响应体里的 `request_id` 保持第一次的值。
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
角色拒绝（403）、未鉴权（401）和幂等重放。默认写入
`data/admin-audit.jsonl`（JSONL、0600、逐条 fsync），也可通过 `admin.audit_path`
覆盖；未配置可写路径时退回标准日志。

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
  `replayed`；drain 额外保留 `invalid`/`not_owned`/`closed`/`incomplete`/`error`。
- 写入前会用当前 token 规则表（含已配置的 `admin.token`）对字符串字段做脱敏，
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
| `action` | 精确匹配，如 `plugin.reload`、`fsm.cancel`、`job.run`、`config.reload` |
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
- 当前只有 `logging.*` 可热加载；其它段变化会在 `restart_required` 中列出，需要重启；
- 解析/校验失败返回 409（`config_rejected`），旧配置保持不变；
- `admin.*` 的任何变更（包括 token 轮换）都需要重启，不能通过该端点生效。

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
2. 写 API 已覆盖 GUI 的核心操作（插件管理、FSM 取消、任务、drain、审计查询），
   并提供了稳定的 JSON 契约、RBAC、幂等和审计；先固定 API 比先固定 GUI 更可持续。
3. 维护三套原生 GUI 的成本远高于收益；v2 的运维路径是 CLI（`remilia drain`）、
   curl/脚本、Prometheus 和审计日志。

因此验收项“至少一个 GUI 客户端可用，或记录决策”按**记录决策**满足。未来 Dashboard/
Desktop/Android 客户端应只依赖本文端点，不读取进程内状态；需要新增能力时先扩展
API（owner 角色已为后续配置写入预留）。

从 v1 GUI 迁移时：

- 用本文端点替换 GUI 操作；账号同一时间只能运行在 v1 或 v2 之一。
- `remilia drain` CLI 仍是脚本化 drain 的推荐入口。
- 需要人工确认的破坏性操作，在脚本里使用 `Idempotency-Key` 并保留 `X-Request-Id`，
  便于与审计文件对账。

## 相关

- [v2 管理 API（只读视图与 RBAC 写端点）](API_SERVER.md)
- [账号 drain 与滚动升级](../04-operations/DRAIN.md)
- [配置热加载与日志配置](CONFIG_RELOAD.md)
- [v1 → v2 迁移](V2_MIGRATION.md)
