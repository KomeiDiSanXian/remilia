# 备份、恢复与跨后端状态迁移（`remilia backup` / `remilia state migrate`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20）

本文说明 `remilia backup create|verify|restore` 与 `remilia state migrate` 的归档格式、
一致性保护、加密、原子性、冲突策略与运维步骤（#428）。这些命令操作 v2 `state.Store`
中的账号状态与本地媒体缓存，并覆盖 node/cluster 插件作用域状态（`plugin-scope` /
`<state.dir>/plugin-scope` / `<state.dir>/plugin-scope.db` / Redis `plugin-state:`，#677）；
平台凭据、配置文件与对象存储媒体不在归档范围内。

## 1. 前提与安全边界

- 同一账号同一时间只应由一个节点持有租约。备份/恢复/迁移在读写前会通过租约后端保护：
  - `--lease-protected`：抢占并续约账号租约 `account/<tenant>/<platform>/<account>`，结束后释放；
    若租约已被其它节点持有则失败。
  - `--offline`：显式离线模式（操作者确认节点已停止）；不会长期持有租约，但仍会探测并拒绝
    被其它节点持有的账号租约。`ha.lease.backend: memory` 是进程本地租约，离线模式没有跨进程
    所有权可探测，操作者必须确保节点已停止。
  - 未显式指定模式（auto）：对可外部协调的租约后端按 `--lease-protected` 处理；memory 租约
    只在当前进程内获取/释放，不能发现其它进程，生产停机操作仍建议显式 `--offline`。
  - `--offline` 与 `--lease-protected` 互斥（用法错误退出码 2）。任何模式遇到活跃租约都会
    干净失败，不修改源/目标。
  - 操作期间续约失败或租约被其它节点抢占时，命令立即取消操作上下文、停止读写并返回
    typed `lease: ownership lost`（`lease.ErrLeaseLost`）；续约、释放与关闭租约后端的
    错误都会反映到最终结果，不会被静默忽略。租约丢失后的重试必须重新获取租约。
- 默认只读/只写指定目标，不启动 runtime、不消费 spool、不发送平台消息。
- 所有命令错误输出使用配置 `SecretValues()` 脱敏；归档 manifest、日志与错误不包含密钥材料或
  状态明文（启用备份加密时）。
- 退出码统一：`0` 成功，`1` 运行/校验/doctor 失败，`2` 用法/参数错误。

## 2. 归档格式与 Manifest（schema 1）

`remilia backup create` 产出单文件流式归档，magic 为 `REMILIA-BACKUP-V1\n`，随后是帧：

1. `manifest` 帧（JSON header 行 + manifest JSON）；
2. 按 component ID 排序的 `component` 帧（JSON header 行 + payload 原始字节）；
3. `end` 帧（JSON，含组件数与 `manifest + 全部 payload` 的滚动 sha256）。

每帧 header 记录类型、长度与 sha256；`end` 帧后不允许尾部数据。截断/尾部多余字节/帧校验和
不匹配/组件缺失或多余/记录数不符/不支持的 manifest 版本都会返回非零退出码与可操作错误。

manifest 主要字段：

| 字段 | 说明 |
|---|---|
| `format` / `schema_version` | `remilia.backup` / 当前 `1`；不兼容版本返回 `unsupported manifest version` |
| `created_at` | UTC 创建时间 |
| `tool` | distribution/framework/commit 版本信息；`tool.framework_version` 用于恢复兼容性 gate（#766） |
| `source.backend` / `source.state_format` | 来源状态后端（`memory/file/sqlite/redis`）与状态格式（`state/v1`） |
| `accounts` | 排序后的账号 key 列表（`tenant/platform/account`） |
| `components[]` | 组件 id、name、kind（`state`/`media`/`rebuildable`/`plugin-scope`）、account（`plugin-scope` 组件为空，节点级）、payload 格式（`state-jsonl/v1` 或 `media-jsonl/v1`）、记录数、字节数、sha256、默认排除/显式包含标记、组件级加密元数据 |
| `excluded[]` | 因默认策略未包含的组件及原因/显式开启 flag（含 `node-plugin-state`/`cluster-plugin-state` 与 `--include-plugin-scope`） |
| `unknown_namespaces[]` | #650：不在已知 namespace 声明表中的记录（格式 `<account>/<logical-namespace>`），仍按通用 `state` 组件包含并输出 warning；不静默丢弃 |
| `state_schema_issues[]` | #649/#701：create 扫描到的缺失/未来版本、空/非对象或损坏状态记录（namespace/key/schema_version/supported/reason）；原始记录保留，verify/decode/restore 会 fail closed 拒绝 |
| `encryption` | 顶层加密摘要：`enabled`、算法、作用域列表与 key id 列表（只含 key id，不含密钥值） |

