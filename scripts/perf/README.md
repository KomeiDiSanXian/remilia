# v1/v2 同功能性能对照工具（#641）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本目录提供可重复的 v1/v2 同功能基准对照（parity harness）。脚本会从指定 v1
ref（默认 `v1-archived`）创建**临时 detached git worktree**，只把 `v1/`
下的 `parity_bench_test.go.txt` 复制到临时 worktree 中运行，结束后强制移除
worktree 并删除临时目录；不会修改主仓库或任何已有 v1 worktree 的受控文件。

## 运行

先决条件：Git、Go 1.27、本地存在 `v1-archived` 分支或 ref（CI 中先
`git fetch origin v1-archived:refs/remotes/origin/v1-archived`）。

```bash
# 完整矩阵（按矩阵顺序串行执行 v1、v2；-cpu=1 固定，默认 300ms x count=3）
node scripts/perf/run-parity.mjs --v1-ref v1-archived --out-dir perf-out

# 有界 smoke（只跑 command + permission，1x × 1）
node scripts/perf/run-parity.mjs --subset command,permission --benchtime 1x --count 1 --out-dir perf-out

# 查看矩阵（含显式 N/A 项）
node scripts/perf/run-parity.mjs --list-workloads

# Windows PowerShell 包装（同样创建/清理临时 worktree；-V1Dir 已废弃）
pwsh ./scripts/perf/run-parity.ps1 -V1Ref v1-archived -OutDir perf-out
```

选项：`--v1-ref`、`--out-dir`（默认 `perf-out/`，已 gitignore）、
`--benchtime`、`--count`、`--subset <id,id,...>`、`--tmp-root`、
`--keep-temp`（仅调试，CI 不使用）、`--list-workloads`。

脚本行为：

- 开始时清理 `--tmp-root` 下已退出进程遗留的 `remilia-parity-*` 临时目录，
  并跳过仍存活的并发运行，支持并行调用与中断后重跑；
- `git worktree add --detach <tmp>/v1 <v1-ref>` 后仅复制 fixture 到临时
  worktree；`finally`/信号处理会执行 `git worktree remove --force`、`prune`
  与临时目录删除；
- v1 侧使用 `-tags v1parity`；两侧均使用 `-run '^$'`、相同
  `-benchmark pattern`、`-benchmem`、`-benchtime`、`-count`、`-cpu=1`，
  顺序执行避免 CPU 争用；
- 输出 `perf-out/parity-report.json`、`perf-out/parity-summary.md` 和
  `perf-out/raw/<workload>-{v1,v2}.txt`；重复运行覆盖同一输出目录；
- 缺少 v1 ref、Go 不可用或缺少 fixture 时立即以明确错误退出，不创建/修改
  仓库文件；单个 workload 编译/运行失败会记录到 JSON/markdown 并以非 0 退出。

## 同功能矩阵与显式 N/A

已配对的同功能领域：`engine`（dispatch/matcher/command）、`command`（参数
解析）、`permission`（权限热路径）、`fsm`（会话状态，v2 走 state.Store）、
`state-kv`（v1 LevelDB vs v2 filestore Put/Get）、`sqlite`（v1 Create/First
映射到 v2 Put/Get n=10）、`onebot`、`qq`（平台解码）。

显式 N/A（不静默省略，报告中写入 rationale）：

- `state-memory`：v1 没有通用 namespace `state.Store` 接口；
- `runtime-chat`：v1 没有 Runtime/ChatRunner per-chat QoS 队列或
  spool/dispatch 管线（由 v2 负载 harness `cmd/remilia-bench` 单独覆盖）；
- `fileoutbox`：v1 没有 fsync-before-return 持久化 outbox；
- `wal-spool`：v1 没有 at-least-once durable WAL spool。

## 报告与对比

JSON 记录元数据：v1 ref/commit、v2 commit（含 dirty 标记）、Go 版本、
GOOS/GOARCH、CPU 型号与线程数、hostname、OS、时间、benchtime/count、
临时 worktree 是否已移除、运行前后仓库状态是否一致。每个配对基准给出
v1/v2 的 count/min/median/max（ns/op、B/op、allocs/op，或 MB/s）、
v2/v1 中位数与最小值相对比值；不对共享 runner 设置机器相关的绝对阈值，
只记录相对趋势与方差供人工/Milestone/Release 审查。相对中位数变化达到
±25% 的配对项会列入 JSON 的 `flagged` 与 markdown 的“需人工复核的显著差异”
（仅提示复核，不改变退出码）。完整配对的 v1/v2 主
对比文档见 [`docs/05-performance/V1_V2_PARITY_2026-12.md`](../../docs/05-performance/V1_V2_PARITY_2026-12.md)。

## CI 集成

- `.github/workflows/nightly-tests.yml` 的 `benchmark` job 在有
  `v1-archived` ref 时运行有界子集（`command,permission`，`100ms × 1`），
  输出归档到 `nightly-artifacts/parity`，其 `flagged` 摘要会写入
  `nightly-summary.json` 与 step summary；ref 不可用时显式写
  `parity-status.txt` 跳过，不伪装为通过。
- `.github/workflows/release-verify.yml` 的
  `Release checklist - v1/v2 parity smoke` 执行相同有界子集并归档到
  `release-artifacts/parity`。
- 本地验证：`node --test scripts/perf/parity.test.mjs`（包含矩阵/聚合/
  markdown/清理单测；存在 Go 与 `v1-archived` 时自动执行 command 子集 smoke）。
