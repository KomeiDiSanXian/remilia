# v2 部署示例

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本目录提供最小可用的 Docker Compose 与 systemd 部署示例。示例默认使用
`config.example.yaml` 的模板，并给出容器内 `0.0.0.0` 监听与 `admin.token`/`admin.tokens`
的必要配置说明。

## 配置准备

```bash
cp config.example.yaml config.v2.yaml
```

- 数据目录必须与 v1 `data/` 隔离；示例使用 `data/v2/...`。
- 单机：`ha.mode: process` + `ha.lease.backend: memory|file` + `ha.spool.backend: wal` + `ha.outbox.backend: file`。
- 跨机 HA：`ha.lease.backend: etcd|k8s` + `ha.spool.backend: redis` + `ha.outbox.backend: redis`
  + `state.backend: redis`；完整 node 模式示例见 `config.example.yaml` 末尾的
  `node 模式示例`（`state` 是顶层字段，`state.addr` / `ha.spool.addr` / `ha.outbox.addr`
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
```

为了让发布端口在容器内可达，编辑 `deploy/v2/config/config.v2.yaml` 中的容器监听地址与 admin 认证：

```yaml
admin:
  listen: "0.0.0.0:8090"
  token: "change-me"       # 非回环 admin 必须配置 admin.token 或至少一个 admin.tokens；所有访问使用 Authorization: Bearer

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
  `0.0.0.0` 并配置 `admin.token` 或 `admin.tokens`。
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
- `admin.listen` 绑定非回环地址时必须配置 `admin.token` 或至少一个 `admin.tokens`。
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
- [ ] 容器内监听与非回环 `admin.token`/`admin.tokens` 已配置
- [ ] `${ENV}` secrets 已通过 `env_file`/`EnvironmentFile` 注入
- [ ] `/healthz`、`/readyz` 正常
- [ ] `/api/v1/accounts` 中目标账号 `ready: true`
- [ ] `PUT /api/v1/config` 在所选模板可原子写入并生成 `.bak`（或已明确采用只读配置 + 手工重启）
- [ ] systemd `TimeoutStopSec` / compose `stop_grace_period` / K8s `terminationGracePeriodSeconds` >= 45s
- [ ] 数据目录与 v1 隔离
- [ ] 升级/回滚步骤演练过

## 相关

- [v2 快速开始](../../docs/v2/getting-started.md)
- [v2 迁移与切换](../../docs/02-user-guides/V2_MIGRATION.md)
- [切换/回滚演练](../../docs/02-user-guides/V2_CUTOVER_DRILL.md)
- [v2 运维与故障排查](../../docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 管理 API](../../docs/02-user-guides/API_SERVER.md)
- [写 API 与 RBAC](../../docs/02-user-guides/WRITE_API.md)
- [部署示例修正 #258](https://github.com/KomeiDiSanXian/remilia/issues/258)
- [部署/文档一致性 #551](https://github.com/KomeiDiSanXian/remilia/issues/551)、[systemd 安装步骤 #644](https://github.com/KomeiDiSanXian/remilia/issues/644)、[Compose 停机宽限 #645](https://github.com/KomeiDiSanXian/remilia/issues/645)
