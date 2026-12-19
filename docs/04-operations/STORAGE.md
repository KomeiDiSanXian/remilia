# 统一存储检查与修复（`remilia storage inspect|repair`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文说明 v2 本地存储的统一只读诊断与离线安全修复命令（#558）。它复用既有的
`spool/wal.Inspect`、`effect/fileoutbox.Inspect`、`filestore.Inspect`、
`sqlitestore.InspectFile` 与 `redisstore.Inspect`，不替代 `remilia backup/restore`、
`remilia doctor` 或 `remilia state migrate`。

## 1. 只读检查：`remilia storage inspect`

```bash
remilia storage inspect --config config.v2.yaml
remilia storage inspect --config config.v2.yaml --account default/onebot/10001 --json
```

| flag | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | v2 配置；决定账号、各后端路径与 Redis 地址/凭据 |
| `--account` | 全部账号 | 仅检查指定 `tenant/platform/account` |
| `--json` | false | 稳定 JSON 报告（无时间戳/无原始值，重复执行字节一致） |
| `--repair` | false | 执行文档化安全恢复（见第 3 节；也可用 `remilia storage repair`） |
| `--offline` / `--lease-protected` | auto | 仅 `--repair` 使用；一致性保护模式（互斥） |
| `--audit-path` | `admin.audit_path` 或 `data/admin-audit.jsonl` | 修复变更/失败审计日志路径 |

检查严格只读：不打开写句柄、不创建目录/临时文件/审计文件、不截断/压缩/重写日志；
`inspect` 前后所有文件内容哈希保持不变（SQLite 以 `mode=ro&immutable=1` 只读打开）。
输出**不包含状态/事件/效果的原始值或密钥材料**，仅包含计数、偏移/状态、路径与脱敏错误。

每个账号报告以下 bucket（JSON 固定字段；`status` 取 `healthy` / `warning` / `error` /
`absent` / `not_applicable`）：

- `wal_spool`（`ha.spool.backend: wal`）：WAL `wal.log` 记录数/已提交/pending/字节/下一个
  seq、`truncated`（尾部撕裂）、`corrupt`（中间帧损坏/commit 损坏）、压缩遗留
  `wal.log.tmp`/`wal.log.bak`、`history/*.jsonl` 文件数/字节/撕裂尾；
- `file_outbox`（`ha.outbox.backend: file`）：`outbox.log` 字节、效果/提交/pending、
  `corrupted`（损坏帧）、`truncated`（撕裂尾）、压缩遗留 `outbox.log.compact-*`；
- `filestore`（`state.backend: file`）：快照文件数/namespace/条目/过期条目/损坏快照、
  ReplaceScope journal 状态（`journal_present`/`journal_valid`/`journal_phase`）、孤儿
  `.state-*.tmp`、sibling `.stage-*`/`.old-*` 与 journal 临时文件；
- `sqlite`（`state.backend: sqlite`）：`PRAGMA integrity_check` 结果、`schema_ok`、
  总行数/存活行数/namespace 数；
- `redis_state`（`state.backend: redis`，omitempty）：仅 `SCAN` 指定账号前缀统计 key/
  namespace 数与无法解析的旧键布局数量，不读取值。

退出码契约（`inspect` 与 `repair` 共用）：

| 退出码 | 含义 |
|---|---|
| `0` | healthy（体检无 warning/error；修复后验证通过） |
| `3` | warning（存在撕裂尾/孤儿临时文件/stage/待恢复 journal 等可恢复告警，无 error） |
| `1` | error（中间帧损坏、损坏快照/journal、SQLite integrity 失败、读失败、修复失败或租约拒绝） |
| `2` | 用法/参数错误 |

运行中的账号出现尾部 `truncated` 属于正常追加窗口，只报 warning；只有停机后确认才应修复。
SQLite 以 immutable 快照读取主库文件（不读取未 checkpoint 的 WAL，也不创建 `-wal/-shm`），
请按维护窗口/快照语义理解；WAL/outbox/filestore 在活跃追加期间读取的是某一时刻的只读快照。

