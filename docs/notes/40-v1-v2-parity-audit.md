# v1 → v2 迁移目标与功能对齐审计（2026-12）

> **状态：当前 v2 功能对齐审计（2026-12）**。已修复 bug #194-#230；#181/#228/#247 仍开放；#231-#241 为后续能力。

> 审计对象：`master`（v2，module `github.com/KomeiDiSanXian/remilia/v2`）与
> `v1-archived`（tip `430789eb`）。结论以源码为准，不直接采信迁移文档。
> 性能部分见 [独立性能对照](../05-performance/V1_V2_PARITY_2026-12.md) 与
> [pprof 剖析报告](../05-performance/V1_V2_PPROF_2026-12.md)。

## 0. 结论

1. **运行时/HA 目标已达成并超过 v1**：WAL/Redis spool、lease/fencing、outbox/DLQ、
   AccountRuntime/ChatRunner、admin/metrics、HA 接管均已落地，并有 chaos/接管测试。
2. **“v1 真实 bot 可以整体迁移”的目标尚未完全达成**。v2 已覆盖常见账号的
   主流程，但仍有明确的功能缺口；是否可迁移取决于账号实际使用的插件/平台特性。
3. **可迁移包络（当前）**：
   - 平台：OneBot（含 forward/http_post）、Telegram、Milky、Satori、Discord、
     QQ 官方、企业微信、Terminal 的**常规消息收发**；
   - 核心：命令/别名/参数/flag/子命令/help、权限、持久化 state、FSM、scheduler、
     i18n、常见管理插件；
   - 不依赖 Dashboard/AI/WASM/消息历史检索/平台高级特性的账号。
4. **不建议迁移（继续留在 v1）**：
   - 依赖 AI/MCP/Knowledgebase 的账号；
   - 使用 Dashboard/Desktop/Android 管理的部署；
   - 依赖 messagelog 历史检索/附件、auditlog 结构化查询、ratelimitui、
     statistics、v1 自定义角色 Provider、ACL 用户白名单、moderation 警告记录、
     welcome/farewell 全局模板、cron/后台 job API、WASM 插件的账号；
   - 依赖配置热重载、tracing/pprof/coredump 的运维流程。
5. **性能**：修复命令索引、Context 复用、middleware 缓存、权限鉴权、
   正文解析后，CPU 热路径已无相对 v1 退化；`filestore` 写放大与 FSM 持久化
   成本是仅存的明确差异，前者已由新增 `state/sqlitestore` 缓解。

## 1. 达成情况总表

| 层 | v2 状态 | 判定 |
|---|---|---|
| 运行时/HA | spool/lease/outbox/DLQ/ChatRunner/admin/metrics/接管 | ✅ 达成并超过 v1 |
| 传输 | 8 平台常规消息；高级平台特性有缺口 | ✅ 主体达成，⚠️ 高级特性 |
| Engine/命令 | 定义/别名/参数/flag/子命令/help/priority/Block/per-matcher middleware/OnDenied/权限注入 | ✅ 主体对齐 |
| Matcher 语义 | 无 temp matcher、无按会话 DisableGroup/EnableGroup、无 keyword/mention 规则助手 | ⚠️ 部分缺口 |
| 权限 | 统一 Authorizer；owner/admin/trusted/自定义角色/等级/grants/群角色 | ⚠️ 无 provider；角色/等级模型已对齐 |
| State | memory/file/sqlite/redis + Scoped | ✅ 能力对齐；file 有写放大，已补 sqlite |
| FSM | 持久化会话、TTL、退出、路由 matcher | ✅ 基本对齐（无滑窗/owner 语义细微差异） |
| Scheduler/Job | Every/After + RunNow；无 cron/retry/chain/status | ⚠️ 部分缺口 |
| i18n | bundle + 用户 locale + /lang；无模板/热加载 | ⚠️ 部分缺口 |
| Plugin host | Factory/Manifest/Scope/Config/Logger/reload/disable/Leader | ✅ 主体达成；无 WASM/process 运行时 |
| 内置插件 | 24 个常用插件 | ⚠️ 常见子集；多个 v1 插件能力缩水 |
| 发布/部署 | GoReleaser/Docker/systemd/version/readyz/admin auth | ✅ 达成 |
| API/Dashboard | 只读 control API | ❌ 未迁移 |
| 可观测 | Prometheus Go/process + 日志缓冲 | ⚠️ 无 tracing/pprof/coredump |
| AI/MCP/KB | 全部缺失 | ❌ 明确后置 |
| 数据迁移 | permission/ACL（file/sqlite） | ⚠️ 仅部分；welcome/customcommands/scheduler 等未导入 |

## 2. 关键功能缺口与影响

优先级按“对真实账号迁移的阻塞程度”划分；P0 表示受影响账号不能直接切 v2。

