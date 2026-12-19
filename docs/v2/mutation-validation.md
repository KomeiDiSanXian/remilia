# v2 变异与故障注入验证规范

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文记录高风险模块的变异/故障注入验证目录、已执行证据、重复执行方法与周期，是 [v2 测试分类、行为契约与质量门禁规范](./testing.md) 第 5 节与 [Issue / PR 验收与验证规范](./acceptance.md) 的执行附件。

变异验证用于回答：**如果实现故意出错，测试是否真的失败？** 它是周期性/Release 前的有效性验证，不是每个 PR 的强制门禁；自动化只检查证据字段是否完整，不得用正则或脚本解析测试源码来判断测试正确性，结论由代码审查与红/绿证据负责。

## 1. 执行原则

- 仅在本地/专项分支临时修改实现或测试钩子，确认目标测试失败（红），随后恢复代码并确认通过（绿）；不得提交变异补丁。
- 每个变异必须绑定：高风险不变量、具体错误实现、应失败的测试/命令、红/绿结果与证据链接。
- 不依赖外部账号或真实平台；本地 mock/httptest/WAL/SQLite/Redis/etcd service 即可复现。依赖 `REDIS_URL`/`ETCD_ENDPOINTS` 的测试在未配置环境时显式跳过，由 CI service 执行，不能把跳过记为通过。
- 新发现“错误实现仍通过”的存活变异必须补测/加强断言并记录回归测试；若确因设计边界无法覆盖，写明 `Exception: <原因>`、风险与 follow-up。
- 变异验证不能替代确定性、隔离性、组件契约、集成、系统/故障与性能稳定性测试本身。

## 2. 高风险模块变异目录

下表为当前已执行并记录红/绿证据的目录。命令默认在仓库根目录执行，使用 `-count=1 -race` 与明确超时。

