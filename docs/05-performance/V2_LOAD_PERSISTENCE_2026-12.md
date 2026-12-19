# v2 负载、ChatRunner 扩展与持久化基准（2026-12，#638/#639/#640/#642）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
>
> **采集元数据**：2026-12-19；v2 基线 commit `bbf7f3526be60aa6df3ae4a987bfdf5e18772c3c`
> （本分支在其上实现 #638/#639/#640/#642 的负载/基准与 runtime admission/pending
> 修复）；Go `go1.27.5 windows/amd64`；AMD Ryzen 7 5800H with Radeon Graphics
> （16 逻辑 CPU）/ 32 GB / Windows 11；关闭 `-race`；所有基准与负载使用
> `b.TempDir()`/唯一命名空间并在结束时清理临时文件。
>
> 本报告是**单机趋势基线**，不是共享 runner 的硬阈值；单次绝对值仅用于历史对比
> 与容量判断。Windows 上 `time.Now` 分辨率约 1ms，因此微秒级延迟直方图/分位
> 数据存在量化，精确 ns/op 以 Go benchmark 计时为准。

## 1. ChatRunner 固定 worker 矩阵（#639）

命令：

```bash
go test ./runtime -run '^$' -bench 'BenchmarkChatRunner$|BenchmarkChatRunnerLatency$|BenchmarkChatRunnerPending$' \
  -benchmem -benchtime=100ms -count=1
```

`BenchmarkChatRunner` 使用固定 workers（8/16）、queue（64/1024）、active chats
（1/16/256/1024/4096）矩阵，单个提交 goroutine 通过 `SubmitWait` 投递到 no-op
handler；`BenchmarkChatRunnerPending` 在 active chat 队列为 1 或 4096 时测量单次
`Pending()`；`BenchmarkChatRunnerLatency` 报告近似对数桶 p50/p95/p99（ns，桶上界）。

代表性结果（windows/amd64，单次采样；完整矩阵由 benchmark 输出）：

| 场景 | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| workers=8, queue=64, chats=1 | 4,129 | 1,147 | 1 |
| workers=8, queue=64, chats=256 | 1,054 | 925 | 2 |
| workers=8, queue=64, chats=4096 | 926 | 659 | 3 |
| workers=8, queue=1024, chats=4096 | 779 | 658 | 3 |
| workers=16, queue=64, chats=1 | 828 | 1,248 | 1 |
| workers=16, queue=64, chats=4096 | 1,186 | 656 | 3 |
| workers=16, queue=1024, chats=4096 | 1,091 | 656 | 3 |
| `Pending` chats=1 | 4.9 | 0 | 0 |
| `Pending` chats=4096 | 4.7 | 0 | 0 |

结论与说明：

- 修复前 overlay 观测 1→1024 chats 有 6–9x 增长（`Pending`/`notifyIdle` 两次扫描
  `queues` map）；修复后 `active`/`queued` 在锁内 O(1) 维护，`Pending` 在 1 与
  4096 active chats 下均为 ~5 ns/0 alloc，固定 workers 下每事件成本随 chat 数
  保持平坦/有界（单次噪声约 0.8–1.6 µs/op）。
- 旧文档中的 `ChatRunner 0.50–0.58 µs/op`（pre-#244、无 `SubmitWait` 当前路径与
  不同 bench 参数）不再作为当前基线；以本矩阵和夜间 trend baseline 为准。
- 延迟桶（`chats=1`）：p50 1MiB 桶上界（约 1ms 量化）、p95 2ms、p99 16ms；
  `chats=256` p95/p99 约 1ms 桶。单机提交端吞吐约 0.6–1.3M events/s（no-op
  handler），真实吞吐受 handler/outbox 限制。

## 2. 端到端 Runtime 负载 harness（#640）

