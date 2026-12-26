# v2 部署模式：Single Node 与分布式 HA

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-27）

本文集中说明 Remilia v2 的两种正式部署模式、基础设施依赖、插件 API 一致性、模式切换成本和单机持久化/恢复能力。部署前请先用 `remilia --config=<file> --check` 校验配置；检查只做静态校验，不会连接 Redis/etcd 或启动容器。

## 1. 双模式支持矩阵

| 维度 | Single Node（单机） | Distributed（多节点 HA） |
| --- | --- | --- |
| 正式支持范围 | 默认模式；单实例运行一个或多个账号，覆盖完整插件 API、admin API、命令、调度、备份/恢复与回放 | 正式支持的多节点模式；多个节点通过共享租约竞争账号所有权，提供跨机接管与计划内 drain handover |
| `ha.mode` | `process`（默认；`standalone` 仅为最小无持久化子集） | `node`，并设置 `ha.profile: strict` |
| 账号租约 | `memory`（仅单进程）或 `file`（本机文件，重启可恢复协调状态） | `etcd`（v3）或 `k8s`（Kubernetes Lease）；`redis` 租约仅在 `ha.profile: standard` + `ha.lease.allow_unsafe_redis: true` 时显式放开，不提供严格 fencing，不推荐 |
| state 后端 | `sqlite`（推荐，事务持久化）或 `file`（小状态）；`memory` 仅调试/临时用途，重启丢状态 | `redis`（必需；`memory`/`file`/`sqlite` 会被 `--check` 拒绝） |
| spool 后端 | `wal`（本地 `spool_dir`，持久化 + 归档/回放） | `redis`（Redis Streams，跨节点共享与接管） |
| outbox 后端 | `file`（本地 `outbox_dir`，持久化） | `redis`（必需；`file` 在崩溃接管时丢失未发送效果，默认被拒绝，仅 `ha.outbox.allow_unsafe_file: true` 显式接受风险） |
| dedup / sent / identity | 节点本地/内存或节点 state；`identity` 可选 memory/file/redis | 共享 Redis，按账号隔离；启用 `identity` 时必须 `redis` |
| 外部集群组件 | 无（只需要本地数据目录和足够的磁盘/备份） | Redis、etcd 或 Kubernetes Lease、NTP；多节点共享媒体时需要 S3 兼容对象存储；共享密钥/信任/插件制品需一致部署 |
| 故障与恢复 | 进程重启后 WAL spool、file outbox、SQLite/file state 保留并恢复；无跨机故障接管 | owner 崩溃后由其他节点在 `lease.ttl + reconcile 间隔` 内接管；计划内移交先 drain 再释放租约；Redis outbox/spool 让未提交事件/效果随账号迁移 |
| 持久化与备份 | `sqlite`/`file` + WAL + file outbox 均在本地磁盘；`remilia backup create/verify/restore`、`remilia state migrate` 覆盖账号状态与插件 scope state | 账号状态、spool、outbox、dedup/sent、identity 与 cluster scope state 在共享 Redis；仍需为 Redis/etcd 做持久化和备份；节点本地组件需单独备份/归档 |
| 插件 API | 同一套 `plugin.Factory`/`Descriptor`/`Context`/ConfigSchema/WASM ABI | 完全相同；差异只在 lease/state/spool/outbox 的存储后端与运行位置 |
| Cluster 作用域插件 | `ha.cluster_leader: true` 时用同一 lease 后端竞选 `cluster/leader`（单节点也可启用） | 需要 Cluster 插件时在参与竞选的节点设置 `ha.cluster_leader: true`；只有 leader 运行 Cluster Host，失租即停止并受 epoch fencing 约束 |

`ha.mode: standalone` 是只允许 `lease: memory` + `spool: wal` + `outbox: file` 的最小模式，适合一次性/测试场景；生产单机请使用 `process` + 持久化 state。