### P0：受影响账号必须留在 v1 或先补能力

| 缺口 | v1 证据 | v2 现状 | 影响 |
|---|---|---|---|
| AI/MCP/Knowledgebase | `builtin/ai`（135 文件）、`builtin/mcp`、`builtin/knowledgebase` | 无 | AI 对话、工具调用、知识库、任务取消全部不可用 |
| Dashboard/Desktop/Android | `api/` 写入端点、`dashboard/`、`desktop/` | `control/control.go` 仅 GET accounts/leases/shards | 无 GUI 管理、无配置/插件/FSM/scheduler 写操作 |
| ACL 用户白名单 | `builtin/acl` 的 `ModeWhitelist`、`/acl mode` | `builtin/acl` 只有用户黑名单 + 会话 allow_chats；无用户白名单模式 | 白名单账号迁移后默认变为“放行”，属于安全回归 |
| 自定义角色 Provider | `core/permission` + `builtin/core/permission` 的 role/level/provider | `builtin/permission` 支持 owner/admin/trusted、自定义角色/等级与 `/perm role`；无 Provider | 依赖外部权限源的账号仍需改写；内置/自定义角色可由 importer 展开或写入 `roles:<user>` 并由 v2 定义接管 |
| 消息历史/附件检索 | `builtin/messagelog` 26 文件（SQLite、内存环、附件、出站、查询、保留、迁移） | `builtin/messagelog` 仅 JSONL + `/msglog tail` | 历史查询、附件、出站记录、统计/AI 上下文全部缺失 |
| 审计结构化查询 | `builtin/auditlog` SQLite + `Record` API + 查询 | `builtin/auditlog` JSONL + `/audit tail`，权限变更不写审计 | 合规/追责能力下降；v1 插件调用 `auditlog.Record` 需重写 |
| moderation 警告记录 | `/warn` 持久化 + `/warnings` + `/clean` | `/warn` 只回复，不记录；无 `/warnings` `/clean` | 警告无留痕、无法复查/批量清理 |

### 本轮已修复的迁移缺陷

- `remilia-import`：v1 ACL `mode=disabled` 时不再把名单导入为永久 deny；
  `superadmin` 展开为 `*`，`moderator` 展开为 v1 默认权限。自定义角色写入
  `roles:<user>`，可由 `-roles`/`-role-level` 映射；未定义或与 v2 内置名冲突
  时报告 `unmapped`，不再写可能提权的裸角色名授权。
  注意：v2 内置命令（moderation 等）目前要求 `admin`，导入的 moderator
  权限不会自动让它获得 v2 管理命令，需要按目标账号决定是否提升。
- `builtin/acl`：`/acl allow-chat` 现在会真正加入 allow 列表并持久化
  `allow:` key，而不是只删除 deny。
- `builtin/permission`：新增自定义角色/等级与 `/perm role`；`/perm grant|revoke`
  不能授予/撤销高于操作者账号级等级的权限，角色定义/分配同样受等级与
  `owner`/`*` 通配保护。
- `builtin/permission`：兼容 v1 importer 写入的 `resource:*` 与 `*:*` 通配，
  不再只识别 `prefix.*`。

### P1：常见能力缩水，建议按目标账号补齐