`cmd/remilia-bench` 使用真实 `AccountManager` + `Runtime` + `ChatRunner` +
`Engine` + spool/outbox：synthetic source → `Spool.Append` → dispatch/dedup →
`ChatRunner` → `Engine`（`/ping`）→ `Reply` effect → outbox → `Spool.Commit`。
负载由 seed 确定性计划（`PlanDigest` 可复现），元数据包含 Go/OS/arch/CPU/
GOMAXPROCS/hostname/git commit；内存/WAL/fileoutbox 后端完成后会重新打开存储
验证 `RestartVerified`，Redis 场景在 `REDIS_URL` 未配置时显式 `Skipped`。

命令：

```bash
go run ./cmd/remilia-bench --suite smoke --out perf-out/load-smoke.json
go run ./cmd/remilia-bench --suite matrix --out perf-out/load-matrix.json
# 单场景：--suite single --accounts 1 --chats 256 --events 500 --rate 1000 \
#         --workers 16 --queue-size 64 --backend memory (或 wal/fileoutbox/wal+fileoutbox/redis)
# --rate 为每账号 offered msg/s（0 表示 burst）；--backlog 阻塞 chat-0 后测量恢复
```

`SmokeScenarios` 是有界 CI/nightly 矩阵；`MatrixScenarios` 额外覆盖单账号
1/16/256 chats（含 100 与 1000 msg/s 限速场景）、4/16 账号多账号、1024 高并发
chat、burst backlog/recovery 以及 WAL/fileoutbox 持久化开销；Redis 场景在
`REDIS_URL` 未配置时返回显式 skipped 报告。计划由 seed 确定性生成并输出
`plan_digest`，同 seed 重复运行的事件计数/chat 分布一致（延迟随机器波动）。

本机 smoke 结果（`perf-out/load-smoke.json`，元数据 commit `bbf7f352`，Go
1.27.5，Windows/amd64，16 逻辑 CPU）：

| 场景 | events | throughput/s | e2e p50 / p95 / p99 (ms) | dispatch p95 (ms) | allocs/event | recovery (ms) | restart verified |
|---|---:|---:|---|---:|---:|---:|---|
| single-1chat-memory | 200 | 199,980 | 1.00 / 1.00 / 1.00 | 10 | 31.1 | - | false (memory) |
| single-16chats-wal | 100 | 222 | 137.96 / 430.42 / 447.42 | 500 | 71.4 | - | true |
| high-256chats-memory | 512 | 94,042 | 2.22 / 5.44 / 5.44 | 10 | 33.1 | - | false (memory) |
| multi-4accounts-memory | 512 | 40,181 | 4.29 / 10.22 / 11.22 | 10 | 30.2 | - | false (memory) |
| backlog-recovery-memory | 256 | 85,245 | 1.00 / 3.00 / 3.00 | 10 | 32.3 | 2.00 | false (memory) |
| persistence-fileoutbox | 64 | 1,000 | 26.00 / 56.00 / 59.00 | 10 | 65.4 | - | true |
| persistence-wal-fileoutbox | 32 | 360 | 43.00 / 85.00 / 89.00 | 100 | 101.4 | - | true |
| redis-stream-outbox | - | - | - | - | - | - | SKIPPED：`REDIS_URL not set` |

说明：e2e 延迟从 synthetic offer 时间（`OccurredAt`）到 Engine handler 入口；
dispatch wait 来自 Runtime 的 spool→dispatch 等待直方图桶上界（10ms/100ms/
500ms 桶，故 p95 显示为桶上界）；backlog 场景固定阻塞 `chat-0` handler 直到
全部事件已 durable append/ingest，再释放并记录恢复时间。Redis 场景在本机
未配置 `REDIS_URL`，按契约显式跳过，未计为通过；CI nightly/release 配置
Redis service 后执行。

## 3. 持久化与 Redis 后端基准（#642）