## 2. 5 个发布问题

### 2.1 单机是否正式完整支持？

是。Single Node（默认 `ha.mode: process`）是正式支持的部署模式：账号、平台适配器、命令、权限、FSM、scheduler、全部插件作用域（含 `cluster_leader` 下的 Cluster 插件）、admin API/RBAC、备份/恢复/迁移、doctor、回放与可观测性在单机均可用。它的边界是**没有跨机 HA**：机器宕机时不会自动由另一台主机接管；生产部署必须把 `state.backend` 改为持久化 `sqlite`（或小状态用 `file`），并保留 WAL `spool_dir`、file `outbox_dir` 与备份。`state.backend: memory` 会在重启后丢失插件/FSM/permission 等状态，只能用于调试。

### 2.2 分布式依赖清单是什么？

完整清单见第 3 节。核心是：Redis ≥ 6.2 单 endpoint（不支持 Sentinel/Cluster，`maxmemory-policy noeviction`）、etcd v3 或 Kubernetes Lease RBAC、各节点与基础设施 NTP 时钟同步、多节点共享媒体时使用共享 S3 兼容对象存储、各节点一致的 keyring/trust/lockfile/外部插件制品、编排器停机宽限 ≥ 45s、每个节点唯一 `node.id`，以及按需设置 `cluster_leader`。

### 2.3 插件 API 是否一致？

一致。单机与分布式使用同一套插件 API：`plugin.Factory`、`Descriptor`、`Context`、ConfigSchema、`plugin.Manifest`（`api_version: v2`）、`Account`/`Node`/`Cluster` 作用域和 WASM ABI 不因部署模式改变；插件不需要为 node 模式重新编译或增加分支。模式差异仅体现在运行环境：账号状态/插件状态落在 `state.Store` 所绑定的后端（单机 sqlite/file，分布式 Redis），租约与接管由 `ha.lease.backend` 提供，Cluster 插件仍只在持有 `cluster/leader` 租约的 leader 上启动。插件仍不得使用可变包级状态；跨节点共享的只有状态后端、共享 Redis 与显式配置的共享外部存储，节点本地文件需按第 4 节逐节点部署。

### 2.4 切换是否需要业务代码修改？

不需要修改业务代码或插件代码，只需改配置与运维流程：

1. 停旧单机并完成一次备份：`remilia backup create --config config.v2.yaml --out backup.rbk --offline`。
2. 准备 Redis/etcd（或 K8s Lease）与共享媒体/密钥/插件制品；把单机状态迁移到共享 Redis（`remilia state migrate` 支持 `--to-backend redis --to-addr ...`，或恢复备份到新配置的 Redis 目标；先跑 `--dry-run`）。
3. 按 [deploy/v2/README.md](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/README.md) 的多节点示例为每个节点生成配置：设置 `ha.mode: node`、`ha.profile: strict`、`state.backend: redis`、`ha.lease.backend: etcd|k8s`、`ha.spool.backend: redis`、`ha.outbox.backend: redis`，显式填写一致且非回环的共享地址/凭据、各自唯一的 `node.id`、独立本地目录/监听端口；需要 Cluster 插件时设置 `ha.cluster_leader: true`。
4. 逐节点 `--check` 后启动；确认 `/readyz`、`/api/v1/accounts` 与 lease 持有节点。`ha.mode`、lease/spool/outbox 等属于重启生效字段，不能热加载。
5. 回滚时停新节点，按[迁移手册](../02-user-guides/V2_MIGRATION.md)与[备份文档](../04-operations/BACKUP.md)恢复旧配置和备份；v2 是 at-least-once，切换窗口内仍可能在 OneBot 等发送侧出现 `DedupKey` 去重范围内的重复回复。

### 2.5 单机持久化、插件与恢复能力如何？