状态组件 payload 为逐行 JSON：未加密时 `schema:0` 行含 `namespace/key/value(base64)/expires_at`；
启用备份加密时每行是 `schema:1` 的独立信封密文（复用 #429 `secret/envelope`：AES-256-GCM、
key id、nonce、scope 与指纹，scope 为 `backup:<account>`；媒体为 `backup:media`；
`plugin-scope` 组件为 `backup:plugin-state`）。记录按
namespace/key 排序；空值保持非 nil 空切片语义；TTL 以 `expires_at` 绝对时间保存，恢复/迁移时
丢弃已过期记录并保留未来过期时间。媒体组件逐行保存安全相对路径（拒绝 `..`、绝对路径、盘符/
ADS、反斜杠、NUL 与空段）、mode 与 base64 数据。

状态记录在恢复/校验时还会按 `state/schema` 按完整 namespace/key 形状检查版本（#649/#672/#679）：已知记录 `fsm`、`scheduler`、`jobs`/`job`、`ai.session`、`ai.policy`、`ai.budget`、`ai.quota`、`ai.kb`（文档 key `doc:` 当前 `schema_version: 2` / 索引 key `idx:` 当前 `1`）、`interaction` 的 `approval:` 审批记录、`connector:<name>` 的 `cursor` 游标；缺少 `schema_version` 或 `schema_version=0` 的预发布记录不再按 legacy 接受，与空/空白/非对象（`null`/数组/数字/字符串）及未来版本或损坏 JSON 一样在 `backup create` 中记录到 `state_schema_issues[]` 并输出 `warning: state schema mismatch ...`，**原始字节仍写入归档**；`verify`/`decode`/`restore` 对它们返回 typed schema 错误且不写目标（restore 保持目标原状）。插件子命名空间（如 `<account>/my.ns/ai.kb`、`<account>/my.ns/fsm`）及 `@node/...`/`@cluster/...` 插件作用域记录不按核心规则误判；tenant 为 `plugin`/`wasm`/`connector`/`@tenant` 的规范账号记录仍按逻辑 namespace 校验（#702）。修复/重建预发布或损坏记录后重新创建归档即可。

## 3. 组件分类与默认排除

状态 namespace 属于账号作用域（runtime 通过 `state.Scoped` 加上 `<account>/` 前缀）；归档保留
原始 namespace 以保持租户/账号隔离。每个状态组件的全部记录都必须位于该组件账号作用域的
`<account>/` 前缀内：其它账号、manifest 未列出的第三方 namespace、裸 namespace 或仅共享前缀
的兄弟账号（如 `default/onebot/100012/...`）在 `backup verify`、`backup restore` 的
memory/file/sqlite/Redis 目标与归档解码阶段一律返回 `backup: account scope violation`
（`backup.ErrScopeViolation`），不会写入目标；`backup create` 也拒绝未按当前账号前缀
作用域化的记录。组件分类：

| 组件 | 来源 namespace（去掉账号前缀后） |
|---|---|
| `fsm` | `fsm`、`fsm-end` |
| `scheduler` | `scheduler*`、`job*`、`jobs*` |
| `permission` | `permission`、`permission-import`、`permission/*` |
| `acl` | `acl`、`acl/*` |
| `rebuildable` | `cache`、`cache/*`、`rebuildable`、`rebuildable/*`（**默认排除**） |
| `plugin-state` | `wasm/<account>/<plugin>/*`、`plugin/<plugin>/*`（#650 默认 scoped）与已知内置插件 namespace（如 `ai.session`/`ai.policy`/`ai.budget`/`ai.kb`、welcome、customcommands、ratelimit、connector 等）；未知 namespace 报告到 `unknown_namespaces` 但归入通用 `state` 包含 |
| `state` | 其余通用账号状态（含未知 namespace；不静默丢弃） |
| `media` | 节点级本地媒体缓存目录 `media.dir`（**默认排除**，独立 kind/media 条目） |
| `plugin-scope` | 节点/cluster 插件作用域状态（独立 kind=`plugin-scope`、account 为空；namespace 限 `@node/<id>/...` 与 `@cluster/...`，**默认排除**，需 `--include-plugin-scope`；组件加密 scope `backup:plugin-state`） |

