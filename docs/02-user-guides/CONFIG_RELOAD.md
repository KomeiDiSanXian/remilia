# v2 配置热加载与日志配置

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #179/#440/#452/#554/#555）
>
> 本文说明 v2 的可热加载配置子集、配置监听器语义，以及 `logging.*` 的用法。
> v1 的 `config.NewWatcher` / `hotreload.Bridge` 不适用于 v2，见
> [v1 配置热更新](CONFIG_HOTRELOAD_QUICKREF.md)。

## 1. 快速开始

```yaml
logging:
  level: info               # debug | info | warn | error
  format: text              # text | json
  file: ""                  # 非空时同时写入文件
  add_source: false         # true 时附加 source=<file:line>

reload:
  enabled: true
  interval: 2s              # 最小 1s
```

启动后修改 `logging.level`（或 `format` / `file` / `add_source`），保存文件即可生效，
无需重启进程。`reload.enabled` 与 `reload.interval` 本身只在启动时读取。

`--check` 会按同一套规则校验配置：

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
# [remilia] config config.v2.yaml is valid (version=1 accounts=1 logging=info/text reload=true)
```

## 2. 日志配置

| 字段 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `logging.level` | `debug` / `info` / `warn` / `error` | `info` | 大小写不敏感 |
| `logging.format` | `text` / `json` | `text` | `json` 适合日志采集 |
| `logging.file` | 路径 | 空 | 非空时追加写入；目录自动创建（`0755`），文件权限 `0600` |
| `logging.add_source` | bool | `false` | 输出源码位置 `source=...` |

输出策略：

- **文件和终端同时输出**。配置 `logging.file` 后，slog 与标准库 `log` 都写
  `stderr` + 文件；前台运行、systemd `journalctl` 与集中采集都能看到完整日志。
- 文件以 `O_APPEND` 打开；进程重启不会清空历史日志。
- 标准库 `log`（启动告警、`[manager]`、`[outbox]` 等）和 `/logs` 插件读取的环形缓冲
  使用同一份 sink；slog 输出不进入环形缓冲（与旧行为一致）。

JSON 形状示例：

```json
{"time":"2026-12-13T10:00:00.000Z","level":"INFO","msg":"config: reloaded","path":"config.v2.yaml"}
```

## 3. 配置监听器语义

- **轮询，不引入新依赖**：按 `reload.interval` 读取配置文件，检测到变化后等待
  **300ms 静默窗口**（防抖）再应用；窗口内继续修改会重新计时。
- **先校验后应用**：解析、填充默认值、`validate()`、插件名校验与插件 `ConfigSchema` +
  `ValidateConfig` 深层校验全部通过后才应用；校验与启动/`--check` 完全一致（包括未知字段
  拒绝、枚举校验、账号重复、`plugins.*` manifest 与嵌套规则文档路径错误等）。
- **失败回滚**：解析或应用失败时保留上一份配置。即使 `logging.*` / `plugins.workflow`
  已应用，而随后的 egress/密钥轮换（`ApplyConfig`）失败，也会回滚 logging、workflow
  规则/定时器与已应用基线；`PUT /api/v1/config` 同时恢复原配置文件，被拒绝内容不会
  产生部分运行期副作用（#607）。若回滚本身失败，错误会同时报告原始失败与回滚失败。
  失败内容只记录一次；在文件再次变化前不会重复解析或刷日志。日志中不会输出配置内容
  （可能含 token/secret）。
- **相同内容忽略**：文件内容与上次成功应用（或上次被拒绝）的字节完全一致时不做事。
- **只应用可热加载子集**：监听器不会重启 runtime、重建账号、重连 transport，也不会
  丢弃事件；因此热加载期间 `/readyz` 保持不变。可热加载子集包括 `logging.*`、仅
  订阅密钥轮换的 `egress.*`、仅 `jobs[]` 变化的 `scheduler`，以及声明了
  `Descriptor.Reload` 的账号级插件配置（如 `plugins.workflow`、`plugins.jobs` 的
  `scheduler.jobs` 替换由内置 jobs 插件承载）。
- **插件事务与回滚**：变更的插件先按 `ConfigSchema`/`ValidateConfig` 校验，再经
  `AccountManager.ReloadPluginConfig` 遍历所有持有/待命账号原位重载；任一账号失败会
  对该插件及此前已应用插件按逆序恢复旧配置，旧实例继续服务。没有 `Descriptor.Reload`
  的插件不做 Teardown+Setup，只在 `restart_required_plugins` 中列出等待重启。
- **声明式 scheduler.jobs 热替换**：只有 `jobs[]` 变化时，`AccountManager.ReloadSchedulerJobs`
  把新定义交给内置 jobs 插件，由 `job.Manager.ReplaceDeclarative` 原子替换声明式作业
  （非声明式后台作业保留；重复定义幂等；非法表达式/时区在校验阶段拒绝；多账号部分失败
  回滚旧作业集合）。`timezone`/`jitter`/`missed_policy`/限额等其他 `scheduler.*` 字段
  仍要求重启。
- **重启专属字段变化**：配置仍会被接受（可热加载字段立即生效），同时在
  `/healthz` 的 `config_reload.restart_required` / `restart_required_plugins` 与
  `restart_diagnostics` 中列出变化段/插件及原因（不含密钥值），并打一条 warn。

## 4. 可热加载 vs 需要重启

| 配置段 | 是否热加载 | 说明 |
| --- | --- | --- |
| `version` | ⚠️ 重启 | 配置 schema 版本（当前固定为 1）；变更需重启 |
| `logging.level` | ✅ | 立即替换 handler 级别 |
| `logging.format` | ✅ | text ↔ json 立即切换 |
| `logging.file` | ✅ | 打开新文件成功后替换；失败则整份配置被拒绝 |
| `logging.add_source` | ✅ | 立即生效 |
| `reload.enabled` / `reload.interval` | ⚠️ 重启 | 启动时决定是否启动监听协程与轮询节奏 |
| `node.*` | ⚠️ 重启 | 节点标识参与 lease/owner 计算 |
| `accounts[]`（平台、凭据、监听地址、目录、reply_policy） | ⚠️ 重启 | runtime/transport 在启动时构造，运行中重建会打断事件流 |
| `ha.*`（含 lease/spool/outbox、cluster_leader） | ⚠️ 重启 | 租约与 spool 后端绑定进程生命周期 |
| `state.*` | ⚠️ 重启 | 状态后端在 runtime 构造时打开 |
| `media.*` | ⚠️ 重启 | 媒体缓存/对象存储后端在启动时构造 |
| `identity.*` | ⚠️ 重启 | 身份图开关与后端在启动时加载 |
| `dlq.*` / `i18n.*` | ⚠️ 重启 | 文件句柄/locale bundle 在启动时加载 |
| `admin.*` | ⚠️ 重启 | admin listener 与 token 在启动时绑定 |
| `observability.*`（tracing/pprof/coredump） | ⚠️ 重启 | tracing provider 必须在 runtime 启动前安装 |
| `placement.*`（含 `watch`） | ⚠️ 重启 | 放置策略在启动时构造；运行期变更需重启（显式策略重载见 `POST /api/v1/placement/reload`） |
| `tui.*` | ⚠️ 重启 | `remilia top` 默认参数在启动/CLI 读取 |
| `qos.*` | ⚠️ 重启 | 公平调度与配额在运行时构造时生效 |
| `replay.*` | ⚠️ 重启 | 仅 `remilia-replay` 启动时读取的确定性/虚拟时间/cassette 默认值 |
| `scheduler.jobs[]`（仅声明式作业列表变化） | ✅（#554） | 经 `AccountManager.ReloadSchedulerJobs` → builtin `jobs` 插件原子替换作业集合；失败保留旧作业，非法定义在校验阶段拒绝 |
| `scheduler.*`（`timezone`/`jitter`/`missed_policy`/`max_backfill`/`max_jobs`/`history_*`/`claim_retention`） | ⚠️ 重启 | 调度器/作业管理器构造期默认值与保留边界；变更即使同时含 `jobs[]` 也整体按 restart_required 处理，不热改 |
| `plugins.<name>`（声明 `Descriptor.Reload` 且为 account scope 的插件，如 `workflow`） | ✅（#554） | 按插件校验后跨所有账号原位重载；多插件/多账号失败按逆序回滚旧配置；未变更插件不受影响 |
| `plugins.<name>`（未声明 `Descriptor.Reload`、切换 `enabled` 开关，或 node/cluster scope 插件） | ⚠️ 重启 | 列入 `restart_required_plugins` 与逐插件诊断；不做 Teardown+Setup，旧实例继续服务；运行期单插件重载仍用 `/plugin reload <name>` |
| `plugins.trust` / `plugins.registry` | ⚠️ 重启 | 信任策略/注册表/外部插件管理配置在启动时装配 |
| `external_plugins[]` | ⚠️ 重启 | WASM 外部插件在启动时装配并校验签名/能力 |
| `egress.subscriptions[].secret` / `secret_previous` | ✅ | 密钥引用重新解析后原子替换 HTTP sink 签名密钥，不丢队列 |
| `egress` 其他字段 | ⚠️ 重启 | 队列/workers/URL/过滤等结构变更 |
| `secrets.*`（provider/加密配置） | ⚠️ 重启 | provider 配置、信封加密 keys/active_key_id/加密范围变更 |

密钥引用语法、provider、轮换与信封加密见 [密钥引用与信封加密](../04-operations/SECRETS.md)。
需要重启的变更在 `/healthz` 的 `config_reload.restart_diagnostics` 中给出可读原因。
`version`/`replay`/`scheduler` 等所有未列在可热加载子集中的顶层段都会进入
`changed_sections`（写 API）与 `restart_required`，不会静默当作已应用。

### 通用插件热加载与声明式 `scheduler.jobs`（#554）

插件配置按账号分发到 account scope 的 `plugin.Host`。为避免一次文件保存静默
Teardown+Setup 所有插件并丢失 matcher、定时器和 Bus 订阅：

- **按需 opt-in**：只有描述符声明 `Reload` 的账号级插件参与原地热加载；插件在失败时
  保留旧实例、旧配置与 state namespace。`plugins.workflow` 仍先完整校验并同步定时器，
  再原子替换不可变规则快照。其余插件（含 `enabled` 开关变化、`plugins.trust` /
  `plugins.registry`）不做隐式重建，而是进入 `restart_required_plugins`，由
  `restart_diagnostics` 逐插件给出 `plugins.<name>: configuration changed; plugin does
  not support in-place reload; restart required`（不含配置值/密钥）。
- **原子事务**：多插件变更按插件名排序应用；任一插件/账号失败时回滚该插件及之前已
  应用的插件（逆序调用旧配置），再拒绝整份配置，运行期保持上一份已接受配置。插件
  配置校验（`ValidatePluginNames` + `ConfigSchema`/`ValidateConfig`）在写入/应用前
  完成；热加载成功时 `applied_plugins` 列出应用插件、`applied_sections` 含
  `plugins`，失败时 `/healthz` 记录脱敏错误。
- **手动路径不变**：`/plugin reload <name>`（`pluginctrl`/admin API）仍可对任意插件
  执行受控重载（包括无 `Reload` 钩子的 Teardown+Setup 路径）。
- **声明式作业**：仅 `scheduler.jobs[]` 变化时走
  `AccountManager.ReloadSchedulerJobs` → `Host.ReloadSchedulerJobs` → builtin `jobs`
  `ReloadSchedulerConfig` → `job.Manager.ReplaceDeclarative`。作业先在解析/校验阶段
  验证 cron、时区、jitter、missed policy、重复名，再在所有账号原子替换；非声明式
  后台作业保留、相同定义重复应用为 no-op、移除的声明式作业清理持久化记录；失败
  （包括多账号部分失败或持久化失败）回滚旧作业集合与调度：持久记录按尝试前精确字节
  恢复、仅删除本次实际创建记录，回滚自身失败会同时报告原始错误与 `rollback incomplete`
  （#685）；#703 按条目追踪本次写入归属，standby 在 create-CAS 冲突/观测到的 leader 记录
  及 owner 写后又被外部更新的记录均逐字节保留并在冲突时显式报告，不会误删或覆盖外部
  记录；回滚不修改非声明式/未变更作业。修改其他 `scheduler.*` 字段仍按重启专属段
  报告，不会部分热改作业。

## 5. admin 与 readiness

`/readyz` 的判定只依赖账号 runtime（持有的账号 ready 且无 stale 依赖）。配置监听
不参与 readiness：

- 重载成功：`/readyz` 状态不变。
- 重载失败：`/readyz` 状态不变；失败原因写入 `/healthz`。

`/healthz` 新增 `config_reload` 字段（未配置 admin 时不暴露）：

```json
{
  "status": "ok",
  "node": "node-a",
  "config_reload": {
    "enabled": true,
    "last_attempt": "2026-12-13T10:00:00Z",
    "last_success": "2026-12-13T10:00:00Z",
    "applied_sections": ["logging", "plugins"],
    "applied_plugins": ["workflow"],
    "restart_required": ["accounts"],
    "restart_required_plugins": ["ai"],
    "restart_diagnostics": [
      "accounts: account/transport credentials or connector secrets changed; restart required (runtime transports are not hot-reloaded)",
      "plugins.ai: configuration changed; plugin does not support in-place reload; restart required"
    ],
    "error": ""
  }
}
```

- `enabled`：启动时是否开启监听。
- `last_attempt` / `last_success`：最近一次解析/应用尝试与最近一次成功时间（UTC）。
- `applied_sections` / `applied_plugins`：最近一次成功应用时通过热加载生效的段与插件
  （`logging`、仅密钥轮换的 `egress`、仅 `jobs[]` 变化的 `scheduler`、可重载插件）。
- `restart_required` / `restart_required_plugins`：最近一次成功应用时检测到的重启
  专属段/插件；编辑掉这些差异后清空，逐插件诊断同样不含密钥值。
- `error`：最近一次失败原因（含校验/应用/回滚错误，已脱敏）；下一次成功后清空。

读取错误（文件被删除、权限不足）同样只写 `error`，不会让节点退出就绪。

## 6. 通过 admin API 管理配置（#452/#555）

除直接编辑文件外，owner 可使用完整配置管理端点：

- `GET /api/v1/config`：返回脱敏配置快照、SHA-256 revision/ETag、secret-ref 元数据
  （path/provider/name/version/resolved，不含密钥值）与最近重载状态。
- `POST /api/v1/config/validate`：按与写入/`--check` 相同的 schema、插件 manifest 与
  `ConfigSchema` 校验候选 YAML，并返回脱敏 diff、`changed_sections`、
  `applied_sections`、`restart_required` 与 per-plugin 字段；不写盘、不触达运行期。
- `PUT /api/v1/config`：原子持久化（临时文件 + fsync + rename，上一份保存到
  `<config>.bak`）并走同一热加载事务；支持 `If-Match` 乐观并发 revision 与
  `Idempotency-Key`；校验、应用失败或取消都会回滚并保留旧配置。
- `POST /api/v1/config/rollback`：校验 `<config>.bak` 后原子恢复，回滚前的待恢复配置
  保存在 `<config>.bad` 供人工恢复/审计，成功后 `.bak` 与恢复目标一致，重复回滚幂等
  且不会换回坏配置；支持 `If-Match` 与幂等/审计。

写入、回滚、手动 `POST /api/v1/config/reload` 与轮询监听共用同一串行锁；并发写/回滚
按锁顺序执行，携带过期 `If-Match` 的请求返回 `409 revision_conflict`。响应、审计、
`/api/v1/logs` 与日志均不含密钥值。端点字段、状态码与备份策略详见
[v2 写 API 与 RBAC](WRITE_API.md)。

## 7. 运维建议

- 生产环境用 systemd/compose 托管时开启 `reload.enabled`，并保留 `logging.file`
  便于回溯；`interval` 建议 `2s`~`10s`。
- 修改配置前先 `--check`；监听器使用相同校验，但 `--check` 能给出更早的反馈。
- 调整账号/HA/插件配置后仍需滚动重启；`restart_required` 可用于确认差异清单。
- 失败重试：修好文件后保存即会重新解析，无需重启或手工清理状态。
- 通过 `PUT /api/v1/config` 写入时建议带 `Idempotency-Key`（并发/多客户端再加
  `If-Match: <revision>`）；响应、审计与日志不包含密钥原文，`<config>.bak` 与回滚生成
  的 `<config>.bad` 含旧配置，请按敏感文件保护。远程回滚优先用
  `POST /api/v1/config/rollback`，并确认 `/healthz` 的 `restart_required`。

## 8. 故障排查

| 现象 | 排查 |
| --- | --- |
| 改日志级别没反应 | `/healthz` 的 `config_reload.enabled` 是否为 true；`last_attempt` 是否更新 |
| `error` 一直存在 | 按错误信息修复文件；未知字段/枚举值会被拒绝 |
| `logging.file` 打不开 | 检查目录权限；应用失败时旧配置保持生效，服务不会中断 |
| 配置已保存但未生效 | 等待 `interval + 300ms`；确认保存的是 `--config` 指向的文件 |
| `/readyz` 503 | 与配置监听无关，检查账号租约、spool 与 stale 依赖 |

## 相关

- [v2 配置快速参考](CONFIGURATION_QUICKREF.md)
- [v2 管理 API](API_SERVER.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- [v1 配置热更新（历史）](CONFIG_HOTRELOAD_QUICKREF.md)
