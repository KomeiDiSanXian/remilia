# v1 → v2 迁移与灰度手册

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

> 完整差距、决策与实施进度见 [37 — v1→v2 迁移差距](../notes/37-v1-v2-migration-gap.md)；本文只覆盖可操作的单账号灰度步骤。

v2 已成为仓库根模块（`github.com/KomeiDiSanXian/remilia/v2`），v1 冻结在
`v1-archived` 分支。迁移按「单账号灰度 → 观察 → 扩量 → 回滚」推进，任何一步都不要求停机迁移数据。

## 1. 前置条件

- Go 1.27（从源码构建时）。
- v2.0.0 发布后推荐使用发布产物 `remilia`（GoReleaser/nightly）或镜像 `ghcr.io/komeidisanxian/remilia`；当前没有 v2 tag，先从源码运行。
- 平台连接：OneBot（反向/正向 WS、`http_post`）、Telegram（polling/webhook）、Milky（WS+HTTP）、Satori（WS/webhook）、Discord（gateway/interactions）、QQ 官方（webhook/WS gateway）、企业微信（长连接/ webhook）、Terminal。
- v2 配置：复制 `config.example.yaml` 为 `config.v2.yaml`；支持 `${ENV}` 展开与 `--check` 校验。
- v2 数据目录（`spool_dir` / `outbox_dir` / `state_dir`）必须与 v1 的 `data/` 分开，例如
  `data/v2/{tenant}/{platform}/{account}/`。
- HA 模式额外需要 Redis；strict lease 需要 etcd 或 Kubernetes Lease 权限。

## 2. 单账号映射

v1 的一个平台账号对应 v2 的一个 `AccountRef`：

| v1 | v2 |
|---|---|
| `bot.onebot` 的账号/连接配置 | `accounts[].onebot` + `accounts[].account`（`mode: reverse|forward|http_post`） |
| `bot.telegram` | `accounts[].telegram`（`platform: telegram`） |
| `bot.milky` | `accounts[].milky`（`platform: milky`） |
| 全局 `data/` | `accounts[].spool_dir` / `outbox_dir` / `state_dir` |
| `plugins:` map | `plugins.<name>`（配置/日志/启停）；当前 24 个内置插件见 [v2 内置插件](../v2/builtin-plugins.md) |
| 权限/ACL | `plugins.permission.owners/admins/trusted` + `/perm`；群主/群管理员只获得当前会话的 `chat-admin`，账号级 admin 需 owner/admin 配置或 `/perm grant` |
| 插件状态 | `state.backend: memory|file|sqlite|redis`；持久化推荐 `sqlite`，大状态/HA 用 Redis；node 模式必须 Redis |

示例（单账号、单进程）：

```yaml
node:
  id: node-a

accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
      token: ""
    spool_dir: data/v2/default/onebot/10001/spool
    outbox_dir: data/v2/default/onebot/10001/outbox
    state_dir: data/v2/default/onebot/10001/state

state:
  backend: sqlite          # memory|file|sqlite|redis；大状态/HA 用 redis

plugins:
  permission:
    owners: ["10000"]
  ping:
    enabled: true

ha:
  lease:
    backend: memory       # 单进程
  spool:
    backend: wal
```

启动（当前从源码；v2.0.0 发布后使用 `./remilia`）：

```bash
# 校验配置（严格字段 + ${ENV} 展开）
go run ./cmd/remilia --config=config.v2.yaml --check

go run ./cmd/remilia --config=config.v2.yaml
```

systemd / 容器示例见 `deploy/v2/remilia.service` 与
`deploy/v2/docker-compose.yaml`。这些示例正在修正（#258），修正前不要直接用于生产。
镜像为 `ghcr.io/komeidisanxian/remilia`，不要复用 v1 镜像。

把 OneBot 的反向 WS 地址从 v1 改到 `ws://127.0.0.1:8080/`，在群里发送
`/ping`，确认收到 `pong`。`/help` 可查看当前已注册命令。

## 3. 灰度步骤

1. **停 v1 的单账号入口**：停止 v1 进程，或在 OneBot 侧断开该账号连接。
2. **启动 v2 单账号**：先用 `ha.lease.backend: memory` / `file` + `spool: wal`，
   确认入站、命令、出站、日志都正常。
3. **观察**：至少 1–2 天，检查：
   - 无重复回复（v1 与 v2 不要同时消费同一账号）；
   - spool 积压（admin API 的 `/api/v1/accounts` 或日志）不持续增长；
   - 进程重启后 `/ping` 仍可用。
4. **扩量**：按账号逐个切换；多账号可用同一 v2 进程的 `accounts[]` 列表，
   或每账号一个进程。
5. **HA**：需要跨机接管时，再切到 `lease: etcd|k8s` + `spool: redis` +
   Redis `DedupStore`；见第 5 节。

演练脚本、真实账号检查清单与回滚记录模板见
[`V2_CUTOVER_DRILL.md`](V2_CUTOVER_DRILL.md)。本地进程级演练可随时重复；
真实账号演练必须由操作人持有测试账号并记录证据。

## 4. 回滚

