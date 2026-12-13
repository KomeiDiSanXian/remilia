# v2 常见问题（FAQ）

> **状态：当前**（适用：framework v2.0.0 / distribution remilia-v2.0.0；最后验证：2026-12-13）

## 部署

### 如何启动 v2？

```bash
cp config.example.yaml config.v2.yaml
go run ./cmd/remilia --config=config.v2.yaml --check
go run ./cmd/remilia --config=config.v2.yaml
```

完整步骤见 [v2 快速开始](v2/getting-started.md)。

### 配置文件在哪？

默认 `config.v2.yaml`；完整示例是仓库根目录的 `config.example.yaml`。v1 的 `config.yaml`/`cmd/bot/config.default.yaml` 不适用于 v2。

### 为什么 `--check` 报 unknown field？

v2 使用严格字段校验；v1 的 `bot/log/retry/middleware/dead_letter/engine/tracing/pprof/api` 都不在 v2 schema 里。按 `--check` 的报错删掉/改写字段，参考 [v2 配置](02-user-guides/CONFIGURATION_QUICKREF.md)。

### 支持哪些平台？

OneBot（reverse/forward/http_post）、Telegram（polling/webhook）、Milky、Satori、Discord、QQ 官方（webhook/WS gateway）、企业微信（长连接/webhook）、Terminal。

### 多账号怎么配？

`accounts[]` 里每个账号一个 `AccountRef` + 平台块 + 独立 `spool_dir`/`outbox_dir`/`state_dir`。同一账号不能让 v1/v2 同时消费。

### 数据目录可以放 v1 的 `data/` 吗？

不可以。v2 使用 `data/v2/...`；与 v1 的 `data/` 混用会导致格式/锁/回滚问题。

### HA 需要什么？

跨机 HA：严格 lease（etcd 或 K8s）+ Redis spool + Redis outbox；单机多进程用 file lease。`file` outbox 仍有跨机丢失/重复窗口。

## 权限与插件

### 为什么群管理员不能执行 `/perm`？

群主/群管理员只获得当前会话的 `chat-admin`，可执行 moderation/welcome/filter 等会话命令；账号级命令（permission、messagelog、auditlog、ACL、broadcast、jobs、subscription、pluginctl、admin、logs）需要配置的 owner/admin 或 `/perm grant`。

### 如何启用/禁用插件？

`plugins.<name>.enabled: false` 禁用；运行期用 `/admin disable|enable|reload` 或 `/plugin off|on`（按会话）。插件键是 manifest 名，不是目录名（例如 `i18n`，不是 `lang`）。

### 有哪些内置插件？

当前 25 个，见 [v2 内置插件](v2/builtin-plugins.md)。以 `builtin/` 和 `/help` 为准。

### 支持 WASM / AI / Dashboard 吗？

- WASM：已实现 `plugin/wasm`（wazero 沙箱、JSON ABI、`external_plugins` 配置）；见 [WASM 运行时](06-plugins/WASM_RUNTIME.md)。
- process：未实现，`SourceProcess` 会被 Manifest 校验拒绝（`process runtime not implemented (use wasm)`）。
- AI/MCP/Knowledgebase：未移植（#188）。
- 写 API/Dashboard：未实现（#187）；当前 admin 只读。

## 运维

### 如何看健康/指标？

配置 `admin.listen` 后访问 `/healthz`、`/readyz`、`/api/v1/accounts|leases|shards`、`/metrics`；非回环监听必须配 `admin.token`。见 [v2 管理 API](02-user-guides/API_SERVER.md)。

### DLQ 怎么处理？

Redis outbox 的重试耗尽效果在 `{a:<tenant>/<platform>/<account>}:ob:dlq`；用 `remilia-dlq --list` / `--requeue=<stream-id>` 人工处理。handler 失败在 `dlq.enabled: true` 时写 `data/v2/.../dlq/handler.jsonl`。

### 为什么回复重复？

v2 是 at-least-once；崩溃窗口可能重放。`DedupKey` 是入口去重依据；Redis outbox 的 `sent:` 去重抑制“已发送但 commit 丢失”的重放，但 `Send→Mark` 之间崩溃仍可能重复。

### 如何迁移 v1 账号？

见 [v1 → v2 迁移](02-user-guides/V2_MIGRATION.md)。先确认平台/插件在覆盖范围内；ACL 白名单（#165）、自定义角色（#166）、messagelog 查询（#167）等仍有缺口。

## 已知问题

- #181：FSM/filestore 性能目标未完成。
- #228：outbox 去重/日志保留的回归测试在 Windows 上不稳定。
- #247：`TestDoneRetentionCompactsLog` 时序测试。

验收状态见 #243；文档问题见 #254。

## 其他

- 有 v2 正式发布产物吗？当前没有 v2 tag；`remilia-v2.0.0` 之前从源码运行。
- 如何报告问题？提交 [GitHub Issue](https://github.com/KomeiDiSanXian/remilia/issues)，附 `--check`、平台、版本/commit 和日志。
