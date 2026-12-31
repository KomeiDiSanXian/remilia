# v2 管理 API

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 的 admin 提供只读视图：查看账号/租约/分片、健康与 Prometheus 指标。
自 #187 起，同一 listener 还提供受 RBAC 保护的运维写端点（插件 reload/enable/disable、
FSM 取消、任务 run/cancel、账号 drain、owner-only 配置热重载）；#452 新增 owner-only
的持久化配置写入 `PUT /api/v1/config` 以及审计查询；#430 新增统一分页只读端点、
受鉴权 SSE 事件/日志流、per-account resume、节点级 drain-all、placement
watch/rebalance/reload，以及 `remilia top` 只读终端与 `--json` 快照。
端点细节、幂等与审计语义见 [v2 写 API 与 RBAC](WRITE_API.md)；
只读 API 契约、TUI 与 SSE 见 [只读控制面、SSE 与 remilia top](../04-operations/TOP_TUI.md)。

## 启用

```yaml
admin:
  listen: "127.0.0.1:8090"   # 置空则关闭
  # tokens:                  # 命名 token + RBAC（#187）；非回环监听必须至少一条规则
  #   - {name: viewer,   token: "viewer-token",   role: viewer}
  #   - {name: operator, token: "operator-token", role: operator}
  #   - {name: owner,    token: "owner-token",    role: owner}
  # audit_path: "data/admin-audit.jsonl"
  # idempotency_path: "data/admin-idempotency.json"
  # idempotency_ttl: 24h
```

- `admin.listen` 为空时不启动 admin/metrics。
- 绑定非回环地址时必须至少配置一条 `admin.tokens` 命名 token 规则，否则启动会被拒绝。
- 未配置任何 token 且只绑定回环时，管理面不鉴权（本地 owner 模式）；不要把它暴露到公网。
- `/healthz`、`/readyz` 始终公开；其余路径在配置 `admin.tokens` 后要求 Bearer。
  预发布单 token 字段 `admin.token` 已在 v2.0 前移除（见 [预发布兼容性策略](../v2/pre-release-compatibility.md)）。

## 端点