## 2. JSON 报告

顶层字段：`schema`、`repair`、`status`（`healthy|warning|error`）、`healthy`、
`warnings`、`errors`、`accounts[]`；账号项包含 `account`、`status`、`wal_spool`、
`file_outbox`、`filestore`、`sqlite`、可选 `redis_state`、`warnings[]`、`errors[]`。
各 bucket 内嵌 `status`、可选 `before_status`、`changed`、`actions[]`、`error`。
所有数组按稳定顺序输出；不包含当前时间或随机字段，因此相同磁盘状态重复运行输出字节一致。

## 3. 安全修复：`remilia storage inspect --repair` / `remilia storage repair`

```bash
# 预演检查后，在停机窗口修复
remilia storage inspect --config config.v2.yaml --json
remilia storage inspect --config config.v2.yaml --repair --offline \
  --account default/onebot/10001 --audit-path data/admin-audit.jsonl
```

修复只执行已文档化的安全恢复，不改变存储格式，不做破坏性重写：

| bucket | 允许的安全恢复 | 拒绝/不处理 |
|---|---|---|
| WAL spool | 恢复压缩中断的 `wal.log.bak`/`.tmp`、截断尾部撕裂记录、截断 `history/*.jsonl` 无换行结尾的撕裂尾行；随后重新打开验证 | 中间帧损坏/commit 损坏返回 typed `wal.ErrCorrupt` 且不改写日志 |
| 文件 outbox | 通过既有 `Open` 恢复流程重写/压缩日志（保留可恢复效果，跳过损坏帧并记录）、清理 `outbox.log.compact-*` 临时文件 | 不发送效果；不手工改写有效帧 |
| filestore | 按 ReplaceScope journal 回滚或提交、清理遗留 `.stage-*`/`.old-*`/`.state-*.tmp`/journal 临时文件，重新打开并核对目录无损坏 | 损坏快照文件或损坏 journal 直接拒绝修复，不覆盖/删除旧数据 |
| SQLite | 仅检查；`integrity_check` 失败报告 error | 不执行隐式修复/覆盖；请从备份恢复或用 `state migrate` |
| Redis state | 仅只读统计 | 不执行删除/改写 |

所有权与审计：

- `--repair` 在写入前必须通过账号租约保护：`--lease-protected` 持有并续约租约；
  `--offline` 为操作者确认停机并探测可协调活跃租约；默认 auto 对可协调租约按
  lease-protected 处理。另一个活跃 owner 持有时拒绝且不写任何文件。
- 修复完成后重新检查所有 bucket，报告反映修复后状态；若仍有残留 warning/error 则以对应
  非零退出码返回。无告警的重复 repair 为 no-op，不修改文件、不追加审计。
- 发生实际修复或失败时向审计日志写入 `storage.repair`（`result=success|failure`，
  启用 `encrypt_audit` 时加密）；错误文本经配置秘密脱敏。未引入额外的 pre-repair 备份文件：
  通过 before/after 重检与 journal 回滚机制保证安全，需要完整归档时请先执行
  `remilia backup create`。

## 4. 限制与测试覆盖

- 范围仅覆盖本地 WAL spool、本地文件 outbox、filestore、SQLite 与 Redis state 只读统计；
  Redis spool/outbox 流与对象存储媒体深度校验不在本命令范围（分别由 `remilia-replay` /
  `remilia-dlq` / 备份媒体检查覆盖）。
- 多账号修复逐个账号执行，不是跨账号事务；已修复账号保持完整，后续可重跑。
- 不提供后台自动修复或远程管理 API；inspect 在运行中只读可用，repair 必须停机或持租约。
- 已验证：健康/撕裂/损坏/孤儿/journal 崩溃窗口/只读哈希不变/重复输出确定性/lease 拒绝/
  SQLite 只读完整性/corrupt snapshot 拒绝/修复幂等与审计；Redis state inspect 测试在设置
  `REDIS_URL` 时执行，本地未配置时显式跳过。
