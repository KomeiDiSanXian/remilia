# v2 跨版本兼容性矩阵

<<<<<<< HEAD
> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20；跟踪 #649/#652/#653/#672/#673/#674/#676/#677/#679/#683/#685/#686/#687/#688/#689/#690/#691/#692/#699）
=======
> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20；跟踪 #649/#652/#653/#672/#673/#674/#676/#677/#679/#683/#685/#686/#687/#688/#689/#690/#691/#692/#700）
>>>>>>> fix/node-scope-id-700

本文把 v2 的跨版本兼容承诺落为**可执行矩阵**：每种持久化/线协议格式的读取、写入、升级、降级/回滚与弃用规则，以及对应的 golden fixtures 和测试。实现必须与 [v2 架构约束](architecture.md) 一起阅读；v2.0 前预发布数据与 v1 迁移兼容的边界见 [v2 预发布兼容性策略](pre-release-compatibility.md)；测试规范见 [testing.md](testing.md) 与 [acceptance.md](acceptance.md)。

> **预发布说明（#679）**：v2.0.0 尚未发布；2.0 前 beta/RC/nightly/dev 快照产生的数据格式不保证与 2.0 兼容，除非在 [pre-release-compatibility.md](pre-release-compatibility.md) 或本矩阵中明确列为保留迁移路径。v1 数据迁移兼容（`cmd/remilia-import`、`AllowLegacyPlaintext` 等）独立保留。

通用原则：

- **只增不改**：已发布的 wire/持久化字段语义不变；新字段必须可选或带默认值，旧读取方忽略未知可选字段。
- **已知记录必须带当前 schema**：v2 已知 namespace 的记录必须带当前整数 `schema_version`；缺少字段或 `schema_version=0` 的预发布记录不再按 legacy 0 读取，返回 typed 缺失/不兼容错误并保留原始字节。
- **未来版本 fail closed**：当前二进制不认识的更高版本必须返回 typed error，**保留原始字节**，不得覆盖、删除或静默重置；备份/恢复/迁移同样拒绝并保持目标不变。
- **不做隐式降级**：向下写旧格式、跳过迁移校验或忽略版本号都不被支持；需要回滚时由包管理器/备份工具显式拒绝不兼容目标。
- **弃用仅针对已发布别名**：只有 2.0 起正式发布的配置/API 别名才建立弃用窗口（至少保留一个 minor 并告警）；未发布的预发布别名已在 2.0 前移除（§4）。

## 1. 格式矩阵