| 方法 | 路径 | 角色 | 说明 |
|---|---|---|---|
| GET | `/healthz` | 公开 | 进程存活；返回 `version`、`distribution_version`、`framework_version`、`commit`、`config_reload`；启用媒体缓存时返回 `media`（`enabled`/`backend`/`healthy`/脱敏 `error`） |
| GET | `/readyz` | 公开 | 就绪；本节点持有的账号未 ready（含 source Recv/连接失败、适配器永久错误、WS gateway 故障）或跨 scope 依赖 stale 时返回 503，`error` 暴露原因与 last error |
| GET | `/api/v1/accounts` | viewer | 期望账号的 `owned`/`ready`、`owner`、`epoch`、租约过期、spool/事件计数 |
| GET | `/api/v1/leases` | viewer | 租约视图 |
| GET | `/api/v1/shards` | viewer | 每个账号的 source 分片视图 |
| GET | `/api/v1/media` | viewer | 媒体缓存容量/命中/错误/GC/上传/入站统计与后端健康（#432）；后端降级仍返回 200 且 `health: "error"` |
| GET | `/api/v1/doctor` | operator | 启动前自检报告（离线安全子集）；含目录探针与本地 state 打开，存在 `fail` 时返回 503 |
| GET | `/api/v1/logs` | viewer | 审计查询（`actor`/`action`/`result`/`since`/`until`/`limit`）；明文审计记录中出现的 `remilia_encrypted`/`sealed` 文本不参与加密判定，畸形/伪加密行跳过并记录日志 |
| GET | `/api/v1/plugins`、`/api/v1/jobs`、`/api/v1/fsm`、`/api/v1/spool`、`/api/v1/dlq`、`/api/v1/egress`、`/api/v1/media/entries`、`/api/v1/identity`、`/api/v1/placement` | viewer | #430 统一分页只读端点：`schema_version: 1`、`limit` 1–200（默认 50）、不透明 `cursor`、稳定排序/脱敏；详见 [TOP_TUI.md](../04-operations/TOP_TUI.md) |
| GET | `/api/v1/events` | viewer | #430 SSE 控制事件/日志流（`types=control,log`、`tail=0..100`）；有界订阅/背压/取消清理/脱敏 |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/drain` | operator | 触发账号 drain（#236）；200/409/408/500 |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/resume` | operator | #430 恢复本节点已 drain 账号；404 未知账号/409 非法转换或放置拒绝/400 参数非法 |
| POST | `/api/v1/accounts/drain-all` | operator | #430 节点级 drain 本节点持有账号；结果逐账号返回 |
| POST | `/api/v1/placement/rebalance` | operator | #430 评估/执行 placement 再平衡；默认 `dry_run=true`，支持 query/body `dry_run`（冲突/未知字段 400，#919） |
| POST | `/api/v1/placement/reload` | owner | #430 从最新已接受配置重载 placement 策略 |
| POST | `/api/v1/plugins/{name}/reload`、`/enable`、`/disable`（query `account=t/p/a`） | operator | 运行期插件管理 |
| GET | `/api/v1/accounts/{tenant}/{platform}/{account}/engine/commands` | viewer | 账号 Engine 命令元数据（同名/别名/描述/用法/分类/权限/分组/示例，支持 `limit`/`cursor` 与 `category` 过滤；#713） |
| GET | `/api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers` | viewer | 账号 Engine matcher 统计（total/active/global/grouped/temp/once/ttl/block/disabled_groups）与全局 Block 状态（#713） |
| GET | `/api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups` | viewer | matcher 分组列表（名称/matcher 数/临时项数/启停状态，支持分页；#713） |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/groups/{name}/enable`、`/disable` | operator | 运行期启停 matcher 分组；幂等/审计，状态为本节点该账号运行期本地状态（#713） |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/engine/matchers/global/enable`、`/disable` | operator | 切换全局单 matcher/Block 模式；幂等/审计，重启或账号重建后恢复关闭（#713） |
| POST | `/api/v1/fsm/{tenant}/{platform}/{account}/{machine}/{chat}/{user}/cancel` | operator | 取消 FSM 会话 |
| POST | `/api/v1/jobs/{tenant}/{platform}/{account}/{job...}` | operator | 最后一段为 `run` 或 `cancel` |
| POST | `/api/v1/config/reload` | owner | 重新读取配置并热加载可热应用子集（logging/egress 密钥/scheduler.jobs/可重载插件，#554） |
| GET | `/api/v1/config` | owner | 脱敏配置快照、revision/ETag、secret-ref 元数据与最近重载状态（#555） |
| POST | `/api/v1/config/validate` | owner | 校验候选 YAML 并返回脱敏 diff/重启分类，不持久化、不触达运行期（#555） |
| PUT | `/api/v1/config` | owner | 校验并原子持久化完整 YAML 配置（保留 `<config>.bak`，失败回滚），支持 `If-Match`，应用热加载并报告 `applied_*`/`restart_*`（#452/#554/#555） |
| POST | `/api/v1/config/rollback` | owner | 校验并原子恢复 `<config>.bak`（保留当前配置到 `.bad`），支持 `If-Match`/幂等/审计（#555） |
| GET | `/metrics` | viewer | Prometheus 文本 |

`/api/v1/doctor` 在未配置 `Doctor` 处理器时不存在（404）。报告结构、检查项与脱敏规则见
[启动前自检（doctor）](DOCTOR.md)。drain 的顺序、重复窗口与滚动升级步骤见
[账号 drain 与滚动升级](../04-operations/DRAIN.md)。写端点的请求/响应格式、RBAC 矩阵、
`Idempotency-Key`、审计与脱敏规则见[写 API 与 RBAC](WRITE_API.md)。

`/healthz` 在启用配置监听的进程里还会返回 `config_reload`（`enabled`、
`last_attempt`、`last_success`、`applied_sections`、`applied_plugins`、
`restart_required`、`restart_required_plugins`、`restart_diagnostics`、`error`）。它只用于观测：失败的
热加载不会改变 `/readyz`。字段与语义见[配置热加载与日志配置](CONFIG_RELOAD.md)。启用
`secrets.encryption`（`encrypt_audit`）时 admin 审计文件逐行信封加密；响应/审计/doctor
对解析后的密钥值统一脱敏，见[密钥引用与信封加密](../04-operations/SECRETS.md)。

`/healthz` 只表示进程存活；`/readyz` 读取各持有账号 runtime 的就绪状态（#267）：
source `Recv`/`Connect` 错误、Telegram 永久非重试鉴权/轮询错误、QQ WS gateway
连接后断开/重连失败（500/4014/op9 等）都会让对应账号未就绪并返回 503，响应
`error` 包含 `health.reason` 与 `health.last_error`。适配器恢复轮询或重新收到
READY/RESUMED 后 runtime 自动恢复就绪，`/readyz` 回到 200；`/healthz` 始终保持
200 liveness。