所有基准在 `b.TempDir()` 隔离，预填充/重启拷贝在计时器外，使用
`internal/benchmetrics` 计算 p99，报告 ns/op、B/op、allocs/op、pending/
ns-event 等负载指标。本机结果（Windows，`-benchtime=20ms -count=1`，只作趋势
基线；同步 I/O 受本机文件系统影响）：

### WAL（`spool/wal`）

命令：`go test ./spool/wal -run '^$' -bench 'BenchmarkWALAppendCommit|BenchmarkWALCommitDrain' -benchmem -benchtime=20ms -count=1`

| 基准 | ns/op | p99-ns | pending（测量结束） | B/op | allocs/op |
|---|---:|---:|---:|---:|---:|
| `BenchmarkWALAppendCommit` | 2,294,967 | 3,001,700 | 0 | 3,016 | 30 |
| `BenchmarkWALCommitDrain/backlog=100` | 2,290,000 | 3,047,300 | 90 | 1,552 | 14 |
| `BenchmarkWALCommitDrain/backlog=1000` | 2,643,633 | 5,645,400 | 988 | 1,560 | 14 |
| `BenchmarkWALCommitDrain/backlog=10000` | 1,724,092 | 3,000,300 | 9,987 | 1,542 | 14 |

`Append+Commit` 计入 `wal.log` Append fsync 与 `commit.json` tmp+fsync+rename+
目录同步；旧 overlay 的 ~1.9x Append 关系由该串行基准持续跟踪。

### Filestore（`state/filestore`，Sync=false/true，n=10/100/1000/10000）

命令：`go test ./state/filestore -run '^$' -bench BenchmarkFilestoreOperations -benchmem -benchtime=20ms -count=1`

| 操作（n=10 / 1000 / 10000） | Sync=false ns/op | Sync=true ns/op | allocs（n=10000） |
|---|---:|---:|---:|
| Put | 1.02ms / 3.04ms / 25.1ms | 5.24ms / 4.91ms / 14.6ms | ~10,028 |
| Get | 144ns / 254ns / 325ns | 197ns / 184ns / 509ns | 1 |
| CAS | 1.13ms / 2.35ms / 19.9ms | 3.64ms / 13.7ms / 47.1ms | ~10,041–10,069 |
| CASWithTTL | 1.85ms / 4.60ms / 11.9ms | 3.78ms / 3.62ms / 27.6ms | ~10,022–10,069 |
| List(prefix,10) | 2.2µs / 236µs / 3.16ms | 6.7µs / 206µs / 2.98ms | 12 |

filestore 每 namespace 全文件 JSON 重写 +（Sync=true）fsync+rename 的 O(n) 写
放大被 10k 条目确认：大状态/高频写入应使用 sqlite 或 Redis；`Get` 为内存缓存
路径。

### SQLite 与 FSM Save（`state/sqlitestore`、`fsm`）

命令：`go test ./state/sqlitestore ./fsm -run '^$' -bench 'BenchmarkSQLite|BenchmarkFSMSQLite' -benchmem -benchtime=20ms -count=1`

| 基准（单 goroutine / 16 goroutines） | 单线程 ns/op | 16 并发 ns/op | allocs/op |
|---|---:|---:|---:|
| Put | 73,934 | 104,827 | 23–27 |
| Get | 22,175 | 32,566 | 24–28 |
| CAS | 114,398 | 130,452 | 56–60 |
| CASWithTTL | 120,807 | 125,585 | 58–62 |
| List | 164,945 | 176,562 | 128–134 |
| FSM Save | 159,754 | 198,041 | 122–126 |

SQLite 单连接串行化；16 并发下延迟与吞吐接近单线程（队列化），仍满足小状态
持久化与 FSM 恢复语义。

### Fileoutbox（`effect/fileoutbox`）

命令：`go test ./effect/fileoutbox -run '^$' -bench BenchmarkFileOutbox -benchmem -benchtime=20ms -count=1`

