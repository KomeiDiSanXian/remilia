# v2 预发布兼容性策略与 v1 迁移兼容清单

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20；跟踪 #679）

本文明确区分 **v1 数据迁移兼容**、**v2.0 前预发布数据** 与 **v2.0 起正式发布格式** 三类承诺。跨版本格式矩阵与 golden fixtures 见 [v2 跨版本兼容性矩阵](compatibility.md)；测试与验收要求见 [testing.md](testing.md) 与 [acceptance.md](acceptance.md)。

## 1. 核心原则

1. **v2.0 尚未发布**：仓库中 `v2.*` / `remilia-v2.*` 的 beta、RC、nightly 与 dev 快照均为预发布产物。预发布期间产生的配置、状态、WAL/outbox、媒体缓存、cassette 与本地控制面形态 **不保证与 2.0.0 兼容**，除非在本文件或 [compatibility.md](compatibility.md) 中明确列为保留迁移路径。
2. **预发布数据不作为 2.0 兼容承诺**：升级到 2.0.0 前，运营方必须重新运行 `--check`/doctor；无法兼容的预发布数据应重建、清空或通过本文列出的显式迁移工具迁移。不得静默回退、猜测或覆盖不兼容数据。
3. **v1 迁移兼容单独保留**：`cmd/remilia-import` 与 v1 数据读取路径是独立承诺，不能因为清理预发布 v2 数据格式而移除；保留项必须绑定 fixture/测试、owner 与移除条件。
4. **2.0 起正式格式稳定**：v2.0.0 实际发布的格式（见 compatibility 矩阵）从 2.0 起遵循“只增不改、版本化、fail closed”规则；只有 **已发布** 的公共 API/配置别名才享有弃用窗口（至少一个 minor 并提前公告），不再为未发布别名保留 `remilia v2.x.0` 移除窗口。

## 2. 预发布 v2 数据（2.0.0 前）

以下内容在 2.0.0 前可能不兼容，升级到 2.0.0 前需按发布说明重建或迁移：

- 配置文件中的旧字段/别名（例如 `plugins.lang`、`admin.token`）。
- `state/schema` 已知 namespace/key 形状（`fsm`、`scheduler`、`jobs`/`job`、`ai.session`、`ai.policy`、`ai.budget`、`ai.kb` 文档 `doc:` v2 / 索引 `idx:` v1、`ai.quota`、`interaction` 的 `approval:`、`connector:<name>` 的 `cursor`）缺少 `schema_version`（schema 0）的记录；2.0 读取方返回 typed 错误并保留原始字节，不再按 legacy 0 静默升级。
- 插件包管理器状态（`plugin/pkgmgr`）schema 0 记录。
- `effect/fileoutbox` 8 字节 legacy commit 帧（无提交时间戳）；2.0 仅接受 16 字节 commit 帧，短帧按损坏帧恢复（未提交效果可能按 at-least-once 重放）。
- `cassette` 旧版请求指纹；旧磁带需要重新录制。
- `control` 的 v1 风格单段账号路径别名（FSM/Jobs）；2.0 只接受规范三段账号路径。

对不兼容预发布数据的统一处理：返回可识别的 typed 错误或明确校验错误；保留源字节不静默覆盖；backup/migrate 对未知/缺失版本 fail closed。

## 3. v1 数据迁移兼容（保留，独立于预发布 v2 策略）