状态记录同时按 `state/schema` 检查 schema 版本（#649/#672/#679）：已知记录 `fsm`、`scheduler`、`jobs`/`job`、`ai.session`、`ai.policy`、`ai.budget`、`ai.quota`、`ai.kb`（文档 v2 / 索引 v1）、`interaction` 审批记录、`connector:<name>` 游标；缺少 `schema_version` 或 `schema_version=0` 的预发布记录不再按 legacy 接受；空/非对象/损坏 JSON 同样拒绝（#701）；插件子命名空间与 `@node/...`/`@cluster/...` 不误判，tenant 为 `plugin`/`wasm`/`connector`/`@tenant` 的规范账号仍受 schema 校验（#702）。这些记录在 `backup create` 中记录到 `state_schema_issues` 并输出 `warning: state schema mismatch ...`，**原始字节仍写入归档**；`verify`/`decode`/`restore` 对这些记录返回 typed schema 错误且不写目标（restore 保持目标原状）。修复/重建预发布或损坏记录后重新创建归档即可。详见 [v2 兼容性矩阵](../v2/compatibility.md) 与 [预发布兼容性策略](../v2/pre-release-compatibility.md)。

默认归档包含所有账号 `state` 组件；`rebuildable`、本地媒体缓存与节点/cluster `plugin-scope`
状态（`<state.dir>/plugin-scope`、`<state.dir>/plugin-scope.db` 或 Redis `plugin-state:`，
位于账号作用域之外）**默认不包含**，manifest 的 `excluded[]` 会记录原因与开启 flag
（`--include-cache` / `--include-media` / `--include-plugin-scope`）。显式传入对应 flag 时，
才会生成单独的 `rebuildable` / `media` / `plugin-scope` manifest 条目与 payload；
`--include-plugin-scope` 创建的组件 id 为 `node/plugin-scope`、`kind: plugin-scope`、account 为空，
restore 仅恢复 `@node/<id>/...` 与 `@cluster/...` 记录并保留 durable scheduler 作业。
`--include-media` 当前只支持 `media.backend: local`；`media.backend: object` 会明确报错
（对象存储快照不在 #428 范围内）。

- **Node ID 校验与报告（#700）**：`backup create`/`verify`/`restore` 加载配置时校验
  `node.id`（ASCII `[A-Za-z0-9._-]`、首尾字母数字、≤128、无 `..`）；非法/显式空值在打开
  状态或创建归档前失败（`config: node.id ...`），不会静默清洗。合法 ID 逐字映射
  `@node/<node.id>`，`excluded[]` 与 stdout 的 `node-plugin-state` account 及 doctor 报告
  显示真实生效节点 ID；省略 `node.id` 使用保留回退 `_auto-<主机名hex>`（不与显式 ID 碰撞）。
  旧版有损清洗前缀的迁移说明见 [v2 兼容性矩阵](../v2/compatibility.md) #700 行。

## 4. CLI 用法

### 4.1 创建归档：`remilia backup create`

```bash
remilia backup create \
  --config config.v2.yaml \
  --out backup.rbk \
  --offline
# 仅备份一个账号；显式包含可重建缓存与本地媒体：
remilia backup create --config config.v2.yaml --out backup.rbk \
  --account default/onebot/10001 --offline --include-cache --include-media
# 包含节点/cluster 插件作用域状态（@node/<id>/...、@cluster/...）：
remilia backup create --config config.v2.yaml --out backup.rbk \
  --offline --include-plugin-scope
```

