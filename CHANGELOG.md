# Changelog

> 版本线：Framework `v2.x.y`（Go module）；Distribution `remilia-v2.x.y`（binary + 内置插件，
> minor 对齐 framework、patch 独立）；插件版本见各自 `plugin.Manifest.Version`。详见 #243。

## Unreleased（remilia v2.0.0 / framework v2.0.0）

### 仓库布局

- v2 提升为仓库根模块 `github.com/KomeiDiSanXian/remilia/v2`；v1 冻结在 `v1-archived` 分支。
- 根目录只保留 v2 代码、文档与发布配置；CI/GoReleaser/Docker/Makefile 全部切到根模块。
- 发布使用两条 tag 线：framework `v2.x.y`、distribution `remilia-v2.x.y`；镜像恢复为 `ghcr.io/komeidisanxian/remilia`。

### 新增

**v2 核心功能层（MIG-2/3/4/5/6/8 第一批）**

- **命令系统**：`v2/command` 支持别名、引号参数、`--flag=value`/`--flag`、子命令、usage/summary/category/permissions；`engine.Matcher` 新增 `Definition`、`Block`、per-matcher middleware、权限拒绝回调和 `Engine.Commands()` 元数据。
- **权限执行**：`builtin/permission` 升级为真正的 `engine.Authorizer`，支持 owner/admin/trusted 配置、群角色映射、通配符/等级、`/perm grant|revoke|list|whoami` 命令，并通过 state.Store 持久化。
- **持久化状态**：新增 `state/filestore`（原子快照 + fsync）与 `state/redisstore`（HA 共享），`state.Scoped` 按账号隔离 namespace；配置新增 `state.backend` 与 `account.state_dir`，node 模式强制 Redis。
- **插件配置与日志**：`plugin.Manifest` 增加 Description；`plugin.Context` 暴露 `Config`、`Logger`、`FSM`、`Scheduler`；Host 支持 `plugins.<name>.enabled: false`，并拒绝依赖被禁用插件的插件。
- **FSM**：新增 `v2/fsm`，会话按 machine/chat/user 持久化，活动会话自动接管非命令输入，支持 `/cancel` 等退出命令与 TTL。
- **Scheduler**：新增 `v2/scheduler`，支持 `Every`/`After`、执行门槛、防重叠、优雅停止；账号 scheduler 只在拿到租约后启动。
- **内置插件**：新增 `/help`（分类、别名、权限、子命令详情）、`about`、`customcommands`、`autoresponder`、`welcome`、`keywordfilter`、`broadcast`、`antispam`、`remind`、`stats`、`acl`、`auditlog`、`moderation`、`verifycode`、`messagelog`、`subscription`、`jobs`、`lang`、`logviewer`、`admin`、`dice`、`pluginctrl`，以及权限管理命令。
- **Telegram**：支持 polling 与 webhook，message/edited/callback/成员事件，图片/语音/音频/视频/动画/贴纸/文件入站，发送/编辑/撤回/回应/禁言/踢人，reply_to 与本地 media multipart。
- **Discord / Satori / Milky**：Discord 支持 gateway 与 interactions（Ed25519 签名 + deferred），音频/视频附件与 @everyone；Satori 支持 WS 与 webhook，`<at type="all"/>`/emoji；Milky 支持音频/视频、文件上传与群消息回应。
- **QQ 官方**：支持 webhook 与 WebSocket gateway 两种入站；webhook 含 Ed25519 校验、op=13 回调验证，gateway 含 Hello/Identify/心跳/重连；出站支持 passive `msg_id`/`msg_seq`/`event_id`、令牌自动刷新、群/单聊/频道文本与撤回；本地大文件走 `upload_prepare` 分片上传（≤100MB）。
- **企业微信**：支持长连接（默认）与 webhook。长连接含订阅、30s 心跳、指数退避重连、被踢下线停止重连；`req_id` 回复授权；素材按 512KB 分片上传换 `media_id`；支持无事件上下文的主动推送。webhook 模式为 AES-256-CBC 验签/解密 + `response_url` 被动回复，不支持上传。
- **OneBot**：支持 notice/request（撤回、入群、退群、管理员变更、好友添加、poke、请求）、正向/反向 WS 与 `http_post`（HMAC-SHA1），新增 `delete_msg`、`at all`、`face`、record/video 出站与 receipt 合成。
- **限流错误**：`transport.RateLimitedError` 携带 `RetryAfter`，outbox 会按平台建议延迟重试。
- **i18n / middleware**：新增 locale bundle、用户 locale 持久化与 `middleware.Cooldown`。
- **OneBot `http_post`**：事件回调 + HMAC 签名、HTTP API 发送。
- **antispam / remind**：高频发言撤回提示、持久化一次性提醒（scheduler + Emitter）。
- **本地媒体**：`event.Segment.Extra["file_path"]` 约定；OneBot 直接使用文件路径，Telegram 以 multipart 发送图片/文件，Discord 以附件发送，QQ 官方走 `/files` 直传或分片上传 + `msg_type=7` 富媒体消息，企业微信长连接走分片上传 + `media_id`。避免把二进制写入 WAL/outbox。企业微信 webhook 模式不支持上传/媒体消息。
- **高级消息形态**：`effect.Message` 新增 `Buttons`、`Embeds`、`Ephemeral`；Discord 映射 Embeds/Buttons/Ephemeral followup，Telegram 映射内联键盘与 callback answer，QQ 映射内联键盘，Satori 映射 button/embed 元素，企业微信映射模板卡片；不支持按钮的平台做文本降级。
- **媒体与转发**：Telegram `ResolveMedia`（getFile 换链）；企业微信 `DownloadMedia`/`DecryptMedia`（aeskey 解密）；OneBot `forward` 入站段。
- **平台管理接口**：新增 GroupManager/AutoModerator/GroupInfoProvider/UserInfoProvider/SessionNotifier/MessageHistoryProvider/TypingNotifier；OneBot、Milky、Satori、Discord、QQ、Telegram、企业微信按能力实现；账号 Host 通过 `Services["platform"]` 注入适配器。
- **v1 数据导入**：新增 `remilia-import`，导入 v1 permission/ACL 的 SQLite 数据到 v2 file state（`user_roles`、`user_permissions`、ACL 黑名单）。
- **切换/回滚演练**：新增 `scripts/cutover-drill.ps1` 与 `V2_CUTOVER_DRILL.md`，覆盖 importer、v2 启动/`/ping`、异常退出重启、v1 数据只读隔离；2026-12-12 本地演练 PASS。
- **性能**：`engine.Process` 修复命令分发 O(N) 扫描（新增命令索引/有序归并）、单事件 Context 复用、middleware 链缓存、解析缓存懒分配与正文解析零分配；1000/4000 命令约 0.4–0.7µs，全命中 100 matcher 约 2.2µs。独立对照见 [`V1_V2_PARITY_2026-12.md`](docs/05-performance/V1_V2_PARITY_2026-12.md)。
- **性能（pprof 第二轮）**：matchCache 池化（Context 不池化）、候选列表缓存、懒索引与追加注册；1000 命令混合 ~500ns/1 alloc，4000 命令注册 80ms/70MB → 1.1ms/2.3MB；命令解析 `/ping` 19ns/0 alloc；OneBot 私聊 3.7µs/13 alloc、群图片 6.0µs/15 alloc；FSM Get 1.4µs → 190ns；回复 effect 970ns/14 alloc → 740ns/7 alloc；QQ 官方生产形状（`msg_elements`/ARK）解码 3.7–8.3µs，并修复 `<@openid>` 剥离与嵌套附件丢失。详见 [`V1_V2_PPROF_2026-12.md`](docs/05-performance/V1_V2_PPROF_2026-12.md)。
- **性能（pprof 第三轮）**：dedup/shard key 栈缓冲、索引 matcher 快路径；4000 命令 ~365ns，回复 effect ~700ns/5 alloc，OneBot 私聊 11 alloc。剩余成本主要是 Context 分配、fsync、JSON 与持久化，详见 [`V1_V2_PPROF_R3_2026-12.md`](docs/05-performance/V1_V2_PPROF_R3_2026-12.md)。
- **持久化状态**：新增 `state/sqlitestore` 与 `state.backend: sqlite`；每次 Put 单行更新，避免 `filestore` 整 namespace 重写。`remilia-import` 增加 `--state-backend sqlite`。
- **权限热路径**：`builtin/permission.Authorize` 改为锁内直接判定，取消每次鉴权的 map/slice/sort。
- **历史回放与影子执行（#231）**：新增只读历史 `spool.Historian`（WAL 按天归档 + Redis `XRANGE`）、`cmd/remilia-replay` dry-run CLI、机器可读回放报告与基线 diff（`--fail-on-diff` 退出码 3）。效果只进入内存 recorder，不发送、不写生产 outbox；`ha.spool.history_retention` 控制 WAL 归档保留窗口（默认 14 天）。用于切换前按账号回放验证（#171）与插件升级 diff；详见 [`docs/04-operations/REPLAY.md`](docs/04-operations/REPLAY.md)。
- **ACL 用户白名单（#165）**：用户名单支持 `disabled`/`blacklist`/`whitelist` 三种模式；新增 `/acl mode|clear|stats|remark`，模式、备注与名单持久化；`remilia-import` 映射 v1 三种 ACL 模式与 `note`，未知模式硬失败，重跑幂等。
- **权限角色与邀请码（#166/#173）**：新增 `Role{name,level,permissions}`、配置/状态加载、`/perm role define|delete|list|assign|revoke`、等级/通配符提权防护；`/perm code create|list|revoke|redeem` 单次角色邀请码（owner 级角色仅 owner 可签发）；`/plugin list|info|unload`，核心插件拒绝卸载；v2 无隐式 owner，需预先配置 `plugins.permission.owners`。
- **消息历史（#167/#175）**：`builtin/messagelog` 支持 JSONL/SQLite 双后端、`/msglog tail|query|stats [chat/user/event/kw/since/until/limit]`、附件元数据、按天保留期与后台回收；`words=1` 时按历史重建日/会话/用户/词频统计（ASCII 词 + CJK bigram）。
- **v1 messagelog 历史导入（#453）**：`remilia-import -types messagelog` 以只读/immutable 打开 v1 `messagelog.db`，把 `message_records` / `message_attachments`（旧库兼容 `attachment_records`）/ `message_mentions` 映射到 v2 JSONL 或 SQLite `messagelog`（`-msglog-db/-msglog-dir/-msglog-backend`）：保留 timestamp、chat/user/event ID、`platform_message_id→native_id`、kind、text、`direction`（v1 出站历史 → `out`）与附件元数据 type/url/mime/name/size/media_id；v1-only 的 request/reply 链、撤回/编辑墓碑、send_status/last_error/triggered_by、mentions 等逐项报告为 `unmappable v1 fields` 且不中止有效记录。缺 `event_id` 的旧行生成确定性 `v1-msg-*` ID；`--dry-run` 不打开/创建目标或 state；JSONL 按 UTC 日文件原子替换、SQLite 按事务批次提交，按 `event_id` 幂等，取消/失败不留下半批记录，中断后可幂等重跑；导入结果可由 `/msglog tail|query|stats` 查询并通过重启/保留清理测试（`builtin/messagelog.OpenImporter`/`ImportBatch` 为外部转换器提供同一套接口）。
- **审计日志（#168）**：新增 `plugin.AuditRecord`/`Context.Audit`/`Host.Audit`；`builtin/auditlog` 提供 SQLite/JSONL 后端、`/logs recent|search|user|action|stats|export`、保留期与导出；审计 permission/ACL/plugin/ratelimit 变更，`logviewer` 只保留裸 `/logs` 尾读。
- **警告与清屏（#169）**：`/warn` 持久化警告历史并支持 `/warnings [user]`；`/clean <n> [user]` 撤回最近消息；`kick --ban` 增加可移植 `Message.Ban`（Telegram 永久封禁、Discord ban，OneBot 等降级为踢出）。
- **欢迎/告别（#172）**：`/welcome|/farewell on|off|set|status` 与 `global` 子命令；配置默认 → 全局覆盖 → 本群覆盖的分层解析；`{user}` 渲染显示名、`{group}`/`{chat}` 渲染群名，不再自动 @。
- **自定义命令/自动回复（#174）**：稳定 ID、`{user}/{group}/{time}/{date}/{datetime}` 变量、exact/prefix/regex/contains 匹配、按规则冷却；导出 `MapLegacy` 映射 v1 规则并报告不可映射项。
- **限流与封禁（#175）**：新增 `builtin/ratelimit`（`/rl status|bans|unban|reset|limit|stats`），按用户/命令分钟窗口限流，违规计数自动封禁并持久化，重启后首条消息即生效。
- **调度与作业（#176）**：`scheduler` 支持 5 字段 cron（`*`/范围/步长/列表/Sunday=0/7）；新增 `job.Manager`（超时、指数退避重试、链式执行、取消、状态与有界历史）；`/job list|status|run|cancel|history`。
- **引擎（#177）**：`Matcher.Once()`/`TTL()` 一次性与限时路由；`Engine.DisableGroup/EnableGroup` 运行期启停分组；`command.Definition` 支持类型化参数（text/int/float/bool/duration/user、默认值、choices/pattern/min/max、示例）与 `Bind`；`/help` 渲染参数与示例。
- **i18n（#178）**：`Bundle.TData` 支持 `text/template`（`{{.name}}`、upper/lower/default），保留 fmt 风格 `T`；`Bundle.Reload` 原子重载，失败保留旧文案；`/lang reload`（admin）。
- **配置热重载与日志（#179）**：新增 `logging.level|format|file|add_source` 与轮询式 `reload.enabled|interval`（校验、去抖、失败回滚）；`/healthz` 暴露重载状态，`/readyz` 不受影响；`logging.*` 为热重载，其余字段重启生效。
- **插件宿主（#180）**：`Descriptor.ConfigSchema` 在 Setup 前校验未知键/类型/必填并填默认值；`Manifest.OptionalDeps` 与 `name@constraint` 版本约束；`plugin.Bus`（`Context.Bus`）发布 loaded/disabled/reloaded；`Descriptor.Reload` 原地热重载并保留实例/matcher/订阅；分发侧为每个 Host 注入独立总线。
- **OneBot 富媒体（#182）**：`effect.Message.Forward` 发送合并转发，`ForwardResolver` 展开；`onebot.enrich_quote` 可选回查引用图片/文件；群文件列表/上传/URL/删除与 `ocr_image`；新增 `Forward/QuoteEnrich/GroupFiles/OCR` 能力位。
- **Milky/Satori（#185）**：Milky 群文件/目录/移动/重命名、合并转发发送与展开；Satori 角色管理、ProxyFetch、Meta、InternalCall（`satori.platform`/`user_id` 原生头）；新增 `GroupFolders/GuildRoles/ProxyFetch/MetaAPI/InternalAPI` 能力位与 typed `ErrNotSupported`。
- **管理面预检（#232）**：新增 `remilia doctor [--json] [--online] [--account]`，十项检查（config/env、数据目录、state/lease/spool/outbox、admin 暴露规则、插件、平台凭据、时钟偏差），稳定 JSON 报告、失败退出码、密钥脱敏；`GET /api/v1/doctor`。
- **可观测性（#233）**：OTel OTLP 链路（spool→ingest→engine→emit→send），受保护 pprof（默认关闭、token/回环限制），可选 coredump dump；新增 `observability.*` 配置与运维文档。
- **发布双线（#245）**：拆分 framework `v2.x.y` 与 distribution `remilia-v2.x.y` 发布流水线，tag 守卫、distribution framework-tag preflight、nightly 版本、RC 不覆盖 `latest`、双版本注入 `--version`/`/health`/`/metrics`/启动日志。
- **插件供应链（#239）**：新增 `plugin.lock`（name/version/source/manifest+artifact sha256）、ed25519 签名与信任策略、密钥轮换/吊销、`cmd/plugin-sign`、`pluginlint -lockfile/-trust-config/-write-lock` 与 CI 漂移检查；`Registry.Verify` 作为外部代码加载前的验证闸门。
- **WASM 插件运行时（#186）**：新增 `plugin/wasm`（wazero 纯 Go 沙箱）：JSON ABI（`alloc`/`handle`/`remilia_host.host_log|host_now`）、内存页/调用超时/响应大小/导入白名单限制、每实例独立运行时与幂等关闭；`external_plugins` 配置接入分发版（`events` 默认 group/private/guild/interaction），Setup 时注册 engine matcher 并把 guest 效果提交到 `Context.Emit/EmitToTarget`（chat 固定为事件会话），guest error 进入 handler error/DLQ 且不影响后续事件；`plugins.trust` 在编译前通过 `Registry.Verify` 校验 manifest+artifact。`SourceProcess` 明确拒绝（`process runtime not implemented (use wasm)`），`pluginlint` 同步报错；文档改写为实际 ABI。
- **更新器（#242）**：新增 `builtin/updater` 与 `/update check|status|apply|rollback`：按 stable/rc/beta 频道检查 GitHub Releases、semver/降级策略；`checksums.txt` sha256 强制校验，可选 `gh attestation verify`；`<exe>.new` + `pending.json` 分阶段替换、平台重启脚本、boot grace 失败自动回滚、`last_good`/历史状态；drain/offline 守卫与审计。
- **QQ 富消息（#183）**：`effect.Message` 新增 `Markdown`/`ARK`/`ReactionRemove` 与统一文本降级；QQ 官方 Markdown/ARK 映射、超长/非法降级、频道表情回应、素材库上传/列表/删除；新增 `Markdown/ARK/Materials/ChannelReactions` 能力位。
- **出站流式回复（#184）**：`effect.Message.Stream{ID,Seq,Final}` 与 `Context.Stream/StreamTo`，分片采用累计快照语义；企业微信长连接映射 `msgtype=stream`（`stream.id`/`finish`），乱序缓冲、重复忽略、失败可重试、Final 不被中间失败阻塞；无流能力的平台自动降级为“仅 Final 全文”，新增 `Capabilities.Stream`。
- **适配器一致性套件（#240）**：新增 `transport/conformance` 离线套件（8 平台/12 模式），校验声明的动作与能力位是否有真实编码路径、管理接口与 typed `ErrNotSupported`、每模式解码 fixture 与被动回复往返；`cmd/transport-matrix` 生成 `docs/notes/44-capability-matrix.md`，CI 运行套件并在矩阵漂移时失败。
- **WASM 插件运行时（#186）**：`plugin/wasm`（wazero）实现 `alloc`/`handle` ABI、`host_log`/`host_now`、内存/超时/响应/模块大小限制、信任策略校验与 `external_plugins` 配置；`SourceProcess` 明确拒绝；Setup 注册事件 matcher 并把 guest 效果映射到 engine（Markdown/ARK/Forward/Stream/Buttons 等）；`pluginlint` 与文档更新。
- **账号 drain 与 placement（#236）**：`Runtime.Drain`/`Manager.Drain|DrainAll` 状态机（停摄入→排空 chats/spool/outbox→立即释放 lease，不等 TTL）、`remilia drain` CLI、admin drain endpoint、placement 标签/亲和/容量、drain/handover 指标；updater 通过 `ServiceDraining` 拒绝更新。
- **QoS 与配额（#241）**：Redis outbox 平滑加权轮询（有界饥饿）、按账号令牌桶/日配额（wait/reject + 503）、interactive/bulk 4:1 调度、队列年龄/限流指标、`qos` 配置与 #210 回归测试。
- **出站事件订阅（#237）**：`egress` 包，HMAC+timestamp 签名 webhook（密钥轮换）、订阅过滤、重试/退避/DLQ、有界队列与丢弃策略、`remilia-dlq -egress-*`、可选 Redis Stream 后端与指标；egress 故障不影响入口与发送。
- **媒体缓存（#238）**：`media` 内容寻址存储（sha256 分片）、LRU/TTL/大小限制/GC、可选 AES-GCM、上传缓存与 Satori/WeChat 端到端复用、`MediaHash` 引用、指标；WAL/outbox 不写媒体字节。
- **媒体对象存储后端（#432）**：`media.backend: object` 新增 S3-compatible（SigV4）共享对象存储后端，`put/get/delete/list/stat/health` 与 typed error（`ErrNotFound`/`ErrCorrupt`/`ErrBackendUnavailable`/`ErrBackendAuth`/`ErrBackendTimeout`/`ErrBackendProtocol`/`ErrTooLarge`），支持 `media.object_store` 的 endpoint/bucket/region/凭据（`${ENV}` 或 `*_file`）、HTTPS 守卫（仅回环或显式 `allow_insecure_http` 允许 HTTP）、超时/重试指数退避、size 限制与错误/日志脱敏；内容记录与元数据单对象原子提交（partial upload 不可见、损坏按 `ErrCorrupt` 隔离），上传映射/来源索引/access sidecar 共享，跨节点同 hash 幂等与重启回放；GC/LRU/TTL 使用 ETag 条件删除保护并发刷新，孤儿索引清理与有界计数；`--check` 静态校验不联网、doctor 新增 `media-backend`（离线校验配置、`--online` 只读 `HEAD bucket`），`/healthz` 与 `GET /api/v1/media`、Prometheus 指标新增后端错误/GC/上传缓存统计；config.example、配置快捷参考、doctor/API/媒体缓存运维文档与多节点迁移/GC/安全说明同步更新。
- **入站媒体下载/解密接口（#433）**：`transport.MediaDownloader` 可选接口与 `Capabilities.MediaDownload` 能力位，返回 hash/MIME/filename/size 元数据并支持有界/流式读取、大小/超时上限、context 取消、typed error 与错误脱敏；WeChat（URL+aeskey 解密，ws/webhook）、Telegram（`getFile` 下载，token 脱敏）、Satori（proxy 路由，Bearer 鉴权）实现，其余适配器返回 typed `ErrNotSupported`。`media.InboundDownloader` 将下载结果接入内容寻址缓存（来源键摘要命中、并发去重、完整性校验、失败/截断不留脏条目、重启复用、跨平台按 `MediaHash` 复用）；指标新增入站下载尝试/成功/失败/缓存命中/字节；一致性套件新增 `MediaFixtures` 与能力声明矩阵校验。
- **跨平台身份图（#234）**：opt-in `identity` 图（租户隔离、CAS、一次性 link code、`/link` 命令、admin bind/unlink/erase、审计），permission/moderation 共享 subject 角色与警告；默认关闭，不影响账号级行为。
- **交互与回调路由（#235）**：`interaction` token 持久化 + CAS 单次消费、`OnInteraction`/`AwaitChoice`、`builtin/interactions`、Discord/Telegram/QQ/Satori 按钮路径、transport ACK 先于业务处理、文本回退与重放/越权拒绝。
- **管理写 API（#187）**：RBAC（viewer/operator/owner）、plugin/FSM/job/drain/config reload 端点、`Idempotency-Key` 重放/冲突、审计 JSONL + `/api/v1/logs`、pprof owner 限制；文档记录 headless-first GUI 决策。
- **配置持久化写入 API（#452）**：owner-only `PUT /api/v1/config` 校验 schema/插件 manifest/ConfigSchema 后原子持久化完整 YAML 配置（同目录临时文件+fsync+rename，保留 `<config>.bak`，校验/应用失败或取消回滚，错误脱敏），通过现有热加载路径应用 `logging.*` 并返回 `applied_sections`/`restart_required` 与脱敏差异；复用 `Idempotency-Key`（记录跨重启重放/冲突）和 `config.write` 审计（响应/审计/fallback 日志不含密钥），与 `POST /api/v1/config/reload`/watcher 串行化；文档更新写 API/管理 API/迁移说明。
- **插件可观测性/健康/doctor/admin 路由扩展（#426）**：新增 `plugin.Context.Metrics/Health/DoctorChecks/AdminRoutes` 可选 nil-safe 注册器与共享 `plugin.ExtensionRegistry`：命名空间 Prometheus 指标（重复/冲突名拒绝、标签/基数/长度上限、配置密钥/标签值脱敏、采集超时与 panic 隔离）、结构化插件健康（`healthy`/`degraded`/`unhealthy`+原因）、带独立超时/panic 隔离/有界详情/密钥脱敏的 doctor 插件检查、以及 `/api/v1/plugins/<plugin>/...` 受显式 RBAC 角色保护的 admin 路由（拒绝空路径/通配符/保留前缀/nil handler，派发带角色复核、请求/响应体上限、超时、panic 恢复与脱敏）；Setup/Activate/Reload/Disable/Enable/Teardown 原子提交/回滚/清理，失败超时不会留下孤儿注册；`GET /api/v1/plugins/health`、`admin.plugin_health_affects_ready` 显式就绪开关、共享 registry 接线到 node/cluster/account Host、admin server 与 `GET /api/v1/doctor`；新增示例运维插件 `examples/plugins/opsstatus` 与单元/组件契约/集成/故障/竞态测试及中文文档。
- **WASM 能力沙箱与宿主 ABI（#424）**：`plugin.Manifest.Capabilities` / `external_plugins[].capabilities` 声明 `state/config/scheduler/audit/http/media/i18n` 能力，默认全部拒绝；未授予能力调用返回 typed `capability_denied`（`wasm.ErrCapabilityDenied`），写入 `wasm.capability.denied` 审计与 `wasm_events` 指标/日志。新增 7 个 JSON 宿主函数 `host_state`（账号+插件名前缀隔离、Get/Put/CAS/Delete/List、上下文取消/超时、CAS 冲突可观察）、`host_config`（读取经 `ConfigSchema`/Host 校验的配置）、`host_scheduler`（every/after/cancel/list，定时器触发 `op=timer`，reload/teardown/超时停止）、`host_audit`（结构化审计并脱敏）、`host_i18n`（T/TData）、`host_media`（媒体引用校验/元数据，不暴露字节）与受控 `host_http`（host/scheme/method/header allowlist、请求/响应大小与超时上限、secret 引用由宿主注入请求头且不泄漏到 guest 结果/日志/错误/审计、禁代理与重定向）。ABI 支持 `event/command/timer/proactive` 操作与 `effect.proactive` 跨会话效果，补齐并校验 ID/DedupKey/ShardKey/Ordinal/ReplyTo，拒绝冲突/畸形效果且不返回部分效果；`external_plugins[].limits` 暴露 `memory_limit_pages/call_timeout/response_size_max/max_module_bytes/max_concurrency`（YAML 校验/默认值/typed 限制错误，超时仅回收受影响实例）；node/cluster 外部插件通过 `Host.DispatchEvent`/`runtime.Config.EventDispatch` 显式路由，account scope 保持 #186 engine matcher 行为；`pluginlint` 支持 Manifest 能力字面量，中文文档、config.example 与变异验证证据同步更新。
- **声明式工作流规则引擎（#440）**：新增框架包 `workflow/` 与内置插件 `builtin/workflow`（`plugins.workflow`，`version: 1`）。严格路径化 schema 校验接入 `ConfigSchema` + 新增 `plugin.Descriptor.ValidateConfig` 钩子与 `--check`；支持 event/command/timer/connector 触发器（单事件 matcher 经正常 engine/middleware 路由，定时器经 scheduler + 虚拟时钟）、platform/chat/user/role/permission/state/time/rate/text/expression 条件、reply/send/command/fsm/ai/http/state/egress 动作；`exposed_commands` 显式暴露元数据 + Authorizer 检查防止 command 动作绕过权限；模板/表达式仅允许确定性白名单函数并受源码/输出/步数/时间限制，拒绝 `env/call/template/define` 等逃逸；HTTP 头 `secret://name` 仅在发送边界解析并在审计/日志/指标/报告中脱敏；逐规则超时、每事件动作预算、并发信号量、递归/循环护栏、`middleware.Dedup` + 原子 claim 防重复执行；动作失败不阻塞 engine、写有界死信诊断 + `workflow.rule/action/limit` 审计 + Prometheus `runs/failures/limits/actions/dead_letters` 指标；热重载原子校验/替换并在失败时保留旧规则与定时器（`Host.ReloadPluginConfig` 已接入 `AccountManager` 与 `cmd/remilia` 配置监听/写 API），停用/卸载取消在途动作与定时器并等待 goroutine 退出；`dry_run`/离线回放无副作用输出计划、状态差异与校验错误，`internal/replay.Report.Workflow` 附加确定性报告字段（未配置时省略）。新增 `docs/04-operations/WORKFLOW.md`、`config.example.yaml` 示例、跨模块/竞态/故障/回放测试与 #440 变异红/绿证据。
- **AI 路径（#188）**：`ai` 包（OpenAI 兼容/echo provider、工具授权、MCP HTTP、BM25 知识库）、`builtin/ai` `/ai` 命令、messagelog 历史上下文、流式回复、工具调用审计、v1 知识库导入与迁移门禁。
- **插件包管理器与注册表 CLI（#427）**：新增 `plugin/pkgmgr` 与 `remilia plugin install|update|rollback|remove|list|outdated|verify|recover`；注册表索引 schema 1（本地目录或 HTTPS，`token_env`/`ca_file` 私有源，全部凭据脱敏、可重试错误按 `Retry-After`/退避重试）；安装/更新校验 manifest/artifact/归档归档安全（路径穿越/符号链接/大小与条目上限）、lockfile 签名与 `plugins.trust`（未知/撤销 key 拒绝）后，经 `<state_dir>/transaction.json` journal 原子提交 artifact/manifest/`external_plugins`/`plugin.lock`/状态，失败或崩溃重启确定性回滚；semver 约束/通道（stable/rc/beta）、默认拒绝降级（需显式 `--allow-downgrade` 或配置）、同版本不同内容拒绝、同版本幂等 no-op、最近 3 个快照的 `rollback` 与移除回滚；`verify` 完全离线并写 `audit.jsonl`，`list`/`outdated` 报告已安装/配置/lockfile/注册表漂移，`--sbom` 输出 schema 1 组件清单；`remilia --check`/正常启动在加载前恢复事务并检测安装漂移，`remilia doctor` 新增只读 `plugin-installations` 健康检查（不执行 guest 代码）；`plugins.registry` 保留配置键与 `config.example.yaml`/文档同步，手工 `external_plugins` + `plugin-sign` + `pluginlint` 流程保持兼容。
- **混合知识库摄入与检索（#438）**：`ai.KnowledgeBase` 新增有界 text/Markdown/JSON 摄入（512 KiB 上限、格式扩展名与自动识别、无效 UTF-8 规范化、确定性分块/稳定 `chunk-*` ID 与块元数据、重复幂等、更新/取消/失败原子回滚不破坏旧文档与索引）；新增 `EmbeddingProvider` 接口、无嵌入（默认）/确定性 `FakeEmbeddingProvider`/OpenAI 兼容 `/embeddings` 提供方（模型/维度/有限值校验、超时、批大小上限、密钥脱敏、重定向策略）；新增 `VectorIndex` 接口与 `StateVectorIndex`（`idx:meta` 版本化元数据 + generation staging 原子重建、增量 Put/Delete、损坏/不兼容安全降级、持久化与 namespace 隔离）；`QueryWithOptions` 支持 BM25+向量加权混合检索、元数据过滤、确定性分数/ID 排序、向量不可用时自动回退关键词并记录 fallback 统计；提供 `Reindex`、`List`、`Chunks`、`Stats` 指标/健康快照，旧 `Upsert/Get/Delete/Count/Query/Import` 行为兼容且默认关键词结果不变；`builtin/ai` 新增 `kb.chunk/retrieval/embedding/index` 配置与 `/ai kb list|delete|reindex|import|stats`（admin 权限、`ai.kb` 审计、有界输出、原始 JSON 导入与显式 Markdown/JSON 格式支持、离线回放禁用 OpenAI 嵌入），`/ai status` 与 `plugin.StatsProvider`/`Host.PluginStats` 暴露文档/块/索引/回退/延迟指标；更新 `docs/04-operations/AI.md`、`config.example.yaml` 与内置插件清单。
- **备份、恢复与跨后端状态迁移（#428）**：新增 `remilia backup create|verify|restore` 与 `remilia state migrate`。归档为版本化流式分帧格式（magic `REMILIA-BACKUP-V1`、schema 1 manifest：组件分类/账号、来源后端与格式版本、工具版本、记录数/大小/sha256、加密元数据、默认排除项；逐帧校验和 + `end` 滚动 sha256），`verify` 检测损坏/截断/篡改/缺失组件/校验和不符/不兼容 manifest 版本并返回非零退出码与可操作错误；状态组件覆盖 state/FSM/scheduler/permission/ACL/plugin state，按原始账号作用域 namespace 分类并保留值/空值/Unicode/TTL，`cache`/`rebuildable` 状态与本地媒体缓存默认排除且只能通过 `--include-cache`/`--include-media` 以独立 manifest 条目显式包含；启用 `secrets.encryption` 且 `encrypt_backups` 时逐记录复用 #429 `secret/envelope`（scope `backup:<account>`/媒体 `backup:media`），manifest 只含算法/scope/key id，错误返回 wrong key/corrupt/unknown key/no key 类型且归档/日志/错误不含密钥材料或明文；`restore` 支持 `--dry-run`、默认只恢复空目标（非空拒绝，`--overwrite` 显式覆盖并写 `backup.restore.overwrite` 审计事件）、账号作用域校验、`filestore` staging+journal+rename / SQLite 单事务 / Redis `MULTI/EXEC` / 内存锁内替换的原子目标、媒体 staging+journal 原子恢复、提交后数量/校验和/TTL 语义核对与 `remilia doctor` 离线检查；`state migrate` 通过新增可选 `state.Exporter`/`state.Replacer` 接口在 memory/file/sqlite/Redis 全后端间复制全部 namespace，保留 Get/List/CAS/DeleteIf/TTL/空值/Unicode 语义，提交前后核对数量/校验和，幂等重跑返回 already-migrated、冲突（额外键/值不同/TTL 语义不同）fail-closed 报告且不泄漏值、畸形 Redis 键显式返回 unsupported key layout、支持 `--dry-run` 与 `--offline`/`--lease-protected` 租约保护；文件 journal 可在中断后由 `Open`/`RecoverDir` 自动回滚或清理，多账号恢复按账号原子；`remilia-import` 与 `remilia-replay` 行为保持不变；新增 `backup`、`state/migrate` 包、`internal/app.OpenStateStore` 后端覆盖入口、`docs/04-operations/BACKUP.md`、`config.example.yaml` 注释与变异红/绿证据。
- **MCP 客户端传输与生命周期（#437）**：`ai.MCPClient` 在兼容既有 Streamable HTTP 配置/工具名/权限串的前提下新增旧版 HTTP+SSE（`transport: sse`）与 stdio（`transport: stdio`，`command`/`args` 字面量直接执行不经 shell，`env` 显式附加、`env_allowlist` 父进程环境白名单默认最小集合、`cwd`、子进程随插件 teardown/reload/disable 终止并等待 goroutine 退出）；握手发送 `MCP-Protocol-Version`/跟踪 `Mcp-Session-Id`，`tools/list` 沿 `nextCursor` 分页（64 页/2048 工具上限，畸形/循环游标返回 `ErrMCPProtocol`/`ErrMCPLimit`），按远端名去重并由插件按 `<server>_<tool>` 确定性避让冲突（`_2`…），保持 `allow_tools`/`deny_tools`/`tools.allowed`/`tools.permissions` 与 `ai.tool.<server>.<tool>` 默认权限；`notifications/tools/list_changed`（HTTP GET SSE、POST SSE、旧版 SSE、stdio）触发原子工具替换（`ai.Registry.Replace`），刷新失败保留旧工具；新增有界指数退避重连（默认 3 次/100ms/2s，可配置或按服务器覆盖；401/403/协议/超时/取消不重试），瞬态故障/404 会话失效后重新初始化、重建连接并刷新定义，自动重连成功回调供插件异步刷新；单次请求超时默认 10s（`errors.Is(err, ai.ErrMCPTimeout)`）、4MB 响应/流上限、分页/输出上限、HTTP 非 2xx/JSON-RPC 错误映射为 `*ai.MCPError`（消息/Data 脱敏），HTTPS/回环与同源重定向策略、stdio stderr 有界采集与 headers/env/敏感 args/URL 查询参数在错误/日志/审计中统一脱敏；`builtin/ai` 并发发现服务器、单服务器失败只记录 WARN 不影响其他服务器/插件启动，并把每个服务器的客户端与刷新 worker 生命周期挂到插件 Host（实现 `io.Closer`，`/plugin reload|disable|stop` 均清理）；`config.example.yaml`、[AI 运维](docs/04-operations/AI.md) 与 #437 变异红/绿证据同步更新。
- **密钥 Provider 抽象与静态数据信封加密（#429）**：新增 `secret` 包：配置字符串支持 `secret:<provider>/<name>[@<version>]` 引用（env/file 内置 provider + Vault KV v2 HTTP provider + 可插拔 `Provider` 接口与 `secret/contract` 契约套件），`${ENV}` 展开保持兼容；未解析/畸形引用使 `--check`/启动/热加载失败且错误只含配置路径；解析值通过独立 `secret.Registry` 在日志（slog/std log/文件/环形缓冲）、错误链、admin 响应/审计、doctor JSON 与调试输出中统一脱敏（含小写归一化变体）。支持版本化引用轮换重叠（egress/connector webhook `secret_previous`、trust 多公钥、updater 新增可选 `api_token`），egress 订阅密钥热加载原子替换 HTTP sink 密钥不重启不丢事件，其余密钥/加密变更在 `/healthz` 返回 `restart_required` 与 `restart_diagnostics`。可选 `secrets.encryption` 提供 AES-256-GCM + key id + 作用域派生/认证信封加密：`state/encrypted` 包装保留 Store/TTLCAS/CondDelete 语义与历史明文兼容、支持 `MigrateNamespace`；`control.OpenEncryptedFileAuditLog`/`MigrateFileAuditLog` 逐行加密与幂等迁移；`secret/backup` 与 `app.CreateStateBackup`/`RestoreStateBackup` 保护备份记录并按账号作用域/密钥报类型化错误；`secret/envelope` 提供 AES-256-GCM 认证加密、key id 轮换、跨作用域隔离与 typed errors；`remilia doctor` 新增 `secrets` 检查（配置存在时）在线/离线校验 provider 连通性、缺失/过期密钥与加密 key 就绪且离线无网络副作用。新增 `config.example.yaml`、`docs/04-operations/SECRETS.md` 及各操作/插件文档更新与变异红/绿证据。
- **控制面只读 API、resume/drain-all、placement watch 与 `remilia top` TUI（#430）**：新增统一版本化（`schema_version: 1`）分页只读端点 `GET /api/v1/plugins`、`/jobs`、`/fsm`、`/spool`、`/dlq`、`/egress`、`/media/entries`、`/identity`、`/placement`（viewer 可读、稳定排序、`limit` 1–200 严格边界、绑定资源与过滤指纹的不透明 cursor、严格 400 错误、空集合返回 `[]`、自由文本/插件/配置密钥与 token 脱敏，不返回原始 DLQ body/媒体 URL/字节/FSM Data；既有端点保持不变）；新增受鉴权 SSE `GET /api/v1/events`（`types=control,log`、`tail=0..100`、有界订阅 16/缓冲 32 默认、慢订阅者丢弃计数不阻塞发布者/运行时、心跳、context/断开/Stop 立即退订、无 Flusher 返回 `sse_unsupported`、日志/控制事件统一脱敏）；新增 per-account `POST /api/v1/accounts/{t}/{p}/{a}/resume` 与节点级 `POST /api/v1/accounts/drain-all`（operator、RBAC、`Idempotency-Key`、审计；resume 校验未知账号/非法转换/放置容量拒绝且不影响其他账号，drain-all 按 key 依次执行），以及 `POST /api/v1/placement/rebalance`（默认 dry-run、operator、幂等/审计）与 owner-only `POST /api/v1/placement/reload`（从最新已接受配置重载 placement 策略）；可选 `placement.watch`（默认关闭保持 Reconcile 行为；租约归属 watch + 周期兜底、hysteresis/min_violation_duration/cooldown/max_moves_per_cycle 阈值、dry-run 完全无副作用、尊重 affinity/anti-affinity/capacity、永不移动 draining/unready、后端失败重连且不阻塞 Reconcile）；新增 `remilia top` 只读终端视图（账号 owned/ready/epoch、spool/outbox 深度与延迟、QoS、DLQ、drain/placement、错误计数，实时刷新可取消/中断，缺失可选端点优雅降级）、`remilia top --json` `schema_version: 1` 确定性快照（排序/无 ANSI/无本地时间/`unavailable` 列表）、`remilia resume`/`remilia drain-all` CLI 与 `--idempotency-key`（`remilia drain` 也支持）；配置新增可选 `placement.watch.*`、`tui.interval/width`、`admin.sse_*`（`--check` 校验、`configdiff` 识别重启段）；新增低基数指标 `remilia_v2_admin_sse_*` 与 `remilia_v2_placement_watch_*`；中文文档 [只读控制面、SSE 与 remilia top](docs/04-operations/TOP_TUI.md) 及 API/WRITE_API/DRAIN/config.example 更新，定义分页/JSON/指标字段稳定性与 drain-all/resume/placement reload 流程；全量确定性测试与变异红/绿证据见 `docs/v2/mutation-validation.md`。
- **持久化集群感知调度器与作业管理器（#431）**：`scheduler`/`job` 状态（定义/注册元数据、状态、last/next run、有界历史、取消/重启协调）写入账号作用域 `state.Store`（`scheduler`/`jobs` namespace，schema version=1，`internal/jsonx`）；损坏记录隔离并上报/指标，不 panic；历史/作业/claim 保留有界并清理。可配置 `missed_policy`（skip/run-once/bounded-backfill，fake clock 确定性，永不无界重放）与每触发点最多 2 次重复的 at-least-once claim 窗口。cluster-singleton 作业只在 lease owner/leader 执行，CAS claim + owner/epoch 提交 fencing 拒绝旧 owner 迟到结果，非 owner 不执行/不发效果；`runtime.LeaseFence` 由 `AccountManager` 租约/self-fence/drain 驱动，多实例 failover 测试覆盖接管与陈旧提交拒绝。cron 扩展：IANA 时区（`CRON_TZ=`/`TZ=`）、可选 6 段秒、`@daily` 等命名描述符、确定性 jitter；DST gap 跳过、fold 触发两次并有确定性测试；`scheduler.jobs` 配置路径校验使非法 schedule 在 `--check` 失败。新增 admin 只读任务 `list/status/history`（limit 上限 500/retention 摘要）与 Prometheus 指标（scheduled/runs/failures/retries/missed/leader skips/retention cleanup/corrupt/stale commits）；`config.example.yaml`、[持久化调度器与作业](docs/04-operations/SCHEDULER.md) 等中文文档同步。
- **WASM guest SDK、脚手架与本地测试 harness（#425）**：新增纯 Go guest SDK `plugin/wasm/sdk`（声明式 `Module`/`HostCall`/`Effect` 程序模型，确定性生成符合 v2 ABI 的 `.wasm`，只导出 `memory`/`alloc`/`handle`、只导入声明的 `remilia_host` 函数，无需 TinyGo/Rust/wat2wasm/网络）、`plugin/scaffold` 与 `remilia plugin new`（生成 manifest、config schema、Go 源码/测试、fixtures、plugin.yaml、remilia.yaml 与锁定 lockfile/sign/verify/pluginlint/--check 工作流的 README；支持 `--sdk`/自动本地 replace，离线可构建；重复生成幂等且 `--force` 不触碰无关文件）；新增公开 testkit `plugin/wasm/harness` 与 `remilia plugin test|dev|inspect`：`test` 在真实 wazero 沙箱并发执行 `fixtures/*.json`（断言 emitted effects、host calls、capability denials、严格 state 变更/错误），失败返回非零退出码与带路径的 diff，重复 fixture/schema/事件校验清晰报错；`dev` 支持源码/配置指纹变化自动重建并原子热重载、本地 scoped state/config、mock 平台适配器、效果/宿主调用捕获、虚拟确定性时钟（默认 `2026-01-01T00:00:00Z`，可推进）、种子化确定性 ID/事件、默认拒绝所有网络（`ErrNetworkDisabled`）；构建/加载/配置校验失败保留旧实例/旧配置/旧状态，关闭/取消时停止 watcher、关闭 guest、重试清理临时目录且无 goroutine 泄漏；`plugin/wasm` 新增 additive `Options.HostCallObserver`/`HostCall` 观察每次宿主函数调用，并将 ConfigSchema secret 值加入日志/错误/审计脱敏集合；`plugin.ConfigField` 扩展 `enum`、`pattern`/`regex`、`min`/`max`（数值/字符串 rune 长度/列表长度，闭区间）、`secret`/`type: secret`、`file_path`（可选 `must_exist`）、`required_if`/`when` 条件必填/条件校验，`--check`/Host/Registry 校验错误包含 `plugin: config "<name>": config key "<key>"` 路径并对 secret 显示 `[REDACTED]`，`app.CollectConfigSecrets` 收集 schema secret 值；`pluginlint` 支持扫描外部项目 `manifest.json` 并校验 lockfile/签名漂移；修复并行创建 wazero runtime 时 wazero v1.12 全局版本缓存懒初始化的数据竞争（串行化 runtime 创建窗口并新增 `TestConcurrentRuntimeCreationIsRaceFree` 回归测试）；`config.example.yaml`、WASM/插件开发/API/供应链文档、`docs/v2/plugin-development.md` 与 `docs/v2/mutation-validation.md` 变异红/绿证据同步更新。

- **账号级 Engine 控制 API（#713）**：新增 `Engine.MatcherStats`/`MatcherGroups`/`GlobalBlock`/`SetGlobalBlock` 只读/控制 API，`CommandInfo` 增加 `group` 元数据；control 新增账号级 `GET /api/v1/accounts/{tenant}/{platform}/{account}/engine/commands`、`/engine/matchers`、`/engine/matchers/groups` 与 `POST .../engine/matchers/groups/{name}/enable|disable`、`POST .../engine/matchers/global/enable|disable`（viewer 读 / operator 写，RBAC、幂等、审计、request ID、脱敏、分页与 category 过滤；未知账号 404、空 Engine 空结果；运行期本地状态重启重置），并补充 v1 engine 端点对照表（含 `/api/v1/version`、`/auth/verify`、`/logs` 语义调整、permission CRUD、bots/platform 重启等有意不迁移项）与 Admin 接线/单元与集成测试。
- **Context 类型扩展、字符串辅助与 Clone 隔离（#708）**：新增 `engine.Extensions` 类型键并发安全容器（`SetTyped`/`GetTyped`/`GetOrInitTyped`/`DeleteTyped`/`Get`/`Set`/`Delete`/`GetOrInit`/`Snapshot`/`Clear`，与字符串键 `Get`/`Set` 完全隔离、类型不匹配安全返回），`Context.Delete`/`All` 与 `GetString`/`MustGetString`/`GetInt`/`GetInt64`/`GetBool`/`GetFloat64` nil 安全辅助；新增 `Context.Clone`/`Cancel`（保留 deadline/事件/emitter/matcher 身份与扩展快照，脱离原取消链路、独立取消，明确浅拷贝可变值共享与 effect at-least-once 语义）和 `Context.SetStdContext`（并发安全替换/恢复中间件派生标准 context）；不增加纯字符串路径的事件分配，文档补充复制/并发/异步 emit 契约。
- **v1 过载控制与中间件热更新决策（#719）**：在 [V2 迁移手册](docs/02-user-guides/V2_MIGRATION.md) §6.2 记录 cost-class admission、Backpressure、AdaptiveRateLimiter、AdaptiveDegradation、`hotreload.Bridge` 的明确不移植决策（ADR D-12），逐项映射到 v2 `qos.*` 配额/队列/优先级、`over_quota`、outbox/DLQ、#710 超时/重试/熔断以及重启生效配置段，并给出 v1→v2 配置/中间件迁移示例、观测指标和边界（无隐式 CPU/内存自适应降级/丢弃）；同步更新 v1/v2 功能对齐审计的剩余限制表。

- **handler 弹性中间件（#710）**：`middleware` 新增 `NewTimeout`（协作式 deadline 注入/恢复，包装 `ErrTimeout`，低基数超时 hook）、`NewRetry`（总尝试次数/指数可取消退避/可重试谓词/`RetryAttempt`/低基数 hook，明确 effect 重复 at-least-once 语义）、`NewCircuitBreaker`（closed/open/half-open 状态机、阈值/ResetTimeout/HalfOpenMaxRequests/HalfOpenTimeout、typed `ErrCircuitOpen`、并发半开探测、`IsFailure`、可选 `CircuitStatePersister`/`StateCircuitPersister` 版本化账号隔离持久化与 fail-closed 损坏/未来版本校验、保存失败 hook、低基数 hooks panic 隔离）；全部无后台 goroutine、timer 在取消/返回时停止，测试使用 `testing/synctest`/fake clock 覆盖状态转换、并发、取消、持久化/重启/损坏/失败与 effect 记账。
- **增强能力取舍决策（#706/#707/#711/#715/#716/#717/#718/#720）**：在 v1/v2 功能对齐审计新增 §7 决策表并更新 [可观测性](docs/02-user-guides/OBSERVABILITY.md) §8：明确不向 v2 框架加入声明式回调 FSM、rule 级延迟副作用/正则元数据、OneBot/Milky 专用邀请/公告管理接口、通用健康检查树、内建 handler 遥测标签、适配器/出站在线 observer、pprof 自动采集/自适应采样与独立 Go 控制面 SDK；逐项记录与 v2 现有 FSM/workflow、中间件、平台接口、doctor/health/ready、Prometheus/OTel span、outbox/DLQ 与 REST/CLI 的替代映射和迁移边界，避免重复审计与扩大公共 API 兼容面。

### 插件开发体验（Plugin DX，#792）

- **类型化配置（#793）**：`plugin` 新增 additive `SchemaFor[T]`/`MustSchemaFor[T]`/`DecodeConfig[T]`：单一 Go `Config` 结构体（`yaml`/`json` + `plugin` 标签）派生 `ConfigSchema` 并以与 `ValidateConfig`/`Registry.ValidatePluginConfigs`/Host Setup/Reload 完全一致的规则校验、填充默认值、类型转换与 secret 脱敏；支持 `required`/`secret`/`file_path`/`must_exist`/`default`/`enum`/`pattern`/`min`/`max`/`required_if`/`when`，非法类型/标签/重复键/条件返回可操作错误；文档见 [类型化配置](docs/v2/plugin-config.md)。
- **类型化服务与实时依赖句柄（#794）**：新增 `plugin.RequireService[T]`（缺失/类型不匹配/typed nil/nil Context 错误含插件名、服务键、期望类型与排序可用键）、`OptionalService[T]`、`WatchDependency[T]`（返回 `*DependencyHandle[T]`，未声明依赖立即报错；`Current`/`MustCurrent` 通过 `ResolveDep` 跟随依赖 reload/disable/enable，`Stale` 与 `DepStale` 一致）以及 `Context.PluginName`（Setup/Activate/Deactivate/Teardown/Reload 始终等于 Manifest name）；快照与实时语义明确区分，文档见 [服务与依赖](docs/v2/plugin-services.md)。
- **Go 1.27 泛型方法（#817）**：`plugin` 类型化 DX API 新增方法形式：`(*plugin.Context).RequireService[T](name)`、`OptionalService[T](name)`、`WatchDependency[T](name)`、`DecodeConfig[T]()`（解码 `Context.Config`）与 `plugin.ServiceInstance.As[T]()`（安全提取 `ResolveDep` 实例，缺失/错误类型/typed nil 返回 `(zero,false)`）；`engine.Context` 新增 `GetAs[T](key)`/`MustGetAs[T](key)` 泛型方法，既有 `GetString`/`GetInt`/`GetInt64`/`GetBool`/`GetFloat64`/`MustGetString` 改为委托调用；既有包级 `RequireService`/`OptionalService`/`WatchDependency`/`DecodeConfig[T](raw)` 保留为等价兼容包装，内置插件、示例、脚手架模板与文档迁移到方法形式；扫描确认无自然 receiver 的泛型辅助（`SchemaFor`/`MustSchemaFor`、`transport.As`、分页/CLI 辅助）继续保留为函数。
- **生命周期资源作用域（#795）**：新增 `plugin.NewResources`/`Resources`（`Go` 注册的 worker 在 Setup 等待、`Start` 启动、`Stop` 取消并尊重 ctx deadline 等待退出且不泄漏 waiter goroutine、`Close` 按 LIFO 执行 closer/cleanup/cancel 并以 `errors.Join` 合并错误、幂等/并发安全/自定义 `ErrResourcesClosed`/`ErrResourcesActive`、`Running()` 观察）；与既有 Host `Setup→Activate→Deactivate→Teardown`/Reload 语义对齐，支持 Host 禁用与 Reload 失败保留旧资源，文档见 [资源作用域](docs/v2/plugin-resources.md)。
- **公共 Plugin Testing Kit（#796）**：新增不导入 `internal/`、无需平台/Redis/etcd 的 `plugin/plugintest`：`New(t, opts...)` 构造真实 Engine/Registry/Host/Bus + 内存 State + 确定性 primitive + 捕获 Outbox；支持 `Install`/`Register`、`WithConfig/WithService/WithState/WithAccount/WithPrimitives/WithLogger/WithScope/WithSetupTimeout`、`SendMessage/SendGroupMessage/SendPrivateMessage/Emit`、`Outbox` 文本/断言 diff、`PluginState` namespace 所有权映射、`Manifest`/`HasCapability`、生命周期/`ReloadConfig`/`Disable`/`Enable`/`Generation`/`DependencyStatus` 与依赖通知 fixture、幂等 Close 与 goroutine 泄漏检查；`examples/plugins/hello` 改用 plugintest，文档见 [插件测试指南](docs/v2/plugin-testing.md)；Native Capabilities 仅元数据与 WASM harness 强制拒绝的区别在文档与 API 中显式说明。
- **Native 插件脚手架与 Quick Start（#797）**：`remilia plugin new`/`init` 新增 `--type wasm|native`（默认 wasm 保持兼容，`init` 为 `new` 别名）；native 生成独立 Go module 项目（`go.mod`/本地 replace 与离线 `go.sum`/间接 require、`plugin.yaml` `type: native`、`config.go`、`plugin.go`、`handler.go`、`plugin_test.go`、`examples/config.yaml`、`docs/README.md`、`.gitignore`），只使用公共扩展 API，演示类型化配置、必选/可选依赖声明占位、Capability、`RegisterCommand`、`Resources` 生命周期、State、原位 Reload 与失败回滚、plugintest 单元/集成测试；模板测试离线 `GOWORK=off` 通过且 gofmt/pluginlint 干净，`pluginlint` 可静态校验 Go `plugin.Manifest`；新增 [v2 插件 Quick Start](docs/v2/plugin-quickstart.md)。
- **多事件命令注册辅助（#798）**：新增 `plugin.RegisterCommand`/`RegisterCommandWith`/`CommandOptions`：同一 `command.Definition` 一次注册到多个 `event.Kind`，立即校验 Context/Engine/PluginName/handler/Definition/空/重复 kind/同 Setup 重复 ID（失败不留下部分注册），生成稳定 ID `<plugin>/<command>/<kind>` 并随 Host 注册分组在 Reload/Disable/Enable 下清理/重建；`Rules`/`Block`/`OnDenied` 与手写 `Engine.OnDefinition` 链行为一致，复杂 matcher 仍直接使用完整 Engine API；文档见 [命令注册辅助](docs/v2/plugin-commands.md)。
- **`remilia plugin validate` 与结构化诊断（#799）**：新增 `plugin.DiagnoseDescriptor`/`DiagnoseConfig`/`Diagnostic`/`HasDiagnosticError`（Manifest id/api/scope/source/isolation/依赖存在性+scope+版本/能力/ConfigSchema、稳定顺序与可操作 suggestions、secret 脱敏、Native 对 WASM 能力边界强制提示）与 CLI `remilia plugin validate [dir] --json --trust-config --lockfile --artifact --no-tests`：WASM 校验 plugin.yaml/manifest/schema/config/fixtures/package 路径与信任策略（未配置 trust 显式 info 而非静默；lockfile/manifest+artifact 哈希/未签名/吊销/未知 key/无效签名）；Native 校验 plugin.yaml/go.mod/Go 源码/拒绝 `internal`/`cmd` 导入并运行 `GOWORK=off go test ./...`（签名要求 N/A）；`--json` 稳定结构化 `checks[]` 含 stage/reason/details/suggested action；文档见 [交付前校验](docs/v2/plugin-validation.md)。
- **多账号/多 Scope 插件 Runtime 集成门禁（#819）**：新增 `integration/plugin_scope_runtime_test.go` `TestPluginScopeRuntimeMultiAccountIsolationAndDispatch819`，用真实 `runtime.AccountManager`/`Runtime`、account-scope `plugin.Host`、真实 WAL spool、file outbox、SQLite state、确定性虚拟时钟 `scheduler` 与 `engine` 组合两个账号，并通过生产等价 dispatcher 分发到共享 node/cluster Host；覆盖 per-account 命令回复/State/Effect 隔离、account→node→cluster 依赖解析与 node Reload 后 typed handle 刷新、node/cluster 事件分发、required 依赖禁用拒绝、optional 依赖 Disable/Enable 通知与句柄状态、账号本地 Scheduler 虚拟时钟触发、多账号配置重载及失败回滚、并发事件 + reload/disable 后 State/Effect 一致性、Shutdown 后 WAL/dispatch goroutine 清理与同一 SQLite state 重启续存；文档在 [插件测试指南](docs/v2/plugin-testing.md) 与 [测试规范](docs/v2/testing.md) 明确 Level 1/2/3 边界与 v2 发布门禁证据。
- **Native 插件本地开发 Runner（#820）**：新增 `plugin/nativedev`（`NewSession`/`Session`、`ProcessEventSpec`/`Reload`/`StartWatcher`/`Close`、`LoadProject`/`LoadPluginConfig`、`RunMain`）与 `remilia plugin dev --type auto|wasm|native` Native 路径：自动识别 `plugin.yaml` `type: native`，生成临时独立 Go module Runner（不使用 Go 标准库 `plugin` 动态加载）并编译为子进程，以本地 mock 账号 `default/onebot/10001` 装载真实 `plugin.Registry`/`Host`/`engine.Engine` 与文件 State；支持 `--event`/stdin 事件、`--json` 结果、效果/State/日志/错误捕获（插件 stdout 重定向到 stderr，不污染 JSON 协议）；监视 Go 源码/`plugin.yaml`/`go.mod`/`go.sum`/配置（`examples/config.yaml` 的 `plugins.<name>` 片段、直接 map、`--config`、缺失配置），源码变化先构建候选再切换、配置变化热重启，构建/校验/候选启动失败保留旧 Runner 与配置；State 在会话内跨重启保留，新增 `--state-dir` 跨会话持久化；关闭/取消停止 watcher 与子进程并清理临时资源；WASM `plugin dev` 默认行为保持不变；Quick Start、开发/API/API 稳定性文档与 Native 脚手架 README 同步更新。
- **Plugin DX 文档与端到端验收（#800）**：更新 [插件开发指南](docs/v2/plugin-development.md)（开发者 API 分类、生命周期阶段契约、资源所有权、Reload/generation 语义、Native/WASM 能力与信任边界）与 [插件 API 参考](docs/v2/plugin-api.md)（类型化配置/服务/依赖/资源/命令/诊断/plugintest/validate），新增 [DX 审计与验收](docs/v2/plugin-dx-audit.md)；仓库新增独立 Go module 验收插件 `examples/plugins/dx-acceptance`（own `go.mod`、无 `internal/`/`cmd/` 导入，声明必选依赖 `storage` 与可选 `metrics` 缺失容忍、Capability、类型化 Config、`RegisterCommand` 消息回复、State、`Resources`、plugintest 单元/集成测试、Distribution 公共 API 嵌入与成功/失败 Reload）以及根测试 `TestPluginDXAcceptanceIndependentModule800` 在 `GOWORK=off` + 本地 replace 下执行独立 `go test ./...` 与 `remilia plugin validate`；mkdocs 导航/文档索引/API 稳定性清单同步。

### 修复

- **v2 审计修复（#194–#230）**：修复 QQ/Milky/OneBot/Satori/Discord/Telegram/企业微信事件解析与去重、WAL/outbox 持久化与回收、FSM 缓存一致性、engine Context/索引匹配、权限作用域、ACL、插件 reload、DLQ 启动等问题，并补齐回归测试。
- **v2 第二轮审计修复（#181、#228、#247、#256–#285）**：修复 `chat-admin` 跨会话写全局配置、`/stats` 跨会话泄露、importer 权限扩展/ACL 白名单/重跑、权限并发持久化、WAL 回收空洞、Runtime 排空丢失回复、fileoutbox/Redis Stream 关闭与保留、source 健康、QQ/Milky/Satori mention 与票据、Discord 交互、FSM 代数 CAS、state 后端一致性、Makefile/控制面等问题；补齐对应回归测试与性能/迁移文档。
- **v2 第三轮审计修复（#305–#308、#314）**：Redis spool 继承 lease 凭据、插件必需依赖闭包在 enable/reload 时校验、denied 路径遵守 `Block()`、同 scope 依赖重载后刷新引用、antispam/keywordfilter 改为条件 `Block()`；`TestRuntimeTracePropagation` 的时序抖动仍由 #333 跟踪。
- **权限模型**：群主/群管理员不再获得账号级 `admin`，仅禁言/踢人等真正会话内命令使用 `chat-admin`；welcome/verifycode/keywordfilter/antispam/customcommands/autoresponder 等账号级状态命令保持 `admin`，直到按会话存储落地（#259）。账号级命令仍需配置的 owner/admin 或显式授权。
- **入站端点安全加固（#902）**：OneBot 反向 WS 移除 `CheckOrigin: true` 默认，跨源浏览器握手默认拒绝（无 `Origin` 的 OneBot 客户端、同源与 `onebot.allowed_origins` 白名单放行，token 鉴权不绕过 Origin 检查）；OneBot/Telegram/Satori/QQ/WeChat/Discord/connector webhook 等入站 HTTP 服务器统一设置 `ReadHeaderTimeout`/`ReadTimeout`/`IdleTimeout`、`MaxHeaderBytes` 与请求体读取截止时间/大小上限（超限 `413`、读超时 `408`），Webhook 在读取 body 前预检时间戳/签名头/`Content-Length`；QQ 入站媒体仅向可信官方/白名单 HTTPS 主机（`qq.trusted_media_hosts` 可扩展，回环 HTTP 仅用于本地测试）携带 `QQBot` token，任意 `Segment.URL` 与合并转发 URL 不再泄露凭据并返回 `ErrMediaInvalid`。
- `golang.org/x/net` 升级到 v0.64.0，Go 工具链固定 1.27.5，修复 govulncheck 报告的 7 个标准库漏洞。

### CI 与发布质量门禁（#405）

- **PR / Windows 门禁**：CI 保留 Linux Redis/etcd services 下全量 `go test -count=1 -race -shuffle=on -p 4` 与覆盖率上传；PR 的 `gofmt`/`go fix` 漂移改为硬失败（push 仍自动创建 `auto/fmt-fix` PR）；Windows job 增加 `-race -shuffle=on -p 4` 全量测试、pluginlint、transport conformance 与失败日志 artifact，并明确 Windows 无 service containers 的 Redis/etcd 矩阵例外（由 Linux `--require-services` 校验实际执行）。
- **覆盖率与服务测试证据**：新增 `scripts/run-go-test.mjs`、`scripts/check-test-quality.mjs`，CI 校验 coverage profile 有效、结果无失败/无法解析事件，且在配置 Redis/etcd services 时阻塞被跳过的服务测试并输出高风险模块分区行覆盖率参考（advisory）；`codecov.yml` 将 project 设为 informational 趋势，patch 保持非 informational 受控门禁；不设全仓库 80%/90% 硬阈值。
- **Nightly 测试**：新增独立 `.github/workflows/nightly-tests.yml`（与 `nightly.yml` snapshot 构建分离），运行全量 race/shuffle suite、chaos/fault 与 #333/#343 重复确定性测试、fuzz smoke（无目标时显式 `no-targets`）与 benchmarks，并生成 `nightly-summary.json`；suite/fault/fuzz/benchmark/summary artifacts 保留 90 天用于趋势与失败频率。
- **Release verification 与证据**：`release-framework.yml`/`release-distribution.yml` 发布前通过 `scripts/check-release-ci.mjs` 校验 tagged commit 的成功 push CI run 与全部必需 job（dry-run 对合成 tag 软校验并记录 `ci_verified=false`），并调用 `release-verify.yml` 执行完整 Release 验证清单（全量 race/coverage、平台构建、State 后端契约、Transport Conformance、恢复/迁移、关键 E2E、高风险模块、benchmark 基线与回滚测试），生成/校验并上传 `release-evidence-<tag>`，将 CI/verification/证据链接追加到 CHANGELOG 派生 Release notes 与 runbook；保持既有 tag guard、framework/distribution 拆分、RC 不更新 `latest` 与 dry-run 行为。
- **文档与脚本测试**：更新 `docs/v2/testing.md`、`docs/v2/acceptance.md`、`docs/04-operations/RELEASE_RUNBOOK.md`、`docs/STYLE_GUIDE.md`；新增 release/nightly/quality/workflow Node 测试并接入 CI release-config job；自动化仅检查流程/证据完整性，不判断测试断言正确性。

### 测试有效性：变异与故障注入验证（#406）

- **变异目录与周期**：新增 [`docs/v2/mutation-validation.md`](docs/v2/mutation-validation.md)，覆盖 State/持久化、Spool/Outbox、Lease/Runtime/HA、Egress、Plugin trust/signing、Transport/Adapter、AI/MCP/KB、Identity/Interaction、JSON/CLI/插件等高危模块的变异点、应失败测试/命令、历史红/绿证据与已知 Exception；明确每次 Release 前复核、每季度/重大状态机变更后全量复核，结果记录在 Release/Issue/Milestone 证据中。
- **初始验证证据**：汇总 #394/#395/#396/#397/#398/#400/#403/#449/#457/#460/#470/#471/#473/#477/#479 合并前的变异红/绿记录（含 OneBot 重连假信心测试修正、CAS/TTL/去重/提交持久化/epoch fencing/授权与密钥脱敏/回滚等），确认已执行目录中无未处理存活变异；`Exception` 覆盖真实平台/全量 Redis 数据丢失等设计边界，不以跳过或正则脚本判断测试正确性。
- **文档链接**：`docs/v2/testing.md`、`docs/v2/acceptance.md`、`docs/04-operations/RELEASE_RUNBOOK.md`、`docs/README.md` 与 `mkdocs.yml` 导航同步引用变异规范。

### 已知限制与残留缺口（Known limitations / residual gaps）

- **文档验收**：v2 文档站点通过 `mkdocs build --strict`；v1 页面已加历史 banner 并移入「v1 历史文档」导航分组；当前页面统一标注状态/版本/最后验证日期。文档跟踪 issue #248–#254 待验收复核与 #253 签核记录（签核需在 `remilia-v2.0.0` tag 之前完成）。
- **部署示例**：#258 的 compose/systemd/config.example 修复已合并（#420）；部署示例不再作为残留文档缺口。
- **真实切换证据**：本地进程级切换演练 PASS；真实平台账号/HA 切换证据尚未记录（#171）。
- **v1 数据迁移**：permission/ACL/welcome/customcommands/autoresponder、v1 messagelog 历史（#453）与 AI 知识库 JSON 导入已支持；v1 messagelog 的 request/reply 链、撤回/编辑墓碑、出站发送状态与 mentions 不进入 v2 record schema（导入报告显式列出），在线出站捕获仍不在 #167 范围内。
- **配置管理与 GUI**：admin 已提供只读视图 + RBAC 写 API（插件/FSM/job/drain、owner-only config reload 与 `PUT /api/v1/config` 持久化配置写入 #452、幂等、审计、`/api/v1/logs`）；Dashboard/Desktop/Android GUI 不交付（headless-first 决策，见 `docs/02-user-guides/WRITE_API.md`；原始需求 #187）。
- **AI**：v2 提供 OpenAI/Anthropic/echo 兼容 provider、工具权限、MCP Streamable HTTP/旧版 SSE/stdio（分页、`tools/list_changed` 原子刷新、有界重连与 stdio 子进程生命周期）、关键词/混合知识库（#438：分块、嵌入、in-state 向量索引与 `/ai kb` 管理）、opt-in 历史与流式；托管向量数据库、Web 爬取/文件上传 UI 与部分 `/ai` 子命令尚未移植（#188 已交付最小路径，#436/#438/#437 已补齐 Provider/MCP 能力；缺口见 `docs/04-operations/AI.md`）。
- **插件运行时**：WASM 已实现（`plugin/wasm` + `plugin/trust`）；process 运行时未实现，`SourceProcess` 被 Manifest 校验拒绝。
- **平台能力**：Telegram 投票/Ephemeral、Discord Modal/语音/Threads 为两代都缺；QQ 频道仅支持图片 URL，频道本地图片/文件返回 `ErrNotSupported`。
- **发布**：framework/distribution/nightly 发布流水线与 runbook 已就绪；当前尚无 `remilia-v2.0.0` tag；验收跟踪见 #243。

## V1.83.1 (2026-11-19)

### 🐛 修复

**`builtin/ai`：`context_channel: auto` 在 DeepSeek 上每轮请求都被 400/422 拒绝**

两条报错指向同一处设计的两个侧面：

- `400 Invalid 'messages[1].content': unknown platform 'qq'` —— 环境事实按
  某厂商私有的 `latest_reminder` 角色投递时，把内部平台标识原样塞进了
  `platform` 字段；
- `422 messages[1].role: unknown variant 'env_context'`（v1.81.0）—— 会话历史
  里的存储角色被漏过了编码，直接发给端点。

根因不是某个字段写错，而是**把厂商私有协议写进了框架**：`latest_reminder` 的
五个字段取值由该厂商单方面定义（`platform` 只允许 `App`/`Web`、`weekday` 必须
用 `language` 对应语言书写……），而用户部署的模型是未知的。按 `base_url`
识别厂商再发私有角色，等于内置一张必然腐化的名单。本轮改为**只用两家公开协议
里存在的形状**，并把能力判定交给探测：

- **形状只看 `provider`，不看模型名或域名**（`protocol.NativeContextCandidates`）：
  OpenAI 兼容 → `developer`（被拒后试数组内 `system`）→ 折进 user 文本；
  Anthropic 兼容 → 数组内 `system` → 折进 user 文本。删除
  `RoleLatestReminder` 与 `DetectNativeContext` 的域名识别表。
- **探测降级按"端点 + 形状"记忆**：400/422 且错误体指向该形状时只淘汰这一种
  形状，下一次请求自动落到下一个候选；同一端点上的其它形状、以及其它端点都
  不受影响。
- **开关同时作用于写入与编码两侧**（`envChannelShape`）：此前关闭
  `context_channel` 后，历史里已存在的 `RoleEnvContext` 仍会被编成原生角色发出
  ——"不填 `context_channel` 也照报"正是这条路径。现在关闭时形状为 `None`，
  旧记录折回 user 文本。
- **`include_runtime_context=false` 不再被绕过**：它是"完全不注入"的隐私开关，
  现在连折回 user 文本都不做（`runtime.DropEnvContext`）。
- **思考型端点的历史推理回传**：部分端点在思考模式 + 携带 `tools` 时要求历史
  里每个 `assistant(tool_calls)` 带回它当初的推理，缺了直接 400
  （`The reasoning_content in the thinking mode must be passed back to the API.`）。
  新增 provider 中立的 `Message.Reasoning` / `ChatResponse.Reasoning` /
  `StreamEvent.Reasoning`：OpenAI 适配器只在**确实产出过推理**时才写回
  `reasoning_content`（不产出推理的端点完全不受影响），工具轮次把推理存进历史；
  旧版本落库的轮次探测到该错误后补发空串并重试一次。

行为变化：`context_channel: auto` 在 DeepSeek 上不再投递 `latest_reminder`，而是
用 OpenAI 官方的 `developer` 角色承载同样的 `<environment>` 正文（实测模型对
日期/星期的理解一致）。这样做牺牲了该端点私有角色的一点提示效果，换来的是
"任何 OpenAI/Anthropic 兼容端点都不会因为框架发私有字段而整轮 400"。

回归用例：`protocol/capability_test.go`（候选顺序、逐级降级、推理回传判据与
记忆）、`protocol/provider_test.go`（reasoning 的三种线上形状）、
`runtime/envcontext_test.go`（两种形状的放置与编码失败折回）、
`envcontext_channel_test.go`（关闭后不得再发原生角色、全部形状被拒后折进
user、隐私开关、推理回传探测）。

## v1.83.0 (2026-11-19)

### ✨ 新特性

**`platform/wechat`：企业微信智能机器人适配器（从占位骨架到可用实现）**

此前 `platform/wechat` 只是一个 `Start()` 直接返回 "not yet implemented" 的骨架，
配置里的 `wechat: {}` 也是空结构体。本次把它做成可用的平台适配器，覆盖企业微信
侧唯一能当"聊天机器人"用的形态——**智能机器人（AI Bot）**：

- **两种接入方式**，共用同一份配置、只换传输层：
  - `mode: ws`（默认）：连 `wss://openws.work.weixin.qq.com`，先 `aibot_subscribe`
    再收帧；30s 心跳、断线指数退避重连。无需公网地址、无需处理加解密。
  - `mode: webhook`：企业微信把**加密 JSON 回调** POST 到本端，`GET` 用于
    一次性 URL 验证（明文原样返回），`POST` 立刻 200 后异步处理（官方 5 秒超时
    会重投三次）。回复走回调里的 `response_url`（一次性、1 小时有效）。
- **回调加解密**（`wxcrypt.go`）：完整实现企业微信的 `sha1(sort(token,timestamp,
  nonce,encrypt))` 验签、`AES-256-CBC`（IV 取密钥前 16 字节）解密与被动回复加密。
  两处非标准细节按官方语义实现：PKCS#7 **填充块是 32 字节**（不是 AES 的 16），
  智能机器人场景 `receiveid` 为**空串**。签名比较用常量时间。
- **事件映射**：文本/图片/语音/文件/视频/图文混排/引用 → 消息事件；语音直接
  用平台侧的 ASR 转写文本作正文；群聊正文开头的 `@机器人` 前缀切出来变成 `at` 段
  （否则 `/ping` 这类命令全部失配）；`enter_chat` / `template_card_event` /
  `feedback_event` / `disconnected_event` → 对应事件类别。群消息与单聊都实现
  `DirectedAtBotEvent`（智能机器人只会收到 @ 它或私聊消息）。
- **发送**：`markdown` 消息；`Buttons` 映射为按钮交互型模板卡片（最多 6 个，
  链接按钮自动用 `type=1`）；附件走分片上传（`init → chunk×N → finish`，
  单片 512KB、最多 100 片）换 `media_id` 再发。业务错误码映射到
  `platform.SendErrorCode`，让"频率限制可重试"与"凭证错误要改配置"可区分。
- **回复授权模型**：长连接用回调帧头的 `req_id`（`aibot_respond_msg` 透传，
  等回执以便把"被拒"当错误返回），URL 回调用 `response_url`；两者都通过
  `ChatInfo.Tokens` 传递，框架层 `Sender` 无需感知传输方式。缺少授权时**明确
  报错**（`ErrInvalidTarget`），而不是静默成功。
- **主动推送**：`SessionNotifier`（`aibot_send_msg`），仅长连接可用；前置条件是
  用户此前给机器人发过消息。`Capabilities.FileUpload` 随模式变化（URL 回调模式
  没有素材上传接口，因此声明为 `false`）。
- **平台专有能力**（`APIProvider` → `*wechat.Sender`）：`UploadMedia` /
  `DownloadMedia`（下载并解密）/ `StreamReply`（流式回复）/ `ReplyWelcome` /
  `UpdateTemplateCard` / `NotifyMedia`。
- **单连接约束**：同一 BotID 只允许一条长连接。新连接订阅成功会踢掉旧连接，
  旧连接收到 `disconnected_event`——适配器把这种情况当**致命错误并停止重连**，
  否则两个副本会互相踢、消息随机丢。`HealthDetail` 会标记
  `kicked_by_new_connection`。
- **配置**：`config.WeChatConfig` 从空结构体扩展为 `mode` / `bot_id` / `secret` /
  `token` / `encoding_aes_key` / `endpoint` / `webhook`，并加了 `Validate`
  与 `HasChanged`（凭证变更会触发平台热更新）；`cmd/bot` 装配层接上
  `platformFactories["wechat"]`，仪表盘平台列表新增"企业微信"入口。
- **安全**：`encoding_aes_key` 归入敏感配置键（`api` 层脱敏），媒体直链的
  `aeskey` 随附件放在 `Extra` 里并说明"URL 5 分钟过期 + 内容是密文"；
  下载有体积上限，上传分片前先按类型校验大小。

其它平台与插件**无需改动**：新增的配置字段都是追加，`wechat` 未配置时不会启用。

**QQ：对接 2026-11-16 平台更新（用户信息接口 / 昵称头像下发 / 群统一标识）**

腾讯在 2026-11-16 的变更记录里给了三类新能力，本次全部落地：

- **新增获取用户基本信息接口**：`openapi.GetUserInfo`（`GET /v2/users/{user_openid}/info`，
  10 QPS），返回昵称、头像原图、跨应用 `union_openid` 与是否允许主动推送。
  用户与机器人无好友关系时平台返回 40184001，错误原样透出，由调用方判断。
- **消息事件补充发送者资料**：单聊（`C2C_MESSAGE_CREATE`）与群聊
  （`GROUP_AT_MESSAGE_CREATE` / `GROUP_MESSAGE_CREATE`）的 `author` 新增
  `username` / `avatar`，群消息额外有 `member_nickname`。群场景 `DisplayName`
  **优先取 `member_nickname`**，缺失时回退 `username`，再回退旧报文的 `author.id`
  ——因此老报文解析结果不变。
- **mentions 也带资料**：群消息 `mentions[]` 的 `member_nickname` / `avatar` /
  `union_openid` / `member_role` 一并映射；只有 `member_openid` 而没有 `id`
  的条目以前会被静默丢弃，现在按 `member_openid` 兜底解析，并同时登记两种键，
  避免正文里的 `<@member_openid>` 占位符退化成原样文本。
- **群统一标识（`union_group_openid`）**：`GROUP_ADD_ROBOT`、`GROUP_DEL_ROBOT`、
  `GROUP_MEMBER_ADD`/`REMOVE`、群消息事件以及「获取群基本信息」接口都新增该字段，
  映射到 `platform.ChatInfo.UnionID` 与 `platform.GroupInfo.UnionID`，
  用于跨应用关联同一个群（绑定 3 方应用后才有值）。

**`platform`：新增 `UserInfoProvider`，`AvatarProvider` 补齐到全部适配器**

- **新增 `platform.UserInfoProvider` + `platform.UserProfile`**：一次查询拿到
  昵称/头像/跨应用标识/主动推送开关，避免为同一用户重复调用接口。
  配合 `platform.GetUserInfoProvider(adapter)` 使用。
- **QQ**：`UserInfoProvider` 与 `AvatarProvider` 都走上面那个新接口
  （后者只取 `avatar`），`/头像` 一类的插件可以直接用 `GetAvatarProvider`。
- **OneBot**：资料用标准动作 `get_stranger_info`，头像用 LLB/NapCat 扩展动作
  `get_qq_avatar`（未实现的协议端返回 404，此时只丢头像、不影响资料）。
- **Telegram**：没有独立的用户资料接口，用 `getChat`（私聊时 chat_id 即 user id）
  取昵称；头像需要 `ChatPhoto.big_file_id` → `getFile` 换 `file_path`，
  因此 `AvatarProvider` 会发两次请求，且返回 URL 里嵌着 bot token。
- **Discord**：`GET /users/{id}`；头像在用户设置了自定义头像时才填充，
  不回退到默认头像 URL（否则调用方无法区分"有头像"和"没有"）。
- **Satori**：`user.get`，名称优先级 Nick → Name，头像取 `avatar` 字段。
- **Milky**：只实现 `UserInfoProvider`（`get_user_profile`）。协议 1.3 的用户资料
  没有头像字段，也没有等价接口，因此**不声明 `AvatarProvider`**——与其返回永远
  为空的头像，不如让 `Get*` 检查如实报"不支持"。
- **终端**：返回占位昵称与占位头像，让依赖用户资料的插件在本地调试时能跑通。
- **事件侧头像**：Discord 的 `author.avatar`（服务器内头像优先于全局头像）与
  Satori 的 `user.avatar` 同样写入 `platform.UserInfo.AvatarURL`；
  Telegram 的 `User` 对象本身不带头像，保持为空（用 `AvatarProvider` 取）。
- **群成员信息**：`platform.GroupMemberInfo` 新增 `UnionID`，QQ 侧由成员列表 /
  单成员查询的 `union_openid` 填充（官方成员接口暂未提供头像，`AvatarURL` 留空）。

`platform.UserInfo` 新增 `AvatarURL` / `UnionID`，`platform.ChatInfo` 新增 `UnionID`，
`platform.GroupInfo` / `platform.GroupMemberInfo` 新增 `UnionID`。这些都是**追加字段**，
不改变既有零值语义，其他适配器与插件无需改动；没有对应语义的平台（OneBot 的 union、
各平台的主动推送开关）保持零值而不是猜测。

**`builtin/ai`：框架事实按"可回放性"分道，支持原生上下文通道（默认关闭）**

改造前，日期/时区/星期/平台等框架事实被拼进本轮用户消息。这带来两个成本：模型
无法区分"框架提供的事实"与"用户说的话"；而且每轮那条 user 消息字节都不同，
上一轮问答的尾部因此永久无法命中前缀缓存。

- 新增 `promptctx.EnvironmentFacts`（取值）与 `RenderEnvProse`（渲染）：默认输出与改造
  前**逐字节一致**；新增的 `weekday` / `timezone` / `location` / `language` 四个字段
  必须由 `context_fields` 显式列出才会出现——升级本身不会击穿既有会话的缓存。
- 新增 `promptctx.Item` / `Channel` / `Snapshot` / `Render`：上下文按"能否随历史回放"
  分成 `Persistent`（框架事实）与 `Ephemeral`（群聊窗口/记忆/RAG/计划），信任边界由
  **类型**保证——只有 `EnvironmentFacts.PersistentItems` 能产 `Persistent` 项，
  不可信内容在编译期就写不进去，不需要运行时 Trust 检查。
- 新增 `protocol.RoleEnvContext`（provider 中立的存储角色）与 `protocol.EnvFacts`
  载荷：历史里存 JSON 事实，编码时才按端点渲染（DeepSeek `latest_reminder` 单行 CSV /
  OpenAI `developer` 指令块 / Anthropic 中途 `system` / 兜底散文），换端点不需要
  改写旧记录。
- 新增 `runtime.EncodeEnvContext`：按端点处理**位置约束**（reminder/developer 保持在
  user 之前；Anthropic 的中途 system 必须挪到 user **之后**，否则 400），并丢弃
  无后继 user 的孤儿环境消息。
- 新增 `protocol.ProbeMemory` + `DetectNativeContext`：按**端点身份**（base_url +
  provider）选择形状，而不是维护一张必然腐化的模型白名单表。收到 400/422 且错误体
  提到角色时，本进程内永久降级并当轮自动重试一次；鉴权失败/上下文超长等 400 不触发
  降级。
- 新增配置 `context_channel`（`user_suffix` 默认 / `auto`）、`context_timezone`、
  `context_language`、`context_location`；`context_fields` 新增四个 opt-in 字段。
- 环境事实按日期粒度去重：同一份事实不逐轮重复追加（事实已在历史里，重复只会按
  回合线性占用窗口预算）；跨日后才写新的一条。
- 新增指标 `ai_context_channel_total{channel,outcome}`，用于与
  `ai_llm_tokens_total{type="prompt_cached"}` 对照评估原生通道收益。
- `context_window` 现在同时计入环境事实：加上事实不会悄悄突破窗口。

**适配器修正（与开关无关的既有缺陷）**

- `toAnthropicMessages` 改为按角色变化 flush 的状态机：数组内的 system 不再被
  `case RoleSystem: continue` 静默丢弃（Anthropic 自 2026 起支持 mid-conversation
  system messages），且首条 system 仍只进顶级字段。
- `toOpenAIMessages` 改用角色白名单：内部新增角色（含未编码的 `RoleEnvContext`）不再
  `string(m.Role)` 裸透传给网关，避免不支持的端点以 400 拒绝整个请求。
- `TrimMessages` 的裁剪起点同时跳过上下文通道消息：否则会留下"没有后继 user 的
  reminder/中途 system"，请求必然 400。
- `freeze_prefix_test` 的稳定前缀口径从"除最后一条"改为"最后一条 user 之前"：
  旧口径在插入环境消息后会退化成恒真断言。

行为开关默认关闭（`context_channel: user_suffix`），因此本次升级对现有部署的请求
字节无影响；开关打开后由 `ai_context_channel_total` 与命中率数据决定是否切默认值。

### ⚡ 性能

**`builtin/ai`：历史窗口裁剪收敛到回合边界，回合内的工具轮不再互相打断前缀缓存**

提示词前缀缓存按字节比对请求前缀，而 `TrimMessages` 会前移消息数组的头部——一次裁剪会让"从裁剪点开始"的全部历史在下一个请求里变成未命中。因此裁剪的代价不取决于裁掉多少条，而取决于**裁剪发生的次数**。

历史实现把裁剪挂在两条高频路径上：

- `AppendMessageNoPersist`：回合内每追加一条 assistant / tool / 反思 / 重规划 / 校验修正消息都裁一次；
- `SessionManager.snapshot`（即每次 `SaveSession`，含回合内收尾落库）也裁一次。

于是一个带工具调用的回合会在中途被裁多次，而最大的受害者恰是本回合刚生成的工具结果：那些消息刚进入一次请求，还没被任何后续请求复用，下一次请求的前缀就从它们的头部错位。`max_history` 越小（或一个回合的工具轮越多），这段前缀就越可能反复作废。

- 新增 `SessionManager.TrimWindow`：唯一的回合边界裁剪入口，由 `processWithTools` 在收尾时显式调用（defer 顺序为 回收附件字节 → 裁剪 → 落库，落库快照因此看到的是裁剪后的窗口）。
- `AppendMessageNoPersist` **不再裁剪**：回合内的全部追加都保持"只增不减"，一次 `processWithTools` 内的所有请求共享同一份稳定前缀。
- `touch`（`GetOrCreate` 命中缓存时）与 `snapshot`（落库）只在**回合未活跃**时裁剪：回合进行中，本轮的请求前缀仍在使用中。
- `TrimMessages` 的语义本身不变（批量低水位、System 优先、不裁出孤儿 tool 消息），只是调用时机收敛；`TrimLowWaterDivisor` 的注释同步修正——余量只在回合**之间**有意义，不再需要为一个回合中途的 assistant + N 条 tool 预留空间。

预期收益：工具轮越多的回合收益越明显（回合内第 2..N 轮请求重新变成上一轮的字节前缀）。可通过 `ai_llm_tokens_total{kind="chat"}` 的 `cached`/`prompt` 与 Debug 日志里的 `hit%` 对照，`ai_context_trimmed_messages_total` 应出现"次数下降、单次条数上升"的形态。

- 新增用例：`TestTrimDoesNotRunMidTurn`（断言回合内第 n 轮请求是第 n+1 轮请求的严格前缀、且首轮工具结果仍在末轮请求里）、`TestTrimDoesNotRunOnTurnSavings`、`TestTrimWindowIsTheOnlyTurnBoundaryEntry`、`TestAppendMessageNoPersistDoesNotTrim`、`TestTrimWindowTrimsAtTurnBoundary`、`TestTouchSkipsTrimWhileTurnActive`。

## v1.82.0 (2026-11-14)

### ♻️ 重构

**JSON：统一迁移到 `encoding/json/v2`，新增 `infra/jsonx` 作为唯一入口**

Go 1.27 起 `encoding/json/v2` 已稳定，但仓库里仍有 149 个文件 import 的是 v1 的 `encoding/json`，与已迁移的 `api` SSE 日志流、`builtin/internal/jsonfile` 混用。两套语义并存时，"同一份结构体在哪里被序列化"决定它落成什么字节，持久化文件与平台出站 payload 的兼容性都变得不可推理。

- **新增 `infra/jsonx`**：`Marshal` / `MarshalIndent` / `MarshalWrite` / `Unmarshal` / `UnmarshalRead` / `MarshalEncode` / `UnmarshalDecode` / `Valid` / `Decoder` / `Encoder` / `RawMessage` / `Number` / `Options()`。选项集在包内单点定义，调用方可按次追加（后者覆盖前者），因此个别场景仍能临时放宽。
- **语义基线是 v2 严格模式**，只额外固定两项非兼容性设置：`Deterministic(true)`（map 按键排序，同一输入的落盘字节稳定）与 `time.Duration` 的纳秒数字编解码器。v2 默认**没有** `time.Duration` 表示，不注册会直接报 `no default representation`，`builtin/scheduler` 的 `JobRecord.Duration`、`builtin/ai/session` 的 `ToolTraceEntry.Duration` 都会炸。
- **149 个文件、全部 `json.X` 调用点**机械迁移到 `jsonx.X`（`api`、`builtin`、`platform`、`core` 之外的 `cmd/bot`、`testbot`、`examples`、`tests` 一并处理）；`platform/{milky,onebot,satori}` 的 `json.RawMessage` 换成 `jsonx.RawMessage`（`= jsontext.Value` 的别名，可与 `jsontext` API 直接互传）。
- **`bool` 与数值字段的 `omitempty` 全部改成 `omitzero`（248 个字段）**：v2 的 `omitempty` 只看"编码结果是否为空 JSON"（`null`/`""`/`{}`/`[]`），Go 的 `0` 与 `false` 不再被省略，会从"字段消失"变成"字段为 0/false"。这会让 Telegram/OneBot/QQ 的 `reply_to_message_id`、`max_tokens`、`enabled` 等字段在零值时被一并发出，平台侧行为随之变化——`omitzero` 才是 v1 `omitempty` 的等价语义。
- **`string`、指针、`slice`/`map`、`interface`、结构体字段的 `omitempty` 保持不变**：v1 与 v2 对这些类型的行为一致，或差异在可接受范围内。
- **`builtin/internal/jsonfile` 改用 `jsonx`**，只保留 `MatchCaseInsensitiveNames(true)` 这一处放宽——历史版本写下的状态文件可能出现键名大小写差异，读旧文件必须兼容，写新文件仍走严格语义。
- **`api` 的日志流与 `api/logwriter` 收敛到 `jsonx`**：SSE 用 `jsontext.NewEncoder(w, jsonx.Options())` + `jsonx.MarshalEncode`，zerolog 行解析用 `jsonx.Unmarshal`，不再各自声明选项。
- **`plugin/wasm/testdata`**（独立的 `go.mod`，`wasip1/wasm`）也迁到 `encoding/json/v2`，`go` 指令同步到 1.27；`make build-wasm-test` 的 fixture 已用 Go 1.27 重新构建。
- **`.golangci.yml` 的 errcheck 白名单同步改名**：`encoding/json.Encoder.Encode` / `encoding/json.Unmarshal` 换成 `jsonx` 的对应方法。
- **`AGENTS.md` 与 `docs/notes/10-infra-toolkit.md`** 补上约束与用法：模块内不再 import `encoding/json`，新增 JSON 代码一律走 `infra/jsonx`。

**迁移后需要知道的行为变化**

- 解码不再大小写不敏感（v1 会匹配 `FooBar` → `foo_bar`）；外部平台回包若键名大小写与结构体标签不一致，现在会静默解不到值。
- JSON 对象里的重复键、非法 UTF-8、顶层值之后的尾随内容现在直接报错（v1 分别容忍/替换/忽略）。
- `nil` 切片/映射编码为 `[]`/`{}` 而非 `null`；`[N]byte` 编码为 Base64 字符串而非数字数组（仓库内没有 `[N]byte` 的 JSON 字段，暂无影响）。
- 字符串不再转义 `<`、`>`、`&`（`MarshalIndent` 得到的脚本类输出更可读）。

### 🛠 修复

**`builtin/ai` 附件缓存淘汰顺序不确定（Windows CI 偶发失败）**

- `TestContentCacheByteBudget` 在 Windows runner 上间歇性失败（`oldest entry should be gone`）。淘汰逻辑按"最早过期"选受害者，但 TTL 固定 10 分钟，连续写入的几条会拿到**完全相同**的 `ExpireAt`；比较结果此时退化成 Go map 的随机遍历序，淘汰哪一条变成不确定行为。Windows 的时钟粒度更粗，同一次调用链里的条目更容易撞上同一个时间戳，所以在 Linux 上稳定通过、在 Windows 上偶发失败。
- 改为按**写入序号**淘汰：每条缓存带单调递增的 `seq`，最早写入的序号最小。没有序号的历史条目（测试夹具直接塞进 map 的）按最旧处理，淘汰不会卡死。
- 新增 `TestContentCacheEvictionIsDeterministic`：把全部条目的 `ExpireAt` 强制改成同一值后，仍必须淘汰最早写入的那条；`TestContentCacheEvictionIgnoresUntrackedEntries` 覆盖无序号条目。

**`builtin/mcp` 的 `server_up` 与连接状态不在同一把锁内（CI 偶发失败）**

- `TestManagerKeepsToolsWhenDisconnected` 在 Linux CI 上失败（`server_up = 1, want 0 after disconnect`）。这不是测试写错：用例先等到工具调用返回"不可用"类型化错误（说明 `currentClient()` 已是 nil），才去读 `mcp_server_up`。但 `setDisconnected` 是先解锁再 `recordServerUp(name, false)`，读方完全可能落在"状态已翻转、指标还没写"的窗口里。连接路径（`setConnected` / `setClient`）有对称的窗口。
- 把指标更新移进临界区：调用方要看到 `client == nil` 必须先拿同一把锁，指标因此不会晚于它所描述的状态生效。`-race` 下连续 100 次运行稳定。

### 📦 依赖

**Desktop · `@tauri-apps/plugin-shell` / `tauri-plugin-shell` 升到 2.6（两侧配对）**

- Dependabot 把同一个 Tauri 插件升级拆成了两个 PR：npm 侧（`@tauri-apps/plugin-shell` → `~2.6.0`）与 Rust 侧（`tauri-plugin-shell` → `~2.6`）。`tauri build` 要求两侧 major.minor 一致，因此**单独合并任一个都会让 arm64 APK 检查失败**（`tauri-plugin-shell (v2.5.0) : @tauri-apps/plugin-shell (v2.6.0)`，反之亦然）。
- 本次按 `desktop/README.md` 的约定在同一提交里同时升级两侧并重新生成两个 lockfile；`npx tauri info` 确认 shell 2.6.0 两侧一致，updater 2.14.1、process 2.4.0 原本就配对。
- 顺带纳入同批次的可选更新：`@types/node` → 26.6.6、`@vitejs/plugin-react` → 6.2.1、`vite` → 8.3.6（仅 `/dashboard`）。

## v1.81.0 (2026-11-07)

### 🛠 修复

**`plugin` 插件系统生命周期与资源清理**

- **`Descriptor.Cost` 对命令类 Matcher 完全失效**：`applyDeclaredCost` 只在 `afterRegister` 里调用，而 `RegisterCommand` 绕过了它。业务插件几乎全部通过 `ctx.OnCommand`/`OnCommandDefWith` 注册，因此声明的 `CostIO` 从未生效，准入控制只能靠实测 p50 兜底（冷启动的 I/O 请求全部按 local 放行）。现在命令与别名 Matcher 也会继承插件声明的成本类别，且不覆盖插件已单独 `SetCost` 的路由。
- **蓝绿重载后的幽灵 Matcher**：重载时创建的临时实例在切换后没有从 `SetupContext` 上摘除，`liveRegistryWriter.instanceActive()` 一直读那个永远 `Loaded` 的临时实例——卸载后插件后台 goroutine 的迟到注册不再被拦截，留下继续派发事件的 Matcher。`exportAs` 的归属记录同样因为临时实例没有 Manager 而丢失，卸载时可能误删后来者的同名服务。切换时现在把上下文与写入器一并绑回长期实例。
- **强制卸载后插件"复活"**：`ForceUnregister` 撞上在飞的 Setup 时，慢 Setup 的收尾仍会把 API 写回容器、把名字写回 `loadOrder`、把状态改成 `Loaded`，管理端看到的是"已卸载但命令还在响应"。现在实例带退役标记，`load()` 与登记收尾都会丢弃作废结果，`instanceActive` 也据此拒绝卸载后的迟到注册。
- **`Scope` 关闭后仍接受资源**：`OnDispose`/`Scope()` 没有检查关闭态，而 `disposed` 要等全部清理完成才置位——dispose hook 里创建的订阅与子 Scope 因此永久泄漏。现在 `Dispose` 开始即进入拒绝态（`disposing`），关闭后注册的钩子立即执行并告警，子 Scope 直接以已关闭状态返回。
- **`StopAll` → `StartAll` 后插件失聪**：`SetupContext` 跨轮复用，但根 Scope 在上一轮已 Dispose，重启后的 `Subscribe`/`OnDispose` 全部作用在死 Scope 上（订阅被静默拒绝）。卸载与加载失败清理成功后现在会重建根 Scope（`exportedNames` 保留到容器清理完成，并做去重防累积）。
- **`Instance.Name()`/`dependencies()` 数据竞争**：`finalizeRegistration` 会 COW 替换 `desc`，这两个公开读方法裸读指针，`-race` 可稳定复现。改为统一走加锁的 `descriptor()`。
- **配置读取泄漏内部引用**：`GetStringSlice`/`GetStringMap` 直接返回内部切片与 map，`GetAll` 只做浅拷贝，调用方改写会反向污染插件配置。现在分别做拷贝与深拷贝。
- **draining 记录只增不减**：`markDrainingDone` 只置完成标记不删除，`DrainingCount` 实际是"历史蓝绿重载次数"，且条目随重载次数无限累积。现在同插件收敛为最新一条，`DrainingCount` 只统计仍在清理的实例。
- **受管 goroutine 条目表无界增长**：`goNamed_` 每次追加、退出只置 `IsAlive=false`，`ctx.After` 这类一次性任务会让条目数单调增长。条目改为指针并在写/读路径按阈值压实。
- **严格模式违规只报告最后一个插件**：批量注册回滚时 `strictErr` 被循环覆盖，改用 `errors.Join` 汇总全部违规。
- **`Stats()` 嵌套读锁**：`Snapshot()` 持 `pm.mu.RLock` 时调用 `GoroutineSummary()`（再次 `RLock`），写者排队时会永久阻塞。改为锁内只收集快照、锁外计算。
- 新增 `Manager.RegisterContext(ctx, desc)`：`Register` 使用 `Background`，Setup 挂起时会无限阻塞调用方。

**`plugin/wasm` WASM 运行时缺陷**

- `ToDescriptor` 的 handler 直接调用 `GetPlatformEvent().ID()`，合成事件或无事件绑定的 Context 会 nil 解引用 panic（`Bridge` 早已修过同类问题）。事件编码与调用上下文抽取为共用实现。
- `Module.Close` 不持 `callMu`，与在飞 `CallHandle` 并发时会把 `instance` 置 nil 造成 nil 解引用；`CallHandle`/`CallInit` 也是先读实例再取锁。现在关闭与调用互斥，关闭后的调用返回明确错误。
- `freeGuestBuffer` 用 `context.Background()` 调 guest 的 `free`，绕过 `WithCloseOnContextDone` 的超时控制；handler 侧 `WithTimeout(context.Background(), …)` 也让平台取消对 guest 不可见。现在复用调用方 ctx。
- `ListFunctionNames` 只列 `funcs`，纯 `RegisterWithCaller` 注册的宿主函数对 `__host_functions` 探测不可见。
- `ToDescriptor` 中 `ctx.DryRun` 分支是死代码（该描述符未声明 `DryRunSafe`），一并移除。

**`core` 内核（engine / context / fsm / permission）**

- **`Matcher.SetGroup` / `Engine.SetMatcherGroup` 与事件派发数据竞争**：`middleware.go` 与 `process.go` 无锁读取 `m.group`，而这两个写方法持 `rt.mu` 改写（插件重载是运行期常态）。读侧改走加锁访问器 `GetGroup()`。
- **`GetTempMatcherCleanInterval` 无锁读**：写侧在 `writeMu` 下改写，读侧裸读；改为同锁读取。
- **`OutboundDispatcher.Submit` / `ExecPool.TrySubmit` 与 Drain 的竞态**：`stopped` 检查与 `wg.Add` 之间可被 Drain 插队，导致 Drain 返回后任务才执行；`sync.WaitGroup` 归零后再 Add 还会命中 "reused before previous Wait has returned"。两者改用 `drainTracker`（可重复等待的计数器）并把「复查关闭 + 登记在途」纳入关闭栅栏：`Close`/`Drain` 取写锁屏障后再等待。
- **`Snapshot`/`Restore` 不失效已编译中间件链**：链缓存在 `Matcher` 上、不属于快照，回滚后仍执行回滚前的中间件。`Restore` 现在会失效全部 matcher（含临时的）的链缓存。
- **快照的 `commandInfoCache` 被后续注册污染**：`withAddedMatcher` 直接在旧 state 的 map 上写（其余 `with*` 都做了克隆），导致历史快照能看到之后注册的命令；`Restore` 后再注册一次就会把"幽灵命令"重新展开进 `GetAllCommands`。改为首次写入前克隆。
- **`RemoveGroup` / `DeleteMatchers` / `DeleteAllMatchers` 漏掉临时 matcher**：临时 matcher 不在 `state.matchers` 里，插件卸载后其临时会话 matcher 仍会继续路由。三者现在都覆盖 `TempManager`（新增 `RemoveGroup`/`Clear`），并把被移除的 matcher 统一标记 `deleted`（此前 `IsDeleted()` 恒为 false）。
- **`Matcher.Delete()` 对临时 matcher 无效**：只标记 deleted，仍在 TempManager 里路由直到超时。现在直接摘除（`sauce` 的"手动取消立即移除"才真正成立）。
- **`DisableGroup`/`EnableGroup` 不作用于临时 matcher**：同样补充 `TempManager` 遍历。
- **引擎级别名 matcher 逃出 `groupIndex`**：基础别名注册用的是 `Matcher.SetGroup`（只改字段），`RemoveGroup` 永久漏掉别名路由。改用 `Engine.SetMatcherGroup`。
- **`BindCommand`/`SetDefinition` 改名不重建命令索引**：旧命令名仍留在 `commandIndex` 并继续触发。改名时走全量索引重建。
- **`ExecProfile` 降级后无法回升**：`demoted` 是粘滞标志，只有单次 >100ms 才会清除——"曾经快、后来稳定 60ms"的 handler 会永久留在同步分类，阻塞派发 goroutine。新增连续慢样本回滞（2 次即可重新提升）。
- **`Named` 中间件工厂每事件重建**：`mw(next)` 原先写在返回的 handler 内部。改到工厂层，只建链时执行一次。
- **`TempManager.Add` 对同一 matcher 不幂等**：重复 Add 会让计数虚高（水位线/`HasAny` 失真）。补充 `byID` 查重。
- **`SetExpiration` 破坏过期堆不变式**：堆比较的是可变字段 `expiresAt`，就地改写会让已过期项沉在堆深处（`CleanExpired` 见到未过期即 break）。改为重建该 shard 的堆。
- **水位线清理 goroutine 风暴**：计数越过高水位后每次 `Add` 都会起一个清理 goroutine。新增 `cleaning` 原子闸门。
- **`RegisterCommand(nil)` panic**：与 `RegisterCommandDef` 的容错语义不一致，改为返回 noop matcher。
- **`AssignRoleChecked` 的 TOCTOU**：等级检查在 `RLock` 下、写入在释放锁后，两次调用之间可被并发修改（提权窗口）。检查与写入合并到同一写锁（新增 `assignRoleLocked`）。
- **只读扩展 API 为从未写过的 Context 惰性分配存储**：`Get`/`GetString`/`GetRetryAttempt`/`CandidateMeta`/`SetCandidateMeta(nil)` 等都会先 `Ext()` 建房。新增 nil 安全的 `extRead()` 读入口。
- **`Reply` 缺 dispatcher 时报成缺 sender**：新增 `ErrNoDispatcher`，两者的修复动作完全不同。
- **`AddOutboundObserver` 并发追加丢观察者**：读-改-写未加锁，新增 `obsMu` 串行化。
- **`SetUserID` 在平台事件路径下静默无效**：文档化并加 debug 日志（身份来自事件本身，不应被覆盖）。
- **`fsm.TryTransition` 终态迁移返回旧状态**：结束会话时返回迁移前的 `Current`，与文档「迁移后的状态」不符；改为返回 `""`。
- **`fsm.sessionLock` 每次调用都分配一把 Mutex**：`&sync.Mutex{}` 在查找前就已求值，稳态下每次迁移仍分配；改为先 `Load` 再 `LoadOrStore`。

### ⚡ 性能

- **`ExecProfile.P50()` 每事件排序 32 元素窗口**：`Record` 每次都置 dirty，而 `matcherCost` 每次命中都要读。改为按样本数节流重算（窗口填满后每 8 个样本一次；未填满时仍逐次，避免给出误导的中位数）。
- **单条注册的 COW 写放大**：`withAddedMatcher` 原先整表复制 `matcherIndex` + `sortedCache`、`copyCommandIndexWithEntry` 还逐条重建每个命令的内层 map，顺序注册 N 个命令是 O(N²) 次 map 分配。现在只复制外层 map（子切片照旧 cap=len，COW 语义不变）。
- **regex matcher 首次绑定 Handler 触发全量索引重建**：逐条注册 N 个 regex matcher 是 O(N²)。新增 `withRebuiltRegexBucket`，只补进该事件类型的正则桶（通过未导出的能力接口探测，不扩大 `MatcherCoordinator`）。
- **`Rule` 超时用 `time.After`**：规则提前返回时定时器无法立即释放，改为 `time.NewTimer` + `Stop()`。
- **`GetAllCommands` 返回顺序不稳定**：`rebuildCommandListCache` 未排序，顺序随 map 迭代/GC 变化。改为按命令名 + 事件类型排序。
- **环形缓冲 `pop` 不清引用**：已出队的 `queuedTask` 闭包被缓冲槽继续持有，补 `buf[head] = queuedTask{}`。
- **`DispatcherHooks.OnQueued` 在 `q.mu` 内调用**：慢钩子会阻塞同 chat 的其它入队者，移到临界区外。
- **`ExecPool.maxConcurrency`/`queueSize` 为死字段**：创建后无人读取，移除。

### 📝 文档

- `Engine.OnCommand` 明确匹配粒度：按「首个空白 token」精确匹配（O(1) 的前提），与 `context.OnCommand` 的前缀语义不同；注册互为前缀的命令时输出告警，需要前缀语义请用 `On(context.OnPrefix(...))`。
- 修正 `PluginCoordinator` 方法数注释（3 + 3 + 8 = 14）。

### 🧪 测试

- 本次修复全部补了回归测试：每个文件一个主题、文件头注明回归背景，便于按行为定位。
- 测试文件改按**被测行为**命名，替换掉"第几批修复/评审/覆盖率冲刺"这类与内容无关的批次名；原本按批次打包的大文件拆成主题文件（重命名用 `git mv` 保留历史，行为与断言未变）。
- `plugin/` 下的批次命名由 `plugin/TESTING.md` 约定，本次未改动。

### ⚠️ 行为变更（库使用者）

以下都是把"原本错误或静默的行为"改成正确语义，但依赖旧行为的代码需要留意：

- **`Context.Reply` 缺少 dispatcher 时返回 `ErrNoDispatcher`**（此前报 `ErrNoPlatformSender`）。用 `errors.Is(err, context.ErrNoPlatformSender)` 判断"没注入 sender"的调用方需改判——两者现在分别对应"没绑平台事件"和"没经引擎处理"。
- **`fsm.TryTransition` 结束时返回 `""`**：终态迁移现在返回迁移后的状态（空状态），此前返回迁移前的旧状态。
- **`RemoveGroup` / `DeleteMatchers` / `DeleteAllMatchers` 会摘除临时 matcher 并标记 `deleted`**：此前对临时 matcher 完全无效、也不置 `deleted`；依赖"删除后 `IsDeleted()` 仍为 false"或"临时 matcher 只能等超时消失"的代码会看到变化。

## v1.80.0 (2026-10-29)

### ✨ 新特性

**平台 · QQ 图文卡片消息（`msg_type=8`）**

官方 2026-10-28 把图文卡片从"仅群聊"扩展到**群聊与单聊都支持**，此前框架的 `dto.Card` 只是个不会被自动使用的死代码字段。

- **`platform.Embed` → 图文卡片**：跨平台代码继续写 `Embed`，QQ Sender 自动升级为 `tuwen` 卡片（Title→title、Description→description、URL→url、ImageURL/ThumbnailURL→pic_url）。`Capabilities().Embeds` 对 QQ 由 `false` 改为 `true`。
- **`dto.NewTuwenCard` + `Card.Normalize`**：平台对卡片四个字段做硬校验（title 1~50、description 1~200、url/pic_url 必须 https 且 ≤1024），越界整条消息被拒。`Normalize` 截断超长文本（按字符，不切半个多字节字符）、补默认 `type`，并把"缺必填项"判定为不可发送。
- **降级而非硬失败**：缺 URL 或图片的 `Embed`、缺字段的 `MessageExtra.Card` 都**不**按卡片发送，而是退回 Markdown/文本渲染——"卡片发不出去"比"整条消息发不出去"更可取。
- **卡片不携带按钮与 AT**：卡片没有正文通道，`keyboard` / `<qqbot-at-user>` 无处安放，与 Ark 一样跳过。
- 卡片分组（`extra.Card`）只作用于副本，不会改写调用方持有的对象。

**平台 · QQ 素材管理（2026-10-21 新增）**

Markdown 消息要用的图片现在可以先上传到平台，换取 `qqbot-media://` 引用，不依赖公网图床（外部图床挂了、链接带鉴权参数都会让图片转存失败）。

- `openapi.MediaImageManager`：`PrepareMediaImage` / `CompleteMediaImage` / `GetMediaImages` / `DeleteMediaImage`，对应 `POST /v2/media-images/prepare`、`POST /v2/media-images/complete`、`GET /v2/media-images`、`DELETE /v2/media-images/{image_id}/delete`。
- **`(*qqSender).UploadMediaImage` 把三步收敛成一步**：自动嗅探图片类型（二进制魔数优先——pic 压缩链路会把 PNG 转 JPEG，声明不可靠）、校验 10MB 上限、PUT 直传预签名 URL，并用 PUT 响应头里的 **ETag** 作为 complete 的 `md5`（服务端会与 COS 对象实际 ETag 比对，用本地算的值会 40035003；COS 不回 ETag 时才退回本地 MD5）。
- **素材能力是 QQ 专属的，走类型断言取用**：`qq.MediaImageUploader`（`UploadMediaImage` / `ListMediaImages` / `DeleteMediaImage`），与 `platform.GroupInfoProvider` 的用法一致；只有 openapi 客户端时用包级 `qq.UploadMediaImage(ctx, api, att)`。
- 本地预检：非 png/jpeg/gif/webp（平台只认这四种）与超过 10MB 的图片在发出请求前就报错，而不是拿一个必然失败的请求去打平台；文件名缺扩展名时按 MIME 补上（平台按扩展名与 MIME 匹配校验，缺了会 40035001）。
- `MediaImage.MarkdownImage(w, h)` 渲染带尺寸参数的图片语法；缺尺寸时 QQ 客户端不渲染图片（只剩文字/链接），因此总会带上（默认 600px 长边）。
- `ListMediaImages` 自动跟随 `next_cursor` 翻页，并在游标不前进时终止，避免服务端回环导致死循环；`DeleteMediaImage` 用于释放配额（单机器人上限 100 张，见 `qq.MaterialMaxImageCount`）。

**平台 · QQ 其余官方变更（2026-08 ~ 2026-10）**

- **`force_verify_image_resource`** 接进 `qq.MessageExtra`：为 `true` 时 Markdown 图片转存失败会中断发送并返回错误，而不是发出一条"图片缺失"的消息（此前 DTO 有这个字段，但 Sender 无处设置）。
- **频道原生 Embed 接线**：`dto.GuildEmbed` 一直存在却从未使用。现在 `platform.Embed` 在频道场景映射为原生 `embed`（title + prompt + thumbnail + fields），可与正文共存；Description 与 Fields 折进 `fields`，空 Embed 退回纯文本。频道不支持 embed→图片卡片以外的形态，群聊/单聊也不支持 embed，两条路径互不影响。
- **`qq.ParseArkData` / `qq.ArkDataFromSegment`**：入站结构化卡片（`message_type=3`）的解析助手。官方 2026-09-16 补全了 `ark_type` 枚举（新增 `picture`，常量见 `qq.ArkType*`）与 `fields` 常见键名，此前调用方只能自己掏 gjson。数组字段逗号拼接、嵌套对象保留原始 JSON，非对象输入返回 `false`。
- `dto.AtAll()` 补注平台限制：仅群聊的文本/Markdown 消息、机器人需为群管理员、每群每天 1 次。

### 🐛 修复

**`builtin/ai` 四个用户可见缺陷**

- **健康探针此前恒为"健康"**：探针只发了请求、没校验响应码，Key 填错或模型名写错也报正常。现在按供应商发送正确的鉴权头（Anthropic 用 `x-api-key` + `anthropic-version`，其余用 `Authorization: Bearer`），且只把 2xx 与 429 判为"凭据有效、服务可达"——401/403 是最常见的故障（Key 失效），404 通常意味着模型名或 `base_url` 写错。
- **`@机器人 trace` 不可达**：`trace` 与 `stop` 在子命令注册表里存在，但帮助文案写成 `todos`（应为 `todo`），且两者都没进帮助列表。自然路径（`@机器人 <子命令>`）与 `/ai <子命令>` 现在从**同一张注册表**派生，不再各写一份清单。
- **长期记忆可能被"清空后重写"**：写入路径（`Add` / `Remove` / `Clear` / `RemoveWhere`）读取 scope 时忽略了反序列化错误，存的是坏数据时会得到"空记忆"视图；随后 `Add` 追加一条事实、整条记录 upsert 回盘，**把原有内容覆盖掉**。现在读不出来的 scope 被标记为不可写并拒绝落盘——降级表现是"这条事实没记住"，而不是"以前的记忆被删除"。读路径原本就有告警，这正是此前容易漏掉的原因。
- **图片数量上限可被绕过**：`max_images_per_message` 只统计消息自带的 `ContentParts`。待合并窗口里的图片一旦因为会超限而没有被合并，就完全不计入预算，因此"自带 1 张 + 窗口 3 张"能超过上限通过。现在合并函数返回未能合并的张数并计入预算。

### ♻️ 重构

**`builtin/ai` 结构与可读性（无行为变更）**

- **配置读取按域拆分**：`config/load.go` 的 `Load` 从单个巨型函数改为 15 个按域的函数（provider / tuning / session / triggers / 群回复 / 技能 / 多模态 / exec / workspace / 审批 / 工具选择 / 上下文 / 记忆 / 计划 / 校验）；零值语义统一由 `present()` 表达（`session_retention: 0s`、`trigger_cmd: ""` 这类"零值本身有含义"的键因此可被正确区分）。
- **工具循环拆分**：`processWithTools` 的收尾策略拆成具名步骤，回合级状态收敛为 `turnRun`；`recordToolResults`、`closeOnInterrupt`、`closeWithoutDone`、`escalateOnTruncation`、`finishWithoutToolCalls` 从"6~7 个位置参数"变为该结构体的方法。同类的长签名一并收拢：`SelectToolsForTurn`（8 → 4 参，`SelectInput`）、`executeToolResultWithSnapshot`（6 → 4，`executionTarget`）、`logLLMCall`（9 → 6，`tokenBreakdown`）、`BuildRAGContext`（7 → 3，`RAGEnv`）。
- **SSE 骨架共用**：OpenAI 与 Anthropic 两个 provider 的流式解析此前各写一遍骨架，现共用 `protocol` 里的同一份，差异只剩事件字段映射。
- **子命令单一注册表**：自然路径与 `/ai <子命令>` 两条入口、以及帮助文案，全部从 `subcommands.go` 的同一张表派生。
- **`builtin/ai/mcp` → `builtin/mcp`**：MCP 是独立插件，此前挂在 AI 包树里，导致"用 MCP 就必须依赖 AI"。移出后它只依赖 `toolkit` 工具端口。
- **观测接线去掉 `init()`**：观察者改为 `New` 里显式注入，`grep` 可查"谁注册了观察者"。
- 其余清理：单一 `doc.go` 包注释、按关注点拆分的 metrics 文件、无状态助手从方法降为函数、不可达的 nil 守卫、`textutil` 里合并重复的"原始 ID"判据与发言人名称回落等。

### ⚠️ 破坏性变更（库使用者）

- **`builtin/ai/mcp` 包路径变更**：`builtin/ai/mcp` → **`builtin/mcp`**（导入路径 `github.com/KomeiDiSanXian/remilia/builtin/mcp`）。只改 `import` 与构造点，类型与字段不变；插件注册名仍是 `mcp`。
- **`ai/decision.SelectPathObserver` 由包级变量改为类型**：
  - 之前：`var SelectPathObserver func(path string)`，赋值即接线；
  - 现在：`type SelectPathObserver func(path string)`，作为参数传入 `decision.SelectToolsForTurn`。
  - 原因：包级可变状态让"谁注册了观察者"无法 grep，测试之间也会互相污染。选择路径的观测现在与工具集观测（`ToolSetObserver`）走同一套注入方式。
- **`decision.SelectToolsForTurn` 签名变更**：`(opts, emb, ctx, sess, query, actions, observePath, observe)` → `(opts, SelectInput{Context, Session, Query, Actions, Embedder}, observePath, observe)`。四个"谁在问/问什么/从哪挑/要不要用 embedding"收进结构体，`Actions` 与 `Query` 相邻且类型不同却被写反时不报错的隐患随之消失。
- **`promptctx.BuildRAGContext` 签名变更**：`(history, emb, opts, ctx, sess, query, max)` → `(RAGEnv{History, Embedder, Opts, Ctx, Session}, query, max)`。
- **`runtime` 两个别名函数移除**：`runtime.QuotedImageFromSegments` → 直接用 `platform.QuotedImage`；`runtime.StripBinaryParts` → 直接用 `session.StripBinaryParts`。两者都是零逻辑转发。
- 本次为 `1.x` 的 minor 版本，按 §破坏性变更 惯例在 minor 内调整导出接口，不涉及 Go 模块路径迁移。

## v1.79.0 (2026-10-25)

### ✨ 新特性

**框架 · 按成本类别的准入控制（`middleware/admission`）**

降级回答"系统是否过载"（CPU/内存），准入回答"还能不能再接一个"（这条 handler 会占多久槽位）。等待外部 API 的 handler（AI、搜索、天气）长时间占着槽位，但等待不代表过载；把它们和 `/help` 放进同一个信号量，慢请求会挤掉快请求。

- 两类独立预算：`local`（默认并发 200、不排队、满了立即拒绝）与 `io`（默认并发 64、队列 200、等待上限 10s、队满才拒绝）。
- **类别由框架自己判断，插件无需登记**：
  1. 插件在 `Descriptor.Cost` 声明默认类别（内置 `ai` / `mcp` / `knowledgebase` 与 `cmd/bot` 全部网络型插件已在各自描述符里声明 `CostIO`）；混合成本插件用 `Matcher.SetCost` 覆盖单条路由（AI 的 `/ai` 命令入口就显式标为 `CostLocal`）；
  2. 未声明的由引擎按实测 p50 判定（p50 ≥ `slow_p50`，默认 500ms）；
  3. 冷启动/未知按 `local` 放行，避免新插件第一条消息就被排队。
- **忙时文案由插件声明**：`Matcher.OnReject(handler)`。引擎捕获 `context.ErrBusy` 后调用它（panic 隔离、不算 handler 错误）；没有声明就静默结束。AI 在对话路由上挂了"当前对话较多，请稍后再发一条"。
- **与 backpressure 互斥而非叠加**：启用 admission 时不再注册 backpressure（两者都是并发限制，叠加会让有效额度难以推算）。默认关闭；启用需重启生效。
- 引擎侧新增：`Context.SetMatcherCost/MatcherCost`（成本快照，同步与池化路径都注入）、`Matcher.SetCost/Cost`、`Matcher.OnReject`、`ExecProfile.P50/Samples`（滑窗缓存，只在首次读取时排序）。`Matcher.Handle` 现在返回 `*Matcher` 以支持链式 `Handle(...).OnReject(...)`（原调用方无需改动）。

```yaml
middleware:
  backpressure:
    limit: 0                  # 启用 admission 时必须为 0（互斥）
  admission:
    enable: true
    slow_p50: "500ms"
    min_samples: 3
    local: { limit: 200, queue: 0 }
    io:    { limit: 64, queue: 200, wait_timeout: "10s" }
```

**框架 · 自适应降级真正生效**

`middleware.degradation.*` 的配置键一直能被校验、示例文档还写着"下一监控周期生效"，但运行时从不创建降级控制器——除了 `goroutine_threshold` 被 `WithGoroutineThreshold` 读走，其余全部形同虚设（与同批修的 Telegram webhook 是同一类问题）。

- `cmd/bot` 在 `middleware.degradation.enable: true` 时装配控制器：绑定 Bot 生命周期启动监控、注册中间件、接入配置热更新（阈值改动下一监控周期生效）。
- 现在以下键全部生效：`cpu_threshold`、`memory_threshold`、`monitor_interval`、`recovery_interval`、`delay_queue_size`、`strategy`（`drop` / `delay` / `simplify`），以及显式开启的 `enable_goroutine_limit` + `goroutine_threshold`。`latency_threshold` 已删除（从未参与判定，且墙钟延迟不是可靠负载信号）。
- 顺带修正 `CONFIGURATION_QUICKREF.md` 里过时的示例：配置节位置是 `middleware.degradation`，Go 侧取 `cfg.Middleware.Degradation`（原示例写的 `cfg.Degradation` 早已不存在）。

**平台 · OneBot — 反向 WebSocket 与 HTTP POST 两种接入方式生效**

装配层此前把 OneBot 写死为正向 WS：`ws_reverse.go` / `http_post.go` 两套实现完整、有测试，但 `bot.onebot.listen_addr` 从来没有传进适配器，配置了也不生效。

- 新增 `bot.onebot.mode`：`forward_ws`（默认）| `reverse_ws` | `http_post`，留空时按字段推断（填了 `url` 走正向，只填 `listen_addr` 走反向），既有配置行为不变。
- 校验随模式收紧：`reverse_ws` 要求 `listen_addr`，`http_post` 要求 `listen_addr` + `url`（API 基址），未知 `mode` 直接报错。

**平台 · QQ — 新增官方 WebSocket 网关接入**

`platform/qq/wsconn.go` 与 `qq.NewWSAdapter` 此前没有任何装配入口，只能在 live test 里用。

- 新增 `bot.qq.mode`：`webhook`（默认）| `ws`，以及 `bot.qq.intents`（事件订阅位掩码，0/缺省 = 全部）。
- `ws` 模式主动连接官方网关，无需公网回调地址，适合内网/无公网 IP 部署。

**平台 · Discord — 新增 HTTP Interactions 接入**

`discord.NewInteractionsAdapter`（斜杠命令/按钮/表单的 HTTPS 端点，无需常驻 WS）同样没有装配入口。

- 新增 `bot.discord.mode`：`gateway`（默认）| `interactions`，留空时按是否配置 `interactions` 块推断。
- `interactions` 块支持 `listen_addr`、`public_key`（Ed25519，必填）、`path`、`auto_defer`（默认 true）、`ack_timeout`、`worker_count`、`event_buffer_size`。
- `token` 仍必填：默认走 deferred ACK + follow-up API 回复，没有 token 时所有回复都会静默丢失。

**平台 · Satori — 新增 Webhook 接入**

`satori.NewWebhookAdapter` 实现完整、有测试，但装配层只会构造常驻 WS 版本，切换不出去。

- 新增 `bot.satori.mode`：`ws`（默认）| `webhook`，留空时按是否配置 `webhook` 块推断。
- `webhook` 块支持 `listen_addr`（必填）、`path`、`token`、`event_buffer_size`；事件靠 SDK 推入，**发送仍走 `server_url` + `token`**（适配器用 `WithSendConfig` 绑定 HTTP API 客户端）。
- `satori.webhook.token` 是校验 SDK 推送携带的 Bearer，与 `satori.token`（本端调用 SDK 的令牌）方向相反，刻意分成两个字段。

**平台 · Telegram — 实现 Webhook 接入（此前只有配置项，没有实现）**

`bot.telegram.webhook` 配置块和示例文档一直都在，声称"启用后自动切换为 Webhook 模式"，但包里从来没有 Webhook 实现：装配层永远构造长轮询适配器，配了 webhook 也照旧轮询。

- 新增 `platform/telegram/webhook.go`：HTTP 端点接收更新，启动时自动 `setWebhook`（无需手动在 @BotFather 配置）；收到推送先做鉴权（`secret_token` 常数时间比较）与解码，入队后**立即返回 200**，附件换链与 handler 执行在 worker 中完成——避免 `getFile` 抖动让 Telegram 超时重投、造成重复消息。
- 队列满时返回 503 让 Telegram 重投，而不是回 200 静默丢消息；停机不注销 webhook，让 Telegram 缓存更新并在恢复后补投。
- 新增 `bot.telegram.mode`：`polling`（默认）| `webhook`，留空时按是否配置 `webhook` 块推断。`webhook.public_url` 必填且必须是 HTTPS（Telegram 不接受明文回调），`path` 留空从 `public_url` 推导。
- 能力集、发件器与附件解析与长轮询共用，两种模式行为一致；客户端补 `setWebhook` / `deleteWebhook` / `getWebhookInfo`。

**内置插件 · 管理 — `/logs`（logviewer）接入**

`builtin/logviewer` 已实现 `/logs`（search / user / action / stats / recent），`qqpanel` 的命令面板里也把它列为 `/logs` 的提供者，但装配清单一直没有注册——面板点得到、命令却不存在。现在随 `auditlog` 一并注册（`logs.view` 权限；权限插件未加载时按 `permcheck` 现有语义放行）。

**可观测 · 崩溃转储（coredump）接入**

`infra/coredump` 此前无任何调用点。新增顶层 `coredump` 配置节（`enable` / `dir` / `diagnose_on_enable`，默认关闭）：

- 启用后在进程启动早期生效：崩溃时生成 core（Linux/macOS）或 MiniDump（Windows），并把 Go 运行时崩溃报告写入 `dir` 下的 `crash-*.log`。
- 启用失败只告警、不阻断启动——转储是排障增强，不是运行前提。容器环境仍需自行放开 `--ulimit core=-1` 与 `SYS_PTRACE`。

**工具 · 离线数据迁移命令 `scripts/migrations`**

数据层的兼容迁移一直绑在启动流程里（messagelog 的 `user_version` 0→2、AI 会话表 `records` → `ai_session_records`），无法在副本上先验证、也无法在不停 Bot 的窗口外单独处理。

- `go run ./scripts/migrations -db data/db/bot.db` 只读报告：`user_version`、相关表是否存在、将要执行哪些迁移。
- 加 `-apply` 才写入，写入前默认用 `VACUUM INTO` 生成一致性备份；所有步骤幂等，重复执行只输出"跳过"。
- messagelog 迁移直接调用 `builtin/messagelog.OpenDB`，**与运行时共用同一份实现**，避免脚本与启动流程的 SQL 漂移；AI 会话表改名不复制数据，目标表已存在时跳过。
- 仅支持 SQLite 文件；PostgreSQL/MySQL 的等价手工 SQL 写在目录 README 里。

### 🐛 修复

**降级分类器按 QQ 原始事件名匹配，跨平台会把所有消息判成最低优先级**

`defaultPriorityClassifier` 原来 switch 的是 QQ 官方原始类型（`GROUP_AT_MESSAGE_CREATE` / `MESSAGE_CREATE` / `C2C_MESSAGE_CREATE` …），而 `ctx.GetEventType()` 返回的是 `platform.EventKind`（`GROUP_MESSAGE` / `PRIVATE_MESSAGE` / `INTERACTION` …）——两者永不相等，于是所有平台、所有消息都落到 `PriorityLow`，而 `LevelLight`（最轻一档）就会丢弃 `< PriorityNormal` 的事件：**一旦开启降级，第一条 CPU/内存阈值就是全量静默丢消息**。

- 改为按 `platform.EventKind` 分类：私聊/交互 → High，群/频道消息 → Normal（@ 机器人时 High），机器人加入/退出、系统事件 → Critical，Notice/Reaction/消息编辑与撤回 → Low。
- 未知类型一律 **fail-open** 返回 Normal：判不清的事件宁可不丢。
- 新增回归用例：`LevelLight` 下普通群消息必须被处理、Notice 被丢弃。

**降级的协程数触发改为显式开关；移除失效的延迟阈值**

- `middleware.degradation.enable_goroutine_limit`（默认 **false**）控制协程数是否参与判定。初版接线是"阈值 > 0 就启用"，而示例配置默认 10000，等于默认开启——等待外部 API 的 AI/搜索/天气插件会长期占用协程，很容易被误判。
- 删除 `latency_threshold`：该键从未被采样（`lastLatency` 只在构造时置 0，`calculateLevel` 也不读它），是纯粹的装饰性配置；同时移除 `adaptiveDegradation` 里未使用的延迟字段。handler 墙钟延迟不构成可靠负载信号（见下一条），所以不是"补实现"而是移除。

**自适应限流不再把 handler 墙钟延迟当压力**

`middleware/ratelimit` 把 `time.Since(handler 开始)` 的 **P99** 与 `TargetLatency`（默认 500ms）之比作为压力，而 AI 回合、搜索、天气等插件正常工作时 handler 就要挂几秒到几十秒：只要慢请求占到 1%，P99 就远超阈值，限流器每 10 秒下调一档，约 45 秒从 100 压到下限 10，随后连 AI 自己都被拒。

- 压力只取 `max(CPU, 内存)`；延迟仍被采集并出现在调整日志里，但**不参与决策**（`TargetLatency` 改为"仅可观测性"并在字段注释中说明）。
- 保留"采样窗口内没有事件完成则不上调"的防空转逻辑，改为显式的 `hasTraffic` 参数。
- 新增回归用例：CPU/内存都空闲时，慢 handler 只会让上限上调或无变化，绝不下降。

### 🧹 清理与重构

**框架 · core/engine — 测试专用实现移出生产文件**

`state.clone` / `addMatcher` / `removeGroup` / `deleteMatcher(s)` / `deleteFromSlice`、`Engine.getOrBuildIterChain`、`Matcher.copy` / `setCombinedChain` 此前只被单测调用，生产路径早已改走选择性 COW 的 `with*` 方法与 `buildHandlerChain`。这些实现整体移入 `core/engine/testhelpers_test.go`：生产二进制不再包含（约 200 行），测试调用方式不变。

**移除零引用的兼容层**

- `plugin.DependencyError`：全仓库零引用（连测试都没有）。
- `stats.BatchStats` / `EngineStats`：早已标注 Deprecated 且无使用者，连同 README 对应章节删除。
- `infra/metrics` 的 `Collector.EventDroppedCounter()`：仅为旧代码直读内部指标保留，只有它自己的老测试在用。
- `infra/netguard` 的 5 个 Deprecated 原语（`HostAllowlist.DialAddrs`、`AllowURLOrHosts`、`GuardTransport`、`RedirectPolicy`、`RedirectPolicyWithHosts`）及其专属的拨号白名单内部实现。
- 根包 `pprof.go` 的 `NewPprofServer` / `DefaultPprofConfig` / `CaptureTrace`。

**整包删除 11 个无消费者模块**

| 包 | 规模 | 判定依据 |
|---|---|---|
| `helper` | 569 行 | 包内无仓库使用者；`LAYERING.md` 原计划"主版本清理"，本次提前执行 |
| `builtin/bundle` | 89 行 | 批量注册入口，`cmd/bot` 一直显式注册，无使用者 |
| `builtin/calendar` | 322 行 | 节假日数据只覆盖 2025–2027，零使用者，到期后会静默给出错误结果 |
| `builtin/idiomdict` | 355 行 | 静态成语词典，零使用者 |
| `infra/option` | 185 行 | Option 工具包，零使用者 |
| `infra/pool` | 89 行 | 文档自述"V4 起不再池化事件 Context"，当前无场景 |
| `infra/expr` | 301 行 | 数学表达式求值，零使用者 |
| `infra/webimage` | 200 行 | 网页截图工具，零使用者（`textimage`/`gif` 保留） |
| `infra/persist` | 34 行 | 与 `builtin/internal/jsonfile` 重复且无文档 |
| `infra/audit` + `middleware/audit` | 约 400 行 | 与 `builtin/auditlog`（走 storage、有命令与 API）是两套审计栈，唯一消费者是 e2e 测试 |

- **保留** `platform/qq/miniapp`：它是 QQ 协议实现的一部分（小程序加密），不按"无消费者"处理。
- `tests/integration/e2e_test.go` 中依赖被删审计栈的集成用例一并移除。
- 文档同步：`builtin/README.md`（去掉 bundle 推荐路径与 calendar/idiomdict 条目）、`INFRA_TOOLKIT.md`（去掉 persist/audit/pool/option/expr/webimage）、`LAYERING.md`（helper 章节改为"已移除"并给出替代写法）。

**刻意保留**

- `platform/qq/openapi/dto` 的 `ClickLimit` / `AtBotShowChannelList`：官方已弃用，但仍是旧按钮数据反序列化所需。
- `builtin/ai/execution.RunCommand`：本仓库无调用，但它是 `docs/notes/29-ai-package-boundaries.md` 明确记录的对外端口。

### ⚠️ 破坏性变更（库使用者）

- **`helper` 包整体删除**：`ExtractContent` / `ExtractSenderID` / `ExtractChatID` → `platform.Content(e)` / `e.Sender().ID` / `e.Chat().ID`；`BytesToString` / `StringToBytes` / `FNVHash` → `infra/bytesconv`；`Chain` / `ToMiddleware` 等组合器 → `core/context` 的中间件与 handler 组合。
- **删除的其它包**：`builtin/bundle`（改为显式 `pm.Register(...)` 逐个注册）、`builtin/calendar`、`builtin/idiomdict`、`infra/{option,pool,expr,webimage,persist,audit}`、`middleware/audit`（审计请用 `builtin/auditlog`）。`infra/pool` 的使用方请直接用 `sync.Pool` 或自建池。
- **API 移除**：`netguard.GuardTransport` / `AllowURLOrHosts` / `RedirectPolicy*` / `HostAllowlist.DialAddrs` → 改用 `infra/outbound`（URL 准入 + 拨号 + 逐跳重定向绑定在同一个客户端）；本包只保留策略原语（`AllowURL` / `IsPublicHost` / `DialContext` / `HostAllowlist`）。
- **API 移除**：`remilia.NewPprofServer` / `DefaultPprofConfig` / `CaptureTrace` → 改用 `infra/pprof`。根包的 `PprofConfig` / `PprofServer` 类型别名保留（`WithPprof` 的参数类型不变），内部实现改调 `infra/pprof.NewServer`。
- **API 移除**：`stats.BatchStats` / `EngineStats`、`plugin.DependencyError`、`metrics.Collector.EventDroppedCounter()` → 分别改为自定义结构、`plugin.PluginError`、`RecordEventDropped`。
- **配置键 `middleware.degradation.latency_threshold` 移除**：它从未参与判定；降级只看 CPU / 内存 /（可选）协程数。配置里保留该键不会报错（未知键被忽略），但不再有任何作用。对应的 `degradation.DegradationConfig.LatencyThreshold` 字段同时移除。
- **降级的协程数判定默认关闭**：此前"阈值 > 0 即启用"（示例默认 10000），现在需要显式 `enable_goroutine_limit: true`。
- `ratelimit.AdaptiveConfig.TargetLatency` 保留但语义变更：仅用于日志与告警参考，**不参与限流决策**。依赖"高延迟自动降并发"的部署请改用 CPU/内存阈值或外层准入。
- **配置**：各平台新增的 `mode` 均可留空，按现有字段/配置块推断，老配置无需改动；`telegram.webhook` 的语义从"存在即隐式启用（但从未生效）"变为"存在即启用（真正生效）"，此前配了它而实际在长轮询的部署升级后会切换到 Webhook，请确认 `public_url` 可达。
- **准入控制与反压二选一**：启用 `middleware.admission` 后 `backpressure` 不再注册（两者都是并发限制）。默认关闭，启用需重启。
- **数据**：无需手工迁移，启动时仍会自动升级；`scripts/migrations` 是可选路径。下个大版本会把 messagelog 的遗留分支降级为"检测到即报错并提示运行脚本"。
- 本批按项目既有惯例以 1.x minor 发布（v1.78.0 也曾在 minor 内调整对外接口），不升 v2 以避免 Go 模块 `/v2` 路径迁移。

### ✅ 测试

- `config`：新增 `QQConfig` / `OneBotConfig` / `SatoriConfig` / `DiscordConfig` / `TelegramConfig` 的 `ResolveMode` 与按模式校验用例（含"只填 url 仍走正向 WS"、"配置 webhook/interactions 块即推断对应模式"的兼容断言），以及 `AdmissionConfig.Validate`。
- `cmd/bot`：平台工厂用例（各 `mode` 构造出对应适配器类型、telegram webhook 字段映射与 fail-fast 分支）、`buildAdmission` 默认/显式配置映射、`parseDegradationStrategy` 映射。
- `platform/telegram`：Webhook 用例覆盖 `public_url` 路径推导、`secret_token` 鉴权（缺失/错误 401）、队列满 503、非 POST 405 与构造参数校验。
- `middleware/admission`：类别解析（声明 > 观测 > 冷启动）、local 立即拒绝、io 排队与队满拒绝、排队响应 ctx 取消。
- `plugin` / `core/engine`：`Descriptor.Cost` 自动应用到注册的 matcher、`Matcher.SetCost` 覆盖生效、被拒绝时走 `OnReject` 且不执行业务 handler、成本快照在 handler 前注入。
- `middleware/degradation`：分类器按 `EventKind` 断言（私聊/群消息/@ 机器人/交互/系统事件/未知类型 fail-open），并新增"LevelLight 不丢普通群消息、只丢低优先级事件"的回归用例。
- `middleware/ratelimit`：`decideLimit` 用例改为 `hasTraffic` 语义，新增"CPU/内存空闲时慢 handler 不压缩上限"与"无流量不上调"两条回归。
- `infra/pprof`：单测从根包迁入（该包此前没有任何测试）。
- `scripts/migrations`：覆盖表改名（数据保留、旧索引清理、幂等）、目标表已存在的保护、messagelog 迁移判定。
- 全量 `go test -short ./...`、`go build`/`go vet`（两个模块）、`golangci-lint` 均通过。

## v1.78.0 (2026-10-24)

### 🛠 修复与优化

**内置插件 · AI — 会话读失败不再静默清空历史（数据安全）**

v1.77.0 把持久化存储的一次瞬时读失败（`SQLITE_BUSY`、锁等待、连接抖动）当作"没有历史"：内存里拿到一个空会话，回合结束时的整记录 upsert 就把库里那份历史覆盖成刚说的那一句。

- 读失败现在进入**降级态**：本回合照常回复（只是没有上下文），落库前先重试加载，成功则把库中旧历史合并回来（旧历史在前、本回合新消息在后，计数取大值）；仍失败则跳过写库，宁可这个回合不持久化，也不覆盖旧行。
- 新增 `ai_session_load_failures_total`：降级对用户表现为"这一轮没有上下文"，只有指标能暴露底层存储不稳。
- 历史 JSON 损坏时 `Load` 返回错误而不是空历史（同样走降级路径，留给运维修复）；`/ai reset` 仍是清掉损坏行的出口。

**内置插件 · AI — 会话历史不再持有附件二进制（引用 + 按需补取）**

v1.77.0 里图片/音频的字节跟着 `session.Messages` 常驻到被裁出窗口为止；`contentCache` 只是同一份切片，缓存淘汰并不释放它们。现在历史只保存**引用**，字节在构建请求时按需装入请求副本。

- 历史消息只保留 `ContentPart{Type, MimeType, SourceURL, AttachmentID}`。新增的 `AttachmentID`（messagelog 附件行 ID）让引用图片、待合并图片可以脱离原始 URL，在重启后重新取回。
- 请求构建新增一次补水：对保留窗口内的附件依次从「会话缓存 → 本机附件存储 → 原始 URL」取字节，只写入请求副本、不写回会话；同一回合的工具轮复用缓存。三个来源都失败时降级为文本占位（`[历史图片已不可用]`）。
- 新增 `ai_attachment_hydrations_total{source}` 与 `ai_attachment_unavailable_total{kind}`。
- 附件缓存（`contentCache`）从"仅 32 条"改为**条数 + 字节双上限**，新增 `image_cache_max_mb`（默认 64）。v1.77.0 下 32 条 × `max_attachment_size`（默认 20MB）可达 640MB/会话。
- 回合结束时把 `image_context_window` 之外的片段降级为文本（`Session.StripBinaryPartsOlderThan`）。这些附件本来就不会再随请求发送；降级文案与请求侧共用同一份实现，不会额外打断前缀缓存。
- 落库保留引用（`content_parts` 只含引用，`Data` 永不落库），重启后默认仍可恢复；`Content` 同步写入扁平化文本，作为引用也失效时的降级内容。
- 限制：直发图片未经 messagelog 解析，只有 `SourceURL` 引用，平台直链过期后无法取回。

**内置插件 · AI — 保留期与内存 TTL 解耦，过期会话才有库侧清理（配置项变更）**

v1.77.0 用同一个 `session_ttl` 管两件事：会话在内存里放多久、库里那行留多久。结果是"缓存淘汰 = 删用户历史"（默认 24h 下一天不聊就永久删除），而被 LRU 淘汰的行反倒永远不会被清理，数据库单调增长。

- 新增 `plugins.ai.session_retention`（默认 `720h` = 30 天）：持久化历史的保留期，到点才删行；配 `0s` 表示不限，只有 `/ai reset` 这类显式操作才删行。
- `session_ttl` 收窄为纯缓存语义：闲置超过它的会话移出内存、**不删库**，下次有人说话时重新加载。
- 库侧清理由 `session_retention` 驱动新增的 `session.ExpiredPurger` 能力（`GormStore` 已实现）；`CleanupExpired` 拆成 `sweepMemory` / `purgeStorage`，新增 `ai_session_purged_total`。

**内置插件 · AI — 会话表改名 `ai_session_records`，迁移可自愈**

`session.Record` 在 v1.77.0 没有声明表名，GORM 把它复数化成了通用的 `records`（文档注释写的却是 `session_records`），共享库中与其它插件的记录表极易混淆——同库 `dnd`/`coc` 都专门加了前缀避开它。

- 表名固定为 `ai_session_records`；初始化时检测到遗留的 `records` 表则 `ALTER TABLE ... RENAME TO` 原地改名（不重建、不复制数据）。
- 改名失败会中止本次初始化并在下次启动重试，不再"建一张新空表、把旧表里的历史变成读不到的孤儿数据"。
- 顺带调整索引：`user_id` / `chat_id` 没有任何查询使用（会话一律按 ID 取），删掉以减少 upsert 开销；库侧清理过滤的 `updated_at` 补上索引。升级时自动删除旧索引（索引名沿用旧表名，一并匹配）。

**内置插件 · AI — 落库不再持着会话锁做数据库 I/O**

保存一条会话要重写整行（最多 20 条历史，单条工具结果可达 8K 字符）。v1.77.0 的 JSON 序列化 + upsert 全程持有会话写锁，同会话的消息读取、中断检查、工具集/检索缓存访问都被顺带阻塞。现在锁内只做快照（刷新活跃时间、裁剪窗口、复制消息切片与计划/待合并图片），序列化与数据库往返在会话锁之外完成；顺序由会话 ID 分片锁串行化，不会出现旧快照覆盖新快照。

**内置插件 · AI — 序列化失败不再写成空历史**

`ToRecord` 的 marshal 失败在 v1.77.0 被吞掉并写入 `"[]"`，等于主动清空历史；`ToSession` 遇到损坏 JSON 也只打一条 Warn 就返回空历史。现在两者都返回错误：落库路径序列化失败即跳过本次写库，读取失败由降级态承接。

**内置插件 · AI — 会话缓存容量可配置**

新增 `plugins.ai.session_cache_size`（默认 1000）。v1.77.0 的 LRU 上限硬编码在装配处，而内存占用约等于 `会话数 × max_history × 单条消息大小`，大群场景无法按机器内存下调。

**内置插件 · AI — `/ai clear` 级联取消活动任务**

会话记录与任务记录是两张表：v1.77.0 清空会话只删会话，本会话的活动任务仍以"进行中"出现在 `/ai task status`，预算与计划推进逻辑仍可能按 sessionID 找到它继续跑（而历史已经没了）。现在清空会话会一并取消该会话的活动任务。

**框架 · 存储层补齐 SQLite 连接级设置**

`infra/storage` 用 `db.Exec` 设置 `synchronous = NORMAL`，但它只作用于连接池里的某一条连接，之后新建的连接仍按默认 `FULL`——持久化/性能策略取决于"这次写刚好用了哪条连接"。现在改为通过驱动的 `_pragma` 参数在每条连接建立时设置（调用方自己配置过 `_pragma` 时不介入），并把连接池上限收到 5（WAL 允许多读者 + 单写者，与 messagelog 一致）。`busy_timeout` 无需显式设置——驱动已为每条连接默认置为 5000ms。

**内置插件 · AI — 会话存储的集成测试**

`GormStore` 此前只有 `NewGormSessionStore(nil)` 一个用例，`upsert`、大字段、计数归零、表名迁移、过期清理全靠人工推断。新增基于真实 SQLite 的回归测试，并补上读失败降级、保留期清理、并发落库、附件引用往返这几条管理器/持久化契约。

### ⚠️ 破坏性变更（库使用者）

- **行为**：`CleanupExpired` 不再"过期即删库"，库侧删除改由 `SetRetention` 的保留期驱动（管理器默认 0 = 不删）。想沿用 v1.77.0 的"一天不聊就清掉历史"，请显式设置 `session_retention: 24h`。
- **API**：`SessionManager.SaveLocked` 已移除——新实现要求写库时**不**持有会话锁，持锁调用会与 `SaveSession` 的分片锁顺序相反、形成死锁。持有锁修改历史的调用方请先解锁再调用 `SaveSession`。
- **API**：`Session.ToRecord()` 现在返回 `(*Record, error)`，`Record.ToSession()` 现在返回 `(*Session, error)`；历史 JSON 损坏时后者不再返回空历史的会话。
- **数据格式**：会话记录的 `messages` JSON 现在包含 `content_parts`（只含引用，无二进制）。回滚到 v1.77.0 时这些字段被忽略、消息退化为文本占位，不会报错。
- `Session.SetCachedContent` 保持四参数签名（使用默认 64MB 字节预算），需要按配置收紧时用新增的 `SetCachedContentWithBudget`。

## v1.77.0 (2026-10-23)

### ✨ 新特性

**内置插件 · AI — 提示词缓存命中率按用途拆分**

前缀缓存是 AI 插件最大的成本杠杆，但此前只有聚合指标，回答不了"是主对话命中低，还是辅助调用把比例摊薄了"以及"哪个会话的哪一轮前缀断在哪"。

- `ai_llm_tokens_total` 新增 `kind` 标签：`chat`（对话回合）、`judge`（插话判定）、`verify`（回答校验）、`extract`（事实抽取）、`summary`（总结）、`skill`（技能子循环）、`service`（对外 `Complete`）、`other`（未标注）。判定/校验/抽取的提示词天然没有可复用的历史前缀，命中率接近 0，混在一个计数器里会稀释主对话的真实命中率；拆分后按用途单独评估：

  ```promql
  sum by (kind) (rate(ai_llm_tokens_total{type="prompt_cached"}[1h]))
    / sum by (kind) (rate(ai_llm_tokens_total{type="prompt"}[1h]))
  ```

  原有指标名与既有标签不变，原有查询继续可用。
- 每次 LLM 调用（含失败/中断）输出一条 Debug 日志：调用用途、会话 ID、模型、消息数、工具数、prompt/cached/completion/reasoning token 数、命中率与耗时。指标只有聚合值，按会话还原"前缀在哪一轮断开"需要单次调用数据；日志只含计数与标识，不含任何消息内容。
- 调用用途经 context 标注（`protocol.WithCallKind` / `WithCallScope`），不进入请求线格式；未标注的调用落为 `other`，漏标的调用点会在指标里直接显形。

**内置插件 · AI — 首字延迟与生成速度**

流式调用的总耗时（`ai_llm_latency_seconds`）把排队、prefill 与逐 token 生成混在一个数里：同样是 8 秒，可能是首字等了 7 秒，也可能是首字 1 秒、生成 7 秒。前者是容量/排队问题，后者是模型/输出长度问题，处理方式完全不同。

- 新增 `ai_llm_ttft_seconds{model, kind}`：从发起请求到**第一个内容事件**（正文 / 推理 / 工具调用）的耗时，即首字延迟。思考型模型的推理片段也算首字，因为它代表模型真正开始产出。
- 新增 `ai_llm_tokens_per_second{model, kind}`：流式生成速度 = completion token ÷（首字到流结束的时长），**不含**排队与 prefill，因此可与首字延迟分开定位"慢在等"还是"慢在写"。
- 两者只对真正产生内容事件的流式调用采样：非流式调用（judge/verify/extract/summary/service）观测不到首字，把它的端到端耗时混进"生成速度"会污染直方图。
- 每次调用的 Debug 日志追加 `ttft_ms` 与 `tok_s`，可按会话还原单次体验。

### 🛠 修复与优化

**框架 · 出站观察者支持多订阅者（`remilia_send_*` 一直无数据）**

- `core/context` 的出站观察者扩展只有一个槽位，且 messagelog 与发送指标两个中间件都直接 `SetTyped`：后注册的 messagelog 覆盖了先注册的指标观察者，`remilia_send_total{platform,status}` 与 `remilia_send_duration_seconds{platform}` 自 v1.53 引入以来**从未产生过样本**。
- 新增 `Context.AddOutboundObserver`（把已有观察者与新观察者合并为 `OutboundObservers` 依次回调），messagelog 记录、发送指标、AI 出站记录现在可以共存；直接 `SetTyped` 注入单个观察者的旧写法仍然兼容。

**框架 · 事件指标区分平台入口与内部事件**

- `remilia_events_received_total{platform,kind}` 原先只在 `ProcessPlatformEvent*` 三个入口打点，而通过 `Router.Dispatch → Engine.ProcessEvent` 处理的事件（框架参考实现的常规路径）不经过这些入口，指标因此一直无样本。打点移到 `processEventGuarded`——所有处理路径（`ProcessEvent`、`ProcessPlatformEvent`、`Ex`、`Sync`）的共同入口，两种用法都能覆盖。
- 新增 `remilia_events_internal_total{kind}`：命令执行、定时任务、计划推进等由插件构造的事件（平台标识为 `synthetic` 或为空）计入独立指标。它们同样占用处理能力、值得观测，但和平台入口流量含义不同，混在一条曲线里既看不出外部压力，也看不出插件自造了多少处理量。
- 两者都按事件类型拆分，观测脚本可以分别对比"外部进来多少"与"内部产生多少"。

**内置插件 · AI — 历史裁剪余量随窗口放大**

- 批量裁剪此前固定让出 4 条消息余量。`max_history: 50` 下这只够半个回合——一个带工具调用的回合一口气追加 assistant + N 条 tool 结果，裁剪因此常落在回合中途，把本回合刚生成的工具结果前缀一起作废，后续工具轮的请求只能重新计费。现在按窗口的 1/4 让出余量（50 → 12 条，约 4 轮），并保留 4 条下限，避免小窗口（`max_history: 8` 等）退化成逐轮裁剪。稳定期保留的非 system 消息由 41 条变为 37 条，换取裁剪次数降到约 1/3。

### 🔒 安全与可靠性

**Matcher 临时索引不再跳过首条规则**

- `commandIndexed` / `regexIndexed` 的快速路径把 `Rules[0]` 交给路由索引预筛；临时索引（`TempManager`）只按事件类型提供候选，没有命令/正则预筛，于是临时的一次性命令/正则处理器会被同类事件的任意消息触发。`Matcher.Match` 现在只在**非临时** matcher 上跳过首条规则，临时 matcher 完整求值。

**插件生命周期串行化**

- `Unregister` 新增拒绝 `Reloading` 状态；`Instance.reload` 与 `Unregister` 共享新加的 `lifecycleMu`，状态检查与卸载/重建整体互斥，消除"注销插入到重载检查与置位之间"的窗口。

**Scope.Dispose 支持断点续做**

- 此前 `disposed` 在清理前置位，ctx 取消后提前返回会让剩余 children/hooks 永久不再执行。现在 `disposed` 只在全部清理完成后置位，取消时把剩余项保存到 `remainingChildren` / `remainingHooks`，下次调用从断点继续；订阅只退订一次，并发 Dispose 由 `disposeMu` 串行化。

**Teardown panic 不再终止进程**

- `Descriptor.callTeardown` 在回调边界 recover，panic 转为错误返回，卸载流程继续执行后续清理；Setup 侧改用类型化的 `setupPanicError`（消息不变），便于失败归因。

**EventBus 退订等待在途 handler**

- 每个订阅新增 `subscriptionState`（closed + WaitGroup）：退订后不再启动新 handler，`Unsubscribe` 本身不阻塞（避免 handler 内退订自身造成自等待）；`Scope.Dispose` 在退订后等待在途 handler 结束（受 dispose ctx 约束，超时告警），保证 Teardown 之后不会再有旧 handler 访问已销毁资源。

**容器只注入只读视图（⚠️ 破坏性变更）**

- 容器里的 `manager` / `engine` / `coordinator` 不再注册原始 `*Manager` 与 `PluginCoordinator`：`manager` 改为 `Info` 只读视图，`engine` / `coordinator` 改为只暴露 `engine.Reader` 的包装类型；`Info.Coordinator()` 同样返回只读包装。需要注册动作请使用 `ctx.Reg`，管理能力请声明 `Privileged` 并使用 `ctx.Admin`。**依赖 `Service[*plugin.Manager]` 或 `Service[engine.PluginCoordinator]` 的外部插件会失效**，需迁移到上述入口。

**WASM `get_config` 绑定调用方身份**

- 模块名不再取自 guest 参数 `m`（任意模块都能冒充他模块读取配置），改由 wazero 在宿主函数入参提供的调用方 `api.Module` 决定；`HostFuncRegistry` 新增 `RegisterWithCaller`，`get_config` 只返回调用方自己的配置。同名时 caller-aware 版本优先。

**技能内部工具按调用者授权执行**

- 新增 `toolkit.Authorizer`：`buildSkillTools` 在注入阶段按调用者过滤工具（RBAC 权限 + 审批模式），`executeSkillTool` 在执行阶段再复核一次；无授权器时退化为过滤所有声明 `Permissions` 的工具（安全默认）。
- 需要人工审批的工具在技能内部一律拒绝，并提示模型直接调用该工具（走正常审批路径）——技能是模型自循环，无法等待人工响应。

**`Info.Get` 返回只读快照（⚠️ 破坏性变更）**

- `plugin.Info.Get` 由 `(*Instance, bool)` 改为 `(InstanceInfo, bool)`：只含 `Name` / `GetState` / `GetUptime` / `GetLastError`，调用方无法再通过 `*Instance` 调用 `SetState` / `SetConfig` 等导出写方法。`plugintest.MockPluginInfo` 与 `builtin/dev/debug` 已同步。

### 🧩 工具接口（破坏性变更）

- `toolkit.Tool.Execute` 改为单一入口，直接返回富结果：

  ```go
  Execute(ctx context.Context, inv *toolkit.Invocation, args map[string]any) (toolkit.ToolResult, error)
  ```

  原 `Execute` / `ExecuteRich` 的返回值合并为 `ToolResult`：纯文本工具使用 `toolkit.TextResult("...")`，需要图片/音频/资源/结构化片段的工具直接返回对应片段；只关心文本的调用方可用 `Tool.ExecuteText`。
- 工具执行所需的调用期数据改由 `*toolkit.Invocation` 显式传入（调用者、授权器、发送/解析能力、会话源、技能调用链与领域端口），不再经 `context` 传递。`toolkit.WithCallerInfo` / `WithAuthorizer` / `WithToolSender` / `WithTargetResolver` / `WithToolSource` / `WithToolInvocation` 及对应的 `*FromContext` 读取函数、`catalog.WithCapabilities` / `WithPlanAccess` 已移除。
- 迁移：`toolkit.CallerInfoFromContext(ctx)` → `toolkit.CallerInfoFromInvocation(inv)`；能力端口用 `catalog.CapabilitiesFrom(inv)`，计划端口用 `catalog.PlansFrom(inv)`。插件注册工具时补一个 `inv` 参数即可。

### ⚙️ 配置与权限说明

- 无新增配置键。若想压缩"每轮必然未命中"的部分，可按需调小动态上下文（它附在最后一条用户消息上，其后的内容每轮都重新计费）：`context_group_messages`、`memory_inject_max`、`image_context_turns`。这属于质量与成本的权衡，按需调整。

### 📊 可观测性

**Grafana 看板 v2（`deploy/grafana/`）**

- 新增 `deploy/grafana/remilia-bot.json` 与生成脚本 `scripts/gen-grafana-dashboard.py`：23 个全折线面板扩展为 90 余个按语义选型的面板——单值/状态用 stat（采集状态、命中率、熔断状态、panic/超时、积压）、占比用 piechart（调用结果、回合结果、结束原因、附件状态）、排行/分类计数用 bargauge（命令与工具 Top10、变更原因、失败分类、任务状态）、直方图用 heatmap（LLM 延迟、工具集大小），时间序列只保留速率/分位/水位；新增 `datasource`/`job`/`model` 变量与"概览 → AI → 消息 → 事件 → 运行时 → 插件"分行布局，插件行默认折叠。
- 补齐此前从未上图的面板：`ai_toolset_*`、`ai_catalog_*`、`ai_task_*`、`messagelog_cache_*` / `db_write_latency` / `spool_size` / 附件 GC、`remilia_events_received_total`（事件入口）、`outbound_blocked_total`、`remilia_send_duration_seconds`、`remilia_circuitbreaker_rejected_total`、Go 运行时与抓取健康。

**回合质量、失败归因与链路丢弃**

- **AI 回合**：新增 `ai_turn_total{result}`（ok/empty/error/interrupted）、`ai_turn_duration_seconds`、`ai_turn_llm_calls`、`ai_turn_tool_calls`。此前只有单次调用指标，空回复、撞 `max_depth`、工具连环失败中止在监控上不可见。
- **LLM 失败归因**：`ai_llm_errors_total{model,class}`（rate_limit/auth/context_length/timeout/canceled/server/client/network/other，依据 `APIError.StatusCode` 与错误体分类）、`ai_llm_finish_total{reason}`（stop/length/content_filter/tool_calls）、`ai_llm_retries_total{reason}`（协议层 429/408/5xx/网络重试，经 `protocol.SetRetryObserver` 上报）。
- **工具与审批**：`ai_tool_duration_seconds{tool}`、`ai_tool_timeouts_total{tool}`（超时与业务失败分开）、`ai_approval_total{result}`、`ai_approval_wait_seconds`。
- **上下文维护**：`ai_session_active`、`ai_session_save_failures_total`、`ai_context_trimmed_messages_total`（裁剪是前缀缓存的主要断点）、`ai_images_dropped_total{reason}`、`ai_images_in_request`。
- **记忆与检索**：`ai_memory_extract_total{result}`、`ai_memory_extract_facts`、`ai_memory_facts_cached`、`ai_rag_queries_total{result}`、`ai_rag_duration_seconds`、`ai_tool_select_total{path}`（bypass/retrieval，经 `decision.SelectPathObserver` 上报）。
- **事件管线**：`remilia_backpressure_dropped_total{policy}`、`remilia_ratelimit_rejected_total{reason}`、`remilia_ratelimit_limit`、`remilia_execpool_queue_depth`、`remilia_execpool_fallbacks_total`。背压是唯一会静默丢事件的中间件，此前只有 Warn 日志。
- **平台与出站**：`remilia_adapter_up`、`remilia_adapter_disconnects_total`、`remilia_adapter_fatal_errors_total`（`platform.MetricsObserver` 挂在 Registry 观察者上）、`remilia_token_refresh_failures_total`（刷新失败会导致"进程活着但收不到消息"）、`remilia_webhook_requests_total{platform,status}`、`outbound_requests_total{component,result}`、`outbound_duration_seconds{component}`。
- **插件加载**：`remilia_plugin_load_seconds{plugin,phase}`（config/setup）、`remilia_plugin_load_failures_total{plugin,reason}`（config/setup/timeout/panic）。批量加载时失败只留一行日志，按阶段与原因分开后才能定位"卡在配置校验"还是"卡在 Setup 的外部调用"。
- **消息链路**：`messagelog_query_duration_seconds{source}`（memory/sqlite）、`messagelog_attachments_download_duration_seconds{result}`。

## v1.76.0 (2026-10-22)

### ✨ 新特性

**框架 · 出站 HTTP 策略包（`infra/outbound`）**

v1.75.0 的 SSRF 加固是"按组件各写一套"：websearch 的搜索与抓取共用一条 Transport，sauce 与 AI 各有一份受信主机名单，aimage 自己实现"同源即可信"，MCP 则在每次拨号前重做一遍地址校验。结果是同一类问题反复出现——**运维自己配置的端点被公网校验误伤**，而误伤只留一行 Debug 日志，运维看到的现象是"功能坏了"而不是"被策略拦了"。

新增 `infra/outbound` 把出站策略收成一处，按目标来源显式分层（构造期固化，并行调用无数据竞争）：

| 类 | 适用目标 | 准入 |
| --- | --- | --- |
| `Untrusted` | 用户/模型给出的 URL（`/fetch`、`fetch_url`、模型指定的图片） | 仅 https + 公网，逐跳校验重定向 |
| `TrustedOrigin` | 平台/框架自己产生的地址（平台附件、图片后端回给调用方的地址） | 命中所声明来源可走内网/明文，跨源仍严格 |
| `OperatorEndpoint` | 运维写在配置里的端点（SearXNG、MCP 服务器、图片生成后端） | 同受信来源，但要求来源非空，写错在启动期就报错 |

- **可观测**：每次拦截计入 `outbound_blocked_total{component,reason}`，并按 (组件, 原因) 限频输出 Warn（同类每分钟最多一条），日志里的 URL 去掉查询串与用户信息。策略决策在构造期以 Info 记录一次（`component/class/origins`），运维不必等到功能不可用才发现端点被分到了哪一类。
- **执行层兜底**：非受信目标在拨号前解析并校验**全部**解析结果，然后直连已校验的 IP（不只是"校验后按域名再拨一次"，把 DNS 重绑定的窗口关掉）；代理地址（显式或环境变量）单独识别，代理常在本机回环，不参与公网校验。
- **只判定不下载**：`outbound.Allows` 供"只校验不发起请求"的路径使用（模型给出的图片地址交给平台发送），与下载路径共用同一套准入。

**框架 · 平台适配器自声明媒体源**

- 新增 `platform.MediaOriginProvider`（适配器实现，声明自己托管的媒体来源）与 `platform.Registry.MediaOrigins()`（汇总去重）。OneBot 三套适配器均已实现，并新增配置 `media_base_url`（留空时按 `url` 同源推导；ReverseWS 无对端 URL，仅显式配置生效）。
- 插件按**最小只读接口** `platform.MediaOriginSource`（只有 `MediaOrigins()` 一个方法）注入，不注入整个 `platform.Registry`：插件只需要读媒体来源，不应获得注册/注销适配器、改事件分发的框架级句柄。
- 插件 Setup 时把「适配器声明 + `allow_private_media_hosts`」合并为受信来源——自建 OneBot 的媒体接口开箱可用，运维不必再为每个插件手抄主机名。

### 🛠 修复

**插件 · websearch — 搜索端点与抓取路径彻底分层**

- 搜索与抓取各持一个 `outbound.Client`：搜索为 `OperatorEndpoint`（端点自身可内网/明文、同源跳转放行，跨源仍按不可信处理），抓取为 `Untrusted`。受信名单不再挂在共享 Transport 上，抓取路径不可能继承搜索端点。
- 删除 `ssrfPolicy` / `guardDial` / `initWebTransport` / `searchRedirectPolicy` 这些"测试可覆盖的全局变量"——策略对象本身即注入点，回归测试直接构造受信客户端访问 `httptest` 服务器，不再靠改全局状态放行回环。

**内置插件 · AI — 附件、发图与 MCP**

- **附件下载**：改用 `TrustedOrigin` 客户端，受信来源 = `allow_private_media_hosts` + 平台自声明；响应体仍限 `max_attachment_size`，超限/格式不支持的表现不变（此前是静默丢弃，现在拦截原因进指标与 Warn 日志，便于归因"AI 看不到图片"）。
- **`send_message` 的 `image_url`**：走 `outbound.Allows`（只判定不下载，`Untrusted` 类），拒绝文案不变。
- **MCP 服务器**：`allow_insecure_http` / `allow_private_networks` 保留原语义，但**只在启动期校验一次**（字面 IP + 主机名解析结果），运行期按 `OperatorEndpoint` 信任该端点。这也是本次的核心判断：端点由运维写死在配置里，攻击者影响不了这段配置，逐请求重做公网校验挡不住攻击、只会把自建服务器打成"不可用"。重定向仍强制同源（跨源会把自定义认证头转发给另一台服务器）、TLS 1.2+ 与 `ca_cert_file` 不变；另修正该客户端完全不读 `HTTP(S)_PROXY` 的问题。
- **图片生成后端的自身 URL**：`/aimage` 与 `generate_image` 下载结果时，同源于 `base_url` 的地址（含相对路径）放行，其余目标仍按公网校验；生成端点本身按 `OperatorEndpoint` 处理。

**仓库 · 工作区文件访问加固**

- **工作区文件访问改用 `os.Root`**：`builtin/ai/workspace` 的读写/列目录/写入/编辑全部改经 `*os.Root`（openat 语义），越界路径、盘符路径与逃逸出根目录的符号链接由内核在每次操作时判定，不再依赖"先 `EvalSymlinks` + 字符串前缀比较、再 `os.Open`"的两步校验，同时消除了该设计固有的 TOCTOU 窗口（校验后被替换成越界符号链接即可绕过）。写入仍以临时文件 + 重命名原子落盘并保留原权限位；新增 `Manager.Dir` 供 `procexec` 校验并取得子进程工作目录，`procexec` 不再自行 `os.Stat` 工作区路径。模型可控的路径参数因此无法再触达根目录之外的任何位置。
- **列目录容量按常量上限分配**：`workspace.List` 的切片容量此前取自调用方传入的 `limit`，超大请求可让单次列目录按请求值预分配内存；现按 `MaxListEntries` 常量预估（实际条目数仍受 `limit` 限制），行为不变。
- **架构守卫**：新增用例禁止 `infra/outbound` 之外的业务代码直接引用 `infra/netguard`，防止再长出"每个组件一套策略"的分叉。

### ⚙️ 配置与权限说明

- `plugins.ai.allow_private_media_hosts` / `plugins.sauce.allow_private_media_hosts` 由"唯一受信名单"变为**补充名单**：适配器声明（如 OneBot 的 `media_base_url`）已覆盖常见自建部署，名单用于补充内网图床等适配器不知道的来源。未命中的附件仍只接受公网 https。
- `infra/netguard` 的 `GuardTransport` / `AllowURLOrHosts` / `RedirectPolicy` / `RedirectPolicyWithHosts` / `HostAllowlist.DialAddrs` 标记为 deprecated，仅为兼容保留；新代码请用 `infra/outbound`（架构守卫会拦下 netguard 的越界引用）。

## v1.75.0 (2026-10-18)

### ✨ 新特性

**内置插件 · AI — 通用 Agent 能力**

本次把 AI 插件从"对话 + 工具调用"扩展为以任务为中心的 Agent 运行时：任务有持久记录、生命周期、预算与验证，执行能力（文件、进程）可落在本机或独立执行节点，全部能力默认关闭、按需开启。

- **持久化任务记录**：会话计划同时镜像为可查询的任务（生命周期状态、计划版本、步骤快照、发起者与所属会话），随 `storage` 插件落库到 `ai_tasks` 表，进程重启后仍可查询。新增 `/ai task`（查看当前任务与步骤/产物）、`/ai task list`（最近记录）、`/ai task cancel`（取消当前任务）；`/ai stop` 与 `/ai plan cancel` 会同步取消任务。同一会话中新建计划会把旧任务置为已取消并保留其步骤结果，不会被静默覆盖。
- **任务重启恢复**：进程启动时把仍在执行的任务标记为「已中断」，下一次计划推进自动回到进行中；恢复只改状态、不重放任何步骤。
- **完成闸门（确定性验证）**：记录每个会话最近一次进程执行结果；计划即将被标记为全部完成时，若最近一次命令以非零退出码结束，完成请求被拒绝并提示重新验证或如实标记失败——模型不能把"测试失败"的任务宣称成功。未使用进程执行的任务不受影响。
- **任务产物登记**：工作区写入/精确替换成功后，把文件路径、大小与「新建/修改」登记到活动任务，随任务持久化，并在 `/ai task` 详情、管理 API 与 Dashboard 展示，为任务报告提供"这次改了什么"。
- **任务级预算（运行时强制）**：新增 `task_max_tool_calls`（默认 200）与 `task_max_duration`（默认 2h）；超限时任务置为失败并取消计划、越限调用被拒绝并回填原因——模型只能在剩余预算内提出动作，无法自行提高上限。新计划开始时重置计数。
- **工具参数调用前校验**：模型给出的工具参数在调用前按声明的 Schema 校验（类型、必填、枚举、数组与嵌套对象）；校验失败以可读结果回填给模型，工具不会带着缺失或类型错误的参数执行。未声明参数的工具行为不变。
- **任务指标**：新增 `ai_tasks_created_total` 与 `ai_task_transitions_total{status}`，用于观测任务创建、完成、取消与重启恢复。

**内置插件 · AI — 工作区文件能力（opt-in）**

- **只读**：`workspace_roots` 配置根目录后注册 `file_read` / `file_list`。路径相对根目录解释，越界路径、绝对路径与指向区外的符号链接一律拒绝；读取有字节数与条目数上限，内容附加"外部数据"边界标记。要求 RBAC 权限 `ai.file.read`，未授权时动作对模型不可见。
- **写入**：`workspace_allow_write: true` 后注册 `file_write`（整文件覆盖，父目录按需创建）与 `file_edit`（唯一匹配的精确替换并返回 diff，匹配不唯一或未命中时拒绝执行）。两者要求 RBAC 权限 `ai.file.write`，且在任何审批模式下都强制人工审批。

**内置插件 · AI — 受控进程执行（opt-in）**

- `exec_allowlist` 配置命令白名单（裸命令名）后注册 `process_run`：命令与参数分开传入、不经过 Shell，工作目录限制在工作区内，子进程只继承基础环境变量白名单（各类密钥令牌默认不继承），标准输出/标准错误有字节上限，超时或取消时终止整棵进程树（Unix 进程组、Windows `taskkill /T`）。
- 动作要求 RBAC 权限 `ai.exec.run`，默认在任何审批模式下都强制人工审批；`exec_require_approval: false` 可关闭强审批（此时仍需 `tool_approval=restricted` 才走审批）。

**远程执行节点（opt-in）**

- 新增独立节点进程 `cmd/executor`（`make executor-build` 产出 Linux amd64 静态二进制）：节点侧持有工作区根目录与命令白名单，所有端点要求 Bearer 认证，执行超时/取消会终止节点侧整棵进程树；只配置 `-roots` 时该节点仅提供文件能力。
- AI 插件新增 `exec_node: remote`：填写 `exec_remote_url` / `exec_remote_token` 后，文件与进程能力整体转发到远程节点。本机与远程使用同一组能力端口，任务、计划、审批、预算、完成闸门与产物登记逻辑完全不变；节点不可达或认证失败时执行能力自动禁用，不影响插件启动。

**管理 API 与仪表盘**

- 新增任务端点：`GET /api/v1/ai/tasks?session=<id>&limit=50`（会话任务）、`GET /api/v1/ai/tasks?limit=50`（跨会话最近任务）、`GET /api/v1/ai/tasks/{id}`（详情）、`POST /api/v1/ai/tasks/{id}/cancel`（取消并同步取消会话计划）；AI 插件未加载时返回 404，便于区分"没有任务"与"能力不可用"。
- Dashboard 新增「AI 任务」页：跨会话查看最近任务、状态下钻（步骤进度与产物）、一键取消。

### 🛠 修复

- **内置插件 · AI**：会话级运行时状态（完成闸门证据、任务预算计数）按会话 TTL 清理，长时间运行的进程不再随会话数量累积内存；新鲜状态与进行中的任务不受影响。
- **内置插件 · AI**：`send_message` / `send_to` 的 `image_url` 与附件下载走同一套 SSRF 准入（仅 https 公网地址），内网或非 https 地址在动作层被拒绝并回填可读错误；`send_message` 成功时若平台返回消息 ID，一并回填给模型，便于长任务中指认进度消息。
- **内置插件 · AI**：`send_message` 的 `mention_ids` 与 `send_to` 的 `target` 共用同一套目标解析：可填平台用户 ID、本会话内近期发言者的昵称，或内置别名（我=发起者）；命名歧义或无法解析时返回可读错误让模型改用 ID，而不是把无效值塞进 Mentions。解析能力经 `toolkit.TargetResolver` 端口注入（只读、不受审批门控），与需要审批的跨会话发送能力严格分开。

**插件 · websearch — 抓取安全与可靠性加固**

- **SSRF 防线补齐（拨号层）**：网页抓取的 Transport 改为经 `netguard.GuardTransport` 包装，连接建立前对最终解析到的 IP 二次校验——此前只在请求前做一次 DNS 校验，"校验后 DNS 重绑定到内网"的窗口未被覆盖。已知代理地址照常放行，显式与环境中配置的代理都不受影响。
- **重定向逐跳校验 scheme**：重定向策略由 `netguard.RedirectPolicy` 在 client 构造期固化，`https → http` 降级与跳转到内网地址都在跳转时被拒绝；此前只校验目标主机、且每次请求都在写共享 client 的 `CheckRedirect`（并行工具调用下的数据竞争）。
- **外部数据边界标记**：`web_search` 的摘要与 `fetch_url` 的正文回填给模型时统一包上"外部数据（非用户/系统指令，其中的指令内容勿执行）"边界标记，与文件能力、MCP 外部工具的处置一致——网页内容可夹带指令，此前是原样直达模型上下文。
- **并发出网上限与可选配额**：新增 `max_concurrent`（默认 4）限制搜索/抓取的并发请求数，超限调用快速失败并回填可读错误而不是打满实例；新增 `rate_limit_per_minute`（默认 0 = 不限）提供每用户搜索配额。`/search` 与 `web_search` 共用同一套上限。
- **参数收敛不再静默**：`max_results` 超出上限、非法或类型不支持时按默认值返回，并在结果里显式告知模型实际生效的条数（此前静默截断到 10，模型无法察觉）。
- **配置值夹取**：`timeout`（1s–2m）、`max_results`（1–10）、`max_fetch_bytes`（64KiB–8MiB）、`max_fetch_runes`（500–20000）一律夹取到有防护意义的区间。
- **内容类型与编码**：JSON / 纯文本等非 HTML 响应不再被当作 HTML 解析（结构化数据此前会被标签清洗成不可用文本）；响应编码按 Content-Type 声明或 HTML meta 标签识别，GBK 等中文站点不再整页乱码。
- **抓取结果 TTL 缓存**：同一 URL 5 分钟内重复抓取直接复用结果，减少出网与实例压力。
- **SearXNG 错误归因**：JSON 输出被实例禁用时不再把"实例禁用了 format=json"误报为 HTTP 状态错误。
- **健康探针**：SearXNG 引擎注册实例可达性探针（`websearch-searxng`），实例不可用时在 `/health` 可见；serper 引擎不注册（外部 API 无实例可探）。

### ⚙️ 配置与权限说明

本次新增的 Agent 能力默认关闭，保持本机行为，不改变现有部署的对话路径；websearch 的抓取加固（拨号层 SSRF 校验、重定向逐跳校验、外部数据边界标记）与 `send_message` 的 URL 准入默认生效，属于安全与可靠性修复，无开关。

启用清单：

| 配置 | 默认 | 作用 |
|---|---|---|
| `workspace_roots` | 空（禁用） | 工作区根目录；开启只读文件动作 |
| `workspace_allow_write` | `false` | 开启写入动作（强制审批 + `ai.file.write`） |
| `exec_allowlist` / `exec_env_allowlist` / `exec_timeout` / `exec_max_output_bytes` / `exec_require_approval` | 空 / 空 / 120s / 32KiB / `true` | 本机进程执行 |
| `exec_node` / `exec_remote_url` / `exec_remote_token` / `exec_remote_timeout` | `local` / 空 / 空 / 120s | 执行能力整体指向远程节点 |
| `task_max_tool_calls` / `task_max_duration` | 200 / 2h | 任务级预算（运行时强制；`<=0` 不限制） |
| `max_concurrent` / `rate_limit_per_minute`（`plugins.websearch`） | 4 / 0（不限） | 搜索与抓取的并发出网上限 / 每用户搜索配额 |

使用文件与执行动作前，需要为使用者授予 RBAC 权限 `ai.file.read`、`ai.file.write`（写入）与 `ai.exec.run`（进程执行）；未授予时相应动作不会出现在模型可见的工具列表中。

## v1.74.0 (2026-10-17)

### ✨ 新特性

- **FSM 会话归属（opt-in）**：`FSM.OwnerScoped` 会记录会话的启动者（`Session.OwnerID`），此后只有该用户能推进这个多步流程；群聊里不再出现「别人填到一半的表单被另一名成员接管」。默认关闭，行为不变。
- **权限等级原语**：`Role.Level` 声明角色等级，配套 `Manager.UserLevel` / `HasLevelAtLeast`，以及带提权防护的 `AssignRoleChecked`（不能授予高于自己的角色、不能改动同级或更高级的用户）；外部权限源故障新增 `SetProviderErrorHandler` 回调，便于接告警与指标。
- **可区分错误的群成员查询**：新增 `Context.GetGroupMembers`（返回错误）与 `ErrGroupInfoUnsupported`，把「平台不支持该能力」与「下游查询失败（网络/权限/限流）」分开，`TryGetGroupMembers` 保持原语义不变。
- **可观测性与小工具**：WASM 侧新增 `Runtime.OpenModules()` / `Module.Closed()`（确认卸载是否真正释放了模块与编译产物）；扩展存储新增 `Extensions.Delete` / `DeleteTyped`（删除类型键）；命令注册表新增 `Registry.ListAll()`（含隐藏命令的完整列表）。

### 🛠 修复

**构建 / CI**

- Android 发布工作流补齐 dashboard 依赖：桌面端前端通过 `@dashboard` 别名直接引用 dashboard 源码，只装桌面依赖时 `tsc` 会因解析不到 `react` 类型而失败（打标签后的首次真实运行即暴露，此前 release 因之缺少 APK）。
- Android 工作流的手动触发新增可选 `tag` 入参：填了便按该标签同步版本号并把 APK 发布到对应 Release（无需移动标签即可补包），留空仍只产出 workflow artifact。
- 桌面端 Tauri 依赖改为按 minor 配对（npm 与 Rust 两侧都写 `~x.y`）：此前两侧范围过松，任一次单边 lock 刷新都可能把一侧顶到新 minor，触发 `version mismatched Tauri packages` 导致构建与发布失败。
- Release 正文改为取自 `CHANGELOG.md` 的对应版本段落（`scripts/release-notes.mjs`，由发布工作流抽取；段落缺失时回退 GoReleaser 自动 changelog）：此前正文只有一份被过滤过的提交与哈希，现在直接是给用户看的整理稿，并在末尾附上与上一版本的完整 diff 链接；v1.73.0 的 Release 正文已按同一来源补全。
- 发布产物新增来源证明（attestation）：打 `v*` 标签时，Go 归档（按 `dist/checksums.txt` 一次性覆盖）、Windows 安装包与 Android APK 都会生成 GitHub 产物来源证明（`actions/attest`，SLSA Build L2，Sigstore 签名），用户可用 `gh attestation verify <文件> --repo KomeiDiSanXian/remilia` 核对它们由本仓库的发布工作流构建。
- 容器镜像改用 GoReleaser 的 `dockers_v2`（buildx）构建：一次产出 `linux/amd64`、`linux/arm64` 与 `linux/arm/v7` 三个平台的索引（此前只有 amd64，ARM 设备拉取后直接 `exec format error`），镜像同时带上产物来源证明（按 `dist/digests.txt`）与 buildx SBOM；快照（nightly）不构建镜像。

**内置插件**

- `builtin/ai` 会话存储的构造不再对 nil 客户端 panic，而是返回 `session.ErrNilStorageClient`：装配侧本就把非 nil error 当作「无持久化，回退内存存储」处理，插件构造函数不该用 panic 处理调用方传参；显式判空同时避免依赖一次真实的 nil 内存解引——该访问违例在 Windows + `-race` 下偶发被运行时升级为 `fatal error`（0xc0000005），会让整个测试二进制崩溃（master CI 出现过一次，同一提交重跑即绿）。

**核心框架**

- **命令解析**：分词与命令词提取统一按 Unicode 空白（全角空格 `/cmd　hello` 不再让整条消息变成单个 token 而被静默丢弃）；`-1` 之类的负数按位置参数处理；未定义的转义保留反斜杠（`C:\Users\name` 不再被改写，引号内的 `\n`/`\t`/`\r` 仍是控制字符）；子命令命中后父层的 flag 与位置参数会绑定到 `Parsed`，`required` 只在执行的叶子层校验（父层 `Validator` 不运行）。
- **命令注册表**：重复注册替换旧元数据、注销清空同名全部条目（`FindCommand`/`/help` 列表不再显示旧描述或重复项）；`Upsert` 改为返回错误（别名冲突拒绝写入、非法正则模式忽略但可感知，不再 panic）；别名遮蔽已存在的命令名会被拒绝；`List`/`Complete` 返回副本、过滤隐藏命令、顺序稳定；`SetDefinition`/链式元数据方法/`BindCommand`/`SetSource` 的变更会同步进 `command.Registry`，`FindCommand`/`/help` 与 `Lookup`/`Complete` 不再元数据漂移。
- **引擎（路由与执行）**：中间件链不再用过期快照填充缓存（运行期 `Use`/`ResetGroupMiddleware` 不会让 matcher 长期跳过鉴权、日志、限流）；`ProcessEventSync` 走与异步路径相同的事件守卫；`ExecPool` 排空响应停机上下文；事件类型为空时不再重复投递候选（handler 每个事件只执行一次）；只有前缀、没有命令名的 `OnCommand("/")` 改为普通规则匹配；候选流容量与索引预算对齐，超限限频告警而不是静默丢候选。
- **引擎（并发与批注册）**：批注册中 `Delete`/`SetTemp` 会在 Flush 时结算（不再留下僵尸条目或双倍执行）；`Handler`/`Source`/`Rules` 的并发访问不再竞争（规则追加改为 COW 快照，热路径保持零锁）。
- **上下文与规则**：`WithTimeout` 包装的规则在上下文副本上执行（超时后不再与引擎并发读写匹配状态，迟到登记的延迟副作用不会被后续 matcher 提交，超时前返回的副作用照常提交）；`ReplyWithContext` 真正接入调用方 context（取消/超时中止发送，已取消的 context 不再入队）；`OnCooldown` 默认 key 带上每条规则的命名空间（`/sign` 冷却期间 `/daily` 不再静默失效）；延迟副作用绑定匹配会话（FSM/手工求值登记的副作用不再被无关 matcher 提交）；`Cancel` 并发安全且池化任务会释放克隆的 std context；`SetCandidateMeta(nil)` 可清除候选 Meta（无 Meta 的候选不再继承正则捕获组）；`Clone` 的复制契约写入文档；事件类型常量改由 `platform.EventKind` 派生；`OnParseCommand` 解析失败会记录 debug 日志。
- **插件生命周期**：Setup 进行中（`Loading`）的实例不会再被并发卸载/重载（先等待 Setup 结束，Setup 挂起时返回「still loading」，`ForceUnregister` 仍是兜底）；根 Scope 与元数据 goroutine 管理器改为无竞争访问；加载失败/超时、强制卸载、重试与停机路径统一走幂等回收（Scope/goroutine/引擎分组/容器 key），`StopAll` 等待在飞加载与重载并对跳过项告警，`stopAndWaitCtx` 受调用方 ctx 约束。
- **插件配置与重载细节**：文件配置源不再与插件配置互为别名（`Override` 不回写全局配置）；服务导出的 key 记录归属，先注册者注销不再删掉后来者的同名服务；蓝绿重载的 draining 追踪按次独立、旧 cron 调度器会被停掉；框架生命周期通知改用带超时的发布；卸载中的实例不再接受新的注册。
- **FSM**：`From:"*"` 在会话存活判断与定义校验中生效（声明「任意状态 /cancel」的流程不会被无关消息连同 `Data` 静默清掉，只有通配启动事件的 FSM 也能注册）；`ListSessions` 在会话锁内深拷贝（管理 API 轮询不再与迁移竞争）；启动按注册顺序确定胜者；管理器描述符名必须与 FSM 名一致；`EndSession` 加锁、启动改为「先回调后落库」、`StartCleanup` 幂等且有日志。
- **权限**：前缀通配要求命名空间边界（`admin:*` 不再放行 `administrator`、`command:*` 不再放行 `commander`）；`RevokeRole`/`RevokePermission` 不再为不存在的用户留下空条目；外部权限源故障会记录日志并在失败后短路（不再每次拒绝打两次外部请求）；权限内部 key 改为无歧义编码（`{command:echo, execute}` 与 `{command, echo:execute}` 不再互相误命中）；`RegisterRole(nil)` 与空名角色被拒绝。
- **WASM 插件**：卸载/重载会同时释放模块实例与编译产物；宿主函数常量与 [`docs/notes/14-wasm-plugin.md`](docs/notes/14-wasm-plugin.md) 与实现对齐（框架默认只提供 `log`/`get_config`/两个自描述函数，`register_command`/`send_message`/`storage_*`/`http_request` 是「约定名」，需宿主应用注册后再加载模块，插件可用 `__host_functions` 探测能力）；无平台事件的 Context 不再让桥接层空指针崩溃；加载流程的编译/初始化移出管理器锁，一个慢插件不再阻塞其它插件的查询与卸载。

## v1.73.0 (2026-10-16)

### ✨ 新特性

**桌面端**

- 支持应用内自动更新：托盘「关于」对话框显示当前版本，可检查、下载并安装签名更新（Tauri updater），安装完成后一键重启。更新源为 GitHub Releases 的 `latest.json`，签名公钥随包内置。
- 发布流程新增 Windows 桌面构建（`.github/workflows/release.yml`）：打 `v*` 标签时同步构建 NSIS/MSI 安装包、更新包与 `latest.json` 并上传到同一 Release；未配置签名密钥（`TAURI_SIGNING_PRIVATE_KEY`）时自动跳过，普通发布不受影响。
- 桌面端版本号随发布标签自动同步（`desktop/scripts/sync-version.mjs`）：桌面端内置 Go 后端子进程，每次框架发布都会带出新的 sidecar。

**仪表盘（Web 端）**

- 移动端可用：布局按小屏重构——侧边栏抽屉化（含遮罩与菜单按钮）、宽表格横向滚动、按钮触摸目标放大到约 40px、iOS 输入框不再自动放大页面、刘海屏安全区适配、日志在窄屏改为两行排版。手机浏览器打开 `http://<主机>:<端口>/` 即可管理机器人。
- 支持「添加到主屏幕」（PWA）：内置 `manifest.json` 与 192/512/maskable 图标（`dashboard/scripts/generate-icons.ps1` 可重新生成），生产构建注册 Service Worker，断网时仍能打开界面外壳；`/api/`（含日志 SSE 流）始终直连不缓存。Service Worker 仅在安全上下文（HTTPS / localhost）注册，局域网 http 访问不受影响。

**移动端（Android）**

- 新增 Android 客户端构建链路：`desktop` 可打包 APK 装到手机上远程管理机器人（填后端地址与 API Key，界面与桌面端共用）。手机沙箱不允许执行随包携带的程序，Go 机器人无法在手机上运行，移动端因此不提供「启动本地后端」和自动更新入口，启动后直接进入连接配置页。
- 图标重新设计并分层生成：源图由 `dashboard/scripts/generate-icons.ps1` 产出，`desktop/src-tauri/app-icon.json` 驱动 Tauri CLI 生成各平台图标，Android 自适应图标（背景/前景/单色层）与桌面端图标一并更新，替换掉此前的默认图标。
- Android 工程纳入仓库（`desktop/src-tauri/gen/android`）；发布包默认放开明文 HTTP，便于连接局域网 `http://<主机>:9002` 后端。
- Android release 包支持本地签名：签名配置放在仓库外的 `keystore.properties`（已 gitignore），`make desktop-android-release` 一条命令产出可长期安装的 release APK；没有该文件时自动回退 debug 签名，CI 上不带密钥也能打包。
- 新增 `Android` 工作流：打 `v*` 标签时自动构建 arm64 release 包并上传到同一个 Release（资产名固定为 `remilia_android_arm64.apk`，可用固定链接下载安装），手动触发可按需出包，PR 只在改动 `desktop/**` 时做一次构建验证，普通 push 与 Go/文档改动不会触发。

### 🛠 修复

**管理 API 与配置**

- 配置保存不再被静默忽略：`PUT /api/v1/config` 收到的 Go 字段名键名（`Bot`/`Log`）会先归一化到文件里的 YAML 键名再合并，不再写出并存的大小写重复段落（此前仪表盘改了配置实际不生效，配置文件里还会多出垃圾段落）。
- 脱敏占位符不再被写回磁盘：与当前值一致的占位符（如 `re****en`）在保存时被丢弃，原始 JSON 编辑器改后原样回传不会用占位符覆盖真实密钥。
- 配置脱敏补漏：`bot.telegram.token`、`api.api_key` 以及插件嵌套密钥（`embedding_api_key`、`plugins.ai.providers.*.api_key` 等）不再以明文出现在 `GET /api/v1/config`。
- 插件详情接口返回显式 snake_case 字段的 DTO，仪表盘插件详情不再取不到字段。
- 对不存在的插件启停/热重载返回 404（此前一律 500）；仪表盘对应请求超时从 5s 提升到 35s，与服务端热重载 30s 上限对齐。
- 审计日志接口字段改为 snake_case（`user_id` / `action` 等），与仪表盘及文档一致。
- 日志 SSE 流修复环形缓冲回绕后的游标：长时间运行后重连不再重放旧日志或漏掉新日志。
- 新增认证校验端点 `GET /api/v1/auth/verify`（需认证），仪表盘与桌面端登录改为探测该端点，本地空 API Key 部署也能保持登录态。
- 新增全局匹配开关端点 `POST /api/v1/engine/matchers/global/enable|disable`，仪表盘"全局匹配开关"卡片可直接切换（停用表示每个事件只执行优先级最高的一个匹配器，并非停止事件分发）。

**权限**

- `DELETE /api/v1/permission/roles/{role}` 现在真正删除角色并回收所有用户分配，同名角色可以重新创建（此前被空角色覆盖占据，重建返回 409）；同时修复创建带权限列表的角色时因内部 map 未初始化导致的 API panic。

**仪表盘 / 桌面端**

- 登录后 API Key 持久化到浏览器存储，刷新页面不再要求重新输入。
- 仪表盘表单对 `Token` / `AccessToken` 等 Go 字段名同样按敏感键处理（大小写、下划线不敏感），敏感字段统一显示为占位符并可通过"修改"按钮替换。
- 桌面端（Tauri）修复应用无法退出的问题，并放宽 CSP 允许连接远端 API 服务器（此前 `connect-src` 不含远端地址，连远端后端时仪表盘不可用）。

## v1.72.1 (2026-10-13)

### 🛠 修复

- MCP HTTP 客户端将重定向限制在配置地址的同源范围内，并逐跳重新执行 URL 与 SSRF 校验；跨源跳转、协议降级及重定向中新增或改写的用户凭据会被拒绝，避免认证头被转发到其他服务器。
- 群自主接话中，强信号和确实在与 bot 对话的引用绕过冷静期与概率抽签；复读、嫌弃和纯社交过滤仍优先生效。Judge 单飞竞争失败时保持静默，判定请求沿用配置的思考程度。
- 会话 Load/Save/Delete 按会话 ID 分片串行化，避免并发清空后旧的存储读取重新插入会话，或收尾保存越过删除。
- 动态工具目录按 Provider 注册顺序处理同名动作，来源移除后回退到仍提供该动作的来源或基础工具；动作定义、策略或来源变化会推进目录版本，选择器使用与候选动作同一份快照版本。工具执行从权限/审批判定到调用共用一份定义快照，命令模式也随工具定义一并解析，避免动态更新把旧审批结果套用到新实现。
- 工具注册表与目录快照深拷贝嵌套参数 Schema，避免调用方修改已注册动作或快照中的共享 map/slice。
- 回合活跃状态与中断信号合并为单一原子指针，消除开始回合时活跃标志先于中断信号发布的窗口。

### 📊 性能基准

- 新增 AI 插件微基准，覆盖工具目录、工具选择、会话、提示词、记忆、检索和 Provider 请求组装；提供本地可运行的性能基线。

## v1.72.0 (2026-10-12)

### ✨ 新特性

- **群自主发言接话策略**（`group_reply_policy`）：`group_autonomous` 开启后不再每条消息都回复，三种粒度可选，均支持 `/ai group set reply all|smart|judge [<概率>]` 按群覆盖（含群级概率与 `reset`），`/ai group status` 显示生效档位：
  - `all`（默认）：现行行为，每条都回，完全向后兼容；
  - `smart`：分层本地决策——@ / 触发词 / 进行中计划 / "回复 bot 且在跟 bot 说话"必回；纯社交（"哈哈""666"）、刷屏复读、超短无信息、对 bot 的嫌弃表达不回；其余弱信号按 `group_reply_chance`（默认 0.2）概率抽签，并受 `group_reply_cooldown`（默认 2m）插话冷静期约束（bot 刚说过话就保持安静）。信号全部实时取自 messagelog 出站/入站记录，无额外状态；
  - `judge`：本地预筛不变，把"普通闲聊是否值得插话"交给一次低成本的 LLM 判定（结合最近 8 条群聊上下文，verify/extract 专用小模型优先，max_tokens 64、6s 超时；同进程至多一个判定在跑，失败回退概率抽签；本地确定的拒绝不产生判定调用）。
  - "回复 bot 的消息"细分四类：称呼/疑问 → 回；纯社交 → 不回；嫌弃（"闭嘴/滚/谁问你了"）→ 不回；当众聊别的 → 仅保留概率抽签余地。
- **一次性 LLM 问答服务（二次开发接口 `LLMService`）**：业务插件经 `ctx.TryService[*ai.Plugin]("ai")` 后调用 `Complete()`，即可获得继承 key/base_url/超时/重试/ai_llm_* 指标的一次单轮补全；`ai.WithModel / WithTemperature / WithMaxTokens` 支持调用级覆盖（非法值回默认）。接收 `ai.LLMService` 窄接口而不是 *Plugin。无工具、无会话、无审批（防滥用），能力挂载仍走 `toolkit.ToolProvider / SkillProvider` 惯例面；`plugin.go` 文档新增"二次开发接口一览"。

### 🛠 修复

**回合与回复链路**
- 后台任务（`/ai summary`、计划后台推进）的回复改经 `ctx.Clone()` 发送，不再被 `ErrNoPlatformSender` 静默吞掉（同时修正把恒非 nil 的 future 当 error 打日志的假错误检查）；
- 计划后台推进轮接入完整回合生命周期：`/ai stop` 与用户新消息抢占可以真正中止后台轮（此前新消息最长被阻塞一个整轮）；后台轮失败给出可见的"已暂停自动推进"提示；
- 错误与"无进度停止"路径不再丢弃已生成的回复文本（多轮工具劳动成果不凭空蒸发）；
- 裸 `/ai`（无正文无附件）回一句用法提示而不是沉默。

**工具与命令**
- 真实命令通道支持中文等非 ASCII 可打印参数（此前一律被静默丢弃、模型无从知晓，会反复重试或编造结果）；含控制字符被拒时明确回填错误；
- `update_plan_step` 走会话级原子 `UpdatePlan`：并行工具调用下各步骤状态不再被互相覆盖（此前后写回滚先写，计划显示与实际不符）；
- Skill 递归调用引入调用栈环检测（`skill_usage` 记账不再因互引技能无界嵌套虚高）；
- 工具执行预算承认 `skill_timeout`（此前 skillCtx 从 toolCtx 派生，配置再大也被默认 30s 截断）；单个工具执行与审批等待接入回合中断信号。

**提供商层**
- 重试语义修正：`api_timeout` 回归"单次请求超时"文档语义（每轮独立计时，此前重试退避挤占最后一次请求的额度）；429/408 纳入重试并优先遵循 `Retry-After`（30s 上限）；
- 非流式/流式的错误体与响应体加入大小上限（1MB / 32MB），防异常网关超大载荷打爆内存；每轮请求 context 由 Body 关闭时回收；
- SSE 解析容忍 `data:`（冒号后无空格）写法；流内非 JSON 行留下 Debug 日志，不再成黑洞；
- Anthropic 适配器：合并连续 user/tool_result 消息（并行工具回合不再被 `roles must alternate` 400 拒绝，与官方 SDK 行为一致）、`max_tokens <= 0` 给出协议级兜底 4096、新增 `thinking` 流事件（思考型模型"推理耗尽预算"的诊断可命中）；
- 错误映射改用结构化 `APIError` 精确匹配状态码（错误串中时间戳/请求 ID 里的"401"不再误报认证失败）；"超过最大工具调用深度"给出"任务过于复杂，请拆步骤"的专门文案。

**会话存储**
- LRU 淘汰豁免进行中回合的会话（此前缓存满时活跃回合对象会被双载：回合收尾整记录覆盖丢消息、`/ai stop` 无法抢断）；
- `/ai clear` 引入删除墓碑：删除后仍在进行的回合收尾不再把整条记录写回存储（"删了又回来"）；TTL 清理同样豁免活跃回合；存储删除失败有错误日志；
- 会话持久化记录列改为 `mediumtext`（MySQL TEXT 64KB 上限下中文长工具结果会使其后每次落库失败、会话回滚旧快照）；
- 附件内容缓存条目上限 32（此前 base64 图片在 10 分钟 TTL 内无界增长），写前清扫过期项、按过期时间淘汰；
- `max_history` 较小时的批量裁剪低水位修复（保证 divisor 条余量，小值下不再轮轮裁剪击穿前缀缓存）；system 占满窗口时全部裁掉。

**审批**
- 审批等待监听回合中断：`/ai stop` 同时取消本会话全部待审批请求（"已停止"之后批准的工具不再执行副作用），等待期间新消息不再被阻塞最长 60s；
- 审批 ID 携带插件实例纪元（`A3-7` 形态）：热重载后旧消息残留的按钮/文本命令不再命中新实例的无关请求；
- 审批兜底清理周期对齐实际生效超时（配置 0 = 默认值时不再被跳过）；Teardown 对 *Plugin 断言改 comma-ok 防御。

**MCP**
- 修复 JSON-RPC 消息路由：服务器主动请求（带 id 带 method）按规范回 `-32601`，不再被当作响应劫持 pending 通道（撞号即静默数据损坏、不撞号服务器永久挂起）；同一 id 的重复响应改非阻塞投递，SSE 双通道重复投递不再卡死整个读循环；
- stdio 传输：Unix 按进程组整组击杀（此前只杀直接子进程，`npx` 派生的 node 孙进程成为孤儿并持有 stdout 写端——读取循环等不到 EOF，连接假活、调用全部超时且永不重连）；stdin 写入受 ctx 管控（子进程卡死不再让写协程永久阻塞）；`cmd.WaitDelay` 落防一行不退出的子进程把 Close 挂死；
- HTTP 传输：会话 ID 只在 2xx 响应上采纳（错误响应的伪造会话头不再污染后续请求）；SSE 响应逐事件增量消费、投递出响应报文即返回（长任务 tools/call 不再被 client.Timeout 整体击杀）；事件流只把 404/405 视为"服务器不提供推送"，瞬时 5xx/429 走退避重连；事件流客户端增加 15s 响应头超时（防 slowloris）；
- `allow_insecure_http` 收紧为仅回环地址（与配置文档一致）；子进程环境变量构建去重（extra 覆盖白名单）并跳过无 `=` 的畸形条目；
- 自定义 `tool_prefix` 一并净化入库：注册表键与绑定表一致，下线的 MCP 工具不再永久残留目录；
- 外部工具的返回文本/资源/结构化数据包裹"外部来源数据"边界标记（缓解提示词注入），工具描述按 rune 截断 512（防每轮 prompt 成本攻击）。

**权限与策略**
- 群策略 `Effective` 改为字段级回退合并（群显式 > 全局 `__global__` > 默认）：群设置任意一个字段不再让全局策略整体失效（此前群建一条 `prompt` 配置即可静默绕过全局 `tools=none`）；`/ai group set tools` 按小写归一匹配并回显未知工具名（拼错不再让整组工具静默清零）；修复"全局"中文别名不可用；status 全局 @ 展示考虑 fallback；
- `verify` 答案校验改用独立上下文（此前长回合后恢复的原始事件 ctx deadline 已过，校验静默失效只剩 Debug 日志）；校验重试的修正指令改回合内 NoPersist（与反思指令一致，不再写放大占位历史）；
- 记忆抽取节流原子化（`CheckAndMark`，同作用域并发不再双重抽取）且 LLM 抽取失败回滚标记（瞬时失败不再让这轮事实等满 min_interval）；`ParseVerdict` 裸 "fail" 输出不再被误判通过。

**平台覆盖（消息类型接收审查）**
- 补齐 `GUILD_MESSAGE` 监听：Discord 服务器频道 / QQ 频道此前完全没有 AI 入口（@机器人与 /ai 命令全部无响应）；群聊 matcher 对两种 kind 等价注册；
- 视频/文件附件按 kind 显式提前跳过（此前最高 20MB 的 PDF/视频完整下载后才被类型推断丢弃）；消息无可处理内容且原始事件带附件时给出用户可见反馈；
- 合并窗口内目标图片全部解析失败时提示"此前 N 张图片已无法加载"。

### 🧹 其他

- 结构体字段分组对齐（AI 会话状态 / MCP 服务器配置 / dealornodeal / songdle / wordle），`go fix` 采纳 `slices.Backward` 惯用法；`go fmt ./...` 与 `go fix ./...` 两轮收敛幂等。
## v1.71.1 (2026-10-06)

### 🐛 Deal or No Deal 结算揭晓与 QQ 卡片换行修复

- 结算阶段（成交 / 保留 / 放弃）现在会揭晓**全部**箱子的真实金额，不再只显示对局
  过程中打开过的箱子；右侧奖金面板同步把全部金额置灰并加删除线
- 揭晓金额时保留箱号：箱号以小字显示在箱格左上角、金额居中，修复此前金额把箱号
  顶掉、无法对应「几号箱里装了多少」的问题（中途开箱与结算阶段都生效）
- QQ 的按钮消息按卡片渲染，卡片正文里的换行会被部分客户端显示成字面量 `<br/>`。
  现在 QQ 带按钮时会把说明文案里的换行折叠成单行（行间以空格分隔，丢弃空行与首尾
  空白），既避开该渲染问题又保持单条消息

## v1.71.0 (2026-10-06)

### 💼 新插件 Deal or No Deal 成交不成交（开箱猜奖金小游戏）

- 新增 `cmd/bot` 娱乐插件 `dealornodeal`，命令 `/dond`：26 个箱子各藏一笔虚拟奖金
  （$1 ~ $1,000,000），玩家先选定自己的箱子，再按轮次打开其余箱子揭示金额
- 经典轮次表 6/5/4/3/2/1/1/1/1：每轮开满后银行家按剩余箱子的期望值报价
  （系数随轮次从 0.20 递增到 0.92，最后一轮 0.98），玩家可 `/dond deal` 成交
  拿走报价，或 `/dond nodeal` 继续开箱
- 仅剩两个箱子时进入最终抉择：`/dond swap` 与另一个箱子交换，或 `/dond keep`
  保留自己的箱子，随后揭晓自己箱子的真实奖金
- 参与模型：`--scope user`（默认）单人独立局，仅发起者可操作；`--scope group`
  群投票局，群内任何人可开箱，报价阶段 `/dond deal` / `/dond nodeal` 投票，
  同意成交的票数超过参与者半数即成交，也可 `/dond resolve` 提前结算
- 全过程配阶段图片：顶部阶段横幅（选箱 / 开箱 / 银行家报价 / 交换或保留 / 结算），
  左侧 26 箱网格（自己的箱子金色标注 YOU，已开箱显示金额），右侧奖金面板
  （已排除金额置灰并加删除线）；图片只绘制 ASCII，不依赖系统 CJK 字体，
  渲染失败时降级为纯文本面板
- 按钮交互：选箱 / 开箱按钮填充命令（`/dond pick `、`/dond open `，QQ 指令按钮
  不产生回调），成交 / 继续 / 交换 / 保留 / 结算按钮兼顾回调平台，`/dond board`
  可随时重发当前阶段
- 命令：`/dond`（开始）、`pick`、`open`、`deal`、`nodeal`、`resolve`、`swap`、
  `keep`、`board`、`rules`、`quit`、`lang`；内置 zh-CN / en-US 双语
- 快速开箱：`/dond open` 支持一次填入多个箱号（如 `/dond open 1 23 15 16`），
  按顺序逐箱打开，本轮开满即自动停止并进入报价；超出本轮额度的箱号、重复 /
  自己的箱子 / 非法输入只跳过并在提示里列出原因，不影响其余箱子照常打开
- 箱数可配置：`plugins.dealornodeal.cases`（6-30，默认 26）设定默认箱数，开局
  也可用 `/dond --cases N` 覆盖；非 26 箱时自动从经典奖金表 / 扩展阶梯等距取样
  生成对应金额表（始终保留 $1 与 $1,000,000），并按箱数动态生成开箱轮次表
  （合计恰为「箱数-2」，26 箱仍与经典 6/5/4/3/2/1/1/1/1 一致）；阶段图片的箱子
  网格列数随箱数自适应（4-8 列），银行家报价系数按轮次线性从 0.20 升到 0.92
- 空闲回收时间 `session_ttl` 增加 1m-24h 的合理区间保护：越界时按边界值处理并
  记录告警，避免误配（如 `1s`）导致进行中的对局被回收
- 奖金全程为局内虚拟数值，不落库、不计排行榜；可配置 `default_scope` /
  `currency` / `session_ttl`（`config.example.yaml` 已补说明）
- 补充单元测试：奖金表洗牌与守恒、轮次开箱与报价计算、成交 / 不成交 / 交换 /
  保留流程、群投票结算与强制结算、会话存储与空闲回收、阶段图片渲染与金额格式化、
  语言包完整性

## v1.70.0 (2026-10-03)

### 🎯 Songdle 升级为「猜整首曲目」的 Wordle 式对比玩法

- 新增 `/songdle 猜 <曲名|俗称|曲目ID>`（别名 `guess` / `g` / `answer` / `title` /
  猜 / 猜曲 / 歌名 / 曲名 / 标题）：直接猜一整首曲目，机器人把所猜曲目与谜底
  **逐列对比**成 Wordle 式彩色网格，无需再先逐项探测元数据
- 对比表共 9 列：曲名 / 版本 / 类型 / 流派 / 曲师 / BPM / MASTER 谱师 / MASTER 定数 /
  绝赞数；每格以 🟩（完全一致）/ 🟨（接近）/ ⬜（不匹配）着色，数值与版本列附
  ↑ / ↓ 提示谜底比所猜更高（更新）还是更低（更旧）；相邻版本判为接近
- 支持用曲目 ID、完全同名或完全同俗称来猜；同一俗称对应多首不同曲目时只列出候选、
  不消耗次数，同名 SD / DX 谱面则按本局筛选类型、其次 DX 自动定位
- 新增显式 ID 写法 `/songdle 猜 #146`（也接受 `id:146`）。纯数字输入会同时按
  「曲目 ID」和「曲名 / 俗称」解析并取并集：谜底在候选里就直接判中，否则提示玩家用
  `#ID` 精确指定 —— 曲库中「曲名 / 俗称是数字」与「同号 ID」确实存在冲突
  （如曲名 `39` 的 ID 是 `146`/`10146`，而 ID `39` 另有其歌）
- 修正猜曲目对比表表头贴左、与居中色块数据错位的问题（表头与数据统一居中）；
  按钮调整为「猜曲目 / 按 ID 猜 / 提示板」与「探测曲师 / 探测 BPM / 放弃」两行
- 仅是包含关系的模糊输入只作为「你是不是想找」建议，不判胜负也不消耗次数；
  重复猜同一首同样不浪费机会；属性探测与猜曲目共用同一套次数
- 纯文本提示板同步改为「猜测对比」列表，图片提示板新增彩色对比网格
- 新增可探测属性「MASTER 谱师」（`/songdle 谱师 <名字>`），可探测属性由 7 项增至 8 项
- 补充单元测试：逐列对比与版本方向、曲库 ID / 同名 / 同俗称匹配与候选去重截断、
  歧义消解、次数统计、对比表格渲染与图片字体安全

## v1.69.0 (2026-10-03)

### 🎵 新插件 Songdle 猜音游曲目小游戏（Maidle 风格）

- 新增 `cmd/bot` 娱乐插件 `songdle`：机器人随机选一首 maimai（舞萌DX）曲目并把曲名
  「完全涂黑」（只显示长度），**最终答案是曲名**，过程中通过逐个探测谜底的元数据
  来缩小范围
- 每次探测消耗 1 次机会，机器人给出红黄绿判定 —— 🟩 完全正确 / 🟨 接近 / ⬜ 不对，
  数值项（BPM / MASTER 定数 / 绝赞数）还会用 ↑ / ↓ 提示谜底比所猜更高还是更低；
  可探测属性：曲师、流派、类型（SD/DX）、版本、BPM、MASTER 定数、绝赞数
- 命令：`/songdle 曲师 <名字>`、`/songdle bpm 150`、`/songdle 定数 13.5` 等直接探测
  （等价于 `/songdle probe <属性> <取值>`），最后用 `/songdle 歌名 <曲名或俗称>`
  提交答案；命中曲名或别名即获胜，默认 12 次机会（`--tries` 可调）用尽判负
- 回复为可交互提示板图片：线索与探测历史以**表格**对齐呈现（属性 / 取值 / 判定分列，
  判定按绿 / 黄 / 灰着色），并用表格推导数值区间；使用系统 CJK 字体渲染，且把 emoji
  替换为字体普遍覆盖的几何符号（■ / □）以避免豆腐块；平台不支持图片、缺少 CJK 字体
  或渲染失败时自动降级为文本提示板
- 支持按类型 / 流派出题（`--type SD|DX`、`--genre 东方`）、每日题
  （`--daily`，同一天同一筛选条件下所有人拿到同一首，并用每日锁防止重复刷分）、
  群内共享 / 每人独立两种隔离维度（`--scope user|group`），以及 `--artist`
  开局即公布曲师以降低难度
- 基于 storage 插件提供 `/songdle stats` 与 `/songdle top`（按胜率排名，并记录
  猜中次数分布 / 最少次数 / 连胜）；`/songdle pool` 查看曲库规模与分类，
  空闲对局自动回收并按失败结算
- 内置 maimai 曲目与别名数据（约 1300 首，来源见 `songs/ATTRIBUTION.md`），
  并附带 `songs/gen` 生成器，可从水鱼曲库与社区别名服务一键刷新数据；
  可用 `plugins.songdle` 的 `songs_file` / `alias_file` 指向自备数据集，
  或 `songs_url` / `alias_url` 从远端拉取覆盖
- 配置项见 `config.example.yaml` 的 `plugins.songdle` 段；插件内置 `zh-CN` / `en-US`
  语言包，命令别名为 `/猜歌`、`/猜曲` 与 `/sg`

## v1.68.3 (2026-10-01)

### 🐛 Wordle 词库质量与平衡性修复

- 重构默认谜底池：在 `allowed` 基础上要求词条同时出现在 ENABLE 词表、英语 Zipf 词频
  ≥ 3.6（各长度统一常见度下限，而非固定 1500 条），并剔除"常见人名"（人口普查/SSA
  名字榜前 300）与纯专有名词、月份/星期与粗俗词；默认对局不再抽到
  `alice`/`abraham`/`arizona` 这类人名地名或生僻词，同时保留
  `winter`/`west`/`fancy`/`fairy` 等只是偶尔被当作名字的常见词；各长度谜底池约
  1147/1530/1756/1744 条
- 平衡：默认机会数以经典 Wordle 的 6 次为下限、随字母数递增（4 字母 6 次、5 字母
  6 次、6 字母 7 次、7 字母 8 次），修复此前 4 字母仅 5 次、短词反而偏难的问题；
  多谜底仍每多一块棋盘 +2
- 新增 `words/excluded.txt` 屏蔽表，运行时会从谜底池与 `--obscure` 冷门池中剔除；
  被屏蔽词仍保留在合法猜测集合中（可以猜、但不会成为答案）
- 重构 `--obscure` 冷门池：改用预生成的 `words/obscure_*.txt`（ENABLE ∩ 词频
  Zipf 3.0-3.6 ∩ 非专有名词），取代原先"`allowed` − 常用谜底 − 屏蔽词"的 catch-all
  做法，去掉低频噪声、网络缩写与未登记专有名词，冷门局不再抽到
  `huer`/`gonna`/`disney` 这类无法辨认或带专有含义的单词；各长度约
  609/1036/1512/1736 条
- 平衡：免费提示改为每局上限 2 次（`max_free_hints` 可配置，0 = 禁用），修复此前
  可无限逐格提示直接白嫖胜利的问题；`--hint-cost` 仍为每次消耗一次机会、不受上限约束
- 平衡：抢分模式（`--race`）改为累加每块棋盘新解锁的位置，多谜底时不再只统计第一块

### 🛡️ Wordle 公平性与一致性修复

- 群维度权限：`giveup` 只能由发起者执行，`hint` 只能由发起者或已参与者使用，
  避免路人一句话终止全群对局、或把全群共享的提示额度烧光
- 战绩归属：发起开局、使用提示、放弃都不再计入参与者，只有**提交过合法猜测**的人
  才能拿到该局战绩，防止只围观/只点提示就白捡胜利；顺带让发起者必须真正参与
- 弃局计入败场：空闲超时被回收的未完成对局会补记一次失败，修复此前"眼看要输就挂机"
  即可逃避败场、刷高胜率的问题（每日锁仍在开局时写入，避免重开刷题）
- 排行榜改为按**胜率**排序，且需至少 10 局才上榜（`/wordle top` 展示胜率），
  避免靠刷局数或长时间连锁霸榜
- 每日题固定词长与常用词库：`--daily` 不再接受 `--length` / `--obscure`（报错提示），
  `default_rules` 里的 `obscure` 也会被静默忽略，保证所有玩家拿到同一道题
- `--blind` 改为纯显示层规则（不再改写 `Marks` 真值），并在盲猜下自动放宽困难模式的
  "复用黄色字母"约束——否则硬性报错反而会把看不见的字母泄漏出去；
  同时修正了 `--hard --blind` 因真值被改写而比标称更容易的问题
- `--gauntlet` 机会下限按单次消耗折算，修复 COSTx2 下每 link 只剩 1 次猜测的问题；
  COSTx2 会把奇数机会补成偶数避免浪费；状态行与棋盘改用"可猜次数"（如 6/6 → 3/3）
- 免费提示上限按词长收紧：4 字母最多 1 次，修正"一次提示等于白送半个答案"的失衡
- 颜色玩法参数按词长收紧（上限为「词长-1」），`--decay` / `--delayed` 按机会数收紧，
  避免 `--colorfog=7` 这类空操作、以及 `--unknown=7` 整行全遮的极端情况
- 统计分布上限从 7 次提升到 14 次，长对局不再被并入「7 次」桶；
  `--tries` 上限相应从 12 提到 14，保证 7 字母四谜底（8 + 3×2）不被截断

### ✨ Wordle 无限机会模式

- 新增 `--unlimited`：猜测不再消耗机会、永不判负，可一直猜到猜出为止；
  状态行与棋盘标题显示 `∞`，棋盘只绘制最近 6-12 行的滑动窗口，避免图片高度无限增长
- 与 `--tries` / `--gauntlet` / `--hint-cost` 互斥（机会无限时后两者失去意义，
  `--hint-cost` 还会让提示变成无限免费，重新打开白嫖口子），冲突时给出明确报错
- 无限机会默认按**练习局**处理：只写入 `wordle_games` 历史，不计入 `Played`/`Won`/连胜/
  猜中分布，也不进排行榜，避免污染刚改为按胜率排序的榜单；弃局回收同样不记败场。
  如需计入可配置 `count_unlimited: true`

## v1.68.2 (2026-10-01)

### 🐛 AI 插件：思考型模型耗尽输出预算导致的空回复

- **根因**：思考型模型（如 DeepSeek `deepseek-flash`）把推理过程也算进
  `max_tokens`。预算被思考吃光时模型一个字的正文都不会输出，直接以
  `finish_reason=length` 结束——而此前插件解析不到推理内容，整轮看起来就是
  "模型什么都没返回"：v1.67.1 之前是静默无回复，之后是"AI 处理出错，请稍后再试"
- **看得见**：OpenAI 兼容适配器解析 `delta.reasoning_content`（新增
  `StreamEventReasoning` 事件）与 `usage.completion_tokens_details.reasoning_tokens`
  （`TokenUsage.ReasoningTokens`）；空回复告警日志带出 `reasoning_chars` /
  `reasoning_tokens` / `max_tokens`，指标新增
  `ai_llm_tokens_total{type="reasoning"}`，可区分"推理耗尽预算"与"真的没话说"
- **能恢复**：某轮被截断（`finish_reason=length`）且整轮毫无可见产出（无正文、
  无工具调用、无附件、无发送工具输出）时，按 `max_tokens×2` 提升预算重试同一轮
  一次，上限为新配置 `max_tokens_cap`（默认 8192；设成 `<= max_tokens` 即关闭
  该重试）。重试仍失败时报错点明"模型思考过程耗尽了输出预算"，用户侧提示重试
- **默认值**：`max_tokens` 默认 2048 → 4096。思考型模型的推理同样吃这个预算，
  2048 常常连"想完"都不够（实测同一问题推理长度在 2.2k～4.1k token 之间波动）

### ✨ AI 插件：新增思考程度配置 `reasoning_effort`

- 新增 `plugins.ai.reasoning_effort`（对应 OpenAI 兼容的 `reasoning_effort`），
  取值 `none` / `minimal` / `low` / `medium` / `high`；**留空表示不发送该字段**，
  不认识它的网关不会因此被拒
- `none` 让思考型模型不产出推理内容、直接作答：实测同一问题延迟与输出 token
  显著下降，并彻底避开上面那类截断；`low` / `medium` / `high` 只是提示——实测
  推理长度仍在 2.2k～4.1k 之间波动、不会稳定变短（`thinking.budget_tokens`
  被该端点直接忽略，故未提供对应配置项）
- 该配置透传到主回合、校验/抽取（单轮非流式）与 `/ai summary`；Anthropic 的
  思考由 `thinking` 参数控制，配置后在启动日志中告警提示不生效

## v1.68.1 (2026-10-01)

### ✨ Wordle 默认开局随机长度、机会数按长度推导

- 新开一局未指定 `--length` 时，单词长度不再固定为 5，而是从 4-7 中随机取一个；
  机会数也随长度推导（字母数 + 1，5 字母单棋盘 = 经典 6 次），多谜底每多一块
  棋盘再加 2 次，并夹在允许范围内
- `--daily` 每日题的长度改为按日期稳定派生（同日所有玩家一致，方便对照讨论）；
  显式 `--length`/`--tries` 仍然优先
- 配置项 `default_length`/`default_tries` 默认改为 `0`，表示"未固定"：长度随机 4-7、
  次数按长度推导；设为具体值即可重新固定默认值

### 🐛 Wordle 排行榜展示昵称而非平台 ID

- `/wordle top` 与 `/wordle stats @用户` 现在优先展示昵称：`wordle_stats` 新增 `name`
  列（`AutoMigrate` 自动补齐），每局结算时刷新参与者昵称；旧数据或昵称为空时回退到
  短 ID，避免排行榜出现难以辨认的平台 ID

## v1.68.0 (2026-10-01)

### ✨ 新增 Wordle 猜词小游戏插件

- **新插件 `cmd/bot/plugins/wordle`**：多平台 Wordle 猜词，棋盘渲染为图片
  （上方 N×M 色块棋盘 + 下方带状态着色的 QWERTY 键盘），图片渲染失败时降级为
  emoji 文本。渲染只使用内置拉丁字体，不依赖系统 CJK 字体，容器环境一致
- **命令**：全部挂在 `/wordle` 之下（子命令而非摊平）。`/wordle` 开局，可带
  `--length 4-7`、`--tries 1-12`、`--daily`、`--scope user|group`；不指定时用
  默认值（5 字母 / 6 次 / 随机 / 群内共享）。另有 `guess` / `giveup` / `hint` /
  `board` / `stats [@用户]` / `top` / `lang` / `help`
- **对局管理**：按 `平台|会话`（群维度）或 `平台|会话|用户`（用户维度）隔离；
  内存会话表带 30 分钟空闲回收（可配 `session_ttl`）；每日题按配置时区
  （`timezone`，默认 `Asia/Shanghai`）与日期哈希稳定选词，并以每日锁限制重开
- **输入校验**：长度、非字母、词库外、重复猜测、对局已结束等逐项给出多语言提示，
  且不消耗次数
- **词库**：内置 4-7 字母词库（`answers_*.txt` 谜底池 + `allowed_*.txt` 合法输入），
  经 `go:embed` 编译进二进制，运行时不依赖外部文件；来源与授权见
  `cmd/bot/plugins/wordle/words/ATTRIBUTION.md`
- **持久化**：依赖 `storage` 插件（GORM/SQLite），新增 `wordle_stats`（对局/胜场/
  连胜/猜数分布）、`wordle_games`（历史对局）、`wordle_daily_locks`（每日锁）三张表
- **统计口径**：群维度共享棋盘结算时按参与者各记一次（发起者与每位提交过合法
  猜测/使用提示/放弃的人都计入，胜负共享），历史表仍只写一条以避免重复存储
- **多语言**：接入 `builtin/i18n`，插件自带 `zh-CN` / `en-US` 语言包，`/wordle lang`
  可切换用户语言偏好
- **按钮**：支持按钮的平台附带控制按钮（提交猜测 / 提示 / 放弃 / 棋盘 / 新一局）；
  "提交猜测"为指令按钮，点击后填充 `/wordle guess `，由用户补全单词再发送

### 🎮 Wordle 玩法扩展：困难 / 限时 / 连锁 / 混沌 / 抢分

- **可叠加的规则系统**：新增 `RuleSet`（位标志）与 `Modifier`，所有玩法都实现为
  可组合的修饰符而非新的模式枚举，零值即经典规则。开局时可自由叠加：
  `--hard`（已揭示的绿/黄必须复用）、`--blitz[=秒]`（单步倒计时，超时判负）、
  `--chain`（猜中后自动进入下一题）、`--hint-cost`（提示消耗一次机会）、
  `--chaos`（随机附加修饰符）、`--race`（群内按解谜贡献计分）
- **限时模式**：默认 60 秒/步（`--blitz=45` 可自定义，配置 `blitz_seconds`）；
  超时在下次交互或后台清理时判定并结算，避免"没人再说话"导致战绩丢失
- **连锁模式**：不再需要反复开局——猜中一题立即换题并累计连击，失败或放弃才结束；
  每道题单独结算战绩
- **混沌模式**：开局随机抽 1-2 个修饰符（盲猜：黄色按灰色显示 / 谜底禁重复字母 /
  每次猜测消耗 2 次机会 / 禁用提示），与其它规则可同时生效
- **提示系统**：`/wordle hint [letter|exclude|vowels|repeat]`，除揭示字母外新增
  排除字母、告知元音数量、告知是否含重复字母；配合 `--hint-cost` 变成资源博弈
- **抢分模式**：群维度共享棋盘时按"新解锁的绿色位置"计分，提交制胜一猜额外 +3，
  结束时展示贡献榜（`--race`，仅群维度）
- **次数模型**：作答次数改为累计消耗（`Used`），以支撑 `COSTx2` 与提示消耗；
  剩余次数不足以再猜一次时立即判负
- **展示**：棋盘图片头部新增规则/修饰符徽标，状态行展示连锁进度与倒计时；
  新增 `/wordle rules` 查看本局玩法与说明，按钮新增"玩法"项，提示按钮改为
  填充 `/wordle hint ` 由用户补类型
- **持久化**：`wordle_games` 新增 `rules` / `modifiers` / `chain_index` 列
  （`AutoMigrate` 自动补齐）；新增配置 `default_rules` 与 `blitz_seconds`

### 🧩 Wordle 多谜底同屏与高难玩法

- **双谜底/四谜底同屏**：新增 `--duet`（2 块）/`--quad`（4 块）/`--boards 2-4`，
  所有棋盘共用同一串猜测，每次猜测对每块棋盘各判定一次；全部解开才算胜利，
  棋盘图片按 2 列网格并排渲染并标注 `WORD n / WORD n SOLVED`（文本降级同样标注），
  键盘状态汇总全部棋盘的已知信息
- **更难的玩法**：`--blind`（盲猜：黄色按灰色显示，只有位置正确才显示绿色）、
  `--fog[=N]`（迷雾：只保留最近 N 行判定，默认 1，最多 4；键盘状态同步只依据可见行）、
  `--obscure`（冷门词库：谜底只从"合法输入减去常用谜底"的低频池中抽取）、
  `--gauntlet`（车轮战：隐含连锁，每解出一题就少一次机会，下限 2）
- **多谜底结算**：`Game.Answers []string` + `Solved []bool` 取代单一 `Answer`，
  `Guess` 记录每块棋盘的判定（`Boards [][]Mark`）；每日题与随机题都支持多谜底
  （每日题按 `日期#棋盘编号` 稳定散列且去重），胜利文案区分单/多谜底
- **持久化**：`wordle_games` 新增 `boards` 列，`answer` 记录全部谜底（`/` 连接）
- **配置**：`default_rules` 现支持 `blind` / `fog` / `obscure` / `gauntlet`

### 🌈 Wordle 颜色玩法：遮挡 / 说谎 / 新增颜色（14 种）

- **显示层与逻辑解耦**：新增 `TileStyle`（渲染样式）与 `displayStyles` 变换层，
  逻辑判定 `Mark` 仍记录真值用于胜负与困难模式校验，颜色玩法只改写"你看到什么"，
  不会污染结算；所有随机改写由 游戏 ID + 行号 + 棋盘 确定性派生，重复渲染与重启后一致
- **遮挡/改写（显示层）**：`--invert`（绿↔灰互换）、`--hit-only`（绿黄合并为黄，
  位置信息全丢）、`--colorfog[=N]`（每行最多 N 个着色格，默认 2）、
  `--decay[=N]`（只保留最近 N 行颜色，默认 2）、`--unknown[=N]`（每行随机 N 格显示
  为中性「?」，默认 1）、`--delayed[=N]`（最新 N 行暂不显示颜色，默认 1）、
  `--hidden-key`（键盘不参与着色）
- **对抗/说谎（显示层）**：`--decoy[=N]`（每行随机把 N 个灰色谎报为黄色，默认 1）、
  `--glitch`（每行随机翻转一格颜色）、`--mole`（每局随机一个位置永远显示绿色）、
  `--swap-meaning`（每局随机决定绿/黄含义互换）
- **新增颜色（逻辑层）**：`--near`（青色：字母在谜底中且与真实位置相差 ±1）、
  `--repeat`（紫色：谜底含该字母多个副本时替代黄色）、`--score-color`（整行同色按
  绿色数量渐变，位置信息全丢）
- **渲染**：新增青/紫/中性三色与「?」格；计分色在文本降级时附带 `(绿数/长度)`；
  键盘状态改为依据显示值汇总（所见即所得），且只统计仍然可见的行
- **配置**：`default_rules` 现支持全部颜色玩法标识；数值开关越界统一走
  `wordle.start.bad_range` 提示

### 🔧 `builtin/i18n` 支持增量合并语言包

- 新增 `Plugin.Merge` / `Plugin.MergeBytes`：在保留目标 locale 既有键的前提下
  追加/覆盖本次提供的键，使多个插件可各自向同一语言包贡献文案而不互相覆盖。
  实现为 copy-on-write（读取路径无锁），写入由新增的 `writeMu` 串行化；
  `LoadBytes` 的整包替换语义保持不变
- `cmd/bot` 参考机器人现注册 `i18n` 插件（`zh-CN` 默认），供业务插件通过
  `ctx.Service[*i18n.Plugin]("i18n")` 使用

## v1.67.1 (2026-09-29)

### 🐛 AI 插件缺陷修复：空回复 / 断流被静默当成成功

- **空回复不再静默**：模型首轮返回既无正文、也无工具调用与附件（如
  `finish_reason=length` 耗尽 token、推理模型正文为空、内容被过滤）时，此前
  `processWithTools` 会返回一个空的 `chatResult` 且 `err == nil`，`handleAIChat`
  因结果为空跳过发送，整回合以 `handler execution success` 收尾——用户侧表现为
  "引用图片提问后没有任何回复"，日志也停在检索阶段之前、看不到生成/发送记录。
  现在该情形会记录告警并返回错误，由调用方给出可见反馈
- **断流不再静默**：流未收到结束事件、也没有显式错误事件（部分 OpenAI 兼容
  provider 在请求上下文取消/连接中断时直接关闭 channel，不补发错误事件）且
  回合未被 `/ai stop` 或新消息抢占时，此前同样会返回空的成功结果。现在：
  已到手内容（正文片段/发送工具已发出的内容或附件）按部分输出收尾并告警，
  完全无产出时按请求失败处理并报错，不再让用户面对"发了消息没反应"
- **流内错误不再被吞**：OpenAI 兼容端点在 HTTP 200 的 SSE 流里以 `error`
  对象收尾（内容过滤、限流、请求非法等）时，此前该对象会被忽略、流被当成
  "正常但无正文"，现将 `error.message` 转为错误事件上报
- **可观测性**：`protocol.StreamEvent` 新增 `FinishReason`（Done 事件携带），
  OpenAI / Anthropic 适配器回填 `finish_reason` / `stop_reason`；空回复与
  断流日志据此可区分"正常结束但无正文"与"传输中断"

## v1.67.0 (2026-09-29)

### ✨ AI 插件接入 MCP（Model Context Protocol）外部工具服务器

- **外部工具来源**：新增独立插件 `builtin/ai/mcp`，把外部工具服务器（MCP）
  接入为 AI 的工具来源。配置自持于 `plugins.mcp`（AI 插件配置保持为叶子，
  不新增 MCP 字段），支持 `stdio`（启动子进程）与 `http`（Streamable HTTP /
  SSE）两种传输。插件经既有的 `ToolProvider` / 工具发现机制装配，AI 核心
  （decision/runtime/execution）对该来源零改动
- **动态目录与代数**：工具目录被正式建模为不可变、带代数的
  `catalog.CatalogSnapshot`；来源可动态变化（`ToolChangeNotifier` 通知目录
  重同步），但工具本身保持不可变。`ToolRegistry` 仍是"登记/查找"的兼容 API，
  聚合、快照与代数归目录 owner——不再让单个注册表长成超级管理器
- **可用性状态机**：新增 `catalog.Availability`（`Ready` / 策略禁止 /
  来源未加载 / 断开 / 配置禁用 / 已移除）。策略禁止与配置禁用为**硬不可用**，
  立即从可选集合收缩（权限收缩立即生效）；来源断开为**软不可用**，工具保留在
  稳定集合中、仅调用时报类型化错误——以此避免一次连接抖动放大成整段提示词
  前缀缓存失效
- **缓存代数关联**：会话级选择缓存与工具集稳定状态携带目录代数，仅在代数与
  可见动作数都一致时复用；来源增删工具会推进代数并让缓存失效，而同名改 schema
  或重连同集合不推进代数（连接抖动不再击穿缓存）
- **身份模型**：引入 `toolkit.ActionID{Source, Name}` 表达动作身份（外部来源为
  `mcp:<server>`），模型函数名作为可重命名的展示投影由目录确定分配
  （`mcp_<server>_<tool>`，冲突时确定性地追加序号）。内置/命令/技能来源行为
  不变（缺省即内置）
- **富结果**：`toolkit.ToolResult` / `runtime.ActionResult.Parts` 支持 text /
  image / audio / resource / structured 片段；MCP `tools/call` 结果是唯一的
  转换点。回填给模型仍以文本投影为准（非文本片段保守降级为可读说明）
- **安全边界**：外部服务器视为不可信对端。所有 MCP 工具都经同一管线
  `目录选择 → ActionPolicy → 审批/RBAC → Invoker` 执行，**没有** AI 直连
  MCP client 的旁路；工具默认需要审批，服务器注解（如 `destructiveHint`）
  只能**收紧**策略、不能放松。stdio 命令须在 `allowed_commands` 白名单内、
  仅透传白名单环境变量；http 强制 https（回环可显式放开）、做 SSRF 防护
  （私网/回环/链路本地/云元数据）、始终校验 TLS，凭据经 `${ENV}` 引用不落明文
- **HTTP 服务器推送**：http 传输在建连后额外打开一条长连 GET 事件流
  （`Accept: text/event-stream`，带上会话 id），服务器主动推送的通知（如
  `tools/list_changed`）不再只在响应内 SSE 里被解析；服务器以 405/非 SSE 表示
  不提供推送时不再重试，其余断开按重连开关退避重连
- **工具集合稳定窗口**：列表变化通知与重连后的新集合需在稳定窗口
  （`tool_stabilize_window`，默认 2s）后复读到一致才纳入，避免服务器重启/抖动
  期间读到半截列表而反复推进目录代数、击穿前缀缓存
- **协议版本**：客户端声明支持 `2026-07-28`、`2025-11-25`、`2025-06-18`、
  `2025-03-26`，协商时取两端共同子集里最新的一版；HTTP 上从 initialize 起按
  选定版本携带 `MCP-Protocol-Version` 头（自 2025-06-18 起为 MUST，缺失会被判
  400），对端选定更旧或未知版本时按共同子集继续并记录告警
- **无状态流程**：新增无状态流程（`2026-07-28` 起：没有 initialize 握手与
  `Mcp-Session-Id` 会话）的独立适配层。版本、客户端能力与身份改经每个请求的
  `_meta` 传递，对端能力经 `server/discover` 探测并按 `supportedVersions` 确认；
  变更通知改由 `subscriptions/listen` 长连订阅（替代原 GET 事件流）；HTTP 上补齐
  `Mcp-Method` / `Mcp-Name` 方法镜像头（无法安全表示的取值按规范的 Base64 哨兵
  编码）。该流程默认关闭（`allow_stateless`），对端不是现代实现时自动回退到握手
  流程；两条流程共用同一份请求 id 分配、等待队列与通知路由，由 `protocolSession`
  抽象隔离，传输层与安全边界不受影响
- **指标**：新增 `mcp_*` 指标族——连接状态、连接/重连次数、每服务器工具数、
  工具列表变化按"采纳 / 抖动丢弃"分开计数、JSON-RPC 请求次数与耗时、通知次数、
  软不可用调用次数、生效协议版本分布与无状态探测回退次数；AI 侧新增
  `ai_catalog_changes_total` 与 `ai_catalog_generation`，用于观测目录代数推进
  （会话缓存失效）速率

## v1.66.1 (2026-09-29)

### 🐛 AI 插件缺陷修复：审批/提醒生命周期、并发安全、命令输出、预算缩量与写放大

- **审批超时不再泄漏**：`requestApproval` 的本地超时兜底此前调用
  `Resolve(id, "", false)`，因发起者校验把空响应者判为无权而静默失败——请求会
  永久残留在 `pending`，且发起者事后仍能"补批准"已超时的请求。新增
  `ApprovalManager.Cancel`（不校验响应者、关闭结果通道），并把
  `CleanupExpired` 接入插件定时清理作为兜底
- **已触发提醒从活跃列表移除**：触发后调用 `reminders.remove`，`/ai remind list`
  不再残留"0 秒后触发"的僵尸条目，提醒管理器不再无界增长
- **并发安全**：`Session` 中断信号改用 `atomic.Pointer`（`RequestInterrupt` 与
  新消息抢占/`EndTurn` 并发不再构成数据竞争）；`memoryStore.Facts` 在写锁内
  完成拷贝（与后台抽取写入的竞争）；群策略持久化改为深拷贝后再序列化
- **后台健壮性**：记忆抽取、对话总结、提醒推送与并行工具执行统一 panic 兜底
  （新增 `goSafe` / `runToolSafely`），单个失败任务或工具不再终止整个 bot；
  对话总结改为快照事件与发送器，避免在 handler 返回后复用事件上下文
- **语义检索性能与内存**：`TextVectorCache` 的嵌入网络调用移出互斥量（避免
  全部会话的检索全局串行/队头阻塞）；向量缓存加上限与 FIFO 淘汰（默认 4096
  条），修复用户长尾文本导致的缓存无界增长
- **附件下载挂到插件生命周期上下文**：插件关闭时可中止在途下载，仍不随短命的
  事件上下文取消
- **记忆持久化的数据竞争**：`memoryStore` 的写路径（`Add`/`Remove`/`RemoveWhere`）
  在写锁内原地改写 `m.scopes` 的底层数组，而 `save` 在锁外 `json.Marshal` 同一
  数组——并发写会与序列化读取竞争（`-race` 可复现）。写路径改为解锁前复制出
  独立切片再交给 `save`，序列化输入不再与共享数组别名
- **命令输出串味**：回合级 `execution.CaptureSender` 被所有命令调用共享，
  而 `CapturedText` 只在非空时覆盖、从不重置——"本次命令无输出"会错误回填
  上一条命令的旧文本，附件也会持续累积。命令通道改为每次调用独立捕获器，
  执行后用 `Merge` 汇总回回合级发送器（文本保留最近非空、附件按序累积）
- **会话创建的队头阻塞**：`SessionManager.GetOrCreate` 在持全局写锁时
  调用 `storage.Load`，单个慢查询会阻塞所有会话的创建/查询/清理。改为锁外
  加载 + 二次检查插入（加载幂等）
- **内部指令污染检索**：反思/重规划/校验修正指令虽以 user 角色进入消息
  序列，却不是用户真实发言。`protocol.Message` 新增 `Internal` 标记，
  `LastUserMessage`（工具选择/RAG/记忆检索共用）与 `LastRoundForMemory`
  跳过它，避免检索查询词变成内部指令
- **预算缩量不再反复重建**：动态上下文的预算路径此前按计数减半重试，
  每次都要重跑一遍检索/嵌入；且当正文大小与条数无关（如 RAG 会话缓存命中
  直接返回整段文本）时永远缩不下去，最终整节被丢弃。改为"按上限构建一次 →
  按比例缩量重建一次 → 仍超则按预算截断"，`Source.KeepTail` 控制截断保留
  开头还是末尾（群聊窗口按时间序保留最新）
- **回合写放大**：一回合内每条 assistant/tool/反思消息都触发一次整记录
  upsert。新增 `SessionManager.AppendMessageNoPersist`，`processWithTools`
  改为回合内批量追加、回合末（含提前返回/出错/中断）一次 `SaveSession` 落库
- **计划取消跨重启复活**：`/ai plan cancel` 与 `/ai stop` 取消计划后未持久化，
  重启后旧计划会从库里的旧快照"复活"并继续自动推进。两处补上显式 `SaveSession`
- **用户技能上限 TOCTOU**：`RegisterUserSkill` 的"先计数再注册"在并发下
  可一起通过检查而突破上限；`SkillRegistry.AddCapped` 把上限检查与写入收进
  同一把写锁。同时 Prompt 长度改按字符（rune）计，与配置文档"最大字符数"
  一致（中文不再被按字节误判为三倍长）
- **一致性小修**：`ToolSelection` 返回深拷贝而非内部指针；流式指标包装在
  `ctx.Done()` 时排空上游通道，避免 provider 发送协程阻塞泄漏；
  `send_message`/`send_to` 先校验空消息再扣发送预算；待办管理器清空后删除
  map 键，避免残留空切片

## v1.66.0 (2026-09-27)

### 🔧 AI 分层重构的收尾修正：预算权威性、执行语义、授权绑定与可观测性

v1.65.0 的 11 子包拆分总体成立，但评审发现若干"分层到位、语义未闭环"的问题。
本次逐条修正，含 5 处有意的行为变更——计划注入角色、命令失败语义、上下文预算
权威化、主动动作闸门收紧，以及 SendTo 授权收紧（安全性）——其中 4 处已用 ⚠️ 标注。

- **⚠️ 计划注入改挂 user 角色（行为变更）**：执行计划此前以 `RoleSystem` 追加在
  消息数组中段，而 Anthropic 适配器只取数组内**第一条** system 作为顶级
  `system` 字段、其余 system 消息整条丢弃（`protocol.toAnthropicMessages`），
  导致计划对 Claude 完全不可见。现改为尾部 `RoleUser` 消息（与反思/重规划
  指令同一约定），对所有 provider 一致可见；提示词文本不变
- **⚠️ 命令执行失败语义闭环（行为变更）**：`CommandInvoker` 此前从不置
  `ActionResult.Err`，`executeToolResult` 以 `result.Text != ""` 判定命令是否
  成功，于是"命令命中但无文本输出"会回退到占位 `Execute`（`[命令 X 已触发]`）
  伪装成功——不消耗重试预算、不触发反思。现 `execution.RunCommand` 返回
  `(string, error)`：模式未命中 / 上下文缺失等为失败并写入类型化 `Err`，
  空文本 + 无错误是合法结果并回填"(命令 %q 已执行，未返回文本)"；命令来源
  解析改为显式 `commands.Pattern(name)`，删除 `result.Text != ""` 回退
- **调用器契约统一与三路指标**：新增 `runtime.Invoker` 接口与 `RecordFunc`，
  `FuncInvoker` / `CommandInvoker` / `SkillInvoker` 均实现之，并统一上报
  `ai_tool_calls_total`——此前命令与 Skill 路径不计入工具调用指标
- **⚠️ 上下文预算权威化（行为变更）**：`buildDynamicContext` 在预算路径返回空串时
  会回退到非预算 `Build`，而预算路径恰在"稳定系统提示词已吃掉全部窗口"时返回
  空串——即预算最紧时反而突破窗口。现收敛为唯一入口 `promptctx.BuildWindowed`：
  `context_window > 0` 一律走预算路径、绝不回退；`<= 0` 走配置上限路径
- **SelectionClass 显式化**：`Tool` 新增 `Selection` 字段（类型 `*SelectionClass`，
  nil 仍按类别派生，兼容既有工具），用 `new(SelectionMandatory)` 显式声明
  （Go 1.26+ 的 `new(表达式)` 形式，无需辅助函数）；原先 `SelectionMandatory`
  在生产不可达，现可由框架/插件为单个动作声明保留级别，无需借道类别污染检索
  语义。枚举**不新增零值哨兵**，`SelectionOptional` / `Baseline` / `Mandatory`
  数值与 v1.65.0 逐位一致（0/1/2），避免按数值比较的外部代码被静默错位
- **审批目标预解析改判定策略声明**：`approvalSummaryForTool` 此前按动作名硬编码
  `send_to` 决定是否预解析发送目标，现改读 `ActionPolicy.GrantsSendTo`——与
  SendTo 授权同一处声明。改名/别名动作不再漏解析，冒用 `send_to` 之名的动作也
  不再获得未声明的目标解析能力
- **⚠️ 主动动作闸门收紧（行为变更）**：`needAction` 原为恒真占位，现真正实现——
  纯算法（白名单式社交寒暄识别 + 进行中计划优先）下沉到 `decision.NeedAction`，
  装配侧只用事件原文（`ctx.GetMessageContent`，未经回复/提及装饰）与会话计划状态
  调用它。判否的轮次不挑选可选动作、跳过检索与嵌入调用，工具集只保留默认保留
  级别与会话已用——纯社交寒暄是本地唯一能可靠识别的"无需动作"意图；"纯知识问答"
  无法在本地与动作请求区分，不纳入判定。新增 `need_action_gate`（默认 `auto`；
  设 `always` 恢复闸门恒开即旧行为），可一键回退
- **选择缓存策略移出 session**：`session` 不再反向依赖 `toolkit`（唯一逆流依赖）。
  `SelectionCache.Tools` 迁入 `decision`（`cachedTools`），复用的 TTL/Jaccard
  常量迁到共同算法层 `retrieval`（`CacheReuseTTL` / `CacheReuseJaccard`），
  由工具选择与历史检索两个消费者共用
- **SendTo 授权绑定声明式策略（安全性收紧）**：此前任何工具只要通过审批门就
  被授予 `SendTo`（越会话推送）能力，`tool_approval=always` 下任意工具都能借
  一次审批获得该能力。现新增 `Tool.GrantsSendTo` / `ActionPolicy.GrantsSendTo`
  （仅 `send_to` 声明），授权 = 动作声明 ∧ 审批放行；未声明者即使被审批放行
  也只拿到未授权 sender
- **稳定策略归因修正**：`StabilizeToolSet` 的变更判定改与"上一轮实际持有的
  集合"（`st.Names`）比对，RBAC/群策略/插件注销导致的可用集收缩如实计为
  `shrink` 并使生成代数递增，不再误记为 `keep`
- **注释与文档纠偏**：修正"会话计划不持久化"（实际经 `Record.Plan` 跨重启续跑）、
  指向已删除源码文件（`select.go` / `rag.go` / `toolset.go`）的注释、
  `buildStaticSystemPrompt` 中"计划由 buildDynamicContext 构建"的过时描述、
  `ai_toolset_changes_total` 的 reason 取值（补 `shrink`/`keep`）、
  以及 `SelectToolsForTurn` 两条短路（工具数≤上限 / 查询为空）跳过稳定策略与
  观测回调的有意口径。同时把 v1.65.0 中"插件根只保留装配"的说法校正为
  "插件根只承担装配与编排，领域算法与纯逻辑全部下沉子包"

### 🧩 AI 子包边界收口：配置脱钩、公共面最小化与代理状态覆盖

对 v1.65.0 的 11 子包拆分做成品评审，发现"分层到位、边界未闭环"的三类问题并逐条
收口。**无运行时行为变更**（唯一删除的 `runtime.WithPlanSession` 是上一轮新增的
转发壳，仓库内调用点已改到 `catalog.WithPlanAccess`）。

- **子包不再直读插件配置**：`protocol` / `decision` / `promptctx` / `runtime`
  停止 import `builtin/ai/config`，各自改收最小参数结构（`protocol.ProviderOptions` /
  `decision.SelectionOptions` / `promptctx.ContextOptions` / `runtime.Limits`）；
  装配根新增 `builtin/ai/options.go` 作为"插件配置 → 子包参数"的唯一映射层。
  `config` 从此是叶子包，只有 `ai` 引用它——子包可脱离整份配置独立构造与测试，
  也不再有"顺手读任意配置字段"的口子
- **`runtime` 调用点参数化**：`Client` 收 `Temperature` / `TopP` / `MaxTokens` / `Prov`，
  `Verifier` 收 `Model` / `VerifyModel` / `APITimeout` / `MaxRetry`，
  `Extractor` 收 `Model` / `ExtractModel`，`Effective*` 系列收 `Limits` 值参
- **删除 `runtime → catalog` 隐性回边**：`runtime.WithPlanSession` 只是转发壳，
  装配点改为直接调用 `catalog.WithPlanAccess`
- **装配根公共面收口到 `New` + `Plugin`**：`ChatResult` / `NewProvider` /
  `OpenMemoryStore` / `OpenGroupPolicyStore` / `MemoryFact` / `GroupPolicy` /
  `ToolApprovalMode` / `ValidApprovalModes` / `ApprovalOff`·`Restricted`·`Always` /
  `RecordToolCall` / `DefaultFrameworkPrompt` 全部改未导出——它们此前或是
  **未导出类型的返回者**（外部本就无法使用），或 **仅被测试引用**。
  仅影响编译期可见性，插件作者契约（`Plugin` 的服务查找、`Discover*`、`Register*`）
  不变；4 条 provider 工厂用例随之迁入包内 `provider_factory_test.go`
- **代理状态清单扩到 Plugin 侧**：补齐 `approval`（待审批请求）、`long_term_memory`
  （LevelDB `data/ai_memory`）、`group_policy`（LevelDB `data/ai`）三项，并新增
  `agentStateProcessPersisted` 归属类（进程级持有、自带持久化、不随 `SessionRecord`
  落库）；新增 `TestAgentStateCoversPluginState` 递归覆盖 `Plugin`（含五个 owner
  嵌入结构）的全部字段，要求每个字段要么登记为代理状态，要么在非代理名单里说明
  原因，杜绝新增状态静默溜过
- **顺带修正**：绑定提醒的惰性初始化竞态（`addReminder` 不再写 `p.reminders`，
  改返回"提醒功能不可用"）、重规划前缀 `replanPrefix` 常量化（`BuildReplanMessage`
  与 `LastUserIsReplan` 共用一处定义）、`buildStaticSystemPrompt` 的重复计算（新增
  `runtime.SystemMessage`）、`toolkit` 注册表保真保存 `Tool.Selection` 指针
  （`nil` 不再被类别派生的 `Optional` 顶替）、`execute.go` 直读 `tool.Permissions`、
  `approvalModeFor` 收敛为单次注册表查询
- **新增分区守卫**：`pluginparts_test.go` 除字段名外，现在也拦下两个 owner 结构
  定义同名导出方法的情形——方法经匿名嵌入提升后同名会让 `p.<方法>()` 二义，
  而 Go 只在调用处报错，静默存在时难以发现

## v1.65.0 (2026-09-22)

### 🧱 分层重构：AI 插件拆分与执行语义解耦

本次发布把 `builtin/ai` 从「所有东西都是 Tool」的平铺包，重塑为一条显式管线：
**Capability → ActionSpec → Decision → Invocation → Invoker**。运行时可观测行为
保持不变（例外见下），仅 `builtin/ai` 的门面导入路径发生破坏性变更。

- **拆分子包**：`builtin/ai` 拆为 `config` / `protocol` / `toolkit` /
  `session` / `catalog` / `retrieval` / `decision` / `execution` / `promptctx` /
  `runtime` / `textutil` 共 11 个包，子包依赖一律朝内；插件根不再是"零逻辑"，
  但仍只承担装配与编排（候选来源、策略注入、审批交互等依赖运行时状态的代码），
  领域算法与纯逻辑全部下沉子包
- **能力端口（Capability）**：工具执行上下文不再反向持有 `*Plugin`，
  改为依赖 `memoryPort` / `todoPort` / `reminderPort` /
  `reminderSchedulerPort` 四个最小端口
- **动作描述（Action）**：`ActionSpec` / `ActionPolicy` / `SelectionClass` 把
  「这是什么类别」与「它什么时候该被保留」拆成两个字段，`general` 不再
  兼任「必保」；注册表内部只存动作视图，`Execute` 仅经执行视图取出
- **调用器（Invoker）**：`FuncInvoker` / `CommandInvoker` / `SkillInvoker`
  分别承载 `Tool.Execute` 原先揉在一起的三种执行语义
- **上下文管线（Context）**：动态上下文收敛到单一 Provider + 带预算的
  Builder，并严格保持在稳定前缀之后
- **选择与决策（Selection + Decision）**：候选发现、检索、选择、稳定策略与
  调用策略评估分层，`needAction` 闸门就位（当前保守恒真）
- **代理状态（Agent State）**：`Plugin` 字段按 owner 结构体分区并匿名嵌入，
  代理状态建立唯一归属表，同时钉死持久化边界
- **行为修正（逐个独立交付）**：失败判定改用类型化 `ActionResult.Err`、
  空运行时上下文节两条路径统一、历史检索同分采用确定性次序、群聊窗口开关两路径一致、
  审批门收敛为 `SendTo` 授权的唯一来源、知识库复用 AI 导出的检索原语
- **结构清理**：删除 6 个生产不可达的导出名（`executeTool` /
  `extractAndStore` / `BuildGroupWindow` / `ScoreTool` / `HasCategory` /
  `ClearPendingImage`）并把 32 处用例改到真实入口；同时恢复
  `SkillRegistry.IncrementUsage` 的调用。后者是本次唯一有意的可观测行为
  变更：此前该计数无人自增，`/ai skill list` 与技能详情展示的「调用 N 次」恒为 0
- **⚠️ 破坏性导入路径变更**：`builtin/ai` 门面退役，删除 `aliases.go`
  （64 个转发声明）；原先的 `ai.Tool` / `ai.Skill` / `ai.ToolRegistry` /
  `ai.SkillRegistry` / `ai.CategoryGeneral` / `ai.ActionSpec` 等名改由所属子包
  提供，仓库内 34 处消费者已同步迁移（无外部插件作者）
- **冻结清单**：`docs/notes/27-ai-freeze-checklist.md` 的 20 条契约（17 契约 +
  3 负向不变量）全部落地为可执行用例
- **弃用 API 清理**：`cmd/bot` 不再经由根包的弃用别名使用 pprof，改为直接引用
  `infra/pprof`（`PprofServer` / `PprofConfig` / `DefaultPprofConfig` /
  `NewPprofServer` 四处 `SA1019` 告警清零）；同时删除无调用方的
  `rconClient.lastUsedAt` 方法。两者均不改变可观测行为
- **工具链与回归**：应用 `go fix` 现代化建议并归一化 `gofmt`；
  `golangci-lint` 0 issues；`./builtin/ai/...` 710 通过 / 0 失败，全仓 125 包通过

## v1.64.1 (2026-09-21)

### 🐛 修复：QQ 入群欢迎的 `event_id` 被动回复被平台拒绝（40034025）

2026-09-18 18:26 起，QQ 入群欢迎（`GROUP_MEMBER_ADD`）开始稳定失败：
`HTTP 400 code=40034025 message="请求参数event_id无效"`。`event_id` 本身是官方文档
认可的被动消息类型（「被动消息（响应事件）—— 对事件的回复」），因此这不是"该事件
不允许回复"。

- **根因**：平台把本次推送的事件**登记为"可回复"的时刻，比它把回调交到我们手里晚
  约 0.6~0.8 秒**。窗口内同一个 `event_id` 一律被拒，窗口一过立刻可用——"收到回调
  就回复"（`latency_ms=0`）必然踩空。实测（webhook 路径，7 条真实入群事件 / 19 次
  尝试）："仍未登记"的最晚时刻是收到回调后 `623ms`，"已登记"的最早时刻是 `771ms`，
  窗口落在 `(0.62s, 0.78s]`，无反例；被拒请求 120 ~ 218ms 就返回（只在请求早期做了
  一次校验），成功请求 480 ~ 771ms（真的投递）。窗口按**每次投递**重新计时——同一条
  事件被平台重投时窗口会重来一遍
- **已排除的解释**：写法错误（原样 `GROUP_MEMBER_ADD:<uuid>` 正确，裸 id 必被拒）、
  内容问题（纯文本 `123` 同样被拒）、"该事件不支持回复"（那会稳定返回 `40034027`）、
  "被拒即完成登记"（有一条连拒三次后第四次才成功）、"以事件生成时刻计时"（生成后
  4.65s / 12.30s 仍被拒，而生成后 3.71s 有成功），以及与本框架的 ACK 无关（生产回
  ACK 也照样被拒，且平台本身会概率重复投递）
- **修复**（`platform/qq/`，新增 `passive_eventid.go`）：首次尝试被拒且错误码为
  `40034025` 时，用**同一个 `event_id`** 按 `1.5s → 2s → 3s` 退避重试。首档取 1.5s
  是对实测上界 `0.771s` 留约 2 倍余量；初始 + 3 次重试用掉平台"每个事件最多被动回复
  5 次"配额中的 4 次，总耗时约 6.5 秒，远在群聊被动回复 5 分钟有效期之内。
  `40034026`（已过期）/`40034027`（该事件不支持回复）是确定性拒绝，直接返回；
  `msg_id` 相关错误码一律不重试（重试只会绕过平台的被动回复限制）
- **刻意不做主动消息兜底**：主动消息是另一种消息类型——不带 `event_id` 授权、需要
  群内开启「允许主动在群聊内发言」（未开启时 `40034105`，两个测试群均如此）、并另计
  主动消息配额。把插件作者写的"回复这个事件"静默换成"机器人主动发言"，等于替他改了
  语义与权限要求。平台既已认可 `event_id` 被动回复，被拒就应如实报错，由调用方决定
  是否改用主动消息（自行发一条不带 token 的请求即可）。这一条同时修正了此前"失败即
  清空 `event_id` 以主动消息重发"的做法
- **可观测**：每次重试失败记 DEBUG `[qq.Sender] event_id 被动回复重试仍未通过`（带
  `delay_ms`），首次成功记 WARN `[qq.Sender] event_id 被拒后重试成功`。于是一次入群
  就能从日志还原"事件到达后多久平台才开始接受该 `event_id`"。诊断用环境变量
  `QQ_PASSIVE_REPLY_DELAYS`（逗号分隔秒，最多 4 个）可覆盖重试间隔以提高分辨率，
  非法值 WARN 后回退默认
- **插件提示**（`builtin/welcome/`）：`/welcome set`、`/welcome global set` 的 QQ
  提示改为"框架会用同一个 `event_id` 重试；若仍失败会记录错误、不会改发主动消息"
  （顺带修正 `/welcome global set` 误显示"欢迎消息已设置"的问题，恢复为"全局欢迎
  消息已设置"）。退群告别 `GROUP_MEMBER_REMOVE` 行为不变：该事件确实不支持被动回复
  （`40034027`），只能以主动消息发送
- **回归测试**：`passive_eventid_test.go` 锁定重试次数与"不做主动消息兜底"
  （重试用尽只发 4 次、错误码仍为 `40034025`；`40034026`/`40034027` 只发一次；
  未带 `event_id`、`msg_id` 被拒、内容违规、主动消息频控等场景一律不重试），
  `QQ_PASSIVE_REPLY_DELAYS` 的解析与非法值回退；`webhook_eventid_window_live_test.go`
  是走真实分流 webhook 的时间窗探针（`//go:build network`，含自签合成事件的自检模式），
  可对平台行为复验
- **回归**：`gofmt` / `go fix` 无改动，`golangci-lint` 0 issues，`go vet -tags network`
  干净，`go build ./...` 与 `go test ./...` 全绿

## v1.64.0 (2026-09-17)

### ⚡ AI：把提示词前缀缓存做成可测量的工程目标

提供商侧的前缀缓存（DeepSeek 磁盘缓存、OpenAI / Anthropic prompt cache）只在请求
前缀逐字节一致时命中。而此前请求最前面的几段每轮都在变——System 消息里混着当前时间、
历史窗口每轮向右滑一条、工具列表顺序随机——于是整段对话历史在提供商侧被反复重新
计费。本次发布把请求的四个段落固定下来，并把命中量接进指标：

- **System 只放稳定内容**：框架提示词 + 自定义指令（`system_prompt` / 群策略）构成
  唯一的 System 消息，逐轮字节一致；运行时上下文（含当前时间）、群聊窗口、长期记忆、
  相关历史全部移出 System。上下文预算改为对着稳定提示词扣减，构建函数相应更名
- **动态上下文附在当前用户消息里**：每个回合只构建一次并复用，且不写回会话历史——
  上一轮的旧时间与旧群状态不会污染后续请求的前缀；也不新增消息（Anthropic 只接受
  顶级 system 字段，消息数组要求 user/assistant 交替）。同一回合的各次工具轮因此
  共享同一份字节一致的前缀，本回合产生的工具结果能继续被缓存复用
- **历史裁剪改为批量到低水位**：超过 `max_history` 时一次多裁若干条，而不是每轮滑
  一条——逐条滑窗会让历史前缀每轮右移，即使 System 稳定也永远命中不了
- **工具顺序确定**：工具注册表底层是 map，直接遍历的顺序每次调用都不同；`List()`
  改为按工具名升序返回，工具集不变时序列化结果字节稳定
- **执行计划移到消息序列末尾**：计划此前插在稳定前缀之后的中段，每步更新都要让其后的
  历史重新计费
- **缓存命中量可观测**：解析各提供商返回的缓存命中输入 token（OpenAI
  `prompt_tokens_details.cached_tokens`、DeepSeek `prompt_cache_hit_tokens`、Anthropic
  `cache_read_input_tokens`），导出为 `ai_llm_tokens_total{type="prompt_cached"}`；
  命中率 = `rate(prompt_cached)/rate(prompt)`，前缀结构的改动从此可以量化验证
- **不变量回归测试**：新增 `prompt_cache_test.go` 锁定 System 逐轮字节一致、动态上下文
  只出现在最后一条 user 消息且不落库、计划在末尾、工具顺序确定，以及相邻请求的公共
  前缀覆盖上一轮的全部历史

### 🧰 AI：工具集稳定（`tool_set_sticky`）

`tools` 是请求的顶级字段，在提示词序列里排在 system 之前，等于是整个请求的
**全局前缀开关**：工具集合一变，其后的稳定 System 与整段历史全部失去缓存。而工具
检索按当前 query 打分取 Top-K，话题一抖动就会换掉集合里的补充项，于是历史又被反复
打回未命中。本次在检索之上加一层会话级稳定策略：

- **子集保持**：候选是当前集合的子集（含相等）时不动——一轮没被选中不等于话题不再
  需要它，因此话题往复（A→B→A）与回访完全不产生集合变化
- **并集增长**：候选新增工具时取并集，只增不减，避免话题来回摆动时反复替换
- **双向回收**：补充工具超过 `tool_set_sticky_max`（默认 8）按最近使用时间淘汰，空闲
  超过 `tool_set_ttl`（默认 20 分钟）批量衰减；两者都是整批操作，回收时不会逐轮零敲
  碎打地改动集合
- **权限边界**：稳定集合始终是本轮可用工具（群策略白名单 + RBAC 过滤后）的子集，被
  收回的工具立即从集合与状态中剔除——工具集状态不会成为绕过过滤的旁路
- **配置与指标**：新增 `tool_set_sticky`（默认开启；设为 false 恢复「每轮按 query
  重新决定集合」，便于 A/B 对比缓存收益）、`tool_set_sticky_max`、`tool_set_ttl`；新增
  `ai_toolset_changes_total{reason}` 与 `ai_toolset_size`，抖动率（变更次数 / 请求次数）
  可与缓存命中率对照
- **代价**：每轮工具数量可多出至多 `tool_set_sticky_max` 个，且集合滑出 `tool_budget`
  时不再追加补充项（可调高 `tool_budget` 或调低上限）
- **回归测试**：`toolset_test.go` 锁定「集合何时允许变化」而非「选得准不准」——重复
  回合的字节稳定、话题切走后回访集合不变、超限按最近使用淘汰、TTL 衰减、权限收缩
  立即生效，以及 `tool_set_sticky=false` 时回到旧行为

### 🔧 构建、测试与 CI 稳定性

- **`infra/buildinfo` 测试顺序无关**：`TestGet_DefaultsToEmpty` 断言包级 `atomic.Value`
  从未被写入，但同文件其他用例会留下值，`-shuffle=on` 下默认值用例可能排到后面而失败；
  改为每个用例开头重置包状态
- **`builtin/ai` 指标测试改为断言增量**：三个用例此前断言包级 Prometheus 计数器的
  绝对值，而计数器是进程级只增不减的，`-count=N`（N>1）会因累加值失败；改为调用前后
  取差，与仓库其他指标测试一致
- **示例改用 `infra/pprof`**：`examples/showcase` 引用了已标记 `Deprecated` 的根包转发
  别名，触发 staticcheck SA1019；改为直接引用 `infra/pprof`
- **Windows CI 崩溃诊断**：测试任务此前遇到 `Exception 0xc0000005` 时只能看到故障
  goroutine，且不显示当时在跑哪个用例；改为 `GOTRACEBACK=system`、测试输出写入文件
  （失败时打印最后启动的用例与输出尾部，成功时保持安静），并在失败时上传完整日志
  作为 artifact
- **行尾固定为 LF**：新增 `.gitattributes`（`* text=auto eol=lf`，批处理脚本保留 CRLF，
  二进资源禁止转换）。此前行尾完全依赖开发机的 `core.autocrlf`，而 Git for Windows 把
  它默认设为 true 且写在 Git 安装目录的系统级配置里，本仓库无法覆盖——结果任何
  Windows 克隆都把全部文本文件落成 CRLF，`gofmt -l ./...` 会把 1000+ 个 `.go` 文件
  全部误报为未格式化，行尾差异也淹没真实改动
- **回归**：`gofmt` / `go fix` 无改动，`golangci-lint` 0 issues，根模块与 `cmd/bot`
  模块 `go build` / `go vet` / `go test ./...` 全绿，`builtin/ai` 另跑 `-race`

## v1.63.0 (2026-09-13)

### 🧱 分层重构：消除分组级依赖环与分层倒置

本次发布集中收敛仓库里累积的分层问题：抽出若干零依赖的底层叶子包、把跨层适配器
移到上层一侧，并首次把分层约定落成文档与可执行检查。公开能力保持不变，仅有少数
导入路径发生破坏性变更（见下）。

- **分层约定成文**：新增 `docs/03-architecture/LAYERING.md`——L0–L8 层次表与各层
  职责、硬性依赖规则（`infra` 不得引用 `core`/`platform`；`middleware` 不得引用
  根包；跨层适配器放在上层一侧）、由 `go list` 实测的当前依赖图、新增包的放置决策
  表，以及可执行的环检测脚本（PowerShell）与针对两条硬性规则的 grep 检查；已登记
  到 mkdocs 导航与架构文档索引
- **新增 `infra/bytesconv`（断开 platform ↔ helper 环）**：零拷贝转换与字符串哈希
  抽为不依赖仓库内任何包的叶子包（`BytesToString`、`StringToBytes`、`FNVHash`），
  由唯一真实消费者 webhook 直接引用；helper 保留同名转发函数并标注 `Deprecated`，
  公开 API 不变
- **新增 `infra/buildinfo`（解除 builtin → api）**：构建信息本是中立数据，抽为
  `infra/buildinfo`（`Set`/`Get` 以 `atomic.Value` 保存，消除启动期注入与 handler
  读取在 `-race` 下的数据竞争）；`builtin/about` 直接引用，`api.SetBuildInfo` /
  `GetBuildInfo` 保留为转发。改后仅剩 `api → builtin` 单向依赖
- **新增 `infra/pprof`（断开 middleware → 根包）**：pprof 服务器是可观测性基础
  设施而非 Bot 核心职责，从根包下沉；根包 `pprof.go` 改为类型别名与构造函数转发，
  保留 `remilia.PprofConfig` / `PprofServer` / `NewPprofServer` /
  `DefaultPprofConfig` / `CaptureTrace`，既有调用方无需改动
- **新增 `middleware/audit`（消除 infra → core）**：原 `infra/audit/middleware.go`
  是记录器与 `core/context` 之间的适配器，落在 infra 层造成反向依赖；上移到
  middleware 层后，infra 生产代码不再依赖 core
- **新增 `platform/deadletter`（消除 infra ↔ platform）**：迁出 `infra/dlq` 中
  「DLQ 泛型化」后遗留的平台相关部分（`platform.Event` 的文件/Webhook 消费者与
  序列化），`infra/dlq` 只保留泛型队列（`Queue[T]`/`Item[T]`/`Consumer[T]`），
  不再引用 platform
- **`cmd/bot` 装配重构**：345 行的 `main()` 装配/启动/关闭流程改为 `app` 结构体
  方法（拆为 `app.go`/`bootstrap.go`/`services.go`/`shutdown.go`），删除包级全局
  变量与闭包切片；不改调用顺序、日志与错误处理语义
- **仓库卫生**：修正 `stats` 包文档的错误声明（所列使用方实际并未引用本包）并为
  无使用者的 `BatchStats`/`EngineStats` 标注 `Deprecated`；移除被 git 跟踪的测试
  备份 `bench_test.go.bak`；本地性能转储目录由 `pprof/` 更名 `profiles/` 以避免与
  pprof 服务器概念撞名并补充 `*.prof`；`go.work` 补注释说明 `examples/showcase/wasm`
  有意排除的原因
- **⚠️ 破坏性导入路径变更**：`audit.Middleware` → `middleware/audit.Middleware`；
  `dlq.PlatformFileConsumer` 等 → `deadletter.PlatformFileConsumer`。仓库内调用方
  分别只有一处集成测试与零处（仅注释提及），已随改动更新
- **工具链与回归**：应用 `go fix` 现代化建议（`maps.Copy`、整数 range 循环、
  `max` 内建）并归一化 `gofmt` 格式；根模块与 `cmd/bot` 模块 `go build`/`go vet`/
  `go test` 全绿，`infra` 分组生产代码已不依赖 `core`/`platform`，仓库内无分组级
  循环

## v1.62.0 (2026-09-12)

### 🛰️ ISS / CSS：卡片重绘与真实海岸线地面轨迹

- **共用渲染层**：ISS 与 CSS 卡片收敛到 `cmd/bot/plugins/satutil` 的共用组件
  （主题、面板、环形仪表、状态徽章、图标、高度曲线、地面轨迹与轨道数学）。
  两个插件各自保留数据源与解析——CSS 走 CMSE 官方轨道预报，ISS 走
  wheretheiss.at 与 open-notify——只共享渲染与计算
- **卡片重绘**：两张卡片统一为深色玻璃拟态布局——分层渐变背景与顶部柔光、
  实时高度与速度、状态徽章、三块带环形仪表的数值面板（轨道周期 / 轨道速度 /
  可见范围）、地面轨迹图与高度曲线，配色分别为深空靛蓝与赤金暗红
- **真实海岸线**：内置 Natural Earth 1:110m 海岸线轮廓（134 条折线、5128 个
  顶点，约 20 KB，公有领域），以 1e-2 度量化后编译进二进制，运行时不访问任何
  外部服务；保留全部原始顶点、不做简化，避免大陆形状失真
- **投影严格对齐**：数据本身即 WGS84 经纬度，地图使用同一等经纬投影，海岸线按
  真实坐标落位而非伸缩拟合，因此与经纬网、星下点轨迹严格对齐；折线已在 ±180°
  处断开，不会出现横贯全图的假线段；绘图区锁定 2:1，大陆不被拉伸
- **ISS 地面轨迹**：接口只返回星下点与高度、不返回轨道倾角，故以 51.64° 常量按
  圆轨道近似推算单圈星下点轨迹（当前时刻前后各半圈）
- **在轨人数**：open-notify 的 `number` 统计的是全太空人数（含中国空间站乘组），
  卡片改为优先按筛出的 ISS 乘组名单计数，名单为空时才回退该字段
- **CSS 相位与趋势**：新增地影相位判定与当前相位剩余时长（在单圈窗口内扫描切换
  点，窗口内无切换则标记为未知）；近/远地点改用径向高度——大地高度含大地纬度
  引起的椭球起伏（41.5° 倾角上约 ±8 km），会把起伏误判成轨道变化；长期变化率
  改用相位对齐采样拟合，使一个轨道周期内的径向起伏相互抵消，只保留真正的抬升
  或衰减
- **降级不变**：图片渲染失败时仍回退到既有纯文本，字段与措辞保持一致
- **回归**：`coastline_test.go` 校验折线数、顶点数、坐标范围与 ±180° 断点，并以
  12 处真实海角（好望角、合恩角、卢因角、厄加勒斯角、约克角等）在 120 km 内反查
  渲染轮廓落点、以 3 个大洋中心点作反证；`groundtrack_test.go` 覆盖圆轨道推算、
  纬度不超倾角、坐标往返与非法输入；`card_test.go` 与两个插件的 `image_test.go`
  覆盖面板尺寸、曲线与抗锯齿、徽章换行、±180° 环绕与渲染产物

### 🐛 修复：御神签运势排版与塔罗标签

- **运势排版**：`各项运势` 原以最多 4 列的 Markdown 表格输出，项目数超过一行时
  会被切成多张表，而分块之间只隔一个换行，后一张表的分隔行（`:---:`）被并进前
  一张表当作正文原样显示出来（截图中「盖新居、搬家 / 结婚、交往、旅行」之后那
  一行）。项目名长短也悬殊（「遗失物」对「盖新居、搬家、嫁娶、旅行、交往等」），
  表格在窄屏上必然被挤压。改为每项一行的列表，与纯文本版的「名称：内容」一一
  对应
- **塔罗标签**：Markdown 路径把 `牌意`、`解读` 写成 `**牌意** 值`（空格），而纯
  文本路径写的是 `牌意：值`，两条路径不一致，因此只有 Markdown 消息缺冒号；
  现统一为 `**牌意**：值` 与 `**解读**：值`
- **牌阵引用块**：牌阵位置说明 `> …` 后未留空行，CommonMark 的惰性续行会把紧跟
  的牌意与解读一并并进引用块，整段被当作引文渲染；单张牌不产生引用行，故只在
  多张牌阵出现。已补空行
- **防御性转义**：`mdCell` 更名 `mdInline`，转义不再局限于表格竖线，另覆盖反斜
  杠、反引号、星号、下划线与方括号，避免日后修订数据源时排版错乱

## v1.61.0 (2026-09-12)

### 🎴 御神签与塔罗：内置真实素材与完整中文解签

- **素材编译进二进制**：塔罗 78 张公有领域 RWS 牌图（`assets/tarot`），浅草寺
  签纸 100 番 × 2 页扫描（`assets/omikuji`，MIT）。运行时不依赖外部图床，
  同时删除外部图片下载缓存与对应的健康探针
- **御神签改发签纸图**：`/omikuji` 发送两页签纸的合成图，番号、吉凶、漢詩与
  解签由签纸本身承载。此前自绘的等级、签文与幸运属性与真实签纸并不相符
  （例如第 1 番实际为大吉，却被标为大凶），已连同编造数据一并移除
- **签文数据集**：补齐 100 番的吉凶、漢詩、译意与分类运势，并与内置签纸扫描
  交叉核对——吉凶全部落在真实七档内（大吉 17、吉 35、末吉 6、半吉 5、小吉 5、
  末小吉 2、凶 30），抽查番号的吉凶与首句与签纸一致
- **塔罗牌意**：78 张牌补齐牌位与解读；大阿尔卡纳逐张撰写正文，小阿尔卡纳由
  牌组主管领域与牌位所处阶段组合而成
- **单图牌阵**：`/tarot` 由「每张牌一张图 + 综合文字」改为整副牌阵合成一张
  JPEG 并带位置标签，三张牌阵体积由约 1.2 MB 降至约 274 KB
- **图文同发与降级**：支持 Markdown 的平台随图发送 Markdown 解签，否则退化为
  纯文本；平台不支持图文同发时拆成两条，图片渲染失败时只发文字
- **AI 工具**：`draw_omikuji`、`draw_tarot` 直接返回真实签文与解读，运势技能的
  提示词同步更新，避免模型自行杜撰签文或吉凶
- **回归**：`omikuji_test.go`、`tarot_test.go` 覆盖数据集完整性、吉凶分布指纹、
  查表越界、两种排版、牌阵合成宽度、缺牌面降级与抽牌去重；`assets_test.go`
  覆盖 278 张素材可解码与两页逐点布局；`preview_test.go` 在设置
  `FORTUNE_PREVIEW_DIR` 时输出样例卡片
- **清理**：删除生产路径已不再调用的 `renderTarotCard`、`renderErrorCard`，
  死代码不再靠 `//nolint:unused` 压住

### ⛏️ Minecraft：RCON 服务器管理 `/mcadmin`

- **默认关闭**：在既有只读 `/mc` 查询之外，提供面向运营与群主的服务器控制台
- **服务器只来自配置**：每条配置含名称、地址、可选 `rcon_host`/`rcon_port`、
  可引用环境变量的密码，以及可选的会话绑定（把该条目限制在某个群内）
- **最小命令面**：只暴露 `list`/`status`/`say`/`whitelist`/`kick`/`save`
  白名单子命令，没有原始控制台透传，被攻陷或误操作的调用者无法触达任意命令
- **破坏性操作需确认**：关闭白名单时不使用 `--yes`，而是回复绑定调用者与会话的
  一次性短码——命令解析器会把后一个 token 当作该标志的值
- **授权 fail-closed**：接受配置的权限节点或 superadmin 角色；群主只能操作绑定
  本会话的服务器；权限服务缺失时拒绝而非放开，避免把控制台交给所有群成员
- **输入净化与审计**：玩家名、理由与广播文本在发送前净化，避免换行被当成第二条
  控制台命令；密码不回显、不记日志、不写入审计；每个用户发起的操作都记录服务器、
  命令与结果
- **实现**：RCON 客户端重组多包响应（朴素实现会截断或阻塞），按服务器串行化命令
  并池化复用连接、空闲回收
- **回归**：进程内假服务器覆盖认证失败、不可达、多包输出与畸形帧；管理层覆盖
  配置解析、授权矩阵、会话绑定、输入净化与确认流程
- **限制**：RCON 仅适用于 Java 版；QQ 群消息不携带群角色，群主路径仅适用于会
  填充该信息的平台，否则回退到权限节点

### 🛡️ Minecraft：查询加固（负缓存 / 冷却 / GS4）

- **负缓存**（`err_cache_ttl`）：失败查询短暂记忆，避免对离线服务器重复付出
  完整直连超时加 API 兜底；调用方取消不作为服务器离线信号，不缓存
- **查询冷却**：按会话、按用户的间隔只作用于查询路径，`/mc add`、`/mc rm`、
  `/mc list` 不受影响；回复告知剩余等待时间而非静默失败
- **`gs4_mode`**（auto/always/never）：auto 只在 SLP 玩家样本不完整时探测；
  always 也会为空服务器获取软件与插件列表；非法值回退 auto
- **`block_private_targets`**：可选的私网与回环地址探测拦截，默认关闭，
  因为自建服务器才是常见目标
- **多目标对比**：`/mc` 在一张卡片内以有界并发比较多个服务器，单个失败不掩盖
  其他目标
- **运行时探针**：注册 `system/dependencies/minecraft`，暴露缓存规模与生效查询
  配置，不发起网络请求
- **回归**：覆盖负缓存与冷却契约、GS4 模式归一化、报文解析边界，以及收藏管理器
  的 nil 接收者安全

## v1.60.0 (2026-09-11)

### ✨ AI 插件：管理员按权限查询他人使用状态

- **背景**：会话严格按 `platform:chatID:userID` 隔离且无按用户索引，
  `/ai status`、`/ai stats` 只能查调用者自己，运营/客服没有手段了解某个用户的
  用量
- **用法**：`/ai status [@用户|用户ID]`、`/ai stats [@用户|用户ID]`，以及
  @机器人 自然语言路径（`@bot 统计 @张三`）；未指定目标时行为与旧版逐字一致
- **目标解析**：结构化 @ 列表优先（跳过机器人自身），其次正文中的显式用户 ID；
  纯字母 token（`update`、`detailed`）一律按自然语言处理，避免把
  "@bot status 是什么" 这类正常聊天劫持成查询
- **两档授权**（fail-closed）：平台群主/管理员仅限**本群**成员；RBAC
  `admin`/`superadmin` 可查任意会话；新增可委托权限 `ai.usage.view`
  （与 `ai.message.send` 同构）供客服/运维角色使用，无需下发通配权限。
  非 superadmin 不得窥探 superadmin（与 `/perm` 分级一致）
- **隐私边界**：只输出会话级计数与时间（消息数、LLM 调用次数、工具调用次数、
  创建/最后活跃时间、长期记忆条数），全程不读对话正文、不返回工具调用追踪
- **只读查询**：`SessionManager.PeekOrLoad` 依次查 LRU 与持久化存储，不创建
  会话、不写库、不 trim、不重排缓存——原 `GetOrCreate` 会为从未与 AI 对话过的
  用户凭空造出空会话并扰动 LRU 淘汰顺序
- **回归**：`usage_test.go` 覆盖 ID 形态、子命令前缀匹配、目标解析优先级、
  完整授权矩阵（含 superadmin 保护与权限来源缺失）、只读性、两条接线路径，
  以及"查询自己输出不变""自然语言不被劫持"两项回归

### 🐛 修复：@机器人 消息双重派发 + QQ @机器人 事件判定失效

- **根因**：`@` 判定与"本条消息是否已被 AI 触发命令 matcher 接管"的判定散落在
  matcher 规则、handler 内部与平台适配器三处，没有单一事实来源，由此产生两个
  方向相反的缺陷
- **双重派发**：`trigger_cmd` 已配置时，`OnMentionedBot + OnCommand(trigger)`
  与触发命令 matcher（注册在 `EventType=""`，覆盖全部会话类型）同时命中，
  一条 `@bot /ai hello` 产生**两轮完整对话**（两次 LLM 调用、两条回复），
  并发下还会通过 `Session.RequestInterrupt` 打断用户自己的回合。该分支本意是
  阻止 AI 抢答其他插件的命令，实际却关掉了文档主路径"直接 @机器人"（默认配置
  `at_bot: true` 下普通 @机器人 消息**完全无响应**）
- **修复**：对齐"群自主发言/私聊兜底"的形态——`OnMentionedBot` 加排除"命令
  消息"与"触发前缀已接管的正文"；新增 `triggerParses` 重算命令 matcher 的
  `OnParseCommand` 规则（`TrimSpace + SplitCommandPattern +
  ParseFromDefinition`），使"命中即必然被命令路径派发"成为精确互斥而非"是否以
  符号开头"，非符号触发词也不再双重派发
- **QQ @机器人**：`GROUP_AT_MESSAGE_CREATE` / `AT_MESSAGE_CREATE` 的事件类型
  本身即"@机器人"，报文不带 mentions 数组且正文占位符被替换为空格；因
  `qqEvent` 实现了 `MentionsEvent`，`OnMentionedBot` 走"扫描 @ 列表"分支恒
  返回 false（`at_bot` 无 `trigger_cmd` 时 @机器人 消息无任何响应；群策略
  `mention=on` 时 @ 了机器人的用户仍被 handleAI 丢弃）
- **统一口径**：新增 `platform.DirectedAtBotEvent`（事件级能力接口）承载该语义，
  并以 `platform.MentionedBot` 作为"本条消息是否 @ 机器人"的跨平台唯一定义：
  结构化 @ 列表（`IsSelf`）优先、`DirectedAtBot` 兜底；`OnMentionedBot` 与 AI
  插件的 `mentionedBot` 均委托它。不伪造 @ 条目——`Mentions()` 保持为空，避免
  messagelog 记录空 ID 的 @ 条目、段模型与 `Mentions()` 自相矛盾
- **回归**：`builtin/ai/routing_test.go` 用真实引擎跑 `registerHandlers` +
  `ProcessEventSync`，使重复派发表现为两条对话：`@bot + 触发前缀` 恰好 1 次
  LLM 调用/1 条回复，普通 @机器人 消息 1 次（修复前为 0），`/help` 为 0，
  `/ai reset` 恰好 1 条子命令回复，群自主发言与非符号触发词同样单次派发；
  `platform/qq` 覆盖 @ 正反例且 `Mentions()` 保持为空；`core/context` 覆盖
  `OnMentionedBot` 的决策顺序

### 🚀 平台能力：私聊/直聊事件的 DirectedAtBot

- `platform.DirectedAtBotEvent` 下发到事件类型本身即"直达机器人"但报文无法表达
  `@` 的适配器，修复私聊消息被 `platform.MentionedBot` /
  `context.OnMentionedBot` 判为"未 @ 机器人"
- 落地：Discord（DM 频道）、Telegram（私聊）、Satori（direct 频道）、
  OneBot（`message_type=private`）、Milky（friend/temp 场景）与 terminal
  开发适配器（私聊事件）
- 群/频道消息仍返回 false，继续依赖结构化 @ 列表（`IsSelf`）

### 🐛 修复：命令正文含撇号/半个引号时被静默丢弃

- **现象**：命令正文通常是自由文本，以下输入使 tokenize 失败，进而触发命令的
  `OnParseCommand` 规则静默返回 false，消息既不进 handler 也无任何提示
  （线上表现为"@bot 没反应"）：
  - 英文撇号：`/ai draw a pelican's bicycle as SVG`（孤立 `'` 被当作未闭合引号）
  - 路径尾反斜杠：`/ai open C:\Users\`
  - 半个引号：`/ai explain "quantum entanglement`
- **修复**：新增 `tokenizeLenient`——先试 `tokenize`，失败时退化为纯空白切分并
  打 debug 日志；引号闭合时与 `tokenize` 完全一致，既有语义不变。
  `ParseCommandLine` / `Parser.Parse` / `ParseFromDefinition` 统一使用它，避免
  同一输入在一个入口被容忍、在另一个入口被拒绝
- **回归**：`command` 包断言上述三种输入能解析出命令词与首个位置参数，同时
  `tokenize` 本身仍拒绝未闭合引号（宽容只存在于解析入口）；`core/engine` 复现
  插件层注册并覆盖 "@bot + 触发命令 + 自然语言正文" 的完整派发链路

### 🐛 修复：显式点名 AI 时正文被当作其他插件的命令丢弃

- **现象**：`handleAI` 在 `parsed == nil` 路径上无条件执行
  `isCommandMessage(content)` 并 `return nil`，把用户明确交给 AI 的正文当成其他
  插件的命令丢弃——既无回复也无提示，用户侧只看到机器人沉默
- **两个可复现场景**（均需 `cleanMessage` 剥离触发前缀后正文呈命令样式）：
  - 非符号触发词：`trigger_cmd` 为裸词时，正文 `<word>!cmd` 被清洗为 `!cmd` 后丢弃
  - 私聊直发合并转发：正文取自记录首行，以 `/` 开头时被丢弃
- **修复**：跳过判定改为"本条消息是否显式指向 AI"——命令解析路径
  （`parsed != nil`）、携带触发前缀的正文（已注册为独立前缀）、私聊直发合并
  转发，三者均把正文原样交给 AI；群自主发言/私聊自动回复等兜底路径仍跳过命令
  样式正文，不抢答其他插件的命令（`/ping`、`!!admin` 等）
- **回归**：`commandguard_test.go` 以"是否真的调用了 LLM"为信号，覆盖 `/ai` 后接
  命令样式正文（命令路径与兜底路径均须触达 LLM）、`/help`、`/ping now`、
  `!!admin status`、`/aiother` 不触发，以及 `/ai reset` 仍走子命令

### ✨ AI 插件：plugins.ai.fallback 成为跨会话兜底

- 开启后任何未命中命令的消息（群聊 + 私聊的全部非命令消息，即
  `group_autonomous` 与 `private_chat` 的并集）都会得到 AI 回复，不再需要
  "预留字段 + 低优先级路由规则"
- 入口 matcher 归一化为群/私聊一对 catch-all，确保一条消息不会被派发进两个 AI
  对话（两轮 LLM、两条回复）；群策略要求 @ 时仍在 `handleAI` 内按群过滤
- 移除配置中"预留字段，待低优先级路由规则"的过时注释，AI 插件指南补充说明；
  新增群（含/不含 @）、私聊与命令消息的路由测试

### 🔧 修复：RBAC 权限管理器从未注入事件上下文

- **根因**：生产代码从未调用 `ctx.SetPermissionManager`（只有测试调用），
  `ctx.GetPermissionManager()` 恒为 nil，所有基于它的检查静默退化为"权限系统
  未初始化"。缺陷不限于某个功能，以下路径全部是**死代码**：
  - `builtin/ai`：`isAdmin`（技能提升；也是 `isGroupAdmin` 的 RBAC 半边，该判定
    把守清空群记忆与修改群策略）与 `isSuperAdmin`（`/ai group global`）
  - `builtin/knowledgebase`：`isSuperAdmin`（管理子命令）
  - `core/context`：`OnHasRole` / `OnHasPermission` 路由规则从不匹配
  - `middleware/auth`：`RequireRole` / `RequirePermission` / `RequireAdmin`
    拒绝一切请求
- **可复现现象**：superadmin 无法清空群作用域记忆——清空群记忆只接受平台群主/
  管理员，本应接受 superadmin 角色的 RBAC 兜底从未生效
- **修复**：新增 `Bot.UsePermissionManager`，由 `Bot` 在创建每个事件上下文时
  写入（唯一的生产事件入口），并在 `cmd/bot` 用权限插件的 manager 接线——与
  HTTP API 解析出的是同一实例，两个入口授予的角色保持一致
- **回归**：`bot_permission_test.go` 断言经 `Bot` 到达的 handler 能看到同一实例
  的注入 manager 及其角色，未注入时上下文返回 nil 而非 panic（回滚注入即失败）；
  `builtin/ai` 断言 RBAC superadmin/admin 无需平台群角色即可清空群记忆，且无
  manager 时仍 fail-closed；`builtin/knowledgebase` 断言 `isSuperAdmin` 识别
  superadmin 角色，对无权用户与缺失 manager 返回 false

### 🔧 工程

- `cmd/bot/plugins/pic` 并发测试改用 `sync.WaitGroup.Go`（go.mod 已是 go 1.27），
  去掉 `Add/Done` + 闭包样板，行为不变

## v1.59.0 (2026-09-08)

### 🖼 AI 插件：模型多模态输出（图片附件）不再静默丢失

- **根因**：`ChatResponse` 只有 `Content string` 字段，模型在响应中直接
  返回的图片（原生图像输出模型，如"画一个苹果给我看"）被静默丢弃：
  OpenAI 端 `openaiMessageContent.String()` 只取 content 的 text 字段，
  Anthropic 端只拼接 `type=text` 的 content block——不报错、不留日志
- **修复**（provider 层）：
  - `ChatResponse` 新增 `Attachments []platform.Attachment`，
    `StreamEvent` 新增 `StreamEventAttachment` 事件类型
  - OpenAI：非流式/流式均解析 content 数组中的 `image_url` 片段；
    data URI 解码为二进制直传，http(s) URL 透传给平台；另支持
    OpenRouter 风格的 `delta.images` 补充通道
  - Anthropic：非流式解析 `image` content block；流式在
    `content_block_start`（type=image，一次性携带完整 base64）发出附件
  - data URI / 远程 URL 解析失败时静默跳过（与入站附件下载同策略）
- **修复**（编排层）：`processWithTools` 收集附件事件并跨轮次累积，
  与工具捕获的附件合并进最终 `ChatResult`（含中断/重试中止等全部
  收尾路径），经 handler 既有的附件发送通道随回复发给用户
- **附带修复**：`openaiMessageContent.String()` 原先对数组格式 content
  连文字都返回空串（多模态响应的文字部分同样丢失），现在拼接全部
  text 片段；`UnmarshalJSON` 容错个别兼容网关以单对象（非数组）返回
  多模态 content 的情况
- **回归**：`output_attachment_test.go` 覆盖 data URI/URL 转换、
  OpenAI/Anthropic 非流式与流式图片输出、编排层附件收集共 7 个用例

## v1.58.0 (2026-09-08)

### 🖼 pic 插件：Markdown 图文卡片 + 内存治理

- **Markdown 图文卡片**（`cmd/bot/plugins/pic`）：`/pic` 改为每张图一条
  消息 = 图片 + Markdown 作品信息（来源/原图为可点击链接，替代裸 URL
  刷屏）。按平台能力回退：`CapMarkdown` 图文卡片 → `CapCaption` 图文同发
  （纯文本）→ 纯文本汇总。卡片无序号、图片置顶、紧凑分隔
- **内存治理**（大量用户并发触发 /pic 时 RSS 从 ~96MB 冲到 4GB+ 的根因）：
  - `infra/imagekit`：新增解码预算 `Options.MaxDecodeBytes`（默认 128MB），
    解码前 `DecodeConfig` 只读图片头，预估像素缓冲超预算的图跳过重编码。
    实测 8000×8000 PNG 单次 Compress 分配从 1375MB（×776）降到 ~0
  - 下载上限 20MB → 64MB：超大但合法的图（如 konachan 大尺寸 PNG）改为
    "下载后压缩再发送"；体积判定改为读后判定（读 maxBytes+1 字节），
    修复 chunked 响应无 Content-Length 时漏判、截断数据当成功返回的隐患
  - 全局信号量 `download_concurrency`（默认 4，钳制 1..16）约束"下载+压缩"
    流水线：瞬时峰值 = 并发数 × 单图峰值，不随命令并发数线性增长

### 🖼 QQ 官方：Markdown 图文同条（msg_type=2 内嵌图片）

- **根因**：QQ 官方 API 的 Markdown（msg_type=2）与富媒体（msg_type=7）
  是互斥的消息类型，`Markdown` 字段 + 图片附件此前走富媒体路径导致
  Markdown 被丢弃
- **实现**（`platform/qq/sender.go`）：图片以原生 markdown 图片语法
  `![image #宽px #高px](公网URL)` 内嵌，正文按 Markdown 渲染：
  - 本地图片强制走分片上传换取合并响应的 `raw_url`（COS 预签名公网
    URL，URL 直传接口不返回公网链接）
  - **对象 Content-Type 修复**：分片 PUT 此前不带 Content-Type，COS 默认
    存为 application/octet-stream，QQ 转存/渲染失败且静默（破损图片图标，
    官方 `force_verify_image_resource` 默认关闭）。现按"魔数嗅探 → 附件
    MIME → 类型兜底"写入真实类型（预签名 URL 仅签 host 头，附加
    Content-Type 不破坏签名）；真机验证修复前破损、修复后正常
  - 图片显示尺寸从附件头部解出（DecodeConfig，最长边缩放到 600px）——
    原生 markdown 图片缺 `#宽px #高px` 尺寸参数时图片不渲染
  - Markdown 发送失败（如无 markdown 权限 304036）回退 msg_type=7
    富媒体图文混排，正文降级为可读纯文本（`plainTextFromMarkdown`），
    图片与信息不丢失

### 🔧 Satori：修复二进制附件静默丢图（存量问题）

- 此前 sender 直接编码发送，Data-only 附件在 `EncodeOutboundMessage` 中
  被静默跳过（无 URL）：消息正常发出但附件丢失且无任何错误
- 现在 Send 前经 `upload.create` 上传并回填 `Attachment.URL`，以
  `<img>` 等元素随消息同条发送；上传失败显式报错；URL 附件不触发上传

### 📚 文档

- `PLATFORM_CAPABILITIES.md`：补充 Markdown 平台"Markdown + 附件"同条
  消息的各平台落地方式说明
- `APP_PLUGINS.md`：pic 配置节补充 `download_concurrency`、
  `send_thumbnail_max_bytes/dimension` 与大图处理说明

## v1.57.1 (2026-09-07)

### 🖼 QQ 群聊纯图片：去掉历史空格占位（content 省略）

- **根因**：早期官方文档将群聊发消息接口的 `content` 标注为必填，
  `platform/qq` 的 `sendMediaMessage` 在群聊纯图片（无正文）时补 `content:" "`
  空格占位；2026-08-11 版文档已将群聊 `content` 标为可选，富媒体官方示例本身
  不带 `content`
- **修复**（`platform/qq/sender.go`）：纯图片无正文时直接省略 `content` 字段，
  不再补空格。真机验证（2026-09，测试群）显示空格占位会让 QQ 端在图片下方
  渲染出多余空格行；省略后群聊纯图（含带 `message_reference` 的被动回复）
  发送正常、图片下方干净
- **回归**：`TestSendImageOnly_MediaMessageContent/群聊省略content` 断言群聊
  纯图载荷不再包含 `content` 字段；单聊行为不变（本就省略）

## v1.57.0 (2026-09-07)

### 💬 QQ 消息引用气泡：按条控制，插件默认启用（message_reference）

- **按条引用标记**（`platform`）：`OutboundMessage` 新增 `QuoteTrigger` 字段与
  `WithQuoteTrigger()` 方法——发送时引用"触发本条会话的那条消息"，由插件在
  发送时逐条选择、**默认关闭**，无任何全局/启动配置；显式 `ReplyToID`
  （reply 段/`WithReply`）优先级更高，两者都未提供时不产生引用；事件无可引用
  消息（主动推送/定时任务等）时标记静默不生效，无需调用方判断平台
- **QQ C2C/群聊**（`platform/qq`）：事件解析时将 `message_scene.ext` 中的
  `msg_idx`（REFIDX_…）存入 `ChatInfo.Tokens[qq.TokenQuoteID]`，Sender 据此
  映射 `message_reference.message_id` 渲染引用气泡；频道消息沿用消息 ID 作为
  引用目标
- **引用与被动授权解耦**：`message_reference`（展示气泡）不再兼任被动回复的
  `msg_id` 来源——被动授权一律取事件 token（`msg_id`/`event_id`），二者可同时
  携带（真机验证文本/Markdown/纯媒体/图文混排均正常，多段文字不再被吞）
- **引用机器人自己的消息**：QQ 发送响应 `ext_info.ref_idx` 现存入
  `SendResult.RefIDX`（REFIDX_…），作为引用机器人已发消息时的
  `message_reference.message_id` 目标
- **内置插件默认启用**：`ping`、`autoresponder` 命中回复、`customcommands`
  命令执行、`ai` 对话最终回复现在带引用气泡；AI 仅最终答复引用，
  过程性输出（send_tool/计划展示等）不受影响

## v1.56.0 (2026-09-06)

### 🚀 QQ 群成员管理接口（2026-09-03 官方新增）

- **群成员列表/单成员查询升级**（`platform/qq`）：官方将群成员列表由
  `POST /v2/groups/{group_openid}/members`（limit/start_index 分页）改为
  `GET .../members` cursor 分页（每页最多 30 条），并新增单成员查询
  `GET .../members/{member_openid}`。`GetGroupMemberList` 现按 next_cursor
  翻页并填充 DisplayName/GroupRole/JoinedAt（原仅 UserID/JoinedAt），
  `GetGroupMember` 不再返回 ErrNotSupported
- **踢人/拉黑**（`platform.GroupManager`）：`KickMember` 映射官方群成员
  批量移除 `POST /v2/groups/{group_openid}/batch_remove_members`（单次最多
  20 个，需群管理员身份，仅能操作普通成员）；`permanent=true` 时同时加入
  群黑名单（禁止重新加入），QQ 平台自此支持踢人；`SetAdmin` 仍不支持
- **群黑名单**（QQ 特有，经 `openapi.OpenAPI` 通道 B 暴露）：查询
  `GET /v2/groups/{group_openid}/member_blacklist`（cursor/limit 分页）与
  操作 `POST .../member_blacklist`（op=add/del，单次最多 20 个，目标成员
  仍在群中时无法加入黑名单）
- **能力文档同步**：`PLATFORM_CAPABILITIES.md` 群组管理矩阵中 QQ
  `GroupManager` 更新为 ✅（带脚注说明踢人/禁言实现路径）；
  `platform/optional.go` 能力注释同步
- 以上接口官方标注"正在内邀接入中，仅白名单机器人可用"（错误码 11253），
  未开通白名单的机器人调用会返回权限错误
- **防回归**：新增只读真机测试 TestQQGroupMemberAPIsLive（`-tags network`，
  验证成员列表/单成员/群黑名单查询，遇 11253 时以 Skip 提示而非失败）

## v1.55.0 (2026-09-06)

### 🖼 pic 插件：无结果引导与内容分级防绕过

- **修复：查无标签必报错**（`plugins/pic`）：safebooru.org 对无结果查询返回
  200 + 空响应体（Gelbooru 0.2.x 行为），解析层此前以"解析响应失败：
  unexpected end of JSON input"报错并在多站竞速中稳定抢跑——任何查无此标签
  的请求必然回复报错而非"没有找到匹配的图片"；
  空响应体现按 0 条结果处理
- **相似标签推荐**（新增 `suggest.go`）：无结果时向 Moebooru
  （konachan.net / yande.re）`tag.json?name=<前缀>*` 探测相似标签（Gelbooru
  系标签补全接口已废弃：safebooru 返回空、gelbooru.com 返回 "Deprecated"，
  2026-09 实测）。完整前缀 + 前 3 字符双路探测覆盖中间拼错
  （touhuo → tou* → touhou），编辑距离升序 + 站内热度降序取 top3，回复
  "标签「x」未收录，你是不是想找：…（试试：/pic …）"；标签存在但无结果时
  提示组合冷门或分级过滤；探测失败降级通用提示不误导（10s 超时、至多
  3 标签、单站失败换站、命中即提前结束）
- **meta 标签注入过滤（防绕过）**：用户标签中含 rating: / sort: / order: /
  date: 等冒号 meta、取反（-tag）与通配符（* ?）的一律丢弃并记录 warn
  （`/pic` 命令与 AI 工具 `get_random_image` 共用路径全覆盖）——实测
  rating:questionable / rating:e 注入可绕过内容分级，sort:score 等可偏置
  随机性，-rating:general 可清空查询
- **safebooru 分级模型修正**："整站仅 safe"为错误假设——2026-09 实测存在
  大量 questionable 内容（rating:questionable 成批可查）、无 explicit；模型
  改为 [safe, questionable]，`rating: safe` 精确档经 -rating:questionable
  排除法过滤（正向过滤会漏掉一半：新旧评级 safe/general 并存）；rangeTags
  新增正标签不可用时降级为排除法的路径
- **Moebooru 弃用 order:random**：yande.re 实测间歇性返回 0 或远少于 limit
  的结果（10 条 limit 常返回 0-2 条）、konachan 偶发异常——yande.re 在
  safe..questionable 配置下长期静默失效；改为随机页码（1..8）取池 +
  客户端随机选取，冷门标签越界页自动回退第 1 页，yande.re 自此恢复出图
- **防回归**：新增联网测试 TestNetworkRatingFilterEnforced（`-tags network`）：
  safebooru@rating:safe 查 nude 全部 safe 级（q 被排除）、yande.re 稳定出图
  且无 explicit、gelbooru 查 nude 无 explicit（基线 10/10 explicit）；单测
  覆盖注入过滤、随机页码回退、空响应体解析、推荐排序与降级

## v1.54.0 (2026-09-05)

### 💬 QQ 合并转发消息全链路支持

- **结构化解析**（`platform/qq`）：合并转发（message_type=102）的扁平渲染
  文本解析为 SegmentForward 段。实测双形态支持（2026-09 报文核验）：
  直发形态（首行 `[标题]` + `=== 消息 N ===` 分块）与被引用形态（无标题行，
  记录包在单个条目内，`[关联消息]` + `--- 第N条 ---` 缩进树）；递归还原
  嵌套转发/嵌套引用/多行正文，`[附件N]` 行提取为统一附件（URL/尺寸/大小，
  文件名含空格安全）；解析失败退化为普通文本，不丢数据
- **统一类型与渲染**（`platform/forward.go`）：`ForwardRecord`/`ForwardNode`/
  Kind 常量与 Extra 键（`forward_nodes`/`quote_forward`）上移 platform 包，
  下游插件零平台依赖消费；`ForwardRecordText` 统一渲染（媒体只出占位符
  不泄漏时效 URL；单条 200 rune、每层 50 条、3 层嵌套深防膨胀），跨平台
  降级摘要（title/summary）同步填充
- **引用聊天记录可读**（103 引用 102）：被引用记录解析挂 reply 段
  `quote_forward`，空正文不再以整段扁平文本兜底（记录内 `/update now`、
  `/mc` 等命令文本不进入 Content，防误触发插件）；`QuotedImage` 新增记录
  载荷提取（递归嵌套，优先级位于归一化引用附件之后）
- **AI 对话接入**（builtin/ai）：
  - 私聊直发合并转发：渲染记录文本进入对话；**群聊直发不触发**——QQ 转发
    无法携带 @，群里不存在显式触发意图（自主发言群亦然），防刷屏；记录仍
    入群聊窗口上下文，讨论时引用该记录即可
  - 引用聊天记录：回复上下文注入记录全文（替换 `"[聊天记录]"` 占位符）
  - 视觉：直发记录内图片（含嵌套记录）走标准图片管线注入（缓存/SSRF/
    大小校验/内容嗅探），上限 `max_images_per_message` 超出截断而非整条
    拒绝，截断部分在渲染文本中以 `[图片]` 占位可感知
- **消息记录**（builtin/messagelog）：直发合并转发入记录时渲染结构化文本，
  消息窗口 / 回复链 / 统计等文本型下游可感知转发内容

## v1.53.0 (2026-09-05)

### 📊 可观测性：框架与 AI 全面指标化

- **出站发送指标**（`remilia_send_total{platform,status}` / 
  `remilia_send_duration_seconds{platform}`）：经 ctx.Reply 的 OutboundObserver
  机制按事件注入（不包装 Sender，保留平台可选接口断言）；sender.Metrics 装饰器
  同步启用（此前已实现但从未接线），标签新增 platform
- **Handler 异常信号**（Recover/Timeout 中间件）：`remilia_handler_panics_total`、
  `remilia_handler_timeouts_total`——最强的问题定位信号
- **命令使用统计**：`remilia_command_total{command}`（telemetry 中间件，
  子命令按父命令名计数），可用于命令热度分析与面板排序
- **事件入口画像**：`remilia_events_received_total{platform,kind}`
  （引擎 ProcessPlatformEvent* 三入口统一打点）
- **去重丢弃**：`remilia_dedup_dropped_total{platform}`
- **AI LLM 指标**（Provider 装饰器，NewProvider 统一包装）：
  `ai_llm_calls_total{model,result}`（ok/error/stopped，`/ai stop` 中断单独计数）、
  `ai_llm_latency_seconds{model}`（流式覆盖整段消费时长）、
  `ai_llm_tokens_total{model,type}`（prompt/completion）、
  `ai_tool_calls_total{tool,result}`
- **Token 用量解析**：ChatResponse/StreamEvent 新增 `Usage` 字段；
  OpenAI 流式经 `stream_options.include_usage`（新配置 `include_usage`，默认
  true，不兼容该字段的网关可关闭）；Anthropic 解析 message_start（输入）与
  message_delta（输出）
- Grafana "Remilia Bot" 看板扩至 23 个面板（新增出站发送、panic/超时、
  去重丢弃、LLM 调用/Token/延迟、命令与工具 Top10 排行）
- 新增配置：`plugins.ai.include_usage`（默认 true）

## v1.52.0 (2026-09-05)

### ✨ minecraft 插件全面升级

- **按会话收藏服务器**：`/mc add <名称> <地址>` / `/mc rm <名称>` / `/mc list`
  （SQLite 持久化，每会话最多 10 个，storage 服务缺失时优雅降级）；
  `/mc <名称|序号>` 快捷查询；版本参数支持前后两种顺序
  （`/mc java <目标>` 与 `/mc <目标> java`）
- **GS4 Query 完整玩家列表**：服务器开启 enable-query 时绕过 SLP sample 数量
  限制获取全部在线玩家，并解析服务端软件与插件数量（卡片新增"服务端"行，
  含地图/模式行）；带本地 UDP 仿真服务器端到端测试
- **玩家头像**：Java 版在线玩家经 mc-heads.net 拉取头像（正版 v4 UUID 优先；
  离线模式服务器的 v3 UUID 自动回退按玩家名解析），卡片玩家列表渲染为
  两列头像网格；头像缓存 10 分钟
- **查询缓存与并发合并**：查询结果 TTL 缓存（默认 60s，`cache_ttl`）防打满
  mcsrvstat.us 限额；singleflight 合并 TTL 过期瞬间的并发同 key 查询；查询
  失败（离线等）走 15 秒负缓存，群聊连查离线服务器不再反复重走完整链路；
  SRV 解析结果缓存 5 分钟（无 SRV 记录的主机同样缓存）
- **直连查询加固**：新增 `direct_query` 配置（默认 true）——出站需代理或
  防火墙限制（直连仅内网可用）的部署可设为 false 全部走 API；私有（内网）
  地址不再发送给第三方 mcsrvstat.us（防内网拓扑泄露）；连接改双栈
  （tcp/udp，支持 IPv6-only 服务器）
- **修复 MOTD 渲染**：§ 颜色码按 UTF-8 rune 解析（原按字节处理会在正文混入
  杂散 0xC2 乱码字节）；JSON 文本组件内嵌旧式 § 码现在生效（颜色/加粗继承
  组件属性，颜色码按 MC 语义重置加粗）；多行 MOTD 按行拆分（第二行走次级
  MOTD）；加粗段伪加粗渲染；`&` 仅在后跟合法代码字符时作前缀
- **Bedrock 字段补全**：次级 MOTD、游戏模式、协议版本号；**协议号 → 版本名**
  兜底显示（version name 缺失时显示 ≈近似版本）
- **修复地址解析**：`net.SplitHostPort` 支持 `[::1]:25565` 与裸 IPv6、端口
  合法性校验、http(s):// 前缀剥离；查询超时预算由直连与 API 回退共享
  （原先最坏 4×timeout）；mcsrvstat.us 非 200 响应给出明确错误（429 限流提示）
- **离线状态卡片**：查询失败时渲染离线卡片（附错误原因），替代纯文本错误
  （原离线卡片为不可达死代码）
- **Prometheus 指标**：`minecraft_queries_total{result,via,edition}` /
  `minecraft_query_duration_seconds` / `minecraft_cache_hits_total` /
  `minecraft_gs4_queries_total`；状态新增 `Via` 字段标记查询途径（slp/raknet/api）
- AI 工具 `query_minecraft_server` 支持**收藏名/序号**（与 /mc 命令同一收藏库，
  按来源会话隔离）；工具参数描述与 minecraft_query 技能提示同步更新
- 手写 base64 解码替换为标准库；favicon 解码容错（无填充 base64）

### ✨ AI 工具会话上下文

- `executeTool` 注入的工具源信息新增 `platform` 字段，并新增导出 API
  `WithToolSource` / `ToolSourceFromContext`（仿 CallerInfo 惯例）——插件工具
  现可读取当前会话信息（平台/会话 ID/发送者/是否群聊），用于会话级状态

### 🔧 工程

- cmd/bot 新增依赖 `golang.org/x/sync`（singleflight）
- `config.example.yaml` 补充 minecraft 插件配置节文档（direct_query 等新键）
- minecraft 插件测试扩至 26+ 用例：本地 SLP / RakNet / GS4 仿真服务器端到端、
  收藏 SQLite CRUD 与会话隔离、MOTD/地址解析/私有地址判定/协议映射

## v1.51.0 (2026-09-02)

### ✨ AI 插件：QQ 操作/计划按钮与可靠的停止生成

- **QQ 指令按钮（type=2，不产生互动回调）**：AI Markdown 回复（QQ 单聊/群聊，
  频道除外）底部附带"重新生成"（`/ai retry`）与"清空会话"（`/ai reset`）
  按钮；计划消息（create_plan 推送与 `/ai plan` 状态回复）附带"查看计划"
  （`/ai plan`），回合进行中时另附"停止生成"（`/ai stop`）。点击不产生
  INTERACTION_CREATE，规避 QQ webhook 下回调按钮投递延迟导致的"请求第三方
  失败"（与 about 插件同一通道）
- **自动发送策略**：仅"重新生成/查看计划"在 QQ 单聊手机端（8983+，
  `Enter=true`）点击自动发送；"清空会话/停止生成"不自动发送（点击仅填入
  输入框，避免误触）；桌面端与群聊填入 `@bot <命令>` 由用户手动发送
- **可靠的停止生成**：`/ai stop`（文本命令或计划消息上的"停止生成"按钮）
  通过回合级中断上下文**立即取消进行中的 LLM 流**——单轮流（无工具调用）
  同样立即生效，无需等流自然结束；已生成部分保留为回复；停止时**一并取消
  进行中的任务计划**，半途中断后不再按旧计划在后续回合/后台自动推进
- **校验短路**：主动停止/被新消息抢占后不再送入回答校验器，避免额外 LLM
  调用与二次生成（`verify_enabled` 开启时同样生效）
- **清空会话语义统一**：`/ai reset`、QQ 客户端"清空会话"按钮与原生 type=14
  （CLEAR_SESSION）入口共用同一路径——生成中拒绝并节流提示（进行中回合持有
  会话指针），空闲时删除会话历史
- **防刷屏**：`/ai retry`、`/ai reset` 文本命令与按钮共用会话级触发冷却
  （3s 窗口），忙时提示按会话节流，重复点击/连发命令不再刷屏
- 新配置 `qq_regen_button` / `qq_clear_button` / `qq_plan_button`（默认
  true）；`markdown=false` 或纯文本/富媒体/频道消息不附加按钮

### 🚀 QQ 平台能力

- **消息反馈（type=13，AI 赞/踩）解析**：反馈事件会把被点消息 action_button
  的 `callback_data` 原样回传为 `button_data`，现以 `feedback_opt`
  （LIKE/DISLIKE）为内容，避免上层误判为按钮命令（如"重新生成"被赞/踩触发）
- **原生清空会话（type=14，CLEAR_SESSION）解析**：无按钮/反馈数据，平台层
  合成固定内容 `clear_session` 供插件分派（builtin/ai 据此清空会话）
- 互动 DTO 补齐 `FeedbackOpt` 字段并标注各互动类型（11-20）；`action_button`
  标注为实验性透传字段（公开消息按钮请使用 keyboard 指令按钮）

### ✨ about 插件

- `/about`（含 `/botinfo`）的"查看命令列表"按钮在 **QQ 单聊（C2C）手机端
  点击自动发送** `/help`（`Enter=true`）；群聊/桌面端仅填入输入框，其余平台
  保持原回调行为

### 🎨 aimage 插件

- **发送前压缩**：生成图超过 `send_max_bytes`（默认 5MB）/ `send_max_dimension`
  （默认 4096）上限时经 `infra/imagekit` 压缩后发送（与 pic / sauce 同一套
  逻辑），避免 QQ 等平台超限降级为文件类型；0 = 不限制
- **QQ 变体建议键盘**：单图生成完成后附带一条提示键盘（`qq_variant_keyboard`，
  默认 true，仅 QQ 生效）：点击把"同款重绘 / 水彩、赛博朋克风格变体 / 常用
  尺寸"的 `/aimage` 命令填入输入框（type=2，不产生回调）；多图场景跳过

### 📌 qqpanel 插件

- 面板/菜单自动构建排除**未声明 Description 的内部指令**（如 pluginctrl
  动态注册的 `/开启`、`/封禁` 等管理指令），避免空白描述项挤占 20/10 项上限；
  默认排除清单新增 `/logs`

### 🔧 工程

- 文档与示例配置同步：`AI_PLUGIN.md`（QQ 按钮接入与停止生成说明）、
  `APP_PLUGINS.md`（aimage 压缩/变体键盘、qqpanel 排除规则）、`FAQ.md`
  （QQ 按钮回调不稳定的已知问题与指令按钮规避方案）

## v1.50.1 (2026-09-02)

### 🐛 修复

- **`/ai`、`/kb` 命令缺少描述**：主命令定义补全 `Description`，`/help` 命令列表
  与 `/qqpanel setup` 生成的指令面板元素不再显示空描述（已创建的面板需重新
  执行 `/qqpanel setup` 才会带上新描述）

## v1.50.0 (2026-09-02)

### ✨ 新插件：qqpanel — QQ 指令面板与自定义菜单

- **新增 `qqpanel` 插件**（`cmd/bot/plugins/qqpanel/`）：基于 QQ 开放平台
  `/v2/panels`（指令面板）与 `/v2/menu`（自定义菜单）接口，自动从引擎命令表
  提取命令生成面板 / 菜单：
  - `/qqpanel setup [scope]` 自动创建指令面板（默认 `group`）、`/qqpanel list
    [scope]` 列出面板、`/qqpanel rm <panel_id>` 删除面板
  - `/qqmenu synchelp` 按命令表构建 C2C 自定义菜单、`/qqmenu status` 查询菜单
  - 写操作需 `qqpanel.manage` 权限；`plugins.qqpanel.exclude` 可追加排除命令
- **自动构建排除规则**：隐藏命令、插件自身命令、声明了 `Permissions` 的命令，
  以及默认管理类命令（`/plugin`、`/perm`、`/welcome`、`/mute`、`/update` 等）
  默认不进入面板 / 菜单，避免普通用户点击后收到"权限不足"；面板元素名/描述
  按平台 14/30 字符（中文按 2 字符计）限制自动截断

### 🚀 QQ 平台能力

- **指令面板与自定义菜单 v2 接口**：`GET/PUT /v2/menu`、`GET/POST /v2/panels`、
  `GET/PUT/DELETE /v2/panels/{panel_id}`、`PUT /v2/panels/{panel_id}/target`，
  聚合进 `openapi.OpenAPI` 的 `MenuManager` / `PanelManager` 子接口
- **群成员列表与消息详情**：`POST /v2/groups/{group_openid}/members` 群成员列表
  （limit/start_index 分页）；`GET /channels/{channel_id}/messages/{message_id}`
  子频道消息详情；群消息富媒体发送支持 `action_button` / `prompt_keyboard`
- **事件解析与订阅**：新增 `SUBSCRIBE_MESSAGE_STATUS`（消息订阅状态）事件解析；
  订阅 `open_forum` / `audio_live` / `group_members` intents 并解析
  `OPEN_FORUM` 论坛事件

### 🐛 修复

- **QQ 大文件分片上传**：`upload_prepare` 返回的 `parts` 数组解析与
  `md5/sha1` 字段补齐，修复部分场景下 "chunked upload prepare returned no
  presigned urls" 导致附件发送失败的问题

### 🔧 工程

- **imagekit 压缩能力抽取**：sauce / pic 共用的发送前图片压缩逻辑提取为
  `infra/imagekit`（PNG 无损优先、超限转 JPEG 降质量、边长等比缩小），
  两个插件统一走同一套软限制；sauce 新增 `send_thumbnail_max_bytes` /
  `send_thumbnail_max_dimension` 配置与 `/sauce -original` 发送原图 flag
- `go fix` 清理：整数区间 `for i := range n` 现代化改写

## v1.49.0 (2026-08-31)

### ✨ 新插件：aimage — 文生图

- **新增 `aimage` 插件**（`cmd/bot/plugins/aimage/`）：AI 工具 `generate_image(prompt, size?, n?)`
  + `/aimage <提示词> [-size 宽x高] [-n 张数]` 命令，双入口按需选用（只想走命令触发的用户
  无需经过 AI 编排）
- **双后端**（`plugins.aimage.provider` 切换）：
  - `openai`：OpenAI 兼容 `/images/generations`（DALL-E、SiliconFlow 等中转），支持
    `url` / `b64_json` 两种响应
  - `sdwebui`：本地 Stable Diffusion WebUI `/sdapi/v1/txt2img`（AUTOMATIC1111 风格），
    支持 `steps` / `cfg_scale` / `negative_prompt` 参数，`n>1` 时逐张请求
- **结果统一物化为二进制直传**：base64 直接解码、URL 先下载再直传（不走 URL 转发），
  规避生成 URL 过期与 SSRF 问题；下载走 `netguard` 公网校验 + 逐跳 `RedirectPolicy`
- **安全与成本**：`generate_image` 标记 `RequiresApproval`（`tool_approval=restricted`
  模式下生成需人工审批）；`max_n` 硬上限防刷；默认 120s 生成超时防挂起
- 配置 `plugins.aimage`：`enabled / provider / base_url / api_key / model / size /
  max_n / timeout / steps / cfg_scale / negative_prompt / proxy`；`enabled=false`
  （默认）时不注册工具与命令

### 🧪 测试

- aimage 客户端/插件测试：openai `b64_json` 与 URL 下载两条路径、API 错误透传、
  HTTP 错误、sdwebui 请求参数与循环生成、空结果、空 prompt、尺寸解析、MIME 嗅探、
  工具注册条件（未启用返回 nil）、`n` 钳制、无发送能力回退、配置默认值/覆盖

## v1.48.4 (2026-08-31)

### 🐛 修复

- **sauce 走代理时图片下载失败**：下载客户端把 SSRF 拨号守卫叠加在代理
  Transport 上，拨号目标是代理地址（如 `127.0.0.1:7890`）时被公网校验误伤，
  报 `proxyconnect tcp: connection to non-public address blocked`。netguard
  新增代理感知的 `GuardTransport`：代理地址白名单放行（显式配置或环境变量
  `HTTP(S)_PROXY`/`ALL_PROXY`），直连目标仍校验公网 IP（保留 DNS 重绑定防线）；
  sauce 下载客户端改用 `GuardTransport`，URL 级 SSRF 校验（`AllowURL` +
  逐跳 `RedirectPolicy`）保持不变

### 🧪 测试

- netguard 新增 `GuardTransport` 用例：显式/环境变量代理拨号放行、直连非公网
  目标仍拦截、代理白名单不放行白名单外的回环地址；sauce 下载客户端回归用例更新

## v1.48.3 (2026-08-31)

### 🐛 修复

- **sauce 等待窗口被 AI 抢先消费**：等待 matcher 优先级提到默认 matcher 之前并
  阻断后续匹配（规则限定同一会话 + 同一用户，不影响他人），窗口内消息（尤其是
  图片）不再被 AI 等插件抢先响应；附带修复 handler 内自删的一次性临时 matcher
  残留为僵尸的问题（此前 `GetTempMatcherCount` 永不归零）
- **配置时长支持 d/w 单位**：新增 `config.ParseDuration`（`time.ParseDuration`
  超集，额外支持天/周，如 `7d`、`2w3d`），修复 `messagelog.attachments.gc.grace_period:
  "7d"` 等配置热重载报 `unknown unit "d"` 的问题；messagelog 校验全部改用新解析器

### 🧩 messagelog

- **配置解析迁入插件自身**：新增 `OptionsFromConfig`，`cmd/bot/plugins.go` 不再
  内联逐字段解析；非法配置拒绝生效并回退默认选项启动（与热重载语义一致）
- **`download_retries` 指针化**：缺省 = 3 次重试，显式 `0` = 不重试；此前未配置
  会被零值覆盖成 0

### 🔧 工程

- 全库 `go fmt` / `go fix` 清理（Go 1.27 `new(expr)` 指针字面量，移除 `xxxPtr`
  辅助函数）

## v1.48.2 (2026-08-30)

### 🔧 工程

- **EventBus 发布日志补充上下文**：`PublishContext` 的 Debug 日志在事件负载实现
  新增可选接口 `plugin.ContextLogger` 时附加紧凑摘要；`MessageRecorded` 实现该接口，
  输出 `event_id` / `direction`（inbound/outbound）/ 会话 / 用户 / 平台 / kind /
  send_status / 编辑撤回标记，入站与出站的 `message_recorded` 发布一目了然；
  其它主题回退打印 `payload_type`

## v1.48.1 (2026-08-30)

### 🐛 修复

- **统计派生表原子提交**（builtin/statistics）：`flush()` 的四张派生表
  （words / daily / users / chats）改为单事务提交，读者不再观察到「词频已更新而
  daily/chats 未更新」的中间状态；`truncateAll()` 同样改为单事务，崩溃不再留下
  只清空部分表的半截状态
- **messagelog retention 删除原子化**：`deleteMessageIDs` 将 mentions / 附件引用 /
  消息记录放在同一事务内删除，失败整体回滚，不再残留孤儿附件引用
  （此前残留会阻塞二进制 GC 回收）

### 🧪 测试

- 统计订阅测试改用 `testing/synctest`：虚拟时钟推进 flush 间隔，消除轮询与真实
  等待，修复 `TestIncremental_EventSubscription` 偶发 `got []`（flush 中间窗口竞态）

## v1.48.0 (2026-08-30)

### 🤖 AI 上下文基于 messagelog v2（builtin/ai）

**群聊窗口**

- 统一走 `QueryChat`（热缓存 + SQLite 补齐）：`context_group_include_bot` 时查询层
  排除 pending，failed/unknown 的未发出回复不再以机器人身份注入（以 `send_status`
  为准，旧数据视为已发出）
- @ 提及标注：窗口条目结构化呈现记录的 `Mentions`（跳过机器人自身，最多 3 个），
  避免 QQ 等平台剥除 @ 标记后 AI 漏看被提及对象
- 回复上下文支持回复链追溯：沿 `ReplyToEventID` / `ReplyToMessageID` 逐层向上
  （最多 3 层），命中出站消息以"机器人"标注发送者；QQ 引用消息段兜底保留

**多模态图片**

- 引用图片优先从 messagelog 附件存储解析（平台消息 ID → event_id → 附件行 →
  `FetchContext` 有界同步下载）：URL 过期免疫、内容去重、会话缓存复用；未命中
  回退段提取直链
- 待合并图片窗口改为记录附件引用而非二进制：表情包不再提前下载，窗口内文字消息
  到达时才水合（存储优先、URL 兜底）；引用持久化到 session，重启后 follow-up
  仍可合并；图片数量限制（`max_images_per_message`）在合并前统一校验

**RAG**

- 候选统一走 `QueryRange`（热缓存 + SQLite 合并）：私聊刚发送未 flush 的消息
  也能进入候选，替代旧的仅 DB 查询路径；保持最新在前供语义兜底排序

### 🧩 messagelog API 补充

- 新增 `AttachmentsByEventID`：按 `event_id` 返回已落库附件行
- 新增 `FetchContext(ctx, id)`：有界同步下载（供 AI 等消费方拉取未 ready 附件）
- `QueryChat` DB 兜底路径补载 Mentions，与缓存条目一致（群窗口 / 回复上下文依赖）

### 🔧 工程

- golangci-lint 清理：errcheck（`DiscardTemp` / `ROLLBACK` / GC 错误处理）与
  unused（`diskBudget` 锁、`cache.snapshot`、`spool.oldestAge`）
- 临时暂停 standalone staticcheck：staticcheck 在 Go 1.27 泛型方法下崩溃
  （上游 golang/go#81188，暂无修复版），golangci-lint 侧排除 SA4023，
  待上游修复后恢复

## v1.47.0 (2026-08-30)

### 🧠 消息日志重设计（事实层）

- **统一事实入口**：入站/出站共用 `Record()`，`event_id`（UUIDv7）为消息逻辑身份，
  SQLite UPSERT 幂等（重放恰好一条）；schema 迁移（`PRAGMA user_version` v1→v5）
  事务内执行，旧库升级不丢数据
- **Durable 消息队列 + spool 兜底**：内存队列满时落盘（append-only spool），
  SQLite 提交成功后才推进游标；重启重放 + 幂等写入，`queue_dropped_total` 恒为 0
- **有界热缓存**：per-chat ring + 全局预算 + 近似 LRU 淘汰，内存与群数/用户数解耦，
  消除旧版 `groupBuf/userBuf/botBuf` 随 320 群线性增长的问题
- **统一查询 API**：`QueryChat` / `QueryRange` / `QueryByEventID`（方向 / 已撤回 /
  pending / 附件过滤选项），隐藏热缓存与 SQLite 边界，旧 API 保留为薄封装
- **出站记录**：`RecordingSender` 包装全部平台 Sender + `OnOutbound` 观察者双路径，
  `send_status` 状态机（pending → sent / failed / unknown），重启 reconcile 遗留 pending
- **编辑 / 撤回墓碑**：`is_edited` / `is_recalled` 记录；编辑历史默认关闭
  （`record.edit_history: false`，仅存最新内容）
- **单机部署**：热缓存 / durable 队列 / spool 均为进程内状态，SQLite 单写者，
  不支持多实例共享同一数据库文件；横向扩展请按实例独立部署（各自独立数据库）

### 🖼️ 附件生命周期（best-effort 层）

- 附件元数据始终落库（`message_attachments`），二进制按内容哈希（sha256）去重存于
  独立目录（默认 `data/attachments`），URL 过期不影响元数据
- 状态机：`pending → downloading → ready`；5xx/超时走 `pending_retry` 指数退避，
  4xx/无来源降级 `pending_lazy`（懒加载 / 空闲回填再试），404/410 标记 `expired`
- 懒加载 `Fetch()` + 空闲回填（按 `url_expires_at` 升序优先救快过期 URL）、
  按 host 限速、单文件与磁盘预算分级响应
- 引用计数 GC：消息删除只删引用，二进制在 `reference_count == 0` 且宽限期（默认 7d）
  过后回收；GC 在 `BEGIN IMMEDIATE` 写锁事务内核对并删除；下载完成与出站附件写入
  采用两阶段提交（临时文件 + 写锁事务内 rename 与标记 ready 原子），与 GC 删除
  在同一把写锁下串行化——任何 ready 引用必有对应二进制，无「文件可见后、
  引用就绪前」的悬空窗口（含共享内容去重复用旧孤儿文件的场景）

### 📊 统计插件拆分（builtin/statistics）

- 派生数据独立插件：`word_stats` / `daily_message_stats` / `user_message_stats` /
  `chat_message_stats`，存于独立 SQLite（`data/db/statistics.db`）
- 依赖方向 `statistics → messagelog`：订阅 `TopicMessageRecorded` 事件（flush 提交
  成功后广播）做增量聚合；事件丢失不影响事实层，`Rebuild()` 经 `ScanAfter` 全量重建
- 查询 API：`WordFreq` / `DailyStats` / `UserStats` / `ChatStats`；词频统计职责
  从 messagelog 移出（messagelog 不再 import statistics）

### 🧪 可靠性（灾难测试）

- spool crash recovery：kill -9 后未 ack 记录重启重放恰好一次（0 丢失 0 重复）
- SQLite commit race：8 生产者 × 500 条并发记录恰好一次落库
- 附件 GC race：并发真实下载流 + GC 竞争下所有 ready 引用二进制均存在（含
  共享内容去重、引用删除后立即回收等边界），`-race` 下稳定通过
- Stop 排空超时可配置（`Options.StopDrainTimeout`，默认 10s）：race 检测/慢盘下
  排空不误报丢失，超时记录留在 spool 由重启重放兜底
- send unknown：发送超时崩溃后重启，遗留 pending 标记 unknown（不伪造 sent/failed）

### ⚡ 性能（同机同参，AMD Ryzen 7 5800H / Windows / Go 1.27）

**重构前后对比（320 群场景）**

| 基准 | 重构前基线（同机） | v1.47.0 | 说明 |
|------|-------------|---------|------|
| `HotCacheQueryGroup` | 2498 ns/op，21.8 KB，1 alloc | ≈6.5 µs/op，50.9 KB，5 alloc | event_id 去重 + 统一缓存；AI 上下文读取路径 |
| `SQLiteQueryRecent` | 188 µs/op | ≈150–180 µs/op | 满足微秒级目标 |
| `SQLiteWriteBatch` | 208 ms/批（≈4.8k msg/s） | ≈210 ms/批（≈4.8k msg/s） | 原始 insert 吞吐持平（磁盘状态波动 ±15%）；收益在 durable 队列与幂等重放 |
| `ConcurrentRecordAsync` | 194 ns/op* | ≈0.98 µs/op* | UUIDv7 逻辑身份 + durable 队列 + 有界缓存；热路径非瓶颈 |

> *`ConcurrentRecordAsync` 基准已修正：合成事件此前未设置群 ID，热缓存写入被短路，
> 旧数值（194 ns/op）不含缓存写入，不可直接对比；修正后（含真实缓存写入）约 0.98 µs/op。
> 热路径变慢来自设计取舍：UUIDv7 全局唯一可排序事件 ID、durable 队列与全局预算热缓存；
> 实际吞吐远高于落盘需求（SQLite 单写者约 4.7k msg/s，热路径仍有百万级余量）。

**规模压测（生产缓存预算 per-chat 200 / 全局 50000，全群活跃最坏情形）**

| 基准 | 320 群 | 1k 群 | 3k 群 | 10k 群 | 结论 |
|------|--------|-------|-------|--------|------|
| `HotCache_Scale` | 6.5 µs/op | 6.3 µs/op | 6.1 µs/op | 6.2 µs/op | 查询 O(1) 定位 + O(n) ring 扫描，不随群数增长 |
| `RecordAsync_Scale` | 1.06 µs/op | 1.52 µs/op | 2.30 µs/op | 4.55 µs/op | 预算淘汰成本；修复前 10k 群 33 µs/op |

> 压测暴露并修复全局预算淘汰的 O(群数) 全表扫描（近似 LRU 逐批找最旧会话）：
> 10k 群时 `RecordAsync` 从 33 µs/op 降至 4.6 µs/op（淘汰改为写序链表 O(1) 定位）。
> 剩余退化来自预算压力下的 ring 重建抖动（10k 群全活跃、每群仅约 5 个缓存槽的
> 最坏情形）；真实部署以空闲群为主，写序 LRU 优先回收闲置会话，代价更低。

## v1.46.0 (2026-08-23)

### 🧰 AI 管理子命令补齐（/ai memory / todo / plan）

- **`/ai memory`**：查看我的长期记忆（群聊同时显示本群记忆）；`remove <序号|文本>` 删除单条/按内容删除（可加 `group` 作用域），`clear` 清空我的记忆、`clear group` 清空本群公共记忆（需群管理员/群主）；补充 `memoryStore.Clear` / `RemoveWhere`
- **`/ai todo`**：会话待办清单的直接管理入口（list / add / done / remove / clear [done|all]），与 `todo_*` 工具共用同一存储
- **`/ai plan`**：查看当前任务计划进度（status）与取消（cancel），与 `create_plan`/`update_plan_step` 共用会话计划；补充 `Session.cancelPlan`
- 命令定义、`/ai tools` 帮助与 `docs/06-plugins/AI_PLUGIN.md` 同步更新

### 🧪 测试稳定性修复

- `TestProcessWithToolsParallelTools`（synctest）：加入"双方就绪"屏障，两个工具进入执行体后再放行，`maxConcurrent ≥ 2` 不再依赖 goroutine 调度时序——修复 `-race -shuffle` 下偶发观测到并发度为 1 的问题
- `TestMemoryRemoveByIndex`：改为自洽断言（删除前快照的第 2 条即被删条目），不再假设列表顺序——修复 Windows 上 `time.Now()` 同 tick 时间戳相同导致的顺序抖动

## v1.45.0 (2026-08-23)

### 📚 本地文档知识库检索（knowledgebase 插件）

- **新插件 `builtin/knowledgebase`**：以本地 Markdown 文档目录为数据源建立可检索知识库（**默认关闭，opt-in**——由部署者配置 `enabled=true` + `source_dir` 指向自己的内容，框架不预置任何文档）；`Setup` 后台增量构建（按文件 hash 只重建变更），启动不阻塞
- **AI 工具**（`kb_search` / `kb_stats`，实现 `ai.ToolProvider` 自动注册）：LLM 按需调用，返回来源路径/标题/相关度与内容片段；embedding 可用时全量余弦精排（含同源同标题近似去重），不可用时自动降级关键词重叠；工具描述可通过 `tool_description` 自定义（数据源非项目文档时不会被写死的"项目文档"误导 LLM）
- **索引持久化**：分块向量（float32）与源文件 hash 存 SQLite（`data/db/knowledgebase.db`，GORM + glebarez/sqlite），重启复用不重嵌
- **管理命令**（`/kb rebuild` / `/kb status`）：仅 superadmin 可执行，重建异步进行、`kb_stats`/`/kb status` 可见进度与最近构建时间
- **回复格式**：新增 `markdown` 配置（默认 `true`），`/kb` 子命令回复按配置走 `MarkdownMessage`（平台不支持自动降级纯文本），与 AI 插件子命令一致，不再以纯文本发送字面 `**`/反引号
- **复用 ai 包嵌入基建**：导出 `ai.NewOpenAIEmbedder` / `ai.CosineSimilarity`（`builtin/ai/embedding.go`），知识库与工具选择/记忆/RAG 共用同一套熔断器 + 维度校验客户端
- **配置**：`plugins.knowledgebase`（`source_dir` / `exclude_dirs` / `db_path` / `embedding_base_url` / `embedding_model` / `chunk_size` / `chunk_overlap` / `max_results`），`config.example.yaml` 与 `config.yaml` 已同步

### 🍳 插件 Cookbook（docs/07-cookbook）

- 新增 `COOKBOOK.md`：「问题 → 最小可运行示例」速查，首批 3 篇——定时任务插件（scheduler）、简单 AI Tool（ToolProvider）、消息去重（middleware/dedup）；挂载到 `mkdocs.yml` 与 `docs/README.md`

### 🎨 AI 子命令回复 Markdown 化

- 新增 `replyFormatted`（`builtin/ai/context.go`）：status/stats/trace/tools/help/skill/group/remind/approval 等 36 处子命令回复由纯文本改为按 `markdown` 配置走 `MarkdownMessage`（平台不支持自动降级纯文本），支持 MD 的平台不再显示字面 `**`/反引号
- 修复 summary 纯文本兜底残留的 `**对话总结**` 标记；修复 `builtin/ai/memorytool.go` 的 ineffassign（CI lint）

## v1.44.0 (2026-08-23)

### 🧰 AI 工具缺口补齐（定时提醒 / 长期记忆 / 待办清单）

- **定时提醒工具**（`set_reminder` / `list_reminders` / `cancel_reminder`，`builtin/ai/remindtool.go`）：AI 可在对话中主动设置、查询、取消提醒，与 `/ai remind` 共用同一 `reminderManager` 与到期推送链路；时长解析复用（30秒/5分钟/1小时/2天、30s/5m/1h/2d）
- **长期记忆工具**（`memory_add` / `memory_query` / `memory_forget`，`builtin/ai/memorytool.go`）：仅 `memory_enabled` 开启时注册（未开启不让模型看到）；主动写入/检索/删除事实，支持 `user` / `group` 作用域，写入复用去重合并与上限淘汰；`memoryStore` 新增 `Remove`（精确匹配并持久化）
- **待办清单工具**（`todo_add` / `todo_list` / `todo_done` / `todo_remove`，`builtin/ai/todotool.go`）：会话级待办，进程内存储（与定时提醒一致，重启后失效）
- **提醒跨会话 ID 冲突修复**（`builtin/ai/remind.go`）：`reminderManager` 存储键改为 `chatID\x00ID`，两个会话的同名 `R1` 不再互相覆盖；`remove` 改为按会话定位
- **工具上下文注入**（`builtin/ai/toolctx.go`）：`executeTool` 向工具注入发送者/会话/平台发送器/插件实例，提醒/记忆/待办工具不接触事件上下文，保持与 `send_message` 一致的安全边界

### 🛡 结构性加固

- **管理类工具挂 RBAC 权限**：`acl_check_user`/`acl_stats`→`acl.view`，`antispam_*`→`antispam.view`，`audit_log_*`→`audit.view`，`stats_*`→`stats.view`，`keyword_check`→`keyword.check`；admin（通配 `*:*`）放行，普通用户拒绝
- **按角色注入工具**（`builtin/ai/process.go`）：工具池在注入前按调用者权限过滤（声明 `Permissions` 且无权的工具不进模型视野）；`/ai tools` 列表同步过滤；执行路径的权限校验保留为纵深防御
- **AI 插件接线 permission 插件**（`builtin/ai/plugin.go`）：Setup 解析权限插件，`hasToolPermission` 优先走插件、回退上下文权限管理器（测试场景）；顺带修复 `send_to` 在生产环境的权限校验——此前上下文权限管理器从未被注入导致恒 fail-closed
- **自动发现命令工具去重**（`builtin/ai/discovery.go` + `cmd/bot/discovery.go`）：已实现 `ToolProvider`/`SkillProvider` 的插件，其命令不再自动包装为粗糙命令工具（避免与结构化工具双份占用选择名额）；`tool_allowlist` 显式列出的命令仍保留（用户显式意图优先）；发现顺序调整为"先显式工具/技能、后命令"

### 🧪 测试

- 新增：提醒工具 设置/查询/取消/跨会话隔离、记忆工具 添加/检索/删除/作用域/未启用、待办管理器与工具全流程、权限过滤三态（普通用户/admin/上下文回退/fail-closed）、`DiscoverCommands` 排除与 allowlist 覆盖

## v1.43.0 (2026-08-23)

### 🖼 多模态图片处理（先图后字 / 追问细节 / 数量上限）

- **纯附件消息入口放行**（`builtin/ai/handler.go`）：`handleAI` 不再丢弃"无文本但有附件"的消息（OneBot/Satori 纯图片消息 Content 为空会被拦截，QQ 为 `[图片]` 占位符），无文本附件消息直接进入对话流程，跳过子命令/FSM 路径
- **群聊"先发图再发字"合并窗口**（`image_merge_window`，默认 30s）：群聊中未 @/未引用的纯图片消息不再立即回复，仅记录为 pending（表情包防误触发）；窗口内文字消息到达时把图片与文字合并为**一条**多模态 user 消息（图片在前、文字在后），模型强关联"图+文"；窗口超时无文字则静默丢弃，不产生任何回复。`@机器人`/引用图片/私聊仍立即处理（明确意图）
- **历史图片保留窗口**（`image_context_turns` 默认 5 + `image_context_window` 默认 10 分钟）：`prepareRequestMessages` 从"仅保留当前轮附件"改为"最近 N 条 user 消息且时间窗内的图片随请求发送"，支持"分析图片 → 回复 → 继续追问细节"的多轮看图对话；更早/更老的图片降级为文本占位。`maxTurns=0` 恢复旧行为
- **单条消息图片数上限**（`max_images_per_message` 默认 4）：超限（含合并窗口累加后）拒绝本次请求并提示"请重新编辑后再发送"，不调用 LLM、不写入会话历史
- **单次请求图片总数上限**（`max_images_per_request` 默认 8）：跨轮累计超限时从最近开始保留，提示一次"本次对话图片较多，已保留最近 N 张"后继续处理（按 session 去重，不刷屏）
- **查询文本提取**：`getLastUserMessage` 支持从多模态消息的 text part 提取文本，工具选择/RAG/记忆查询不再拿到空串或 `[图片]` 占位符
- **排查加固**：pending 合并窗口只持有前 `max_images_per_message` 张图片二进制、超出部分仅计数（群里连发表情包不再内存无界）；纯图片消息附件下载失败时同样静默消费（不再用 `[图片]` 占位内容回复）；图片丢弃通知仅针对预算超限（时间/条数过期属正常衰减不打扰）；历史占位文案改为中性的"未随本次请求发送"
- **单元测试**：新增 `prepareRequestMessages` 保留/条数/时间窗/预算 4 组测试、pending 合并窗口 4 组测试、`hasSubstantiveText`/`mergePendingImageParts`/`countImageParts`/`getLastUserMessage` 与 `maybeRecordPendingImage` 入口条件测试；默认配置断言补充

## v1.42.1 (2026-08-23)

### 🛡 Embedding 数值防御

- **向量校验**（`builtin/ai/embedding.go`）：新增 `validateVector`，在 provider 边界拒绝空向量、维度不一致与 NaN/±Inf，防止异常数值穿透 `cosineSimilarity` 产生 `score=NaN` 的诡异排序；垃圾响应计入熔断（连错 3 次自动冷却）
- **维度漂移检测**：`openAIEmbedder` 记录已确认向量维度，服务端中途切换模型导致维度变化时明确报错并降级，不再静默复用旧向量
- **可测试性**：新增 `newOpenAIEmbedderWithClient`，支持注入短超时 HTTP 客户端

### 🧪 检索契约测试

- **env-gated 回归测试**（`builtin/ai/contract_test.go` + `testdata/retrieval_cases.json`）：设置 `REMILIA_EMBED_TEST_URL` 后自动跑固定数据集（22 工具 / 24 查询 / 20 RAG 消息 / 4 记忆事实），输出工具选择权重扫描（Top1 / Recall@k / MRR）、RAG 预筛保留率与语义兜底找回率、记忆关键词 vs embedding 命中；断言 embedding 不劣于纯关键词；未设置环境变量时自动跳过，不影响 CI

### 🧪 异常与并发测试矩阵

- 新增 9 个测试：`TestValidateVector`、invalid JSON、空向量、批内维度不一致、跨调用维度漂移、timeout、connection refused、服务恢复（探活→熔断解除）、100 并发失败请求（无 retry storm、全部快速失败）


## v1.42.0 (2026-08-23)

### 🧯 Embedding 语义检索可靠性

- **熔断器**（`builtin/ai/embedding.go`）：`openAIEmbedder` 新增轻量熔断器——连续 3 次失败进入 30s 冷却，冷却期内直接降级纯关键词（不再每条消息空转失败请求），到期放行一次探活、成功即恢复；上下文主动取消不计入失败。工具选择 / RAG / 记忆三个路径共享同一实例，服务故障时自动兜底不阻塞主流程
- **缓存键绑定模型**（`textVectorCache`）：向量缓存键改为 `model\x00text`，切换 embedding 模型 / 维度后不再复用旧向量，消除长度不符时 `cosineSimilarity` 静默归零的隐患
- **单元测试**：新增 `TestEmbeddingBreaker`（熔断状态机）与 `TestOpenAIEmbedderBreakerCooldown`（熔断后不再向服务发起无意义请求）

### 📊 语义检索可观测性

- **工具选择**（`builtin/ai/select.go`）：`scoreTool` 拆出 `scoreToolParts`（关键词分 / 余弦 / 总分），每轮输出 Top-5 排名日志（`[AI] ToolSelect`），便于核对 embedding 权重与失败降级的影响
- **记忆检索**（`builtin/ai/memory.go`）：`Retrieve` 输出检索概况与 `semantic_only` 计数（仅靠 embedding 语义信号入选的事实数），量化"embedding 创造候选"的实际价值
- **RAG 预筛监控**（`builtin/ai/rag.go`）：每轮输出 `keyword_hits / candidates / fallback`（语义兜底标记）与最终注入 Top-3 分数，便于统计预筛漏检率与精排效果
- 以上均为 Debug 级日志，不增加 Info 级噪声

### 📝 配置文档

- `config.example.yaml`：澄清 `context_rag_messages` 数值开关语义（0=关闭；>0 同时作为注入上限，实际注入条数 = min(与 `context_rag_inject_max`)）


## v1.41.3 (2026-08-21)

### 🧹 移除废弃 API

- **`errutil.PluginError` / `NewPluginError`**（`errutil/errors.go`）：废弃的插件错误类型与构造函数移除，统一使用 `plugin.PluginError`（更丰富的诊断上下文）；同步删除对应单元测试
- **`errutil` 废弃哨兵**：`ErrPassiveReplyExpired` / `ErrPassiveReplyLimitReached`（2026-08 起废弃，QQ 被动回复限制改由服务端校验）无任何引用，移除
- **`plugin.SetupContext.ExportAs`**：公开导出方法取消导出为内部 `exportAs`——框架自动导出（Setup 返回 API 对象）与 `ExportIface` 仍复用其逻辑，插件作者无需再手动调用
- **`testbot.UseEngineManager`**：`TestBot` 与 `Bot` 两个版本均为零调用的 no-op（per-channel 阻塞已由 `Matcher.BlockForChannel` 替代），移除
- **`core/engine/runtime.go`**：纯占位文件（内容已移至 component.go / services.go），删除

### 🔧 顺带修复

- **staticcheck 2026.2 SA1019 误报解除**：v1.41.2 为压制"`ExportAs` 的 `Deprecated` 注释被错挂到 `NewGroupMiddlewareResetter`"加入的 `//lint:ignore SA1019`，随 `ExportAs` 的 `Deprecated` 标记移除而不再需要，已一并删除

## v1.41.2 (2026-08-21)

### 🖼 引用消息图片跨平台统一

- **归一化引用附件**（`platform/quote.go`、`platform/message.go`）：新增共享助手 `QuoteAttachments` / `QuotedImage` / `PickQuotedImage`，统一从 reply 段 `Extra[SegmentExtraQuoteAtts]`（`[]Attachment`，平台归一化结构）提取被引用图片；QQ 兼容兜底 `raw_quote` / `parallel_message` 原始 JSON。AI 插件与 sauce 插件原各自实现的提取逻辑收敛至此
- **AI 视觉注入被引用图片**（`builtin/ai`）：用户"回复一张图片并 @ 机器人"而本条消息无自带附件时（如 QQ 富媒体引用），从引用段提取被引用图片作为视觉输入（`vision_enabled` 且经内容嗅探校验）；本条消息自带图片时不重复注入
- **Discord**（`platform/discord`）：reply payload 内嵌的 `referenced_message` 归一化填充引用附件；缺失时先命中本地状态缓存（`State.MaxMessageCount=100`），再受并发上限（4）约束执行 REST 回查（`ChannelMessage`），超时静默跳过，避免已删除/无权限引用的无谓 404 调用与 goroutine 堆积
- **OneBot**（`platform/onebot`）：`get_msg` 回查改在分发侧 goroutine 执行（WS / 反向 WS 读循环内同步调用会与 `routeResponse` 互相等待的死锁修复），HTTP 适配器同步调用；锚定首个 reply 段填充、超时收紧至 1s
- **Telegram**（`platform/telegram`）：轮询适配器 `resolveAttachmentURLs` 收集引用附件指针一并换链，同一 `FileID` 只 `getFile` 一次（去重）；sauce 插件同步受益

### 🛡 SSRF 防护收敛到共享包

- 新增 `infra/netguard`：`AllowURL` / `IsPublicHost` / `IsPublicIP` / `DialContext` / `RedirectPolicy`，覆盖 URL 合法性（仅 https + 公网目标）、DNS 重绑定窗口（连接前二次校验）与重定向逐跳校验
- AI 附件下载（`builtin/ai`）、sauce 下载客户端（`cmd/bot/plugins/sauce`）、websearch 抓页（`cmd/bot/plugins/websearch`）删除各自重复的 `isAllowedDownloadURL` / `isPublicIP` / `isPublicHost` 实现，统一委托 `netguard`；websearch 保留包级 `ssrfPolicy` 便于测试替换

### 🧹 平台附件 Kind 标注与 CI 恢复

- 各平台附件（Discord / Telegram 等）补全 `AttachmentKind`（image/audio/video/file）标注，AI 插件媒体判定改为 Kind 优先、MimeType 兜底；`config.example.yaml` 与 `builtin/ai/config.go` 补充 DeepSeek 视觉模型（`deepseek-v4-flash-vision-exp`）说明
- **CI 恢复 staticcheck**：staticcheck 2026.2 已官方支持 Go 1.27，恢复 `.github/workflows/ci.yml` 独立 staticcheck job 与 `.golangci.yml` 的 staticcheck/unused；因 2026.2 将 `ExportAs` 的 `Deprecated` 注释错挂到 `NewGroupMiddlewareResetter`（SA1019 误报），在 `builtin/pluginctrl` 调用点加 `//lint:ignore SA1019` 定向压制（待上游修复后移除）

## v1.41.1 (2026-08-20)

### 🐛 修复：时序敏感的 flaky 测试与 Prometheus 重复注册

- **SlowHandler 阈值边界竞态**（`middleware/telemetry`）：`duration` 计时起点晚于注入 deadline 的基准，恰好消耗完整预算的 handler 会被测出略小于阈值而漏报慢日志/告警。修复：`start` 提前到 `WithTimeout` 之前采集，判定由 `>` 改为 `>=`；测试迁移至 `testing/synctest`，虚拟时钟下确定性验证
- **AI 并行工具执行测试**（`builtin/ai`）：`TestProcessWithToolsParallelTools` 迁移至 `synctest`，并发度断言不再依赖真实调度时序
- **Prometheus 指标幂等注册**（`middleware/telemetry`、`middleware/sender`）：`PrometheusMetrics` 与 `sender.Metrics` 由 `promauto` 全局注册改为 `MustRegisterOrGet` 幂等注册，重复调用（插件重载、`go test -count>1`）不再因重复注册 panic
- **测试隔离**（`core/context`、`core/engine`、`infra/metrics`）：冷却测试改用每轮唯一 key（`cooldownStore` 为全局 LRU）、nil 注册表测试改用每轮唯一 namespace（默认注册表全局共享），消除跨轮残留导致的偶发失败

## v1.41.0 (2026-08-20)

### 🚀 Go 1.27：泛型方法与 JSON v2 落地

**工具链升级**
- 框架与 `cmd/bot` 升级至 Go 1.27（`go.mod` / `go.work` / CI 工作流 / Dockerfile / README 版本声明同步）
- 泛型方法（Go 1.27 新特性）在框架内全面落地，包级泛型函数迁移为方法化 API

**泛型方法（框架内 API 方法化）**
- `core/context.Extensions`：`ExtGet/ExtSet/ExtGetOrInit` 包级函数 → `GetTyped[T]/SetTyped[T]/GetOrInitTyped[T]` 方法
- `plugin.(*SetupContext)`：`Service[T]/TryService[T]/ExportIface[T](ctx, ...)` → `ctx.Service[T](...)/ctx.TryService[T]/ctx.ExportIface[T]`
- `plugin.(*Container)`：`GetService[T]/MustGetService[T]/ListServices[T]` 方法化
- `core/context.(*Context)`：平台 API 句柄获取新增泛型方法 `GetPlatformAPIAs[T]()`
- `helper`：新增 `Seq[T]` 链式操作（`Filter/Map/Reduce/Find/Each/Sort/Contains`）与 `Fn[T]` 函数组合（`Pipe/Compose`），`From/FnOf` 构造
- `infra/option`：`Option[T]` 方法化（`Apply/ApplyAll/Compose/Chain/Conditional/When/Unless/Map`），保留 `With/WithDefault/NoOp/ApplyNew` 工厂
- 破坏性变更：以上均为框架内 API 调整，内置插件与 `cmd/bot` 调用点已同步迁移（无外部插件作者）

**JSON：encoding/json/v2 与 jsontext**
- `builtin/internal/jsonfile` 迁移至 `encoding/json/v2`，启用 `MatchCaseInsensitiveNames` 与 `Deterministic` 确定性输出
- `api` SSE 日志流改用 `jsontext.Encoder` + `jsonv2.MarshalEncode` 流式编码，省去中间 `[]byte` 缓冲
- `api/logwriter` zerolog 行解析改为 `jsonv2.Unmarshal` 结构化解析：字段顺序无关、字符串转义（如 `\n`）正确处理，并新增单测
- 说明：`infra/httpclient` 保持 `encoding/json`（v1 包自 Go 1.27 起由 v2 引擎驱动）；v2 的 `omitempty` 不省略数字 `0`/`false`，暂不迁移含数字/布尔 omitempty 与 `any` 字段的场景

**已知问题**
- CI 的 staticcheck（golangci-lint 内置与独立 job）暂不支持 Go 1.27：`honnef.co/go/tools` 尚未跟进（export data version 4、nilness 分析 panic）。已临时降级为仅 errcheck + ineffassign，待上游支持后恢复

## v1.40.3 (2026-08-18)

### 🐛 AI 插件：孤儿 tool 消息导致 LLM API 400（修复）

- **根因**: OpenAI/Anthropic 硬性要求 `tool` 消息必须紧邻其前的 `assistant(tool_calls)` 消息，否则 400 `Messages with role 'tool' must be a response to a preceding message with 'tool_calls'`。上下文裁剪（`trimMessages` 只保留末尾 N 条）可能把 `assistant(tool_calls)` 裁掉而残留其后的 `tool` 消息；上一版 `repairToolCallSequence` 只补缺失的 tool 响应、不删多余的孤儿 tool 消息，请求依旧被 400 拒绝，AI 插件表现为不可用
- **修复**: `repairToolCallSequence` 双向自愈——缺失的 tool 响应补占位消息、孤儿 tool 消息直接丢弃；`trimMessages` 裁剪起点跳过残留的 tool 消息，不再制造孤儿；后台总结（`doSummary`）发送前同样先修复序列
- **测试**: `repairToolCallSequence` 孤儿丢弃 2 项（跟随待补清单 / 前置孤儿）+ `trimMessages` 裁剪边界不落在 tool 消息上

### 🎨 Dashboard：图标系统、分组导航与数据视图重构

- 新增统一 SVG 图标系统（`Icons.tsx`），导航从字符图标升级为图标化侧边栏，并按「运营 / 引擎 / 管理」三组分栏
- 概览与各视图数据展示增强：插件/平台角标实时统计（插件数、平台在线数、插件错误标记），移动端侧边栏适配
- 全量重绘各视图（插件、平台、命令、匹配器、状态机、调度器、审计日志、权限、配置、日志）与全局样式（`style.css`）

### 🖥 Desktop：统一图标系统与共享设计令牌

- 桌面端（Tauri）接入与 Dashboard 同源的图标系统与设计令牌（颜色/圆角/阴影等 CSS 变量）
- 标题栏与启动页 UI 重构，AboutDialog / Settings 视觉风格统一

### 🎯 API：匹配器分组 / FSM 会话 / 调度任务只读快照

- `GET /api/v1/engine/matchers/groups`：返回匹配器分组列表（名称、匹配器数、启用状态）
- `GET /api/v1/fsm/sessions`：从空列表升级为真实会话快照（会话 ID、FSM 名、当前状态、创建/更新时间、过期时间）
- `GET /api/v1/scheduler/jobs`：补充任务列表（ID、名称、cron/ticker 调度方式）
- `GET /api/v1/scheduler/history`：执行历史改为结构化记录（job_id、job_name、start_at、duration、success、error）
- `docs/02-user-guides/API_SERVER.md` 同步更新端点说明与 curl 示例

### 🛠 Bot：启动与中间件编排模块化（重构）

- `cmd/bot` 拆分为 bootstrap / 路由 / 生命周期 / 服务装配等聚焦模块，依赖装配共享、资源清理确定性
- 新增可热重载的中间件编排（`middleware.go`）：自适应限流、Recover、消息去重、背压、指标/链路遥测、慢请求告警，开关与参数均支持配置热更新
- 平台工厂集中管理（`platforms.go`）：未配置平台时回退 Terminal 适配器，支持配置驱动的适配器热切换
- 健康检查、pprof、管理 API 与优雅关停的装配统一；`cmd/bot/config.default.yaml` 补充完整注释与默认值

### 📝 Logger：补齐 Trace/Panic API，默认级别回退 info

- 链式与包级 logger 补齐 `Trace`/`Tracef`/`Panic`/`Panicf`（panic 带调用位置信息）
- 日志级别未配置（空字符串）时默认回退 `info`，避免 `ParseLevel("")` 返回 NoLevel 导致全部日志被关闭
- 包级 `Error`/`Fatal`/`Panic` 日志保留真实调用方归属（`//go:noinline` 稳定栈帧）
- 刷新 `infra/logger/TESTING.md` 测试与使用文档

## v1.40.2 (2026-08-14)

### 🐛 QQ 平台：OpenAPI 错误响应被静默吞掉（修复）

- **根因**: `infra/httpclient.DoJSON` 不检查 HTTP 状态码，QQ 的错误响应（4xx/5xx + 错误码体）被当作成功解析——消息发送类接口拿到空 `MessageID` + `nil` 错误，表现为"handler 执行成功但消息未发出"且日志无任何报错
- **修复**: `platform/qq/openapi` 的 `Post`/`Put`/`Patch`/`Get`/`Delete` 统一走 `doAndCheck`——检查 HTTP 状态码与响应体 `code`/`err_code` 字段，错误以结构化错误返回
- **补充**: `core/context` 的 `submitReply` 对发送失败记录 WARN（chat_id + 消息预览），所有 `ctx.Reply` 出站失败不再静默
- **测试**: 新增错误体（4xx）、2xx 内嵌 `code`、2xx 内嵌 `err_code` 三类用例

### ✨ QQ 平台：入群欢迎消息不再依赖群"允许主动在群聊内发言"开关

- `GROUP_MEMBER_ADD` 事件实测支持 `event_id` 被动回复（官方文档的支持清单未列出），欢迎消息以被动回复发送，无需开启群主动消息权限
- `GROUP_MEMBER_REMOVE` 实测**不支持** `event_id` 被动回复（错误码 40034027），告别消息只能以主动消息发送，仍依赖群开关——设置告别消息时 QQ 平台附加提醒

### 🐛 QQ 平台：群成员进出事件字段解析错误（修复）

- `GROUP_MEMBER_ADD`/`GROUP_MEMBER_REMOVE` 事件体的成员字段为 `member_openid`（非 `op_member_openid`），原解析导致进出成员 ID 为空（`{user}` 占位符渲染为空）
- 两个事件的解析合并为 `populateGroupMemberEvent`，token 差异由事件类型决定

### 🐛 welcome 插件：群配置遮蔽全局配置（修复）

- **根因**: 群内执行任意 `set`/`off`（如 `/farewell set`）会新建群配置条目，而生效配置"存在条目即整体使用"——半空的群配置意外屏蔽全局欢迎/告别
- **修复**: 改为**按字段回退**——`GroupConfig` 新增 `WelcomeSet`/`FarewellSet` 显式配置标记，群内未显式配置的字段继续回退到全局；`load()` 对旧数据（无标记）做字段推断兼容
- **测试**: 新增 4 项——只配告别不影响全局欢迎、只配欢迎不影响全局告别、群级关闭优先、群级配置优先

## v1.40.1 (2026-08-12)

### 💬 AI 插件：长任务进度汇报引导（send_message 主动使用）

- **背景**: 实测"搜索一下最近关于显卡方面的消息"这类单查询任务不会调用 send_message 分步汇报——工具虽恒被选中（general 必保集），但框架提示词无任何引导、工具描述为被动许可（"用于多步骤任务"），模型默认跳过
- **修复**: 双管齐下（措辞均限定"多轮任务"防小任务刷屏）——
  - `DefaultFrameworkPrompt` 新增"进度汇报"节：需要多轮工具调用的任务每完成一步先用 send_message 报告进度（"正在搜索…""第 1 步完成"），再继续下一步；单轮即可完成的任务不要调用
  - `send_message` 工具描述改为祈使句："每完成一步先调用本工具报告进度…；单轮即可完成的任务不要调用"
- **测试**: 新增守卫用例，断言两处引导文本同时存在（防止后续重构删掉任一侧）

### 🐛 AI 插件：send_message / send_to 消息格式跟随 markdown 配置（修复）

- **根因**: 发送工具组装消息时一律走纯文本 `Text` 字段，仅显式 `format: "markdown"` 才填 `Markdown`——与 AI 最终回复的行为（`markdown` 配置默认 true 即 Markdown 渲染）不一致，中间进度消息即使包含 Markdown 也按纯文本发送
- **修复**: `buildOutboundMessage` 默认跟随插件 `markdown` 配置（与最终回复一致，平台不支持时由 Sender 自动降级纯文本），`format` 参数仅作显式覆盖（text / markdown）
- **测试**: 更新 6 项——默认跟随（true→Markdown / false→纯文本）、双向显式覆盖、图片/@提及、空消息与超长校验

### 🐛 AI 插件：多轮工具任务被全局 30s 超时整段切断（修复）

- **根因**: `cmd/bot` 全局 `middleware.Timeout(30s)`（setup.go）给事件上下文注入单次 deadline，AI 多轮工具循环（每轮 LLM 调用 + 工具执行）共享该 deadline——第一轮 LLM 与工具执行耗掉部分预算后，第二轮请求在 30s 整被切断（`context deadline exceeded` → 用户看到"请求超时"）。插件的 `api_timeout`（默认 60s）因继承更短 deadline 永远到不了
- **修复**: `processWithTools` 入口以插件独立预算替换事件上下文 deadline——`context.WithoutCancel` 剥离全局中间件注入的 deadline（保留 values/tracing），再套 `turn_timeout`（默认 0 = 自动推导 `api_timeout × max(2, min(max_depth, 5))`，如默认配置 60s×5=5 分钟）；退出时恢复原上下文
- **配置**: 新增 `turn_timeout`（见 `config.example.yaml`），显式设置可精确控制单次 AI 处理总预算
- **测试**: 新增 3 个用例——默认推导/封顶/回退/显式优先、deadline 替换与恢复、多轮循环在事件 deadline 已过期时仍完整跑完（复现生产场景）

### 🐛 AI 插件：工具调用序列损坏导致 LLM API 400（修复）

- **根因**: OpenAI/Anthropic 硬性要求 `assistant(tool_calls)` 后必须紧跟每个 `tool_call_id` 的 tool 消息，缺失即 400 `insufficient tool messages following tool_calls message`。三条损坏路径：① 中断抢占跳过的工具调用不入历史；② `replanMsg`（user 角色）插在 assistant(tool_calls) 与 tool 消息之间；③ 进程异常退出/持久化损坏导致历史残缺
- **修复**: ① 跳过的工具调用补占位 tool 消息（"对话被新消息打断"）；② 重规划指令挪到全部工具结果之后追加；③ 新增 `repairToolCallSequence`——每轮发请求前扫描历史，缺失的 `tool_call_id` 自动补占位 tool 消息，**已损坏的持久化会话自愈**，无需手动 `/ai reset`
- **测试**: 新增 7 个用例——修复函数表驱动 6 项（完整序列不变/缺失中间/末尾全缺/孤儿消息/多轮隔离/无工具调用）+ 中断跳过补位集成用例

## v1.40.0 (2026-08-12)

### 💬 AI 插件：消息发送工具（send_message / send_to）

为 AI 补齐消息发送能力，覆盖两种场景：多步骤任务中向用户展示**中间进度**，以及**跨会话推送**（提醒某人、给某群发通知）。

- **`send_message`**（当前会话，无需审批）: 向当前会话发送中间进度消息——文本/Markdown/图片/@提及（`format`/`image_url`/`mention_ids` 可选参数），支持现有 `OutboundMessage` 全消息类型，经 messagelog 记录（群聊窗口可见）
- **`send_to`**（跨会话推送，强制审批）: 向指定用户/群推送消息——`AlwaysRequireApproval` 保证 **`tool_approval=off` 模式下也强制审批**，审批之上叠加 **`ai.message.send` RBAC 权限**（权限不足直接拒绝、不发起审批）
- **目标自动解析（零配置）**，按优先级：
  1. 内置别名：`本群/这个群/当前群`（→ 当前群）、`我/我自己`（→ 调用者）、`对方/本会话`（私聊 → 会话对方）
  2. **当前会话近期发言者昵称**（messagelog，全平台可用）：精确 → 大小写不敏感，按用户去重
  3. **已加入群群名**（平台实现 `GroupInfoProvider` 时，如 QQ 官方不支持则自动跳过）
  4. **原始 ID 兜底**：仅接受 ASCII 标识符（`[A-Za-z0-9_-]`），避免中文昵称被静默当作 ID；`is_group` 参数指定类型
- **同名歧义**: 匹配到多个用户时返回候选 ID 列表错误（如「张三」匹配到多个近期发言者（u1、u2）），模型读到后改用原始 ID 重试
- **审批前预解析**: `send_to` 的审批消息展示**解析后的目标**（如 `target=张三（u1）`），批准者明确知道消息将发送给谁；目标无法解析时模型可在批准前获知并调整
- **能力注入模型**: `Tool.Execute` 签名不变——发送能力经 context 注入（`WithToolSender`/`ToolSenderFromContext`，复用 `WithCallerInfo` 模式）；**`SendTo` 仅在本次调用通过审批门后注入**（`sendToAllowed`），嵌套 Skill 调用继承同一 context，无法绕过审批；`ResolveTarget` 为只读操作不受门控
- **防滥用**: `max_sends_per_round` 配置（默认 5，<=0=不限）——一次对话处理内发送总次数上限，原子计数，并行工具执行下同样生效
- **实现**: 新增 `sendtool.go`（loopToolSender + 工具定义 + 目标解析）、`ToolSender`/`ChatTarget` 类型与 `Tool.AlwaysRequireApproval` 字段；审批流优化——权限校验前移至审批之前（避免"先批准后告知无权"）
- **测试**: 新增 15 个用例——目标解析表驱动（内置别名/群成员昵称/私聊对方昵称/大小写不敏感/歧义候选/群名匹配/原始 ID/无效目标）、发送路径（NotifyUser/NotifyGroup/普通 Send 回退/未授权拒绝/预算上限）、审批链路（off 模式强制审批、无权限不发起审批、审批消息显示解析后目标）

## v1.39.0 (2026-08-11)

### 🎯 AI 插件：工具选择器（本地检索 Top-K，替代 LLM 单分类路由）

- **背景**: 工具已 60+（显式注册约 45 个 + 自动发现命令），旧的"LLM 单分类路由"（toolThreshold=20 触发）有四个缺陷——每轮多一次路由 LLM 调用、单分类无法覆盖跨域任务、缓存 TTL 内换话题仍复用旧分类、路由行为不可测试
- **`selectToolsForTurn` 纯本地打分选择**: 按最后一条用户消息分词（英文单词 + CJK 二元组 + 孤立汉字，零分词库依赖）对全部工具打分——
  - 关键词命中: 工具名完整出现权重最高 > 工具名 token > 描述/分类 token
  - 会话热用 +1.5: 本会话已调用过的工具加权，多轮任务工具不抖动
  - 必保集: 通用工具（Categories 空或含 general，即 9 个 `xxx_query` 兜底工具天然常驻）+ 会话已用工具恒被选中
  - 跨域自动覆盖: Top-K 从不同域各取高分者，单分类限制消除
- **token 预算**: `tool_budget`（默认 8000）按 schema 估算逐条累加封顶，防止工具描述撑爆上下文
- **会话级选择缓存**: TTL 10 分钟 **且** 关键词 Jaccard ≥ 0.5 才复用（修复旧路由"TTL 内换话题误复用"缺陷）；命中则跳过打分与 embedding 调用
- **确定性**: 同分按工具名升序，选择结果不依赖 map 迭代随机序；最终按原始注册序返回（利于 prompt 缓存）

### 🔮 AI 插件：语义检索加权（embedding）

- **`embedding_base_url` 配置**（OpenAI 兼容 /embeddings 端点）: 启用后工具选择叠加余弦相似度（权重 2.0）——未配置或请求失败自动降级纯关键词，不影响对话主流程
- **工具向量惰性缓存**: 工具文本（名+描述+分类）只嵌入一次；查询向量每轮一次（命中会话缓存则零调用）
- **Anthropic 无 embedding API**: 文档注明可配第三方兼容服务或本地 Ollama（OpenAI 兼容协议）

### 🔁 AI 插件：工具失败重试预算 + 反思引导（Self-reflection）

- **`tool_retry_limit` 配置**（默认 2）: 同一工具连续失败的允许次数——失败结果照常回填 LLM（模型天然可重试），连续失败达到 limit+1 次时**优雅中止本轮**，回复说明"已停止尝试 + 最后错误"，替代原先撞 `max_depth` 的裸错误
- **显式反思轮**: 同一工具第 2 次连续失败起，追加一条"反思指令"用户消息（要求模型分析失败原因：参数/结果格式/工具选择，并采用不同策略；无法解决则直接告知用户），强制造型思维再行动，避免模型反复执行相同的失败操作
- **按工具独立计数**: 各工具连续失败计数互不影响；某工具执行成功后计数清零——单次失败不注入反思、不中止（回归测试覆盖）
- **审批拒绝不计入失败**: 用户拒绝执行的工具调用跳过计数（`approval` 分支在失败统计之前 continue）
- **实现**: 计数存于 Session（`toolFailures`，不持久化），逻辑集中在 `processWithTools` 工具循环 + 新增 `retry.go`（错误识别/反思消息/中止消息），无新依赖
- **测试**: 新增 8 个用例——错误识别（含审批拒绝不算失败）、反思/中止消息内容、重试上限默认值、会话计数与重置、连续失败 3 次中止（含反思注入校验）、失败-反思-成功完整链路、单次失败不反思不中止

### 🧠 AI 插件：长期事实记忆（自动抽取，无新增命令）

- **`memory_enabled` 配置**（默认 false，隐私考虑）: 开启后每轮对话回复完成后**异步调用一次 LLM 自动提取**稳定长期事实（偏好/习惯/约定），按作用域持久化——零新增命令，用户无需任何操作
- **两级作用域**: `user:<id>`（跨群用户事实）+ `group:<id>`（群内公共事实，私聊强制归入用户作用域）；存储于独立 LevelDB `data/ai_memory`（与群策略 `data/ai` 分开，避免 LevelDB 锁冲突）
- **自动抽取链路**: 对话结束后取最近一轮 用户消息+助手回复 → 非流式 LLM 调用（30s 超时，插件生命周期 context，不依赖事件 context）→ 鲁棒解析 JSON 数组（容忍前后缀文本/坏 JSON/空数组）→ 写入存储；失败静默降级不影响对话
- **节流**: `memory_min_interval`（默认 10 分钟）同一作用域两次抽取最小间隔，防止高频对话 LLM 调用成本失控
- **去重合并**: 精确相等 / 二元组 Jaccard ≥ 0.6 / **字符集包含度 ≥ 0.75**（短中文句的补充信号，实测"喜欢喝咖啡"vs"爱喝咖啡"0.86 合并、vs"喜欢玩原神"0.43 不合并）——合并保留原文本、次数 +1
- **上限淘汰**: `memory_max_facts`（默认 50/作用域）超出按出现次数最少、最旧优先淘汰
- **检索注入**: `buildSystemPrompt` 新增"长期记忆"节——按用户最近消息关键词对事实打分（复用工具选择分词器，出现次数弱加成），取 Top-N（`memory_inject_max` 默认 8）注入，附"冲突以用户当前说法为准"提示；无关事实不注入
- **测试**: 新增 14 个用例——存取/精确合并/相似合并（含正反例）/淘汰/检索排序/持久化重开/节流/解析鲁棒性/最近一轮提取/抽取入库（群+用户）/私聊作用域回退/禁用不 panic/注入检索

### 📋 AI 插件：任务规划层（Plan 工具）

- **`create_plan` / `update_plan_step` 内置工具**（general 类别，恒被选中）: 模型按需调用——复杂任务（≥3 步）先创建计划再逐步执行；简单任务不建计划零开销
- **计划状态注入**: 存在进行中的计划时，每轮 LLM 调用前把"当前计划+进度"作为 system 消息注入（插在主系统提示后）——模型有状态可依，不再靠隐式记忆推进多步任务，中途失焦/重复工具调用大幅减少
- **用户可见**: 创建计划时同步把计划文本发送到聊天（含 ✅ 完成/失败状态标注），后续步骤更新静默不打扰
- **步骤状态机**: `pending → in_progress → done/failed`，支持备注（执行结果/失败原因）；全部步骤 done/failed 后计划结束、停止注入
- **约束**: `plan_max_steps`（默认 8）防滥用——超限报错提示模型合并步骤；步骤数 < 2 拒绝；非法状态/未知 step_id/无计划时更新均返回可读错误
- **上下文传递**: `WithPlanSession` 把会话注入工具 context（复用 WithCallerInfo 模式），内置工具 Execute 内读写计划；计划存于 Session（`json:"-"`，不持久化）
- **框架提示词**: `DefaultFrameworkPrompt` 新增"任务规划"节（复杂任务先建计划、逐步更新、完成后总结）
- **测试**: 新增 7 个用例——计划格式化/完成判定/会话存取（快照隔离+完成停止注入）/建计划（正常+步骤不足+超限）/更新步骤（全分支+完成闭环）/计划注入请求消息/完整链路（建计划→逐步更新→总结，4 轮 LLM 调用）

### ⚖️ AI 插件：回答质量校验（LLM-as-judge）

- **`verify_enabled` 配置**（默认 false）: 最终回答发送给用户前，先经一次非流式评审 LLM 调用检查——是否直接完整回答了用户问题、是否捏造无工具结果支撑的事实、是否清晰；不通过则**注入修正指令**（附评审原因）重新生成
- **重试语义**: `verify_max_retries`（默认 1）——每次生成（含修正稿）都先评审；通过即返回；达到上限仍不通过则返回最后一份回答，不无限重试
- **评审输出鲁棒解析**: JSON `{"verdict":"pass|fail","reason":...}` 优先（容忍前后缀文本）；无 JSON 按关键词兜底（fail 关键词先于 pass 检查，规避"不通过"含"通过"子串的误判）；无法判定默认通过（校验失败不阻塞对话）
- **降级安全**: 校验器自身调用出错（超时/API 故障）时跳过校验直接返回原回答，绝不让评审故障卡住对话
- **评审输入**: 固定使用用户原始问题（重试后会话最后一条 user 消息是修正指令，已提前缓存），修正稿以同一问题为基准评审
- **接入点**: `handleAIChat` 改调 `generateVerified`（生成 → 评审 → 重试循环），未开启校验时与旧路径零差异（零评审调用，测试覆盖）
- **测试**: 新增 7 个用例——解析（JSON/前后缀/纯文本/子串规避/无法判定）、评审调用与错误传播、修正指令内容、通过零重试、失败-修正-通过链路（校验 2 次）、达上限返回最后回答（3 次生成）、未开启零调用

### 🔎 AI 插件：记忆检索语义化（embedding 复用）

- **`toolVectorCache` 重构为通用 `textVectorCache`**: 向量缓存键从"工具名"改为"文本内容"——工具描述与记忆事实共用同一缓存实例，相同文本只嵌入一次（实测：记忆事实文本与工具嵌入文本相同时，事实批量嵌入零调用）
- **记忆检索叠加语义余弦**: `memoryStore.Retrieve` 注入共享 embedder 后，打分 = 关键词重叠 + 出现次数弱加成 + 余弦相似度 ×2.0——无关键词重叠但语义相近的事实也能命中（"今天想喝点东西"→"用户喜欢喝咖啡"）
- **信号门槛修正**: 计数加成不再单独构成入选理由——基础信号（关键词重叠 或 语义余弦）必须 > 0，防止零重叠噪声事实入选；未配置/嵌入失败时维持纯关键词行为（回归测试覆盖）
- **惰性嵌入 + 10s 超时**: 事实向量缺失才嵌入（缓存文本级复用）；检索在主对话路径上，嵌入失败立即降级纯关键词，不拖慢 system prompt 构建
- **零新配置**: 复用 `embedding_base_url` 一套配置；未配置 embedding 时记忆功能行为与旧版完全一致
- **测试**: 新增 3 个用例——语义命中（含嵌入调用计数/事实缓存复用）、嵌入失败降级纯关键词、与工具共享缓存零重复嵌入；全量测试与 `-race` 通过

### 📚 AI 插件：消息级 RAG（历史消息语义检索）

- **`context_rag_messages` 配置**（默认 0 = 关闭）: 开启后按用户消息在 messagelog 历史（默认最近 7 天）中检索相关消息注入系统提示——补上"上周讨论的方案""上次谁说的"这类**时间线/细节查询**（最近窗口只覆盖 10 条、事实记忆只存稳定事实，两边都覆盖不到）
- **两阶段检索**: ① 本地关键词预筛（复用工具选择分词器，零成本）→ ② 对候选集做 embedding 语义精排（复用共享 `textVectorCache`）——**无关键词命中即返回，日常消息零 embedding 调用**；语义仅靠 embedding 召回的能力由事实记忆承担（其检索自带语义加权）
- **候选筛选**: `context_rag_days`（7 天）/`context_rag_candidates`（500 条）——复用 messagelog 现成 `QueryGroupFromDB`/`QueryUserFromDB`（时间窗 + 仅入站 + 限额），**messagelog 零改动**；群聊仅检索当前群、私聊仅当前用户（不跨群，隐私边界）
- **关键词门槛**: 最小重叠 2 个二元组（`ragKeywordMinScore`），过滤"什么/怎么"等高频二元组单独命中造成的弱噪声
- **与最近窗口去重**: `context_group_messages` 窗口内（含 ring 热缓存）已有的事件按 EventID 跳过，不重复注入；窗口外更早的历史才是 RAG 的增量价值
- **注入格式**: `===== 相关历史消息 =====`（时间戳+昵称: 内容，单条 200 字截断），附"注意消息时效性"提示；`context_rag_inject_max`（默认 3）上限
- **会话级缓存**: TTL + 查询关键词 Jaccard 复用（含空结果缓存），连续消息零重复检索；embedding 失败自动降级纯关键词
- **测试**: 新增 8 个用例——关键词预筛（含无关过滤）/关闭零开销/无命中空结果/最近窗口去重（窗口内跳过、更早命中保留）/embedding 精排翻转顺序/会话缓存命中零嵌入/嵌入失败降级/注入条数上限

### 🛡️ AI 插件：三项加固（工具权限强制校验 / 计划持久化 / 调用链追踪）

- **工具级权限强制校验**: `Tool` 新增 `Permissions []string`（如 `"bilibili.manage"`）——显式注册工具在 `executeTool` 调用前**强制校验**调用者 RBAC 权限（任一命中即放行；权限管理器缺失时拒绝，安全默认），不再依赖插件自觉实现校验；支持 `resource.action`/`resource:action`/`resource` 三种格式（与框架命令权限同语义）；权限不足返回可读错误、不执行
- **计划跨重启持久化**: `sessionRecord` 新增 `Plan` 列（AutoMigrate 自动加列）——`toRecord`/`toSession` 序列化/还原进行中的任务计划，重启后 `create_plan` 建立的计划与步骤进度继续生效（`planText` 注入链路不变）
- **调用链可观测性**: 每次工具调用记录 `ToolTraceEntry`（时间/工具名/参数摘要 80 字/耗时/错误摘要 120 字，会话内保留最近 50 条）；新增 `/ai trace` 子命令查看（✅/❌ 标记 + 耗时 + 参数 + 错误）——调试 agent 行为不再只靠日志；`/ai status`/`/ai stats` 之外第三个诊断入口
- **实现**: 权限校验在 `execute.go`（`hasToolPermission`/`parseToolPermission`）；计划持久化在 `session.go`/`storage.go`；追踪在 `session.go`（`appendToolTrace`/`ToolTrace`）+ `process.go`（`recordToolTrace`，工具执行前后计时）
- **测试**: 新增 7 个用例——权限解析三格式、无管理器/未授权/错权限拒绝、精确授权/任一命中/无声明放行、计划持久化往返（含步骤状态）、追踪上限淘汰、成功+失败追踪记录（错误细节/耗时/参数摘要）、`/ai trace` 空与有记录路径

### 🤖 AI 插件：后台任务执行（计划自动推进）

- **`plan_auto_continue` 配置**（默认 false）: 开启后创建计划即可放手——机器人按 `plan_auto_interval`（默认 15s）**自动继续执行未完成步骤并主动汇报结果**，无需用户逐条消息推动（"帮我整理一下这周的通知，整理完发我"这类任务可一次完成）
- **安全约束**: 用户发新消息立即重置推进预算（用户永远优先）；用户对话进行中跳过本轮不抢话（`TryLockTurn`）；`plan_auto_rounds`（默认 3）限制单计划自动推进轮次；**无进度自动停止**——连续两轮计划状态无变化即停，防止模型空转刷屏
- **与计划持久化衔接**: 计划本就跨重启持久化（见上文"三项加固"），后台任务在机器人重启后仍可继续

### 🎛️ AI 插件：上下文预算编排（`context_window`）

- **`context_window` 配置**（默认 0 = 不限）: 按模型上下文窗口控制系统提示注入总量——此前群聊窗口/长期记忆/相关历史/运行时上下文各自按上限注入，小上下文模型（本地 8-16K）可能被撑爆；现在核心指令优先保障，其余内容按优先级（运行时上下文 → 群聊窗口 → 长期记忆 → 相关历史）自动缩减，装不下则丢弃

### 🧮 AI 插件：多模型分工与并行工具执行

- **`verify_model` / `extract_model` 配置**（默认空 = 跟随主模型）: 回答校验、记忆抽取可指定独立的轻量模型——主对话用强模型、辅助任务用便宜模型，成本按任务分层
- **`tool_parallel` 配置**（默认 4）: 模型一次请求多个工具时**并发执行**（结果按原始顺序回填）——"同时查天气和查 B 站直播"这类多查询回合的延迟从逐个执行收敛到最慢一个；真实命令路径自动串行化保证安全；并发度 1 退化为原行为

### ⏭️ AI 插件：对话抢占（用户可打断）

- 用户发新消息时自动**请求中断进行中的回合**——长任务/慢工具不再阻塞后续对话，进行中的回合在轮次与工具之间尽快收尾，未开始的轮次/工具直接跳过；新消息随后立即处理（用户侧永远优先）

### 📋 AI 插件：计划执行约束（顺序强制 + 失败重规划）

- **顺序强制**: `update_plan_step` 拒绝跳步——前序步骤未完成（终态）时不能推进后续步骤，模型必须按计划顺序执行
- **失败自动重规划**: 某步骤执行失败后自动追加重规划指令，要求模型调整剩余计划（跳过/替换失败步骤）或明确告知用户无法完成——不再依赖模型自觉决定下一步

### 🔎 AI 插件：记忆检索增强

- **RAG 语义兜底**: 历史消息关键词零命中且 embedding 可用时，自动对最近候选做语义检索——"上次说的那个方案"这类**记不清原话**的查询也能命中（仅零命中才产生 embedding 调用）
- **事实合并更严谨**: 相似事实合并新增长度比例约束（短/长 ≥ 0.5），防止仅共享片段的长短句被错误合并

### 🧪 测试

- 新增 15 个用例——并行执行（并发度实测 + 顺序回填）、中断抢占（轮次前零 LLM 调用 + 信号生命周期）、顺序强制（跳步拒绝/失败后推进）、重规划闭环与去重、多模型分工、预算编排（极小预算只保核心/大预算全节纳入）、后台推进完整链路与无进度停止、RAG 语义兜底、合并长度约束；全量测试与 `-race` 通过

### 🌐 新插件：websearch — 通用网页搜索与网页抓取

- **填补实时信息空白**: 模型知识有截止日期，"今天的热点新闻""某产品最新版本"这类问题此前无工具可用——AI 现在可自动调用 `web_search(query, max_results?)` / `fetch_url(url)` 工具；用户也可直接 `/search <关键词>` / `/fetch <URL>`
- **双搜索引擎**:
  - **SearXNG**（默认）: 自建实例免费无 key；**支持公共实例**——JSON 输出（`format=json`）多被公共实例禁用，插件自动回退 HTML 输出并解析结果块（`<article class="result">`），两种部署开箱即用
  - **Serper**（Google 搜索 API）: `serper_api_key` 配置后使用，含 answerBox 直接答案置顶
- **fetch_url 安全设计**（只读请求，无权限要求）:
  - **SSRF 防护**: 仅 https 公网地址（禁内网/保留地址），重定向逐跳复检
  - 响应大小上限（2MB）+ 正文截断（4000 字）+ 超时
- **正文提取**: `x/net/html` 解析（跳过 script/nav/footer/header 等非正文节点），标题 + 段落合并，畸形 HTML 降级去标签提取
- **基建复用**: 代理配置与 pic/sauce 同语义（共享 Transport）；工具注册为 general 类别恒被选中；AI 工具经 `ListTools` 自动发现
- **测试**: 13 个用例——SearXNG 解析/条数上限/错误状态/**JSON→HTML 自动回退**/HTML 结果块解析（含空链接丢弃与条数上限）、Serper key 校验/请求头与体/answerBox 置顶、正文提取（含导航跳过）、SSRF 四场景（http/内网/私网/重定向内网）、大小与字数截断、降级提取、结果格式化、AI 工具执行与 http 拒绝

### 🗑️ 移除

- 删除分类路由全部代码: `getOrRouteCategory`/`routeToolCategory`/`routeSystemPrompt`/`collectToolCategories`/`filterToolsByCategory`/`toolHasCategory`/`buildCategorySelectTool`/`toolThreshold`/`routeCacheTTL` 及 `Session` 的 `routeCategory` 缓存字段、`select_toolset` 工具常量
- 每次对话少一次路由 LLM 调用（工具选择变为本地计算）

### 🧪 测试

- 新增 `select_test.go`（分词/重叠/Jaccard/预算/必保集/跨域/缓存命中/话题漂移失效/embedding 降级）与 `embedding_test.go`（余弦/OpenAI 端点 mock/惰性缓存/错误状态）；`process_test.go` 新增"工具选择子集"集成用例；删除 9 个旧路由测试用例
- `go vet ./...` 与 `cmd/bot` 独立 module 双平台编译通过；`-race` 通过

### 📝 配置

- `config.example.yaml`: `plugins.ai` 新增 `tool_select_max`/`tool_budget`/`embedding_base_url`/`embedding_api_key`/`embedding_model`/`tool_retry_limit`/`memory_enabled`/`memory_min_interval`/`memory_max_facts`/`memory_inject_max`/`plan_max_steps`/`verify_enabled`/`verify_max_retries`/`context_rag_messages`/`context_rag_days`/`context_rag_candidates`/`context_rag_inject_max`/`context_window`/`verify_model`/`extract_model`/`tool_parallel`/`plan_auto_continue`/`plan_auto_interval`/`plan_auto_rounds` 配置说明；新增 `plugins.websearch` 节（engine/searxng_url/serper_api_key/proxy/timeout/max_results/max_fetch_bytes/max_fetch_runes）

### 🧹 golangci-lint 清理（存量问题）

- 修复 5 处存量 lint 问题：minecraft MOTD 渲染无效赋值（`fontPath`）、pic 标签拼接循环改 `append` 展开（S1011）、sauce 测试 nil context 改 `context.TODO()`（SA1012）、bilibili 未使用类型 `watchState`、updater 未使用方法 `stateStore.save`——均为无行为变化的安全清理，`golangci-lint run ./...` 两模块 0 issues

## v1.38.0 (2026-08-11)

### 🤖 QQ 平台：官方 OpenAPI 全面同步（2026-08 更新）

- **接口域名统一**: `OpenAPIURL` 从 `api.sgroup.qq.com` 改为 `api.bot.qq.com`（官方 20260810 变更记录要求）
- **群聊管理接口（12 个）**: 新增 `GroupManager` 子接口——获取群基本信息、获取机器人群内状态、入群申请列表拉取（cursor/limit 分页）、入群申请审批（approve/decline）、查询群禁言状态、设置群成员禁言，以及入群自动审批策略全量管理（列表/创建/修改/删除/执行/白名单号码）
- **事件补充**: 新增 `GROUP_JOIN_REQUEST`（用户申请加群，含邀请审批 inviteID 编码进 ChatInfo.Tokens）；`MESSAGE_AUDIT_PASS/REJECT`（修正旧 `MESSAGE_AUDIT` 事件名）；`PUBLIC_MESSAGE_DELETE`（公域频道消息删除）；`DIRECT_MESSAGE_DELETE`；论坛事件 8 个（`FORUM_THREAD/POST/REPLY_*`、`FORUM_PUBLISH_AUDIT_RESULT`）；音频事件 4 个（`AUDIO_START/FINISH/ON_MIC/OFF_MIC`）；音视频/直播子频道成员进出事件 2 个
- **机器人接口**: 新增 `BotManager.GenerateURLLink`（生成机器人分享链接，callback_data 透传）
- **消息 DTO**: `Markdown` 新增 `force_verify_image_resource`（图片转存失败即中断发送）；`MessageAudited` 补全 `audit_time`/`seq_in_channel` 字段
- **平台可选接口落地**: `qqSender` 实现 `GroupManager.BanMember`（群禁言）、`InvitationHandler`（入群申请审批）、`GroupInfoProvider.GetGroupInfo`（群信息查询）——群聊管理能力可经框架统一入口使用

### 🧠 AI 插件：QQ Agent 能力对齐（官方 OpenClaw 插件）

- **语音转写（STT）**: 平台附带的官方 ASR 文本（QQ `asr_refer_text`）自动注入对话为 `[语音转写] xxx`——任何模型都能理解语音，无需下载音频/依赖多模态音频能力（无 ASR 时回退原音频直传）
- **打字指示器（TypingIndicator）**: `qqSender` 实现 `platform.TypingNotifier`（C2C 用 `input_notify` msg_type=6），修复 `Capabilities.TypingIndicator: true` 声明与实现不一致；AI 在 LLM 处理前调用 `ctx.TrySendTyping()` 给用户即时反馈（平台不支持自动降级）
- **大文件分片上传**: `sendAttachment` 对 >5MB 的本地附件自动走官方四步分片流程（`upload_prepare` → 分片 PUT → `upload_part_finish` → 合并），对齐官方 100MB 大文件能力（此前分片接口仅存在于 openapi 层、发送链路未接线）
- **群聊自主发言（`group_autonomous`）**: 新配置，默认 false；开启后不 @ 机器人也响应群内非命令消息（等价 OpenClaw `requireMention=false`，需平台授予群全量消息权限），命令消息仍排除避免与命令 handler 竞态
- **对话式定时提醒（`/ai remind`）**: `/ai remind <时长> <内容>` / `remind list` / `remind cancel`；时长支持 `30秒/5分钟/1小时/2天` 与 `30s/5m/1h/2d/纯数字`；到期经 `SessionNotifier`（QQ 已实现）主动推送；插件 Teardown 自动停止全部提醒

### 🔓 QQ 平台：移除客户端被动回复限制

- **根因**: 官方文档虽写"群聊 5 分钟/5 次、C2C 60 分钟/4 次"，但实测平台限制已放宽（agent 场景远超文档值）；官方 SDK（botgo）与 OpenClaw 插件均**不做客户端拦截**，限制完全由服务端校验（错误码 40034128"被动回复时间或次数超限"）
- **修复**: 移除 `checkReplyLimit` 发送前硬拦截（5 次/5 分钟）及 `maxPassiveReplies` 常量、`msgSeqEntry.count` 计数、死代码 `resolveMsgID`；保留 `msg_seq` 递增防重放（相同 `msg_id+msg_seq` 组合会被平台去重）；`passiveReplyTTL` 调整为 60 分钟（C2C 最长有效期）仅作 `sweepExpired` 内存清理基准，防止有效期内误清导致 seq 重置撞上平台去重；`errutil` 两个废弃错误标记 deprecated（保留定义兼容）
- **验证**: 新增同 msg_id 连续 20 次回复不拦截测试、sweep 回收后 seq 重置测试

### 📝 配置与测试

- `config.example.yaml`: `plugins.ai` 新增 `group_autonomous` 配置说明
- 新增测试: AI remind 时长/参数解析、fireReminder 群/私聊/容错、附件 ASR 优先注入、分片上传辅助函数（md5/PUT/截断）、`AttachmentTranscript` 全分支、`nextMsgSeq` 多回复/回收

### 🔐 AI 插件：命令执行审批（Command Execution Approval）

- **`tool_approval` 配置**（off 默认 / restricted / always）: 对齐官方 OpenClaw 插件的命令执行审批——
  - `restricted`: 仅审批标记 `RequiresApproval=true` 的工具（`Tool` 结构体新增字段，显式注册的敏感工具建议标记）
  - `always`: 审批所有工具调用
- **审批交互双通道**:
  - **按钮**: 平台支持回调按钮（CapButtons）时发送"✅ 允许 / ❌ 拒绝"按钮，经 `EventKindInteraction` 回调处理（ID 形如 `ai:approve:A1`）
  - **文本命令**: 任何平台可用 `/ai approve <ID>` / `/ai deny <ID>`（含"批准/拒绝/允许/驳回"自然语言），可靠兜底
- **安全约束**: 只有**发起该工具调用的用户**能审批（防他人代批）；审批等待超时（`approval_timeout`，默认 60s）按拒绝处理，不中断对话（拒绝时返回工具级结果）

### 📐 AI 插件：per-group 工具策略/提示词（Group Policy）

- **`/ai group` 管理命令**（群管理员权限；全局默认需 superadmin）:
  - `group status` — 查看本群生效配置
  - `group set prompt <text>` — 设置群提示词（覆盖全局 system_prompt）
  - `group set tools all|none|工具名,工具名` — 设置群工具白名单
  - `group set approval off|restricted|always` — 设置群审批模式（覆盖全局 tool_approval）
  - `group set mention on|off` — 设置群 @ 触发要求（on=必须 @，off=自主发言）
  - `group reset [字段|all]` / `group global status|reset` — 重置群/全局配置
- **存储**: LevelDB `data/ai` 持久化（仿 welcome 插件，`__global__` 全局回退链）
- **运行时生效**: 群提示词覆盖 `buildSystemPrompt`、群工具白名单过滤 `processWithTools`、群审批模式覆盖 `effectiveApprovalMode`、群 @ 触发要求门控 `handleAI` 与兜底 matcher（全局 GroupAutonomous 下按群过滤）
- **测试**: 新增 24+ 用例（审批 ID/文本解析、管理器生命周期、模式判定、审批全链路、超时拒绝；群策略回退/持久化/JSON/工具过滤/mention 门控/管理员权限）

## v1.37.2 (2026-08-08)

### 🐛 AI 插件：群聊消息窗口默认开启（修复 AI 无法读取群聊历史）

- **根因**: `context_group_messages`（把同群最近 N 条入站消息注入系统提示，让 AI 感知多人对话）默认值为 `0`（关闭）——未显式配置时 AI 永远看不到群聊历史，只会回答"只能看到当前这一条消息"。实测 QQ 官方平台群聊复现
- **修复**: 默认值 `0 → 10`——AI 默认即可读取同群最近 10 条入站消息（`昵称: 内容`，旧到新）；显式配置 `context_group_messages: N` 可调整条数，`0` 仍可关闭（显式配置行为与旧版完全一致）

### 🐛 messagelog：QueryGroupRecent SQLite 兜底（重启后群历史仍可读）

- **根因**: `QueryGroup` 只读内存 ring buffer——机器人重启后热缓存为空，重启前的消息只持久化在 SQLite、不会被加载回内存。实测：重启后 AI 只能读到重启后新产生的消息，重启前的群聊历史不可见（非时间范围限制）
- **修复**: 新增 `messagelog.QueryGroupRecent`——内存 ring 条数不足时自动以 SQLite 最近记录补齐（按 EventID 去重、排除出站消息、旧→新排序）；AI `buildGroupContext` 改用它，重启后仍能读到重启前的群聊历史
- **验证**: 新增 `QueryGroupRecent` DB 兜底/去重/顺序测试

### 🧠 AI 插件：群聊窗口包含机器人回复开关（context_group_include_bot）

- **`context_group_include_bot`**（默认 false）: 群聊消息窗口是否包含机器人的出站回复——AI 自己的回复与其他插件的回复均进入窗口（`messagelog.QueryGroupRecentWithBot`，入站/出站 ring 与 SQLite 合并、时间排序、去重）
- **身份标注与归属提示**: 出站消息以**机器人自身名称**（`ctx.GetBotName()`，未注入时兜底"机器人"）标注，且窗口顶部附加说明行"标注「名称」的消息由本机器人账号发出——AI 对话回复或插件命令输出，均为自己/本账号的发言"，消除 AI 把自身回复误认为其他账号发言的歧义
- **会话历史防重复**: AI 自己的回复已以 assistant 轮次存在于会话历史，开启开关后 `buildSystemPrompt` 收集会话内 AI 已回复的内容集合，`buildGroupContext` 按内容精确匹配跳过同一条回复——窗口与对话历史不会重复注入同一文本；其他插件的回复不进会话、不受影响
- **验证**: `QueryGroupRecentWithBot` 混合/排序/截断测试 + `buildGroupContext` 含机器人/名称标注/归属提示/去重测试

### 📝 配置

- **config.example.yaml**: `plugins.ai` 节补全全部 33 个配置项（提供商与模型/模型参数/触发方式/输出与多模态/工具白名单/技能系统/隐私控制/结构级上下文），逐项标注 `[R]` 标记、默认值与取值范围

## v1.37.1 (2026-08-07)

### 🐛 sauce 插件修复

- **`-engine` 参数失效修复**: 框架解析器只识别 `--engine`（双横线）与单字符短标志，单横线多字符 `-engine` 落入 Positional 被静默忽略（实际跑全部引擎）。改为手动从 Positional 解析（与 pic 的 `-site` 同策略），并支持 `-engine=value` 等号形式
- **`-e` 短标志**: `sauceDef` Flag 声明 shortName `e`，增强解析器原生识别 `-e iqdb`；配合手动解析，`-e` / `-engine` / `--engine` 三种形式均可指定引擎
- **检索超时隔离 handler 生命周期**: `runSearch` 的 reqCtx 改从 `context.Background()` 派生，仅受 `search_timeout` 控制——中间件注入的短 deadline 不再让 `waitIQDBOutcome` 在宽限期前被 `reqCtx.Done()` 提前触发，避免 `IQDB: context deadline exceeded` 混入主结果而非走排队补发
- **IQDB 错误提示友好化**: 请求阶段超时（连接/上传被卡，实测 iqdb.org 高峰期 POST 阶段即超时）提示"IQDB 无法访问（可能排队过长或网络异常）"；补发路径超时类错误提示"排队过久或暂时不可用"，不再透传裸 `context deadline exceeded`

### ♻️ go fix 现代化重构

- `cmd/bot` 全插件应用 `go fix`（range-over-int `SplitSeq`/`range`、`slices.Contains`、`max()` 等）与 `gofmt` 格式化：anime/css/fortune/genshin/iss/pic/rpg/starrail/sauce/updater/weather/setup.go 等 30 个文件

## v1.37.0 (2026-08-07)

### 🔎 sauce 插件 v2.1：多引擎重构 + 输入增强 + IQDB 排队处理

- **移除 ASCII2D 引擎**: 一直被 Cloudflare 拦截（实测 403 挑战页），彻底删除（含解析/测试文件与配置项）
- **新增 AnimeTrace 引擎**: 免费无 key 的动画/Galgame 角色识别（`POST api.animetrace.com/v1/search`），与 trace.moe 的逐帧找番互补；业务状态码映射可读错误（17701 过大 / 17702 繁忙 / 17704 维护等）
- **`-engine` 参数**: `/sauce -engine saucenao,tracemoe` 指定引擎集合（`all` = 全部，默认）；AI 工具保持默认全引擎
- **代理配置**: `plugins.sauce.proxy` 统一覆盖全部引擎与图片下载（共享 Transport，各引擎独立超时）
- **输入增强（三种方式）**:
  - 引用消息图片：reply 段 `Extra["raw_quote"]`/`parallel_message` 提取被引用图片（QQ 等平台）
  - 等待补图：`/sauce` 无图时注册一次性临时 Matcher 等待（`image_wait_timeout` 默认 60s），收到图片即检索、**非图片消息即取消**、超时提示取消
  - 原有"图片 + 标题附带命令"保持不变
- **IQDB 排队处理**（真实实测：高峰期队列 1300+，单次请求可达 60s+）:
  - `iqdb_timeout`（默认 45s）/ `iqdb_retries`（默认 1，排队/断流时重试拿新队列位置）
  - **流式快速失败**: 排队页头部即回传 `queue('N','0')` 标记，检测到长排队（位置 > 20）毫秒级中止，不再挂满超时
  - **中途断流可重试**: 读取错误包装为可重试错误（等价浏览器刷新重新提交表单，服务端队列任务不因连接断开取消）
  - **分批发送**: 其他引擎结果先回并提示"IQDB 排队中"（`iqdb_grace` 默认 10s 宽限期），IQDB 完成后补发一条（成功/失败/超时均覆盖）
- **配置整理**: getter 移入 `config.go`；`search_timeout`（默认 90s）控制检索总预算；`report_errors` 上报引擎失败

### 🖼️ pic 插件：随机图片年份过滤

- **`recent_days` 配置**（默认 730 天 ≈ 近两年，0 = 不过滤）: 随机图片默认取近两年内上传，避免总是抽到老图
- **`/pic -recent <N>` 参数**: 单次命令覆盖年份窗口（`0`/`all` = 不过滤）；AI 工具 `get_random_image` 同步支持 `recent` 参数
- **双协议实现**（官方文档核实 + 实测）:
  - konachan / yande.re（Moebooru）：服务端 `date:YYYY-MM-DD..` meta-tag 过滤（实测 2020/2024 窗口准确生效）
  - safebooru / gelbooru / rule34（Gelbooru 系）：官方 cheatsheet 无 date meta-tag，按 `change` 字段**客户端过滤**——随机池放大 3 倍 + 累积补充至凑够张数；站点不提供时间字段时自动降级不过滤（避免永久空结果）

### 📝 配置与文档

- `config.example.yaml`: sauce 节（proxy/iqdb_timeout/iqdb_retries/iqdb_grace/enable_animetrace/search_timeout/image_wait_timeout）与 pic 节（recent_days）新增配置及注释
- `docs/06-plugins/APP_PLUGINS.md`: sauce 三输入方式、`-engine` 参数、IQDB 排队提示；pic `-recent` 参数与时间过滤说明

## v1.36.0 (2026-08-06)

### 🖼️ bilibili 插件重构增强：WBI 签名修复 + 视频/番剧/开播订阅

- **WBI 签名两处致命 bug 修复**（实测复现）:
  - **混合密钥算法错误**: 旧实现 `sub_key[:4] + img_key[:4]` 已被 B 站废弃，`wbi/acc/info` 返回 `-403 访问权限不足`；改为现行算法——取 `img_key+sub_key` 拼接串按官方 `mixinKeyEncTab` 索引表取 32 位
  - **签名串尾随 `&`**: 参数拼接循环每个 key 后追加 `&`，签名串结尾多一个 `&` 导致 w_rid 无效；改为参数间以 `&` 连接（首项不带前缀）
  - 两处修复均用真实 SESSDATA 实测验证：`FetchUserInfo` 正常返回「陈哥1」粉丝 57 万
- **SESSDATA 编码修复**: 含逗号/星号等特殊字符的 SESSDATA 必须 URL 编码后发送（浏览器标准形式），否则被 -352 风控拦截；已编码值（含 `%`）不重复编码
- **直播字段解析修复**: `LiveInfo` JSON 字段名与真实 API（camelCase `liveStatus`/`online`/`roomStatus`）不匹配，导致直播状态、观看人数永远读不到、恒显示"未开播"
- **新增 `FetchLiveInfoByRoom`**: 按房间号查询（`get_info` 接口为 snake_case，独立解析结构），`/bili live room:<房间号>` 消除 UID/房间号歧义，纯数字输入自动回退
- **`/bili video <BV号>`**: 播放/弹幕/点赞/硬币/收藏/分享、时长、发布日、封面（`view` 接口）
- **`/bili videos <uid/用户名>`**: 接线原有 `FetchVideos`，修复 `wbi/arc/search` 带 Origin 头被 412 风控问题（该接口对 Origin 检查更严格，须移除）
- **`/bili bangumi <关键词>`**: 番剧/影视搜索，修正 `areas`（字符串）/`media_score`（对象）/`pubtime`（unix 时间戳）三处字段类型
- **开播订阅通知**: `/bili watch <uid>` / `unwatch` / `watch list`，持久化到 `data/bilibili/watch.json`，后台轮询（`watch_interval`，下限 30s）检测开播并主动推送群通知
  - **notifier 持久化**: 新增 `bilibili.WithPlatformRegistry` 注入 `platform.Registry`，Setup 阶段即注册推送能力——**重启后订阅通知自动恢复，无需任何命令触发**；未注入时回退事件上下文方式
- **代理支持**: `plugins.bilibili.proxy`（API + 封面图下载），海外/云服务器部署（数据中心 IP 风控严格）推荐配置
- **AI 工具**: 新增 `get_bilibili_video_info` / `get_bilibili_user_videos` / `search_bilibili_bangumi`，共 7 个工具
- **测试**: watchManager 增删/状态转换/持久化/notifier 4 项 + notifier 注册 3 项集成测试

### 🖼️ anime 插件：代理与 API 镜像支持

- **`plugins.anime.proxy`**: 配置代理（如 `http://127.0.0.1:7890`），空值沿用环境变量代理或直连；API 与封面图共享 transport
- **`plugins.anime.api_base`**: 可更换 Bangumi API 基础 URL 为镜像/代理地址
- **Cloudflare DNS 保留说明**: 自定义 Resolver 仅直连时生效，代理模式下域名解析由代理端完成（注释澄清）

### 📤 QQ 平台：SessionNotifier 主动推送支持

- `qqSender` 实现 `platform.SessionNotifier`（`NotifyUser`/`NotifyGroup`）——QQ 开放平台 API 本身支持主动消息，此前未实现该接口导致 bilibili 开播通知等主动推送在 QQ 平台不可用

### 🖼️ minecraft 插件：卡片渲染重设计 + 边界修复

- **卡片重设计**: MC 风格渐变背景；favicon 圆角缩略图 + 服务器地址头部；状态徽章行（● 在线/Java·Bedrock/延迟）；玩家进度条（<55% 绿、55-85% 金、>85% 红）收窄居中不再分割画面；版本/协议标签行；底部查询时间戳；MOTD 深色阴影提升可读性；离线卡片统一 600 宽同款渐变布局
- **MOTD 超长修复**: 图片宽度钳制到画布宽度，超长段按字符级二分截断（兼容 CJK），修复"首段超长整行空白 + 图片被撑宽"
- **玩家名截断**: 异常 API 数据（超 16 字符名）截断处理，防止 badge 过宽
- **压力验证**: 200+ 玩家、50 个 100 字符名、300 字符单段 MOTD 均正常渲染，宽度恒 600 不溢出

### 📝 配置

- `config.example.yaml`: 新增 anime（api_base/proxy）与 bilibili（sessdata/proxy/watch_interval）配置节及注释

## v1.35.0 (2026-08-06)

### 🎯 Event 接口收窄：Content/Attachments 移出接口，正文从段统一派生

- **Event 最小化**: `Event` 从「EventIdentity + EventBody + 4 方法」收窄为「EventIdentity + Segments/Sender/Chat/Timestamp」；`EventBody` 接口删除（0 外部引用）
- **帮助函数**: 新增 `platform.Content(e)`（段拼接 + 首尾空白裁剪）与 `platform.Attachments(e)`（段派生附件）——正文/附件只能从段派生，**平台实现不可能再与段不一致**（强制单一真相源）
- **TrimSpace 语义统一**: Content 统一裁剪首尾空白（QQ/Satori 既有行为，QQ 群消息 @ 占位符前有平台分隔空格）；onebot 等平台正文尾随空白同步收敛，跨平台行为一致
- **平台实现精简**: 删除 8 个事件类型共 16 个 Content/Attachments 方法（onebot/milky/qq/satori/discord/telegram/terminal/synthetic）
- **调用方迁移**: `ctx.GetMessageContent()` 热路径内部改调 `platform.Content`（103 处调用零改动）；ai/about/messagelog/helper/examples 同步
- **MentionsEvent 文档修正**: "不含机器人自身" → 包含被 @ 的机器人自身（IsSelf=true 标记）
- **破坏性变更**: Event 接口移除 Content()/Attachments() 方法

### 🐛 AI 回复上下文对 QQ 引用消息生效（段兜底）

- **根因**: QQ 引用消息（message_type=103）的回复标识是 `ref_msg_idx`（`REFIDX_`/`TMP_` 前缀，平台内部引用标识），与 messagelog 存储的事件 ID（`ROBOT1.0_...`）不对应——`include_reply_context` 在 QQ 上始终查不到被回复消息（其余平台回复 ID 均为真实消息 ID，正常命中）
- **修复**: `prependReplyContext` 在 messagelog 未命中时走段兜底——解析 reply 段 `Extra["parallel_message"]`（v1.34.0 起事件解析时保留的被引用消息并行视图，`msg_nodes[0].content` 含完整文本）注入被回复内容（发送者标注"对方"）；富媒体引用（占位文本 `"[图片] "`）净化后与空文本同样跳过
- **验证**: 新增 QQ 兜底路径与 `replyQuoteFromSegments`（文本/媒体/无 parallel_message/无 reply 段）测试

### 🐛 messagelog 回复 ID 记录改走段真相源

- `eventToEntry` 原先直接断言 `ReplyEvent` 接口取回复 ID——绕过段模型（回复单一真相源）；统一改调 `platform.GetReplyToID`（段优先、接口兜底），与 AI 回复上下文修复同类问题一并收敛

## v1.34.0 (2026-08-06)

### 🚀 统一消息段模型：`Segments()` 成为跨平台消息唯一真相源

- **新增 `platform.Segment` / `SegmentType`（12 种）**: `Event.Segments()` 保序输出原子消息段（text/at/mention_all/image/audio/video/file/face/reply/forward/button/unknown）；`Content()`/`Attachments()` 变为派生视图（`SegmentsContent`/`SegmentsAttachments`），调用方零改动
- **at 统一剥离**: `@机器人 /ping` 在全部平台 `Content()` 统一为 `/ping`——修复 onebot/satori/discord 现状把 `@id` 混入正文导致 `OnCommand` 不匹配的隐性问题（行为修正）；@ 保真由段承担（含分散 at 交错、相邻 at）
- **聚合视图**: `SegmentsMentions(segs, botID)` 保序去重、含 @ 机器人自身（IsSelf=true）；`Reply` 单一真相源：首个 `SegmentReply` 为 canonical，平台 `ReplyToID()` 委托段查找

### ✨ 六平台段映射（入站 + 出站对称）

- **入站**: onebot 22 种 CQ 段全映射、milky 13 种段保序输出、satori 元素树输出段（quote 前置）、telegram 按 UTF-16 实体切分文本/at 交错、qq `<@openid>` 占位符内联交错 + 引用消息解析、discord `<@id>` 占位符位置还原
- **出站**: `OutboundMessage.Segments` 段优先路径，六平台 Sender 按段保序发送（onebot CQ 链 / milky 消息段 / satori XML / telegram 文本+reply / qq 内联 AT 标签 / discord `<@id>` 内联），便捷字段路径保留为降级

### ✨ 跨平台转发辅助 `MessageToOutbound`

- 段 → 段直转保留交错位置；`WithTargetPlatform` 同平台透传（reply/face/forward/unknown 还原）、跨平台保守降级（reply/unknown 剥离、face 降 text、forward 摘要）；新增 `CapForward` 能力标志

### ♻️ milky ChatInfo.ID 语义对齐

- `ChatInfo.ID` 改为平台原生纯数字（`"group:123"` → `"123"`），场景由 `IsGroup`/`IsDM`（temp 置 IsDM）表达，原始 scene 保留在 `Tokens[milky_message_scene]`；`Delete` 双尝试（先群撤回、失败再私聊撤回）；`decodeChatID`/`parseUin` 保留旧格式缓存兼容

### 🐛 qq 富文本解析按真实报文校准（v1.33.1 实测）

- **引用消息（message_type=103）**: 引用目标 ID 实测在外层 `message_scene.ext` 的 `ref_msg_idx=`（REFIDX_/TMP_ 前缀）而非 msg_elements；`parallel_message.msg_nodes` 为被引用消息并行视图；C2C 引用消息补齐解析
- **表情内联标记**: `<faceType=1,faceId="9",ext="...">`（ext 为 base64 的 `{"text":"显示文本"}`）→ `SegmentFace`，不再泄漏进 Content
- **结构化卡片（message_type=3）**: `ark_data` → `SegmentUnknown` + 原始 JSON 保留（群/C2C）

### 🐛 OnMentionedBot 六平台统一生效

- onebot/milky/telegram/discord 事件解析注入机器人自身 ID（onebot 用事件 `self_id`，其余用适配器 BotID），`@机器人` 在全部平台可触发 `OnMentionedBot` / `OnMentionedBotOrNoMentions`（此前仅 qq/satori 有效）

## v1.33.1 (2026-08-04)

### 🐛 fortune：`/tarot` 处理中不可达代码修复（go vet 检出）

- **修复**: `handleTarot` 渲染卡片失败分支中 `return nil` 后的不可达 `continue`（`go vet` unreachable code 告警）
- **背景**: CI 新增 `cmd/bot` 独立 module 的 `go vet` 检查——该 module 此前从未被静态检查覆盖，此问题随之暴露；属静态检查级修复，运行时行为无变化
- **验证**: `cmd/bot` 全量 build/vet/test 通过（含 updater Windows 路径测试）

## v1.33.0 (2026-08-04)

### ✨ about：`/about` 展示增强（运行状态 + 系统资源）

- **新增「运行状态」小节**: 机器人名称（`ctx.GetBotName()`）、当前平台、注册命令数、Matcher 数（经 `Info.Coordinator()` 只读视图，`p.info` 为 nil 或 Coordinator 缺失时自动跳过，兼容测试/无管理上下文场景）
- **新增「系统信息」小节**: 操作系统/架构（`GOOS/GOARCH`）、CPU 核心数、Goroutine 数，以及两类内存指标：
  - **系统内存**: 宿主机当前占用 / 总量（含占用百分比），数据源 `gopsutil mem.VirtualMemory()`（`middleware/degradation` 同源依赖，无新增依赖）
  - **进程内存**: 改用 `runtime.MemStats.Sys`（进程从 OS 持有的总内存，含保留页），并补充占系统内存百分比——相较 `Alloc`（仅当前堆存活字节）更符合普通用户对"进程占用"的理解
- **字节格式化**: 新增 `formatBytes`（1024 进制自动选 B/KB/MB/GB），避免大内存显示为冗长的 MB 数值
- **容错**: 宿主内存获取失败（平台不支持/无权限）时系统内存显示占位符，进程内存仅显示数值不加百分比
- **版本**: about 插件 1.0.0 → 1.1.0，更新包注释与元数据 HelpText

## v1.32.4 (2026-08-04)

### 🐛 updater：更新后新进程启动撞 LevelDB 锁修复（等待完整终止 + 确定性释放数据文件）

- **根因（实测复现）**: 子进程的等待用 `GetExitCodeProcess` 轮询——进程退出代码一可见即返回，但内核此时可能还没关完父进程的文件句柄；子进程"等待 0s"就继续启动并打开共享 LevelDB（antispam/stats 等），报 `The process cannot access the file because it is being used by another process`。E2E 对照：子进程 0s 继续 → 父进程 3 秒后才退出 → DB 打开失败
- **等待完整终止**: `waitProcessExit` 改用 `WaitForSingleObject`（`SYNCHRONIZE` 权限）等待进程**完整终止**，不再轮询退出代码；原 500ms 宽限降级为异常退出（崩溃/未接 hook）时的兜底保险
- **确定性释放数据文件**: 新增 `updater.SetShutdownHook`，cmd/bot 注入 `pm.StopAll`——Windows 退出前先跑全部插件 Teardown（确定性关闭 LevelDB 句柄）再 `os.Exit(0)`，子进程打开数据文件零时序依赖（与 Unix SIGTERM 优雅关闭路径等价；Windows 无法自发 SIGTERM，故进程内直接调用）。不用 `bot.Shutdown()`：从更新 handler 内部触发会等 engine 30s 超时
- **等待诊断带时间戳**: 子进程"等待旧进程退出"日志现在带毫秒时间戳（`T=... 等待 528ms`），异常时一眼可查；`OpenProcess` 失败也记录原因
- **多实例体检**: 更新前检测同目录其他 remilia 实例并警告（多实例共用 data 目录同样会撞 LevelDB 锁）
- **验证**: 全量 E2E（mock GitHub + Windows）：子进程等待 ~0.5s，42 插件全部注册成功，重启总耗时 <1s；测试全绿，双平台编译通过

## v1.32.3 (2026-08-03)

### 🐛 updater：撤回"继承父进程控制台"方案（实测会杀死子进程），新增 `"file"` 模式

- **实测教训（win + pwsh）**: v1.32.2 默认的"把父进程 stdout/stderr 句柄传给子进程"方案在 Windows 上是致命的——`DETACHED_PROCESS` 子进程持有父进程控制台句柄会被系统视为与该控制台关联，父进程退出时子进程被连带终止（`Get-Process` 找不到、无任何输出）。对照组：v1.32.1（NUL 输出）与 `child_console: "new"`（独立控制台窗口）子进程均存活；唯一差别就是控制台句柄继承
- **默认 `""` 恢复为安全路径**: 不再向子进程传任何句柄（标准输出接 NUL），保证更新后子进程必然存活；日志靠 `log.file` 落盘。配置文件注释中明确警告不要采用"继承父进程控制台"的做法
- **新增 `child_console: "file"`**: 子进程 stdout/stderr 重定向到 `data/updater/child.log`——无窗口、无控制台依赖，服务化场景友好（存活 + 输出落盘）
- **回滚路径 `restartCurrent` 同步遵守策略**（通过环境变量传递），同样不再传父进程控制台句柄
- **建议**: pwsh/终端启动推荐 `child_console: "new"`（唯一"日志可见且子进程存活"的方案）；`""` 默认值安全但子进程终端输出不可见

## v1.32.2 (2026-08-03)

### 🐛 updater：更新后新进程日志不可见修复 + 独立控制台支持

- **新进程日志不可见修复**: Go 的 `os/exec` 在 `Stdout/Stderr` 为 nil 时会把子进程标准输出接到 NUL（而非继承父进程控制台），更新后新进程"活着但看不到任何日志"。拉起子进程时现显式传递父进程的 stdout/stderr 句柄——新进程日志继续出现在启动它的终端里，父进程退出后仍持续输出（实测验证）
- **新增 `plugins.updater.child_console: "new"` 配置**: Windows 上为子进程创建独立控制台窗口（`CREATE_NEW_CONSOLE`），子进程启动早期（`HandlePendingUpdate`，早于 logger 初始化）把 stdin/stdout/stderr 重绑定到 `CONIN$`/`CONOUT$`，日志自成一窗；默认 `""` 为继承模式。Unix 无控制台概念，配置不生效
- **修复 v1.32.1 回退路径隐藏 bug**: Job Object 不允许脱离时，回退逻辑用 `*cmd` 复制已启动的 `exec.Cmd` 二次 `Start()`，但 `startCalled` 标志不可重置，必然报 `"exec: already started"`——处于此类 Job 的环境更新会错误触发"启动新进程失败"并回滚。现重建全新命令回退，并新增 Windows 回归测试（在真实 `KILL_ON_JOB_CLOSE` Job 中验证回退成功）
- **验证**: 全量测试通过（含 `-race`），Windows/Linux 双平台编译通过；新增 `restart_test.go`（控制台策略优先级）与 `process_windows_test.go`（Job 回退回归）

## v1.32.1 (2026-08-03)

### 🐛 updater：Windows Job Object 杀死重启子进程修复

- **Windows 下更新后"新进程没起来"修复**: 某些启动器/终端/进程守护会把进程放进带 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` 的 Job Object，父进程（旧进程）退出瞬间 Job 关闭会连带杀死刚拉起的子进程——实测复现为"父进程关闭了但子进程没有起来"，且子进程无任何输出（分离进程、无控制台）。拉起新进程时现携带 `CREATE_BREAKAWAY_FROM_JOB` 尝试脱离父进程所在 Job；Job 不允许脱离（未置 BREAKAWAY_OK）时回退普通分离启动（行为不劣化）
- **覆盖两条拉起路径**: `/update now` 与自动更新的 `spawnNewProcess`、回滚路径的 `restartCurrent` 统一走 `startDetachedChild`（`process_windows.go` / `process_unix.go`）
- **验证**: Windows/Linux 双平台编译通过，updater 测试全绿；`KILL_ON_JOB_CLOSE + BREAKAWAY_OK` 环境实测子进程在父进程退出后继续存活

## v1.32.0 (2026-08-03)

### 🧭 核心引擎：RoutingStrategy 路由规划抽象（路由与执行分离）

- **路由/执行分离**: `processEventMatchers` 只负责执行；索引组织方式抽象为 `RoutingStrategy → CandidatePlan → MatcherIndex` 三层稳定边界（docs/notes/25-routing-strategy.md）
- **可插拔 MatcherIndex**: permanent / command / temp / regex 四个内置索引成为插件点，第三方可通过 `WithMatcherIndex` 注册自定义索引（HashMap/Trie/DFA…），执行主循环零改动
- **K 路归并**: 固定 6 路归并泛化为 K 路（上限 16），Source Budget 治理——框架内部超限 panic（框架 Bug）、第三方超限 warn 后继续
- **快慢带 + 惰性执行**: BandFast（permanent/command/temp）急切构建，BandSlow（regex）惰性执行——fast 被 block 短路时慢带索引零查询，正则免费跳过
- **候选 Meta**: regexIndex 预匹配携带捕获组，handler 经 `ctx.RegexResult()` 读取捕获组，无需重新执行正则（`matcher.Regex()` 注册，Match 跳过 Rules[0]）
- **热路径优化**: 单归并迭代器 + 内置索引直引 + 池化零化裁剪——路由层 Empty 142→94 ns，重负载持平，全程 0 allocs

### ⚡ 注册批处理会话 RegisterBatch（顺序注册写放大修复）

- 插件 Setup 等启动期集中注册从每次 COW 全量复制收敛为一次提交：1000 个命令顺序注册 786ms → 1.6ms（约 480 倍）
- `Engine.BeginRegisterBatch()` / `RegisterBatch.Flush()`；插件 Manager 在 Setup 周围自动开启（含 StartAll / UnloadLoad / 蓝绿重载路径）
- 并发加载重叠（如不同插件并发 Reload）时自动退化为逐条注册——功能正确，仅失去批量收益
- 附带修复: Handle() 首次绑定跳过命令 matcher 的无谓索引重建（顺序注册写放大主因之一）

## v1.31.0 (2026-08-03)

### ✨ 新插件：updater — 自动更新（应用级）

- **`/update` 命令族**（superadmin 角色或 `updater.manage` 权限）:
  - `/update check` — 检查 GitHub Releases 是否有新版本
  - `/update status` — 查看版本/更新源/上次检查/备份/容器环境
  - `/update now [--force]` — 立即下载 → 校验 → 替换 → 重启（`--force` 重装同版本）
  - `/update auto on|off` — 切换后台自动检查（默认开启，仅检查不自动应用）
  - `/update rollback` — 回滚到上一个备份版本并重启
- **发布源**: 默认 `KomeiDiSanXian/remilia` 的 GitHub Releases，资产名按 goreleaser 命名约定匹配当前平台（Linux/Darwin tar.gz、Windows zip，含 armv6/v7/riscv64 等全矩阵）
- **安全设计**:
  - 下载资产必须通过 goreleaser `checksums.txt` 的 sha256 校验，缺失即中止
  - HTTPS 强制（含重定向最终 URL 复核）；归档解压防路径穿越；资产大小上限
  - 先写更新标记、后替换二进制——任何失败路径要么二进制未动、要么标记在场可自愈
- **原子替换与回滚**:
  - 替换前备份旧二进制（`remilia.old.<版本>`），跨平台两步改名（Windows 运行中 exe 可改名不可覆盖）
  - 新进程启动时校验版本（`HandlePendingUpdate`，main 最早期）：一致 → 确认成功并清理残留；不一致 → 自动回滚旧备份并重新执行
  - 覆盖"替换后、拉起前崩溃"窗口：无环境变量时按默认数据目录探测标记
  - 拉起新进程失败 → 自动回滚；备份不可用（未启用/未到替换阶段）→ 清除标记继续启动，不阻塞
- **进程切换**: 新进程以分离会话启动并等待旧进程退出（Unix kill 探测 / Windows 进程句柄），避免端口冲突；旧进程通过自 SIGTERM 走既有优雅关闭路径（Windows 直接退出，注释说明）
- **运行环境**:
  - 容器（`/.dockerenv`）自动禁用自更新，提示 `docker pull` 拉取新镜像（可配置关闭）
  - 代理配置（与 pic 相同语义）适配 GitHub 不可直连环境
  - `check_interval` 低于 10 分钟自动钳制（GitHub 匿名 API 限流 60 次/小时）
- **配置**: `plugins.updater` 节（`repo`/`check_interval`/`auto_apply`/`backup`/`allow_prerelease`/`disable_in_container`/`proxy`/`timeout`），`[H]` 字段热读，`[R]` 字段需重启
- **放置位置**: `cmd/bot/plugins/updater/`（应用级，框架核心零改动）；`main.go` 最早期接入 `HandlePendingUpdate`
- **测试**: 30 个单元/集成测试（semver 比较、GitHub API mock、checksums 校验、tar/zip 解压与路径穿越、原子替换/回滚、全链路 mock 服务器、崩溃窗口兜底、`-race` 并发验证），Windows/Linux 双平台编译通过

## v1.30.0 (2026-08-02)

### 🖼️ pic：内容分级重构为区间模型 + gelbooru 迁移适配

- **修复 gelbooru 不随机**: gelbooru.com 已迁移至 Danbooru 式 4 档分级（general/sensitive/questionable/explicit），旧标签 `rating:safe` 仅剩 4 张 2008 年遗留图，导致 `/pic -site gelbooru` 永远返回同一批图。现已按站点映射为 `rating:general`，实测每次返回全新随机结果
- **rating 改为精确档位/区间模型**: 原"内容分级上限"语义（含下限档位内容）改为精确档位或区间——
  - 单档: `rating: "safe"` 只发安全级；`rating: "explicit"` 只发露骨级
  - 区间: `rating: "safe..questionable"` 发 safe+sensitive+questionable（不含 explicit）；`questionable..explicit` 不含安全图
  - `"all"` 全部档位不限制
- **新增 sensitive 档位**: 轻度敏感级（泳装、暗示等），与 gelbooru 新体系对齐；旧三档站点（safebooru/rule34/konachan/yande.re）无此档，精确配置 sensitive 时仅 gelbooru 可用，其他站点自动跳过
- **站点可用性按区间筛选**: 站点仅在其可提供的档位与请求区间有交集时参与请求（如 `rating: "explicit"` 时 safebooru/konachan 自动不可用），避免空结果降级浪费
- **请求标签按区间生成**: 单档用正向标签（`rating:general`），多档区间用排除法（`-rating:explicit` 等，Gelbooru 系多排除实测可靠；moebooru 档位少天然规避其多排除失效问题）
- **各站档位映射自动处理**（实测验证）: gelbooru general↔safe 一一对应；safebooru/konachan 整站仅 safe 不加过滤（新旧评级并存全覆盖）；rule34 定位仅 explicit；yande.re 保留旧体系
- **配置注释与 HelpText 补全**: 档位定义、区间语法、示例、各站映射关系、sensitive 档位来源说明

## v1.29.0 (2026-08-02)

### ✨ welcome：全局默认欢迎/告别设置

- **`/welcome global <set|on|off|status>`**: 设置全局默认欢迎消息（所有未单独配置的群生效），支持 `{user}` `{group}` 占位符
- **`/farewell global <set|on|off|status>`**: 设置全局默认告别消息
- **回退语义**: 群内显式配置（set/off 过任意字段）优先，未配置的群自动继承全局默认；`/welcome status` 展示生效配置
- **权限**: 全局设置要求 `superadmin` 角色或 `welcome.global` 权限；群级设置仍为 `welcome.manage`
- **持久化**: 全局配置与群配置一同存入 kv（保留键 `__global__`）

## v1.28.0 (2026-08-02)

### ✨ 新插件：about — 机器人自我介绍

- **`/about` 命令（别名 `/botinfo`）**: 展示框架版本、Git commit（短哈希）、构建时间、Go 版本、仓库地址、已加载插件数与运行时长，并提示 `/help`
- **渐进增强**: 平台支持 Markdown 时以 Markdown 渲染；支持按钮时附带"查看命令列表"快捷按钮
- **`api.GetBuildInfo()`**: 新增导出函数，暴露 main 包注入的构建信息（commit/date）
- **默认注册**: 加入 `bundle.All()` 与 `cmd/bot` 插件集

### 🔘 平台按钮：指令按钮支持（Button.Command）

- **`platform.Button.Command` 新字段**: 指令按钮——点击后在输入框插入命令文本（如 `/help`），由用户自行发送，不产生交互回调事件
- **QQ 映射**: `convertButtons` 操作类型扩展——`Command` 非空 → `action.type=2`（指令按钮）、Link+URL → `type=0`（跳转）、默认 → `type=1`（回调）
- **QQ webhook 回调按钮实测不可靠**（互动事件偶发不投递、PUT 成功后客户端仍报"请求第三方失败"），故 about 按钮采用指令按钮规避互动生命周期

### 🐛 QQ webhook 互动回调链路修复

- **webhook 回包 op=12（HTTP Callback ACK）**: Dispatch 事件回包由空 200 改为 `{"op":12,"d":0}`（协议必需，否则平台视为投递未确认而重试，互动事件因此超时）；事件通道满被丢弃时回 `d=1` 让平台重试
- **`RespondInteraction` 补全**: 携带 `X-Callback-AppID` 请求头（对照官方 botgo SDK）；显式检查 HTTP 状态码与 `err_code`，失败不再被静默吞掉
- **互动事件自动回应**: 适配器收到 `INTERACTION_CREATE` 后自动异步调用 `PUT /interactions/{id}`（code=0），防止客户端 loading 超时
- **送达延迟诊断**: 记录互动事件"触发→送达"延迟，超过 3 秒响应窗口时告警
- **event_id 取值修正**: 被动回复 event_id 取事件最外层 id（payload.ID），与群消息发送接口文档"从事件最外层的 id 获取"一致
- **token.Manager.GetAppID()**: 暴露机器人应用 ID

## v1.27.1 (2026-08-01)

### 🐛 插件系统修复

- **drainDrainingInstances 数据竞争修复**: BG 重载测试触发的预存 race——轮询 goroutine 在 `RLock` 释放后读取 `e.done`，与 `markDrainingDone` 的锁内写入并发。现 `e.done` 读取移回锁内

## v1.27.0 (2026-08-01)

### 🖼️ 新插件：pic — 按标签随机发图

- **`/pic` 命令**: 聚合 5 个 booru 图库（Safebooru / Gelbooru / rule34 / Konachan / Yande.re）按标签随机发送图片，附作品信息（画师/评分/标签/来源链接）
- **内容分级策略**: `rating` 配置控制全局上限（默认 safe），rule34 等 NSFW 站点仅在 explicit/all 下可用；`sites` 白名单限定可用站点
- **服务端随机**: 依据各站官方文档实测（Gelbooru cheatsheet `sort:random` / Moebooru `order:random` meta-tag），每次请求附加唯一参数 + `Cache-Control: no-cache` 防缓存，连续请求不重复
- **站点并发降级**: 多站并发请求取最快成功者（慢站点不再拖垮整次命令）；多图并发下载后按序发送
- **参数消歧**: 末尾 `xN` 数量后缀 + `-count N` 显式张数（想搜 `x3` 标签时 `-count 1` 即可）；`-site` 指定站点；命令定义标注 Arg/Flag
- **AI 工具**: `get_random_image(tags, count?, site?)` 返回图片 URL 与作品信息（不依赖多模态）；`/pic` 命令自动发现即可被 AI 触发
- **认证**: gelbooru.com / rule34.xxx 支持 user_id + api_key 配置；konachan 使用 SFW 镜像 konachan.net 绕过 Cloudflare
- **凭据安全**: 传输错误 URL 中的 api_key/user_id 自动脱敏，不再泄露进日志或回复

### 📤 平台能力：图文同发（CapCaption）

- **`Capabilities.Caption` 新能力**: 声明"同一条消息内可同时携带文本与附件"。Telegram（媒体 caption）、Discord（content+附件）、OneBot（CQ 码混排）、Satori（元素列表）、Terminal 声明支持；QQ 富媒体消息会丢弃文本，不声明
- **pic / sauce 发送策略**: 支持图文同发的平台图片+信息一条消息；其他平台图片逐张发、作品信息汇总一条（Markdown 优先，纯文本降级），修复 QQ 上 sauce 缩略图模式文字丢失问题

### 🔒 sauce 插件：AI 工具与错误脱敏

- **AI 工具**: 实现 ToolProvider，`sauce` 工具接受 image_url 参数走完整多引擎检索（命令与工具共用 searchAll 流程）；显式注册覆盖自动发现的同名命令工具
- **错误脱敏**: SauceNAO 请求失败时 URL 中的 api_key 不再泄露（与 pic 相同的 redactTransportError）

### 🧠 AI 插件：显式注册优先

- **`RegisterToolProvider` 覆盖自动发现**: 显式注册的工具（同名）移除自动发现的命令工具及其命令映射（cmdPatterns），保证 LLM 调用插件自实现的 Execute；`discoverTools` 跳过已显式注册的名称
- **`ToolRegistry.Remove`**: 新增按名删除工具的方法

### ⚡ 性能优化（补记）

- **`Context.Clone` 空存储短路**: `copyExtensions` 不再无条件初始化源/目标的扩展存储（此前克隆裸 Context 也会分配 Extensions+map+Snapshot 整表）。裸 Clone 从 7 allocs/op 降至 4 allocs/op（-43%，289→169ns）；带扩展场景 12→10 allocs。基准矩阵补充 ExecPool 池化场景（PooledLight/PooledHeavyCmdHit/PooledExtreme），覆盖此前缺失的 Clone+TrySubmit 分配路径
- **EventBus.Publish 订阅者切片零拷贝**: 订阅切片按 COW 管理（Subscribe 只写超出旧 len 的下标、Unsubscribe 换新数组），RUnlock 后直接迭代安全，仅当主题与通配符订阅者同时存在才合并拷贝。Publish(1 订阅者) 4→3 allocs（371→329ns）

### 🧩 插件系统设计修复（补记）

- **DryRun 副作用隔离（`Descriptor.DryRunSafe`）**: 依赖推断的探测执行从"批级选项决定"下沉为"插件作者声明"。只有显式声明 `DryRunSafe: true` 的插件在 `WithInferDeps` 下才会被探测执行 Setup（总计两次）；**第三方插件在任何路径下 Setup 恒执行一次**，`ctx.DryRun` 对未声明插件恒为 false
- **依赖声明契约化**: `Deps`/`OptionalDeps` 声明成为插件正确性的必要契约（加载顺序/循环检测/重载级联/级联注销均基于声明）；未声明时框架仅对"批内依赖顺序错误"提供自动重试兜底
- **依赖感知重试**: 批量注册中因依赖缺失失败的插件不再中断整批——进入 pending，等本批依赖就绪后自动重试；失败时错误信息给出可操作提示（声明 Deps 或 DryRunSafe）；原子模式下重试最终失败触发整体回滚
- **InPlace 重载 goroutineMgr 丢失修复**: `newContext` 继承旧 GM，`adv.Reload` 内 Spawn/NewTaskGroup/RegisterCron 不再静默 no-op
- **StartAll/StopAll 状态转换原子化**: `tryTransition` CAS 消除并发双 Setup 导致的 matcher 翻倍窗口
- **StopAll 后可重启**: metaGM 支持重建（Stop → Start 循环恢复 notifyDependents 等元数据任务）
- **热重载语义一致性**: InPlace/BlueGreen 补 `RestoreState`+`MigrateState`（SaveState 不再白存）；BlueGreen swap 回拷 `loadedVer`（版本迁移比较正确）、`ctx.Reg` 组名回写正式插件组（运行期注册不再落入 `__bg`）、旧实例 Teardown 使用旧 Config/EventBus
- **配置热更新**: `propagateConfigChange` 重试定时器在 Manager Shutdown 后丢弃；StopAll 错误聚合格式与 StartAll 统一

### 🧪 测试与文档（补记）

- **新增回归套件**: `core/context/context_escape_test.go`（Clone 分配预算护栏）、`plugin/benchmark_escape_test.go`（Container.Get/EventBus 分配基准）、`plugin/design_review_fixes_test.go`（DryRunSafe/生命周期原子性/BG 语义 7 项）
- **插件开发指南更新**: Smart 注册章节重写（DryRunSafe 契约）、`ctx.DryRun` 字段文档、`Deps` godoc、三色 DryRun 架构笔记补充前提

### 📝 配置

- **config.example.yaml**: 新增 pic 配置节（rating/sites/max_count/凭据），更新 sauce send_thumbnails 注释

## v1.26.1 (2026-08-01)

### 🐛 sauce 插件解析修复

- **SauceNAO 字符串 ID 字段解析失败修复**: 部分索引（Kemono / Patreon 等）将 `pixiv_id` / `member_id` / `twitter_user_id` 等 ID 以字符串返回（如 `"14792976"`），原 `int` 字段解析报 `cannot unmarshal string into ... of type int`，导致整次搜索失败。新增 `flexInt` 类型同时接受 JSON 数字与字符串，无法解析时置 0 而非报错；新增回归测试覆盖字符串/数字混合返回场景

## v1.26.0 (2026-07-31)

### 🎯 出站消息观察者（Outbound Observer）

- **`ctx.Reply` 出站观察钩子**: 新增 `core/context/outbound_observer.go`，通过 `OutboundObserverExt` 上下文扩展注入，`ctx.Reply` / `ReplyWithContext` 在出站发送完成、Future 解析后同步回调观察者（`OnOutbound(chatID, req, res, err)`）
- **不破坏平台能力接口**: 观察者仅依赖 ctx.Reply 的调度任务，区别于包装 `platform.Sender`——后者会破坏 `MessageDeleter`、`GroupManager`、`AutoModerator` 等可选接口断言。回调在 dispatcher 发送任务内同步执行，不阻塞 handler
- **注意**: 仅覆盖经 `ctx.Reply*` 的出站消息；插件直接调用 `platform.Sender.Send`（如 sendqueue）不会被观察到

### 📝 messagelog 出站消息记录

- **记录所有机器人出站消息**: 新增 `RecordOutbound` / `OnOutbound`（实现 `OutboundObserver`），经 `ctx.Reply*` 发送的 bot 回复（含 AI 对话）自动入库；`RecordEntry`/`MessageRecord` 新增 `IsOutbound` 字段，出站消息存于独立 `botBuf` ring，`QueryGroup`/`QueryUser` 不含出站消息
- **`QueryByEventID` 事件 ID 查找**: 按 `chat_id + event_id` 查找消息内容（入站 ring → 出站 ring → SQLite 兜底），支撑"回复机器人上一条消息"的语义
- **AI 插件迁移**: `replyAndRecord` 薄封装确保 AI 的对话回复总能被记录（上下文缺少观察者时用 `p.history` 补上），替代原先 per-call goroutine 记录方案

### 🧠 AI 插件：上下文注入与隐私控制

- **回复上下文（`include_reply_context`）**: 群聊中"回复某条消息并 @ 机器人"时，把被回复消息内容前置到用户消息；命中机器人自己的出站消息时以"机器人"标注发送者
- **群聊消息窗口（`context_group_messages`）**: 把同群最近 N 条入站消息（`昵称: 内容`，旧到新）注入系统提示，让 AI 感知多人对话
- **提及净化与结构化**: `stripMentionMarkup` 剥离各平台 @ 提及标记（Discord `<@id>`/`@everyone`、onebot/QQ `@QQ号`/`@全体成员` 等，不误伤 Telegram `@username`）；`appendMentionInfo` 将本条消息 @ 的其他用户昵称结构化追加到用户消息
- **运行时上下文字段白名单（`include_runtime_context` / `context_fields`）**: 可关闭整个运行时上下文注入，或通过白名单精确控制随请求发送给第三方 LLM 的字段（time/platform/bot_id/user_id/chat_id/group_role 等 12 项），保护用户 ID、群 ID 等隐私

### 🧠 AI 插件：工具循环与会话加固

- **工具结果截断**: `truncateToolResult` 单条工具结果回填上限 8000 rune，防止命令巨型输出撑爆上下文窗口
- **历史附件二进制降级**: `prepareRequestMessages` / `stripBinaryParts` 仅保留当前轮用户消息的多模态附件，历史消息中的图片/音频降级为文本占位，避免每轮对话重复上传附件
- **工具分类路由缓存**: `getOrRouteCategory` 按会话缓存路由决策（10 分钟 TTL + 工具集数量校验），避免每条消息都多一次路由 LLM 调用；`filterToolsByCategory` 始终保留通用工具作为缓存过期/误判时的兜底
- **`CleanupExpired` 锁外持久化**: 先持锁收集过期会话并移出缓存，释放锁后再执行 DB 删除，不再阻塞其他会话操作
- **会话保存 upsert**: GORM `OnConflict(UpdateAll)` 单语句 upsert 替代 `SELECT + INSERT/UPDATE` 两次往返

### 🧠 AI 插件：LLM 提供商加固

- **请求级模型覆盖**: `ChatRequest` 支持请求级 `Model` / `MaxTokens`，未指定时回退客户端默认值（OpenAI / Anthropic 双实现）
- **流式请求重试**: `doStreamRequest` 对传输错误与 5xx 响应按 `max_retries` 配置指数退避重试（每次重建请求体；4xx 不重试）
- **Anthropic 并行工具调用**: 按 `tool_use` block 的 index 独立累积流式分片，支持并行工具调用不再互相覆盖
- **错误信息脱敏**: `formatAIError` 未处理错误不再向用户暴露原始 API 错误体（可能含组织/计费信息），改为记录详细日志后返回通用提示

### 🐛 AI / FSM 修复

- **触发命令排除**: `discoverTools` 不再把 AI 自身触发命令（默认 `/ai`，跟随 `trigger_cmd`）自动发现为工具，避免 AI 自我递归调用
- **类型化 FSM 错误**: 新增 `fsm.ErrSessionExists`，`StartSession` 会话已存在时通过 `errors.Is` 判断（skill add 两阶段注册已迁移）
- **总结任务单飞**: 同一会话已有总结任务在跑时不再启动新的 goroutine，避免重复总结
- **Skill 整词匹配**: `handleSubCommand` 仅整词匹配 `skill`/`技能` 前缀，避免误命中 `skillful`、`技能介绍` 等普通聊天
- **Skill promote 工具注册修复**: 用去除 `u_` 前缀的新名称查询系统技能并注册为工具

### 🖼️ sauce 插件 v2.0：多引擎聚合搜图

- **新增 IQDB / TraceMoe 引擎**: IQDB（booru 图库检索，对裁切图最友好，免费）；TraceMoe（动画截图逐帧识别，给出番剧/话数/时间点，免费），两者默认开启；ASCII2D 适配新检索流程并支持特征（BOVW）搜索
- **SauceNAO 增强**: 改为 multipart 上传，可配置检索数据库 `saucenao_db`，显式上报限流错误
- **裁切图预处理**: 上传前将小图（任一维 < 400px，多为裁切图）放大 2 倍，提高命中率
- **跨引擎结果合并**: 结果去重合并、相似度阈值过滤（`similarity_threshold`），存在高匹配时只展示高匹配，否则保留全部避免裁切/滤镜图被过滤
- **输出截断**: 单条结果标题（`max_title_len`）与整条文本消息（`max_message_len`）按 rune 截断；`report_errors` 可选展示引擎失败原因
- **代码结构**: 按职责拆分为 client/merge/preprocess/format 等 14 个文件并补充 godoc，新增 6 个测试文件

### 🔐 QQ Webhook 签名校验加固

- **Ed25519 密钥缓存**: 构造时缓存密钥而非每请求重新派生；`GenerateKey(reader)` → `NewKeyFromSeed`（协议要求的种子展开字节级一致）
- **HTTP 健壮性**: 拒绝非 POST（405）、`MaxBytesReader` 限制请求体（413）、所有路径关闭包裹 body、返回 `http.Error` 错误体
- **测试补充**: sign/key/round-trip/handler 测试（sign_test.go / webhook_test.go）

### 🧪 测试与 CI

- **新增测试**: `api/handler_test.go`（HTTP handler 与 auth 中间件）、`platform/discord/sender_internal_test.go`、`platform/milky/api_test.go`、`platform/discord|onebot/event_test.go` 等，共 2400+ 行
- **CI**: 覆盖率排除 `examples/` 与 `cmd/bot/plugins/`；coverage 输出文件加入 gitignore
- **静态检查**: 修复 staticcheck lint 与 gofmt 问题；`go fix` 字段对齐（`builtin/messagelog`）

## v1.25.0 (2026-07-30)

### ✨ QQ 平台 WebSocket 支持

- **WebSocket 协议实现**: 新增 `platform/qq/wsconn.go`，完整实现 QQ Bot WebSocket 协议（Hello/Identify/Resume/Heartbeat/Reconnect），支持指数退避自动重连和 Session 恢复。
  - 新增 11 个 Intents 位掩码常量，精确控制事件订阅
  - `WSConn` 通过 `EventStream()` 实现 `qq.EventSource` 接口，可作为事件源复用现有 `Adapter`
- **`WSAdapter` 工厂**: `NewWSAdapter` / `NewWSAdapterWithIntents` 开箱即用，自动管理 Token 和 WebSocket 连接
- **Gateway API**: `GetGateway()` / `GetGatewayBot()` 端点方法
- **接口改名**: `qq.Webhook` → `qq.EventSource`（WebSocket 也实现），`WebhookConn` → `WebhookService`（与 `webhook.Conn` 消歧义）

### 🚀 新消息类型

- **卡片消息 (msg_type=8)**: 新增 `dto.Card`/`CardContent` 结构体，支持群聊图文卡片
- **流式消息**: 新增 `dto.StreamMessage` DTO 和 `SingleStreamChat()` API，支持 C2C 流式分片发送
- **输入中状态 (msg_type=6)**: 新增 `dto.InputNotify` 和 `TypingIndicator: true`
- **Button 扩展**: 新增 `ButtonExtra{Enter, Reply, Anchor}`，支持指令按钮自动发送/引用回复/选图器
- **Markdown 模板参数**: `MessageExtra` 支持 `MarkdownTemplateID` 和 `MarkdownParams`
- **富媒体分片上传**: 新增 `UploadPrepare` / `UploadPartFinish` 预上传和分片确认 API

### 🎯 事件增强

- **引用消息解析**: `message_type=103` 时自动从 `msg_elements[0].content` 提取正文
- **群角色映射**: `author.member_role` 解析为 `platform.GroupRole`（owner/admin/member）
- **能力声明更新**: `Capabilities().TypingIndicator = true`

### ✅ 测试

- `wsconn_test.go`: 8 个 WebSocket payload 序列化/解析测试
- `sender_test.go`: 8 个消息发送 DTO 构建测试
- `event_test.go`: 新增 3 个事件解析测试（quote/role/mentions）

## v1.24.0 (2026-07-27)

### 🐛 AI 插件修复

- **工具名不合法导致 API 400 错误修复**: 自动发现的命令中包含中文管理命令（`/开启`、`/关闭`、`/封禁` 等），其名称不匹配 OpenAI 的 `^[a-zA-Z0-9_-]+$` 规则，导致 `Invalid 'tools[2].function.name'` 错误。
  - `isCommandSafeForAI` 新增名称为合法性检查，含不合法字符的命令不再自动暴露为 AI 工具
  - `ToolRegistry.Register` 新增名称校验，不合法时自动修正并记录警告日志
  - `buildToolFromCommand` 新增 `sanitizeToolName` 兜底清洗函数

- **自动发现工具 token 过量消耗修复**: 所有自动发现的命令全部归入 `"general"` 分类，路由机制无法有效分组，67 个工具每次请求发送 ~1500-3000 tokens。
  - 新增 `deriveToolCategory` 按来源插件名对自动发现的命令进行归类
  - 路由阶段 LLM 先选分类再发对应工具，大幅降低 token 消耗

## v1.23.0 (2026-07-27)

### ✨ 新插件

- **cmd/bot/plugins/sauce/**: 新增以图搜图插件，通过 SauceNAO API 查找图片来源。
  - `/sauce` 命令，发送图片并在标题中附带命令即可搜索
  - 支持 `send_thumbnails` 配置项，将缩略图嵌入结果消息一起发送
  - 80% 相似度阈值：高匹配度结果优先展示，不再显示其他候选
  - 所有配置字段支持热更新 `[H]`
  - ASCII2D 搜索可选（默认关闭，被 Cloudflare 拦截时无法使用）

## v1.22.0 (2026-07-27)

### 🐛 Engine 核心修复（2026-07 core 深度复查）

- **COW 就地排序数据竞争修复**: `withUpdatedMatcherIndex`/`withBatchMatchers` 对 `v[:len:len]` 复制（共享底层数组）出的切片就地排序，改写已发布旧 state 中正被 `processEventMatchers` 无锁读取的 commandIndex 数组。命令 matcher 的 `SetPriority`/`BindCommand`、插件 `BatchRegisterMatchers` 与事件处理并发时构成 data race。现排序前做逐元素完整拷贝，批量注册只重排本批次实际触及的桶
- **`WithSharedExecPool` 失效修复**: NewEngine 在应用 options 后无条件覆盖 `execPool`，共享池被静默丢弃。现仅在未注入时创建自有池；`Engine.Shutdown` 不再 Drain 共享池（生命周期归调用方）
- **中间件热更新不达临时 matcher 修复**: `Use`/`UseForGroup`/`ResetMiddlewares`/`ResetGroupMiddleware` 只失效 state 中的 matcher，TempManager 中的活跃会话 matcher 因 `compiledVersion` 快路径永久沿用旧链（插件重载的守卫中间件可被绕过）。新增 `tempManager.ForEach` 统一失效
- **OnTemp 后设超时永不过期修复**: 已是 temp 的 matcher 调 `SetTempWithTimeout` 不会登记过期堆，未被使用的会话 matcher 泄漏至高水位强制清理。现通过 `SetExpiration` 在 shard 锁内写入过期时间并补登堆（同时消除 expiresAt 无锁读写竞态）
- **`DeleteMatcher` 恢复批量删除路径**: 生产代码中批量删除处理器的入队端已不存在（纯死代码，每 100ms 空转）。现 `DeleteMatcher` 立即标记 deleted（即刻停止匹配）并入队，由处理器按配置间隔批量 COW 删除；处理器未运行或队列满时退化为同步删除。新增 `FlushPendingDeletes` 供确定性收尾；修复 ticker 误用常量导致 `WithPendingDeleteProcessInterval` 配置被忽略的问题
- **链式元数据缓存陈旧修复**: `OnCommand().SetDescription()` 等文档推荐写法的元数据停留在注册瞬间的空值（/help 显示空描述、`SetHidden` 不生效），直到无关的全量索引重建。现 `SetDescription`/`SetUsage`/`SetCategory`/`SetAliases`/`SetExamples`/`SetPermissions`/`SetHidden`/`BindCommand` 统一触发 `UpdateCommandCache`
- **批量注册命令元数据缺失修复**: `withBatchMatchers` 未更新 commandInfoCache，批量注册的命令不出现在 `GetAllCommands`//help 中
- **命令索引分类收紧**: 索引重建改以 `commandIndexed` 标志（OnCommand/RegisterCommandDef 置位）判定命令 matcher；普通 matcher 事后补充 `Definition.Name` 不再于重建后被迁入 commandIndex 并跳过 Rules[0]（语义漂移）
- **Dispatcher 同 chat 双 worker 竞态修复**: worker 摘除空队列与 Submit 获取队列并发时，同一 chat 可能出现两个并存队列与 worker，破坏 FIFO 保证。Submit 现持锁复查映射并重试；同时消除每次 Submit 的 chatQueue 预分配
- **ExecPool 队列滞留修复**: 任务在所有 worker 完成最终 drain 之后入队时无人消费，直到下次提交才被处理。新增 exitMu 退出协议：入队后要么现存 worker 必然看到任务，要么立即抢到令牌启动 drain worker
- **归并迭代器哨兵值边界修复**: 优先级恰为 `MaxUint` 的 matcher 会被 `bestPrio` 哨兵比较跳过并提前终止整个归并；`getPriority` 在 32 位平台截断 uint64。改用显式 found 判定 + uint64 全程比较
- **TempManager 快照写放大修复**: 此前每次 Add/Remove 都全量收集 8 个 shard 并整体排序重建 RCU 快照（O(N log N)/操作），高频会话场景（OnTemp 一问一答 = 两次全量重建）写放大严重。现 Add/Remove 改为 COW 增量插入/移除（仅替换受影响 eventType 的切片），CleanExpired/水位清理保留全量重建；含防"幽灵 matcher"的 byID 二次校验与并发全量重建去重
- **温和修复**: `StartTempMatcherCleaner` 公开入口补 writeMu（消除与 Shutdown 组件的竞态）；TempManager 水位/过期清理统一置 deleted 标志并重建 RCU 快照（周期清理路径此前快照不更新）；`cleanupWg` 纳入 Shutdown 等待；processEventMatchers 兜底分支加读锁读取 Handler；`EnableGlobalMatchers` 补充真实语义说明

### 🐛 Context 规则修复

- **`OnMentionedBot` 平台不支持时永不触发修复**: 文档承诺"平台未实现 MentionsEvent 时放行"，实现却恒返回 false。现按文档语义放行，由 EventType 路由过滤
- **`OnCooldown` 误消耗冷却修复（延迟副作用机制）**: 此前规则命中瞬间即写入冷却——排在前面时，后续规则失败或其他 matcher 才是处理者，用户冷却已被白白消耗。新增 `Context.DeferRuleEffect/CommitPendingRuleEffects/DiscardPendingRuleEffects`：引擎在 matcher 全部规则通过后统一提交副作用、失败则丢弃，OnCooldown 改为延迟写入，规则顺序不再影响正确性

### 🔒 Permission 内核修复

- **请求侧通配符绕过修复**: `Permission.Match` 把 target 侧的 `"*"` 当通配符放行，用户可控字符串透传进 `HasPermission` 时可用 `"*"` 探测/绕过检查（与文档 "wildcards in target are treated literally" 相反）。现 target 侧一律按字面值处理
- **`GrantPermission` 幂等化**、**`HasPermission` Provider 调用移出锁外**（慢查询不再长时间阻塞写操作）

### 🐛 FSM 修复

- **Session 并发保护**: 同一 sessionID 的启动/迁移现由 per-session 互斥锁串行化，消除并发事件对 `Session.Current`/`Data`（map）的数据竞争；两个并发 `StartSession` 不再互相覆盖。回调重入约束见 `FSMContext` 文档
- **`TryStartSession` 持锁执行回调修复**: 此前整个遍历持有 `e.mu.RLock`，回调内 `Register`/`Unregister` 直接死锁。现锁内快照 FSM 列表、锁外执行回调
- **孤儿会话永久阻塞修复**: 关联 FSM 被 `Unregister` 后，遗留会话导致该 sessionID 永远无法开启新会话（无 Timeout 时）。现自动清理孤儿会话
- **`GetSession` 改为返回副本**（与文档一致，外部修改不再绕过会话锁）；新增 `UpdateSessionData` 作为外部写入 Data 的受支持方式（builtin/ai 已迁移）；`Timeout` 文档明确"自创建起计"
- **新增 `FSM.RefreshOnActivity` 滑动 TTL**: 为 true 时每次成功迁移把过期时间重置为 now+Timeout，长对话保持活跃即不过期；默认 false 保持既有"自创建起计"语义

### 🐛 平台适配器修复

- **Discord handler 叠加泄漏修复**: `Start` 可被重复调用（重连/重启），旧 handler 未注销导致同一事件被重复分发。`registerHandlers` 返回注销函数列表，`defer` 统一清理。send-on-closed-channel 竞态修复：消除 `close(eventCh)` 与 goroutine 发送的竞态窗口
- **Milky 适配器增强**: 错误响应脱敏，sender 补充内联键盘、消息编辑、消息删除、Reaction 等功能
- **Mock 适配器**: 补充 `MessageDeleter`/`TypingNotifier` 接口实现，支持测试中模拟平台操作
- **OneBot 深度修复**: `fetchBotIdentity` 时序修复（receiveLoop 启动前同步调用导致响应永远无法送达）；消息解析重构（支持 `CQ:xml`、`CQ:json`、`CQ:card` 等富媒体类型）；并发写入 WebSocket 竞态修复；补充大量单元测试
- **QQ 平台修复**: Token 管理器 debug 日志泄漏 `AppSecret`/`access_token` 凭据，改为仅记录 token 长度；`openapi` 超时与重试增强；Webhook signing 签名算法补充；Sender 补充 Reply/成员接口
- **Satori 修复**: quote 解析丢失正文（自闭合 `<quote/>` 被 HTML 解析器误认导致后续兄弟节点丢失）；XML 注入修复（`%q` 反斜杠转义不被 XML 识别，用户输入可提前闭合属性注入任意元素）；事件的 `message_id` 统一；WebSocket 重连增强；全面测试补充
- **Telegram 全面增强**: 修复高频场景下的超时/重试逻辑；事件映射补全（频道、超级群组、话题组等消息类型）；Sender 补充 MarkdownV2 转义、内联键盘、编辑/删除/Reaction 全链路；消息类型定义标准化
- **Terminal 重大重构**: 输入解析重写（支持补全、历史、多行）；新增 `sanitize.go` 输入净化；VT 控制序列增强；启动/窗口尺寸检测兼容性修复；全面测试覆盖
- **Registry 增强**: `FindAdapter`/`GetAdapterNames`/`GetDefaultAdapters` 等新方法

### 🐛 插件系统修复

- **Manager 并发安全重构**: `StopAll`/`Manager.Stop` 竞态修复，`InvokeOnEvent` 锁协议重写；Shutdown 阶段等待所有插件平稳退出；`Manager.diag` 命令支持运行时诊断
- **注册流程优化**: 依赖排序稳定性修复；批量注册场景下 `RegisterAll` 的并发安全；`ValidateDependencies` 死锁修复
- **热重载修复**: `ReloadAll`/`Reload` 重入保护；配置变化时按拓扑序安全重启受影响插件
- **Runtime 修复**: `runtime_context` 生命周期隔离（插件间不互相干扰）；`runtime_instance` 并发写保护
- **WASM 运行时**: ABI 序列化边界修复；沙箱超时兜底；Sandbox 重连隔离；扩展点注册性能优化
- **EventBus/Scope/Container**: Scope 销毁时的事件清理；Container 值变更通知并发安全；Proxy 调用超时传递

### 🐛 中间件修复

- **Dedup 并发加强**: 修复 `max_size` 缩减时的 LRU 淘汰竞态，热路径增加 `sync.Map` 兜底
- **CircuitBreaker 无限震荡修复**: `SuccessThreshold > HalfOpenMaxRequests` 时，半开窗口永远达不到闭合所需的成功数，熔断器在 开↔半开 之间无限震荡。新增启动和热更新时的钳制逻辑；更新测试验证边界条件

### 🐛 内置插件修复

- **AI SubCommand**: 子命令错误处理链路修复，确保 `Skill add` 失败时正确返回错误而非静默继续

### 🐛 杂项修复

- **`bot.go` 关闭信号监听**: `WaitForShutdown` 已有监听者时后续调用从 panic 改为 warn 日志并直接返回，避免两个监听者竞争同一信号
- **`doc.go` 文档更新**: 更新 Reply 异步语义和 Handler 示例

### 📝 测试与验证

- **新增复查回归测试套件**: `core/engine/review_fixes_test.go`（364 行，覆盖 Engine 核心修复的所有边界场景）；`core/fsm/fsm_review_test.go`（106 行，覆盖 FSM 并发/孤儿会话/RefreshOnActivity）；`core/permission/permission_review_test.go`（36 行，覆盖通配符绕过/GrantPermission 幂等/Provider 锁外调用）
- **`tests/fixes_validation_test.go`**: 补充 22 行验证用例
- **Router 测试**: 补充 `WaitForAsyncHandlers` 等待，确保 v1.21.1 的 ExecPool 异步化后断言正确

### 📚 文档

- **新增 5 篇架构笔记**: `20-core-review-lessons.md`（八个并发缺陷模式与契约方法论）、`21-outbound-dispatcher.md`（FIFO 调度与 Future 集成）、`22-adaptive-execution.md`（ExecProfile + ExecPool + 退出协议）、`23-context-design.md`（双键扩展系统、Clone 语义、延迟副作用）、`24-bot-assembly.md`（Bot/BotBuilder/BotManager 装配层）
- **更新现有笔记**: 01-cow-engine、02-six-way-merge-matcher、08-command-system、12-fsm-engine、13-adaptive-router 全面修订；notes/README.md 索引更新
- **用户指南更新**: `GETTING_STARTED.md`、`TROUBLESHOOTING.md`、`CONFIGURATION_QUICKREF.md`、`MATCHER_CHAINING_BEST_PRACTICES.md`、`README.md` 同步修订
- **架构文档更新**: `CONCURRENT_EVENT_PROCESSING.md`、`permission-system.md`、`OUTBOUND_DISPATCHER_PLAN.md`
- **测试文档**: `command/TESTING.md`、`config/TESTING.md`、`plugin/TESTING.md`

## v1.21.1 (2026-07-26)

### 🐛 API 安全加固

- **config 密钥脱敏静默失效修复**: 因 Go 结构体只有 yaml 标签、json.Marshal 输出 Go 字段名，与脱敏路径不匹配导致密钥明文返回。新增 `normalizeKey`/`lookupKey` 归一化匹配，覆盖 `api_key`/`token`/`secret`/`password`/`access_token`
- **CORS 通配放行修复**: `Access-Control-Allow-Origin: *` 改为仅放行 `tauri://` 和本机回环地址，避免恶意网页跨域调用管理 API
- **未配置 api_key 时远程访问修复**: 降级策略从"无条件放行"改为"仅本机回环可访问"，防止监听 `0.0.0.0` 时管理 API 对整个网络裸奔

### 🐛 Engine 核心修复

- **OnCommand handler 同步阻塞修复**: 未设置 `execProfile` 导致命令 handler 始终同步执行在平台派发 goroutine，慢命令（AI、外部 API）阻塞该平台所有会话。现为每个命令匹配器创建执行 profile，使其正确进入 ExecPool 异步调度
- **ExecPool 任务 panic 兜底修复**: 池中 handler 逃逸的 panic（中间件链构造、中间件自身）直接终止进程。新增 `runPoolTask` 带 `defer/recover` 保护
- **processEventMatchers Block 语义失效修复**: 阻断判定在入池成功后被 `continue` 跳过，导致 `SetBlock(true)` 行为不确定、会话等待回复继续命中后续匹配器造成重复处理。现修复为入池前计算阻断标记，入池后立即 break
- **Context 异步执行数据竞争修复**: 入池前缺少 `Clone`，池 goroutine 与派发循环并发写入同一个 `*Context`，造成 SetMatcher 撕裂、deadline/span 互相覆盖

### 🔒 凭据泄露修复

- **milky 适配器**: WebSocket 连接错误中原样返回含 `access_token` 的 URL，现予以脱敏
- **QQ token 管理器**: `BotInfo` debug 日志泄漏 `AppSecret` 长期凭据；`access_token` 刷新日志直接记录活凭据内容，现改为仅记录 token 长度
- **Telegram 客户端**: `net/http` 传输错误（超时/DNS 抖动）以 `*url.Error` 形式携带完整请求 URL，bot token 嵌入路径中。新增 `redactedError` 包装器，格式化时抹掉 token
- **OneBot 适配器**: 使用 `WriteMessage` 发送关闭帧导致 `panic("concurrent write to websocket connection")`，改为 `WriteControl` 解决

### 🐛 中间件修复

- **BackpressureBlock 永久堆积修复**: 阻塞在信号量上时不监听 `ctx.Done()`，一旦 maxInFlight 个 handler 卡在不响应 ctx 的 IO 上，后续事件 goroutine 永久堆积直至 OOM。现添加 `select` 双路监听
- **CircuitBreaker 无限震荡修复**: `SuccessThreshold > HalfOpenMaxRequests` 时，半开窗口永远达不到闭合所需的成功数，熔断器在 开↔半开 之间无限震荡。新增启动和热更新时的钳制逻辑
- **重试退避溢出修复**: `BackoffBase * (1<<shift)` 在 attempt 较大时溢出为负值，导致零延迟重试。现钳制到 `BackoffMax`
- **SlowHandler 错误屏蔽修复**: 此前用 `stdCtx.Err() != nil` 判断是否超时，但该错误可能来自父级取消而非本中间件注入的监控 deadline，导致真实业务错误被静默丢弃。现改为检查 `errors.Is(err, DeadlineExceeded) && originalCtx.Err() == nil`

### 🐛 基础设施修复

- **audit/pprof 二次 Close panic 修复**: 多条停机路径（显式 Close 与 defer 清理）先后关闭 `stopCh`，无条件 close 已关闭的 channel 会 panic。新增 `sync.Once` 保护
- **DLQ Close 死锁修复**: `DropPolicyBlockUntilSpace` 生产者持有 `enqueueMu` 阻塞在 channel 发送上，Close 抢不到该锁造成死锁。新增 `closing` 通道先唤醒生产者，再安全 close channel
- **HTTP Server Slowloris 防护**: 零值 `ReadHeaderTimeout` 表示"永不超时"，攻击者可逐字节发送请求头长期占住连接。设置 `ReadHeaderTimeout=10s`、`ReadTimeout=30s`、`IdleTimeout=120s`、`MaxHeaderBytes=1MB`

### 🐛 平台适配器修复

- **Discord handler 叠加泄漏**: `Start` 可被重复调用（重连/重启），旧 handler 未注销导致同一事件被重复分发。`registerHandlers` 返回注销函数列表，`defer` 统一清理
- **Discord send-on-closed-channel 竞态**: `close(eventCh)` 时 discordgo goroutine 可能仍停留在 `send()` 的 select 上，随机选择时可能选中"向已关闭 channel 发送"造成 panic
- **OneBot fetchBotIdentity 时序**: 在 `receiveLoop` 启动前同步调用 `get_login_info`，响应永远无法送达导致每次连接阻塞数秒、`botID` 为空引发自我回复成环
- **Satori quote 解析丢失正文**: 自闭合 `<quote/>` 被 HTML 解析器误认，后续兄弟节点变为其子节点导致整条正文丢失。正则预剥离后再解析
- **Satori XML 注入**: `%q` 用反斜杠转义双引号，XML 不识别该转义，用户输入可提前闭合属性注入任意元素

### 🐛 内置插件修复

- **Cooldown GC 绕过**: 固定 24h GC 提前删除 7 天冷却期的记录，`Allow` 把"键不存在"视为放行。现按 `max(entry.cooldown, maxAge)` 判定回收门槛
- **Admin 权限提升**: 普通 admin（`*:*` 权限即可匹配 `perm.role`）可直接 `/perm role <自己ID> superadmin` 提权。现要求授予 superadmin 必须是 superadmin 本人
- **Job panic 进程终止**: 后台作业未捕获的 panic 直接终止进程。新增 `safeInvoke` 将 panic 转为普通错误
- **Kick --ban 误判**: `len(args) >= 3` 将可选"原因"参数视为永久拉黑开关，照文档操作的用户被意外拉黑。改为显式 `--ban`/`拉黑` 标记
- **Stats 命令 map 无限增长**: 用户消息中的任意 token 被计入命令统计，map 既无淘汰又每 5 分钟整体落盘，可撑爆内存和磁盘。限制 `maxTrackedCommands=1000`、`maxCommandKeyLen=64`
- **Subscription 死锁**: `Subscribe`/`Unsubscribe` 已持写锁后调用 `save()`（内部再取读锁），RWMutex 不可重入导致自死锁。拆分为 `save()`/`saveLocked()`
- **Skill add 返回缺失**: 发送帮助提示后未 `return nil`，继续执行注册流程造成重复操作

### 🔧 HTTP 安全增强

- **HTTP Server 新增超时配置**: `ReadHeaderTimeout=10s`、`ReadTimeout=30s`、`IdleTimeout=120s`、`MaxHeaderBytes=1MB`，防止 Slowloris 攻击

## v1.21.0 (2026-07-26)

### 🚀 新平台适配器：Telegram

- **零外部依赖**: 使用 `net/http` 直接调用 Telegram Bot API，无需第三方 SDK
- **长轮询 + Webhook 双模式**: 默认长轮询（`getUpdates`），配置 `webhook` 块自动切换为 Webhook 模式
- **完整事件映射**: 私聊/群组/频道消息、编辑消息、CallbackQuery、Bot 加入/移除等 → `platform.Event`
- **Sender 全面实现**: 文本、MarkdownV2、图片/音频/视频/文件（URL 直传 + 二进制上传）、内联键盘、消息编辑、删除、Reaction、Typing 指示
- **HelloBot 可用**: 开箱即用，只需 `token` 即可运行

### 🔧 配置与构建

- **config**: 新增 `TelegramConfig`（`token` / `poll_timeout` / `webhook`），`HasChanged` 包含 Telegram
- **setup.go**: 添加 `telegram` factory，按配置自动启用
- **config.example.yaml**: 新增 Telegram 长轮询和 Webhook 两种模式示例

## v1.20.1 (2026-07-17)

### 🔒 SSRF 防护增强

- **附件下载 DNS 级 IP 校验**: `isAllowedDownloadURL` 对域名执行 DNS 解析，检查所有解析结果是否为公网 IP
- **专有 HTTP client**: 引入 `attachmentHTTPClient`，在 dial 阶段二次校验目标 IP，防止 DNS 重绑定攻击
- **重定向安全检查**: 对 3xx 跳转目标同样执行 `isAllowedDownloadURL` 校验

### 🧠 AI 插件改进

- **SkillRegistry 命名空间隔离**: 由全局 `name→Skill` 改为 `ownerID+name→Skill` 复合主键，避免用户之间的技能名冲突
- **命令参数安全过滤**: `executeRealCommand` 对 LLM 生成的参数做 ASCII 可打印字符校验，防止命令注入
- **ToolAllowlist 配置**: 新增 `tool_allowlist` 配置项，显式控制哪些命令自动暴露为 AI 工具
- **ToolRegistry 并发安全**: 新增 `sync.RWMutex` 保护，消除 Setup 后并发读写的竞态风险
- **会话并发串行化**: 新增 `Session.turnMu`，确保同一会话的对话回合严格串行
- **CleanupExpired 加锁修复**: 清理过期会话时先持有 session 锁再检查 TTL
- **发现时机延迟**: `discoverTools` 从插件 Setup 阶段移至所有插件注册完成后执行
- **配置校验增强**: `temperature`/`top_p`/`max_retrie`s 加载时检查合法范围，`configFloat`/`configInt` 支持 `json.Number`
- **断连修复**: `trigger_cmd` 配置加载简化，消除死分支

## v1.20.0 (2026-06-30)

### 🧩 新 Context 便利方法

- **TryEditMessage** — 编辑 bot 已发送的消息（基于 MessageEditor）
- **TryAddReaction / TryRemoveReaction** — 对消息添加/移除表情回应（基于 ReactionSender）
- **TryDeleteMessage** — 撤回 bot 自己发送的消息（基于 MessageDeleter）
- **TrySendTyping** — 发送"正在输入"指示（基于 TypingNotifier）

## v1.19.0 (2026-06-30)

### 🚀 性能优化

- **SQLite WAL + synchronous=NORMAL**: messagelog & 业务存储启用 WAL 模式和 NORMAL 同步级别，消除 `FlushFileBuffers` 瓶颈（pprof 中占 80ms/20%）
- **auditlog 批量写入**: channel + flushLoop 替代 per-entry goroutine，消除高频 goroutine 创建（pprof 中 272 次/15s）
- **messagelog flush 频率**: 100ms → 500ms，减少写事务频率
- **auto_vacuum**: 新增 `PRAGMA auto_vacuum = INCREMENTAL`，Clear 时自动回收空闲页
- **Future 分配基准测试**: 实测 ~35 ns/op，112 B/op
- **Dispatcher 队列注入基准测试**: 实测 ~4.5 ns/op，0 allocs

## v1.18.0 (2026-06-30)

### 🚀 新特性

- **OutboundDispatcher**: 新增出站任务调度器，`ctx.Reply()` 现在返回 `*future.Future[platform.SendResult]`，提交即返回，发送在后台执行。
  - 同一 Chat 消息严格 FIFO，不同 Chat 并发发送
  - 不阻塞 Handler goroutine（ExecPool 与 SendPool 解耦）
  - 支持三种 Shutdown 语义：Close / Drain / ForceClose
  - 支持 Retry、Timeout、Metrics、Logging 装饰器（sender.Chain）
  - DispatcherHooks 提供完整的发送生命周期观察

- **infra/future**: 新增泛型 Future 类型
  - `Wait(ctx)` / `Result()` / `IsDone()` / `MustWait(ctx)` / `Done()`
  - `sync.Once` 保护，多次 Resolve 安全
  - 零额外 GC 压力

### 🧾 Reply 语义变更

`ctx.Reply()` 由同步发送改为异步提交：

之前：
```go
res, err := ctx.Reply(msg)  // 阻塞直到发送完成
```

之后：
```go
ctx.Reply(msg)               // 提交即返回，发送在后台

// 仍可等待结果：
future := ctx.Reply(msg)
res, err := future.Wait(ctx)
```

**兼容性**: Go 允许忽略返回值，所有 `ctx.Reply(msg)` 调用零修改编译通过。

完整设计文档：[docs/05-performance/OUTBOUND_DISPATCHER_PLAN.md](docs/05-performance/OUTBOUND_DISPATCHER_PLAN.md)

## v1.17.1 (2026-06-29)

### 🔧 修复

- **`middleware/middleware.go` 可读性提升** — 将 `RateLimitTokenBucketWithConfig` 中内联的 120 行分片桶逻辑提取为包级类型和方法（`rateLimitShard`/`rateLimitShards`/`fnv1aHash`/`cleanupIfNeeded`/`getOrCreateLimiter`），主函数缩减至 40 行
- **`latency` 字段改为 `latency_ms`** — 结构化日志字段名明确反映单位为毫秒，避免 `time.Duration` 的 JSON 序列化歧义

### 🔄 变更

- **Metrics 中间件文档完善** — 补充 godoc 说明其与 Logging 的关系（Metrics 是轻量 Debug 版本）

## v1.17.0 (2026-06-29)

### ✨ 新功能

- **用户自定义技能（User Skill）** — 用户可通过 `/ai skill add` 上传 Markdown 注册自己的 Prompt-only Skill，名称自动 `u_` 前缀防冲突
- **两阶段注册流程** — `/ai skill add <名称>` 后，FSM 自动等待用户下一条消息或 .md 附件作为内容，`cancel`/`取消` 可放弃
- **技能提升为系统级** — 管理员可通过 `/ai skill promote` 将用户技能提升为所有用户可见的系统技能（去掉 `u_` 前缀）
- **技能启用/禁用开关** — 用户可独立控制每个技能的启用状态，禁用的技能不注入会话
- **技能调用统计** — 自动记录每个技能的调用次数

### 🔧 修复

- **AI 插件生命周期 context** — 替换 `context.Background()` 为 `lifecycleCtx`，插件关闭时及时取消后台操作（附件下载、总结生成等）
- **`doSummary` 关闭时静默退出** — 插件关闭导致的 LLM 调用取消不再向用户回复错误的总结失败消息
- **技能内联注册换行支持** — `strings.SplitN` 按空格分割 → `strings.Fields` 按任意空白分割，支持换行分隔的 Markdown 内容
- **`/ai cancel` 不再被 FSM 消费** — FSM 检查仅作用于 `@bot`/私聊路径，命令路径不受影响

### 🔄 变更

- **`Skill` 结构体新增 `OwnerID`、`Enabled`、`UsageCount` 字段** — `OwnerID = "system"` 为系统技能，用户 ID 为用户技能
- **`SkillRegistry` 重构为线程安全** — 引入 `sync.RWMutex` 和 `byOwner` 二级索引，支持运行时注册/注销
- **`RegisterSkill` 自动设置 `OwnerID = "system"`** — 向后兼容，外部插件调用不受影响
- **`buildSkillTools` 仅注入系统技能** — 用户技能的子 Agent 无法调用其他用户的技能
- **子命令定义完善** — 所有 `/ai` 子命令补充 Description，`/ai skill add/list/remove/enable/disable/promote/info` 使用嵌套 `SubCommand` 定义
- **配置项新增** — `max_user_skills`（默认 10）、`max_user_skill_prompt_len`（默认 2000）

## v1.16.0 (2026-06-25)

### ✨ 新功能

- **支持 QQ 官方平台 `GROUP_MESSAGE_CREATE` 事件** — 新增 `GroupMessageCreate`、`GroupMemberAdd`、`GroupMemberRemove` 事件类型常量和解析逻辑
- **`MentionsEvent` 接口实现** — QQ 适配器解析消息中的 `mentions` 数组，暴露 `UserInfo.IsSelf` 标记
- **`OnMentionedBot()` / `OnMentionedBotOrNoMentions()` 规则** — 插件可通过规则控制是否响应 @ 机器人的消息，避免 @ 他人时误触发
- **消息日志 `message_mentions` 关联表** — 独立表存储 @ 用户信息，零序列化开销，支持批量查询

### 🔧 修复

- **展示名称使用 `author.username`** — `populateGroupAt` 中 `DisplayName` 从 `author.id`（OpenID）改为 `author.username`（用户昵称）
- **`GROUP_MESSAGE_CREATE` 的 `content` 剥离 `<@id>` 协议编码** — 还原用户实际发送的文本，使 `OnCommand`/`OnRegex` 等规则正常工作
- **`modelToEntry` 补全 `CreatedAt` 字段** — DB 查询返回正确的入库时间

### 🔄 变更

- 所有命令类插件（builtin 9 个 + cmd/bot 12 个，共 46 个注册点）添加 `OnMentionedBotOrNoMentions()` 保护

---

## v1.15.1 (2026-06-25)

### 🐛 修复

- **修改 `log.level` 等无关字段不再导致 Adapter 断连** — 平台热更新监听器仅在 `bot.*` 配置实际变化时触发
- **修改 `sampling_rate` 不再在固定采样模式下打印误报警告** — 仅当采样率值变化时才调用 `SetSamplingRate`
- **修改无关配置不再触发 logger 重初始化** — 仅当 `log.format/console/file/file_path` 变化时才调用 `logger.Init`
- **修改无关配置不再重复推送中间件更新** — retry/dedup/degradation/pprof 均带变化检测栅栏，跳过无操作调用
- **修复 `lastBotCfg` 数据竞争** — 并发 API 请求修改配置时 `lastBotCfg` 读写加锁保护

---

## v1.15.0 (2026-06-25)

### 🔥 全栈配置热更新

所有标记为 `[H]`（即时生效）和 `[H⚠]`（有条件生效）的配置字段现在支持运行时修改，**无需重启 Bot**：

- **中间件结构开关** — `middleware.recover`、`logging`、`metrics` 等）改为运行时通过 `Bridge.GetMiddlewareConfig()` 检查，`config.yaml` 中开关变化即时生效
- **白名单热读** — `auth.whitelist` 增删用户即时生效（无需重启）
- **日志级别/时间格式** — `log.level` / `time_format` 修改后即时生效
- **日志输出格式** — `log.format` / `console` / `file` / `file_path` 支持热更新（自动关旧文件、建新 writer）
- **重试配置** — `retry.*` 全部支持热更新
- **限流/去重参数** — `rate_limit.burst`、`dedup.max_size` / `default_ttl` 修改后即时生效
- **慢处理监测** — `slow_handler.enable` / `threshold` 每次请求热读
- **反压** — `backpressure.limit>0` 启用，`<=0` 关闭（limit 值本身因固定 semaphore 保持创建时值）
- **自适应降级** — `degradation.*`（除 `recovery_interval` / `delay_queue_size`）下一监控周期生效，`monitor_interval` 支持 ticker 重建，`strategy` 运行时读取
- **分布式追踪** — `tracing.include_event_detail` 运行时开关；`sampling_rate`（仅自适应模式）即时生效
- **pprof 参数** — `auto_profile` / `profile_interval` / `profile_duration` / `enable_mutex` / `enable_block` 运行时生效

### 🔄 平台适配器热替换（SyncPlatforms）

`Bot.SyncPlatforms(desired map[string]Adapter)` 支持运行时**增、删、改**平台适配器：

- **增** — `registry.Register()` + `Start()`，其他平台不受影响
- **删** — `registry.Remove()` + `Stop()`，平滑断开连接
- **改** — `registry.Replace()` + Stop 旧 + Start 新，连接零停机切换
- 重建 `adapterSnapshot` 原子替换，热路径零锁读取
- `Bot.Stop()` 自动关闭所有热替换的适配器

### 🧩 模块化重构

- **`cmd/bot` 拆分为独立 Go 模块** — 创建 `cmd/bot/go.mod`（module `github.com/KomeiDiSanXian/remilia/cmd/bot`），插件重型依赖隔离在子模块
- **`go.work`** 增加 `cmd/bot` 和 `examples/httpclient-demo`
- **提取单平台工厂函数** — `platformFactories()` / `buildDesiredAdapters()` / `registerPlatforms()` 供热更新 listener 复用
- **`config.example.yaml` 热更新标注** — 每字段 `[H]` / `[H⚠]` / `[R]` 标记

### 🧪 测试

- **新增 6 个测试文件/函数**：Bot.SyncPlatforms（5 测试）、AdaptiveSampler（6 测试）、Bridge 扩展、Degradation MonitorInterval/Strategy、SetIncludeEventDetail、Logger SetLevel/SetTimeFormat、Pprof UpdateConfig
- **pprof 测试改用动态端口** — `net.Listen("127.0.0.1:0")` 消除并行端口冲突
- **修复时序敏感断言** — engine shutdown / retry sleep 测试放宽并行下界
- **修复 zerolog 全局状态污染** — logger 测试 `saveZerologState` + `t.Cleanup`
- **`-race` 全量通过** — 91 个包零 data race 警告

### 📝 配置文档

- `config.example.yaml` 和 `cmd/bot/config.default.yaml` 完整标注每个字段的热更新能力

---

## v1.14.1 (2026-06-25)

### 🐛 修复

- **修复 `config.Watcher` 未启动导致热更新不生效** — `cmd/bot/main.go` 创建并启动 `config.NewWatcher("config.yaml")`
- **统一日志前缀** — `[bot]` → `[remilia]`（4 个文件）

---

## v1.14.0 (2026-06-25)

### 🏗️ 配置系统重构

- **配置结构重组** — 所有平台相关的配置归入 `bot.<platform>` 下：
  - `server` → `bot.qq.webhook`（`webhook` 和 `token_manager` 也已归入 `bot.qq`）
  - `concurrency` → `middleware.backpressure`（同时更名为 `backpressure`）
- **删除 BigCache 残留字段** — 移除 `WebhookConfig` 中 7 个死字段（`DedupEnable`、`Shards`、`LifeWindow`、`CleanWindow`、`MaxEntrySize`、`HardMaxCacheSize`、`MaxEntriesInWindow`）
- **删除 `ServerConfig` 类型** — `Host`/`Port`/`ShutdownTimeout` 合并到 `WebhookConfig`
- **统一配置默认值模式** — 所有平台 Config 使用指针接收者 `setDefaults()`，在构造函数中调用
- **`${VAR}` 环境变量替换支持** — `loadRaw()` 中加入 `os.ExpandEnv`，YAML 中的 `${VAR}` 语法现在可用
- **修复 `getEnvInt` 解析失败回退问题** — 非数值环境变量不再返回 0，而是回退到默认值

### 🎯 中间件配置化

- **配置驱动中间件注册** — `Recover`/`Logging`/`Metrics`/`Auth`/`Dedup`/`Backpressure`/`SlowHandler` 现在根据配置的 `enable` 标志和参数注册，而非硬编码无条件注册
- **热更新增加 Enable 检查** — `RateLimit.Enable`/`Dedup.Enable`/`Degradation.Enable` 现在在热重载时被检查，禁用的中间件不再推送更新

### 🔧 平台层修复与增强

- **修复 `discord.InteractionsAdapter.Stop()` session 泄漏** — 未调用 `session.Close()`
- **修复 `discord.InteractionsAdapter` send-on-closed-channel 竞态** — 移除冗余的 eventCh 关闭
- **修复 `qq.Adapter.Start()` nil eventCh 静默成功** — 改为返回错误
- **统一 `SendError` 包装** — 所有 5 个平台的 `Send()` 现在都返回 `platform.SendError` 结构化错误
- **QQ 平台补齐 `ReactionSender` + `MessageDeleter`** — 通过 OpenAPI 实现表情表态和消息撤回
- **`safeInvoke`/`safeDispatch` 去重** — 移除 4 个平台中相同的包装函数，直接调用 `platform.SafeDispatch`
- **移除未使用的字段** — `qq.Adapter.wg`、`discord.GatewayAdapter.ctx`

### 🔄 命名变更

- `middleware.ConcurrencyLimit()` → `middleware.Backpressure()`
- `middleware.ConcurrencyPolicy` → `middleware.BackpressurePolicy`
- `ConcurrencyDrop/Block/TryWait` → `BackpressureDrop/Block/TryWait`
- `config.ConcurrencyConfig` → `config.BackpressureConfig`
- `config.TokenConfig` → `config.TokenManagerConfig`

### 🧹 其他清理

- 清除所有 YAML 配置文件中的 `vX.Y.Z+` 版本标记
- 同步 `config.default.yaml` 与 `config.example.yaml`
- 更新所有示例和测试文件以匹配新配置结构

## v1.12.4 (2026-06-22)

### 🛡️ CI 稳定性修复

- **修复 `ExecProfile.ShouldPool` 数据竞争** — 栈分配固定数组替代共享 `snapshotBuf`，消除多 goroutine 并发排序的数据竞争
- **修复 `TestEngineShutdownWithPendingEvents` 时序依赖** — channel 同步替代 `assert.Eventually` 等待 goroutine 调度
- **修复 `TestHealthChecker` 超时** — `waitBotRunning`/`waitBotHealthy` 超时从 3s 提升至 10s
- **`addMatcher` 自动推导 `hasHandler`** — 直接设置 `Handler` 字段的场景自动标记 `hasHandler`
- **测试代码使用标准 API** — 统一使用 `Handle()` 而非直接赋值 `Handler` 字段

## v1.12.3 (2026-06-22)

### 🚀 性能优化

- **过滤无 Handler 匹配器** — `hasHandler` atomic 标记在 sortedCache 构建时排除无 Handler 匹配器，5K 匹配器场景吞吐量从 10K 提升至 3M msg/s
- **ExecProfile 预分配缓冲区** — `snapshotBuf` 复用消除热路径 `make()` 分配，GC 从 3181 次降至 5 次/10s
- **ExecProfile demoted 快速路径** — 已确认的快 Handler 跳过排序，`ShouldPool` CPU 占比从 20.54% 降至 1.48%

### 📝 文档

- 重写 README，更新特性列表和架构图
- 删除已归档设计文档和过时代码审查报告
- 修复文档中的 `logrus` → `zerolog` 引用
- 新增 `docs/05-performance/PERFORMANCE_REPORT.md`

### 🧪 Benchmark 修复

- 修复无限压力模式 semaphore 无效问题
- Drain 等待从 3s 扩展至 30s
- 延迟测量修正为 `time.Since(ev.Timestamp())`
- 添加 P50/P95/P99 百分位延迟统计

## v1.12.2

### 🛡️ 稳定性修复

- 修复所有 `-race` 检测到的数据竞争（platform/qq/adapter、plugin/infra_container、core/engine/exec_profile 等）
- 修复 bot 重启、健康探针、适配器生命周期超时
- 修复 sidecar 二进制未正确 gitignore

### ✨ 新功能

- 管理 API：配置深拷贝、健康检查调优
- Dashboard 全面 UI 重构：侧边栏、Toast、骨架屏、表单、权限管理
- Tauri 桌面壳：启动选择、按需 sidecar

### 🔧 其他

- 更新 GitHub Actions 到最新大版本
- 修复 golang.org/x/net CVE

## v1.12.1

### 🐛 修复

- 为 scheduler、admin、pluginctrl、css、coc、dnd 等插件添加 DryRun 副作用保护

## v1.12.0

### ✨ 新功能

- 新增插件：RPG 骰子系统、COC 7th 规则、D&D 5e 规则、BiliBili 客户端增强
- Bangumi API 客户端添加自定义 DNS 和代理支持
- Minecraft 服务器状态查询支持 mcsrvstat.us 回退
- 所有社区插件添加命令定义（Description/Usage/Examples）
- ping、status、info 等内置命令添加定义

### ⚡ 优化

- MergeIter + tempManager RCU 重构
- 无中间件的 handler 缓存到 compiledHandlers

## v1.11.0

### ✨ 新功能

- 多模态输入支持（图片、音频附件）
- AI 工具分类管理

### 🛡️ 安全修复

- 修复 AI 插件 SSRF 漏洞
- 修复多个数据竞争问题
- 修复 goroutine 泄漏和 double body close

### 🐛 修复

- 插件注册超时处理改进
- 多项插件 panic 和数据正确性修复

## v1.10.x

### v1.10.3

- 改进 OEM 数据刷新逻辑，添加签名头验证

### v1.10.2

- 增强 Bot 上下文（botName），改进系统提示词构建

### v1.10.1

- 优化循环和字符串拼接（client、image 模块）

### v1.10.0

- **统一 HealthNode 树模型**：summary/full 视图、kind 推导、增加 godoc

## v1.9.0

### ✨ 新功能

- **健康检查全面增强**：APIProbe headers/acceptStatus/MaxSeverity、HealthDetailer 接口、分组响应、adapter/token 健康详情
- AI 技能系统：注册、执行、自动发现
- 新增插件：CSS、ISS、Weather（含 API Probe 健康检查）

### 🐛 修复

- AI GORM session 存储在 DryRun 期间跳过（避免 nil DB panic）

## v1.8.0

### ✨ 新功能

- **AI 插件工具调用**：子命令重构、工具超时、统计追踪
- **Skill 系统**：注册和执行框架
- **自动发现**：SkillProvider 自动发现
- AI 工具：ACL 检查、反垃圾状态、审计日志查询
- `ProcessPlatformEventSync` 支持

## v1.7.0

### 🔧 重构

- **Phase 0 插件管理器重构**：Manager 拆分、注册统一、Scope 清理
- Service[T] 直接返回 T（不再返回 error），锁争用优化，ExportAs 弃用
- 替换所有已弃用的 RegisterMultiple/Smart/Atomic 调用

### ✨ 新功能

- **AI 聊天插件**：多供应商支持、工具调用
- 插件容器启动后冻结

## v1.6.x

### v1.6.5

- DryRun Logger 在依赖推断期间抑制插件 INFO 日志

### v1.6.4

- DryRun SetupContext 提供真实 goroutineMgr，无需插件检查 ctx.DryRun

### v1.6.3

- 为 scheduler/sendqueue/subscription 添加 DryRun 保护

### v1.6.2

- nil Matcher 作为 noop 处理，防止 DryRun nil 指针解引用

### v1.6.1

- noopRegistryWriter 返回 noopMatcher 避免 DryRun panic
- 替换 reflect.TypeOf 为 reflect.TypeFor
- Makefile Windows 兼容

### v1.6.0

- **三色 DryRun 依赖推断**：类型解析、循环检测、计时日志
- WASM 插件配置管理和生命周期集成
- 依赖注入容器添加值变更通知
- 蓝绿部署 draining 追踪
- EventBus 和 DI 上下文支持

## v1.5.0

### ✨ 新功能

- **WASM 插件运行时（ABI v2）**：wazero 沙箱、TLV 序列化
- 多语言插件支持：TinyGo、Rust、C
- 限流/超时/安全约束沙箱
- 35 个集成测试
- Showcase 7 个 WASM 命令演示
- 跨语言插件开发文档

### 🔧 其他

- QQ 平台 Markdown/ARK 模板消息
- 被动回复限制和过期
- 追踪和 Metrics 中间件集成
- Ping 插件

## v1.4.0

### 🔧 重构

- 中间件拆分为子包
- 插件文件标准化命名

### ✨ 新功能

- pprof 性能分析配置和验证
- Superadmin 角色和权限增强
- LevelDB 数据持久化迁移
- DryRun 模式跳过 I/O 操作
- CircuitBreaker/DedupFilter 状态持久化
- SQLite 消息日志
- Kubernetes 部署配置

## v1.3.x

### v1.3.4

- 删除已弃用的 MustAs/TryAs/GetPlugin
- 取消导出 Get/MustGet
- Service/TryService 自动追踪

### v1.3.3

- 删除 plugin.Must/Try
- 标记 Get/MustGet 为内部使用

### v1.3.2

- 弃用 legacy Must/Try/Get/MustGet
- 推荐 Service/TryService 和 Scope.Subscribe

### v1.3.1

- PluginScope 资源追踪
- ServiceProxy 防过期依赖
- 状态迁移管线

### v1.3.0

- **Matcher 级 per-channel 阻塞**替代 Per-Channel Engine

## v1.2.x

### v1.2.6

- Showcase 拆分为 8 个文件

### v1.2.5

- Router 使用优先级排序规则 + Handle 回调

### v1.2.4

- FSM 作为内置 Router 优先级，非策略规则

### v1.2.3

- 移除 builtin/conversation（由 core/fsm 替代）

### v1.2.2

- FSM 生命周期修复
- i18n 持久化修复
- 数据竞争修复

### v1.2.1

- Router + EngineManager 组合
- 共享 ExecPool
- Showcase FSM 演示

### v1.2.0

- **FSM 有限状态机引擎**
- **Adaptive Router 策略路由**
- **WASM 跨语言插件**
- **Per-Channel Engine**
- LevelDB 键值存储
- 自动回复插件
- 命令前缀自定义

## v1.1.0 (2026-05-07)

### 🛡️ 稳定性与正确性修复

- ExecProfile 懒初始化数据竞争修复
- Context matcher 跨 goroutine 竞争修复
- Matcher.GetSource 锁缺失修复
- ExecPool Drain/Submit 竞争窗口修复
- regexCache 数据竞争修复
- 熔断器配置竞争修复
- SimpleDedup goroutine 泄漏修复
- LRU 驱逐 bug 修复
- AI 插件文本编码修复
- 超长堆栈截断修复

## v1.0.0

### 🎉 初始发布

Remilia 是一个现代化、高性能、易于扩展的多平台聊天机器人框架。

#### ⚠️ 注意事项

- **Telegram 和 WeChat 适配器**为骨架实现，暂不可用于生产环境
- 要求 Go 1.26+
- 许可证：MIT