| 格式 | 当前版本 | 读取/兼容规则 | 未来版本/损坏行为 | 写入与降级/回滚 | 测试与 fixtures |
|---|---|---|---|---|---|
| 事件 wire（`event.Event`） | `event.SchemaVersion = 1` | schema `1` 解码并校验最小字段；缺少 schema 报 `event.ErrMissingSchema` | `>1` 返回 `event.ErrUnsupportedSchema`；不做猜测 | 写入固定 `1`（`Marshal` 将 0 填当前版本）；旧二进制拒绝新版本，无降级写入 | `compat/testdata/golden/event_v1.json`、`event_future_v2.json`；`compat` golden 测试、event 单测 |
| 出站信封（`egress.Envelope`） | `egress.SchemaVersion = 1` | schema `1` 校验类型/payload/必填字段；`EnvelopeForEvent/Effect` 始终写 `1` | 缺失或 `>1` 返回 `egress.ErrUnsupportedSchema` | 只写当前 schema；降级场景由旧二进制显式拒绝 | `egress_envelope_v1.json`、`egress_envelope_future_v2.json`；`compat` golden 测试、egress 单测 |
| spool WAL（`spool/wal` 帧） | 帧头 `version = 1` | 帧 `magic/version/length/crc32c/payload` 校验通过后重放；已提交水位由 `commit.json` 持久化 | 未来 version 返回 `wal.ErrUnsupportedVersion`（并包裹 `wal.ErrCorrupt`）；损坏/撕裂尾按既有恢复语义处理且不改写有效帧 | 只追加 version 1 帧；旧二进制打开新版本失败并保留文件字节 | `wal_record_v1.bin`、`wal_record_future_v2.bin`；`compat` golden 测试、`spool/wal` 契约/故障测试 |
| 备份归档（`.rbk` manifest） | `backup.SchemaVersion = 1` | 读取校验 magic/帧结构/sha256/组件清单/manifest schema `1`；状态 payload 逐条经 `state/schema` 校验 | 未来 manifest schema 返回 `backup.ErrUnsupportedVersion`；组件中未来/损坏状态记录返回 typed schema 错误；verify/decode/restore 失败且目标不被覆盖 | 只写 manifest schema `1`；`backup create` 遇到不兼容状态记录仍保留原字节并在 manifest `state_schema_issues[]` 与输出中报告，供修复/升级后重建 | `backup_v1.rbk`、`backup_future_v2.rbk`；`compat` golden 测试、`backup` 归档测试、`cmd/remilia/backup_649_test.go` |
| 账号状态记录（`state/schema` 已知 namespace/key 形状） | 按 namespace/key 的当前版本：多数 `1`；`ai.kb` 文档（key `doc:` 前缀）为 `2`、索引（`idx:` 前缀）为 `1`；必须显式 `schema_version` | `state/schema` 按**完整记录 namespace 与 key 形状**解析（账号键 `tenant/platform/account` 前缀之后的逻辑 namespace；不做末尾路径段剥离）：`fsm`、`scheduler`、`jobs`/`job`、`ai.session`、`ai.policy`、`ai.budget`、`ai.quota`、`ai.kb`（`doc:` v2 / `idx:` v1）、`interaction` 的 `approval:` 审批记录 v1、`connector:<name>` 的 `cursor` v1；必须带当前支持范围内整数 `schema_version`（KB 文档仅显式 `schema_version=1` 可由 `MigrateScopes` 工具迁移，缺失 0 不兼容）；预发布 schema 0（缺字段或 0）拒绝并保留原字节。插件子命名空间（如 `<account>/my.ns/ai.kb`、`<account>/my.ns/fsm`、`<account>/plugin/...`）与未知 namespace/key 形状不按核心规则校验。显式 N/A：`fsm-end` 为十进制 tombstone 字符串；`qos` 使用 `schema` 字段；`identity`/`permission`/`acl` 等当前无 `schema_version` 字段 | 缺失/0 返回 `schema.ErrMissingSchemaVersion`（`*schema.Error`）；超过该 namespace/key 支持上限返回 `schema.ErrFutureVersion`（`*schema.Error`，`Supported` 为对应上限，例如 KB 文档为 2）；JSON 损坏/非整数版本返回 `schema.ErrCorrupt`；核心解码器返回各自 typed `Err*Incompatible`/`Err*Corrupt` 且保留原字节 | 新写入写各自当前版本（KB 文档写 `2`）；`state/migrate` 在写入目标前检查源/目标（并预先校验源 schema，避免缺失/未来/损坏源创建目标），遇到缺失/未来/损坏记录拒绝且不写目标；`backup create` 报告 `state_schema_issues`，`verify`/`decode`/`restore` fail closed | `ai_session_future_v99.json`、`ai_knowledge_document_v2.json`、`ai_knowledge_index_v1.json`、`ai_knowledge_future_v99.json`、`fsm_session_future_v99.json`；`compat` golden 测试、各组件 `*_649_test.go`/`*_672_test.go`、`state/schema/schema_672_test.go`、`state/migrate/schema_649_test.go`、`cmd/remilia/persistence_672_test.go` |
| 插件运行时状态（`Manifest.StateSchemaVersion` / `external_plugins[].state_schema_version`） | builtin/native：`0` = 未版本化插件状态模式、`N>0` = 版本化 JSON 记录；WASM/外部：仅 `0` | `0` 保持原始 `Get/Put/Delete` 语义（正式支持的未版本化插件状态模式，不是 schema-0 迁移，#679）；`N>0` 时记录必须是 JSON 对象并带整数 `schema_version`，`0` 视为 legacy，`N` 当前版本；旧于 `N` 时调用 `Descriptor.MigrateState` 钩子并 CAS 写回；WASM/外部 `state_schema_version > 0` 在 Manifest/Registry/WASM loader/pkgmgr/`external_plugins` `--check` 阶段显式拒绝（`plugin.ErrStateSchemaMigrationUnsupported`，#676） | 未来版本/无迁移钩子/迁移失败/损坏 JSON 返回 `plugin.ErrStateSchemaIncompatible` 或 `plugin.ErrStateSchemaCorrupt` 并保留原字节/TTL；WASM 非零声明在加载/安装/更新前拒绝且不触碰已有状态字节；`Get`/`List`/`Put`/`CAS`/`CASWithTTL`/`Delete`/`DeleteIf` 对已存在未来版本记录一律 fail closed（即使 `DeleteIf`/`CAS` 传入未来字节作为 `old`，#674） | 只写 `schema_version == Manifest.StateSchemaVersion`（WASM 只能 `0`）；`Put`/`Delete` 在写入前读取校验，`CAS`/`CASWithTTL`/`DeleteIf`/`Delete` 通过后端 CAS/条件删除关闭并发窗口（所有官方后端 memory/file/sqlite/encrypted/redis 实现 `TTLCAS`/`CondDelete`）；无 `CondDelete` 的自定义后端与 `Put`（`state.Store` 无带条件 Put）存在文档化的 read-then-write 残余窗口；pkgmgr 拒绝签发 schema>0 的 WASM manifest，并在目标 manifest schema 低于当前安装记录时拒绝 update/rollback（`ErrRuntimeStateIncompatible`），同 schema 升级/回滚正常 | `plugin/state_schema_649_test.go`、`plugin/state_schema_674_test.go`、`plugin/state_schema_676_test.go`、`plugin/wasm/schema_676_test.go`、`plugin/pkgmgr/schema_676_test.go`、`plugin/pkgmgr/schema_649_test.go`、`plugin/namespace_650_test.go`；`plugin.lock` 与 `StateSchemaVersion` 参与签名 manifest 哈希 |
| 入群验证码挑战状态（`builtin/verifycode`，namespace `verifycode`，key `pending:<chat>:<user>`） | 无 `schema_version`；JSON 字段 `chat_id`/`user_id`/`code`/`attempts`/`expires`，可选 `punished`（bool，零值 `omitzero` 不写入） | 旧记录缺少 `punished` 按 `false` 读取；未知 JSON 成员按 `jsonx` 契约忽略；记录字段必须与 key 一致且 `code`/`expires` 有效，否则返回 `verifycode.ErrCorrupt` 并保留原字节 fail closed；`enabled=false`（配置或 `/verify off` 持久化）时门禁不读取状态、忽略遗留 pending 挑战且不产生尝试/惩罚/错误/指标/审计，`state.Get` 故障也不阻塞普通消息或 `/verify` 命令 | 损坏/字段不一致记录不删除、不放行（审计/日志/`gate_failures_total` 报告）；过期记录使用 `DeleteIf` 条件清理，清理失败返回 `verifycode.ErrStorage` 并保留字节；读取/写入/CAS/删除失败均 fail closed；`verifycode.ErrStorage`/`ErrConflict`/`ErrPunish` 实现 `Retryable() bool` | 只追加可选 `punished` 字段，既有字段语义不变；旧二进制忽略未知可选字段（删除失败窗口可能重复惩罚但不会放行）；达到上限先 CAS 持久化 `Attempts`，惩罚成功后 CAS 写入 `punished=true`，最后 `DeleteIf` 条件删除；验证码正确也仅在条件删除成功后回复成功；`/verify off` 先持久化 `enabled=false` 再按 `pending:` List 快照 `DeleteIf` 条件清理（不误删并发替换的新挑战），`/verify on` 启用前条件清理关闭期间遗留挑战 | `builtin/verifycode/regression_691_test.go`、`builtin/verifycode/regression_692_test.go`、`builtin/verifycode/regression_699_test.go`（memory/file/sqlite 故障注入 + Redis `REDIS_URL` env-gated），重启/恢复与并发 `-race` 测试 |
| 插件包管理器状态（`plugin/pkgmgr` state） | `StateSchema = 1` | 必须明确 `schema: 1`；预发布 `schema: 0`/缺字段拒绝，不再兼容读取；记录含 `state_schema_version`（安装/快照） | `schema: 0`/`schema > 1` 返回 `pkgmgr.ErrInvalidConfig`；损坏/缺字段拒绝 | 只写 schema 1；更新/回滚快照保留 `StateSchemaVersion`，不兼容目标被拒绝 | `pkgmgr_state_v1.json`、`pkgmgr_state_future_v99.json`；`compat` golden 测试、pkgmgr 测试 |
| 插件 API 版本（`plugin.APIVersion`） | `"v2"` | builtin/native/WASM/pkgmgr/harness 所有来源要求 `api_version` 精确等于 `"v2"`（不允许空、`"v1"`、`"v3"`、大小写/空白/版本号变体）；`source: process` 明确拒绝（`process runtime not implemented (use wasm)`），不导出废弃枚举/哨兵（#679） | 非法版本在 Manifest 校验/注册/加载/索引解析/脚手架校验阶段返回明确错误（`api_version is required` / `unsupported api_version` / `want v2`）；`StateSchemaVersion < 0` 始终拒绝，`SourceWASM` 声明 `StateSchemaVersion > 0` 返回 `plugin.ErrStateSchemaMigrationUnsupported`（#676）；v1 插件 API 与 process 运行时不在 v2 支持范围 | v2 插件不受影响；不支持降级到 v1 API 或同进程协商旧版本 | `plugin/apiversion_652_test.go`、`plugin/wasm/apiversion_652_test.go`、`plugin/wasm/harness/apiversion_652_test.go`、`plugin/pkgmgr/apiversion_652_test.go`、`plugin/manifest_test.go`、`compat` 矩阵 |
| 配置 schema | YAML 字段只增不改 | 未知字段在解析时拒绝（`KnownFields(true)`）；新字段可选或应用默认值；2.0 前预发布别名 `plugins.lang`/`admin.token` 已移除并给出迁移/校验错误 | 非法/未知字段使 `--check`/启动/热加载失败并保留旧配置；不会静默忽略拼写错误 | 已发布别名按 §4 规则告警；未发布别名不建立窗口；需要回滚时使用旧二进制前先确认已用新字段/新备份兼容规则 | `internal/app/config_test.go`、`internal/app/compat_679_test.go`、`cmd/remilia/compat_679_test.go` |
| Node/cluster 插件作用域状态（#677） | 容器无独立版本；内部核心/插件记录沿用各自 schema（scheduler/jobs 等 v1） | file：`<state.dir>/plugin-scope`；sqlite：`<state.dir>/plugin-scope.db`；Redis：前缀 `plugin-state:`；保留 namespace 前缀 `@node/<node-id>/...` 与 `@cluster/...`。启用状态加密时使用独立 `state/encrypted` scope `plugin-state`。备份为 `kind: plugin-scope` 组件（加密 scope `backup:plugin-state`，默认排除，`--include-plugin-scope` 显式包含），restore 校验 `@node/<id>/`/`@cluster/` 作用域 | 与账号状态相同：内部记录的未来/损坏版本 fail closed；未知/损坏密文或旧 key 在 `remilia state reencrypt` 中失败且 `verified=false`；备份 verify/decode/restore 对作用域违规或不可解密记录 fail closed，目标不变 | `remilia state migrate` 与账号共用源/目标后端参数并原子替换+校验插件作用域存储（迁移前预检冲突）；`remilia state reencrypt` 覆盖 Scope `plugin-state` 且报告 `plugin_scope`；doctor/storage inspect 报告 `old_key_records`/`plaintext_records`/`incompatible_records`/`leftover` | `cmd/remilia/plugin_scope_677_test.go`、`cmd/remilia/plugin_scope_inspect_677_test.go`、`backup/plugin_scope_677_test.go`、`internal/app/scopestate_test.go`；Redis 测试在 `REDIS_URL` 未设置时显式 skip |
| Node ID 规范与 node 作用域前缀（#700） | 无新持久化字段版本；`@node/<node-id>/...` namespace 语义收紧 | 显式 `node.id` 必须是 1–128 字节 ASCII `[A-Za-z0-9._-]`，以 ASCII 字母/数字开头和结尾，且不含 `..`；合法 ID 的字面值直接映射 `@node/<node.id>`（安全 ID `node-a`/`node-1`/UUID 布局完全不变，不折叠大小写、不裁剪、不做字符替换）。空/空白/分隔符（`/`、`@`、`\`、`:`）、首尾标点、Unicode、超长等非法 ID 在 `ParseConfig`/`--check`/doctor/启动/热加载/`backup create` 打开任何状态前以 `config: node.id ...` 字段错误拒绝；显式配置空 `node.id`（`""`/`null`）同样拒绝 | 缺失/非法 `node.id` 不再回退到 `node-1` 或做有损清洗后静默映射到其他节点前缀；非法配置在所有入口 fail closed 且不会创建状态目录；没有静默降级到旧清洗行为 | 省略 `node.id`（或 `node: {}`）时由 `applyDefaults` 生成确定性保留回退 ID `_auto-<主机名 UTF-8 的十六进制>`；显式 `node.id` 不能以 `_` 开头，因此自动回退不会与任何显式合法 ID（含 `node-1`）碰撞，且重启恢复到同一 namespace；`doctor` 报告、启动日志与 `backup create` 的 `node-plugin-state` excluded 账号均输出真实生效的 node.id/`@node/<id>` | 迁移说明（预发布数据不自动重映射）：旧版本曾把 `node/a`/`node_a`→`@node/node_a`、`a.`/`a`→`@node/a`、`@node/x`/`_node_x`→`@node/node_x`、仅分隔符→`@node/node-1`。升级前停止节点并人工核对旧 `@node/<old-sanitized>` namespace；可将 `node.id` 改为与旧清洗前缀一致的合法规范 ID（如 `node/a`→`node_a`、`a.`→`a`、`@node/x`→`node_x`）以直接恢复旧记录，或先用 `state migrate`/备份工具显式导出到目标后端再手动迁移 namespace；若旧清洗前缀本身不是合法规范 ID（如首尾 `-`/`_`/`.` 或 `..`）则新二进制不会读取它，必须显式迁移记录后再启动。详见 [架构约束](architecture.md) 与 [v2 迁移手册](../02-user-guides/V2_MIGRATION.md) | `internal/app/scopestate_700_test.go`（碰撞/边界/自动回退/memory/file/sqlite/scheduler 隔离）、`cmd/remilia/node_id_700_test.go`（`--check`/doctor/启动/backup 校验与诊断）、`internal/app/scopestate_test.go`、`cmd/remilia/plugin_scope_677_test.go`；Redis node-scope 隔离测试在 `REDIS_URL` 未设置时显式 skip |
| Permission 共享主体与角色来源（#686/#687） | 无 `schema_version`；沿用既有 key 形态 `user:<usr_...>` / `roles:<usr_...>`（JSON 字符串数组）与 `role:<name>`（`Role` JSON） | 旧数组记录直接读取（忽略空项、写入规范化排序）；旧 `Role` 记录原样读取。`usr_` 主体写操作以共享存储为权威：读取当前集合、合并目标授权/角色后 CAS 写回，空集合用条件删除；角色来源优先级 config > shared > local，config 角色在共享记录陈旧/缺失/损坏/读取失败时保持并忽略冲突共享记录，shared-only 角色仍可刷新/降级/删除 | 损坏的共享授权/角色分配记录返回 `permission: corrupt shared record` 且不覆盖原字节；共享读取/CAS/条件删除失败或取消不修改共享字节与本地缓存；共享角色读取失败/损坏对非 config 缓存 fail closed，配置角色保留 | 不新增 key/字段，不改变账号本地 raw UID 行为；旧版本二进制仍读取同 key 数组/Role 数据；新写入仅在成功 CAS 后更新本地缓存，CAS 冲突有界重试（64 次）后返回明确冲突错误；运行时 `/perm role define` 仍写 `role:<name>`（含共享），重启/重载后 config 同名角色重新优先 | `builtin/permission/regression_686_test.go`、`builtin/permission/regression_687_test.go`（memory/file/sqlite/encrypted + Redis `REDIS_URL` env-gated）、`builtin/permission/regression_598_test.go`；Redis 由 CI service 执行 |
| Redis keys / outbox / dedup 载荷 | 沿用既有 state namespace/键格式与 `egress.Envelope` schema | 状态记录经 `state/schema`；egress 信封经 `egress.SchemaVersion`；node/cluster 插件作用域状态使用 `plugin-state:` 前缀 | 同对应格式；Redis 集成测试在 `REDIS_URL` 未设置时显式 skip | 不新增不兼容键编码；`state/migrate` 对 `connector:<name>` 等既有迁移语义保留；插件作用域 Redis 前缀可由 `--from-plugin-prefix`/`--to-plugin-prefix` 覆盖 | `state/redisstore`、`egress/redis`、`compat` 与各组件测试；Redis/etcd 由 CI service 执行 |
| `effect.Effect` / `transport.Delivery` | N/A — 无独立 `schema_version` 字段 | 由包装格式版本控制（`transport.Delivery` 在 WAL 帧 `version=1` 内；`Effect` 在 egress `Envelope schema=1` 内） | 由外层 frame/Envelope 版本拒绝 | 不单独版本化 | 由 WAL/egress golden 测试覆盖 |

