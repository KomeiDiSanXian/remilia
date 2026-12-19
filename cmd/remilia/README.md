# remilia

`cmd/remilia` 是 v2 分布式/节点入口，同时提供离线运维子命令（均使用现有配置键，
不改配置 schema；密码/密钥/状态原始值不会输出，错误经 `SecretValues()` 脱敏）。

## 常用入口

```bash
remilia --config config.v2.yaml --check
remilia doctor --config config.v2.yaml [--json] [--online]
remilia top --config config.v2.yaml [--json]
remilia backup create|verify|restore --config config.v2.yaml ...
remilia state migrate --config config.v2.yaml ...
```

## 密钥轮换：#552 `remilia state reencrypt`

```bash
# 只读预演（不写 state/audit/backup）
remilia state reencrypt --config config.v2.yaml --dry-run --json --offline

# 离线迁移 state namespace + 审计日志 + 指定备份文件/归档
remilia state reencrypt --config config.v2.yaml --offline \
  [--account tenant/platform/account] \
  [--backup data/backup/records.jsonl] [--backup data/backup/archive.rbk] \
  [--audit-path data/admin-audit.jsonl]

# 幂等确认（migrated=0）
remilia state reencrypt --config config.v2.yaml --offline --json
```

- 标志：`--config`、`--account`、`--dry-run`、`--json`、`--offline | --lease-protected`、
  可重复 `--backup <path>`、`--backup-scope`、`--audit-path`。
- 通过 `app.BuildState` 打开每个账号的正常加密包装，经 `state.Exporter` 枚举 namespace，
  迁移旧 key 密文与历史明文到 active key（保留 key/TTL/CAS 语义），每条 namespace 重新读取
  验证全部存活记录可被 active key 解密且无旧 key 残留；审计日志使用
  `control.MigrateFileAuditLogWithOptions` 原子迁移并以 active-key-only keyring 回读验证；
  `secret/backup` JSONL 与 `.rbk` 归档同样重加密并验证。已 active 记录与已完成文件保持字节
  不变，重跑幂等。
- 失败（损坏密文/错误密钥/未知 key id/租约冲突/存储错误）返回非零退出码，不覆盖损坏记录；
  已迁移记录保持完整，可修复后重跑。
- 退出码：`0` 成功；`1` 运行/验证/租约失败；`2` 用法错误。详见
  [`docs/04-operations/SECRETS.md`](../../docs/04-operations/SECRETS.md)。

## Handler 死信检查与重投：#553 `remilia dlq handlers`

```bash
remilia dlq handlers list --config config.v2.yaml [--account t/p/a] \
  [--file handler.jsonl] [--since RFC3339] [--until RFC3339] \
  [--kind kind] [--error text] [--limit 100] [--json]

remilia dlq handlers redrive --config config.v2.yaml \
  [--account t/p/a] [--file handler.jsonl] \
  (--id <record-id> ... | --since RFC3339 | --until RFC3339) \
  [--kind kind] [--error text] [--dry-run] [--json] \
  [--offline | --lease-protected] [--audit-path path]
```

- `list` 流式有界内存读取 `handler.jsonl`；末尾无换行的撕裂尾发出 warning 并保留之前有效
  记录；完整畸形/超限行返回带行号与偏移的错误；输出脱敏（剥离 Refs/Extra、URL userinfo/
  查询串，替换配置秘密与 Bearer/关键字凭据）。默认表格，`--json` 每行一条 JSON。
- `redrive` 生成确定性 fresh receipt（`dlq-redrive:<sha256(...)>`）并写入账号 spool，设置
  新 `DedupKey`；用 `.redrive` 标记与 `.redrive.lock` 防止重复/并发重复 redrive；若原失败
  delivery 仍 pending（receipt == 事件 `DedupKey`），先入队新 delivery 再 commit 旧 receipt
  supersede，确保 runtime 重启只处理一次。写入 `dlq.handler.redrive` 审计事件；`--dry-run`
  不写 spool/marker/audit。
- 租约被活跃 owner 持有（`--lease-protected` 或可探测的 `--offline`）时拒绝；退出码：
  `0` 成功/预演，`1` 运行/记录不存在等失败，`2` 用法错误，`3` 冲突（租约/已 redrive/并发）。
- 现有 Redis outbox/egress DLQ 继续使用 [`remilia-dlq`](../remilia-dlq/README.md)，行为不变。
  详见 [`docs/04-operations/DLQ.md`](../../docs/04-operations/DLQ.md)。

## 统一存储检查与修复：#558 `remilia storage inspect|repair`

```bash
remilia storage inspect --config config.v2.yaml [--account t/p/a] [--json]

remilia storage inspect --config config.v2.yaml --repair --offline \
  [--account t/p/a] [--audit-path data/admin-audit.jsonl]
# 等价子命令：remilia storage repair --config ...
```

- 只读报告每账号 `wal_spool`（记录/已提交/pending/撕裂尾/损坏/孤儿 `.tmp/.bak`/history
  尾部）、`file_outbox`（效果/提交/pending/损坏/撕裂尾/compact 临时文件）、`filestore`
  （快照/namespace/条目/损坏/journal/stage/old/临时文件）、`sqlite`（
  `PRAGMA integrity_check` + 行/namespace 计数）、可选 `redis_state`（只读 SCAN 统计）。
  不输出原始值/秘密；`inspect` 前后文件哈希不变；JSON 无时间戳，重复运行字节一致。
- `--repair` 必须先通过停机和租约保护（`--offline` 探测活跃租约，`--lease-protected` 持有
  租约，活跃 owner 持有时拒绝）：执行 documented 安全恢复（WAL 压缩中断恢复/撕裂尾截断/
  history 尾截断、outbox 既有 Open 恢复与 compact 临时清理、filestore journal 回滚/提交与
  孤儿清理并重开验证），保存有效记录；中间帧损坏/损坏快照/journal 拒绝改写；修复后重新
  检查并写 `storage.repair` 审计（仅实际变更/失败时）。无告警重复 repair 为 no-op。
- 退出码：`0` 健康/修复通过；`3` warning（可恢复告警）；`1` error/修复失败/租约拒绝；
  `2` 用法错误。详见 [`docs/04-operations/STORAGE.md`](../../docs/04-operations/STORAGE.md)。

## 测试

```bash
go test -count=1 -race -shuffle=on ./cmd/remilia ./state/encrypted ./control ./secret/backup ./backup ./dlq ./spool/wal ./effect/fileoutbox ./state/filestore ./state/sqlitestore
```

Redis/etcd 相关集成用例在未设置 `REDIS_URL` / `ETCD_ENDPOINTS` 时显式跳过，不计为通过，
由 CI service 执行。