- **持久化**：推荐 `state.backend: sqlite`（按账号 `state_dir` 存放 `state.db`；每次 Put 更新一行）或 `file`（小状态；每次重写整个 namespace，可用 `state.max_entries` 限制）；`spool.backend: wal` 把入站记录持久化到 `spool_dir` 并保留可选 JSONL 归档；`outbox.backend: file` 持久化未发送效果。`memory` 仅易失调试。
- **插件**：Account 作用域插件状态通过 `state.Store` 落到账号 `state_dir`；Node/Cluster 作用域使用 `state.dir` 下的 `plugin-scope`/`plugin-scope.db`（需要持久化 state 后端；`--check`/doctor 拒绝不满足条件的配置）。外部 WASM 插件的 `.wasm`/manifest、信任密钥、`plugin.lock` 与安装目录是节点本地文件，需纳入部署与备份。
- **消息恢复**：正常 SIGINT/SIGTERM 停机在 20s 预算内停止 intake、排空 spool/outbox 并释放租约；异常崩溃后重启会重放 WAL 中未提交记录与 file outbox 中的待发送效果，语义为 at-least-once（可能需要发送侧按 `DedupKey` 去重）。**故障边界（#776）**：handler 执行中途进程崩溃时事件保持 WAL 未提交，重启 replay 重新执行 handler 并最终提交；若 transport 已发送成功但 outbox commit 帧尚未落盘，重启重放未提交 effect 时，已持久化的 `SentStore` mark 会让 `effect.DedupSend` 跳过重复发送并完成 commit；单机默认 `SentStore` 为 memory，进程崩溃丢失 mark 时会再次发送（明确 at-least-once，需要 gateway/`DedupKey` 去重）。这两条边界由 `effect/fileoutbox` 的 `TestSentBeforeOutboxCommitBoundary776` 与 `integration` 的 `TestCrashMidHandlerRecovery776` 自动化验证。
- **备份/迁移**：`remilia backup create|verify|restore` 覆盖账号 state/FSM/调度/权限/ACL/插件状态与 node/cluster plugin-scope（默认排除本地媒体与 cache，可用显式 flag 包含）；`remilia state migrate` 支持 memory/file/sqlite/redis 之间的跨后端迁移（先 `--dry-run`，停机或 `--lease-protected`）。单机磁盘丢失只能从备份恢复；单机没有跨机自动接管。

## 3. 分布式部署依赖清单