### Engine 控制端点 v1 对照（#713）

v2 是多账号节点，因此 engine 查询/控制端点统一按规范三段账号路径
`/api/v1/accounts/{tenant}/{platform}/{account}/engine/...` 定位，不接受含糊的全局
“the engine”；未知/未运行账号返回 404 `not_found`，空 Engine 返回空列表/零统计。
读取要求 viewer+，写操作要求 operator+ 并复用 `Idempotency-Key`/request ID/审计/脱敏。
分组启停与全局 Block 仅是本节点该账号 Engine 的运行期本地状态：插件 reload/enable/disable
不会清空已设置的分组停用或全局 Block（重新注册的 matcher 仍遵守它们）；账号 runtime
停止/重启会重建 Engine 并恢复默认（全部分组启用、全局 Block 关闭），状态不跨进程持久化。

| v1 端点 | v2 状态 | 说明 |
|---|---|---|
| `GET /api/v1/engine/commands` | 已提供（账号级） | 返回 `commands` 与分页元数据；`category` 可过滤 |
| `GET /api/v1/engine/matchers` | 已提供（账号级） | 返回 `stats`（含全局 Block 状态）；`global` 计无分组 matcher |
| `GET /api/v1/engine/matchers/groups` | 已提供（账号级） | 返回 `groups`（名称/数量/临时项/启停状态） |
| `POST /api/v1/engine/matchers/group/{name}/enable`、`/disable` | 已提供（账号级） | v2 路径为 `.../engine/matchers/groups/{name}/enable`、`/disable` |
| `POST /api/v1/engine/matchers/global/enable`、`/disable` | 已提供（账号级） | v2 路径为 `.../engine/matchers/global/enable`、`/disable` |
| `GET /api/v1/version` | 有意不提供 | 版本字段见 `/healthz` 的 `version`/`distribution_version`/`framework_version` |
| `/auth/verify` 与 v1 响应信封 | 有意不迁移 | 统一 Bearer token + RBAC；错误/响应结构见本文与 [写 API](WRITE_API.md) |
| `GET /api/v1/logs` | 语义调整 | v2 为控制面审计查询；运行日志走 `GET /api/v1/events?types=log` SSE |
| permission CRUD 端点 | 插件归属 | `builtin/permission` 命令与插件 `AdminRoutes` |
| `/api/v1/bots` 与 platform add/delete/restart | 有意不提供 | 账号/平台变更通过配置写入与重启；见 headless-first 决策 |

不存在 `/api/v1/version`。v1 的 bots/plugins/platforms/config/RBAC 端点没有 1:1 迁移；
v2 等价能力以本文与 [写 API](WRITE_API.md) 为准。配置管理提供 owner-only
`GET /api/v1/config`（脱敏快照/revision/secret-ref 元数据与状态）、
`POST /api/v1/config/validate`（只校验/diff）、`PUT /api/v1/config`（#452：校验 schema/
插件后原子持久化并保留备份，支持 `If-Match`，应用热加载子集并报告
`applied_*`/`restart_*`，失败/取消回滚，带幂等与脱敏审计）、
`POST /api/v1/config/rollback`（恢复 `.bak` 并保留 `.bad`）与既有
`POST /api/v1/config/reload`（#555/#554，[配置热加载](CONFIG_RELOAD.md)）。Dashboard/Desktop/Android
GUI 不交付，采用 [写 API](WRITE_API.md) 记录的 headless-first 决策（原始需求追踪见 #187）。

## 示例

```bash
curl -s http://127.0.0.1:8090/healthz
curl -s http://127.0.0.1:8090/readyz
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" http://127.0.0.1:8090/api/v1/accounts
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" http://127.0.0.1:8090/api/v1/leases
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" http://127.0.0.1:8090/metrics
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" http://127.0.0.1:8090/api/v1/media
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" http://127.0.0.1:8090/api/v1/doctor
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  http://127.0.0.1:8090/api/v1/accounts/default/onebot/10001/drain
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  "http://127.0.0.1:8090/api/v1/plugins/antispam/disable?account=default/onebot/10001"
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  http://127.0.0.1:8090/api/v1/config/reload
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  http://127.0.0.1:8090/api/v1/config
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "Content-Type: application/yaml" --data-binary @candidate.yaml \
  http://127.0.0.1:8090/api/v1/config/validate
curl -s -X PUT -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "Content-Type: application/yaml" \
  -H "Idempotency-Key: $(uuidgen)" \
  -H "If-Match: \"$CURRENT_REVISION\"" \
  --data-binary @config.v2.yaml \
  http://127.0.0.1:8090/api/v1/config
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  -H "If-Match: \"$CURRENT_REVISION\"" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/config/rollback
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" \
  "http://127.0.0.1:8090/api/v1/logs?action=plugin.disable&limit=20"
# #430 只读分页 / SSE / TUI
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" \
  "http://127.0.0.1:8090/api/v1/spool?limit=50"
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" \
  "http://127.0.0.1:8090/api/v1/placement?owned=true"
curl -N -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" \
  "http://127.0.0.1:8090/api/v1/events?types=control,log&tail=20"
remilia top --json --config config.v2.yaml > top.json
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/default/onebot/10001/resume
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/drain-all
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OWNER" \
  http://127.0.0.1:8090/api/v1/placement/reload
```