### 1.1 Golden fixtures 契约测试

`compat/testdata/golden/` 提交了上一版本/遗留格式的固定样例；`compat/compat_test.go` 在 CI 中执行：

- 正常：旧版本 payload 加载/迁移成功，原始 fixtures 字节未被读取测试修改。
- 错误：未来版本/损坏记录返回 typed error，原字节/目标数据保持不变。
- 降级/回滚：WAL/backup/event/egress/state 的未来版本被旧读取方拒绝；pkgmgr 拒绝 schema>0 的外部 WASM manifest，并对 legacy 记录回滚到较低 `state_schema_version` 时拒绝。

CI 的 `Test` job 显式运行 `go test -count=1 -race -shuffle=on ./compat`，并随全量 `./...` 覆盖其他格式测试。新增持久化格式或提升版本时必须同时更新矩阵、fixtures 与该包测试。

## 2. 升级与降级/回滚策略

- **预发布升级**：2.0.0 前的 beta/RC/nightly/dev 数据不保证兼容；升级前按 [pre-release-compatibility.md](pre-release-compatibility.md) 重建或使用显式迁移工具。schema 0 / 旧别名 / 旧帧格式拒绝并保留原字节，不静默覆盖。
- **滚动升级（2.0 起）**：先升级节点二进制；旧节点读取旧/当前记录正常，新节点读取已发布历史版本记录并按需迁移；超出当前版本的记录不会被新节点猜测，也不会被旧节点覆盖。
- **状态迁移**：`remilia state migrate` 在写入目标前检查源/目标 schema；遇到未来/损坏记录返回 `*schema.Error`，源/目标均不被修改。迁移本身按原始字节复制，读取方负责惰性升级。
- **Node ID 与插件作用域 namespace（#700）**：升级前先核对 `node.id` 是否满足规范（ASCII 字母/数字/`._-`，首尾字母数字，无 `..`，≤128 字节）；非法配置在 `--check`/doctor/启动/备份前 fail closed，不会静默清洗成其他节点前缀。省略 `node.id` 使用确定性保留回退 `_auto-<hex>`（不可被显式配置占用）。历史预发布数据若来自旧有损清洗前缀，按格式矩阵中 #700 迁移说明显式核对/迁移记录后再升级，不存在自动 namespace 重写。
- **备份/恢复**：`remilia backup create` 不丢弃不兼容记录，而是在 manifest `state_schema_issues[]` 和 stderr 警告中报告；`verify`/`decode`/`restore` 对任何未来/损坏状态记录 fail closed，且 restore 不写目标。恢复前请升级二进制或修复/移出问题记录。
- **插件更新/回滚**：外部 WASM 插件当前无状态迁移 ABI，签名 manifest 的 `state_schema_version > 0` 在 `plugin install/update/rollback` 材料化/解析阶段被拒绝（`ErrIntegrity` 保留 `plugin.ErrStateSchemaMigrationUnsupported`），不会安装/升级到不可迁移状态；`update` 拒绝目标 manifest 声明更低 `state_schema_version` 的降级；`plugin rollback` 对 legacy 记录在主动记录的当前 runtime state schema 高于目标快照时返回 `ErrRuntimeStateIncompatible`，不修改活动版本/配置/lockfile/制品。同 schema（WASM 即 schema=0）的升级/回滚不受影响。
- **插件回滚后恢复**：目标快照保存 `state_schema_version`、artifact、manifest、配置和 lockfile；回滚目标 manifest 同样必须通过外部 WASM schema=0 校验，legacy 快照中含 schema>0 manifest 会被拒绝。若插件已按新 schema 写过磁盘状态，旧版本二进制不得直接读取，必须恢复兼容状态或使用显式迁移。

