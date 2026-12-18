# post-#244 引擎性能回归修复与复测（2026-12）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
> 修复提交：`2b28aaed`（基于 `master` `305bd060`；合并/文档提交 `b12a83a6`）；本文记录该提交在当前 HEAD 上的复测结果。
> **采集元数据**：日期 2026-12-18；硬件 AMD Ryzen 7 5800H / 32 GB / Windows 11；Go `go1.27.5 windows/amd64`；构建参数：关闭 `-race`，`-benchmem -count=3 -benchtime=500ms -cpu=1`（pprof 见 §1）；范围：post-#244 #164/#190/#192 回归修复与引擎/模块复测。
> 历史快照仍保留在 [`V1_V2_PARITY_2026-12.md`](V1_V2_PARITY_2026-12.md)、
> [`V1_V2_PPROF_2026-12.md`](V1_V2_PPROF_2026-12.md) 与
> [`V1_V2_PPROF_R3_2026-12.md`](V1_V2_PPROF_R3_2026-12.md)，不再作为当前 HEAD 的证据。

本报告同时关闭 #164 / #190 / #192 在 2026-12-18 验收复审中重新发现的回归：

- #164：per-hit Context 分配回归使 `BenchmarkParityGenericAllMatch/100`
  达到 ~31 µs / 108 allocs；本批恢复为 **1 alloc/op、~2.6 µs**（v1 参考
  ~6.9 µs/4 allocs），并同步恢复命令索引与 Context 生命周期测试。
- #190：稳态事件分配恢复为 **1 alloc/576 B**（简单命令、1000-command mixed、
  Reply 均为 1 次事件上下文分配），100 个全命中 matcher 为 1 次连续分配；
  OTel no-op span 不再产生每事件分配。
- #192：`matchIndexed` 恢复索引快路径（跳过索引已保证的 kind/命令名检查，
  仍校验 exact/prefixText/regex 等结构约束），`BenchmarkParityCommand/4000/HitLast`
  从 ~1.8–3.3 µs / 11 allocs 恢复到 **~388–438 ns / 1 alloc**。

## 1. 环境与测量方法

- 机器：AMD Ryzen 7 5800H / 32 GB / Windows 11。
- Go：`go1.27.5 windows/amd64`；基准关闭 `-race`。
- 日期：2026-12-18。
- 关注基准使用 `-benchmem -count=3 -benchtime=500ms -cpu=1`，表中取 3 次中位数；
  对比行保持相同 matcher 数量、消息文本与命中位置。
- v1 参考数字引用历史报告（v1 `430789eb`，同机同版本 Go）；本环境没有
  `../remilia-v1` 工作树，因此未在本轮重新执行 `scripts/perf/run-parity.ps1`。
- 当前 HEAD 修复前数据来自 `305bd060` 的工作树；修复后来自 `2b28aaed`。

## 2. 根因与改动

### 2.1 #164 / #190：Context 生命周期与事件级分配

修复前（`305bd060`）每事件路径：

1. `Engine.Process` 先 `NewContext`（`Context` + `contextExt`），随后每个命中
   matcher 都 `forHandler` 复制一份 `*Context`；100 个命中 matcher 产生 101 次
   Context 分配（108 allocs / 58 KB）。
2. `acquireMatchCache` 每事件都调用 `command.Parse(content, "/")` 并创建
   `map[string]*Invocation`；即使只有 `OnCommand` matcher 也会分配 map 与
   `&inv`。
3. #233 引入的 `observability.StartEventOp` 在默认 OTel provider 下仍创建
   no-op span、context 与属性切片，每事件增加 ~5–6 次分配；`invoke` 之外的
   `notifyMatcher` 每命中还重复调用 `ctx.Value`。

修复方式（保持 #226/#244 语义）：

- `Context` 改为 16B 视图：只保存事件共享 `*contextData` 与候选列表下标
  （matcher 身份由 `contextData.matchers` + 下标得到）。事件级数据
  （标准 context、event、emitter、交互服务、解析缓存、共享 ext、ordinal）
  放在一份 `contextData` 中；`Get/Set` 仍在整条事件内共享，handler 保留的
  `*Context` 指针仍有稳定身份与独立 matcher 视图。
- 常见事件（<= 32 个候选）使用按需 scratch 视图：首个真正执行 handler 的
  候选接管该视图，之后才分配剩余候选的连续视图；因此简单命令、Reply 和
  20 generic + 1000 命令 mixed 都是 **1 次 576 B 分配**。
