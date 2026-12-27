<div align="center">

# Remilia v2

</div>

> Remilia 受 [wdvxdr1123/ZeroBot](https://github.com/wdvxdr1123/ZeroBot) 架构启发，
> 但为 **完全独立的实现**，不包含 ZeroBot 的任何受版权保护的代码。
> ZeroBot 是 GPL-3.0 许可的开源项目。

<div align="center">

![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&style=flat-square)
[![License: MITNC-1.1](https://img.shields.io/badge/License-MITNC--1.1-red?style=flat-square)](LICENSE)
[![declauded](https://raw.githubusercontent.com/delip/declauded/main/declauded.svg)](https://github.com/delip/declauded)
[![CI](https://github.com/KomeiDiSanXian/remilia/actions/workflows/ci.yml/badge.svg?style=flat-square)](https://github.com/KomeiDiSanXian/remilia/actions/workflows/ci.yml)
[![CodeQL](https://github.com/KomeiDiSanXian/remilia/actions/workflows/codeql.yml/badge.svg?style=flat-square)](https://github.com/KomeiDiSanXian/remilia/actions/workflows/codeql.yml)
[![govulncheck](https://github.com/KomeiDiSanXian/remilia/actions/workflows/vulncheck.yml/badge.svg?style=flat-square)](https://github.com/KomeiDiSanXian/remilia/actions/workflows/vulncheck.yml)
[![Coverage](https://codecov.io/gh/KomeiDiSanXian/remilia/branch/master/graph/badge.svg?style=flat-square)](https://codecov.io/gh/KomeiDiSanXian/remilia)
[![Docs](https://img.shields.io/badge/docs-online-blue?logo=readthedocs&style=flat-square)](https://KomeiDiSanXian.github.io/remilia/)
[![Dependabot](https://img.shields.io/badge/dependabot-enabled-025E8C?logo=dependabot&style=flat-square)](https://github.com/KomeiDiSanXian/remilia/security/dependabot)

配置驱动、多账号 × 多实例、可扩展、可持久化、可观测的多平台机器人运行时

[快速开始](#快速开始) • [文档](#文档) • [示例](#示例) • [贡献](#贡献)

</div>

---

> **版本线**：`master` 只包含 v2。v1 已冻结在 `v1-archived` 分支，仅保留安全修复。
> Framework 版本为 `v2.x.y`（tag `v2.x.y`），Distribution 版本为 `remilia-v2.x.y`（tag `remilia-v2.x.y`），
> 插件使用独立的 `plugin.Manifest.Version`。详见 [41 — v2 版本模型](docs/notes/41-v2-versioning.md)。

## ✨ 特性

### 🚀 核心能力

- **配置驱动的多账号运行时** — 标准使用无需编写 Go 代码；YAML 定义 `accounts[]`，每个账号独立 `spool_dir` / `outbox_dir` / `state_dir`，单进程可托管多个平台账号
- **Durable Spool** — 入站事件先持久化到 WAL（组提交、归档、回放）或 Redis Streams，成功后才 ACK 平台；崩溃后重放未提交事件
- **租约、Fencing 与分布式 HA** — `memory` / `file` / `redis` / `etcd` / `k8s` 租约后端；单调 epoch 注入 effect/dedup/state 写入，失租立即 self-fence；支持计划内 drain handover、placement 调度与多节点接管
- **可靠 Outbox 与 DLQ** — `file` / `redis` outbox 持久化未发送效果，重试、退避、`sent:` 去重与死信；Handler 失败写入 JSONL DLQ，支持 `remilia-dlq` / `remilia dlq handlers` 检查与重投
- **多平台适配** — OneBot（reverse/forward/http_post）、Telegram（polling/webhook）、Milky、Satori（WS/webhook）、Discord（gateway/interactions）、QQ 官方（webhook/WS gateway）、企业微信（长连接/webhook）、Terminal；统一 `Source` / `Codec` / `Sink` 与 `Capabilities`
- **通用入站连接器** — 非平台事件源通过 `connector` SDK 进入标准 spool/engine 路径；内置 HMAC+timestamp webhook 与 RSS/Atom 条件轮询连接器
- **同步 COW 引擎与命令系统** — 索引化命令路由、别名、类型化 `Argument`、flag、子命令、参数校验与 `OnDefinition` 帮助元数据；可组合 handler 中间件（Dedup/Cooldown/Timeout/Retry/CircuitBreaker）与权限 Authorizer
- **FSM、调度器与作业** — 多步会话（缓存、世代 CAS、墓碑）；scheduler 支持 Every/After/Cron、IANA 时区、jitter、missed policy 与持久化；job 支持重试、退避、链式、有界历史与 lease epoch fencing
- **插件系统** — 函数式 `Factory` / `Descriptor` / `Manifest`；Account / Node / Cluster 三级作用域；版本化依赖、`ConfigSchema` 校验、`Setup → Activate → Deactivate → Teardown` 生命周期与原地 `Reload`；状态 namespace 所有权与 schema 版本迁移
- **WASM 跨语言插件** — wazero 纯 Go 沙箱，JSON ABI，显式宿主能力授权，内存 / 超时 / 响应 / 模块大小限制；`remilia plugin` 包管理器支持本地与 HTTPS 注册表、lockfile、ed25519 签名、事务回滚与 SBOM
- **QoS 与公平调度** — 账号级令牌桶与日配额、`GuardedSpool`、Redis outbox shard 的 SWRR 平滑加权轮询、interactive / bulk 分层队列与 per-chat 串行，避免慢会话饿死其他会话
- **媒体缓存** — 基于 SHA-256 的内容寻址缓存（本地或 S3 兼容对象存储），LRU / TTL / 容量上限 / GC、AES-GCM 多 key 加密、入站下载缓存与上传缓存
- **出站订阅、交互与身份** — egress 版本化信封 + HMAC 签名 + 过滤 + 重试 + JSONL/Redis DLQ；按钮交互 token 单次消费与按钮审批；租户级跨平台身份图与 `/link` 关联码
- **AI、MCP 与知识库** — OpenAI / Anthropic / echo 兼容 Provider；工具权限、并发/超时控制与敏感工具审批；MCP Streamable HTTP / 旧版 SSE / stdio；state 内嵌知识库（确定性分块、嵌入 + BM25 混合检索，向量不可用时自动回退关键词）
- **密钥引用与热加载** — `${ENV}` 展开、`secret:<provider>/<name>[@<version>]`（env/file/vault）、AES-256-GCM 信封加密；配置严格字段校验，支持 `logging.*`、部分插件/调度作业热加载与 owner-only 原子配置写入/回滚

### 🛡️ 可靠性保障

- **优雅关闭与 drain** — `Prepare → Start → Drain → Stop` 生命周期；停 intake → 排空 dispatch/chat → 等待 spool/outbox → 释放租约；总停机预算内有序退出
- **Lease Epoch Fencing** — 旧 owner 失租后立即停止发送并拒绝 state / dedup / outbox 写入，配合 Redis outbox epoch 水位避免旧 owner 迟到提交
- **At-least-once 语义** — 事件可能重放，`DedupKey` 是最终去重依据；`Effect.DedupKey = Event.DedupKey + handlerID + ordinal`；不虚假承诺 exactly-once
- **故障隔离与恢复** — 单行损坏审计跳过、handler / egress / Redis outbox 多级 DLQ、崩溃边界与恢复语义文档化并有回归测试
- **启动前自检** — `remilia doctor` 11 项只读检查（config / data-dir / state / lease / spool / outbox / admin / platform-credentials / plugins / plugin-installations / clock-skew），支持文本与稳定 JSON 输出
- **备份、迁移与修复** — `remilia backup create|verify|restore`、`remilia state migrate`、`remilia state reencrypt`、`remilia storage inspect|repair`、`remilia-replay` 离线回放与基线 diff、`remilia-import` v1 数据导入
- **兼容性契约** — 持久化 / 线协议 / 配置格式按版本化 schema 读写，未来版本与损坏记录 fail closed 且保留原字节；详见 [v2 兼容性矩阵](docs/v2/compatibility.md)

### 📊 可观测性

- **Admin API 与 RBAC** — 只读视图（accounts / leases / shards / plugins / jobs / FSM / spool / DLQ / egress / media / identity / placement）、健康与就绪端点、分页只读 API 与 SSE 事件/日志流
- **受保护的运维写端点** — viewer / operator / owner 三级 RBAC，插件 reload/enable/disable、FSM 取消、任务 run/cancel、账号 drain/resume、配置热重载与原子配置写入；支持 `Idempotency-Key`、JSONL 审计与 `X-Request-Id`
- **Prometheus 指标** — `GET /metrics` 暴露账号、spool、outbox、队列、插件与运行时指标
- **OpenTelemetry 追踪** — OTLP/HTTP 导出，`spool.append → event.ingest → engine.process → effect.emit → outbox.send` span 链与跨持久化 `TraceID`
- **结构化日志与审计** — Go `log/slog`，支持 text/json、文件输出；账号级 `/logs` 隔离视图；admin 审计可逐行信封加密；密钥值在日志、错误链、admin API、doctor 与审计中统一脱敏
- **pprof 与 coredump** — 可选受保护 pprof 端点与 SIGQUIT/SIGABRT goroutine/heap dump hook（默认关闭）
- **终端视图** — `remilia top` 只读终端与 `--json` 快照

---

## 📦 安装

### 框架模块

```bash
go get github.com/KomeiDiSanXian/remilia/v2
```

### 运行时与发布产物

推荐使用 `remilia-v2.x.y` GitHub Release 提供的二进制/归档，或容器镜像：

- `remilia` — 主运行时入口（`--check`、`doctor`、`plugin`、`backup`、`state`、`dlq`、`top` 等子命令）
- `remilia-dlq` — Redis outbox / egress DLQ 列表与重投
- `remilia-import` — v1 数据导入
- `remilia-replay` — 离线 spool 回放与基线 diff
- 容器镜像：`ghcr.io/komeidisanxian/remilia`

**要求**: Go 1.27+（从源码运行/构建时）

### 验证发布产物（可选）

Release 里的归档与容器镜像带**产物来源证明**（[GitHub Artifact Attestations](https://docs.github.com/actions/security-guides/using-artifact-attestations-to-establish-provenance-for-builds)，SLSA Build L2 / Sigstore 签名），可以确认它们确实由本仓库的发布工作流构建、且未被改动：

```bash
# 归档：把文件名换成对应资产即可
gh attestation verify remilia_Linux_x86_64.tar.gz --repo KomeiDiSanXian/remilia

# 容器镜像（提供 linux/amd64、linux/arm64 等平台；OCI 校验需先 docker login ghcr.io）
gh attestation verify oci://ghcr.io/komeidisanxian/remilia:latest --owner KomeiDiSanXian
```

`checksums.txt` 只能说明“文件与清单一致”，来源证明解决的是“这份文件是不是 CI 产出的”。

---

## 🚀 快速开始

### 1. 准备最小配置

```bash
cp config.example.yaml config.v2.yaml
```

编辑 `config.v2.yaml`：

```yaml
version: 1

node:
  id: node-a

admin:
  listen: "127.0.0.1:8090"
  # 绑定非回环地址时必须至少配置一条命名 token 规则：
  # tokens:
  #   - {name: owner, token: "${ADMIN_TOKEN}", role: owner}

accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse          # v2 监听 OneBot 的反向 WS
      listen: "127.0.0.1:8080"
      path: "/"
      token: ""
    spool_dir: data/v2/default/onebot/10001/spool
    outbox_dir: data/v2/default/onebot/10001/outbox
    state_dir: data/v2/default/onebot/10001/state

state:
  backend: sqlite            # 持久化推荐 sqlite；HA 用 redis
```

> v2 数据目录必须与 v1 的 `data/` 分离；同一账号不得同时运行 v1 和 v2。

### 2. 校验并启动

```bash
# 源码运行
go run ./cmd/remilia --config=config.v2.yaml --check
go run ./cmd/remilia --config=config.v2.yaml

# 或使用发布产物
./remilia --config=config.v2.yaml --check
./remilia --config=config.v2.yaml
```

`--check` 执行严格字段校验（未知字段直接报错）、`${ENV}` 展开与插件配置校验。

### 3. 接入 OneBot

在 NapCat/Lagrange 中把该账号的反向 WS 地址设为：

```text
ws://127.0.0.1:8080/
```

在群里发送 `/ping` 应回复 `pong`，`/help` 列出当前已注册命令与参数说明。

### 4. 部署模式

- **Single Node（单机，默认）**：`ha.mode: process`，本地 WAL spool + file outbox + SQLite/file state，无需外部依赖
- **Distributed HA（多节点）**：`ha.mode: node` + `ha.profile: strict`，Redis（spool/outbox/state/dedup/sent）+ etcd 或 Kubernetes Lease，支持跨机接管与计划内 drain handover

```bash
# 单机 Compose / systemd 示例见 deploy/v2/
docker compose -f deploy/v2/docker-compose.yaml up -d

# 多节点 HA 示例（Redis + etcd + node-a/node-b）
cp .env.example .env
docker compose -f deploy/v2/docker-compose.ha.yaml up -d
```

部署示例与依赖清单见 [deploy/v2/README.md](deploy/v2/README.md) 与 [v2 部署模式](docs/v2/deployment-modes.md)。

### 5. 插件开发

v2 插件是函数式 Descriptor，由 `plugin.Registry` 注册、`plugin.Host` 按作用域管理：

```go
package hello

import (
    "errors"

    "github.com/KomeiDiSanXian/remilia/v2/command"
    "github.com/KomeiDiSanXian/remilia/v2/engine"
    "github.com/KomeiDiSanXian/remilia/v2/event"
    "github.com/KomeiDiSanXian/remilia/v2/plugin"
)

type Plugin struct{}

func New() *plugin.Descriptor {
    return &plugin.Descriptor{
        Manifest: plugin.Manifest{
            APIVersion:  "v2",
            Name:        "hello",
            Version:     "1.0.0",
            Description: "最小原生插件示例：回复 /hello [name]",
            Scope:       plugin.ScopeAccount,
            Source:      plugin.SourceNative,
            Isolation:   plugin.IsolationInProc,
        },
        Setup: func(pctx *plugin.Context) (any, error) {
            if pctx.Engine == nil {
                return nil, errors.New("hello: engine is required")
            }
            def := command.Definition{
                Name:     "hello",
                Usage:    "/hello [name]",
                Summary:  "打招呼",
                Category: "示例",
            }
            handler := func(c *engine.Context) error {
                name := "world"
                if args := c.Args(); len(args) > 0 {
                    name = args[0]
                }
                return c.Reply(event.Segment{Type: event.SegmentText, Text: "hello, " + name})
            }
            for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
                pctx.Engine.OnDefinition(kind, def).ID("hello/" + string(kind)).Handle(handler)
            }
            return &Plugin{}, nil
        },
    }
}
```

注册与校验：

```go
reg := plugin.NewRegistry()
if err := reg.Register(hello.New); err != nil {
    // manifest / 依赖错误
}
```

```bash
go test ./examples/plugins/hello -run TestHello -v
go run ./tools/pluginlint ./examples/plugins/hello
```

WASM 插件可使用分发版 CLI 创建、测试与热重载：

```bash
remilia plugin new echo --sdk /path/to/remilia
remilia plugin test --dir echo
remilia plugin dev --dir echo
```

**完整指南**: [v2 插件开发指南](docs/v2/plugin-development.md) • [v2 插件 API](docs/v2/plugin-api.md) • [插件包管理器](docs/06-plugins/PACKAGE_MANAGER.md)

---

## 📚 文档

**完整文档**: 👉 [docs/README.md](./docs/README.md)

### 快速导航

#### 🚀 上手与迁移
- [v2 快速开始](docs/v2/getting-started.md)
- [v2 部署模式（Single Node 与分布式 HA）](docs/v2/deployment-modes.md)
- [v1 → v2 迁移与灰度](docs/02-user-guides/V2_MIGRATION.md)
- [v2 切换/回滚演练](docs/02-user-guides/V2_CUTOVER_DRILL.md)
- [v2 运维与故障排查](docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 常见问题](docs/FAQ.md)

#### 🔌 插件与命令
- [v2 插件开发指南](docs/v2/plugin-development.md)
- [v2 插件 API 参考](docs/v2/plugin-api.md)
- [v2 命令系统](docs/v2/command-system.md)
- [v2 内置插件清单（30 个）](docs/v2/builtin-plugins.md)
- [WASM 运行时](docs/06-plugins/WASM_RUNTIME.md) / [WASM 插件开发](docs/06-plugins/wasm-plugin-development.md)
- [插件供应链（lockfile / 签名 / 信任）](docs/06-plugins/SUPPLY_CHAIN.md)
- [插件包管理器与注册表 CLI](docs/06-plugins/PACKAGE_MANAGER.md)
- [v2 Cookbook](docs/07-cookbook/COOKBOOK.md)

#### 📖 用户指南与运维
- [v2 管理 API](docs/02-user-guides/API_SERVER.md)
- [v2 写 API 与 RBAC](docs/02-user-guides/WRITE_API.md)
- [只读控制面、SSE 与 remilia top](docs/04-operations/TOP_TUI.md)
- [配置快速参考](docs/02-user-guides/CONFIGURATION_QUICKREF.md)
- [配置热加载与日志配置](docs/02-user-guides/CONFIG_RELOAD.md)
- [可观测性：Tracing / pprof / coredump](docs/02-user-guides/OBSERVABILITY.md)
- [启动前自检（doctor）](docs/02-user-guides/DOCTOR.md)
- [备份、恢复与跨后端状态迁移](docs/04-operations/BACKUP.md)
- [密钥引用与信封加密](docs/04-operations/SECRETS.md)
- [账号 drain 与滚动升级](docs/04-operations/DRAIN.md)
- [持久化调度器与作业](docs/04-operations/SCHEDULER.md)
- [声明式工作流规则引擎](docs/04-operations/WORKFLOW.md)
- [QoS、配额与公平调度](docs/04-operations/QOS.md)
- [媒体缓存](docs/04-operations/MEDIA_CACHE.md)
- [出站事件订阅（egress）](docs/04-operations/EGRESS.md)
- [通用入站连接器](docs/04-operations/CONNECTORS.md)
- [交互回调与按钮路由](docs/04-operations/INTERACTIONS.md)
- [跨平台身份图](docs/04-operations/IDENTITY.md)
- [AI、MCP 与知识库运维](docs/04-operations/AI.md)
- [Handler 死信检查与重投](docs/04-operations/DLQ.md)
- [统一存储检查与修复](docs/04-operations/STORAGE.md)
- [历史回放与切换验证（remilia-replay）](docs/04-operations/REPLAY.md)
- [自更新与回滚](docs/04-operations/UPDATER.md)
- [v2 发布 runbook](docs/04-operations/RELEASE_RUNBOOK.md)

#### 🏗️ 架构与质量
- [v2 架构总览](docs/v2/architecture.md)
- [v2 兼容性矩阵](docs/v2/compatibility.md)
- [v2 API 稳定性承诺](docs/v2/api-stability.md)
- [v2 测试分类与质量门禁规范](docs/v2/testing.md)
- [Issue / PR 验收与验证规范](docs/v2/acceptance.md)
- [v2 变异与故障注入验证规范](docs/v2/mutation-validation.md)
- [性能文档索引](docs/05-performance/README.md)
- [post-#244 引擎性能复测](docs/05-performance/POST_244_ENGINE_2026-12.md)
- [v2 负载与持久化基准](docs/05-performance/V2_LOAD_PERSISTENCE_2026-12.md)

---

## 💡 示例

当前仓库示例：

- [examples/plugins/hello](examples/plugins/hello) — 最小原生插件（`/hello [name]`）
- [examples/plugins/aitools](examples/plugins/aitools) — 向 AI 提供插件工具与命令工具
- [examples/plugins/opsstatus](examples/plugins/opsstatus) — 插件指标 / 健康 / doctor / admin 路由扩展
- [examples/wasm/echo](examples/wasm/echo) — WASM 插件最小示例（Go guest SDK）
- [config.example.yaml](config.example.yaml) — 完整配置模板与各平台/后端示例
- [deploy/v2](deploy/v2) — Docker Compose、systemd 与多节点 HA 部署示例

---

## 🏗️ 架构

### 整体架构

```text
┌──────────────────────────────────────────────────────────────┐
│                        平台与连接器                            │
│  OneBot · Telegram · Milky · Satori · Discord · QQ 官方       │
│  企业微信 · Terminal · Webhook / RSS / Atom connectors        │
└───────────────────────────┬──────────────────────────────────┘
                            │ Source.Recv → Codec.Decode
                            ▼
┌──────────────────────────────────────────────────────────────┐
│                   QoS：令牌桶 / 日配额 / 限流                   │
└───────────────────────────┬──────────────────────────────────┘
                            ▼
┌──────────────────────────────────────────────────────────────┐
│              Durable Spool（WAL / Redis Streams）              │
│         先持久化再 ACK；Replay / Commit / 归档 / 配额          │
└───────────────────────────┬──────────────────────────────────┘
                            ▼
┌──────────────────────────────────────────────────────────────┐
│  AccountManager · Lease / Epoch Fencing · Drain / Placement   │
│  ┌────────────────────────────────────────────────────────┐  │
│  │ Dispatch → Dedup claim → ChatRunnerSet                 │  │
│  │ 同 chat 串行 · 跨 chat 并发 · interactive/bulk 分层调度 │  │
│  └────────────────────────┬───────────────────────────────┘  │
│                           ▼                                  │
│  Engine：Matcher / Command / Middleware / Permission / FSM    │
│  Handler：Reply / Emit / EmitTo / Stream                     │
│                           ▼                                  │
│  Runtime.Emit → media.PrepareEffect                          │
│      ├─ Outbox（file / Redis）→ Sink.Send（重试/去重/DLQ）    │
│      └─ 无 Outbox 时直接 Codec.Encode → Sink.Send             │
└───────────────────────────┬──────────────────────────────────┘
                            ▼
┌──────────────────────────────────────────────────────────────┐
│  共享基础设施：State（memory/file/sqlite/redis）· Lease        │
│  Admin API / Metrics · OpenTelemetry · Audit · Doctor         │
│  Backup / State Migrate / Replay / Import · Plugins / WASM    │
└──────────────────────────────────────────────────────────────┘
```

### 关键设计

#### 1. 多账号隔离与插件作用域
- 每个账号拥有独立的运行时、spool、outbox、state 与插件 Host
- 插件作用域 `Account` → `Node` → `Cluster`，依赖只能向更宽作用域
- Node 插件状态按 `@node/<node.id>` 隔离，Cluster 插件状态属于 `@cluster`，Cluster Host 由 leader lease 保护
- 原生 Go 插件为编译期链接、同进程、可信代码；外部 WASM 插件在 wazero 沙箱中运行并默认拒绝宿主能力

#### 2. 事件与副作用
- 事件是不可变 wire 结构，平台原始 payload 不进入处理契约
- `DedupKey` 是确定性入口幂等键；`Event.ID` 只用于追踪
- `Effect.DedupKey` 由 `Event.DedupKey + handlerID + ordinal` 组成
- 出站支持流式消息模型与 `Capabilities.Stream`

#### 3. 状态、调度与 HA
- `state.Store` 提供 `Get/Put/CAS/Delete/List`、TTL 与作用域隔离，支持 SQLite / file / Redis / memory
- scheduler / job 记录带 schema 版本、CAS claim 与 lease epoch fencing，历史与保留有界
- 多节点模式使用严格 lease（etcd/Kubernetes Lease）+ Redis spool/outbox/state；服务停机宽限建议 ≥ 45s

#### 4. 配置、密钥与运维
- 配置未知字段拒绝、`--check` 严格校验、`${ENV}` 与 `secret:` 引用解析
- 密钥值通过独立 `secret.Registry` 在日志、错误、审计、doctor 与 admin API 统一脱敏
- `admin.tokens` 命名规则 + viewer/operator/owner RBAC；写端点支持幂等、审计与配置原子持久化/回滚

---

## 📊 性能

当前 HEAD 引擎基准（2026-12-18；AMD Ryzen 7 5800H / 32 GB / Windows 11；Go `go1.27.5`；`-benchmem -count=3 -benchtime=500ms -cpu=1` 中位数）：

| 场景 | 延迟 | 分配 |
|---|---:|---:|
| Empty | **9.7 ns/op** | 0 allocs / 0 B |
| Command/1/HitLast | **311 ns/op** | 1 alloc / 576 B |
| Command/1000/HitLast | **357 ns/op** | 1 alloc / 576 B |
| Command/4000/HitLast | **388 ns/op** | 1 alloc / 576 B |
| CommandWithGeneric/1000/HitLast | **510 ns/op** | 1 alloc / 576 B |
| GenericAllMatch/100 | **2,657 ns/op** | 1 alloc / 2,304 B |
| Middleware/5 | **536 ns/op** | 1 alloc / 576 B |
| Reply | **748 ns/op** | 5 allocs / 888 B |

> 端到端负载、WAL / SQLite / fileoutbox / Redis 持久化基准与 v1/v2 对照见：
> [性能文档索引](docs/05-performance/README.md)、[post-#244 引擎复测](docs/05-performance/POST_244_ENGINE_2026-12.md)、
> [v2 负载与持久化基准](docs/05-performance/V2_LOAD_PERSISTENCE_2026-12.md)。

---

## 🧭 设计约定

- **版本线**：Framework `v2.x.y`、Distribution `remilia-v2.x.y`、Plugin 独立 semver，详情见 [41 — v2 版本模型](docs/notes/41-v2-versioning.md)
- **At-least-once**：事件与效果按 at-least-once 处理，依赖 `DedupKey` / `SentStore` 去重；不承诺端到端 exactly-once
- **数据隔离**：同一账号不得 v1/v2 双跑；v2 默认写入 `data/v2/...`，不得指向 v1 的 `data/`
- **插件信任边界**：内置/原生插件与宿主同进程、受信任；外部插件使用 WASM 沙箱与签名/校验和/lockfile 供应链校验
- **兼容性**：持久化/线格式只增不改，未来版本与损坏记录 fail closed 且保留原字节；详见 [v2 兼容性矩阵](docs/v2/compatibility.md)
- **依赖方向**：`tools/archlint` 与 `internal/archtest` 强制顶层包组无环、核心抽象不依赖具体后端与 `internal/jsonx` 统一 JSON 边界

---

## 🤝 贡献

1. Fork 本仓库
2. 创建特性分支 (`git checkout -b feature/AmazingFeature`)
3. 提交更改 (`git commit -m 'Add some AmazingFeature'`)
4. 推送到分支 (`git push origin feature/AmazingFeature`)
5. 开启 Pull Request

### 开发环境

```bash
git clone https://github.com/KomeiDiSanXian/remilia.git
cd remilia
go mod download
go build ./...
go test ./...
```

完整测试与质量门禁：

```bash
make test          # go test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...
go vet ./...
golangci-lint run ./...
make arch          # go run ./tools/archlint -root .
go run ./tools/pluginlint ./builtin/... ./plugin
```

Redis / etcd 集成测试通过 `REDIS_URL` / `ETCD_ENDPOINTS` 启用，未设置时跳过。
提交 PR 前请阅读 [验收与验证规范](docs/v2/acceptance.md) 与 [测试规范](docs/v2/testing.md)。

---

## 📄 许可证

本项目采用 **MIT + No Capture License (MITNC-1.1)**（source-available，非 OSI 开源许可证）。完整条款见 [LICENSE](LICENSE)。

---

## 🙏 致谢

- [QQ 官方机器人文档](https://bot.q.qq.com/wiki/)
- [wdvxdr1123/ZeroBot](https://github.com/wdvxdr1123/ZeroBot) — 架构启发（独立实现）
- [Go 社区](https://golang.org/)
- 所有贡献者

---

<div align="center">

**⭐ 如果这个项目对你有帮助，请给一个 Star！⭐**

Made with ❤️ by [KomeiDiSanXian](https://github.com/KomeiDiSanXian)

</div>
