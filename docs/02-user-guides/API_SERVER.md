# v2 管理 API

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

v2 的 admin 默认是**只读控制面**：查看账号/租约/分片、健康与 Prometheus 指标。唯一的写操作是
账号 drain（#236）；配置修改、插件启停和 Dashboard 仍属于 #187。

## 启用

```yaml
admin:
  listen: "127.0.0.1:8090"   # 置空则关闭
  token: ""                  # 非空时要求 Authorization: Bearer <token>
```

- `admin.listen` 为空时不启动 admin/metrics。
- 绑定非回环地址时必须设置 `admin.token`，否则启动会被拒绝。
- `token` 为空且只绑定回环时，管理面不鉴权；不要把它暴露到公网。
- `/healthz`、`/readyz` 始终公开；其余路径在设置 token 后要求 Bearer。

## 端点

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/healthz` | 进程存活；返回 `version`、`distribution_version`、`framework_version`、`commit`、`config_reload` |
| GET | `/readyz` | 就绪；账号未 ready 或跨 scope 依赖 stale 时返回 503 |
| GET | `/api/v1/accounts` | 期望账号的 `owned`/`ready`、`owner`、`epoch`、租约过期、spool/事件计数 |
| GET | `/api/v1/leases` | 租约视图 |
| GET | `/api/v1/shards` | 每个账号的 source 分片视图 |
| GET | `/api/v1/doctor` | 启动前自检报告（离线安全子集）；存在 `fail` 时返回 503 |
| POST | `/api/v1/accounts/{tenant}/{platform}/{account}/drain` | 触发账号 drain（#236）；200/409/408/500，写审计日志 |
| GET | `/metrics` | Prometheus 文本 |

`/api/v1/doctor` 在未配置 `Doctor` 处理器时不存在（404）。报告结构、检查项与脱敏规则见
[启动前自检（doctor）](DOCTOR.md)。drain 的顺序、重复窗口与滚动升级步骤见
[账号 drain 与滚动升级](../04-operations/DRAIN.md)。

`/healthz` 在启用配置监听的进程里还会返回 `config_reload`（`enabled`、
`last_attempt`、`last_success`、`restart_required`、`error`）。它只用于观测：失败的
热加载不会改变 `/readyz`。字段与语义见[配置热加载与日志配置](CONFIG_RELOAD.md)。

不存在 `/api/v1/version`，也不存在 v1 的 bots/plugins/platforms/config/auditlog/RBAC/FSM/scheduler 写端点。

## 示例

```bash
curl -s http://127.0.0.1:8090/healthz
curl -s http://127.0.0.1:8090/readyz
curl -s http://127.0.0.1:8090/api/v1/accounts
curl -s http://127.0.0.1:8090/api/v1/leases
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_TOKEN" http://127.0.0.1:8090/metrics
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_TOKEN" http://127.0.0.1:8090/api/v1/doctor
curl -s -X POST -H "Authorization: Bearer $REMILIA_ADMIN_TOKEN" \
  http://127.0.0.1:8090/api/v1/accounts/default/onebot/10001/drain
```

Windows PowerShell：

```powershell
Invoke-RestMethod http://127.0.0.1:8090/api/v1/accounts
Invoke-RestMethod -Headers @{ Authorization = "Bearer $env:REMILIA_ADMIN_TOKEN" } http://127.0.0.1:8090/metrics
```

## `/api/v1/accounts` 关键字段

| 字段 | 含义 |
|---|---|
| `tenant` / `platform` / `account` | 账号标识 |
| `owned` | 本节点当前持有该账号 lease |
| `ready` | 账号 runtime 已启动且未停止 |
| `owner` | 当前 owner 节点 |
| `epoch` | fencing epoch，接管后单调递增 |
| `lease_expires` | 租约观测过期时间 |
| `spool.pending` | 已 append、未 commit 的事件数 |
| `drain.phase` | `running` / `draining` / `drained` / `stopped` |
| `drain.epoch` / `drain.next_epoch` | 释放前 epoch / 接任者预期 epoch |
| `placement.allowed` / `placement.reason` | 放置策略判定与跳过原因 |

## 指标

至少包含：

- `remilia_v2_account_owned` / `remilia_v2_account_ready` / `remilia_v2_account_placeable`
- `remilia_v2_lease_epoch`
- `remilia_v2_spool_pending`
- `remilia_v2_events_*_total` / `remilia_v2_effects_total`
- `remilia_v2_effect_expired_total{policy}`
- `remilia_v2_dependency_stale{plugin,scope,name}`
- `remilia_v2_accounts_draining` / `remilia_v2_drain_duration_seconds`
- `remilia_v2_handover_total{result}`
- `remilia_v2_build_info{node,version,distribution_version,framework_version,commit}`

label 为 `node/tenant/platform/account`（按指标而定）。`version` 与 `distribution_version`
保持一致，保留旧 label 以免破坏已有面板。

## 相关

- [v2 快速开始](../v2/getting-started.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- 写 API / Dashboard：[#187](https://github.com/KomeiDiSanXian/remilia/issues/187)
