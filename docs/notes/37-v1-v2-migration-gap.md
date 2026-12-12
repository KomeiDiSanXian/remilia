
## 12. 实施进度（2026-12，持续更新）

### 已完成

- **MIG-9 发布/运维**：v2 GoReleaser 产物（`remilia-v2` + `remilia-dlq`）、独立镜像 `ghcr.io/komeidisanxian/remilia-v2`、nightly/release 接入、systemd/compose 示例、版本注入、`/readyz` 真实就绪、admin 非回环地址强制 token、Go/process 指标、配置严格校验 + `${ENV}` 展开 + `-check`、govulncheck 漏洞修复。
- **MIG-2 命令/上下文**：`v2/command`（别名、引号参数、flag、子命令、usage/help）、matcher `Definition`/`Block`/per-matcher middleware/`OnDenied`、`Engine.Commands()`。
- **MIG-3 权限**：`builtin/permission` 接入引擎统一鉴权，支持 owners/admins/trusted、群角色、通配符/等级、持久化与 `/perm` 命令。
- **MIG-4 状态**：`state/filestore`、`state/redisstore`、`state.Scoped` 账号隔离；配置支持 `state.backend` 与 `account.state_dir`。
- **MIG-5 插件宿主（部分）**：per-plugin `Config`、`Logger`、`plugins.<name>.enabled`、FSM/Scheduler 注入；`help` 插件可读取命令元数据。
- **MIG-6 核心能力（部分）**：FSM 会话、账号级 scheduler、handler 死信日志（`dlq`）、Telegram 限流 `RetryAfter` 接入 outbox。
- **MIG-7 内置插件（第一批）**：`help`、`about`、`customcommands`、`autoresponder`、`welcome`。
- **MIG-8 平台（第一批）**：OneBot 反向 + 正向 WS（notice/request、撤回）、Telegram long polling、Milky WS+HTTP。
- **测试**：`go test -race -shuffle=on ./...` 全绿；新增命令/权限/状态/FSM/scheduler/Telegram/Milky/DLQ 单测。

### 未完成（按优先级）

1. **MIG-8 剩余平台**：Discord（gateway/interactions）、Satori、QQ 官方、企业微信；OneBot `http_post` 与媒体上传。
2. **MIG-4 数据导入**：ACL/权限/欢迎词/自定义命令/scheduler 的 v1 → v2 一次性 importer。
3. **MIG-5 运行期管理**：插件 reload/disable、admin 写 API（config/plugin/FSM/scheduler/logs）。
4. **MIG-6 i18n**：locale bundle、用户 locale、模板与热加载。
5. **MIG-7 其余内置插件**：acl、antispam、cooldown、keywordfilter、moderation、verifycode、stats/statistics、auditlog、messagelog 等。
6. **MIG-8 应用插件**：weather/websearch/anime/pic/sauce/bilibili/games/updater 等。
7. **MIG-11 Dashboard/Desktop/Android**：按决策继续后置。
8. **MIG-12 AI/MCP/KB**：按决策最后实现。
9. **平台接口硬化剩余项**：Capabilities、Ticket/Passive reply、媒体上传、Cursor 提交、多 Source 合并。

### 验收口径（当前）

- 可生产试点：OneBot/Telegram/Milky 单账号 + `ping`/`help`/`about`/权限/自定义命令/自动回复/欢迎/FSM/scheduler。
- 不建议迁移：依赖 Discord/Satori/QQ 官方/企业微信、ACL/messagelog/AI、Dashboard 的账号。
- 所有迁移必须遵守：同一账号不得 v1/v2 双跑；v2 数据目录与 v1 `data/` 分离。

### 追加（同批）

- **i18n**：`v2/i18n` bundle（目录加载、fallback、格式化）+ 用户 locale 持久化；已注入 `plugin.Context`。
- **middleware**：`middleware.Cooldown`（按 handler + 用户冷却，state 持久化）。

### 平台/插件第二批

- **平台**：新增 Satori（WS + HTTP，message/guild/member/reaction/interaction，send/edit/delete/react）与 Discord gateway（message/guild/member/reaction 事件，send/edit/delete/react）。
- **内置插件**：新增 `keywordfilter`（撤回/提示 + `/filter`）、`broadcast`（记录会话 + `/broadcast`，`Context.EmitTo` 跨会话发送）。
- 仍未覆盖：QQ 官方、企业微信；OneBot `http_post` 与媒体上传；Discord interactions 模式。
