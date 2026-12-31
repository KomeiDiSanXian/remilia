# v2 快速开始

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）

v2 是配置驱动的多账号运行时。标准使用不需要写 Go 代码：准备 YAML、启动 `remilia`、把平台连接指过来即可。

> v1 的 `BotBuilder`/`core/context` 写法已经归档，见 [v1 快速开始](../01-getting-started/GETTING_STARTED.md)。
>
> 跨版本兼容与旧记录迁移见 [v2 兼容性矩阵](compatibility.md)；v2.0 前的 beta/RC/dev 预发布数据不保证与 2.0 兼容，v1 数据迁移兼容单独保留，详见 [v2 预发布兼容性策略](pre-release-compatibility.md)。预发布别名 `plugins.lang`/`admin.token` 已在 2.0 前移除，配置请使用 `plugins.i18n` 与 `admin.tokens`。
>
> 单机与多节点 HA 的正式支持范围、基础设施依赖和切换成本见 [v2 部署模式](deployment-modes.md)。

## 1. 前置条件

- Go 1.27+（从源码运行/构建时），或下载 `remilia-v2.x.y` 发布产物。
- 一个平台账号。本文以 OneBot（NapCat/Lagrange）反向 WebSocket 为例。
- v2 数据目录必须与 v1 的 `data/` 分开。
- 生产单机使用持久化 `state.backend: sqlite`（见下方配置）；跨机 HA 需要 Redis/etcd 或 K8s Lease，见 [v2 部署模式](deployment-modes.md)。

## 2. 准备配置

```bash
cp config.example.yaml config.v2.yaml
```

编辑 `config.v2.yaml` 的最小账号配置：

```yaml
version: 1

node:
  id: node-a

admin:
  listen: "127.0.0.1:8090"
  # tokens:                 # 绑定非回环地址时必须至少配置一条 {name, token, role}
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

关键字段：

| 字段 | 说明 |
|---|---|
| `accounts[].tenant/platform/account` | 账号唯一标识，对应 v2 的 `AccountRef` |
| `onebot.mode` | `reverse`（v2 监听）/ `forward`（v2 连接 OneBot）/ `http_post` |
| `onebot.listen` + `path` | `reverse` 模式的监听地址 |
| `onebot.allowed_origins` | 可选：反向 WS 跨源浏览器 Origin 白名单；默认拒绝跨源浏览器握手，无 `Origin` 的非浏览器客户端与同源放行（#902） |
| `spool_dir` / `outbox_dir` / `state_dir` | 必须与 v1 数据目录隔离 |
| `node.id` | 节点标识（同时用于 lease owner 与 node 插件状态 `@node/<node.id>`）。必须为 1–128 字节 ASCII 字母/数字/`._-`，以字母或数字开头/结尾且不含 `..`（#700）；非法或显式空值在 `--check`/doctor/启动/热加载/备份前拒绝；省略时使用确定性保留回退 `_auto-<主机名hex>`，不会与显式 ID 碰撞 |
| `state.backend` | `memory` / `file` / `sqlite` / `redis`；持久化推荐 `sqlite`，大状态/HA 用 `redis`。`memory` 重启后丢失插件/FSM/permission 等状态，只能用于调试；`file` 每次写入重写整个 namespace，建议仅用于小状态，或用 `state.max_entries` 限制单 namespace 条目数（完整对比与多节点依赖见 [v2 部署模式](deployment-modes.md)） |
| `admin.listen` / `admin.tokens` | 管理 API 与指标；命名 token 规则（viewer/operator/owner）；读端点 viewer、写端点 operator/owner（[写 API](../02-user-guides/WRITE_API.md)）；非回环监听必须至少配置一条 token 规则 |
| `observability.tracing` | 可选 OTLP/HTTP 追踪（默认关闭，重启生效） |
| `observability.pprof` | 可选 pprof（默认关闭；非回环监听必须有 token） |
| `observability.coredump` | 可选 SIGQUIT/SIGABRT dump hook（默认关闭） |

## 3. 校验并启动

源码运行：

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
go run ./cmd/remilia --config=config.v2.yaml
```

发布产物：

```bash
./remilia --config=config.v2.yaml --check
./remilia --config=config.v2.yaml
```

`--check` 会做严格字段校验和 `${ENV}` 展开；未知字段会直接报错。

## 4. 接入 OneBot

在 NapCat/Lagrange 里把该账号的反向 WS 地址设为：

```text
ws://127.0.0.1:8080/
```

如果配置了 `onebot.token`，OneBot 侧也要填同一个 token。连接成功后，在群里发送：

```text
/ping
/help
```

`/ping` 应回复 `pong`；`/help` 列出当前已注册命令。

## 5. 下一步

- 单机 vs 分布式部署：[v2 部署模式（Single Node 与分布式 HA）](deployment-modes.md)，含 [deploy/v2/README.md](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/README.md) 与多节点 Compose 示例
- 从 v1 迁移：[v1 → v2 迁移与灰度](../02-user-guides/V2_MIGRATION.md)
- 切换/回滚演练：[V2_CUTOVER_DRILL](../02-user-guides/V2_CUTOVER_DRILL.md)
- 运维与排障：[V2_TROUBLESHOOTING](../02-user-guides/V2_TROUBLESHOOTING.md)
- v2 内置插件：[内置插件清单](builtin-plugins.md)
- 版本与发布：[41 — v2 版本模型](../notes/41-v2-versioning.md)

## 6. 常见启动错误

| 现象 | 排查 |
|---|---|
| `config ... is invalid` | 按 `--check` 报的字段修正；确认 `version: 1` |
| OneBot 连不上 | 检查 `onebot.listen`/`path`/token；确认 OneBot 指向的是 v2 端口 |
| 账号一直不 ready | 检查 lease 后端、是否被其他节点持有；看 `/api/v1/accounts` |
| admin 启动被拒绝 | 非回环 `admin.listen` 必须在 `admin.tokens` 配置至少一条命名 token 规则 |
| 数据异常 | 确认 v2 的 `spool_dir`/`outbox_dir`/`state_dir` 没有指向 v1 `data/` |