| flag | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | v2 配置路径（决定账号、状态后端、租约、加密与媒体目录） |
| `--out` | 必填（或单个位置参数） | 归档输出路径；同目录临时文件 + fsync + rename 原子写出；已存在则拒绝覆盖 |
| `--account` | 全部账号 | 仅备份 `tenant/platform/account`；`plugin-scope` 为节点级独立组件，不随账号过滤拆分 |
| `--offline` / `--lease-protected` | auto | 一致性保护模式（见第 1 节），互斥 |
| `--include-media` | false | 显式包含本地媒体缓存，生成独立 media 组件 |
| `--include-cache` | false | 显式包含 `rebuildable` 缓存状态组件 |
| `--include-plugin-scope` | false | 显式包含 node/cluster 插件作用域状态，生成独立 `plugin-scope` 组件（id `node/plugin-scope`，加密 scope `backup:plugin-state`）；默认在 `excluded[]` 报告 |

失败/取消不会留下半截归档或临时文件；源状态只读。加密由配置决定：当
`secrets.encryption.enabled: true` 且 `encrypt_backups`（默认 true）启用时，使用
`secrets.encryption` 的 keyring/active key 加密每个记录，并把算法/scope/key id 写入 manifest；
密钥值不会写入归档、日志、stdout/stderr 或错误。未启用加密时写出兼容的 `schema:0` 明文归档。

### 4.2 校验归档：`remilia backup verify`

```bash
remilia backup verify --archive backup.rbk --config config.v2.yaml
remilia backup verify --archive backup.rbk --config config.v2.yaml --json
```

| flag | 默认 | 说明 |
|---|---|---|
| `--archive` | 必填（或单个位置参数） | 归档路径 |
| `--config` | `config.v2.yaml` | 加密归档/严格明文策略所需；纯明文归档且未显式传 `--config` 时可在无配置文件下校验 |
| `--json` | false | 输出机器可读校验报告（manifest、组件记录数/加密状态） |

校验覆盖：magic/帧结构、manifest 格式与版本、manifest 帧校验和、每个组件帧的长度与
sha256/记录数、滚动校验和、尾部多余数据；加密组件要求匹配 keyring 并逐行解密校验（错误 key
返回 typed `wrong key`、未知 key id 返回 unknown key、密文损坏返回 corrupt、缺少 keyring 返回
no key）。`components` 缺失/多余、截断、篡改、记录数不符、不兼容 manifest 版本均非零退出并给出
可操作错误。严格策略（启用加密、备份加密开启且 `allow_legacy_plaintext: false`）下，明文归档
被拒绝（`plaintext not allowed`）。

**framework 版本 gate（#766）**：manifest `tool.framework_version` 与当前 `resolvedFrameworkVersion()`
都按 semver 比较；归档 framework 高于当前二进制（较新 major/minor/patch 或同核心正式版高于当前
预发布版）时 `backup verify`、`backup restore`（含 `--dry-run`）与库层 `VerifyReader`/`DecodeReader`
（传入 `VerifyOptions.CurrentFrameworkVersion`）一律 fail closed 返回 `backup: incompatible framework version`
并提示升级 remilia 或使用匹配 framework 版本，不写目标。归档 framework 等于/低于当前版本可读取
（升级后恢复旧归档）；空值、`dev` 或非法 semver 视为未知版本放行以兼容本地/历史归档。

### 4.3 恢复：`remilia backup restore`

```bash
# 预演：校验归档并检查目标可为空，不写任何状态/目录/审计文件
remilia backup restore --config config.v2.yaml --archive backup.rbk --dry-run --offline

# 恢复到空目标（默认拒绝静默覆盖），完成后执行校验与 doctor 检查
remilia backup restore --config config.v2.yaml --archive backup.rbk --offline

# 显式覆盖非空目标（审计事件写入 audit 日志）
remilia backup restore --config config.v2.yaml --archive backup.rbk \
  --overwrite --offline --audit-path data/admin-audit.jsonl
```

