# Handler 死信队列：检查与重投（`remilia dlq handlers`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文说明 handler 失败死信（`dlq.enabled`，`handler.jsonl`）的只读查询与安全重投流程（#553）。
它与 **egress DLQ**（文件型出站死信）和 **Redis outbox/egress DLQ**（`remilia-dlq` 工具）是
三套独立数据；现有 `remilia-dlq --list/--requeue` 与 `--egress-*` 行为保持不变。

## 1. 数据位置与格式

- 启用 `dlq.enabled: true` 时，handler 失败事件写入
  `data/<tenant>/<platform>/<account>/dlq/handler.jsonl`；配置 `dlq.dir` 时为
  `<dlq.dir>/<tenant>/<platform>/<account>/handler.jsonl`。
- 每行一个 JSON `dlq.Record`：`time`、`event`、`error`、`handler`，以及新增的可选 `id`。
  旧文件没有 `id` 时读取器按记录内容（时间/事件/错误/handler）确定性推导 64 位十六进制 ID；
  新写入同时落盘该 ID。事件仍使用既有 `event.Event` wire schema，不改变 runtime 写入路径。
- 读取器流式逐行扫描、单行上限 8 MiB：完整但畸形/超限的行返回带行号与字节偏移的
  `*dlq.LineError`（`ErrMalformed`/`ErrLineTooLarge`）；末尾没有换行的撕裂行（并发追加或
  崩溃写入中）会被忽略并产生 warning，之前的有效记录全部保留。空文件/缺失文件按空处理
  （显式 `--file` 缺失时 list 仍会报错）。

### 1.1 保留、轮转与清理（#648）

- `handler.jsonl` 写入遵守 `dlq.retention`：`max_bytes` / `max_records` / `max_age` / `archive_dir` / `max_archives`，默认有界（256 MiB / 100000 条 / 720h / 3 个归档）；显式 `disabled: true` 才关闭全部限制。同目录临时文件 + fsync + rename 原子轮转；并发追加/读取/裁剪安全，写/fsync 失败返回错误并保留旧文件，单条记录超限返回 typed `ErrRecordTooLarge`。
- 运维命令（与 `list` 共用文件锁/流式扫描）：

```bash
# 统计每个账号 handler.jsonl（records/malformed/torn_tail/bytes/oldest/newest）
remilia dlq handlers stats --config config.v2.yaml --json
remilia dlq handlers stats --file data/default/onebot/10001/dlq/handler.jsonl

# 手工裁剪（按记录时间/大小/条数；输出 before/after；重复执行幂等）
remilia dlq handlers prune --config config.v2.yaml --max-records 50000 --max-age 168h
remilia dlq handlers prune --file data/.../handler.jsonl --max-bytes 104857600
```

- 磁盘/监控建议：`dlq.dir` 放在独立数据卷并监控文件大小、`remilia dlq handlers stats` 与 stderr 写入错误；不要手工截断运行中的文件。若使用外部 logrotate，仅轮转已停机/过期归档或使用 `copytruncate`，避免与运行中 fsync 追加并发；优先使用内置保留/归档。

## 2. 查询：`remilia dlq handlers list`

```bash
remilia dlq handlers list --config config.v2.yaml
remilia dlq handlers list --config config.v2.yaml --account default/onebot/10001 \
  --since 2026-12-19T00:00:00Z --until 2026-12-20T00:00:00Z \
  --kind group_message --error timeout --limit 50 --json
# 显式文件（可用于 dlq.enabled=false 的历史文件）
remilia dlq handlers list --file data/default/onebot/10001/dlq/handler.jsonl --json
```

| flag | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | v2 配置；决定账号 DLQ 路径与脱敏 secret 值 |
| `--account` | 全部配置账号 | 仅查询/过滤指定 `tenant/platform/account` |
| `--file` | 空 | 显式 `handler.jsonl` 路径（可与 `--account` 组合） |
| `--since` / `--until` | 无 | 时间窗（RFC3339、`YYYY-MM-DD` 或 Unix 秒，UTC，闭区间） |
| `--kind` | 空 | 事件 kind 过滤（大小写不敏感） |
| `--error` | 空 | 错误文本子串过滤（大小写不敏感） |
| `--limit` | 100 | 最多输出条数；`0` 不限制 |
| `--json` | false | 每行输出一条脱敏记录 JSON（JSONL）；默认表格 |

输出始终脱敏：剥离 `event.Refs` 与 `segment.extra`，移除 URL userinfo/查询串，替换配置
`SecretValues()` 以及 Bearer、`password=`/`token=`/`api_key=` 等常见凭据形态为
`<redacted>`。**不会输出原始平台 payload 秘密**。撕裂尾 warning 输出到 stderr，退出码仍为
`0`；完整行畸形/超限或 IO 错误输出带行号诊断并以 `1` 退出。

## 3. 重投：`remilia dlq handlers redrive`

