# 只读控制面、SSE 与 remilia top（#430）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文描述 #430 新增的只读运维能力：统一分页只读 API、受鉴权的 SSE 日志/控制事件流、
`remilia top` 只读终端视图与 `--json` 稳定快照、per-account resume / 节点级 drain-all、
可选 placement watch/rebalance 与 placement 策略重载。现有控制端点、健康检查、
`/metrics` 语义以及默认 Reconcile 行为保持兼容。

相关文档：

- [v2 管理 API](../02-user-guides/API_SERVER.md)
- [v2 写 API 与 RBAC](../02-user-guides/WRITE_API.md)
- [账号 drain 与滚动升级](./DRAIN.md)
- [密钥引用与信封加密（#429）](./SECRETS.md)

## 1. 只读 API 总览

所有新增只读端点都要求与现有管理面相同的 Bearer 鉴权：**viewer 及以上**可读；
未知/缺失 token 返回 `401`。响应继续经过统一脱敏中间件（#429），并对自由文本字段
额外应用当前 admin/config/插件密钥脱敏。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/plugins` | 插件清单与健康合并视图（无健康钩子的插件为 `unknown`） |
| GET | `/api/v1/jobs` | 跨账号 scheduler/job 任务列表 |
| GET | `/api/v1/fsm` | 跨账号活动 FSM 会话（不返回会话 Data） |
| GET | `/api/v1/spool` | 账号 spool/outbox/排队延迟/drain/QoS/错误计数 |
| GET | `/api/v1/dlq` | egress 死信摘要（不含原始 body） |
| GET | `/api/v1/egress` | egress 订阅投递/失败/丢弃/队列/DLQ 统计 |
| GET | `/api/v1/media/entries` | 媒体缓存条目安全元数据（不含对象字节/来源 URL） |
| GET | `/api/v1/identity` | 跨平台身份图只读视图（需启用 identity） |
| GET | `/api/v1/placement` | placement 策略、watch 状态与逐账号判定/drain/epoch |
| GET | `/api/v1/events` | SSE 控制事件/日志流（见第 3 节） |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/resume` | operator：恢复本节点已 drain 账号 |
| POST | `/api/v1/accounts/drain-all` | operator：节点级 drain 本节点持有的全部账号 |
| POST | `/api/v1/placement/rebalance` | operator：执行/规划一次 placement 再平衡（默认 dry-run；支持 query/body `dry_run`，冲突/未知字段 400，#919） |
| POST | `/api/v1/placement/reload` | owner：从最新已接受配置重载 placement 策略 |

现有 `/api/v1/accounts`、`/leases`、`/shards`、`/media`、`/connectors`、`/logs`、
`/plugins/health`、`/jobs/{...}`、`/doctor`、`/healthz`、`/readyz`、`/metrics` 的路径与
既有字段保持不变。新端点单独使用版本化分页契约：

```json
{
  "node": "node-a",
  "schema_version": 1,
  "resource": "spool",
  "generated_at": "2026-12-19T12:00:00Z",
  "limit": 50,
  "count": 2,
  "next_cursor": "...",
  "accounts": []
}
```

### 1.1 分页、过滤与大小上限

- `limit`：默认 `50`，范围 `1..200`；非整数、`0`、负数或超过 `200` 返回 `400`
  （`code: "invalid"`），不会静默截断。
- `cursor`：不透明 base64url token，绑定 `schema_version`、`resource` 与过滤条件指纹；
  格式错误、用于其他资源、过滤条件变化或偏移越界返回 `400`（`code: "invalid_cursor"`）。
  没有更多数据时省略 `next_cursor`。
- 未知查询参数、重复参数或非法过滤值返回 `400`；常用过滤参数：
  - `plugins`: `plugin`、`scope`、`account`、`state`
  - `jobs`: `account`、`name`、`kind`、`state`、`running`
  - `fsm`: `account`、`machine`、`scope`、`state`、`chat`、`user`
  - `spool`: `account`、`owned`、`ready`、`phase`
  - `dlq`: `subscription`、`kind`、`type`
  - `egress`: `subscription`
  - `media/entries`: `mime`、`hash_prefix`（最多 64 位小写 hex）
  - `identity`: `tenant`、`user`、`platform`、`account`
  - `placement`: `account`、`allowed`、`owned`、`reason`
- `account` 过滤值必须是 `tenant/platform/account` 三段；布尔过滤值接受
  `true/false`（也接受 `1/0`、`yes/no`）。
- 所有数组字段在空结果时返回 `[]` 而非 `null`；条目按稳定键排序（账号 key、名称、
  hash 等），保证脚本和快照可复现。

### 1.2 JSON 字段稳定性

- 新端点响应带 `schema_version: 1` 与固定 `resource` 名；在 `schema_version: 1` 内
  只做**追加字段**，不重命名、不删除、不改变既有字段类型/语义。
- 需要破坏性变更时必须提升 `schema_version` 并提供过渡期；现有 `/api/v1/*` 端点字段
  保持既有契约。
- `generated_at` 是 UTC RFC3339 时间；`account` 对象统一为 `{tenant, platform, account}`。
- 安全边界：只读响应永不返回原始 DLQ body、媒体 URL/字节、身份图权限数据、插件配置值
  或任何已注册 secret；自由文本统一脱敏/截断。

## 2. `remilia top` 只读终端视图

`remilia top` 只发送 `GET` 请求，不修改任何运行期状态或配置。它读取账号、spool、
placement、egress、DLQ 与插件健康端点，展示：

- 账号 owned/ready/owner/lease epoch/过期时间；
- spool pending、outbox pending、最近排队延迟（QoS queue age/wait）；
- drain phase/error 与 placement allowed/reason；
- 事件错误计数（handler_errors/source_errors）、健康原因；
- QoS 限流计数、egress 队列/DLQ 与死信摘要、插件 healthy/degraded/unhealthy/unknown；
- placement watch 是否启用/dry-run/评估/移动/错误计数。

分页聚合：`/api/v1/spool`、`/api/v1/placement`、`/api/v1/egress`、`/api/v1/dlq` 与
`/api/v1/plugins` 按 `next_cursor` 自动翻页（每页 `limit=200`），按稳定 key 去重后聚合全部
条目再计算 totals/映射；`/api/v1/accounts` 等非分页端点保持不变。安全上限为每资源最多
`100` 页或 `20,000` 条；全部请求共享当前快照的 `--timeout`/context 取消边界，取消/超时立即
停止翻页并关闭响应体，下一次快照重新尝试。

### 2.1 用法

```bash
# 实时视图（默认读取 config.v2.yaml 的 admin.listen/admin.tokens 与 tui.* 配置）
remilia top --config config.v2.yaml

# 单帧渲染（脚本/快照/CI）
remilia top --once --width 120

# 稳定 JSON 快照（仅一次，适合 jq/脚本）
remilia top --json --admin 127.0.0.1:8090 --token "$REMILIA_ADMIN_VIEWER" > top.json

# 覆盖刷新周期 / 宽度
remilia top --interval 5s --width 140
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | 读取 `admin.listen`、token 回退与 `tui.*` |
| `--admin` | 配置文件 | 覆盖 admin 监听地址（`host:port` 或 `http(s)://...`） |
| `--token` | 配置文件 viewer/首条 token | Bearer token；只读视图建议使用 viewer |
| `--json` | false | 输出一次确定性 JSON 快照并退出 |
| `--once` | false | 渲染一次纯文本并退出（无 ANSI 控制码） |
| `--interval` | `tui.interval` / `2s` | 实时刷新周期（>= 100ms） |
| `--width` | `tui.width` / `100` | 渲染宽度（40..240） |
| `--timeout` | `10s` | 单次快照 HTTP 超时（覆盖该快照的全部分页请求） |

配置示例（可选，均有保守默认）：

```yaml
tui:
  interval: 2s
  width: 100
```

### 2.2 降级与错误处理

- 缺少 `admin.listen` 且无法读取配置：退出码 `2`，stderr 给出明确错误；
- `401`/网络错误：退出码 `1`，stderr 输出脱敏后的错误文本，不 panic；
- 旧版服务缺失可选端点（如 `/api/v1/spool`、`/api/v1/egress` 返回 `404`）：仍以
  `/api/v1/accounts` 为基础渲染，缺失资源列在快照 `unavailable` 中（按名排序）；
  终端文本显示 `UNAVAILABLE ...`；
- 分页中途失败（`500`/超时/取消/畸形游标/游标循环/达到安全上限）：保留已取得的部分条目并
  将资源同时列入 `truncated` 与 `unavailable`，在 `errors` 中记录
  `{resource, status: "truncated", reason}`（资源首屏失败只记录 `unavailable`）；终端文本显示
  `TRUNCATED ...`、`UNAVAILABLE ...` 与 `COLLECTION_ERROR ...`，其它资源继续展示，不静默报告
  部分总计；下一次快照/刷新会重新拉取以恢复完整数据；
- 实时模式下单次刷新失败只打印 `top: refresh: ...` 并继续下一周期；首次失败退出 `1`；
- 客户端断开/上下文取消（Ctrl-C/信号）后循环立即退出，不遗留订阅或 goroutine。

### 2.3 `--json` 稳定快照（`schema_version: 1`）

```json
{
  "schema_version": 1,
  "node": "node-a",
  "generated_at": "2026-12-19T12:00:00Z",
  "accounts": [
    {
      "account": {"tenant": "default", "platform": "onebot", "account": "10001"},
      "owned": true,
      "ready": true,
      "owner": "node-a",
      "epoch": 7,
      "spool_pending": 3,
      "outbox_pending": 1,
      "queue_age_seconds": 0.25,
      "drain_phase": "running",
      "placement_allowed": true,
      "handler_errors": 2,
      "source_errors": 1,
      "health_ready": true,
      "qos": {"quota_enabled": false, "queue_age_seconds": 0.25},
      "events": {"ingested": 10, "handler_errors": 2}
    }
  ],
  "totals": {
    "accounts": 1, "owned": 1, "ready": 1,
    "spool_pending": 3, "outbox_pending": 1,
    "max_queue_age_seconds": 0.25,
    "handler_errors": 2, "source_errors": 1, "throttled": 1,
    "egress_queue_depth": 0, "egress_dlq": 0, "dlq_records": 0
  },
  "placement": {"enabled": false, "dry_run": false, "running": false},
  "egress": [],
  "dlq": {"enabled": false, "records": []},
  "plugins": {"total": 0, "healthy": 0, "degraded": 0, "unhealthy": 0, "unknown": 0}
}
```

确定性保证：账号/egress/DLQ 按稳定键排序，`unavailable`/`truncated`/`errors` 排序，无 map 随机
顺序，快照不包含查询本机时刻或 ANSI 控制码；相同服务端状态输出字节一致（`generated_at` 来自
服务端响应，可用测试注入时钟冻结）。字段契约与分页端点一样只增不改。

`truncated`（`[]string`，按名排序）与 `errors`（`[{"resource","status","reason"}]`，按
resource/status/reason 排序）是 schema_version 1 追加的可选字段，仅在不完整/不可用时出现；
正常完整快照输出与旧版保持字节兼容。

## 3. SSE 日志/控制事件流（`GET /api/v1/events`）

```bash
curl -N -H "Authorization: Bearer $REMILIA_ADMIN_VIEWER" \
  "http://127.0.0.1:8090/api/v1/events?types=control,log&tail=20"
```

- **鉴权与 RBAC**：与其余端点相同，viewer/operator/owner 的 Bearer token 可读；缺失或
  未知 token 返回 `401`；`POST` 等写方法仍受全局 operator 下限约束。
- **查询参数**：`types=control,log`（缺省两者；也支持仅 `control` 或 `log`）；
  `tail=0..100` 可选回放最近 N 行日志；未知参数/非法值返回 `400`。
- **帧格式**：标准 SSE（`id:`、`event:`、`data:`，空行结束），连接建立后先发送
  `: connected` 注释并 flush；心跳为 `: ping`。
  - `event: control`：脱敏后的 `AuditEvent` JSON（所有写操作审计，含 denied/unauthorized/
    replayed/幂等冲突）；
  - `event: log`：`{"line":"..."}`，来自进程级日志环形缓冲（节点运维视图，包含全部账号的已脱敏日志行）；行与事件在发送前统一脱敏。账号级聊天命令 `/logs [n]` 只返回当前账号隔离视图，不能读取此进程级日志流（#563）。
- **有界订阅与背压**：默认最多 `16` 个并发订阅，每订阅缓冲 `32` 条事件；可通过
  `admin.sse_max_subscribers`（<=256）、`admin.sse_subscriber_buffer`（<=256）和
  `admin.sse_heartbeat`（>=10ms）调整。达到订阅上限返回 `503`（`code:
  "subscriber_limit"`）；慢客户端队列满时**丢弃新事件并计数**，绝不阻塞审计/控制面或
  核心运行时；日志缓冲写入同样非阻塞。
- **清理**：请求 context 取消、客户端断开、客户端写失败或 admin server `Stop` 时立即
  退订并释放日志订阅；所有等待都在请求 goroutine + 固定心跳 ticker 内完成。
- **兼容性**：`/api/v1/events` 是新增端点，不影响 `/api/v1/logs` 查询语义；SSE 只发送
  控制面事件与日志，不承载任意配置写入或状态变更。`/api/v1/logs` 审计查询遇到单行
  畸形/伪加密记录时跳过该行并继续返回其他有效记录，不会因一行坏数据使查询永久失败。
- 响应 writer 不支持 `http.Flusher` 时在建立流之前返回 `500`（`code:
  "sse_unsupported"`），不会遗留订阅。

## 4. 运维流程：resume / drain-all / placement reload

所有写操作都需要 operator（`placement.reload` 为 owner），支持 `Idempotency-Key`
重放/冲突语义，并写入审计（`resume`、`drain_all`、`placement.rebalance`、
`placement.reload`）。审计结果额外保留 `unknown_account`、`invalid_transition`、
`placement_denied`、`closed`、`incomplete`、`partial` 等语义。

### 4.1 单账号 resume

只允许恢复**本节点期望配置中、当前已 drain/stopped** 的账号；运行中/正在 draining
账号返回 `409`（`invalid_transition`），未知账号返回 `404`，放置策略或容量拒绝返回
`409`（`placement_denied`），非法账号返回 `400`。失败不会影响其他账号；成功的 resume
立即尝试重新获取租约（若租约已被其他节点持有则保持 standby）。

```bash
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/default/onebot/10001/resume
# 或
remilia resume --account default/onebot/10001 --idempotency-key "$(uuidgen)"
```

响应：

```json
{
  "account": {"tenant":"default","platform":"onebot","account":"10001"},
  "result": {"account":{"tenant":"default","platform":"onebot","account":"10001"},
             "phase":"running","owned":true,"epoch":8,"allowed":true,"resumed":true},
  "actor": "operator", "role": "operator", "request_id": "req-..."
}
```

### 4.2 节点级 drain-all

`POST /api/v1/accounts/drain-all` 对**本节点当前持有的全部账号**按 key 升序依次执行
既有 `Drain` 状态机（停 intake → 排空 dispatch/chat/spool/outbox → 立即释放 lease），
单个账号的失败/超时会在响应 `results`/`error` 中体现，不会回滚已成功账号，也不会影响
其他节点持有的账号。成功返回 `200`，超时返回 `408`，含失败返回 `500`；`runtime.ErrClosed`
返回 `409`。

```bash
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_OPERATOR" \
  -H "Idempotency-Key: $(uuidgen)" \
  http://127.0.0.1:8090/api/v1/accounts/drain-all

remilia drain-all --config config.v2.yaml --timeout 60s
```

`remilia drain` 也新增可选 `--idempotency-key`。滚动升级流程见 [DRAIN.md](./DRAIN.md)。

### 4.3 placement watch / rebalance / reload

可选配置（默认 `enabled: false`，不改变现有 Reconcile 行为）：

```yaml
placement:
  node_labels: { zone: edge-a }
  capacity: 4
  accounts:
    "default/onebot/10001":
      labels: { tier: hot }
  affinity:
    - match_account_labels: { tier: hot }
  anti_affinity:
    - tenants: [spam]
  watch:
    enabled: true
    dry_run: false          # true 只计划/观测，不执行 drain
    interval: 5s
    hysteresis: 3           # 连续违反策略样本阈值
    min_violation_duration: 0s
    cooldown: 5m            # 同一账号两次迁移动作最小间隔
    max_moves_per_cycle: 1  # 每轮最多 drain 账号数
```

watch/rebalance 语义：

- 只评估本节点 `owned && ready && 非 draining` 的账号；**永不移动 draining/unready 账号**；
- 违反 affinity/anti-affinity 或容量超额（按 key 降序选择超额账号）才形成违规；
- 必须连续达到 `hysteresis` 样本、满足 `min_violation_duration` 且通过 `cooldown` 才计划
  执行 `drain`；每轮最多 `max_moves_per_cycle` 个；策略/观察稳定后不会反复迁移；
- `dry_run`（配置或 `POST /api/v1/placement/rebalance` 的 query/JSON body `{"dry_run":bool}`）
  绝不执行 drain、不修改真实追踪器/冷却 last_move/指标/所有权/lease；query 与 body 同时
  指定时必须一致，冲突/未知字段/非法类型返回 400（#919）；连续 dry-run 评估（含 watch
  `dry_run: true` 循环）使用隔离预览追踪器累计样本，达到 `hysteresis` 与
  `min_violation_duration` 后返回 `planned` 动作并遵循已有真实冷却；真实评估清空预览
  追踪器，预览不会推进真实追踪器或提前触发真实动作；
- watch 订阅 lease 归属变化并在后端错误/通道关闭时继续周期性评估与重订阅，不阻塞
  Reconcile/核心运行时；默认关闭时 `Reconcile` 行为不变；
- 单轮评估与 dry-run 计划是确定性的（固定账号排序、固定原因优先级）。

placement 重载流程（配置校验后热应用策略，不自动迁移，按阈值收敛）：

1. 编辑配置中的 `placement.*`（或 `PUT /api/v1/config`，owner-only 持久化，见
   [WRITE_API.md](../02-user-guides/WRITE_API.md)），`POST /api/v1/config/reload` 接受
   配置并提示 `restart_required: ["placement"]`。
2. 调用 `POST /api/v1/placement/reload`（owner）把最新已接受配置的 placement 策略原子
   应用到运行中的 manager；失败不会替换旧策略。
3. 查看 `GET /api/v1/placement` 的 `policy`、`watch` 与逐账号 `allowed/reason/labels`。
4. 先 dry-run 对比计划：`curl -X POST .../api/v1/placement/rebalance`（默认
   `dry_run=true`）或读取 `remilia top --json` 的 `placement.watch`。
5. 显式执行：`POST /api/v1/placement/rebalance?dry_run=false` 或 JSON body
   `{"dry_run":false}`（operator，支持幂等/审计；两者同时指定需一致），或启用
   `placement.watch.enabled: true` 由 watch loop 在阈值/冷却后自动执行。
6. 确认 `GET /api/v1/accounts`、`GET /api/v1/spool`、`/metrics` 中所有权/epoch/drain 收敛。

## 5. 指标字段稳定性

既有 `remilia_v2_*` 指标名/label/语义保持不变；#430 追加低基数指标（label 仅
`node` 或 `node` + 固定枚举，不随账号/订阅增长）：

| 指标 | 类型 | 说明 |
|---|---|---|
| `remilia_v2_admin_sse_subscribers{node}` | gauge | 当前活动 SSE 订阅数 |
| `remilia_v2_admin_sse_events_published_total{node}` | counter | 发布到 SSE broker 的事件数 |
| `remilia_v2_admin_sse_events_dropped_total{node}` | counter | 慢 SSE 订阅者因有界缓冲丢弃的事件数 |
| `remilia_v2_placement_watch_enabled{node}` | gauge | watch 是否启用（1/0） |
| `remilia_v2_placement_watch_running{node}` | gauge | watch loop 是否运行（1/0） |
| `remilia_v2_placement_watch_evaluations_total{node}` | counter | 评估次数 |
| `remilia_v2_placement_watch_moves_total{node,result}` | counter | drain 动作结果（success/error） |
| `remilia_v2_placement_watch_move_errors_total{node}` | counter | drain 动作失败数 |
| `remilia_v2_placement_watch_backend_errors_total{node}` | counter | watch 后端重连/订阅错误数 |
| `remilia_v2_placement_watch_skipped_total{node,reason}` | counter | 跳过原因（draining/unready/cooldown/hysteresis） |

指标名与 JSON 字段同属公开契约：只增不改；删除/改名需要新版本并在 CHANGELOG/文档说明。