- 中等候选集合（33..100）使用单次连续 arena（`contextData` + 16B 槽位），
  100 个全命中 matcher 为 **1 次分配（2304 B）**，每个 handler 仍拿到独立
  视图；超大候选集合（>100）在首个 handler 前复用 scratch，避免为大量
  规则失败的 matcher 预分配。
- `matchCache` 不再在 acquire 时解析：默认前缀 `/` 的解析结果单独缓存
  （`slashState/slashInv`），清晰分离 `OnCommand`（`CommandFromContent`）与
  Definition（`command.Parse`）索引；候选列表增加无锁热缓存
  `candidateHot`，重复事件跳过 `sync.Map`/命令表查找。
- `observability.StartSpan/StartEventOp/StartEffectOp` 检测全局 OTel provider
  是否仍为包初始化时的默认代理；未启用追踪时直接返回原 ctx 与零值 no-op
  span，不构造属性切片。显式 `otel.SetTracerProvider`（含测试/生产启用）仍
  走完整追踪路径。
- `event.CommandFromContent` 增加 ASCII 空白快路径（遇非 ASCII 保守回退
  Unicode），`effect.MakeShardKey` 与 Context effect ID 改为栈缓冲构造。
- `match` 方法不再需要 Context（kind 由候选索引/过滤保证）；`indexedSimple`
  直接放行索引命中的 `OnCommand`，`plain` 跳过通用匹配分支。

### 2.2 #192：索引 matcher 快路径与 dedup/QQ

- `engineState` 将 Definition 索引（`defCommands`）与 OnCommand 索引
  （`onCommands`）分离，按各自语义查询；`matchIndexed` 跳过索引已经保证的
  kind/命令名/Definition 名称检查，只保留 exact/prefixText/regex 结构约束。
- 新增 `TestIndexedMatcherSkipsRedundantChecks` 固定快路径契约：直接以
  非候选命令名调用 `matchIndexed` 必须成功，含前缀约束的 matcher 必须失败；
  若快路径被通用 `matchConstraints`/`commandInvocation` 覆盖，测试会失败。
- #192 的 dedup/shard 栈缓冲优化与 QQ `msg_elements`/`<@openid>` 生产形状
  修复保持有效；本轮未改变 dedup key 输出格式（golden 测试通过）。

## 3. 基准结果

### 3.1 关键场景（`-cpu=1`，`-count=3` 中位数）

| 场景 | v1 参考 | 修复前 `305bd060` | 修复后 `2b28aaed` |
|---|---:|---:|---:|
| Empty | 585 ns / 4 alloc | 10.8 ns / 0 / 0 B | **9.7 ns / 0 / 0 B** |
| Command/1/HitLast | 780 ns / 4 | 1500 ns / 11 / 1496 B | **311 ns / 1 / 576 B** |
| Command/1000/HitLast | 830 ns / 4 | 1668 ns / 11 / 1496 B | **357 ns / 1 / 576 B** |
| Command/4000/HitLast | 740–780 ns / 4 | 1800 ns / 11 / 1499 B | **388 ns / 1 / 576 B** |
| CommandWithGeneric/1000/HitLast | 1160 ns / 4 | 6791 ns / 31 / 13019 B | **510 ns / 1 / 576 B** |
| GenericAllMatch/100 | 6897 ns / 4 | 23917 ns / 108 / 58442 B | **2657 ns / 1 / 2304 B** |
| Reply | —（旧基准 ~700 ns / 7） | 1930 ns / 13 / 1728 B | **748 ns / 5 / 888 B** |

补充（同一轮 full engine matrix，`-cpu=1`，`-count=3` 中位数）：

| 场景 | 修复后中位数 |
|---|---:|
| Generic/10/NoMatch | 371 ns / 1 / 576 B |
| Generic/100/NoMatch | 1680 ns / 1 / 2304 B |
| Generic/1000/NoMatch | 7709 ns / 1 / 576 B |
| GenericAllMatch/10 | 604 ns / 2 / 720 B |
| Middleware/5 | 536 ns / 1 / 576 B |
| Regex（10 regex + 20 generic + 100 cmd） | 1193 ns / 2 / 736 B |
| Block（100 generic） | 2704 ns / 1 / 2304 B |
| Concurrent（20 generic + 100 cmd） | 500 ns / 1 / 576 B |
| EventCommand | 22.1 ns / 0 / 0 B |
| Register/4000 | 1.30 ms / 23818 alloc / 2.79 MB |
| FirstProcess/4000 | 2.92 ms / 27886 alloc / 3.67 MB |

> `BenchmarkParityConcurrent` 对机器并发负载敏感；另一轮 `GOMAXPROCS=16`
> 单包运行得到 219 ns / 1 alloc（v1 参考 440–500 ns / 4）。所有 engine 行
> 的分配数低于或等于 v1，命令/全命中行 CPU 低于 v1。