| 模块 | 目标不变量 | 变异/错误实现 | 应失败的测试/命令 | 证据 |
|---|---|---|---|---|
| State / persistence | CAS 只有匹配值可写；DeleteIf 不匹配不删 | `state/memory.go` 删除 CAS 的 `bytes.Equal` 比较 | `go test -count=1 -race ./state -run TestStateConformance/CASLinearizability` | PR #470（合并 `6115bf2a`） |
| State / persistence | TTL 在 CAS/DeleteIf 中保留或按约定刷新 | `state/filestore/filestore.go` CAS 不复制 `cur.ExpiresAt` | `go test -count=1 -race ./state/filestore -run TestStateConformance/TTLPreservation` | PR #470 |
| State / persistence | 失败保存不得暴露内存中未落盘修改 | `state/filestore/filestore.go` 将 `rollbackEntry` 改为空操作 | `go test -count=1 -race ./state/filestore -run TestFilestoreFaultSaveFailureRollsBackMemoryAndDisk` | PR #477（#474） |
| State / persistence | 空 namespace/key 跨后端校验一致 | 移除 `ValidateKey`/`ValidateNamespace` 调用 | `go test -count=1 -race ./state -run TestStateConformance/ValidationParity` | PR #470（#463） |
| Spool | Receipt 去重/未知 Commit 语义 | `spool/memory.go` `Append` 跳过 receipt 去重查找 | `go test -count=1 -race ./spool -run TestMemorySpoolContract` | PR #470 |
| Spool / WAL | 提交写失败不得推进 watermark | `spool/wal/wal.go` 忽略 `writeCommit` 错误 | `go test -count=1 -race ./spool/wal -run TestWALFaultCommitFailuresDoNotAdvanceWatermark` | PR #477（#400） |
| Spool / WAL | 撕裂的历史归档尾部必须修复而不是永久污染 | 移除 `spool/wal/history.go` `repairHistoryTail` 调用 | `go test -count=1 -race ./spool/wal -run TestWALRepairsTornHistoryTailBeforeAppend` | PR #477（#475） |
| Spool / Redis Stream | 重复 Commit 不重复计数 stats | 回退 `commitScript`/`Commit` 的 changed 判断 | `REDIS_URL=... go test -count=1 -race ./spool/redisstream -run 'TestRedisStream|Contract'` | PR #470（#464） |
| Spool reclaim / quota | 配额压力下先回收已提交记录且不得超额；未提交记录保留 | `spool/wal/wal.go` `reclaimableLocked` 直接返回 `0, 0`（跳过回收） | `go test -count=1 ./spool/wal -run 'TestCommittedRecordsReclaimed\|TestAppendAtQuotaReclaimsCommitted'` | PR #480 期间在 master 复核（红：`committed entries retained`、`Append at quota: wal: quota exceeded`；恢复绿） |
| Outbox | 未持久化前不得标记 durable | `effect/fileoutbox/outbox.go` 在 `appendFrame` 前标记完成 | `go test -count=1 -race ./effect/fileoutbox -run TestCommitAppendFailureDoesNotMarkDurable` | PR #470 |
| Outbox | 追加失败回滚日志尾部 | `effect/fileoutbox/outbox.go` 跳过 `rollbackAppend` | `go test -count=1 -race ./effect/fileoutbox -run TestOutboxFaultEffectAppendShortWriteRollsBackAndRecovers` | PR #477（#400） |
| Outbox | Close 必须打断 retry backoff 并保留可重放效果 | `effect/fileoutbox/outbox.go` `waitRetry` 改回 `time.Sleep`；`effect/outbox.go` 忽略 `closeCh` | `go test -count=1 -race ./effect ./effect/fileoutbox -run 'TestFileOutboxCloseDuringRetryLeavesEffectForReplay\|TestMemoryOutboxCloseDuringBackoffDoesNotHang'` | PR #470（#462） |
| Outbox | Redis DLQ 损坏条目不得被重放；调度统计准确 | `effect/redisoutbox/redis.go` `valueString` 对 nil 返回 `"<nil>"` 或删除校验 | `go test -count=1 -race ./effect/redisoutbox -run 'TestDecodeDeadLetter\|TestRedisOutbox'` | PR #470（#464） |
| Lease / Runtime / HA | Epoch fencing：旧持有者不能续约/提交/重放 | `runtime` `state.ClaimKey` 固定 epoch 为 0 | `go test -count=1 -race ./runtime -run 'TestEpochScopedDedupDoesNotSuppressNewOwnerReplay\|TestRuntime'` | PR #477（#400） |
| Lease 后端 | 伪造 owner/过期/锁丢失不得续约/释放；并发 Acquire 仅一个赢家 | 移除 Memory owner/epoch 校验或过期 Release 校验；移除 Acquire `ErrHeld` 检查；移除 K8s Renew epoch 校验；移除 File lock-loss Release 校验；Redis Renew/Release 改用默认 owner | `go test -count=1 -race ./lease/... -run 'Test.*LeaseContract\|TestLockLossRenewAndReleaseFenced\|TestRenewAndReleaseRejectForgedOwner'` | PR #479（#397/#478） |
| Lease / Runtime / HA | Drain 各阶段未完成必须报错 | 移除 `runtime/drain.go` `waitSpoolEmpty` 调用 | `go test -count=1 -race ./runtime -run TestRuntimeDrainSpoolStageIncompleteAndRetry` | PR #477（#400） |
| Lease / Runtime / HA | Replay 取消不得在静默 spool 上挂起 | 移除 `runtime/runtime.go` replay 接收/分发处的 `ctx.Done()` select | `go test -count=1 -race ./runtime -run TestRuntimeStartReplayCancellationCleansUp`（带 `-timeout`） | PR #477（#476） |
| Egress | Close 超时必须将未发项写入 DLQ 并返回 | `egress` Dispatcher `Close` 移除 `d.cancel()` | `go test -count=1 -race ./egress -run TestDispatcherCloseTimeoutDeadLettersInFlightAndQueued` | PR #477（#400） |
| Plugin trust / signing | 篡改签名、未知/吊销 key 必须拒绝 | `plugin/trust` 跳过 `VerifyEntrySignature`；`cmd/plugin-sign` 跳过签名校验 | `go test -count=1 -race ./plugin/trust ./cmd/plugin-sign -run 'TestVerify\|TestSign\|Test.*Signature'` | PR #449（合并 `837b0631`） |
| Transport / adapters | 能力声明必须与实际 Encode 一致；前置条件/错误类型明确 | 移除 Satori button `id=` 编码；禁用 Discord 空消息校验；撤销 OneBot `ErrNotSupported` 包装 | `go test -count=1 -race ./transport/conformance -run 'TestCapabilityPaths\|TestActionPrerequisitesRejectMissingFields\|TestUnsupportedActionsReturnTypedError'` | PR #457（合并 `816b1fb1`） |
| Transport / OneBot | 立即断开的新连接后必须继续重连 | `transport/onebot/adapter.go` 恢复 defer-only 清除 `reconnecting`、移除启动 readLoop 前清除 | `go test -count=1 -race ./transport/onebot -run TestOneBotForwardReconnectSurvivesImmediatePostDialDisconnect` | PR #473（合并 `75dffe80`，#472） |
| AI / MCP / KB | 工具授权逐轮生效、历史隔离、密钥不进入回复/提示/审计/日志 | 跳过工具授权检查；移除 `historyEnabled` 守卫；`builtin/ai/redact.go` 返回原文 | `go test -count=1 -race ./ai ./builtin/ai -run 'TestAIToolPermissionRevokedBetweenRounds\|TestAIHistoryCrossChatAndCrossAccountIsolation\|TestAISecretsRedactedAcrossResponsesAuditStatusAndLogs'` | PR #471（合并 `2e3f9d8b`） |
| AI / MCP / KB | 不可用知识库不 panic；工具 panic 转为错误并完成审计 | 移除 `ai/knowledge.go` nil/unavailable 守卫；移除 tool panic recover | `go test -count=1 -race ./ai ./builtin/ai -run 'TestKnowledgeBaseUnavailableStore\|TestRegistryExecutorPanicBecomesError'` | PR #471（#468） |
| AI / KB（#438 摄入/索引） | 确定性块 ID 绑定文档/内容、更新/删除不丢更新、摄入失败或取消回滚旧文档与索引 | `deriveChunkID` 忽略文档/内容改为 `chunk-<index>`；`Ingest` 索引写失败与写文档后取消分支移除 `restoreDocument` | `go test -count=1 ./ai -run 'TestIngestDuplicateUpdateAtomicAndIdempotent\|TestIngestIndexWriteFailureRollsBackDocument\|TestIngestCancelBetweenDocumentAndIndexWritesRollsBack'` | #438 本地红/绿：红 `old chunk id reused after content update: chunk-0`、`doc after index failure rollback ... Title:v2`、`doc after rollback ... Title:v2`；恢复后同命令绿（并发重试/增量不扫描见 `TestReindexRetriesAfterConcurrentMutationWithoutLostUpdates`、`TestIncrementalIndexMutationsDoNotRescan`） |
| AI / KB（#438 检索/嵌入/隔离） | 混合权重生效、向量不可用回退 BM25、租户/命名空间隔离、嵌入维度校验 | 混合分改为仅 `lexNorm`；`normalizeKnowledgeNamespace` 忽略 namespace 且 `state.Scoped` prefix 置空；`hybridHits` 嵌入错误直接返回；删除 `validateEmbeddingResults` 维度校验 | `go test -count=1 ./ai -run 'TestHybridWeightsAndDeterministicRanking\|TestHybridFiltersNamespaceIsolationAndCancellation\|TestHybridFallbackPaths\|TestEmbeddingProviderErrorAndLimits'` | #438 本地红/绿：红 `lexical-heavy hits` 缺向量文档、`channelB cross hits`、`tenantB cross hits`、`embedding provider is unavailable`、`dimension ... <nil>`；恢复后目标单测与 `go test -count=1 -race -shuffle=on ./ai ./builtin/ai ./plugin` 绿 |
| Identity | 关联码并发兑换仅一个赢家；Bind/Unlink 部分失败可回滚/重试 | 移除 redeem consume 守卫；移除 `identity/store.go` Bind/Unlink 回滚 | `go test -count=1 -race ./identity -run 'TestLinkCodeConcurrentRedeemSingleWinner\|TestGraphBindPartialFailurePreservesLinksForRetry\|TestGraphUnlinkPartialIndexFailureRollsBack'` | PR #471（#466） |
| Identity / audit | 审计记录不得保存完整关联码 | 移除 `builtin/identity/identity.go` `redactAuditContent` | `go test -count=1 -race ./builtin/identity -run TestLinkSelfFlowAudited` | PR #450（#445） |
| Interaction | 关闭的 router 不得遗留持久化 token；choice 失败回滚会话/待选项 | 移除 closed-router token 回滚、AwaitChoice emit/save 回滚、ApplyTextChoice clone 或 pending 校验 | `go test -count=1 -race ./interaction -run 'TestRouterClosedRegistrationDoesNotPersistToken\|TestAwaitChoiceRollbackOnFailure\|TestApplyTextChoiceSaveFailureRollsBackSessionView\|TestAwaitChoiceMalformedPendingData'` | PR #471（#467） |
| Interaction / storage | 存储错误可重试且不重复执行/卡住去重 claim | 移除立即返回错误或 CAS 失败处理回归 | `go test -count=1 -race ./interaction -run TestInteractionStorageErrorReturnsErrorAndIsRetryable` | PR #450 |
| JSON / CLI / plugins | 序列化契约、漂移检查、回滚、脱敏、过期、重试、签名 | jsonx 未知成员策略改为拒绝；矩阵 `-check` 恒等；importer 回滚不恢复旧值；auditlog/messagelog 移除脱敏；verifycode 跳过过期；remind emit 失败删除提醒；plugin-sign 跳过验签 | 对应包测试：`go test -count=1 -race ./internal/jsonx ./cmd/transport-matrix ./cmd/remilia-import ./builtin/auditlog ./builtin/messagelog ./builtin/verifycode ./builtin/remind ./cmd/plugin-sign`（各 `-run` 目标测试名见 PR #449 证据） | PR #449（合并 `837b0631`） |
| Plugin Host rollback/cleanup | Setup/Activate 失败必须 teardown 已启动插件、移除 matcher/注册组并回滚状态 | `plugin/host.go` `rollbackSetup` 直接 `return`（跳过 teardown/invalidate/reset） | `go test -count=1 ./plugin -run 'TestSetupFailureRollsBack\|TestActivateFailureRollsBack'` | PR #480 期间在 master 复核（红：`rollback order count = 1, want 2`；恢复绿） |
| Plugin WASM 能力/沙箱（#424） | 能力默认全拒绝并审计；状态跨账号/插件/namespace 隔离与 CAS；HTTP scheme/allowlist 与 secret 脱敏；响应限制 typed error；定时器 reload/teardown 清理；畸形/冲突效果拒绝；node/cluster 事件显式路由 | `plugin/wasm/host.go` 跳过 `hasCapability` 检查或跳过拒绝审计；`plugin/wasm/wasm.go` `scopedState` 去掉账号/插件前缀；`plugin/wasm/host_capabilities.go` CAS 忽略 `old`；`plugin/wasm/host_http.go` 跳过 scheme allowlist；`plugin/wasm/host.go` `redactString` 直接返回原文；`plugin/wasm/wasm.go` 跳过 `ResponseSizeMax` 检查；`plugin/wasm/host_timer.go` `stopTimers` 提前返回；`plugin/wasm/abi.go` 跳过 dedup 冲突检查；`plugin/events.go` `Host.DispatchEvent` 直接返回 `nil` | `go test -count=1 -race ./plugin/wasm -run 'TestCapabilityDefaultDenyAllWithAuditAndMetrics\|TestStateHostCrossAccountAndPluginIsolation\|TestStateHostScopedOperations\|TestHTTPCapabilityPolicyAllowlistLimitsAndSecretRedaction\|TestLimitErrorsAreTypedAndConfigValidated\|TestSchedulerCapabilityTimersFireAndStopOnReload\|TestTimerCloseLeavesNoGoroutines\|TestMalformedOrConflictingEffectsRejected\|TestNodeAndClusterScopeEventDispatch'` | #424 本地红/绿：跳过能力检查 → `state (unavailable)` 而期望 `capability_denied`；跳过拒绝审计 → `audit records = 0, want 7`；去前缀 → 账号 B 读到 `from-a` 而期望 `not_found`；CAS 忽略 old → `cas applied = false, want true`；跳过 scheme allowlist → `unavailable: http: server gave HTTP response to HTTPS client` 而期望 `denied`；跳过脱敏 → 响应头 `X-Echo-Secret:s3cr3t-value-123` 未替换为 `[REDACTED]`；跳过响应限制 → `response limit error = <nil>, want ErrResponseTooLarge+ErrLimitExceeded`；跳过定时器清理 → `jobs after Close = [timer-leak/wasm-timer/leak], want none`；跳过 dedup 冲突检查 → `conflicting_dedup_key: Handle error = <nil>, want ErrProtocol`；跳过事件分发 → node/cluster `dispatched effects = [], want 1`；逐项 `git checkout -- <file>` 恢复后目标测试均绿（`-race`） |
| Plugin WASM 能力与包管理器集成 #424/#427 | 签名 manifest 的 capabilities 写入 external_plugins 并参与运行期 RuntimeManifest/签名哈希；更新/移除/回滚保留 operator 的 config_schema/limits/http 与注释，回滚快照 capabilities 与 manifest 不一致时拒绝 | `plugin/pkgmgr/configedit.go` 去除 RuntimeManifest 能力映射或 `Normalize` 清空 Extra；`plugin/pkgmgr/mutations.go` 跳过快照能力一致性校验 | `go test -count=1 -race ./plugin/pkgmgr -run 'TestCapabilitiesAndOperatorConfigPreservedAcrossLifecycle\|TestRollbackRejectsTamperedSnapshotCapabilities'` | #424 集成红/绿：去除能力映射后 v1 安装报 runtime hash 不匹配；清空 Extra 后 operator 字段丢失（Extra:map[]）；跳过快照能力校验后篡改回滚 err = <nil>；逐项恢复后两测试 `-race` 绿 |
| Updater / import / plugin lifecycle / trust-WASM / observability | 失败回滚、超时围栏、凭据脱敏、归档/符号链接安全 | 见 #401 变更说明（在对应 PR 中记录红/绿） | `go test -count=1 -race ./plugin/... ./builtin/updater ./cmd/remilia-import ./cmd/remilia-replay ./observability ./control ./egress/...` | #401（随 PR 追加） |
| Determinism / #402 | 确定性转换后的测试仍能抓住错误实现 | 移除 `builtin/permission` Revoke 的 `lockPersist`；`effect/fileoutbox.WaitIdle` 在 pending 未清空时提前 `return nil`；`builtin/ratelimit.purgeExpired` 跳过过期判断 | `go test -count=1 -race ./builtin/permission -run TestGrantRevokePersistenceRaceDoesNotResurrect`；`go test -count=1 -race ./effect/fileoutbox -run TestWaitIdleWaitsForCommit`；`go test -count=1 -race ./builtin/ratelimit -run TestPeriodicPurgeAndClose` | #402 本地红/绿：`revoke completed before grant persisted`、`WaitIdle returned before commit`、`periodic purge did not delete expired ban`；恢复后三测试均绿 |
| Determinism / 外部调用回放 #441 | 种子可复现、虚拟时间任务确定性执行、cassette miss 不触网、敏感信息不出现在磁带/错误/报告、非确定性边界显式报告、UTC 归一化跨时区字节一致 | `clock.NewSeededRandom` 忽略 seed 改返回 `NewRandom()`；`cassette` `MissFail` 改为调用 Base 真实传输；`storedHeaders` 跳过敏感头脱敏；`buildNondeterminism` 返回 nil；`report.GeneratedAt` 使用 `time.Local`；`Scheduler.RunDue` 直接 `return nil` | `go test -count=1 -race ./clock ./internal/replay -run 'TestSeededRandom\|TestRunDeterministicReportIsByteIdenticalAcrossRunsAndTimezones'`；`go test -count=1 -race ./cassette -run 'TestMissPolicies/fail_blocks_network_with_redacted_actionable_error\|TestRedactionOfSecretsHeadersQueryAndBody'`；`go test -count=1 -race ./internal/replay -run 'TestRunDeterministicReportsUnrecordedExternalCallsWithoutSecrets\|TestRunDeterministicScheduledJobErrorsAreReported'`；`go test -count=1 ./scheduler ./cmd/remilia-replay -run 'TestSchedulerVirtualTimeRunDueIsDeterministic\|TestReplayCLISubscriptionVirtualSchedulerAndCassetteRecordReplay'` | #441 本地红/绿：红输出摘要 `same seed diverged at sample 0`、`deterministic reports differ`、`err = ... unexpected live network call, want ErrCacheMiss`、`cassette contains secret "auth-secret-sentinel"`、`nondeterminism notes = []`、`scheduled job error not reported`、`order = []`、`replay: scheduler made no progress at ...`；逐项 `git checkout -- <file>` 恢复后对应测试均绿 |
| Plugin package manager / registry CLI #427 | 安装/更新必须验签与拒绝未知/撤销 key 和篡改 artifact；事务/崩溃恢复必须回滚原子文件；回滚前重新校验快照备份哈希与信任策略；降级默认拒绝；lockfile 保留其它插件条目；错误/审计/配置不泄漏 token/查询串/Bearer；归档路径穿越/符号链接/大小上限拒绝 | `plugin/pkgmgr/materialize.go` 跳过 `policy.VerifyDescriptor`；`plugin/pkgmgr/txn.go` `restoreJournal` 直接返回跳过恢复；`plugin/pkgmgr/mutations.go` 跳过 `validateRollbackSnapshot`；`plugin/pkgmgr/manager.go` 禁用 downgrade 条件；`plugin/pkgmgr/manager.go` 在 `lock.Set` 前清空 `lock.Entries`；`plugin/pkgmgr/redact.go` 让 `RedactString` 原样返回；`materialize.go` 跳过原始制品 checksum 比较（仅此一项时仍被后续 wasm/trust 哈希兜底）；叠加跳过 `plugin/trust/policy.go` artifact 哈希比较后篡改制品可安装 | `go test -count=1 ./plugin/pkgmgr -run 'TestInstallRejectsWrongSignatureRevokedKeyTamperedAndManifestDrift\|TestFailedCommitRollsBackAndLeavesFilesUnchanged\|TestCrashRecoveryDuringInstallUpdateRollbackAndRemove\|TestRollbackRejectsCorruptedBackupAndPreservesCurrentState\|TestInstallChannelConstraintSelectionAndDowngradeGuard\|TestUpdateHonorsStoredConstraintAndRefusesDowngrade\|TestRedactStringUnit\|TestTransportErrorRedactsTokenAndURLSecrets'`；CLI/检查集成：`go test -count=1 -race ./cmd/remilia -run 'TestRemiliaPlugin\|TestRemiliaCheckAndDoctor'` | #427 本地红/绿：红输出摘要 `Install err = <nil>, want contains "signature verification failed"`、`revoked ... err = <nil>`、`backups changed`/`artifact ... remains after crash recovery`、`corrupt backup rollback err = <nil>`/`corrupt manifest backup rollback err = <nil>`/`revoked rollback err = <nil>`、`downgrade err = <nil>, want ErrDowngrade`、`install of another plugin dropped weather lockfile entry`、`RedactString leaked "top-secret"`/`error leaked secret`、仅跳过原始 checksum 比较时因错误文本变为 `wasm checksum mismatch` 失败，叠加禁用 trust artifact 哈希后 `Install err = <nil>`；逐项 `git checkout -- <file>` 恢复后对应测试与 `-race -shuffle=on` 均绿 |