1. 停 v2（SIGINT/SIGTERM），等待 lease 释放、outbox 排空。
2. 确认 v2 进程退出（`ps`/服务管理器）。
3. 把 OneBot 反向 WS 指回 v1，启动 v1。
4. 不要把 v2 的 `spool_dir`/`outbox_dir` 指给 v1；两边数据格式不同。
5. 如果 v2 写入了业务状态（插件 State），回滚前确认 v1 不依赖这些 key；
   v2 状态 key 带 `v2` 前缀/独立命名空间时可直接保留。

v2 的 at-least-once 语义意味着崩溃窗口内可能重复回复；OneBot 侧没有 gateway
`DedupKey` 去重时，回滚后看到重复消息属于预期，不是数据损坏。

## 5. HA 模式

两台及以上节点：

```yaml
ha:
  mode: node
  profile: strict
  cluster_leader: true          # 需要 Cluster 插件时
  lease:
    backend: etcd               # 或 k8s；严格 fencing
    endpoints: ["10.0.0.10:2379"]
    ttl: 10s
    renew: 3s
    grace: 0s
  spool:
    backend: redis
    addr: "10.0.0.20:6379"
  outbox:
    backend: redis
    addr: "10.0.0.20:6379"
```

- 账号 lease key 为 `account/{tenant}/{platform}/{account}`；`epoch` 随接管
  单调递增，并注入 `DedupStore.Claim` 与 `Effect`。
- standby 周期性 `Reconcile`；owner 崩溃后接管时间 = lease TTL + 轮询间隔。
- planned handover 先 drain 再释放 lease，目标 < 2s。
- **outbox**：HA 使用 `ha.outbox.backend: redis`，效果随账号迁到新 owner；
  本地 `file` 后端仍有跨机丢失/重复窗口。即使使用 Redis outbox，跨 owner 的
  重复发送仍需 OneBot gateway 按 `DedupKey` 去重；exactly-once 目前不是
  端到端保证。

## 6. 已知差异与限制

- 媒体上传：OneBot/Telegram/Discord 支持 `file_path` 本地文件；Telegram 支持图片/音频/视频/文件；QQ 官方支持 `/files` 直传（≤5MB）与 `upload_prepare` 分片上传（≤100MB），以 `msg_type=7` 富媒体消息发送；Milky 文件走 `upload_*_file`；企业微信长连接支持 512KB 分片上传换 `media_id`（图片 10MB / 语音 2MB / 视频 10MB / 文件 20MB），webhook 模式不支持媒体上传。
- 平台：OneBot/Telegram/Milky/Satori/Discord/QQ/WeChat/Terminal 均已适配；QQ 支持 webhook 与 WebSocket gateway，WeChat 支持长连接与 webhook，Telegram/Satori 支持 polling/WS 与 webhook，Discord 支持 gateway 与 interactions。
- 插件：启动时可通过 `plugins.<name>.enabled: false` 禁用；运行期支持 `/admin reload|disable|enable` 与 `/plugin off|on`（按会话）。
- 权限：已接入命令分发鉴权，支持 owner/admin/trusted、群角色、授权通配与持久化；
  v1 的自定义 Role/Level/Provider 尚未等价移植（详见 40 审计）。群主/群管理员只获得当前会话的
  chat-admin；welcome/verifycode/keywordfilter/antispam/customcommands/autoresponder 的配置仍是
  账号级 state，因此其管理命令保持账号级 admin（#259）。
- ACL 用户白名单模式尚未实现（#165）；v1 白名单账号导入会中止并给出报告，不会静默变成 allow-all（#264）。
- admin API 只读；没有配置热更新、灰度 API、Dashboard。
- config 热重载、tracing/pprof/coredump 仍未移植。
- 当前没有 v2 正式 tag；发布产物在 `remilia-v2.0.0` 之后可用，现阶段从源码运行。
- 原生插件必须无包级可变状态；可用 `go run ./tools/pluginlint ./builtin/...`
  做初步检查（可选）。

### 6.1 v1 数据导入

`remilia-import` 可把 v1 permission/ACL 的 SQLite 数据导入 v2 state。
大账号请使用 `--state-backend sqlite`（file 后端会随 key 数量放大写入）：

```bash
./remilia-import \
  --db=data/bot.db \
  --account=default/onebot/10001 \
  --state-dir=data/v2/default/onebot/10001/state \
  --state-backend sqlite \
  --dry-run

# 确认后去掉 --dry-run
```

导入范围：`user_roles`、`user_permissions`、`acl_entry_models` 黑名单。内置角色会
展开为 v2 可识别的权限（如 `superadmin`→`*`、`moderator`→v1 默认权限）；自定义角色
保留角色名，需要人工映射。

- v1 直接权限按 `resource:action` **精确**导入，不再额外生成 `resource:*`（#263）。
  `{*, *}` 授权映射为 v2 的 `*`；`--dry-run` 会打印实际的 v2 授权串。
- v1 ACL `disabled`（mode=0）的名单不生效，只出现在报告中；黑名单（mode=1）导入为
  v2 拒绝用户；白名单（mode=2）没有 v2 用户级等价物，**导入整体中止且不写任何
  state**（#264）。`--dry-run` 会列出 ACL 模式、条目和未映射数据。
- 重复执行是合并语义（#269）：只补充 v2 中尚不存在的 v1 授权，v2 新增的授权保留；
  已在 v2 撤销的 v1 授权不会被重新加回。dry-run 会输出 add/skip/revoked-in-v2 决策。

导入前请停止 v2 进程或确认它没有持有该 state 目录。
