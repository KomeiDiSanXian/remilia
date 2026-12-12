# v2 部署示例

> **状态：示例（部分待修，#258）**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

本目录提供最小组装示例，不是生产即用模板。使用前请先阅读下面的已知问题；修正项跟踪在 #258。

## 已知问题

- `docker-compose.yaml` 的 `./config.v2.yaml` 相对 `deploy/v2/` 解析；如果配置放在仓库根目录，需要调整 volume 或把配置放到 `deploy/v2/`。
- 示例配置的 `onebot.listen`/`admin.listen` 默认绑 `127.0.0.1`；容器内绑回环时，宿主发布端口无法访问。容器部署应改为 `0.0.0.0` 并配置 `admin.token`。
- compose 没有 `env_file`；`${TELEGRAM_BOT_TOKEN}` 等变量不会自动传入容器，需要加 `env_file`/`environment` 或使用字面量。
- `remilia.service` 的 `ExecReload=SIGHUP` 与当前二进制不匹配（只处理 SIGINT/SIGTERM）；**不要使用 `systemctl reload`**，会终止/重启服务。修正前用 `systemctl restart`。
- 当前没有 v2 正式 tag；镜像 `ghcr.io/komeidisanxian/remilia:latest` 在 `remilia-v2.0.0` 之后才有稳定内容。现在优先从源码运行。
- `--version` 尚未实现；不要把它写进 runbook。

## 配置准备

```bash
cp config.example.yaml config.v2.yaml
```

- 数据目录必须与 v1 `data/` 隔离；示例使用 `data/v2/...`。
- 单机：`ha.mode: process` + `lease: memory|file` + `spool: wal` + `outbox: file`。
- 跨机 HA：`lease: etcd|k8s` + `spool: redis` + `outbox: redis`。
- 启动前校验：

```bash
go run ./cmd/remilia --config=config.v2.yaml --check
```

## Docker Compose（当前示例）

当前 compose 文件默认在 `deploy/v2/` 下找 `config.v2.yaml`。最小用法：

```bash
cp config.example.yaml deploy/v2/config.v2.yaml
# 编辑 deploy/v2/config.v2.yaml：
#   onebot.listen: "0.0.0.0:8080"
#   admin.listen: "0.0.0.0:8090"
#   admin.token: "change-me"
#   spool_dir/outbox_dir/state_dir: /app/data/...
docker compose -f deploy/v2/docker-compose.yaml up -d
curl -s http://127.0.0.1:8090/healthz
```

如果配置必须放在仓库根目录，复制 compose 并改 volume：

```yaml
volumes:
  - ../../config.v2.yaml:/app/config.v2.yaml:ro
  - remilia-data:/app/data
```

环境变量：当前 compose 未传 env；在本地 override 中加：

```yaml
services:
  remilia:
    env_file:
      - ../../.env
```

或使用 `environment:` 显式传值。

## systemd（当前示例）

```bash
sudo install -m 0755 remilia /usr/local/bin/remilia
sudo install -m 0644 deploy/v2/remilia.service /etc/systemd/system/remilia.service
sudo systemctl daemon-reload
sudo systemctl enable --now remilia
```

建议的 drop-in（`/etc/systemd/system/remilia.service.d/override.conf`）：

```ini
[Service]
EnvironmentFile=-/etc/remilia/remilia.env
ExecStartPre=/usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check
```

- **不要**依赖 `ExecReload`；当前用 `systemctl restart remilia`。
- 配置/数据目录：`/etc/remilia/config.v2.yaml`、`/var/lib/remilia`；不要指向 v1 数据。
- admin 非回环时必须设置 `admin.token`。

## 健康检查

```bash
curl -s http://127.0.0.1:8090/healthz
curl -s http://127.0.0.1:8090/readyz
curl -s http://127.0.0.1:8090/api/v1/accounts
curl -s http://127.0.0.1:8090/metrics | grep remilia_v2
```

`/readyz` 503 时看账号是否 ready、lease 是否被其他节点持有；`/api/v1/accounts` 的 `spool.pending` 持续增长说明 handler/outbox 卡住。

## 升级与回滚

1. 备份 `config.v2.yaml`、`data/v2/`、当前二进制。
2. 停服务（`systemctl stop remilia` 或 `docker compose down`）。
3. 替换二进制/镜像，先跑 `--check`。
4. 启动并检查 `/healthz`、`/readyz`、`/api/v1/accounts`、`/metrics`。
5. 异常时回滚二进制/镜像和配置；数据目录格式不兼容时不要强行回退。

同一账号禁止 v1/v2 双跑；v2 的 spool/outbox/state 不能指回 v1。

## 验收清单

- [ ] `--check` 通过
- [ ] 容器/服务端口可达（或明确只绑回环）
- [ ] `${ENV}` secrets 已通过 env_file/EnvironmentFile 注入
- [ ] `/healthz`、`/readyz` 正常
- [ ] `/api/v1/accounts` 中目标账号 `ready: true`
- [ ] 数据目录与 v1 隔离
- [ ] 升级/回滚步骤演练过

## 相关

- [v2 快速开始](../../docs/v2/getting-started.md)
- [v2 运维与故障排查](../../docs/02-user-guides/V2_TROUBLESHOOTING.md)
- [v2 管理 API](../../docs/02-user-guides/API_SERVER.md)
- [部署示例修正 #258](https://github.com/KomeiDiSanXian/remilia/issues/258)

