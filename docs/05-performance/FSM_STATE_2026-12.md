# FSM 会话缓存与 state 后端复测（2026-12）

> **状态：当前**（post-#244 专项复测；适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
>
> **采集元数据**：日期 2026-12-13；v2 采集提交 `5855fdd9`（post-#244 修复/复测；文件引入提交）；硬件 Windows 11 / AMD Ryzen 7 5800H（8C/16T）/ 32 GB RAM；Go 1.27.5；构建参数：关闭 `-race`，FSM `-benchmem -count=5`、filestore/sqlite `-benchmem -count=3`（见 §5 复现命令）。
>
> **范围**：post-#244 / #181 收尾专项（FSM 缓存与 state 后端复测；相关修复 #196/#199/#203/#276/#279）。
> 目标：复核 #181 的 FSM 缓存命中目标，记录 filestore 的写放大与大 namespace
> 限制，并给出按状态规模选择后端的建议。
> 相关修复：#196/#199/#203（FSM 缓存正确性）、#276（state 后端一致性）、
> #279（FSM 世代 CAS）。

## 1. 方法与环境

- 机器：Windows 11，AMD Ryzen 7 5800H，32 GB，Go 1.27.5，关闭 `-race`。
- 基准文件：
  - `fsm/parity_bench_test.go`：`BenchmarkParityFSM/{Get,GetCacheMiss,Save,Begin}`
  - `state/filestore/parity_bench_test.go`：`BenchmarkParityStore/{Put,Get}/N`
  - `state/sqlitestore/parity_bench_test.go`：同上，作为持久化对照。
- v1 参考值来自同机 `v1-archived` 的 `fsm` 基准（读取会话 116 ns/2 alloc，
  保存 87 ns，新建 301 ns）。
- 采集时机器同时运行其它构建/测试任务（Windows Defender 实时扫描占用明显），
  绝对值偏保守；同机复测请取多次运行的**最小值**。本文同时给出 v1 参考值与
  基线分支对照，避免把机器负载误判成回归。

## 2. FSM 结果

| 场景 | v1 | v2（本次） | 说明 |
|---|---:|---:|---|
| `Get`（缓存命中） | 116 ns / 2 alloc | **160.9 ns / 184 B / 2 alloc** | 多次运行最小值；1.39x v1，低于 2x 目标 |
| `Get`（缓存命中，机器繁忙） | — | 310–620 ns | Defender/并发测试干扰下的区间，分配数偶尔升到 232 B/3 |
| `GetCacheMiss`（清缓存后读取） | — | 1.9–4.6 µs / 713 B / 5 alloc | store JSON 解码 + 墓碑查询 + 回填缓存 |
| `Save`（代数 CAS + TTL 刷新） | 87 ns | 5.3–5.7 µs / 1306 B / 16 alloc | #279 之前约 3.2 µs；繁忙时 10–20 µs |
| `Begin`（代数递增 + CAS） | 301 ns | 3.5 µs / 1073 B / 9 alloc | 与旧实现（清除墓碑 + Put）同量级 |

结论：

- 活跃会话的读路径（每次输入至少一次 `Get`）命中进程内缓存，**160.9 ns 为
  v1 的 1.39x，满足 #181 的 ~2x 目标**；绝对值仍在百纳秒级。
- `Save` 的额外成本来自 #279：写入前必须读取 store 中的当前记录做代数 CAS，
  并在同一原子操作里刷新 TTL。普通聊天频率（< 100 msg/s）下可忽略；若账号有
  大量并行多步会话，应优先关注 store 后端的写延迟。
- 缓存只在本进程内有效：重启/接管后第一次 `Get` 走 `GetCacheMiss` 路径，
  由 `TestFSMCacheDoesNotBreakRestartRecovery` 与
  `TestFSMPersistsAcrossManager` 覆盖；跨 Manager 的 End 可见性由
  `TestManagerCacheObservesEndFromAnotherManager`（#203）覆盖。

## 3. filestore 写放大

`filestore` 每次 `Put` 都会序列化并重写整个 namespace 文件（临时文件 + fsync +
rename），成本随 namespace 内 key 数量线性增长。2026-12 审计值（同机，
`Sync=false`）：

| namespace key 数 | filestore Put | sqlite Put（对照） |
|---:|---:|---:|
| 10 | ~0.8 ms | ~65 µs |
| 1 000 | ~1.9 ms | ~63 µs |
| 10 000 | ~6.4 ms | ~64 µs |

本次复测（机器繁忙）确认趋势不变：`Put/10` 3.0–3.9 ms、`Put/100` 1.8–7.3 ms、
`Put/1000` 11–15 ms。sqlite 在 10–10000 key 区间保持 ~60–80 µs/次，不随
namespace 大小增长。

结论与约束（#181）：

- `file` 只适合**小状态**（大致 < 100 key，例如单账号的少量开关）；
  ACL/权限/欢迎词/自定义命令等按用户或按群增长的状态必须使用 `sqlite` 或 `redis`。
- `state.backend: file` 启动时会打印写放大警告。
- `state.max_entries`（仅 `file`）给单个 namespace 设置硬上限，0 表示不限制；
  超限的新增 `Put`/`CAS` 返回 `filestore.ErrNamespaceFull`，已有 key 的更新不受影响。
  误把大状态放在 file 上时能快速失败，而不是在运行期退化为 O(N²)。
- `remilia-import` 导入大账号时继续使用 `--state-backend sqlite`。

## 4. 后端选择建议

| 状态规模 / 部署 | 推荐后端 | 理由 |
|---|---|---|
| 单机、可丢失（测试/临时） | `memory` | 无 I/O；重启丢失 |
| 单机、小状态（< 100 key） | `file` | 简单、原子快照；写放大随 key 线性增长 |
| 单机、大状态（ACL/权限/欢迎词） | `sqlite` | 单行更新，10–10000 key 稳定 ~60–80 µs |
| 多节点 / HA / 频繁读写 | `redis` | 共享、CAS Lua 原子；node 模式必需 |
| 多账号共享 Redis | `redis` + `state.Scoped` | 按账号隔离 namespace |

## 5. 复现

```bash
# FSM 缓存命中 / 未命中 / 写入
go test ./fsm -run '^$' -bench 'BenchmarkParityFSM' -benchmem -count=5

# filestore 与 sqlite 写放大对照
go test ./state/filestore ./state/sqlitestore -run '^$' -bench 'BenchmarkParityStore' -benchmem -count=3

# 正确性回归（#196/#199/#203/#276/#279）
go test ./fsm ./state/... -run 'FSM|Cache|State' -count=1
```

不要在 `-race` 或后台构建/扫描同时进行时采集容量数据。
