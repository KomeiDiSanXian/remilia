# v1/v2 对照基准复现

本目录保存 v1 侧的同名基准（带 `//go:build v1parity`，不会被 v2 的
`go test ./...` 编译）。运行脚本会把它们复制到 v1 工作树并依次执行
v1/v2 基准，避免两套实现同时占用 CPU 污染数据。

前置：

- v2 仓库根目录（当前目录）。
- v1 工作树，例如 `git worktree add ../remilia-v1 v1-archived`。
- Go 1.27；关闭 `-race`。

运行：

```powershell
pwsh ./scripts/perf/run-parity.ps1 -V1Dir ../remilia-v1
```

结果写入 `perf-out/`（已 gitignore）。完整结论与场景解释见
[`docs/05-performance/V1_V2_PARITY_2026-12.md`](../../docs/05-performance/V1_V2_PARITY_2026-12.md)
与 [`docs/05-performance/V1_V2_PPROF_2026-12.md`](../../docs/05-performance/V1_V2_PPROF_2026-12.md)。

注意：

- 脚本会覆盖 v1 工作树中同路径的 `parity_bench_test.go`；v1 是冻结分支，
  运行前请确认工作树干净，或使用独立的临时 worktree。
- 先跑 v2 再跑 v1，禁止并发执行；CPU 争用会让数字失真。
- v1 侧 `core/engine` 基准使用 `logger.InitNop()`，不会刷日志。
