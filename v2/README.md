# Remilia v2

v2 是面向“多账号 × 多实例”的运行时重构；v1 继续维护，v2 独立 module、独立发布节奏。

设计依据：

- [34 — v2 缺陷审计](../docs/notes/34-v2-defect-audit.md)
- [35 — v2 接口决策（ADR）](../docs/notes/35-v2-interface-decisions.md)
- [36 — v2 MVP 实施计划](../docs/notes/36-v2-mvp-plan.md)

## 当前阶段（M0）

M0 只冻结接口与内存实现，不接真实平台：

- `identity`：账号/租户/实例标识
- `event`：wire 事件、`DedupKey`、`Seq`、JSON codec
- `effect`：效果与幂等键
- `transport`：`Source`/`Codec`/`Sink` 接口 + mock
- `spool`：接口 + 内存实现
- `lease`：接口 + 内存实现（fencing epoch）
- `state`：接口 + 内存实现（CAS/TTL）

## 测试

```bash
cd v2
go test -count=1 -race -shuffle=on ./...
go vet ./...
```

## 运行 all-in-one（OneBot 反向 WS）

```bash
cd v2
go run ./cmd/remilia \
  --account=10001 \
  --listen=127.0.0.1:8080 \
  --spool-dir=data/spool \
  --outbox-dir=data/outbox
```

然后在 OneBot 实现（NapCat/Lagrange 等）里配置反向 WS 地址
`ws://127.0.0.1:8080/`；`/ping` 会回复 `pong`。当前是单账号、单进程模式，
spool 使用本地 WAL，outbox 使用本地 fileoutbox。

## 约束

- 事件是不可变 wire 结构；平台原始 payload 不进处理契约。
- `DedupKey` 是确定性入口幂等键；`Event.ID` 只用于追踪。
- `Effect.DedupKey` 由 `Event.DedupKey + handlerID + ordinal` 组成。
- 插件作用域为 `Account` / `Node` / `Cluster`，依赖方向只能向更宽作用域。
- 原生 Go 插件是编译期链接、同进程、可信代码；不承诺隔离。