## 3. 插件/resource 兼容契约

- `Manifest.APIVersion` 与 `plugin.APIVersion`（`"v2"`）必须严格相等；`Manifest.Validate` 与 `Registry.Register` 对所有 source 一致执行，WASM loader、pkgmgr 索引 manifest 与 harness 加载器复用同一常量/校验。
- `Manifest.StateSchemaVersion` 是插件运行时状态的目标版本：`0` 表示未版本化遗留插件（保持旧 `Context.State` 行为）；`>0` 仅支持内置/原生 Go 插件，记录采用 JSON 对象 + 整数 `schema_version` 并通过 `Descriptor.MigrateState` 迁移旧记录；外部 WASM 插件因无 guest 迁移钩子而不支持 `>0`，在 Manifest 校验/Registry/WASM 加载/`external_plugins` 配置/`--check`/pkgmgr 一致显式拒绝（`plugin.ErrStateSchemaMigrationUnsupported`），保留已有状态字节且不加载 guest。pkgmgr 将 `state_schema_version` 写入签名 manifest、`external_plugins` 与包状态记录，保证签名哈希与运行期重建一致。
- 状态 namespace 拥有权（#650/#673）：内置/核心 namespace 保留，插件必须声明拥有的 namespace；native/builtin/WASM 的 `Context.State` 都经拥有权视图访问，跨插件/核心访问返回 `plugin.ErrStateNamespaceForbidden` 并写 `plugin.state.denied` 审计；备份恢复校验 `wasm/<account>/<plugin>` 与 `plugin/<plugin>` 作用域。核心保留 namespace 表包含 `fsm`、`fsm-end`、`scheduler`、`qos`、`state`、`cache`、`rebuildable`、`plugin`、`wasm`、`connector`、`identity`、`permission-import`、`doctor`（及其前缀）；Manifest 校验、Registry、pluginlint 与 Host 访问视图一致拒绝（#673 含 `qos` 的持久化配额状态与核心/保留表漂移测试）。交互共享状态空间 `interaction` 仍需由插件声明/共享规则约束。
- 插件状态写入的未来版本保护（#674）：`StateSchemaVersion = N > 0` 时，已存在记录的 `schema_version > N` 对 `Put`/`CAS`/`CASWithTTL`/`Delete`/`DeleteIf` 均返回 typed `plugin.ErrStateSchemaIncompatible` 且不修改原始字节/TTL；损坏记录返回 `ErrStateSchemaCorrupt`；`N=0` 保持未版本化原始行为。官方后端通过 `TTLCAS`/`CondDelete` 做读取校验+条件提交（无 TOCTOU 窗口），`Put` 因 `state.Store` 无带条件 Put 保留文档化读取后写入窗口，需由插件升级持有者或备份/恢复约束避免并发混用旧/新 schema。