| flag | 默认 | 说明 |
|---|---|---|
| `--archive` | 必填（或单个位置参数） | 归档路径 |
| `--config` | `config.v2.yaml` | 目标配置；归档账号必须存在且账号 key 匹配，否则拒绝 |
| `--account` | 归档全部账号 | 仅恢复指定账号（`tenant/platform/account`）；节点级 media 与 `plugin-scope` 组件在此模式下不恢复 |
| `--dry-run` | false | 校验归档、执行租约保护、目标非空检查并输出恢复计划；不写目标/目录/审计文件 |
| `--overwrite` | false | 显式替换非空目标（状态/媒体）；写入审计事件；默认目标非空直接拒绝，不静默覆盖 |
| `--offline` / `--lease-protected` | auto | 一致性保护模式，互斥 |
| `--remap-node-scope` | false | `--include-plugin-scope` 归档中的 `@node/<archive-id>/...` 与当前 `node.id` 不同时显式重写为 `@node/<config-node-id>/...`（`@cluster/...` 不变）；默认不匹配直接拒绝 |
| `--audit-path` | `admin.audit_path`（空则 `data/admin-audit.jsonl`） | 覆盖操作的审计 JSONL 路径；若启用 `encrypt_audit` 则逐行信封加密 |

恢复流程：

1. 读取并校验 manifest/版本与 framework 兼容性（较新 framework 归档 fail closed，#766）；按配置
   构造 keyring，检查加密/明文策略；确认归档账号与目标配置
   匹配；在写任何目标前执行租约保护。
2. 完整解码校验归档（错误 key/损坏/截断/缺失组件/作用域违规——包括 manifest 未列出的
   第三方 namespace——都在写目标前失败，对所有目标后端一致生效）。
3. 目标非空检查（每个账号 store 的存活记录；媒体目录文件数；`plugin-scope` 目标存储记录数；
   共享 Redis 仅检查该账号前缀）；非空且无 `--overwrite` 返回 `backup: target is not empty`。
   `--dry-run` 到此输出计划（含 `plugin_scope`）并退出，不创建缺失的 `plugin-scope` 工件。
4. 按账号恢复：通过 `state.Replacer` 原子替换目标作用域（文件后端 staging+journal+rename、
   SQLite 单事务、Redis `MULTI/EXEC`、内存锁内替换），并重新打开目标核对记录数、确定性校验和与
   TTL 语义（永久 vs 过期）。`plugin-scope` 组件（仅在未使用 `--account` 时）通过独立
   `state.Replacer` 原子替换 `<state.dir>/plugin-scope` / `<state.dir>/plugin-scope.db` /
   Redis `plugin-state:` 原始 scope，校验每个记录 namespace 位于 `@node/<id>/...` 或
   `@cluster/...` 并核对记录数/校验和/TTL；durable scheduler 作业随记录保留。归档中的
   `@node/<archive-id>/...` 必须与目标配置 `node.id` 一致，不一致时默认（含 `--dry-run`）
   以 `backup: scope violation` 拒绝且不写目标；确需把旧节点备份恢复到新节点 id 时显式传
   `--remap-node-scope`，仅将 `@node/<archive-id>/` 前缀重写为 `@node/<config-node-id>/`，
   归档包含多个不同 node id 前缀时仍拒绝歧义恢复。媒体组件用
   staging+journal 原子替换目标目录；媒体非空默认拒绝，`--overwrite` 审计后替换。归档只写
   目标账号作用域与节点级 `plugin-scope`/media 作用域，共享 Redis 拒绝非账号前缀 namespace
   （`plugin-scope` 使用 `plugin-state:` 前缀）。
5. 若指定 `--overwrite`，向审计日志追加 `backup.restore.overwrite` 事件（动作、归档路径、账号、
   result、错误摘要；失败时尽量记录 failure；不写密钥值），随后运行 `remilia doctor` 离线检查；
   doctor 存在 fail 项时命令非零退出。doctor 仅读取恢复后的配置/状态。

恢复写入目标状态存储时仍遵循 `secrets.encryption`（`state/encrypted`）：目标启用状态加密时
明文记录会重新按目标账号 scope 与 active key 封装；归档加密与状态加密相互独立，均由配置 keyring
保护。

## 5. 跨后端状态迁移：`remilia state migrate`

```bash
# 预演：检查源/目标冲突并输出计划，不创建缺失目标
remilia state migrate --config config.v2.yaml \
  --to-backend sqlite --to-dir data/v2/state-next --offline --dry-run

# 把当前配置的 file 后端账号状态迁移到新的 SQLite 根目录
remilia state migrate --config config.v2.yaml \
  --to-backend sqlite --to-dir data/v2/state-next --offline

# 指定来源后端与 Redis 前缀/地址
remilia state migrate --config config.v2.yaml \
  --from-backend redis --from-addr redis.internal:6379 --from-prefix state: \
  --to-backend file --to-dir data/v2/state-next --offline
```