| 依赖 | 要求 | 说明 / 验证 |
| --- | --- | --- |
| Redis | **≥ 6.2**，**单一 endpoint**；明确不支持 Sentinel/Cluster 拓扑；`maxmemory-policy noeviction`；开启持久化（至少 AOF `appendonly yes`/`appendfsync everysec`，严格环境可用 `always`） | 共享 Redis 同时承载 spool、outbox、state、dedup、sent、identity（启用时）与 cluster plugin state。所有共享消费方地址必须显式、非回环且完全一致（`state.addr` = `ha.spool.addr` = `ha.outbox.addr`）；`ha.spool.username/password` 是统一共享凭据，etcd/k8s 租约凭据不会发送给 Redis。Redis 内存用尽时驱逐 key 会导致事件/状态/租约丢失，故必须 `noeviction`；不要手工删除 `...:ob:epoch`、未清空的 outbox/spool keys。版本下限来自 Redis Streams `XTRIM MAXLEN ~` 等用法。 |
| etcd 或 K8s Lease | **etcd v3**（`ha.lease.backend: etcd`，TLS/认证按环境配置，endpoints 显式非回环）或 **Kubernetes Lease**（`ha.lease.backend: k8s`） | etcd 使用 `lease:` 前缀，通过 grant/keepalive/revoke 与事务，epoch 取 key 的 `CreateRevision`，因此凭据需要对租约 key 前缀的读写/权限（建议独立前缀最小权限，不要把 etcd root 凭据发给业务进程）。K8s Lease 使用 `coordination.k8s.io/v1` 的 Lease 对象（默认 namespace 或 `ha.lease.namespace`），ServiceAccount 需对 `leases` 的 `get`、`create`、`update` 权限（RBAC 示例见下）。etcd/K8s 提供严格 fencing；Redis lease 仅在 `ha.profile: standard` + `allow_unsafe_redis: true` 时允许且存在 failover 窗口风险。 |
| NTP / 时钟 | 所有节点、etcd/K8s 控制面与 Redis 主机同步到可靠 NTP（如 chrony/systemd-timesyncd） | 租约 TTL 判定、`lease.ttl`/`renew` 续约、webhook 签名 `replay_window`（Discord/QQ/企业微信默认前后各 5 分钟）都依赖时钟；时钟漂移会造成误失租、接管延迟或 webhook 401/403。NTP 不能替代 etcd/K8s 的严格 fencing。 |
| 共享媒体存储 | 多节点共享媒体时设置 `media.backend: object`（S3 兼容 HTTP API），所有节点使用同一 `endpoint`、`bucket`、`prefix` 与一致 `media.encryption` keyring | `media.backend: local` 的 `media.dir` 是节点本地目录；账号被其他节点接管后读不到旧节点的本地媒体缓存。对象存储凭据通过 `${ENV}` 或 `*_file` 注入，bucket 应启用访问控制/服务端加密与生命周期策略。 |
| 共享密钥与 keyring | `secrets.encryption`（state/admin audit/backup 信封加密密钥）、`media.encryption`（媒体 keyring）、egress/webhook 等共享密钥在所有节点保持一致 | 不同 keyring 会让其他节点无法解密既有状态/审计/媒体；轮换期间各节点先同时加入新旧 key，再执行 `remilia media rekey`/`remilia state reencrypt` 并验证 `old_key_objects=0`。`secrets.encryption.keys`/旧 key 保留到迁移完成。 |
| 插件制品、信任与 lockfile | 各节点 `plugins.trust.keys`/`revoked`/`lockfile`（`plugin.lock`）、外部插件 `.wasm`/manifest/版本完全一致；使用 `external_plugins[].path`/`plugins.registry` 的节点必须安装同一批签名制品 | `plugin.lock` 与信任公钥是配置/制品一致性基线，不是节点本地可变状态；`plugins.registry.install_dir`/`state_dir`、外部插件文件路径是节点本地路径，需在每台节点预先安装或由镜像/配置管理分发。不要只在单个节点安装新版本，否则接管到其他节点会缺插件或 manifest 哈希不匹配。 |
| 停机宽限 | 编排器/服务管理器 stop grace **≥ 45s**（运行时总停机预算 20s + 余量） | Compose `stop_grace_period: 45s`、systemd `TimeoutStopSec=45s`、K8s `terminationGracePeriodSeconds: 45`（或更大）；preStop/探针不得提前杀死进程。早于预算 SIGKILL 会中断 outbox 排空、状态提交与 lease 释放，扩大重复/等待租约过期窗口。 |
| `node.id` | 每个节点唯一、全局稳定；1–128 字节 ASCII 字母/数字/`._-`，首尾为字母/数字且不含 `..` | `node.id` 用于 lease owner、node 插件状态 namespace `@node/<node.id>`、备份排除项与日志/指标；重复 ID 会让节点状态混用且难以排障。省略时回退 `_auto-<hostname hex>`，多节点生产应显式设置唯一值。 |
| `cluster_leader` | 需要 `Cluster` 作用域插件时在参与竞选的节点设置 `ha.cluster_leader: true` | 节点用同一 lease 后端竞选 `cluster/leader`；只有 leader 激活 Cluster Host，失租立即撤销所有权并由新 leader 以更大 epoch 恢复 durable scheduler 作业。不运行 Cluster 插件时保持 `false` 即可。 |
| 共享配置与一致参数 | 各节点账号列表、共享地址/凭据、`ha.mode/profile`、lease 时序、媒体/密钥/插件信任一致；仅 `node.id`、本地目录、监听端口可不同 | 配置变更（`ha.*`、state/spool/outbox、媒体等）需重启生效；建议用配置管理/镜像统一分发，逐节点执行 `--check`。 |