## 4. 弃用策略与兼容清单（#653/#679）

### 4.1 已移除的预发布别名与未发布窗口

`plugins.lang` 与 `admin.token` 从未在 v2 正式版本发布，且不是 v1 配置键；v2.0 前已移除别名与告警，不为未发布别名建立任何移除窗口。现在：

- `plugins.lang`：`--check`/启动/热加载直接报 `config: plugins.lang was removed before v2.0; use plugins.i18n`。
- `admin.token`：YAML 严格字段校验拒绝未知字段 `token`；请改用 `admin.tokens` 显式 `{name, role}` 规则（`admin.tokens` 为 2.0 起的正式格式）。
- 预发布 v2 其余清理项（`source: process` 枚举/plumbing、schema-0 reader/golden、`RMEDIAC1` 显式迁移限定、fileoutbox legacy commit、cassette legacy fingerprint、control v1 route aliases）的决策、owner 与验证见 [pre-release-compatibility.md](pre-release-compatibility.md) §4。

### 4.2 保留的 v1/历史迁移兼容路径（带 fixture/测试、owner 与移除条件）

| 兼容路径 | 保留原因 | Owner | 验证（fixture/测试） | 移除条件 |
|---|---|---|---|---|
| `cmd/remilia-import` v1 数据导入 | v1→v2 一次性迁移工具：只读 v1 SQLite/LevelDB，写当前 v2 格式 | distribution / migration | `cmd/remilia-import/legacy_test.go`、`msglog_test.go`、`state_guard_647_test.go`、`regression_566_test.go` | v1 迁移窗口结束后另行公告移除 |
| `secret/backup` 包 | 生产 `cmd/remilia/state_reencrypt.go` 的旧备份重加密路径仍使用；生产新建/校验/恢复统一走 `backup` 包（`.rbk`） | distribution / security | `secret/backup/migrate_test.go`、`cmd/remilia/state_reencrypt_test.go` | 旧 `secret/backup` 文件格式确认无人使用，且 `state reencrypt` 迁移路径移除时；需保留 `backup.ReencryptFile` 覆盖 |
| `AllowLegacyPlaintext` 读取策略 | 显式安全降级：读取启用加密前明文状态；新写入始终加密 | state / security | `state/encrypted/encrypted_test.go`、`state/migrate/migrate_test.go`、`cmd/remilia/backup_test.go` | 历史明文数据过保留期且所有账号完成密文重加密后 |
| 旧 dedup key 格式（`event.MakeDedupKey`/`MakeFallbackDedupKey`） | 与 v1 去重 key 字节格式一致，保证 v1 迁移数据/历史 spool 去重与回放 | event / runtime | `event/event_test.go` `TestMakeDedupKeyFormatCompatible`（legacyDedupKey golden） | v1 去重数据与历史 spool 过保留期且确认无重放需求后 |
| `plugin.APIVersion` 仅 `"v2"` | v2 明确不支持 v1 插件 API；`source: process` 仅保留显式文字拒绝而非死枚举/哨兵 | plugin | `plugin/manifest_test.go`、`plugin/wasm/wasm_test.go`、`plugin/trust/policy_security_test.go`、`tools/pluginlint` 测试 | 未来 v3 API 通过新 major 发布时 |
| `RMEDIAC1` / `media.encrypt_key` 显式迁移工具 | 仅用于显式 `media.encrypt_key` + `remilia media rekey` 迁移预发布媒体缓存；新配置走 `media.encryption`/`RMEDIAC2` | media / distribution | `media/keyring_rekey_test.go`、`cmd/remilia/media_rekey_test.go`、`internal/app/media_encryption_test.go` | 预发布缓存完成 rekey 且 `encrypt_key` 在正式发布流程中下线后 |

已删除：无生产调用者的 `internal/app/secrets_backup.go`（`CreateStateBackup`/`RestoreStateBackup`）、`secret/backup.Snapshot/Restore` 以及未使用的 `state.ErrCASMismatch`；由此消除 `secret <-> state` 环。备份当前格式与恢复说明见 [BACKUP.md](../04-operations/BACKUP.md) 与 [SECRETS.md](../04-operations/SECRETS.md)。

## 5. 相关文档

- [v2 预发布兼容性策略与 v1 迁移兼容清单](pre-release-compatibility.md)
- [v2 架构约束](architecture.md)
- [v2 插件开发指南](plugin-development.md)、[v2 插件 API](plugin-api.md)
- [v2 迁移手册](../02-user-guides/V2_MIGRATION.md)、[快速开始](getting-started.md)
- [WASM 运行时](../06-plugins/WASM_RUNTIME.md)、[插件包管理器](../06-plugins/PACKAGE_MANAGER.md)
- [故障排查](../02-user-guides/V2_TROUBLESHOOTING.md)