| flag | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | 提供账号、默认路径、凭据与加密配置的 v2 配置 |
| `--from-backend` | 配置 `state.backend` | `memory` \| `file` \| `sqlite` \| `redis` |
| `--to-backend` | 必填 | `memory` \| `file` \| `sqlite` \| `redis` |
| `--from-dir` / `--to-dir` | 空（使用配置路径） | file/sqlite 根目录覆盖：file 为 `<root>/<tenant>/<platform>/<account>/state`，sqlite 为 `<root>/<tenant>/<platform>/<account>/state.db` |
| `--from-addr` / `--to-addr` | 空（回退配置 state/spool/lease/outbox 地址） | Redis 地址覆盖 |
| `--from-username` / `--from-password` / `--to-username` / `--to-password` | 空（回退 `ha.lease` 凭据） | Redis 凭据覆盖；任一显式给出即整体生效 |
| `--from-prefix` / `--to-prefix` | `state:` | Redis 账号状态键前缀 |
| `--from-plugin-prefix` / `--to-plugin-prefix` | `plugin-state:` | Redis node/cluster 插件作用域状态键前缀（#677） |
| `--account` | 全部账号 | 仅迁移指定账号 |
| `--dry-run` | false | 只做快照、冲突检测与计划统计，不写目标、不做提交后校验/doctor |
| `--offline` / `--lease-protected` | auto | 一致性保护模式，互斥 |

迁移语义：

- 通过 `state.Exporter` 枚举源 store 所有存活 namespace 与记录（含绝对过期时间），保留原始
  namespace/key/value 序列化、空值、Unicode 与 TTL；共享 Redis 按账号前缀隔离源/目标范围，
  支持 `memory/file/sqlite/redis` 全部后端对。
- **冲突策略（fail-closed）**：目标存在源中不存在的键、同键不同值、同键 TTL 语义不一致
  （永久 vs 过期）时返回 `state/migrate: destination conflict` 并列出 namespace/key 与原因，
  不覆盖、不静默丢弃，源/目标保持不变。错误不包含值内容。冲突策略当前仅支持 `fail`。
- **幂等与恢复**：目标与源完全一致（已迁移/重复执行）时不写入，返回已迁移与 verified；
  目标包含源的部分子集且值/TTL 语义一致（中断后的部分迁移）可安全重跑并原子替换补齐。提交前
  失败、取消或存储错误不会留下半成品新数据（文件 staging+journal 崩溃由下次 Open/ReplaceDir
  恢复；SQLite 事务回滚；Redis 事务不执行）；提交后重新枚举目标核对记录数与确定性校验和及
  TTL 语义，任何记录丢失、值变化或 TTL 语义不一致都会返回 `state/migrate: verification failed`
  并非零退出，绝不输出 `verified=true`。
- 不支持/畸形键布局（例如 Redis 前缀下无 `:` 分隔、空 namespace/key 或非法 `%` 转义）会返回
  `state: unsupported key layout` 并列出键，不静默跳过或猜测。Redis 键布局与 namespace 编码
  见第 7 节：`connector:<name>` 等含冒号 namespace 可跨后端无损往返。
- 迁移完成（非 dry-run）后也会运行 `remilia doctor` 离线检查（当前配置投影），失败非零退出。
- 加密配置：`secrets.encryption` 与 `encrypt_state` 同样作用于源/目标 store；加密源在导出时
  解密、目标启用加密时按目标 active key 重新封装，历史明文按 `allow_legacy_plaintext` 策略
  读取，严格模式遇到历史明文返回 typed `plaintext not allowed`。
