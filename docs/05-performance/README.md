# 性能文档

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

性能结论必须附带日期、commit、硬件、Go 版本、构建参数和测试范围。当前
HEAD 的引擎 post-#244 复测见 [POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md)，
FSM/state 专项复测见 [FSM_STATE_2026-12](FSM_STATE_2026-12.md)；其余下列报告是
**pre-#244 历史快照**（PR #244 修改了 engine/FSM/state/WAL/fileoutbox），
不要再把它们当作当前 HEAD 证据。

| 文档 | 状态 | 日期 / commit / 范围 |
|---|---|---|
| [V2_LOAD_PERSISTENCE_2026-12](V2_LOAD_PERSISTENCE_2026-12.md) | **当前（#638/#639/#640/#642）** | 2026-12-19；`bbf7f352`；ChatRunner 固定 worker 矩阵、端到端负载 smoke、WAL/filestore/sqlite/fileoutbox/Redis 基准、parity harness 用法 |
| [POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md) | **当前（post-#244）** | 2026-12-18；`2b28aaed`（HEAD `b12a83a6`）；#164/#190/#192 修复与引擎/模块复测、pprof 与本轮验证证据 |
| [FSM_STATE_2026-12](FSM_STATE_2026-12.md) | **当前（post-#244 专项）** | 2026-12-13；`5855fdd9`；FSM 缓存与 state 后端复测（#181 收尾） |
| [V1_V2_PARITY_2026-12](V1_V2_PARITY_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `5d9b3dce`；热路径、持久化、平台解码对照 |
| [V1_V2_PPROF_2026-12](V1_V2_PPROF_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `1b98c965`；第二轮 pprof：引擎/注册/FSM/OneBot |
| [V1_V2_PPROF_R3_2026-12](V1_V2_PPROF_R3_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `88ebdb31`；第三轮剩余热点复核 |
| [V2_BASELINE](V2_BASELINE.md) | 历史快照（pre-#244） | 2026-12-12；`fddbecc0`；v2 MVP 可重复基准 |
| [PERFORMANCE_REPORT](PERFORMANCE_REPORT.md) | 历史（v1） | 2026-10-13；v1 吞吐/延迟/内存；复现需 `v1-archived` |

## 基准与长期稳定性测试

本轮（#404）补齐了以下性能与长期稳定性覆盖，所有测试使用固定负载与显式
同步（channel/barrier/fake clock/WaitIdle），正确性断言不依赖机器速度或单次
绝对延迟：

- **基准（benchmark）**：各 benchmark 函数注释必须写明负载、并发度（单
  goroutine 或 `RunParallel`）和测量对象。新增覆盖：
  - 适配器编解码：`transport/telegram`、`transport/discord`、`transport/satori`、
    `transport/wechat`、`transport/milky`；
  - wire 与核心组件：`event` Marshal/Unmarshal、`effect` Effect wire、
    `effect` MemoryOutbox、`media` HashBytes/FileStore Put/Get；
  - 插件与扩展：`plugin` Host Start/Stop/Reload、Bus Publish、`plugin/wasm`
    Handle、`interaction` Registry Register/Consume、`ai` KnowledgeBase、
    `control` admin 路由（accounts/metrics/health）、`doctor` 离线自检、
    `cmd/remilia-import` legacy 规划（Welcome/CustomCommands）；
  - 既有基准（engine/state/fsm/wal/command/permission/messagelog/fileoutbox/
    runtime/onebot/qq）已补充负载、并发度和测量对象注释。
- **Goroutine 泄漏测试**：使用 `internal/leaktest`（baseline +
  `t.Cleanup` + 宽裕安全重试上限）；覆盖 retention 循环
  （messagelog/auditlog/ratelimit）、`plugin.Leader`、Host Stop/Setup/
  Activate 超时清理、WASM 调用超时、observability `DumpOnSignal`/dump loop、
  配置热加载 watcher、MCP HTTP 客户端（正常与超时取消）以及 Runtime
  Start 连接失败与 Drain 取消路径。
- **有界 soak/stress**：
  - `state` 高并发 CAS 争用（不丢更新、key 数量有界）；
  - `spool/wal` 持续 append/commit 压缩、历史归档与保留期裁剪、未提交
    backlog 配额背压与恢复；
  - `spool/redisstream`（需 `REDIS_URL`）MaxLen 硬上限、去重不增长、乱序
    提交裁剪与并发 Append 边界；
  - `effect` MemoryOutbox 队列背压、重试/死信上限与 DoneRetention 淘汰；
  - `effect/fileoutbox` 积压恢复、日志压缩上界与重试/死信；
  - `plugin` Host 并发 Reload/Disable/Enable（同时验证旧代 matcher/Bus
    订阅清理，修复 Host 生命周期并发交错导致的重复 matcher 泄漏）；
  - `interaction` single-use token 并发争用唯一赢家；
  - `identity` 并发 Link 冲突/同一用户 CAS 追加；
  - `scheduler`、`job` 执行历史与已移除任务保留上界。

### 运行命令

```bash
# 规范化全部基准（与 nightly/release 一致：隔离包、固定 CPU/时长/重复采样）
go test -run '^$' -bench . -benchmem -count=3 -benchtime=300ms -cpu=1 -p 1 -timeout 900s ./...

# 生成 schema 2 摘要（package/commit/Go/OS/arch/CPU/benchtime/count + 每 series 中位数）
node scripts/benchmark-summary.mjs --input benchmarks.txt --out benchmark-summary.json \
  --require-nonempty --commit "$(git rev-parse HEAD)" --go-version "$(go env GOVERSION)" \
  --benchtime 300ms --count 3 --label local

# 与基线做噪声感知比较（默认 advisory；--fail-on-regression 可升级为失败门禁）
node scripts/benchmark-compare.mjs --baseline baseline-summary.json \
  --current benchmark-summary.json --out comparison.json --markdown comparison.md \
  --tolerance-percent 10

# 有界端到端负载 smoke（单/多账号、高 chat 数、backlog/recovery、WAL/fileoutbox；Redis 需配置）
go run ./cmd/remilia-bench --suite smoke --out perf-out/load-smoke.json

# ChatRunner 固定 worker 矩阵与 O(1) Pending
go test ./runtime -run '^$' -bench 'BenchmarkChatRunner$|BenchmarkChatRunnerLatency$|BenchmarkChatRunnerPending$' \
  -benchmem -benchtime=100ms

# 持久化基准（WAL/filestore/sqlite/fileoutbox/FSM）
go test ./spool/wal ./state/filestore ./state/sqlitestore ./effect/fileoutbox ./fsm \
  -run '^$' -bench 'BenchmarkWAL|BenchmarkFilestore|BenchmarkSQLite|BenchmarkFileOutbox|BenchmarkFSMSQLite' \
  -benchmem -benchtime=300ms -count=3
# Redis 后端基准（需 Redis service；未设置 REDIS_URL 时显式 skip）
REDIS_URL=redis://127.0.0.1:6379/0 go test ./spool/redisstream ./effect/redisoutbox \
  ./state/redisstore ./state/redisdedup ./state/redissent -run '^$' -bench 'BenchmarkRedis' \
  -benchmem -benchtime=300ms -count=3

# v1/v2 parity harness（创建并清理临时 detached worktree，不修改主仓库）
node scripts/perf/run-parity.mjs --v1-ref v1-archived --out-dir perf-out
node scripts/perf/run-parity.mjs --subset command,permission --benchtime 1x --count 1 --out-dir perf-out

# 本地趋势对比：同机、关闭 -race、重复采样后比较中位数/最小值
go test -run '^$' -bench 'BenchmarkParity|BenchmarkMemoryOutbox|BenchmarkHost|BenchmarkWASM|BenchmarkKnowledge|BenchmarkLegacyPlan|BenchmarkDoctor|BenchmarkAdmin' -benchmem -count=5 -benchtime=500ms ./...

# PR 与 nightly 全量 race/shuffle（已包含全部 leak/soak 测试）
go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...

# 定向复核 leak/soak（示例）
go test -count=1 -race -run 'Leak|Timeout|Soak' -timeout 300s ./builtin/messagelog ./builtin/auditlog ./builtin/ratelimit ./plugin ./plugin/wasm ./observability ./cmd/remilia ./ai ./runtime ./state ./spool/wal ./effect/... ./interaction ./identity ./scheduler ./job

# Redis stream soak 需显式提供 Redis 服务；未设置 REDIS_URL 时测试跳过并注明原因
REDIS_URL=redis://127.0.0.1:6379/0 go test -count=1 -race -run '^TestRedisStreamSoak' ./spool/redisstream
```

## 基线、趋势与回归策略

- **趋势优先于单一硬阈值**：全仓库不设统一的硬性延迟阈值或通过/失败线；
  性能结论按同机、同 Go 版本、同构建参数、同负载的多次运行分布（中位数/
  最小值/分配次数）与历史趋势比较。分配数（`-benchmem` 的 B/op、allocs/op）
  通常比单次 ns/op 稳定，是回归评审的重要参考。
- **基线记录**：Release 前通过 `scripts/benchmark-paired.mjs` 在同一 runner
  上顺序执行旧版本 baseline commit 与 Release commit 的规范化基准
  （`-count=3 -benchtime=300ms -cpu=1 -p 1`），生成 schema 2
  `baseline-benchmark-summary.json` 与 `benchmark-summary.json`（含 package、
  完整 benchmark 名、commit、Go/OS/arch/CPU、benchtime/count、每 series
  count/min/median/max），再通过 `scripts/benchmark-compare.mjs` 做同环境对比；
  结论写入 Release 验证证据（日期、commit、硬件、Go 版本、命令与原始结果）。
  `docs/05-performance` 报告作为人工分析归档，历史快照需明确标注 pre/post 版本，
  不得冒充当前 HEAD 结果。
- **基准回归比较策略**：比较按 `package + fullName` 区分跨包重名 benchmark；
  支持旧 schema 1 摘要按唯一 benchmark 名回退匹配并给出 warning；
  tolerance 默认 10%，当 baseline/current 有多样本且 delta 落在 max(tolerance,
  baseline/current min-max 相对中位数散布) 内时归类为 `noise`；输出
  `regression`/`improvement`/`noise`/`unchanged`/`incomparable`/`new`/`removed`。
  检查 goVersion/GOOS/GOARCH/CPU 环境元数据；不一致时耗时类指标（ns/op、MB/s、
  延迟 extras）标记为 `incomparable` 且不计入 regression/improvement，B/op、
  allocs/op 等分配类指标仍可比较。nightly/release 通过 `scripts/benchmark-paired.mjs`
  在同一 runner job 内顺序运行旧版本 baseline commit（最近成功 nightly baseline 的
  commit，缺失时回退 `HEAD^`）与当前版本，确保比较双方处于同一硬件/环境；历史
  baseline artifact 仅用于确定旧版本 commit，不再直接参与跨 runner 数值比较。
  `benchmark-paired.mjs` 支持 `--order ab|ba|abba`（release 验证默认 ABBA，nightly 默认 AB
  且可手动选择 ABBA）与 `--warmup`（每侧测量前跑一次 `-benchtime=1x` 预热），并将实际顺序、
  每轮耗时与完成状态记录到 `paired-benchmark-status.json`；ABBA 模式合并每侧两轮样本以降低
  顺序/热噪声偏差。比较报告额外记录 paired 协议、每指标样本数/min-max/相对散布/range overlap，
  并为 regression/improvement 附带原始样本；nightly summary 同步展示 paired 协议与两侧 CPU 环境。
  默认 advisory 不因共享 runner 单次噪声硬失败，可用 `--fail-on-regression` 显式启用；
  首次无基线用 `--allow-missing-baseline` 发布基线；缺失（非首次）/损坏基线明确报错。
- **Nightly 趋势与失败频率**：#405 的 nightly tests workflow（独立于快照
  构建）执行全量 race/shuffle 套件、故障/确定性重复测试、fuzz smoke、
  规范化 benchmark、回归比较与有界端到端负载 smoke，并上传保留 90 天的
  测试结果/覆盖率/benchmark 摘要（`benchmark-summary.json`、
  `benchmark-comparison.json/.md`、`load-smoke.json`、原始
  `benchmarks.txt`）及 `nightly-summary.json`。评审时同时观察性能趋势、
  失败频率与失败场景；nightly 失败不能以“单次波动”忽略，需定位是回归、
  环境问题还是测试不稳定，并按测试规范记录/修复。
- **复现与更新基线**：在目标 commit 上运行规范化命令并生成
  `benchmark-summary.json`（见上方命令）；在 Actions 中重跑 nightly/release benchmark
  job 会在同一 runner 上重新运行旧版本 baseline commit 与当前版本（可按需启用 `--order abba --warmup`）、
  生成同环境 comparison 并自动上传新 baseline artifact；
  本地可用 `node scripts/benchmark-compare.mjs --baseline <old.json> --current
  <new.json> --out comparison.json --markdown comparison.md` 复现同样分类。
- **回归处理**：可疑基准回归先用 `-count=5`/`-benchtime=500ms` 在同机复测
  排除噪声；确认回归后关联性能 Issue 或修复 PR，并在修复后记录前后数据。
  性能/稳定性测试本身不得依赖墙钟 sleep、紧时间阈值或机器速度；只允许
  显式时间边界并配合宽裕安全上限（如超时路径和 goroutine 安全重试）。
- **Redis/etcd 限制**：本地未设置 `REDIS_URL` / `ETCD_ENDPOINTS` 时，相关
  soak/集成测试按约定跳过并说明原因；nightly workflow 提供 Redis/etcd
  services 并可通过 `--require-services` 校验没有把跳过误记为通过。

## 验收要求

- [ ] 每份报告写明日期、commit、硬件、Go 版本、构建参数
- [ ] 明确 pre/post #244；不要把 pre-#244 结论当作当前结论
- [ ] 复现命令在当前分支可执行，或明确标注需 `v1-archived`
- [ ] FSM/state/WAL/outbox 的变化在报告中说明
- [ ] 新报告加入本索引和 `mkdocs.yml` 导航
- [ ] 新增/修改 benchmark 注释写明负载、并发度与测量对象
- [ ] 长期稳定性测试使用固定负载与显式同步，断言不变量/边界而非机器速度
