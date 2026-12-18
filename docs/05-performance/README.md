# 性能文档

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

性能结论必须附带日期、commit、硬件、Go 版本、构建参数和测试范围。当前
HEAD 的引擎 post-#244 复测见 [POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md)，
FSM/state 专项复测见 [FSM_STATE_2026-12](FSM_STATE_2026-12.md)；其余下列报告是
**pre-#244 历史快照**（PR #244 修改了 engine/FSM/state/WAL/fileoutbox），
不要再把它们当作当前 HEAD 证据。

| 文档 | 状态 | 日期 / commit / 范围 |
|---|---|---|
| [POST_244_ENGINE_2026-12](POST_244_ENGINE_2026-12.md) | **当前（post-#244）** | 2026-12-18；`2b28aaed`（HEAD `b12a83a6`）；#164/#190/#192 修复与引擎/模块复测、pprof 与本轮验证证据 |
| [FSM_STATE_2026-12](FSM_STATE_2026-12.md) | **当前（post-#244 专项）** | 2026-12-13；`5855fdd9`；FSM 缓存与 state 后端复测（#181 收尾） |
| [V1_V2_PARITY_2026-12](V1_V2_PARITY_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `5d9b3dce`；热路径、持久化、平台解码对照 |
| [V1_V2_PPROF_2026-12](V1_V2_PPROF_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `1b98c965`；第二轮 pprof：引擎/注册/FSM/OneBot |
| [V1_V2_PPROF_R3_2026-12](V1_V2_PPROF_R3_2026-12.md) | 历史快照（pre-#244） | 2026-12-12；v1 `430789eb` / v2 `88ebdb31`；第三轮剩余热点复核 |
| [V2_BASELINE](V2_BASELINE.md) | 历史快照（pre-#244） | 2026-12-12；`fddbecc0`；v2 MVP 可重复基准 |
| [PERFORMANCE_REPORT](PERFORMANCE_REPORT.md) | 历史（v1） | 2026-10-13；v1 吞吐/延迟/内存；复现需 `v1-archived` |

## 验收要求

- [ ] 每份报告写明日期、commit、硬件、Go 版本、构建参数
- [ ] 明确 pre/post #244；不要把 pre-#244 结论当作当前结论
- [ ] 复现命令在当前分支可执行，或明确标注需 `v1-archived`
- [ ] FSM/state/WAL/outbox 的变化在报告中说明
- [ ] 新报告加入本索引和 `mkdocs.yml` 导航