- **node/cluster 插件作用域状态（#677）**：`state migrate` 同时迁移 `@node/<id>/...` 与
  `@cluster/...` 记录（含 `@cluster/scheduler/job/...` 等 durable 作业/状态），不因仅迁移账号
  而静默丢失。源/目标位置：file 为 `<from-dir|to-dir 或 state.dir>/plugin-scope`，sqlite 为
  `<from-dir|to-dir 或 state.dir>/plugin-scope.db`，Redis 使用 `--from-plugin-prefix`/
  `--to-plugin-prefix`（默认 `plugin-state:`）；加密 scope 固定为 `plugin-state`。实际写入前先做
  无写入预检（schema/冲突），再以原子 `state.Replacer` 替换目标并验证记录/校验和/TTL；失败
  或冲突时源/目标保持不变。源不存在且目标不存在/为空为 no-op 成功；幂等重跑报告
  `already-migrated plugin_scope`，dry-run 不创建缺失目标。

## 6. 原子性、Journal 与中断恢复

| 对象 | 机制 | 中断/失败行为 |
|---|---|---|
| 备份归档文件 | 同目录临时文件 + fsync + rename；spool 组件临时目录 `remilia-backup-spool-*` | 取消/编码失败清理临时文件与 spool；不生成目标归档；不覆盖已有归档 |
| 文件状态目标（restore/migrate） | staging 目录写入校验后，`<parent>/.<base>.remilia-replace.json` journal 记录 `prepared → old_moved → activated`，原子 rename 切换；旧目标临时改名 `.old-*` | 激活前失败回滚旧目标并清理 stage/journal；崩溃后下一次 `Open`/`RecoverDir`/restore 先按 journal 回滚或完成清理；目标非空检查在恢复之后执行，避免静默覆盖旧目标 |
| SQLite 目标 | 单事务删除/插入 scope 内行，提交前核对行数 | 任何错误/取消/关闭 store 回滚，旧数据不变 |
| Redis 目标 | `MULTI/EXEC` 事务删除 scope 旧键并设置新键（含 PX TTL） | 事务未执行或整体执行；不留下部分目标；集群跨槽事务会失败且不改数据（当前键布局未使用 hash tag） |
| 内存目标 | 锁内构造新 map 后整体替换 | 进程内检查/commit 前失败无副作用 |
| 媒体目录 | 同目录 staging 写入 + `<parent>/.<base>.remilia-media-restore.json` journal 原子换目录 | 失败回滚旧目录并清理；崩溃遗留由下一次 `RestoreMediaDir` 恢复 |

- 文件目标处于 `old_moved` 崩溃窗口时旧目录可能暂时不在配置路径；CLI 在非空检查前调用
  `filestore.RecoverDir` 先回滚/提交 journal，避免把“暂时为空”误判为安全目标。
- 恢复/迁移的原子性作用域是**单个账号目标 store（及节点媒体目录、节点级 plugin-scope 基础
  store）**；多账号 CLI 逐个账号提交，中途中断后已提交账号为完整新数据、未提交账号保持旧数据，
  可使用 `--overwrite` 安全重跑。`plugin-scope` 迁移在任何账号写入前预检冲突，避免其不兼容导致
  账号部分提交。

## 7. 后端特性与已知限制

- **Redis 键布局与 namespace 编码**：键布局为 `<prefix><encoded-namespace>:<key>`。为保证
  含冒号 namespace 可无损反解，namespace 中的 `%` 编码为 `%25`、`:` 编码为 `%3A`；不含
  `%`/`:` 的普通 namespace（如 `fsm`、`acl` 以及账号前缀内的常规路径）保持原布局不变，
  key 原样保留且可以包含 `:`。因此运行时使用的 `connector:<name>`（以及嵌套含冒号
  namespace）在 Redis↔file/sqlite/Redis 备份与迁移中保持原始 namespace/key，可按原
  namespace 读取。非法 `%` 转义、空 namespace/key 或无分隔符的键显式返回
  `state: unsupported key layout`，不静默猜测。旧版本把含冒号 namespace 直接以未编码形式
  写入 Redis 的键无法与 key 内含冒号唯一区分；升级后请在维护窗口删除/重写这些旧键
  （例如删除旧 `connector:<name>` 状态让节点重建游标），不要把旧编码猜测当作迁移结果。
- **Redis 事务**：`ReplaceScope` 使用 `MULTI/EXEC`，要求所有键位于同一 Redis 实例/槽位；当前
  键布局未加 hash tag，Redis Cluster 跨槽事务会返回错误且不产生部分写入。
