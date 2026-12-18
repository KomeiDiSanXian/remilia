# v2 部署示例

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-18）

本目录提供最小可用的 Docker Compose 与 systemd 部署示例。示例默认使用仓库根目录的
`config.v2.yaml`，并给出容器内 `0.0.0.0` 监听与 `admin.token` 的必要配置说明。

## 配置准备

```bash
cp config.example.yaml config.v2.yaml
```

- 数据目录必须与 v1 `data/` 隔离；示例使用 `data/v2/...`。
- 单机：`ha.mode: process` + `ha.lease.backend: memory|file` + `ha.spool.backend: wal` + `ha.outbox.backend: file`。
- 跨机 HA：`ha.lease.backend: etcd|k8s` + `ha.spool.backend: redis` + `ha.outbox.backend: redis`。
- 仓库根目录配置示例中的目录、lease 字段以 `config.example.yaml` 为准（lease 目录为 `ha.lease.dir`）。
- 启动前校验：

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
```

## Docker Compose

Compose 文件挂载仓库根目录的 `../../config.v2.yaml`；为了让发布端口在容器内可达，
编辑 `config.v2.yaml` 中的容器监听地址与 admin 认证：

```yaml
admin:
  listen: "0.0.0.0:8090"
  token: "change-me"       # 非回环 admin 必须配置 token；所有访问使用 Authorization: Bearer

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

创建可选的环境变量文件（`../../.env`，模板见仓库根 `.env.example`），再启动：

```bash
cp .env.example .env
# 编辑 .env：TELEGRAM_BOT_TOKEN / ONEBOT_SECRET 等；compose 通过 env_file 注入
docker compose -f deploy/v2/docker-compose.yaml config
docker compose -f deploy/v2/docker-compose.yaml up -d
curl -s http://127.0.0.1:8090/healthz
```

- 发布端口：OneBot `8080:8080`；admin `127.0.0.1:8090:8090`（默认只发布到宿主回环）。
  容器内进程若绑定 `127.0.0.1`，宿主发布端口无法访问；因此必须按上面把 `listen` 改为
  `0.0.0.0` 并配置 `admin.token`。
- 数据卷 `remilia-data` 挂载到 `/app/data`；不要指向 v1 的 `data/`。
- 仅本地 `docker compose config` 校验不会检查远端镜像是否存在。

## systemd

```bash
sudo install -m 0755 remilia /usr/local/bin/remilia
sudo install -m 0644 deploy/v2/remilia.service /etc/systemd/system/remilia.service
sudo systemctl daemon-reload
sudo systemctl enable --now remilia
```

- 单元文件包含 `ExecStartPre=/usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check`
  与可选的 `EnvironmentFile=-/etc/remilia/remilia.env`（不存在时不报错）。
- 二进制只处理 SIGINT/SIGTERM，不支持 SIGHUP 热加载；单元文件不再声明 `ExecReload`。
  变更配置/二进制后使用 `systemctl restart remilia`（不要用 `systemctl reload`）。
- 配置目录 `/etc/remilia/config.v2.yaml`、数据目录 `/var/lib/remilia`；不要指向 v1 数据。
- `admin.listen` 绑定非回环地址时必须配置 `admin.token`。

## 健康检查

```bash
curl -s http://127.0.0.1:8090/healthz
curl -s http://127.0.0.1:8090/readyz
curl -s http://127.0.0.1:8090/api/v1/accounts
curl -s http://127.0.0.1:8090/metrics | grep remilia_v2
```

`/readyz` 503 时看账号是否 ready、lease 是否被其他节点持有；`/api/v1/accounts` 的
`spool.pending` 持续增长说明 handler/outbox 卡住。版本信息可通过
`./remilia --version`（或 `go run ./cmd/remilia --version`）查看，输出
`distribution_version` 与 `framework_version`。

## 升级与回滚

1. 备份 `config.v2.yaml`、`data/v2/`、当前二进制。
2. 停服务（`systemctl stop remilia` 或 `docker compose -f deploy/v2/docker-compose.yaml down`）。
3. 替换二进制/镜像，先跑 `--check`。
4. 启动并检查 `/healthz`、`/readyz`、`/api/v1/accounts`、`/metrics`。
5. 异常时回滚二进制/镜像和配置；数据目录格式不兼容时不要强行回退。

同一账号禁止 v1/v2 双跑；v2 的 spool/outbox/state 不能指回 v1。

## 验收清单

- [ ] `--check` 通过
- [ ] 容器/服务端口可达（或明确只绑回环）
- [ ] `${ENV}` secrets 已通过 `env_file`/`EnvironmentFile` 注入
- [ ] `/healthz`、`/readyz` 正常
- [ ] `/api/v1/accounts` 中目标账号 `ready: true`
- [ ] 数据目录与 v1 隔离
- [ ] 升级/回滚步骤演练过

## 相关

- [v2 快速开始](../../docs/v2/getting-started.md)
- [v2 运维与故障排查](../../docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 管理 API](../../docs/02-user-guides/API_SERVER.md)
- [部署示例修正 #258](https://github.com/KomeiDiSanXian/remilia/issues/258)