### 3.2 其他模块（`-p` 默认多包并行运行的 matrix 输出摘要）

多包 matrix 命令按 issue 原样执行时 Go 会并行运行多个测试进程，受 CPU
争用影响绝对值偏高；下列仅用于核对量级与无回归趋势（v1 参考见前序报告）：

| 模块 / 场景 | 本轮结果 | v1 / 历史参考 |
|---|---:|---:|
| command `/ping` | 18 ns / 0 | 167 ns / 5 |
| command 两参数 | 128 ns / 2 | 343 ns / 7 |
| permission owner→admin | 42 ns / 0 | 105 ns / 0 |
| permission 10 grants miss | 295 ns / 0（并行争用；旧报告 190 ns） | 99 ns / 0（map vs slice 已知差异） |
| state/filestore Put@10 | ~0.65 ms | ~0.77 ms（v2 历史） |
| state/sqlitestore Put/Get | ~62 µs / ~16.6 µs | ~62–64 µs / ~17 µs |
| fsm Get | 322 ns / 3 | post-#244 基线见 FSM_STATE 报告 |
| onebot 私聊/群@/群图 | 3.9 µs / 5.7 µs / 5.7 µs | 3.7–6.1 µs（历史） |

### 3.3 未完全达到的理想目标（诚实记录）

- #190 计划中的 100 全命中理想值是 pre-#226 的 ~1.78–1.9 µs / 1 alloc；
  当前为 **~2.5–2.7 µs / 1 alloc**。原因是 #226/#244 要求每个命中 handler
  的 Context 身份可被保留，不能再把所有 handler 复用到一个 576 B Context；
  100 个 16 B 独立视图 + 事件数据的最小连续分配为 2304 B，默认 GC 下比
  pre-#226 单 Context 多约 0.6–0.7 µs 扫描/零化成本（`GOGC=off` 时本轮
  实测约 1.88–2.28 µs）。当前仍显著优于 v1（6.9 µs / 4 allocs）且满足 1
  alloc/op，但若验收严格要求 ≤1.9 µs 含默认 GC，需要进一步引入显式
  Context 生命周期/视图 API 或降低每事件视图字节。
- `BenchmarkParityReply` 中位数 748 ns（单次 run 波动约 744–824 ns；5 allocs），
  分配数优于 ~700 ns / 7 allocs 的旧目标，时间在噪声边缘略高于 700 ns；
  dedup/SHA-256 与 effect 值构造是主要成本，格式未改变。
- 未执行成对 v1 harness：当前机器没有 `../remilia-v1` 工作树；报告使用
  历史报告中同机 v1 参考数字，并已在当前 HEAD 重新运行完整 v2 矩阵。

## 4. pprof 复核

按 #190 的命令生成并检查 CPU/alloc_space/block/mutex profile（profile 文件
只写入临时目录，未提交仓库）：

```bash
go test ./engine -run '^$' \
  -bench 'BenchmarkParityCommandWithGeneric/1000|BenchmarkParityGenericAllMatch/100' \
  -benchtime=2s -cpuprofile=cpu.pprof -memprofile=mem.pprof \
  -blockprofile=block.pprof -mutexprofile=mutex.pprof
go tool pprof -top -nodecount=30 cpu.pprof
go tool pprof -top -alloc_space mem.pprof
```

- `alloc_space`：只有 `newContextBundle`（mixed 事件 576 B）与
  `newInlineContextArena`（100-match 事件 2304 B）两个分配点，均为每事件
  1 次；无 per-hit Context 分配。
- CPU top：`dispatchCandidates` ~19%、`dispatchLazyCandidates` ~13%、
  `matchRules` ~5%、`invoke` ~7%、GC 扫描/零化（`scanObject`、
  `memclrNoHeapPointers`、`mallocgcSmallScanHeader`）合计 ~20%；
  符合“每事件固定 Context + 匹配/handler 循环”的结构。
- mutex profile：~99.9% 为 runtime GC 锁；业务锁仅 `Context` 共享 ext/
  ordinal 路径（采样 <1 ms），无新热点。
- retained stress：`go test -race -count=1 ./engine -run
  'TestRetainedContext|TestContextIsNotReused' -memprofile=engine-mem.pprof`
  通过；`go tool pprof -top -inuse_space engine-mem.pprof` 的常驻堆仅为
  runtime/flag/time 初始化（~1.5 MB），没有随事件数线性增长的 engine
  Context 保留。

## 5. 测试与验证证据