所有历史变异的红/绿输出可在对应 PR/Issue 证据与审查记录中追溯；上表记录可重复的变异点与目标测试。

## 3. 初始验证结果与已知边界

- 初始验证覆盖上述目录中的高风险不变量，未发现未处理的存活变异；每个红/绿变异均在恢复后通过完整受影响测试及全量 `-race -shuffle=on` 测试。
- **已修复的假信心**：
  - `TestOneBotForwardReconnectBackoffAndClose` 曾在隐藏竞态下通过，CI 负载下失败；新增确定性 hook 回归后发现初版测试未覆盖“第二次连接立即断开”，测试本身被加强（`TestOneBotForwardReconnectSurvivesImmediatePostDialDisconnect`，PR #473）。
  - #457 仅用子串检查 capability 时无法发现错误编码；改为结构化 payload/错误类型断言后，删除 button 编码/`ErrNotSupported` 包装会使测试失败。
  - #394/#449 的 jsonx/矩阵/回滚/脱敏变异验证暴露并补齐多处断言。
- **明确 Exception（设计/环境边界，非测试遗漏）**：
  - Redis/etcd 的真实多节点分区、全量数据丢失后 epoch `INCR` 重置为 1 的单调性需要持久化/设计保证；现有测试验证旧持有者被拒绝、恢复后重新接管，但不承诺全量数据丢失后的 epoch 单调性（风险记录于 #400/#397 范围）。`Exception: requires design-level persistence guarantee, tracked risk in #400/#397`。
  - 真实第三方平台（Telegram/QQ/OneBot 等）的远端服务器行为与认证不纳入变异验证；使用本地 `httptest`/WebSocket mock 验证前置条件、错误类型、重连/分片/管理接口，平台侧被动窗口等不可观测部分已在 conformance README 标注。
  - Redis/etcd 变异的执行需要 `REDIS_URL`/`ETCD_ENDPOINTS` 或 CI services；本地未配置时跳过并显式记录，不以跳过视为通过。