Kubernetes Lease RBAC 最小权限示例（namespace 按实际替换）：

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: remilia-lease
  namespace: default
rules:
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    verbs: ["get", "create", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: remilia-lease
  namespace: default
subjects:
  - kind: ServiceAccount
    name: remilia
    namespace: default
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: remilia-lease
```

Compose 示例中的 Redis/etcd 启用了健康检查、持久化卷和 `noeviction`；生产环境应另行为 Redis 开启认证/网络隔离、为 etcd 开启认证/TLS 并限制 key 前缀权限。

## 4. 必须共享 vs 节点本地组件

### 4.1 必须共享（所有节点一致）

- **共享配置与凭据**：账号列表、`ha.mode: node`、`ha.profile: strict`、lease 后端/时序、共享 Redis 地址与 `ha.spool.username/password`（或对应 `${ENV}`/`secret:` 引用）、etcd endpoints/prefix（K8s namespace）、共享媒体配置、keyring/trust/lockfile 与插件版本。每个节点的 `node.id`、监听端口、本地目录必须**不同**。
- **共享 Redis 数据**：spool（Redis Streams）、outbox（Redis outbox）、state（`state.backend: redis`）、dedup、sent 去重、`identity`（启用时）、`cluster` 作用域插件状态（`@cluster`；node 作用域状态也存于 state 后端但按唯一 `node.id` 的 `@node/<node.id>` 隔离）。
- **共享外部存储**：`media.backend: object` 的 S3 bucket/prefix、共享 keyring/trust 公钥与 `plugin.lock`、外部插件签名制品及版本、集中日志/审计后端（如外部系统，通过日志采集或 egress 实现）。
- **共享时间基准**：NTP 同步的时钟。

### 4.2 节点本地（不会由 Redis 自动共享）

以下组件默认写入各节点自己的磁盘/目录；账号故障转移到另一节点后，原节点的这些文件不会自动出现在新节点。需要跨节点可见时，应把它们放入共享卷/对象存储/集中采集，或按事故流程从原节点归档/复制；不要与其它节点共享可变的本地状态目录。

| 组件 | 默认位置/配置 | 多节点行为与建议 |
| --- | --- | --- |
| admin 审计与幂等记录 | `admin.audit_path`（默认 `data/admin-audit.jsonl`）、`admin.idempotency_path`（默认 `data/admin-idempotency.json`） | 每个节点的 admin API 各自写本地文件；`Idempotency-Key` 记录不跨节点共享。把审计文件集中采集/备份；节点配置中各自指向独立目录。 |
| Handler DLQ | `dlq.enabled` 时 `<dlq.dir>/<tenant>/<platform>/<account>/handler.jsonl`（默认 `data/.../dlq/handler.jsonl`） | 节点本地 JSONL；`remilia dlq handlers list/redrive` 默认读取本地文件，接管后需在新 owner 上处理或从原节点归档；不要直接并发共享同一可变文件。 |
| egress DLQ | `egress.dlq_dir`（默认 `data/v2/egress/dlq`） | 节点本地 JSONL；出站订阅失败的死信按节点保存，需各节点独立检查/重投或归档；与 Redis outbox DLQ 不同。 |
| messagelog / auditlog 插件 | `plugins.messagelog.dir`、`plugins.auditlog.dir`（默认按账号 `data/<tenant>/<platform>/<account>/...`） | 节点本地 SQLite/JSONL；接管后新节点没有原节点历史。需要保留历史时使用共享存储/外部日志或定期归档；不要把同一可写目录挂给多节点。 |
| updater | `plugins.updater.data_dir`（默认账号目录下 `updater`） | 节点本地下载制品、校验/回滚状态；每台节点确认可更新/回滚，不要假设其他节点已下载。 |
| 本地媒体缓存 | `media.backend: local` 的 `media.dir`（默认 `data/v2/media`） | 节点本地；多节点共享媒体应改用 `media.backend: object` 共享 S3 兼容对象存储。对象存储的索引/上传缓存布局才跨节点共享。 |
| 日志 | `logging.file`（为空时 stderr）、stdout/stderr | 各节点独立；由容器/服务管理器收集，或配置集中日志；不要依赖某节点本地日志做跨节点审计。 |
| 插件安装目录与外部插件文件 | `plugins.registry.install_dir`（默认 `data/v2/plugins`）、`plugins.registry.state_dir`（默认 `data/v2/plugins/.state`）、`external_plugins[].path` | 节点本地文件；所有节点必须安装相同签名/版本的外部插件制品并保持 `plugin.lock` 与信任配置一致（见第 3 节）。 |
| 每账号本地目录与监听端口 | `accounts[].spool_dir`/`outbox_dir`/`state_dir`、admin/pprof/账号监听地址、`admin.listen` | node 模式下事件/状态/效果走 Redis，但这些配置仍必须是非重叠、每节点独立的本地目录且监听端口唯一（`--check`/doctor 校验）；不同节点使用不同目录与端口。 |
| node 作用域插件状态 | state 后端的 `@node/<node.id>/...` namespace（node 模式在共享 Redis 中按节点 ID 隔离） | 逻辑上属于该节点，不可被其他节点复用同一 `node.id`；节点重建时使用相同 `node.id` 可恢复自身 node 状态，换 ID 不会继承。 |

## 5. Before / After 示例与验证

| 场景 | 示例与入口 | 说明 |
| --- | --- | --- |
| Before：单机（systemd / Compose） | [deploy/v2/README.md](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/README.md)、[deploy/v2/docker-compose.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/docker-compose.yaml)、[config.example.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/config.example.yaml) | 复制配置后把 `state.backend` 设为 `sqlite`（或持久化 `file`），保留本地 `spool_dir`/`outbox_dir`/`state_dir` 并挂载持久化数据卷；单机不需要 Redis/etcd。 |
| After：多节点 HA | `deploy/v2/README.md` 的多节点章节、[deploy/v2/docker-compose.ha.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/docker-compose.ha.yaml)、[deploy/v2/ha/node-a.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/ha/node-a.yaml)、[deploy/v2/ha/node-b.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/deploy/v2/ha/node-b.yaml) | 示例包含 Redis、etcd、`remilia-a`/`remilia-b` 两个 `ha.mode: node` 节点、各自唯一 `node.id`/配置/数据卷/端口、健康检查、`stop_grace_period: 45s` 与只读单文件配置挂载。 |
| 配置参考 | [config.example.yaml](https://github.com/KomeiDiSanXian/remilia/blob/master/config.example.yaml) 末尾的 node 模式片段、[迁移与切换](../02-user-guides/V2_MIGRATION.md) 第 5 节 | `config.example.yaml` 的片段使用 `redis.internal`/`etcd.internal` 占位地址；可直接通过 `--check` 的完整示例是 `deploy/v2/ha/node-a.yaml`/`node-b.yaml`（替换为 Compose 服务名 `redis`/`etcd`）。 |

### 5.1 启动与验证

```bash
# 单机：确认持久化 state 后端
go run ./cmd/remilia --config=config.v2.yaml --check

# 多节点示例（含 ${ENV} 时先加载 .env）
cp .env.example .env   # 填写 ADMIN_TOKEN_A / ADMIN_TOKEN_B、REDIS_PASSWORD 等
docker compose -f deploy/v2/docker-compose.ha.yaml config
docker compose -f deploy/v2/docker-compose.ha.yaml up -d
curl -sSf http://127.0.0.1:18090/healthz
curl -sSf http://127.0.0.1:18090/readyz
curl -sSf http://127.0.0.1:18091/healthz
curl -sSf http://127.0.0.1:18091/readyz
```

多节点示例的 HA 节点配置不需要实时 Redis/etcd 即可运行 `--check`；替换 `.env` 后也可直接执行：

```bash
go run ./cmd/remilia --config=deploy/v2/ha/node-a.yaml --check
go run ./cmd/remilia --config=deploy/v2/ha/node-b.yaml --check
```

自动化校验覆盖在 `cmd/remilia/deploy_docs_test.go`（解析并 `--check` 单机与 HA 示例、校验 node 模式共享地址/凭据与唯一 `node.id`、解析 `docker-compose.ha.yaml`、断言文档链接与关键依赖内容）。相关测试证据：

- 部署示例集成（#784）：`cmd/remilia/deploy_examples_runtime_784_test.go` 的 `TestDeploySingleNodeExampleRuntime784`（真实 `config.example.yaml` 临时化后完整启动/优雅停机/WAL+outbox+sqlite 产物）与 `internal/app/deploy_examples_ha_784_test.go` 的 `TestDeployHAExamplesRuntime784`（读取真实 `ha/node-a.yaml`/`node-b.yaml` 字段，CI Redis/etcd service 下验证两节点 lease 竞争与接管；本地无服务显式 skip）
- 单机启动/停机 wiring：`cmd/remilia/integration_399_test.go` 的 `TestRunWithStartupShutdownWiringRealComponents`
- 单机 WAL/file outbox 重启恢复与回放：`integration/pipeline_test.go` 的 `TestRuntimeWALFileOutboxPipelineRestartAndReplay`
- 崩溃边界（#776）：`effect/fileoutbox/sent_commit_776_test.go` 的 `TestSentBeforeOutboxCommitBoundary776`（发送成功/commit 未落盘 with persisted/missing SentStore）与 `integration/crash_mid_handler_776_test.go` 的 `TestCrashMidHandlerRecovery776`（handler 阻塞时 kill 子进程后 replay/commit/去重）
- 文件租约 handoff：`integration/lease_handoff_test.go` 的 `TestAccountManagerFileLeaseHandoffRealStateOutbox`
- 多节点接管 / Redis outbox failover（env-gated，`REDIS_URL`/`ETCD_ENDPOINTS`）：`chaos/two_node_test.go` 的 `TestTwoNodeTakeoverDeliversPendingEffects`、`internal/app/node_redis_failover_646_test.go` 的 `TestNodeRedisOutboxFailoverDeliversPendingEffect646`

本地未设置 `REDIS_URL`/`ETCD_ENDPOINTS` 时，真实 Redis/etcd 集成测试会显式跳过；CI service job 中执行，不应把跳过计为通过。

## 6. 相关文档

- [v2 快速开始](getting-started.md)
- [v2 架构总览](architecture.md)
- [v2 兼容性矩阵](compatibility.md)
- [v1 → v2 迁移与灰度](../02-user-guides/V2_MIGRATION.md)
- [v2 运维与故障排查](../02-user-guides/V2_TROUBLESHOOTING.md)
- [账号 drain 与滚动升级](../04-operations/DRAIN.md)
- [备份、恢复与跨后端状态迁移](../04-operations/BACKUP.md)
- [媒体缓存与多节点对象存储](../04-operations/MEDIA_CACHE.md)
- [密钥引用与信封加密](../04-operations/SECRETS.md)
- [插件供应链与 lockfile](../06-plugins/SUPPLY_CHAIN.md)
- [插件包管理器](../06-plugins/PACKAGE_MANAGER.md)
- [Handler DLQ](../04-operations/DLQ.md)、[出站事件订阅与 egress DLQ](../04-operations/EGRESS.md)
