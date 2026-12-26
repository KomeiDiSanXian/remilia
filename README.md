# Remilia

Remilia v2 是面向「多账号 × 多实例」的 Go 1.27 多平台机器人运行时。`master` 只包含 v2；v1 冻结在 `v1-archived` 分支，只做安全修复。

## 版本线

- **Framework**：`v2.x.y`，tag `v2.x.y`；公共 Go API、配置 schema、event/effect wire、state 语义。
- **Distribution**：`remilia-v2.x.y`，tag `remilia-v2.x.y`；binary + 内置插件 + 配置。minor 跟随 framework，patch 独立。
- **Plugin**：`plugin.Manifest.Version`，每个插件独立 semver。

详见 [41 — v2 版本模型](docs/notes/41-v2-versioning.md)。

## 快速开始

```bash
cp config.example.yaml config.v2.yaml
# 编辑 accounts[].onebot 等配置；数据目录不要指向 v1 的 data/
go run ./cmd/remilia --config=config.v2.yaml --check
go run ./cmd/remilia --config=config.v2.yaml
```

把 OneBot（NapCat/Lagrange 等）的反向 WS 指向 `ws://127.0.0.1:8080/`，在群里发送 `/ping`，应回复 `pong`。

也可以使用发布产物：

```bash
./remilia --config=config.v2.yaml --check
./remilia --config=config.v2.yaml
```

容器/systemd 示例见 `deploy/v2/`；镜像为 `ghcr.io/komeidisanxian/remilia`。单机与多节点 HA 的支持范围、依赖清单和示例见 [v2 部署模式](docs/v2/deployment-modes.md)。

## 当前能力

| 层 | 能力 |
|---|---|
| 运行时 | durable spool（WAL/Redis Stream）、lease/fencing（memory/file/Redis/etcd/K8s）、file/Redis outbox + DLQ、runtime.Runtime/AccountManager、多账号隔离 |
| 传输 | OneBot（reverse/forward/http_post）、Telegram（polling/webhook）、Milky、Satori（WS/webhook）、Discord（gateway/interactions）、QQ 官方（webhook/WS gateway）、企业微信（长连接/webhook）、Terminal |
| 功能层 | 命令/别名/类型化参数与校验/flag/子命令、权限、FSM、scheduler/job、i18n、state（memory/file/sqlite/Redis）、AI/MCP/知识库、29 个 builtin 插件 |
| 运维 | admin API（只读视图 + RBAC 写端点）、Prometheus metrics、OpenTelemetry tracing/pprof/coredump、`--check`、`remilia doctor`、`remilia-dlq`（Redis outbox/egress DLQ）、`remilia dlq handlers`（handler DLQ 检查/重投）、`remilia storage inspect\|repair`（存储诊断/安全修复）、`remilia state reencrypt`（离线密钥轮换）、`remilia-import`、`remilia-replay`（离线回放/diff） |

平台/插件细节见 [v2 文档](docs/README.md)。

## Admin API 与 metrics

配置 `admin.listen` 后启动管理面（只读视图 + RBAC 写 API）：

- 只读/健康：`GET /healthz`、`GET /readyz`
- 只读视图：`GET /api/v1/accounts`、`GET /api/v1/leases`、`GET /api/v1/shards`
  - `accounts` 包含本节点未持有的账号（`owned: false`），用于 readiness 观测；
  - `leases` 只返回本节点实际持有的租约，不会为未持有账号伪造 owner/epoch/expiry（#256）。
- 审计与指标：`GET /api/v1/logs`、`GET /metrics`（Prometheus）
- 写端点（需 operator/owner）：插件 reload/enable/disable、FSM 取消、任务 run/cancel、账号 drain；owner-only `POST /api/v1/config/reload`（只应用 `logging.*` 热加载子集）与 `PUT /api/v1/config`（校验后原子持久化完整配置、保留 `<config>.bak`、失败回滚并报告 `restart_required`，#452）

配置 `admin.tokens`（命名规则 + viewer/operator/owner 角色）后，除健康检查外的路径要求 `Authorization: Bearer <token>`；非回环监听必须至少配置一条 token 规则（`--check` 会提前拒绝缺少 token 的公开监听地址）。写端点支持 `Idempotency-Key`、JSONL 审计与 `X-Request-Id`；配置写入的响应/审计/日志不泄露密钥。headless-first GUI 决策见 [写 API 与 RBAC](docs/02-user-guides/WRITE_API.md)。

## 开发与测试

```bash
go build ./...
make test          # go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...
go vet ./...
go run ./tools/pluginlint ./builtin/... ./plugin
```

Redis/etcd 集成测试通过 `REDIS_URL` / `ETCD_ENDPOINTS` 启用，未设置时跳过。

## 文档

- [v2 文档首页](docs/README.md)
- [v2 快速开始](docs/v2/getting-started.md)
- [v2 部署模式（Single Node 与分布式 HA）](docs/v2/deployment-modes.md)
- [v1 → v2 迁移与灰度](docs/02-user-guides/V2_MIGRATION.md)
- [v2 运维与故障排查](docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 管理 API](docs/02-user-guides/API_SERVER.md) 与 [写 API/RBAC](docs/02-user-guides/WRITE_API.md)
- [v2 内置插件](docs/v2/builtin-plugins.md)
- [v2 架构总览](docs/v2/architecture.md)
- [v2 API 稳定性承诺](docs/v2/api-stability.md)
- [文档规范](docs/STYLE_GUIDE.md)

v1 文档保留在 `docs/` 中并标注为历史；迁移前请先确认目标账号的平台/插件在 v2 的覆盖范围内。

## 约束

- 事件是不可变 wire 结构；平台原始 payload 不进处理契约。
- `DedupKey` 是确定性入口幂等键；`Event.ID` 只用于追踪。
- `Effect.DedupKey` 由 `Event.DedupKey + handlerID + ordinal` 组成。
- 插件作用域为 `Account` / `Node` / `Cluster`，依赖方向只能向更宽作用域。
- 原生 Go 插件是编译期链接、同进程、可信代码；不承诺隔离。
- 外部 WASM 插件通过 `plugin/wasm` 在 wazero 沙箱运行（`external_plugins`）；`source: process` 未实现，Manifest 校验会明确拒绝。
- 同一账号不得 v1/v2 双跑；v2 数据目录必须与 v1 `data/` 分离。