## 4. 重复执行方法

1. 选择目录行，确认当前分支干净（`git status --short` 为空）。
2. 临时应用变异（直接编辑目标文件，或在测试钩子/可注入点模拟错误实现）；记录 `git diff -- <file>` 作为证据。
3. 运行对应命令，确认测试**失败/超时/panic 且失败原因与变异一致**；保存关键红输出。
4. 恢复文件（`git checkout -- <file>` 或手工还原并确认 `git diff` 为空），重新运行目标测试确认通过；再按需运行受影响包 `go test -count=1 -race -shuffle=on`。
5. 在 PR/Issue 验证证据中记录：变异点、命令、红输出摘要、恢复后绿输出、未覆盖风险/follow-up；不得提交变异补丁。
6. 重复/CI 运行使用 `-count=20`/`-shuffle=on` 验证并发敏感测试时，只用确定性断言与可观测屏障，不靠延长 sleep。

## 5. 周期与实施位置

- **每次 Release 前**：发布负责人按 [发布 runbook](../04-operations/RELEASE_RUNBOOK.md) 的 Release verification 要求复核本目录，确认本版本涉及的高风险模块有红/绿或既有证据；必要时重跑受影响行，结果链接记录在 Release/Issue/Milestone 证据中（`release-verify.yml` 自动检查流程与证据完整性，不解析测试源码）。
- **每季度或重大状态机/持久化/租约/传输/AI权限变更后**：完整复核目录并更新证据；新增高风险模块必须在本文件追加变异行。
- **Nightly/专项**：`nightly-tests.yml` 的 fault/fuzz/benchmark/soak 覆盖与变异目录互补，不替代人工变异验证；测试有效性回归（如 CI flake 暴露真实竞态）应固化为确定性回归测试并记入本文件。
- **记录位置**：PR 验证证据、Issue 关闭证据、Milestone/Release 证据；本文与 `docs/v2/testing.md`、`docs/v2/acceptance.md`、`docs/04-operations/RELEASE_RUNBOOK.md` 保持链接同步。

## 6. 相关文档

- [v2 测试分类、行为契约与质量门禁规范](./testing.md)
- [Issue / PR 验收与验证规范](./acceptance.md)
- [发布 runbook](../04-operations/RELEASE_RUNBOOK.md)
- [测试覆盖与质量门禁修复跟踪 #408](https://github.com/KomeiDiSanXian/remilia/issues/408)