| 缺口 | v1 证据 | v2 现状 | 影响 |
|---|---|---|---|
| welcome farewell/global/per-group | `builtin/welcome` 支持 `/farewell`、global 默认、按群配置、`{user}` 显示名 | `builtin/welcome` 仅账号级 `/welcome on/off/status/set`；无 farewell/global；`{user}` 变成 @ | 退群欢迎、全局模板、按群覆盖缺失，模板语义变化 |
| moderation warnings/clean/ban | `/warn` 持久化 + `/warnings` + `/clean` + `kick --ban` | `/warn` 只回复；无 `/warnings` `/clean`；kick 不 ban | 警告无留痕，无法批量清理/封禁 |
| ACL 备注/统计/clear/模式 | `/acl mode/add/remove/list/clear/stats`，Entry.Remark | `/acl deny-user/allow-user/deny-chat/allow-chat/list`；用户白名单模式缺失 | 名单难维护，无统计；白名单账号见 P0 |
| admin/权限管理命令 | `/plugin info/unload`、`/perm role`、`/code gen/verify/list/revoke` | `/admin status/plugins/reload/disable/enable`、`/perm grant/revoke/list/whoami`、`/perm role list/define/delete/assign/revoke` | 验证码管理、插件详情/卸载缺失 |
| verifycode 语义 | 角色验证码 + `/code` + 首次 bootstrap 管理员 | 入群验证码（captcha） | 角色授权/引导流程不可用，需另建管理员 |
| customcommands/autoresponder | 变量 `{user}/{group}/{time}`、精确/前缀/正则模式、冷却、ID | 简化模板/匹配，缺少上述能力 | 现有自定义命令/自动回复行为会变 |
| ratelimitui | `/rl status/bans/stats/unban/reset` + 自适应限流 | 无插件；仅 `middleware.Cooldown` | 无按用户/命令限流、封禁与观测 |
| statistics | 基于 messagelog 的日/词/用户/会话统计 | 无；`stats` 仅日计数 | 运营报表缺失 |
| logviewer 检索 | `/logs search/user/action/stats/recent` | `/logs [n]` 仅 tail 内存日志 | 审计/排障能力下降 |
| scheduler Cron/Job | `builtin/scheduler` cron、`builtin/job` Once/Retry/Chain/Status | `scheduler` 仅 Every/After；`jobs` 仅 list/run | cron 任务、重试/链式后台任务需重写 |
| temp matcher / 会话级禁用 | `OnTemp`、`DisableGroup/EnableGroup` | 无；FSM/插件规则可模拟部分 | 多步交互、按群开关插件需改实现 |
| 命令定义类型化 | `command.Definition` 参数类型/默认值/校验/examples | `Args/Flags` 原始字符串；subcommands 仅帮助展示 | 复杂命令需自行解析/校验 |
| i18n 模板/热加载 | `text/template`、LRU、用户 locale、reload | `fmt` 风格、启动加载 | v1 locale 模板不能直接复用 |
| WASM/外部插件 | `plugin/wasm` 真实 wazero 运行时、`pluginstore` | Manifest 声明 wasm/process，Host 始终走 factory | WASM/外部插件用户不能迁移 |
| 插件配置 schema/事件总线 | 配置 schema、可选依赖、版本迁移、内部事件总线 | `Config map` 原始值、必需 Deps、无事件总线 | 配置错误无法提前发现，派生插件无内部事件 |
| 日志配置 | level/console/file/JSON 可配 | 硬编码 slog 文本到 stderr | 无法按 v1 方式落盘/结构化 |
| 配置热重载 | `config/watcher.go` + `/api/v1/config/reload` | 仅启动校验/`--check` | 改配置必须重启 |
| tracing/pprof/coredump | OTel、pprof server、coredump | 无 | 生产排障/性能分析能力下降 |
| 数据导入范围 | v1 SQLite/LevelDB 多种状态 | `remilia-import` 仅 permission/ACL | welcome/customcommands/autoresponder/scheduler/messagelog 需手工重建 |

### P2：平台高级特性/长尾插件

| 平台 | v1 有、v2 缺（真实迁移缺口） |
|---|---|
| OneBot | 合并转发发送/展开、引用附件回查、群文件/OCR |
| QQ 官方 | 更细管理 API（Markdown/ARK、素材库、频道表情已由 #183 补齐） |
| 企业微信 | 流式回复；`effect.Message` 无 stream 字段 |
| Milky | 群文件目录、合并转发、light_app/xml |
| Satori | 角色管理、proxy/meta 高级 API |

> Telegram 投票/Ephemeral、Discord Modal/语音/Threads 在 v1 中也没有完整实现
> （v1 只有能力声明/部分类型），因此它们是 v2 的通用限制，不应算作
> v1→v2 回归；`docs/notes/39` 在这一点上容易误导。

这些缺口只影响使用对应平台特性的账号；常规文本/图片/文件/引用/撤回/管理动作
已在 v2 覆盖。详见 [`39-v1-platform-parity.md`](39-v1-platform-parity.md) 与
`transport/*` 实现。

## 3. 需要特别说明的语义差异

1. **v2 `OnCommand` 不强制前缀**：`event.Command` 会去掉可选的 `/`，因此
   `OnCommand("ping")` 同时匹配 `/ping` 和 `ping`；v1 `OnCommand("/ping")`
   只匹配带前缀形式。V2 内置 `ping` 使用该 API。若要严格对齐 v1，需要
   engine 选项或改内置命令为 `OnDefinition`。
2. **命令前缀 `Definition.Prefix: "-"` 的文档/实现不一致**：
   `command.Definition` 注释称 `"-"` 表示无前缀，但 `command.Parse` 仍把
   `"-"` 当字面前缀。当前无内置使用；迁移自定义前缀命令时需注意。
3. **FSM TTL**：v2 每次 `Save` 都刷新 TTL（滑窗）；v1 默认按创建时间过期，
   仅 `RefreshOnActivity` 开启滑窗。长会话行为可能不同。
4. **权限导入**：v1 `{resource, action}` 写成 `resource:action` 与
   `resource:*`；v2 已兼容 `resource:*` 作为前缀通配（本次修复），但
   v1 自定义角色定义本身不会导入，`moderator` 等角色名不会自动变成 v2 等级。