| 保留路径 | 用途/原因 | Owner | 验证 | 移除条件 |
|---|---|---|---|---|
| `cmd/remilia-import` | 只读导入 v1 SQLite `bot.db`、`messagelog.db` 与 LevelDB (`welcome`/`customcommands`/`autoresponder`) 到当前 v2 格式；v1 源文件字节不变 | distribution / migration | `cmd/remilia-import` 单元/集成/fixture 测试（`legacy_test.go`、`msglog_test.go`、`state_guard_647_test.go`） | v1 迁移窗口结束并另行公告；不得在 #679 清理中删除 |
| `state/encrypted` `AllowLegacyPlaintext` | 显式安全策略：允许读取启用加密前已存在的明文状态，新写入始终加密；可由配置关闭并 fail closed | state / security | `state/encrypted/encrypted_test.go`、`state/migrate/migrate_test.go`、`cmd/remilia` reencrypt/backup 测试 | 所有账号完成重加密且历史明文保留期结束后 |
| `event.MakeDedupKey` / `MakeFallbackDedupKey` 既有格式 | 与 v1 去重 key 字节格式保持一致，保证 v1-migrated 去重/回放语义 | event / runtime | `event/event_test.go` `TestMakeDedupKeyFormatCompatible` | v1 去重数据与历史 spool 保留期结束后 |
| `secret/backup` legacy 记录迁移 | 仅由 `remilia state reencrypt` 等显式迁移工具读取/重加密旧 `secret/backup` JSONL；新建/校验/恢复走 `backup` (`.rbk`) | distribution / security | `secret/backup/migrate_test.go`、`cmd/remilia/state_reencrypt_test.go` | 旧 `secret/backup` 文件格式确认无人使用且 reencrypt 迁移路径移除时 |
| 插件 API 仅 `"v2"` | 明确不支持 v1 插件 API/进程插件运行时；`source: process` 在 Manifest 校验阶段显式拒绝（`process runtime not implemented (use wasm)`） | plugin | `plugin/manifest_test.go`、`plugin/wasm/wasm_test.go`、`pluginlint` 测试 | 未来 v3 API 通过新 major 发布时 |

v1 插件兼容仍按 `AGENTS.md` 不提供；v1 进程插件需改写为 WASM 或 native 插件。

## 4. #679 预发布兼容项决策表

