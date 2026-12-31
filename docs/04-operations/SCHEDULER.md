# 持久化调度器与后台作业（#431）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

`v2/scheduler` 与 `v2/job` 在保留既有 `Every`/`After`/5 段 cron/重试/链式/重叠语义（#176）的基础上，增加账号级持久化状态、错过触发点策略、cluster-singleton 租约 fencing、扩展 cron 语法、有界历史/保留清理与可观测指标。配置字段全部可选，默认值与旧行为兼容。

## 1. 配置（`scheduler`）

顶层可选 `scheduler` 配置（见 [`config.example.yaml`](https://github.com/KomeiDiSanXian/remilia/blob/master/config.example.yaml)）：

| 字段 | 默认 | 说明 |
|---|---|---|
| `timezone` | 空（旧行为） | 默认 IANA 时区（如 `Asia/Shanghai`）；空值保持 `Next(after)` 使用 `after` 所在时区 |
| `jitter` | `0s` | 默认 cron 抖动上限，范围 `0..24h`；0 表示不抖动 |
| `missed_policy` | `skip` | `skip` / `run-once` / `backfill`（兼容 `run_once`、`bounded-backfill`） |
| `max_backfill` | `1` | `backfill` 单次恢复最多补跑次数；≥0，0 归一化为 1 |
| `history_limit` | `20` | 每个作业/任务持久化执行历史上限 |
| `history_retention` | `0s` | 历史按时间淘汰窗口；0 表示只按条数有界 |
| `max_jobs` | `256` | 持久化作业记录上限；超出时优先回收已取消/最旧记录 |
| `claim_retention` | `24h` | 幂等 claim 记录最短保留时间；另硬上限 512 条 |
| `jobs[]` | 空 | 声明式命名调度定义（心跳/可观测作业，无副作用），支持 `name`/`schedule`/`timezone`/`jitter`/`singleton`/`missed_policy`/`max_backfill` |

`--check`（`ParseConfig`）会校验 `timezone`、`jitter`、`missed_policy`、`max_backfill`、各 job 的 `schedule`（无效表达式、永不触发、无效时区、越界 jitter、重复 name）并在错误中给出精确路径，例如 `config: scheduler.jobs[0].schedule: scheduler: cron "* * *": ...`。声明式作业由 builtin `jobs` 插件注册到 `job.Manager`（使用调度器默认值与持久化状态），可在 `/job status <name>` 与 admin API 看到。

插件仍通过 `pctx.Scheduler` / `(*jobs.Plugin).Manager()` 注册带回调的任务；恢复时插件重新注册定义即可合并持久化状态（回调本身不持久化）；终态（canceled/removed）记录在重新注册同名任务时清除并按当前定义重新激活。

## 2. 持久化 schema 与保留

状态写入账号作用域 `state.Store`（`state.Scoped` 已按 `tenant/platform/account` 隔离），仅使用 additive 的 JSON 版本化记录，经 `internal/jsonx` 编解码：

- `scheduler` namespace：
  - `job/<name>`：`persistedSchedulerJob`（`schema_version: 1`）——kind/schedule/timezone/jitter/interval、`next`、removed/canceled、last run/耗时/错误、runs/failures/skips、有界 `history`、owner/epoch、updated_at。
  - `claim/<name>/<occurrenceUnixNano>`：`claimRecord`——owner/epoch/attempts/claimed_at；用于原子抢占触发点。
- `jobs` namespace（`job.Manager`）：
  - `job/<id>`：`persistedJob`（`schema_version: 1`）——`Spec` 定义/注册元数据、state/running/attempts、runs/failures/skips、last run/error、`next`、有界 `history`（含 `scheduled_at`/`interrupted`）、canceled、owner/epoch、updated_at。

版本不匹配或 JSON 损坏的记录会被**隔离并报告**（`Stats().Corrupt` + `OnPersistError` / `OnError` 日志 + 指标），不会 panic，也不阻断其它记录；损坏/未来版本记录在读取、重新注册或 `ReplaceDeclarative` 回滚时保持原始字节并返回类型化错误（fail-closed），不会被覆盖或误删。损坏的 claim 记录按 fail-closed 处理（视为已抢占，避免重复执行）。

保留边界：

- 每个作业历史受 `history_limit` 条数限制，并可按 `history_retention` 淘汰过期记录。
- 持久化作业数受 `max_jobs` 限制，但只回收终态记录（scheduler 的 canceled/removed，job 的 canceled/succeeded/failed）；活跃作业即使超过上限也会保留。回收成功后同步清理对应内存持久化基线（清除旧 `persistedRaw`），不删除仍注册的 job 内存条目/顺序，避免后续 CAS 继续使用已删除字节而永久冲突（#892）；内存中已移除任务仍受原 `maxRetainedRemovedJobs=32` 上界约束。
- claim 记录超过 `claim_retention` 或超过 512 条时回收；清理发生在启动与每 64 次持久化后，计入 `retention_cleanup_total`。
- 重启后即使插件尚未重新注册回调，`Status`/`History`/admin 读接口仍可读取持久化的作业定义、状态与历史；回调注册后继续执行并保留历史。
- 显式取消/移除（`Remove`/`RemoveByPrefix` 或 admin `/job cancel`）会把 `canceled/removed` 写入持久记录：重启后在未重新注册同名任务时仍保持终态，不会自动复活已取消的一次性任务或结束的一次性任务。以同名重新注册（`Add`/`Every`/`After`/`AddCron*`）表示新的激活意图，会清除终态并按当前 schedule/interval/delay 重新计算 `next`（保留历史/计数用于可观测性）；非 owner 预准备阶段的重新注册在取得所有权后补写 active 记录，不会被旧终态覆盖。workflow 定时器的 reload/disable-enable/重启、插件 Host 生命周期与 `job.Manager` 的 Stop/Start/重启均依赖该语义恢复调度；纯内存模式保持 #176 的取消后可重注册行为。

## 3. 错过触发点策略与重启恢复

持久化模式启动时**保留**过期的 `next`，交由 missed policy 在到期处理时确定性决定；纯内存模式保持旧行为（`Start` 丢弃过期 cron 触发点、门关闭时丢弃）。

- `skip`：跳过所有错过触发点（包括重启/接管时只错过 1 个的情况），把 `next` 推进到 `now` 之后，记一次 skip 历史与 `missed` 指标。
- `run-once`：只执行最近一个触发点（由 `Cron.Prev` 反向选取 `now` 之前最近的触发点）一次，其余计为 missed；不会逐条重放旧计划。
- `backfill`：小间隔（不超过 `missedScanLimit=4096` 个触发点）保持既有语义，按时间顺序执行最早的至多 `max_backfill` 个触发点；超过该阈值的间隔从 `now` 反向选取最近的至多 `max_backfill` 个触发点并按时间正序执行，其余跳过并把 `next` 推进到 `now` 之后，永不无界重放。
- 每作业 `missed_policy`/`max_backfill` 在扫描与限额计算之前解析，单作业覆盖（例如全局 `backfill` 但作业配置 `run-once`）立即生效。
- 计数与截断：一次恢复最多反向计数 `missedCountLimit=4*missedScanLimit=16384` 个触发点；超过时 `missed` 指标与 `skips` 只记录下界（`16384`），历史明确写入 `missed >=... (truncated at 16384)`，不会把截断值当作精确计数或静默少计。小间隔（边界 4095/4096/4097、8192）计数精确。
- 正常准点 tick（未发生恢复、仅一次到期）仍执行一次；所有策略均受 fake clock/控制时钟确定性测试覆盖。

### 执行完成、回滚与 pending 语义（#689）

- 只有 handler 真正开始执行、且 `recordOccurrence` 与推进 `next`/移除一次性任务的持久化提交均成功，才完成/移除到期任务；正常成功/失败执行记录与计数行为不变。
- 执行前 `ctx` 取消、失去所有权/epoch、`claimOccurrenceFor` CAS 失败或 claim 冲突只释放 `running` 并保留 pending：不计 `runs`/`failures`、不写执行历史、不推进 `next`、不移除一次性任务、不持久化任何移除/推进记录；重启/新 owner 接管后仍会执行。
- `recordOccurrence` 持久化失败时回滚内存执行统计/历史与 `missed` 指标，保留 pending；`finalize` 推进/移除持久化失败时回滚内存 `next`/移除状态并返回错误。失败路径会释放本次 owner/epoch 自己创建的 claim 以便重试（仍为 at-least-once，不承诺 exactly-once）。
- 手动 `RunNow`（`scheduled=false`）无论成功或持久化失败都只记录手动执行状态/历史，永不改变 `next` 或移除一次性任务。

### 重复执行窗口（at-least-once）

触发点执行前通过 `state.CAS` 原子创建 `claim/<name>/<occurrence>`，因此并发 scheduler 实例对同一触发点只有一个赢家。若旧 epoch 在执行前/中崩溃，新 epoch 首次接管可回收该 claim 一次（`attempts` 最多 2）：**每个触发点在跨重启/接管场景下最多执行 2 次**。崩溃发生在副作用之后、提交状态之前时，重试可能重复副作用，因此作业应保持幂等；提交状态本身通过 epoch CAS 拒绝旧 owner 覆盖。

## 4. Cluster-singleton、租约与 epoch fencing

`scheduler.WithOwnership` / `job.WithOwnership` 接收 `Ownership{Owner(), Epoch(), Owned()}`；生产路径由 `runtime.LeaseFence` 实现并由 `AccountManager` 在获取租约后 `Runtime.SetLease(owner, epoch)`、失去租约/self-fence/drain 后 `RevokeOwnership()`。

- 非 owner：scheduler 到期 cron 只记录 `leader_skips_total` 并推进本地 `next`，**不写共享状态、不调用 fn、不产生效果**；`RunNow` 返回 `scheduler.ErrNotOwner`。`job.Spec.Singleton=true` 的手动 `Run` 同样返回 `job.ErrNotOwner`。
- 所有权从非 owner 切回 owner 时重新同步持久化记录，避免本地推进掩盖接管期间错过的触发点。
- owner 运行期间的每次提交都携带捕获的 owner/epoch；若已撤销所有权/epoch 改变，或 CAS 时共享记录已被更高 epoch 覆盖，提交被拒绝（`ErrStaleOwner`，计入 `stale_commit_rejections_total`），不覆盖新 owner 的状态/历史。
- 多实例 failover 场景（账号 lease 过期/分区、新节点 epoch+1 接管、旧 owner 迟到结果被拒绝）由 `runtime` 测试 `TestSchedulerAccountFailoverFencesStaleOwner` 覆盖；调度器/作业管理器后端契约测试同时覆盖 stale commit 与 CAS claim。
- 旧 owner 在未感知失租、且尚无新 owner 覆盖记录的窗口内仍可能提交（直到 lease 过期/新 owner 接管或本地 self-fence）；需要更强保证时缩短 lease TTL/合理配置 `ha.lease.grace`。

## 5. Cron 扩展语义

`ParseCron` / `ParseCronWithOptions` 支持：

- 5 段：`分 时 日 月 周`（旧行为不变，日/周同时受限采用 Vixie “或”语义）。
- 6 段（可选秒字段）：`秒 分 时 日 月 周`。
- 命名描述符：`@yearly`/`@annually`、`@monthly`、`@weekly`、`@daily`/`@midnight`、`@hourly`。
- IANA 时区：表达式前缀 `CRON_TZ=<IANA>` 或 `TZ=<IANA>`（显式前缀优先），或 `CronOptions.Timezone` / `Spec.Timezone` / `scheduler.timezone`。非法或 `Local` 时区被拒绝；内嵌 IANA tzdata 保证跨平台一致。
- Jitter：`CronOptions.Jitter` / `Spec.Jitter` / `scheduler.jitter`，默认 0，必须 `>=0` 且 `<=24h`。偏移由 `hash(expr, baseTime, JitterSeed)` 确定性映射到 `[0, jitter]`，无状态、可复现；`NextBase`/`PrevBase` 返回 `Next`/`Prev` 触发时间对应的未抖动基础触发点（触发时间 = 基础点 + 该点确定性偏移）。
- `Cron.Next(after)` 与 `Cron.Prev(before)`：`Next` 返回严格晚于 `after` 的完整触发集合中最早的 jitter 后触发时间（跨基础触发点扫描全部候选，即使 jitter 大于调度间隔也不跳过重排后的更早触发点）；`Prev` 返回严格早于 `before` 的最近触发时间，二者互逆。`NextBase`/`PrevBase` 返回对应触发时间的基础点（秒级、IANA 时区、DST gap/fold 均参与计算）。供 missed 策略反向选择最近触发点与计数使用（#688/#892）。
- DST 语义（按绝对时间线枚举 + 当时生效时区偏移验证，确定性且跨平台一致）：
  - **gap（春季跳变不存在本地时间）**：跳过，不补跑，也不顺延到跳变后；下一次为下一个合法墙钟匹配。
  - **fold（秋季回拨重复本地时间）**：两个绝对时刻各触发一次（同一本地墙钟出现两次）。
  - 测试：`TestCronDSTGapAndFoldDeterministic`、`TestCronTimezoneIANA`、`TestCronSecondsFieldAndDescriptors`、`TestCronJitterDeterministicBounded`。

## 6. 运行/管理接口与指标

- `/job list|status|run|cancel|history` 保持兼容，并显示新增的时区/jitter/singleton/missed policy 字段与持久化历史。
- Admin 读接口（viewer 可访问；兼容 canonical 三段账号与 v1 单段账号）：
  - `GET /api/v1/jobs/{tenant}/{platform}/{account}/list`
  - `GET /api/v1/jobs/{tenant}/{platform}/{account}/{job...}/status`
  - `GET /api/v1/jobs/{tenant}/{platform}/{account}/{job...}/history?limit=N`（默认 20，最大 500，响应含 `retention.max_returned`；实际存储仍受 `history_limit`/`history_retention` 约束）。
  - 写接口 `POST /api/v1/jobs/.../{run|cancel}` 保持不变，并会优先操作 `jobs` 插件管理的任务（其次 scheduler 任务）。
- Prometheus 指标（`/metrics`，标签 `node,tenant,platform,account,source`，`source` 为 `scheduler` 或 `job`）：
  - `remilia_v2_scheduler_jobs_scheduled_total`：注册/调度任务数
  - `remilia_v2_scheduler_jobs_runs_total` / `..._failures_total`
  - `remilia_v2_scheduler_jobs_retries_total`：job.Manager 重试次数
  - `remilia_v2_scheduler_jobs_missed_total`：被 skip/run-once/backfill 跳过的错过触发点数；超过 `missedCountLimit` 时为下界，历史带 `>=N (truncated at N)` 标记
  - `remilia_v2_scheduler_jobs_leader_skips_total`：非 owner/leader 跳过的到期触发数
  - `remilia_v2_scheduler_jobs_retention_cleanup_total`：历史/作业/claim 清理条数
  - `remilia_v2_scheduler_jobs_corrupt_records_total`：隔离的损坏持久记录数
  - `remilia_v2_scheduler_jobs_stale_commit_rejections_total`：被 epoch fencing 拒绝的陈旧提交数

### 声明式 `scheduler.jobs` 热重载（#554）

- 文件监听、`PUT /api/v1/config` 与 `POST /api/v1/config/reload` 共享同一配置事务；
  仅当 `scheduler` 段中**只有 `jobs[]` 变化**时热应用，响应/`/healthz` 的
  `applied_sections` 包含 `scheduler`；`timezone`/`jitter`/`missed_policy`/
  `max_backfill`/`history_*`/`max_jobs`/`claim_retention` 等字段任意变化仍进入
  `restart_required`（即使同时改了 jobs 也不热改，统一等重启）。
- 校验先行：`ParseConfig` 在应用前校验 job `name`/`schedule`（无效表达式/永不触发）/
  `timezone`/`jitter`/`missed_policy`/`max_backfill`/重复名并给出字段路径；
  `job.Manager.ReplaceDeclarative` 在提交前再次校验全部新定义与冲突。
- 应用链路：`AccountManager.ReloadSchedulerJobs` 遍历所有持有/待命账号 →
  `Runtime.ReloadSchedulerJobs` → `plugin.Host.ReloadSchedulerJobs`（`opMu` 与插件
  reload/disable/stop 串行）→ builtin `jobs` 插件的 `ReloadSchedulerConfig` →
  `job.Manager.ReplaceDeclarative(oldIDs, specs, fn)`。
- 原子替换语义：
  - 仅声明式作业（`scheduler.jobs[]` 注册的 ID）被替换/移除；插件通过
    `(*jobs.Plugin).Manager()` 注册的非声明式后天作业保持不变；
  - 定义完全相同的作业不重建定时器/不重置计数与历史（重复应用/相同配置为 no-op）；
  - 变更/移除的作业若仍在运行则以 `job.ErrOverlap` 拒绝整次替换；成功后添加新 cron
    注册并写入持久化记录，移除的声明式作业删除其持久化记录；
  - 校验、持久化或调度注册失败时回滚内存实例、顺序、定时器与持久化记录：旧记录按尝试前的精确字节直接写回，只删除本次成功写入的新建记录，不对已覆盖/删除的 key 复用旧 `persistedRaw` CAS（#685）；#703 进一步按条目追踪本次尝试实际写入归属：经 create-CAS 冲突或 `applyPersistedLocked` 观测/采纳的另一 owner 记录绝不删除或覆盖，本次创建的记录以精确写入字节条件删除，本次覆盖的旧记录仅在当前仍等于本次写入字节时按尝试前精确字节恢复，发现外部并发更新/重建则保留外部字节并报告冲突；旧作业删除同样使用条件删除，失败回滚只恢复本次已删除的旧记录；非声明式/未变更作业不受影响。回滚自身失败（包括所有权丢失、条件删除/写回/读取失败或冲突）同时返回原始错误与 `job: rollback incomplete` 明细，不静默造成内存与持久状态分歧。
    多账号任一失败由配置事务按逆序回滚其他账号的旧作业集合，旧配置/旧作业继续生效。
- 事务边界仍为 at-least-once：热替换不改变保险丝/claim 语义；失败回滚不能替代多实例
  lease fencing（见第 4 节）。Redis 集成测试仍仅在 `REDIS_URL` 设置时执行，否则按约定
  显式 skip。

## 7. 关闭与资源回收

- `Scheduler.Stop` 取消并等待调度循环与在途任务 goroutine，释放 ticker；虚拟时钟测试断言 `Pending()==0`。
- 调度轮询 ticker 按当前活动任务动态计算周期（默认 1s、cron 250ms、`Every/After` 取 `interval/4` 且不低于 10ms）；`Start` 后迟到注册的短周期任务/秒级 cron 会触发 ticker 重建并在新 channel 上继续轮询，移除最快任务后周期拉长且旧 ticker 立即停止，不遗留 ticker/goroutine（#613）。
- `job.Manager.Stop` / 插件 Teardown 取消在途作业（含重试退避/链式），等待 `WaitGroup`，不遗留 goroutine；持久化 running 记录在下次启动被协调为 failed 并追加 `interrupted` 历史。`Stop` 返回后未取消的 cron 作业可在再次 `Start`（或新 Manager/scheduler 重启）时重新注册并清除 scheduler 的 removed/canceled 终态；已显式 `Cancel` 的作业保持 canceled 不再挂调度。
- 持久化不额外启动后台清理 goroutine；清理在注册/启动/持久化批次边界同步执行，便于测试确定性。

## 8. 后端语义与限制

- `memory`：测试/单机非持久；重启丢失。
- `file`：单进程、单 writer；同目录不支持并发 Store 实例（由账号 lease 保证单 owner）；namespace 文件重写有写放大。
- `sqlite`：单机持久，推荐；单 Store 写串行，busy timeout 5s。
- `redis`：HA/多节点共享；CAS/claim 通过 Lua 原子执行。Redis 集成测试需设置 `REDIS_URL`（本地未设置时按约定显式 skip，CI service 执行）。
- 事务边界：状态只保证单 key 线性一致/CAS；跨 key（作业记录 + claim）通过幂等与 CAS 语义实现，不承诺 exactly-once。
- 公开 API/配置/状态均为 additive；未启用 `scheduler` 配置/持久化时保持旧内存行为。旧的 memory-only 状态无需迁移。