- **memory 后端**：进程内状态无跨进程持久化；备份/迁移到 memory 只在当前命令生命周期内验
  证路径，恢复命令写入后即随进程结束（`backup restore --dry-run` 与实际 restore 均会输出
  `warning: state.backend=memory is ephemeral ...` 警告，#766）；跨进程持久化请用 file/sqlite/redis。
  memory 租约无法探测其它进程所有权。
- **对象存储媒体**：`media.backend: object` 不进入归档（`--include-media` 明确报错）；对象存储
  备份目标不在 #428 范围。
- **多账号恢复**：非全局跨账号事务（见第 6 节）。

## 8. 兼容性与测试证据

- 公共 API：`state.Store` 契约不变；新增可选 `state.Exporter` / `state.Replacer`、`state.Entry`、
  `state.SnapshotAll` / `SnapshotFiltered` / `ChecksumEntries`，`backup` 包与
  `state/migrate` 包，`internal/app.OpenStateStore` 后端覆盖入口与 `state/filestore.RecoverDir`。
  CLI 新增 `remilia backup ...` 与 `remilia state migrate`，不改动 `remilia-import` /
  `remilia-replay` 行为与参数。
- 配置 schema：不新增必填/可选配置键；复用 `state.*`、`ha.lease.*`、`media.*`、
  `secrets.encryption.*`、`admin.audit_path`。`config.example.yaml` 增加命令示例注释。
- 测试覆盖（详见测试名称）：
  - 单元测试：`backup` 的 manifest/帧校验和/截断/缺失组件/版本/加密错误/路径穿越/记录数/
    大小上限/取消清理/fuzz 种子（`FuzzInspectArchive`、`FuzzDecodeArchive`）；`state` 的
    Exporter/Replacer/TTL/CAS/空值/Unicode 与校验和。
  - 组件契约测试：`state/migrate` 全后端对（memory/file/sqlite/Redis，Redis 未设置
    `REDIS_URL` 时显式跳过）、TTL/空值/Unicode/CAS/DeleteIf、加密与历史明文状态、
    `state/encrypted` 导出/原子替换；`cmd/remilia` 的 file/sqlite/Redis（env-gated）备份
    恢复后端对与组件 round trip。
  - 集成测试：CLI create→verify→restore→doctor（state/fsm/scheduler/permission/ACL/plugin
    state 组件、multi-account scoping、dry-run、overwrite 审计、媒体/cache 默认排除与显式
    包含、加密/错误 key/严格明文策略、state migrate file↔sqlite 与 Redis env-gated）。
  - 系统与故障测试：活跃 file lease 拒绝、offline/lease-protected、损坏/截断归档、错误
    加密 key、非空目标拒绝、目标存储错误、取消清理、文件/媒体 journal 中断恢复、冲突检测、
    幂等重跑、加密/迁移故障注入。
  - 性能与长期稳定性：`BenchmarkBackupArchiveStreaming`（5000 条记录单并发流式写+校验）、
    大规模重复原子写临时文件清理测试；Redis/etcd 服务测试在本地未配置环境时显式跳过，由
    CI services 执行。
- 变异红/绿证据见 [`docs/v2/mutation-validation.md`](../v2/mutation-validation.md) 的 #428 / #535 行。
- 相关运维命令：密钥轮换迁移见 [`remilia state reencrypt`](./SECRETS.md#43-密钥轮换流程remilia-state-reencrypt)；
  本地存储健康检查与离线安全修复见 [`remilia storage inspect|repair`](./STORAGE.md)。
- 兼容性契约与 fixtures 见 [v2 兼容性矩阵](../v2/compatibility.md)；#650 namespace 分类/恢复拥有权测试与 #649 schema 报告/拒绝测试分别在 `cmd/remilia/backup_650_test.go`、`cmd/remilia/backup_649_test.go`、`compat/compat_test.go`；#672 当前 KB v2/索引 v1 与插件子命名空间测试见 `state/schema/schema_672_test.go`、`compat/schema_672_test.go`、`cmd/remilia/persistence_672_test.go`；#677 plugin-scope 迁移/重加密/备份恢复/检查测试见 `cmd/remilia/plugin_scope_677_test.go`、`cmd/remilia/plugin_scope_inspect_677_test.go`、`backup/plugin_scope_677_test.go`（Redis 测试在 `REDIS_URL` 未设置时显式跳过）。
