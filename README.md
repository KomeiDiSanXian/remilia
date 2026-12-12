# Remilia

Remilia v2 是面向“多账号 × 多实例”的运行时，现已提升为仓库根模块。
v1 冻结在 `v1-archived` 分支，只做安全修复；`master` 只包含 v2。

设计依据：

- [34 — v2 缺陷审计](docs/notes/34-v2-defect-audit.md)
- [35 — v2 接口决策（ADR）](docs/notes/35-v2-interface-decisions.md)
- [36 — v2 MVP 实施计划](docs/notes/36-v2-mvp-plan.md)
- [37 — v1 → v2 迁移差距](docs/notes/37-v1-v2-migration-gap.md)
- [40 — v1/v2 功能对齐审计](docs/notes/40-v1-v2-parity-audit.md)
- [v1 → v2 迁移与灰度](docs/02-user-guides/V2_MIGRATION.md)
- [v1/v2 独立性能对照](docs/05-performance/V1_V2_PARITY_2026-12.md)
- [pprof 性能剖析与优化](docs/05-performance/V1_V2_PPROF_2026-12.md)
- [pprof 第三轮复核](docs/05-performance/V1_V2_PPROF_R3_2026-12.md)
- [v2 运维与故障排查](docs/02-user-guides/V2_TROUBLESHOOTING.md)

## 已实现（M0–M3 主体 + M4/M5 首片 + 迁移第一批）

- `identity`：账号/租户/实例标识
- `event`：wire 事件、`DedupKey`、`Seq`、JSON codec
- `effect`：效果与幂等键、内存 outbox、`fileoutbox`（fsync + commit 帧 + replay）
- `transport`：`Source`/`Codec`/`Sink` 接口、mock、webhook、OneBot 反向/正向 WS + `http_post`（含 notice/request/撤回）、Telegram polling/webhook、Milky、Satori WS/webhook、Discord gateway/interactions、QQ 官方 webhook/WS gateway（Ed25519 + passive msg_id/msg_seq + 分片媒体）、企业微信长连接/ webhook（AES 回调 + response_url + 分片媒体）、Terminal
- `spool`：接口 + 内存、WAL、Redis Streams（commit 水位 + done）
- `lease`：接口 + 内存、Redis（standard）、etcd（strict）、K8s（strict）、本地文件锁
- `state`：接口 + 内存、文件快照、SQLite（单行更新，推荐持久化）、Redis 共享存储、`Scoped` 账号隔离、Redis `DedupStore`
- `runtime`：`AccountRuntime`、有界 `ChatRunner`、`AccountManager`（续租/self-fence/接管）
- `engine`：同步 `Engine`、命令定义/别名/参数/flag/子命令、per-matcher middleware、block、权限执行
- `command` / `fsm` / `scheduler` / `permission`：命令解析、多步会话、定时任务、账号级权限
- `plugin`：Manifest/Registry/Scope 校验、Account Host、插件配置/日志/启停/运行期 reload；内置 `ping`、`permission`、`help`、`about`、`customcommands`、`autoresponder`、`welcome`、`keywordfilter`、`broadcast`、`antispam`、`remind`、`stats`、`acl`、`auditlog`、`moderation`、`verifycode`、`messagelog`、`subscription`、`jobs`、`lang`、`logviewer`、`admin`、`dice`、`pluginctrl`

## 测试

```bash
go test -count=1 -race -shuffle=on ./...
go vet ./...
```

Redis/etcd 集成测试通过 `REDIS_URL` / `ETCD_ENDPOINTS` 启用，未设置时跳过。

## 运行

```bash
cp config.example.yaml config.v2.yaml
go run ./cmd/remilia --config=config.v2.yaml
```

也可以使用发布产物：

```bash
./remilia --config=config.v2.yaml --check
./remilia --config=config.v2.yaml
```

容器/systemd 示例见 `deploy/v2/`；镜像为 `ghcr.io/komeidisanxian/remilia`。

在 OneBot 实现（NapCat/Lagrange 等）里把每个账号的反向 WS 指向配置中的
`onebot.listen`；`/ping` 会回复 `pong`。

`ha.lease.backend` 支持 `memory`、`file`、`redis`、`etcd`、`k8s`；
`ha.spool.backend` 支持 `wal`、`redis`；`ha.outbox.backend` 支持 `file`、`redis`。
`file` 仅用于单机多进程互斥，`memory`/`wal` 是单进程模式；跨机 HA 用
`etcd`/`k8s` + `redis` spool + `redis` outbox。

注意：`outbox.backend: file` 在 kill -9 时仍有跨机效果丢失/重复窗口；
`outbox.backend: redis` 让效果随账号迁到新 owner；发送侧会用共享 `sent:` 去重
抑制“已发送但 commit 丢失”的重放。`Send→Mark` 之间崩溃仍可能重复，gateway
按 `DedupKey` 去重仍是最终兜底。

## Admin API 与 metrics

配置 `admin.listen` 后启动只读管理面（默认不启用）：

- `GET /healthz`：进程存活；
- `GET /readyz`：就绪（可挂 readiness hook）；
- `GET /api/v1/accounts`：期望账号的 `owned`/`ready`、`owner`、`epoch`、租约过期时间、spool 与事件计数；
- `GET /api/v1/leases`：租约视图；
- `GET /api/v1/shards`：每个账号的 source 分片视图（OneBot `supported=false`；chat 级分片待 A2）；
- `GET /metrics`：Prometheus 文本，含 `remilia_v2_account_owned`、`remilia_v2_account_ready`、
  `remilia_v2_lease_epoch`、`remilia_v2_spool_pending`、事件生命周期计数
  （`remilia_v2_events_*_total`、`remilia_v2_effects_total`）和 `remilia_v2_build_info`，
  label 为 `node/tenant/platform/account`；被动回复过期计数
  `remilia_v2_effect_expired_total{policy}`，跨 scope 依赖陈旧
  `remilia_v2_dependency_stale{plugin,scope,name}`。

设置 `admin.token` 后，除健康检查外的路径要求 `Authorization: Bearer <token>`。

## 约束

- 事件是不可变 wire 结构；平台原始 payload 不进处理契约。
- `DedupKey` 是确定性入口幂等键；`Event.ID` 只用于追踪。
- `Effect.DedupKey` 由 `Event.DedupKey + handlerID + ordinal` 组成。
- 插件作用域为 `Account` / `Node` / `Cluster`，依赖方向只能向更宽作用域。
- 原生 Go 插件是编译期链接、同进程、可信代码；不承诺隔离。
