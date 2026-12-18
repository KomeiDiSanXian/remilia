# v1 vs v2 热路径与迁移成本（2026-12，历史稿）

> **状态：当前**（v2 设计笔记：历史性能稿；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
>
> **2026-12 复核**：本文的原始对比存在口径问题（v1 场景含大量同命令 matcher，
> v2 场景只含不同命令），不能单独作为「无退化」结论。独立复测、修复项与
> 持久化/FSM/WAL 成本见 [`docs/05-performance/V1_V2_PARITY_2026-12.md`](../05-performance/V1_V2_PARITY_2026-12.md)。
> 当前结论：命令分发、matcher、权限、解析、OneBot 解码已无相对 v1 的 CPU 退化；
> filestore 写放大与 FSM 持久化成本仍需按业务取舍。

本记录对应 MIG-10 的性能部分。数据来自本机（AMD Ryzen 7 5800H / Windows / Go 1.27.5），
只用于相对比较，不是生产容量承诺。

## 1. 命令热路径

| 场景 | v1 | v2 |
|---|---:|---:|
| 单命令命中并回复 | `BenchmarkHotPath/Light` ≈ 7.5 µs，47 allocs | `BenchmarkProcessCommandReply` ≈ 1.8 µs，20 allocs |
| 400 条命令命中最后一条 | `BenchmarkHotPath/HeavyCmdHit` ≈ 362 µs，1800 allocs | `BenchmarkProcessManyCommands` ≈ 6.9 µs，20 allocs |
| Matcher 单规则 | `BenchmarkMatcherMatch` ≈ 6.2 ns | 同量级 |

v2 在 `Engine.Process` 内按事件缓存正文与命令解析结果（`engine/matcher.go` 的
`matchCache`），避免每个 matcher 重复 `command.Parse`。400 命令场景不再出现
O(N × parse)。

复现：

```bash
go test ./engine -run '^$' -bench 'BenchmarkProcess' -benchmem -count=1
```

## 2. 新增的持久化成本

| 场景 | v2 |
|---|---:|
| WAL 单条 append（顺序） | ≈ 0.60 ms |
| WAL 单条 append（并行） | ≈ 0.39 ms |

v2 的端到端单条消息延迟高于 v1，主要来自设计目标变化：

- 入站先 durable append（WAL/Redis Streams）再分发；
- outbox 落盘/Redis、sent-store 去重；
- 同 chat 串行（`ChatRunner`）；
- 账号 lease/fencing。

这些不是 CPU 回归，而是 at-least-once + 可恢复语义的成本。生产 Linux NVMe 上
fsync 通常明显快于本机 Windows。

## 3. 结论

- 原始版本命令分发是 O(N) 线性扫描：1000 命令约 9.5 µs、4000 命令约 35 µs，
  相对 v1 commandIndex 是真实退化。已增加命令索引/有序归并，修复后 1000/4000
  命令约 0.4–0.7 µs。
- 原始版本全命中 matcher 每命中一次分配 Context，100 个全命中约 34–51 µs /
  106 allocs；改为单事件 Context 复用后约 2.2 µs / 2 allocs。
- 权限鉴权原始版本每次构造 map+slice+sort；改为锁内直接判定后 32–120 ns /
  0 allocs。
- 单账号内存占用更高（spool/outbox 窗口、dedup/sent、state）。
- 单 chat 高并发吞吐低于 v1 `ExecPool`；多 chat 通过 `ChatWorkers` 横向扩展，
  换取同 chat 有序与状态安全。
- 持久化 `filestore` 每次 Put 重写整个 namespace，10k key 约 6.4 ms/次；
  已新增 `state/sqlitestore`（约 65 µs/次）并接入配置/导入器。
- 需要压测时以真实平台消息速率、WAL 所在磁盘和 outbox 后端为准，不要直接用
  本机 µs 数字推算生产 QPS。
