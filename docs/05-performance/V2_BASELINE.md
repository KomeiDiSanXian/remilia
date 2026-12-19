# v2 性能基线

> **状态：历史快照（pre-#244）**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
>
> **采集元数据**：日期 2026-12-12；v2 采集提交 `fddbecc0`（首次记录基线，pre-promotion 布局）；硬件 Windows 11 / AMD Ryzen 7 5800H（8C/16T）/ 32 GB RAM；Go 1.27；构建参数：关闭 `-race`，`go test -run '^$' -bench . -benchtime=2s ./spool/wal ./engine`（未开启 `-benchmem`）。
>
> **范围**：pre-#244 历史快照；PR #244（2026-12-13）修改了 engine/FSM/state/WAL/fileoutbox，本文数字需在 post-#244 复测后再引用；当前 HEAD 证据见 [POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md)、[FSM_STATE_2026-12](FSM_STATE_2026-12.md) 与 [V2_LOAD_PERSISTENCE_2026-12](V2_LOAD_PERSISTENCE_2026-12.md)。
> 2026-12 独立复测与 v1 对照见 [`V1_V2_PARITY_2026-12.md`](V1_V2_PARITY_2026-12.md)（历史）与 hermetic parity harness [`scripts/perf/README.md`](https://github.com/KomeiDiSanXian/remilia/blob/master/scripts/perf/README.md)。
> 数字采集于 pre-promotion 布局；当前模块在仓库根目录，命令可直接在根目录复跑。

本页记录 v2 MVP 的可重复基准与本地结果。数字只用于回归对比，不是容量承诺。

## 运行

```bash
go test -run '^$' -bench . -benchtime=2s ./spool/wal ./engine
```

Redis 相关基准需要 `REDIS_URL`：`spool/redisstream`、`effect/redisoutbox`、
`state/redisstore`、`state/redisdedup`、`state/redissent` 已提供 env-gated
benchmark（本地未配置时显式 skip，CI service 下由 nightly/release 执行），
当前持久化基线见 [V2_LOAD_PERSISTENCE_2026-12](V2_LOAD_PERSISTENCE_2026-12.md)。

## 本地结果（2026-12）

环境：Windows 11，AMD Ryzen 7 5800H，本地 NVMe SSD，Go 1.27，`-race` 关闭。

| 基准 | 结果 | 说明 |
|---|---|---|
| `BenchmarkAppendSequential` | ~491 µs/op（≈2.0k msg/s） | 单 goroutine，每条 Append 等待组提交落盘 |
| `BenchmarkAppendParallel` | ~398 µs/op（≈2.5k msg/s 聚合） | 16 并发，fsync 由同批 Append 分摊 |
| `BenchmarkProcessCommandReply` | ~0.92 µs/op（≈1.08M op/s） | 纯 Engine 匹配 + 回复效果，无 I/O |

结论：

- 本地 WAL 组提交超过 MVP 的 1k msg/s/账号目标；瓶颈是 fsync，生产环境取决于磁盘与
  文件系统。
- Engine 不是瓶颈；每事件微秒级，远低于一次 fsync。
- 后续需要补：Redis Streams spool Append、完整 runtime ingest（spool → chat →
  engine → outbox）以及跨节点接管期间的 p99。

## 方法

- WAL 基准使用 `t.TempDir()`；每个 Append 使用唯一 receipt，避免命中 dedup 快路径。
- 组提交在 flusher 收到第一条后非阻塞 drain 队列，写完后一次 `fsync`；并发越高，
  单条分摊的 fsync 成本越低。
- 不要用 `-race` 的数字做容量评估；race 检测会显著放大延迟。
