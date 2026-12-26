# v2 部署示例

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本目录提供最小可用的 Docker Compose、systemd 与多节点 HA 部署示例。单机示例默认使用
`config.example.yaml` 的模板，并给出容器内 `0.0.0.0` 监听、持久化 state 与 `admin.tokens`
的必要配置说明；多节点示例见本文[多节点 HA 示例](#多节点-ha-示例)与
[docs/v2/deployment-modes.md](../../docs/v2/deployment-modes.md)（两种模式的正式支持范围、依赖清单与切换成本）。

## 配置准备

```bash
cp config.example.yaml config.v2.yaml
```

- 数据目录必须与 v1 `data/` 隔离；示例使用 `data/v2/...`。
- **单机持久化**：生产单机请显式设置 `state.backend: sqlite`（推荐；`config.example.yaml` 已采用）
  或小状态使用 `file`，并保留 `spool_dir`/`outbox_dir`/`state_dir` 在持久化磁盘上。**不要用
  `state.backend: memory` 作为生产单机配置**：进程重启后插件状态、FSM、permission、scheduler
  等都会丢失。Docker 示例把 `remilia-data` 卷挂到 `/app/data` 保存这些目录。
- 单机：`ha.mode: process` + `ha.lease.backend: memory|file` + `ha.spool.backend: wal` + `ha.outbox.backend: file`。
- 跨机 HA：`ha.lease.backend: etcd|k8s` + `ha.spool.backend: redis` + `ha.outbox.backend: redis`
  + `state.backend: redis`；完整 node 模式示例见 `config.example.yaml` 末尾的
  `node 模式示例` 以及本目录可直接校验的 `docker-compose.ha.yaml`、`ha/node-a.yaml`、`ha/node-b.yaml`
  （`state` 是顶层字段，`state.addr` / `ha.spool.addr` / `ha.outbox.addr`
  必须显式且一致，不能使用回环地址）。
- 仓库根目录配置示例中的目录、lease 字段以 `config.example.yaml` 为准（lease 目录为 `ha.lease.dir`）。
- 启动前校验：

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
```

## Docker Compose

模板把宿主机 `deploy/v2/config/` 整目录挂载到容器 `/app/config`，配置文件位于
`deploy/v2/config/config.v2.yaml`（`deploy/v2/config/` 已在 `.gitignore` 中忽略）：

```bash
mkdir -p deploy/v2/config
cp config.example.yaml deploy/v2/config/config.v2.yaml
# 确认 deploy/v2/config/config.v2.yaml 中 state.backend 为 sqlite（持久化推荐），
# 且 spool_dir/outbox_dir/state_dir 位于 /app/data 卷下。
```

为了让发布端口在容器内可达，编辑 `deploy/v2/config/config.v2.yaml` 中的容器监听地址、持久化 state 后端与 admin 认证：

```yaml
admin:
  listen: "0.0.0.0:8090"
  tokens:
    - {name: owner, token: "change-me", role: owner}  # 非回环 admin 必须配置命名 token 规则（生产改用 ${ADMIN_TOKEN}/secret 引用）；所有访问使用 Authorization: Bearer

state:
  backend: sqlite          # 持久化推荐；memory 会在重启后丢失状态

accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "0.0.0.0:8080"
      path: "/"
    spool_dir: /app/data/v2/default/onebot/10001/spool
    outbox_dir: /app/data/v2/default/onebot/10001/outbox
    state_dir: /app/data/v2/default/onebot/10001/state
```

### 配置权限与 `PUT /api/v1/config`

`PUT /api/v1/config`（owner-only）会在配置文件**同目录**创建临时文件与
`config.v2.yaml.bak`，再 `rename` 原子替换配置。因此模板挂载的是可写目录而不是
单文件只读挂载（`../../config.v2.yaml:/app/config.v2.yaml:ro` 在只读/替换时会失败）。
宿主机 `deploy/v2/config/` 必须对容器内 `remilia` 用户可写且不可被其他用户读取：

```bash
# 查看镜像内 remilia 用户的 UID/GID，并把配置目录交给该用户
docker run --rm --entrypoint id ghcr.io/komeidisanxian/remilia:latest
sudo chown -R <uid>:<gid> deploy/v2/config
sudo chmod 0750 deploy/v2/config
sudo chmod 0640 deploy/v2/config/config.v2.yaml
```

- 写入成功后会生成 `deploy/v2/config/config.v2.yaml.bak`（上一份完整配置，可能含旧密钥，
  按敏感文件保护）；失败或取消不会留下半截配置。
- 如果希望配置目录严格只读：不要使用 config write API，把 compose 挂载改为只读单文件或
  只读目录，修改配置后执行 `docker compose restart`/`down && up -d`；此时 API 写入会因
  文件系统只读失败，这是预期的只读模板行为。
- 发布端口：OneBot `8080:8080`；admin `127.0.0.1:8090:8090`（默认只发布到宿主回环）。
  容器内进程若绑定 `127.0.0.1`，宿主发布端口无法访问；因此必须把 `listen` 改为
  `0.0.0.0` 并配置 `admin.tokens` 命名规则。
- 数据卷 `remilia-data` 挂载到 `/app/data`；不要指向 v1 的 `data/`。
- 仅本地 `docker compose -f deploy/v2/docker-compose.yaml config` 校验不会检查远端镜像是否存在。

创建可选的环境变量文件（`../../.env`，模板见仓库根 `.env.example`，建议权限 `0600`），再启动：

```bash
cp .env.example .env
# 编辑 .env：TELEGRAM_BOT_TOKEN / ONEBOT_SECRET 等，并 chmod 0600 .env；compose 通过 env_file 注入
docker compose -f deploy/v2/docker-compose.yaml config
docker compose -f deploy/v2/docker-compose.yaml up -d
curl -sSf http://127.0.0.1:8090/healthz
curl -sSf http://127.0.0.1:8090/readyz
```

## 多节点 HA 示例

完整可校验的多节点示例位于：

- [`docker-compose.ha.yaml`](docker-compose.ha.yaml)：`redis`（7.x，AOF + `maxmemory-policy noeviction`）、
  `etcd`（v3）、`remilia-a`、`remilia-b` 四个服务，含健康检查、`stop_grace_period: 45s`、
  独立配置与数据卷。
- [`ha/node-a.yaml`](ha/node-a.yaml)、[`ha/node-b.yaml`](ha/node-b.yaml)：两个完整的
  `ha.mode: node` + `ha.profile: strict` 配置，共享 `redis:6379` / `etcd:2379` 和相同 Redis
  凭据，`state.backend: redis`、`ha.spool.backend: redis`、`ha.outbox.backend: redis`，
  `node.id` 分别为 `node-a`/`node-b`，监听端口与本地目录各自独立，`admin.tokens` 使用
  `${ADMIN_TOKEN_A}`/`${ADMIN_TOKEN_B}` 环境变量占位。

依赖要求、双模式支持矩阵、单机到分布式切换与必须共享/节点本地组件清单见
[docs/v2/deployment-modes.md](../../docs/v2/deployment-modes.md)。

### 启动与校验

```bash
# 1) 准备环境变量（至少填写 ADMIN_TOKEN_A / ADMIN_TOKEN_B；建议 chmod 0600 .env）
cp .env.example .env
# 编辑 .env：
#   ADMIN_TOKEN_A / ADMIN_TOKEN_B（必填，互不相同且勿提交真实值）
#   REDIS_USERNAME / REDIS_PASSWORD（两个节点使用相同值；留空则示例 Redis 不启用认证）
#   ETCD_USERNAME / ETCD_PASSWORD（仅在 etcd 开启认证时填写；etcd/k8s 凭据不会发送给 Redis）
#   ONEBOT_TOKEN（可选）
set -a; . ./.env; set +a   # 让下面的 --check 看到同一份 ${ENV}

# 2) 静态校验两个节点配置（不需要真实 Redis/etcd）
go run ./cmd/remilia --config=deploy/v2/ha/node-a.yaml --check
go run ./cmd/remilia --config=deploy/v2/ha/node-b.yaml --check

# 3) 渲染并启动 Compose
docker compose -f deploy/v2/docker-compose.ha.yaml config
docker compose -f deploy/v2/docker-compose.ha.yaml up -d

# 4) 检查两个节点（admin 端口仅发布到宿主回环）
curl -sSf http://127.0.0.1:18090/healthz
curl -sSf http://127.0.0.1:18090/readyz
curl -sSf http://127.0.0.1:18091/healthz
curl -sSf http://127.0.0.1:18091/readyz
curl -sSf -H "Authorization: Bearer $ADMIN_TOKEN_A" http://127.0.0.1:18090/api/v1/accounts
curl -sSf -H "Authorization: Bearer $ADMIN_TOKEN_B" http://127.0.0.1:18091/api/v1/accounts
```

- 两个节点挂载同一账号 `default/onebot/10001` 以竞争 lease：只有一个节点 `owned: true`，
  另一节点 `owned: false`；停掉 owner 后另一节点在 `lease.ttl + reconcile` 内接管。
- 端口：`remilia-a` 发布 `18080:8080`（OneBot）与 `127.0.0.1:18090:8090`（admin）；
  `remilia-b` 发布 `18081:8081` 与 `127.0.0.1:18091:8091`。容器内监听分别为
  `0.0.0.0:8080`/`8090` 与 `0.0.0.0:8081`/`8091`。
- 挂载：节点配置按单文件只读挂载到 `/app/config/config.v2.yaml:ro`（节点 A/B 分别挂载
  `./ha/node-a.yaml`/`./ha/node-b.yaml`），数据卷分别为 `remilia-a-data`/`remilia-b-data`
  挂载到 `/app/data`。只读挂载下 owner-only `PUT /api/v1/config` 不可用（配置写 API 需要
  同目录可写并原子 rename + `.bak`）；请修改宿主机文件后执行
  `docker compose -f deploy/v2/docker-compose.ha.yaml up -d --force-recreate`。
- 健康检查：`redis` 用 `redis-cli ping`（按 `REDIS_PASSWORD` 自动认证），`etcd` 用
  `etcdctl endpoint health`，`remilia-a`/`remilia-b` 分别请求自己 admin 端口的 `/healthz`；
  两个 remilia 服务在 redis/etcd 健康后才启动。
- 编排器停机宽限为 `stop_grace_period: 45s`（运行时停机预算 20s + 余量）；不要降低。
- 示例面向本地验证，Redis/etcd 未启用生产认证/TLS；生产环境按
  [deployment-modes](../../docs/v2/deployment-modes.md) 配置 Redis 认证/单 endpoint/noeviction、
  etcd v3 认证/RBAC 或 K8s Lease RBAC、NTP、共享 S3 媒体与一致 keyring/trust/lockfile/外置插件。
- 不要用 `state.backend: memory` 复制成单机生产配置；单机请保持 `sqlite`（或持久化 `file`）
  与持久化数据卷。

## systemd

以下命令可用于干净主机；除首次编辑配置外可重复执行（已有配置/环境变量文件不会被覆盖）：

```bash
# 1) 创建系统用户/组（已存在时跳过）
getent group remilia >/dev/null || sudo groupadd --system remilia
id -u remilia >/dev/null 2>&1 || sudo useradd --system --gid remilia --home-dir /var/lib/remilia --shell /usr/sbin/nologin remilia

# 2) 安装二进制、单元文件，创建数据/配置目录
sudo install -d -o remilia -g remilia -m 0750 /var/lib/remilia /etc/remilia
sudo install -o root -g root -m 0755 remilia /usr/local/bin/remilia
sudo install -o root -g root -m 0644 deploy/v2/remilia.service /etc/systemd/system/remilia.service

# 3) 首次安装配置（不覆盖已有配置）；随后编辑 /etc/remilia/config.v2.yaml
#    配置目录对 remilia 可写（0750），配置文件为 0640 root:remilia（非 world-readable）
sudo test -e /etc/remilia/config.v2.yaml || sudo install -o root -g remilia -m 0640 config.example.yaml /etc/remilia/config.v2.yaml
sudoedit /etc/remilia/config.v2.yaml

# 3b) 可选：使用 ${ENV} 凭据时安装环境变量文件（0600，仅 root/可读，systemd 注入）
sudo test -e /etc/remilia/remilia.env || sudo install -o root -g root -m 0600 .env.example /etc/remilia/remilia.env
sudoedit /etc/remilia/remilia.env

# 4) 校验权限、单元与配置后启动
sudo stat -c '%a %U:%G %n' /etc/remilia /etc/remilia/config.v2.yaml /var/lib/remilia
sudo systemd-analyze verify /etc/systemd/system/remilia.service
sudo -u remilia /usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check
sudo systemctl daemon-reload
sudo systemctl enable --now remilia
systemctl is-active remilia
systemctl status --no-pager remilia
curl -sSf http://127.0.0.1:8090/healthz
curl -sSf http://127.0.0.1:8090/readyz
```

- 单元文件与上述安装步骤一致：`User=remilia`、`Group=remilia`、
  `WorkingDirectory=/var/lib/remilia`、配置文件 `/etc/remilia/config.v2.yaml`、
  `ExecStartPre=/usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check`、
  可选 `EnvironmentFile=-/etc/remilia/remilia.env`（不存在时不报错）、
  `StateDirectory=remilia` / `ConfigurationDirectory=remilia`（模式 0750）。
- `config.example.yaml` 默认不引用环境变量；如果编辑后的配置使用 `${ENV}`，手工执行
  `--check` 时也要加载同一份环境变量（或直接用 `sudo systemctl start remilia`，由
  `ExecStartPre` 在 systemd 注入 `EnvironmentFile` 后校验）。
- `admin.listen` 绑定非回环地址时必须至少配置一条 `admin.tokens` 命名规则。
- 二进制只处理 SIGINT/SIGTERM，不支持 SIGHUP 热加载；单元文件不声明 `ExecReload`。
  直接编辑配置后使用 `systemctl restart remilia`（不要用 `systemctl reload`）。
- 配置目录 `/etc/remilia/config.v2.yaml`、数据目录 `/var/lib/remilia`；不要指向 v1 数据。

### systemd 下的配置写入与权限

单元设置 `ProtectSystem=strict` 且 `ReadWritePaths=/var/lib/remilia /etc/remilia`，
安装步骤让 `/etc/remilia` 归 `remilia:remilia`（0750）、配置文件为 `0640 root:remilia`，
因此 owner 调用 `PUT /api/v1/config` 可以在配置目录创建临时文件、`config.v2.yaml.bak`
并原子替换配置；替换后的配置文件仍为 0640/0600 敏感权限，不会对 world 可读。

如果不需要 API 写配置，可从 `ReadWritePaths` 移除 `/etc/remilia` 并把配置目录改为
只读（`root:remilia 0750`），之后只通过编辑文件 + `systemctl restart remilia` 更新；
此时 `PUT /api/v1/config` 会因只读文件系统失败，这是预期的只读模板行为。

### 升级与回滚

1. 备份 `/etc/remilia/config.v2.yaml`、`/etc/remilia/remilia.env`、`/var/lib/remilia/` 与当前二进制。
2. 停服务：`sudo systemctl stop remilia`（或 `docker compose -f deploy/v2/docker-compose.yaml down`）。
3. 替换二进制/镜像：`sudo install -o root -g root -m 0755 remilia /usr/local/bin/remilia`；
   **不要覆盖已有配置/环境变量文件**，如需新增配置项先与新的 `config.example.yaml` 比较后手工合并。
4. 校验并启动：`sudo -u remilia /usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check`
   然后 `sudo systemctl start remilia`；检查 `/healthz`、`/readyz`、`/api/v1/accounts`、`/metrics`。
5. 异常时回滚二进制/镜像和配置。升级、重启与 `PUT /api/v1/config` 都必须保留
   `/etc/remilia/config.v2.yaml` 的 `0640 root:remilia`、`/etc/remilia/remilia.env` 的 `0600 root:root`
   以及数据目录的 `remilia:remilia 0750` 权限；数据目录格式不兼容时不要强行回退。

卸载（可选）：先 `sudo systemctl disable --now remilia`，删除
`/etc/systemd/system/remilia.service` 与 `/usr/local/bin/remilia`，执行
`sudo systemctl daemon-reload`；`/etc/remilia`（含密钥配置）与 `/var/lib/remilia`（状态数据）
需确认已备份后手工删除；确认无其他用途后再 `userdel remilia`/`groupdel remilia`。

## 优雅停机与超时（#645）

Remilia 收到 SIGINT/SIGTERM 后使用 20 秒总预算（`cmd/remilia` 的 `shutdownTimeout`）停止
admin/pprof、drain/停止账号 runtime、排空 outbox 并释放 lease。编排器的停机宽限期必须
大于该预算并留出余量：

- **Docker Compose**：模板已设置 `stop_grace_period: 45s`；`docker compose stop`、`restart`、
  `down` 与宿主机重启都会遵守它。不要降低到 20s 以下；`docker compose kill` 会直接 SIGKILL，
  仅用于故障处置。
- **systemd**：单元已设置 `TimeoutStopSec=45s`；自定义单元请保持 >= 45s（systemd 默认 90s）。
- **Kubernetes**：设置 `terminationGracePeriodSeconds: 45`（至少 >= 45s），并确保 preStop/探针
  不会提前终止进程。
- 其他编排器同样设置 >= 45s 的 stop grace period。

若早于停机预算发送 SIGKILL，会中断 outbox 排空、状态提交与 lease 释放，导致重启/接管后
at-least-once 重放窗口扩大、重复消息或等待 lease 过期；正常快速停机不受影响。

## 健康检查

```bash
curl -sSf http://127.0.0.1:8090/healthz
curl -sSf http://127.0.0.1:8090/readyz
curl -sSf http://127.0.0.1:8090/api/v1/accounts
curl -sSf http://127.0.0.1:8090/metrics | grep remilia_v2
```

`/readyz` 503 时看账号是否 ready、lease 是否被其他节点持有；`/api/v1/accounts` 的
`spool.pending` 持续增长说明 handler/outbox 卡住。版本信息可通过
`./remilia --version`（或 `go run ./cmd/remilia --version`）查看，输出
`distribution_version` 与 `framework_version`。

## 验收清单

- [ ] `--check` 通过
- [ ] systemd 服务使用非 root 的 `remilia` 用户，配置 `0640`、环境变量文件 `0600`（非 world-readable）
- [ ] 容器/服务端口可达（或明确只绑回环）
- [ ] 容器内监听与非回环 `admin.tokens` 已配置
- [ ] `${ENV}` secrets 已通过 `env_file`/`EnvironmentFile` 注入
- [ ] `/healthz`、`/readyz` 正常
- [ ] `/api/v1/accounts` 中目标账号 `ready: true`
- [ ] `PUT /api/v1/config` 在所选模板可原子写入并生成 `.bak`（或已明确采用只读配置 + 手工重启）
- [ ] systemd `TimeoutStopSec` / compose `stop_grace_period` / K8s `terminationGracePeriodSeconds` >= 45s
- [ ] 数据目录与 v1 隔离
- [ ] 升级/回滚步骤演练过

## 相关

- [v2 部署模式（Single Node vs 分布式 HA）](../../docs/v2/deployment-modes.md)
- [v2 快速开始](../../docs/v2/getting-started.md)
- [多节点 Compose 示例](docker-compose.ha.yaml)、[节点 A 配置](ha/node-a.yaml)、[节点 B 配置](ha/node-b.yaml)
- [v2 迁移与切换](../../docs/02-user-guides/V2_MIGRATION.md)
- [切换/回滚演练](../../docs/02-user-guides/V2_CUTOVER_DRILL.md)
- [v2 运维与故障排查](../../docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 管理 API](../../docs/02-user-guides/API_SERVER.md)
- [写 API 与 RBAC](../../docs/02-user-guides/WRITE_API.md)
- [部署示例修正 #258](https://github.com/KomeiDiSanXian/remilia/issues/258)
- [部署/文档一致性 #551](https://github.com/KomeiDiSanXian/remilia/issues/551)、[systemd 安装步骤 #644](https://github.com/KomeiDiSanXian/remilia/issues/644)、[Compose 停机宽限 #645](https://github.com/KomeiDiSanXian/remilia/issues/645)