本轮修复后实际执行的检查（全部通过）：

- 引擎单元/回归/生命周期：
  `go test -count=1 ./engine -run 'TestCommandIndexPreservesPriorityAndOrder|TestCommandIndexDefinitionAliasesAndAllKinds|TestCommandIndexWhitespaceAfterPrefix|TestIndexedMatcherHonorsStructuralConstraints|TestIndexedMatcherSkipsRedundantChecks|TestContextIsNotReusedAcrossEvents|TestRuleSeesOwnHandlerIdentity|TestRetainedContextKeepsHandlerIdentity|TestMiddlewareAddedAfterFirstProcessInvalidatesChain|TestMatcherMiddlewareAddedAfterFirstProcessRuns|TestRegisterAfterFirstProcessInvalidatesCandidates|TestRemoveGroupAfterFirstProcessInvalidatesCandidates|TestProcessCommandMiddlewareAndReply|TestPanicReturnsHandlerError|TestPerEventContextAllocationBudget|TestRetainedContextsStayIndependentAcrossEvents' -v`
- 权限/ACL/导入器/sqlite：
  `go test -count=1 ./builtin/permission -run 'TestGrantMatchesV1Wildcard|TestCanManagePermissionPreventsEscalation|TestAdminCannotGrantOwnerWildcard|TestAuthorizeAcceptsImportedColonWildcard|TestImportedModeratorAuthorizesChatAdmin|TestRoleResourceWildcard' -v`；
  `go test -count=1 ./builtin/acl -run 'TestACLRemoveAllowEntryUnblocks|TestACLClearAllowDisablesAllowlist|TestACLModePersistsAcrossRestart' -v`；
  `go test -count=1 ./cmd/remilia-import -run 'TestExpandV1Role|TestModeratorExpandsToChatAdmin|TestLoadACLDisabledModeKeepsEntriesInactive|TestImporterPreservesExactV1Permissions|TestImporterPreservesStarColonStar|TestBuiltinRolesKeepExpansions|TestImportRerunPreservesV2Grants|TestImportRerunDoesNotResurrectRevokedV1Grant' -v`；
  `go test -count=1 ./state/sqlitestore`
- dedup/QQ：`go test -count=1 ./effect ./event -run 'TestMakeDedupKeyFormatCompatible|TestMakeDedupKey|TestMakeShardKey|TestMakeStreamDedupKey' -v`；
  `go test -count=1 ./transport/qq -run 'TestDecodeProductionShapedPayloads' -v`；`go test -count=1 ./transport/qq`。
- 变更包 race：`go test -count=1 -race ./engine ./event ./effect ./transport/qq ./observability ./builtin/permission ./builtin/acl ./state/sqlitestore ./cmd/remilia-import`。
- 全量：`go test -count=1 ./...`；`go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...`；`go vet ./...`；`golangci-lint run ./...`；`go run ./tools/pluginlint ./builtin/... ./plugin`。
- 基准命令：
  - `go test -count=1 ./engine -run '^$' -bench 'BenchmarkParityEmpty$|BenchmarkParityCommand/1/HitLast$|BenchmarkParityGenericAllMatch/100$|BenchmarkParityCommand/1000/HitLast$|BenchmarkParityCommand/4000/HitLast$|BenchmarkParityCommandWithGeneric/1000/HitLast$|BenchmarkParityReply$' -benchmem -count=3 -benchtime=500ms -cpu=1`
  - 完整引擎：`go test -count=1 ./engine -run '^$' -bench 'BenchmarkParity' -benchmem -count=3 -benchtime=500ms -cpu=1`
  - Issue 指定的多包矩阵：`go test -count=1 ./engine ./command ./builtin/permission ./state/filestore ./state/sqlitestore ./fsm ./transport/onebot -run '^$' -bench 'BenchmarkParity' -benchmem -count=3`

## 6. 已知限制与后续

1. 规则在 lazy 路径的首个 handler 执行前复用 scratch 视图：规则同步执行时
   看到当前 matcher 的完整身份与共享 ext；handler/middleware 的保留身份
   契约保持（有生命周期/保留测试）。若未来要求规则也能在返回后保留
   `*Context`，需要把 rule 视图也纳入独立分配。
2. 100 全命中 matcher 的 1 alloc / 2304 B 是为满足 #226/#244 的最小安全
   成本；要与 pre-#226 的 1.78–1.9 µs 完全持平，需要评估更小的视图表示或
   显式生命周期 API（不能在未提供 API 前跨事件池化 Context）。
3. 多包 matrix 命令并行跑包会放大绝对值；回归比较应以单包 `-cpu=1` 中位数
   为准。