Windows PowerShell：

```powershell
Invoke-RestMethod http://127.0.0.1:8090/api/v1/accounts
Invoke-RestMethod -Headers @{ Authorization = "Bearer $env:REMILIA_ADMIN_TOKEN" } http://127.0.0.1:8090/metrics
Invoke-RestMethod -Method Post -Headers @{
  Authorization = "Bearer $env:REMILIA_ADMIN_OPERATOR"
  "Idempotency-Key" = [guid]::NewGuid().ToString()
} "http://127.0.0.1:8090/api/v1/plugins/antispam/disable?account=default/onebot/10001"
```

## `/api/v1/accounts` 关键字段

| 字段 | 含义 |
|---|---|
| `tenant` / `platform` / `account` | 账号标识 |
| `owned` | 本节点当前持有该账号 lease |
| `ready` | 账号 runtime 已启动、未停止且 source/适配器入口健康（#267） |
| `owner` | 当前 owner 节点 |
| `epoch` | fencing epoch，接管后单调递增 |
| `lease_expires` | 租约观测过期时间 |
| `health` | 运行时健康快照：`ready`、`reason`、`last_error`、`last_error_at`、`source_errors` |
| `spool.pending` | 已 append、未 commit 的事件数 |
| `drain.phase` | `running` / `draining` / `drained` / `stopped` |
| `drain.epoch` / `drain.next_epoch` | 释放前 epoch / 接任者预期 epoch |
| `placement.allowed` / `placement.reason` | 放置策略判定与跳过原因 |

## 指标

至少包含：

- `remilia_v2_account_owned` / `remilia_v2_account_ready` / `remilia_v2_account_placeable`
- `remilia_v2_lease_epoch`
- `remilia_v2_spool_pending`
- `remilia_v2_events_*_total` / `remilia_v2_effects_total`
- `remilia_v2_effect_expired_total{policy}`
- `remilia_v2_dependency_stale{plugin,scope,name}`
- `remilia_v2_accounts_draining` / `remilia_v2_drain_duration_seconds`
- `remilia_v2_handover_total{result}`
- `remilia_v2_build_info{node,version,distribution_version,framework_version,commit}`
- #430 追加（低基数，label 仅 `node` 或 `node`+固定枚举）：
  `remilia_v2_admin_sse_subscribers`、`remilia_v2_admin_sse_events_published_total`、
  `remilia_v2_admin_sse_events_dropped_total`、
  `remilia_v2_placement_watch_enabled`、`remilia_v2_placement_watch_running`、
  `remilia_v2_placement_watch_evaluations_total`、
  `remilia_v2_placement_watch_moves_total{result}`、
  `remilia_v2_placement_watch_move_errors_total`、
  `remilia_v2_placement_watch_backend_errors_total`、
  `remilia_v2_placement_watch_skipped_total{reason}`

label 为 `node/tenant/platform/account`（按指标而定）。`version` 与 `distribution_version`
保持一致，保留旧 label 以免破坏已有面板。指标名/label/语义为稳定契约：只增不改；
#430 新 JSON 端点使用 `schema_version: 1`，字段只增不删不改类型。字段与指标稳定性
完整说明见 [只读控制面、SSE 与 remilia top](../04-operations/TOP_TUI.md)。

## 相关

- [v2 快速开始](../v2/getting-started.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- [v2 写 API 与 RBAC](WRITE_API.md)（含 headless-first GUI 决策）
- [只读控制面、SSE 与 remilia top](../04-operations/TOP_TUI.md)
- [v2 配置热加载与日志配置](CONFIG_RELOAD.md)
- [账号 drain 与滚动升级](../04-operations/DRAIN.md)
- [v2 启动前自检（doctor）](DOCTOR.md)