| 项目 | 决策 | 理由/迁移路径 | Owner | 验证/证据 |
|---|---|---|---|---|
| `plugins.lang` | **移除** | 仅来自预发布 v2 示例名，不是 v1 配置键；`plugins.lang` 直接报 `config: plugins.lang was removed before v2.0; use plugins.i18n`，无弃用告警窗口 | distribution / config | `internal/app/compat_679_test.go`、`cmd/remilia/compat_679_test.go`、`cmd/remilia/config_test.go` |
| `admin.token` | **移除** | 预发布 v2 单 token 字段，v1 无 admin API/token；配置改用 `admin.tokens` 显式 `{name, role}`；移除 `AdminConfig.Token`、`control.Config.Token` 与 legacy 参数，`--check`/doctor/control/CLI 统一拒绝未知字段 | distribution / control / doctor | `internal/app/compat_679_test.go`、`cmd/remilia/compat_679_test.go`、`control/control_test.go`、`control/auth_test.go`、`doctor/doctor_test.go` |
| 未发布别名的弃用告警框架（`ConfigDeprecation` / `remilia v2.9.0` 窗口） | **移除** | 不为未发布别名建立 2.0 兼容义务；告警框架待有正式发布别名时按 2.0 规则重建 | distribution / config | `internal/app/compat_679_test.go`、`cmd/remilia/compat_679_test.go` |
| `SourceProcess` / `IsolationProcess` / `ErrProcessNotImplemented` | **移除导出值与 plumbing，保留显式文字拒绝** | v1 插件 API 不支持；删除死枚举/哨兵及 trust/pluginlint/lockfile 中的 process 分支；Manifest.Validate 对 `source: process` 仍返回 `process runtime not implemented (use wasm)` | plugin / trust | `plugin/manifest_test.go`、`plugin/wasm/wasm_test.go`、`plugin/trust/policy_security_test.go`、`tools/pluginlint` 测试 |
| v2-only namespace schema-0 reader 与 golden fixture（`fsm`、`scheduler`、`job`/`jobs`、`ai.session`、`ai.policy`、`ai.budget`、`ai.kb` 文档/索引、`ai.quota`、`interaction` approval、`connector:<name>` cursor、`pkgmgr`） | **移除** | v1 导入器只写当前格式，不依赖这些 v2 JSON schema；缺失 `schema_version`（0）返回 typed 不兼容/缺失错误并保留字节；删除 `*_legacy_v0` golden fixtures（#672 新增的当前 KB 文档 v2 / 索引 v1 golden 保留）；KB 仅保留显式 `schema_version=1` → 当前版本 scope 迁移工具（非 schema-0） | state / fsm / scheduler / job / ai / plugin | `compat/compat_test.go`、`compat/schema_672_test.go`、`state/schema/schema_649_test.go`、`state/schema/schema_672_test.go`、`state/migrate/schema_649_test.go`、`fsm/schema_649_test.go`、`scheduler/schema_649_test.go`、`job/schema_649_test.go`、`ai/schema_649_test.go`、`ai/schema_672_test.go`、`builtin/ai/schema_649_test.go`、`plugin/pkgmgr/schema_649_test.go` |
| 插件运行时 `StateSchemaVersion=0`（未版本化插件状态模式） | **保留** | 这是 2.0 起正式支持的插件状态模式，不是 schema-0 迁移；`N>0` 仍严格校验版本并走 `MigrateState` | plugin / pkgmgr | `plugin/state_schema_649_test.go`、`plugin/pkgmgr/schema_649_test.go` |
| `RMEDIAC1` / `LegacyKeyID` / `media.encrypt_key` | **保留但限定为显式预发布迁移工具** | 仅 `media.encrypt_key` + `remilia media rekey` 路径读写/迁移旧缓存；新配置使用 `media.encryption` 写 `RMEDIAC2`。不作为 2.0 新写入格式或预发布数据兼容承诺；文档/配置提示迁移到 keyring | media / distribution | `media/keyring_rekey_test.go`、`cmd/remilia/media_rekey_test.go`、`internal/app/media_encryption_test.go`、`doctor` 旧 key 检查测试；移除条件：预发布缓存完成 rekey 且 `encrypt_key` 在正式发布流程中下线后 |
| fileoutbox `legacyCommitPayload`（8 字节 commit） | **移除** | v1 无该帧格式；2.0 只接受 16 字节 commit 帧；8 字节帧按损坏帧恢复并重写日志（at-least-once 可能重放） | effect / fileoutbox | `effect/fileoutbox/extra_test.go`、`outbox_fuzz_test.go` |
| cassette `legacyRequestFingerprint` | **移除** | v1 无 cassette；旧预发布磁带需重新录制；只按当前指纹匹配，miss 走配置策略 | replay / cassette | `cassette/issue605_test.go`、新增 legacy 指纹拒绝回归测试、`docs/04-operations/REPLAY.md` |
| control v1 route aliases（FSM 单段转义账号、Jobs 单段账号/读取别名） | **移除** | v1 无 admin API；2.0 只支持规范三段账号路径 `/api/v1/.../{tenant}/{platform}/{account}/...`；旧路径返回 404/400 | control | `control/writeapi_test.go`、`control/jobs_test.go`、`docs/02-user-guides/WRITE_API.md`、`docs/02-user-guides/API_SERVER.md` |

## 5. 2.0 起正式版本策略

- 2.0.0 发布时写入 [compatibility.md](compatibility.md) 的格式成为稳定契约；之后只做向后兼容的增量变更。
- 需要变更持久化/线协议时提升对应 `schema_version`，旧版本读取方必须 fail closed 并保留原始字节；新写入方提供显式迁移或拒绝降级。
- 配置与公共 Go API 只增不改；已发布别名的弃用至少保留一个 minor 并带明确移除窗口；未发布别名不建立窗口。
- 发布前必须通过完整的兼容矩阵 golden fixtures、组件契约测试与迁移/回滚验证。
