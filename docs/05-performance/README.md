# 性能文档

> **状态：当前索引**（最后验证：2026-12-13）

性能结论必须附带日期、commit、硬件、Go 版本、构建参数和测试范围。当前所有 v2 报告都是 **pre-#244** 快照；PR #244 修改了 engine/FSM/state/WAL/fileoutbox，post-#244 复测待 #181/#247。

| 文档 | 状态 | 范围 |
|---|---|---|
| [V1_V2_PARITY_2026-12](V1_V2_PARITY_2026-12.md) | 历史（pre-#244） | v1/v2 热路径、持久化、平台解码对照 |
| [V1_V2_PPROF_2026-12](V1_V2_PPROF_2026-12.md) | 历史（pre-#244） | 第二轮 pprof：引擎/注册/FSM/OneBot |
| [V1_V2_PPROF_R3_2026-12](V1_V2_PPROF_R3_2026-12.md) | 历史（pre-#244） | 第三轮剩余热点复核 |
| [V2_BASELINE](V2_BASELINE.md) | 历史（pre-#244） | v2 MVP 可重复基准 |
| [PERFORMANCE_REPORT](PERFORMANCE_REPORT.md) | 历史（v1） | v1 吞吐/延迟/内存；复现需 `v1-archived` |

## 验收要求

- [ ] 每份报告写明日期、commit、硬件、Go 版本、构建参数
- [ ] 明确 pre/post #244；不要把 pre-#244 结论当作当前结论
- [ ] 复现命令在当前分支可执行，或明确标注需 `v1-archived`
- [ ] FSM/state/WAL/outbox 的变化在报告中说明
- [ ] 新报告加入本索引和 `mkdocs.yml` 导航