5. **i18n 模板**：v1 `{{.name}}` 模板在 v2 `Bundle.T` 中不会渲染；需要
   `fmt` 风格或新增模板 API。
6. **插件兼容**：v1 插件无二进制/源码兼容层（既定决策），所有插件必须按
   v2 Factory/Manifest 重写。

## 4. 文档与代码不一致（需在发布前修正）

- `docs/02-user-guides/V2_MIGRATION.md` 曾写“支持角色/通配符/ACL 与持久化”；
  v2 实际没有 Role 对象/等级/provider，ACL 是用户黑名单 + 会话 allowlist。
  已改为更准确的描述，但角色模型差距仍需在发布说明中保留。
- `docs/06-plugins/wasm-plugin-development.md` 描述了 WASM 运行时，但 v2
  没有 `plugin/wasm` 实现；Manifest 只校验 `source=wasm/isolation=sandbox`，
  Host 始终执行 Go factory。文档应标注为“规划中”。
  （#186 已修复：v2 现提供 `plugin/wasm` wazero 沙箱与 `external_plugins`
  配置；`SourceProcess` 仍被明确拒绝。以 `docs/06-plugins/WASM_RUNTIME.md` 为准。）
- `docs/notes/37` §1–2 的“仅 reverse WS、无别名/Block、仅内存 state、
  未执行权限、无 i18n、无插件配置/reload”均为 2026 早期状态，已被当前代码
  推翻；阅读时应以 40/39 和代码为准。
- `docs/notes/39` 把 Telegram 投票/Ephemeral、Discord Modal/语音/Threads
  列为 v1→v2 缺口，但 v1 也没有完整实现；应改为“两代都缺”。
- `effect.Message` 已有 Markdown 与 QQ 专属 ARK 字段（#183），QQ
  Markdown/ARK 已补齐；企业微信流式回复仍缺 stream 字段，不是“适配器没写完”，
  而是出站模型本身缺能力。

## 5. 建议的补齐顺序

1. **先划迁移包络**：按账号列出平台、插件、权限模型、数据依赖；只把
   全部落在“已覆盖”清单内的账号切 v2，其余留 v1。
2. **P0（按账号）**：
   - 若使用 ACL 白名单：先补 v2 用户白名单模式，或明确改为“默认拒绝”的
     会话 allowlist，不能让迁移后默认放行；
   - 若使用自定义角色/等级：先补 v2 角色模型或提供角色→权限展开导入器；
   - 若依赖 messagelog/auditlog：先补查询/附件/审计写入或明确保留 v1；
   - 若使用 Dashboard：保留 v1 管理面，或接受 headless 运维。
3. **P1 快速收益**：
   - v1 命令别名兼容（`/customcommands`→`/cmd`、`/messagelog`→`/msglog` 等）；
   - welcome farewell、moderation warnings/clean、ACL 备注/统计；
   - config watcher + fsnotify 热重载；
   - i18n `text/template` 兼容层；
   - scheduler cron 表达式与 job retry/chain；
   - temp matcher / 会话级 group disable（或明确用 FSM 替代）。
4. **P2 平台长尾**：按真实账号使用率排期，不建议为“全平台完全对齐”一次性投入。
5. **不做事**：不实现 v1 插件二进制兼容；不复制 v1 sendqueue/pluginstore 的
   历史包袱；v2 outbox/state/FSM 已提供替代抽象。

## 6. 可迁移性判定（建议写入发布说明）

- **可直接试点**：OneBot/Telegram/Milky 单账号；命令、权限 owners/admins/trusted、
  常见 CRUD 插件、FSM、scheduler、sqlite/Redis state；不依赖 Dashboard/AI/
  历史检索/平台高级特性。
- **需先补能力**：使用 ACL 白名单、自定义角色、moderation warnings、
  welcome farewell、audit 查询、cron/后台 job、i18n 模板的账号。
- **继续 v1**：AI/MCP/KB、Dashboard/Desktop/Android、WASM/外部插件、
  强依赖 messagelog 历史/附件或平台高级特性的账号。
- **硬约束**：同一账号不得 v1/v2 双跑；v2 数据目录必须与 v1 `data/` 分离；
  v2 是 at-least-once，重复回复窗口需接受。

## 7. 验证与复现

- 功能：`go test -count=1 ./...` 全绿；`go vet ./...`、`go run ./tools/pluginlint ./builtin/... ./plugin` 通过。
- 性能：见 [`V1_V2_PARITY_2026-12.md`](../05-performance/V1_V2_PARITY_2026-12.md)，
  基准文件已随 v2 提交，v1 侧同名基准可在 `v1-archived` 工作树复跑。
- 切换演练：`scripts/cutover-drill.ps1` + `docs/02-user-guides/V2_CUTOVER_DRILL.md`；
  真实账号切换仍需操作人按清单记录证据。