```bash
# 预演：不写 spool/marker/audit
remilia dlq handlers redrive --config config.v2.yaml \
  --id <record-id> --dry-run --offline --json

# 停机/持租约后重投（可同时按记录 ID 或时间窗选择多条）
remilia dlq handlers redrive --config config.v2.yaml \
  --account default/onebot/10001 \
  --since 2026-12-19T00:00:00Z --until 2026-12-19T01:00:00Z \
  --offline --audit-path data/admin-audit.jsonl
```

必须提供 `--id`（可重复）或 `--since`/`--until` 选择器，避免误重投全部历史记录；可叠加
`--kind`/`--error` 过滤。`--json` 每行输出一条结果（`record_id`、`account`、`receipt`、
`status`、`dry_run`、`spool_seq`/`spool_pos`、`superseded_count`、`error`）。

重投语义：

1. 记录所属账号由账号 DLQ 文件/`--account`/事件 `tenant/platform/account` 确定，必须存在于
   配置；记录账号与文件账号不一致或账号未配置时失败。
2. 每条记录在 handler DLQ 目录下持有账号级文件锁 `.redrive.lock`（跨进程串行化并发 CLI），
   并在隐藏目录 `.redrive/` 写入标记文件：先 `pending` 再 `done`。标记只包含记录 ID、
   账号、receipt、状态与 spool 位置，不含 payload/秘密。
3. 新 delivery 使用**确定性 fresh receipt**：`dlq-redrive:<sha256("remilia-dlq-redrive\x00"+recordID)>`，
   payload 为既有 `event` wire JSON，并设置新 `DedupKey` 为新 receipt；headers 带
   `x-remilia-dlq-redrive: event/v1`。runtime 的 redrive-aware Codec 解码后以新 receipt 作为
   `DedupKey`/spool commit 键，保证旧处理 claim 不会抑制重投，同时 spool/平台入口去重仍生效。
4. **原 pending receipt 处理**：若原失败 delivery 仍留在账号 spool 且其 receipt 等于
   DLQ 事件的 `DedupKey`（平台 Codec 按契约通常相同），先 durable append 新 delivery，再
   `Commit` 原 pending receipt 将其 supersede，避免 runtime 重启时重放旧失败记录导致重复处理；
   `superseded_count` 记录数量。若 `DedupKey` 为空或与 spool receipt 不同，则无法识别原 pending
   记录（见限制）。
5. 重复 redrive 同一记录：标记已 `done` 时拒绝并返回冲突退出码 `3`（`already-redriven`）；
   并发两个 CLI 只有一个成功入队，另一个得到冲突。若上次在 `pending` 阶段崩溃/中断，重跑会
   复用同一 receipt（spool 去重）并补全 commit/marker，保持可恢复与幂等。
6. spool 追加/提交失败（如配额耗尽 `wal.ErrQuotaExceeded`）时回滚新 `pending` 标记、不留下
   半写入；修复后可重试。
7. 非 dry-run 写入审计事件 `dlq.handler.redrive`（成功、失败或冲突；启用 `encrypt_audit` 时
   加密落盘）；错误/审计文本均经配置秘密脱敏。

一致性保护与退出码：

- `--lease-protected`：持有并续约所选账号租约，另一个活跃 owner 持有时立即拒绝。
- `--offline`：操作者确认 owner 已停止；仍会探测可跨进程协调的活跃租约（file/redis/etcd/k8s），
  被其它 owner 持有时拒绝；`ha.lease.backend: memory` 是进程本地租约，无法探测其它进程，
  必须确保停机。
- 默认（均未指定）auto 模式对可协调租约按 `--lease-protected` 处理；两种显式模式互斥。
- 退出码：`0` 成功（含 dry-run）；`1` 运行/IO/校验/记录不存在/账号错误；`2` 用法错误；
  `3` 冲突（活跃租约持有、已 redrive 或并发冲突）。

## 4. 审计、恢复与限制

- **dry-run**：只读扫描与检查 marker，不写 spool、marker 或审计文件。
- **已验证集成**：runtime handler 失败写入 `handler.jsonl` 后，CLI `redrive` 将新 delivery
  写入账号 spool 并 supersede 原 pending；重启 runtime 后 redrive-aware Codec 解码并只处理
  一次，handler 成功提交后 spool pending 归零，审计记录可通过 `control.FileAuditLog.Query`
  查询。
- **限制**：
  - 当前 runtime 的 handler DLQ 写入器仅支持文件型 `handler.jsonl`，不存在 Redis handler
    DLQ 后端；已有 Redis outbox/egress DLQ 仍由 `remilia-dlq` 处理（未改变）。
  - 任意 payload 编辑不在范围内；重投只使用原事件 wire 内容并生成新幂等键。
  - 多选重投不是全局跨账号事务：逐条处理，部分失败时已成功记录保持 redriven，后续可重试
    失败项；退出码为非零。
  - Redis/etcd 租约探测与 Redis outbox/egress 集成测试在未配置 `REDIS_URL`/`ETCD_ENDPOINTS`
    的本地环境按约定跳过，由 CI service 执行。