| 基准 | ns/op | 自定义指标 | B/op | allocs/op |
|---|---:|---|---:|---:|
| `EnqueueDrain` | 1,114,167 | p99=2.11ms | 3,745 | 19 |
| `BacklogDrain/compaction=false/backlog=16` | 7,812,333（/batch） | 478,277 ns/event；p99-batch=8.00ms | 5,042 | 49 |
| `BacklogDrain/compaction=true/backlog=16` | 103,779,200（/batch） | 6,448,356 ns/event；p99-batch=103.17ms | 473,296 | 1,266 |
| `RestartReplay` | 26,634,200（/batch 16） | 603,506 ns/event；p99-batch=9.66ms | 235,472 | 486 |

compaction=true 子基准把 `DoneRetention=1ns`/`CompactMinBytes=1` 打开以迫使每次
提交都触发重写，代表最坏上界（常规 4MiB/24h 配置不会每事件压缩）。

### Redis（env-gated，本机跳过）

已提交环境门控基准（`REDIS_URL` 未设置时 `b.Skip` 明确原因，CI Redis service
下执行）：

- `spool/redisstream`: `BenchmarkRedisStreamAppendCommit`、`BenchmarkRedisStreamRead`
- `effect/redisoutbox`: `BenchmarkRedisOutboxEnqueueWaitIdle/shards=1|8`、`BenchmarkRedisOutboxBacklogDrain`
- `state/redisstore`: `BenchmarkRedisStoreOperations/{Put,Get,CAS,CASWithTTL,List}`
- `state/redisdedup`: `BenchmarkRedisDedupClaim/{ClaimRelease,ClaimExisting}`
- `state/redissent`: `BenchmarkRedisSent/{MarkSeen,SeenExisting}`

本地运行：
`REDIS_URL=redis://127.0.0.1:6379/0 go test ./spool/redisstream ./effect/redisoutbox ./state/redisstore ./state/redisdedup ./state/redissent -run '^$' -bench 'BenchmarkRedis' -benchmem -count=3 -benchtime=300ms`。
未配置 Redis 时上述包只输出跳过，不计为通过。

## 4. v1/v2 parity harness（#641）

`scripts/perf/run-parity.mjs`（PowerShell 包装 `run-parity.ps1`）从
`v1-archived` 创建**临时 detached git worktree**、只向临时 worktree 复制
`scripts/perf/v1` fixture，顺序运行同功能矩阵并清理 worktree/临时目录；输出
`parity-report.json`（含 v1/v2 commit、Go/OS/arch/CPU/hostname/date、
benchtime/count、仓库状态 clean/unchanged、worktree removed）与
`parity-summary.md`（相对中位数/最小值 + 显式 N/A rationale）。本机
`--subset command --benchtime 1x --count 1` smoke 已执行并确认
`v1WorktreeRemoved=true`、仓库状态在运行前后不变；完整配对结果可用
`node scripts/perf/run-parity.mjs --out-dir perf-out` 重新生成。矩阵与用法见
[`scripts/perf/README.md`](https://github.com/KomeiDiSanXian/remilia/blob/master/scripts/perf/README.md)。
历史 pre-#244 对照见 [V1_V2_PARITY_2026-12](V1_V2_PARITY_2026-12.md) 与
[POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md)；不再声称未产出 artifact
的配对运行。

## 5. 复现与限制

- 基准矩阵统一使用 `-count=3 -benchtime=300ms -cpu=1 -p 1` 进入 nightly/release；
  单次绝对值仅作趋势比较，不设共享 runner 的绝对 ns 门槛。
- 本机缺少 `REDIS_URL`（以及 `ETCD_ENDPOINTS`），Redis 持久化基准/场景按契约
  跳过并显式记录；由 CI services 执行 `--require-services` 校验的套件与 nightly
  benchmark job 覆盖。
- WAL/fileoutbox 的结果受 Windows 文件系统 fsync 延迟影响；Linux NVMe 数值需在
  对应 runner 用相同 benchmark/基线比较流程采集，不跨硬件直接比较绝对值。
