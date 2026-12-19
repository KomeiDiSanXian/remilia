# v1 → v2 切换 / 回滚演练（MIG-10）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
> 本地进程级演练 2026-12-12 PASS；真实平台账号/HA 演练尚未记录（#171）。

本文是 `V2_MIGRATION.md` 第 3、4 节的执行版，分为两部分：

1. **本地进程级演练**：不依赖平台账号，可在任何开发机重复执行，验证 importer、v2 启动/停止、崩溃重启与回滚隔离。
2. **真实账号演练**：需要目标平台的测试账号与操作窗口，按清单逐步执行并记录证据。

同一账号禁止在 v1 与 v2 同时消费。任何演练都必须先停 v1 入口，再启动 v2。

## 1. 本地进程级演练

脚本：`scripts/cutover-drill.ps1`

```powershell
pwsh -File scripts/cutover-drill.ps1 `
  -V1Db data/bot.db `
  -Account default/terminal/local `
  -WorkDir "$env:TEMP/remilia-cutover-drill"
```

脚本步骤：

1. 复制 v1 SQLite 数据库到临时目录，记录 SHA256。
2. 构建 `remilia` 与 `remilia-import`。
3. 显式用 `remilia-import --state-backend file --dry-run`，再导入 permission/ACL 到临时 v2
   file state；脚本生成的 v2 配置也是 `state.backend: file`，两者匹配（本地演练不依赖默认值）。
   真实账号推荐 `state.backend: sqlite`，见第 2 节必须显式传 `--state-backend sqlite`。
4. 生成 Terminal 账号的 v2 配置（spool/wal、outbox/file、state/file、lease/memory）。
5. 启动 v2，输入 `/ping`，必须收到 `pong`。
6. 直接杀掉进程模拟异常退出，重启后再次 `/ping`，必须仍收到 `pong`。
7. 回滚检查：v1 数据库哈希不变；v2 spool/outbox 与 v1 `data/` 完全分离。

2026-12-12 在 Windows / Go 1.27.5 上执行结果：

```text
==> dry-run v1 permission/ACL import
account=default/terminal/local users=1 acl_mode=1 acl_users=1
u1: admin, command:weather:*, command:weather:run
==> import v1 permission/ACL into v2 file state
imported permissions=1 acl_users=1
    ok: v2 state was written
==> start v2 and run /ping
    ok: first start replied pong
==> simulate abrupt stop and restart
    ok: restart replied pong
==> rollback checks
    ok: v1 database was not modified
    ok: v2 spool directory exists
    ok: v2 outbox directory exists

DRILL PASS: default/terminal/local
```

> 2026-12-12 记录为当时输出；当前 importer 首行/汇总会额外显示 `state_backend=file state_dir=...`，
> dry-run 末尾额外打印 `dry-run: state backend=file dir=...`（见 `cmd/remilia-import/README.md`）。

该演练覆盖：配置校验、v1 数据导入、v2 启动、命令分发、出站、崩溃重启、v1 数据只读隔离。
不覆盖：平台连接、平台侧重投、真实用户消息、HA 接管。这些必须用真实账号执行第 2 节。

## 2. 真实账号演练

### 2.1 前置

- [ ] 选定一个低风险账号，记录 `tenant/platform/account`。
- [ ] 记录当前 v1 版本、进程管理方式、配置路径、数据目录。
- [ ] 备份 v1 `data/`（至少 `bot.db`、插件状态目录）。
- [ ] 准备 v2 发布产物或镜像，确认 `--check` 通过。
- [ ] 运行 `remilia doctor --config=<v2 配置> --json`（切换前再跑一次 `--online`），
      确认没有 `fail`；报告留作 #171 证据（见 [doctor](DOCTOR.md)）。
- [ ] v2 的 `spool_dir` / `outbox_dir` / `state_dir` 与 v1 `data/` 不重叠。
- [ ] 确认 importer 目标后端与 v2 配置一致：推荐 `state.backend: sqlite` 时使用
      `--state-backend sqlite`；`--state-dir` 对应运行时 `accounts[].state_dir`（或配置了
      `state.dir` 时的 `<state.dir>/<tenant>/<platform>/<account>`）。
- [ ] 记录平台侧连接地址（OneBot reverse WS / Telegram token / 等）。
- [ ] 确认回滚命令：停止 v2 → 平台连接指回 v1 → 启动 v1。

### 2.2 切换（目标 < 10 分钟）

1. 停止 v1 的单账号入口（停止账号或断开平台连接），确认没有在途消息。
2. 运行 importer（先 dry-run，再正式；SQLite 是推荐运行时后端，必须显式匹配）：

   ```bash
   ./remilia-import --db data/bot.db --account <ref> --state-dir <v2-state> --state-backend sqlite --dry-run
   ./remilia-import --db data/bot.db --account <ref> --state-dir <v2-state> --state-backend sqlite
   ```

   - dry-run/正式输出都会显示 `state_backend=sqlite` 与目标 `state_dir`；确认两者与
     `config.v2.yaml` 的 `state.backend`/账号 `state_dir` 一致后再正式写入。
   - 也可追加 `--config config.v2.yaml`：importer 按配置校验/推断后端与目录；不匹配或
     目录中已存在另一后端文件（`state.db` 与 file-state JSON）时会以非零退出并拒绝写入。
   - 如果该账号确实配置为 `state.backend: file`，显式改为 `--state-backend file` 并保持
     `--state-dir` 一致；不要省略该参数依赖默认 `file`。

3. 启动 v2，确认日志出现 `v2 running`，admin API `/healthz`、`/readyz` 正常。
4. 平台侧建立连接，发送 `/ping`，确认 `pong`。
5. 发送 `/help`、一条权限命令、一条普通消息，确认入站/出站/权限。
6. 记录证据：时间、v2 版本、账号、`/ping` 延迟、`spool.pending`、错误日志，
   以及切换前后两次 `remilia doctor --json` 报告（附在 #171）。
7. （可选，推荐）对切换窗口做离线回放并归档报告，作为 #171 的语义证据：
   `remilia-replay -config config.v2.yaml -account <ref> -from <日期> -out replay.json`。
   详见 [`04-operations/REPLAY.md`](../04-operations/REPLAY.md)。

### 2.3 观察（1–2 天）

- 同一消息是否重复回复（v1 已停，理论上只可能来自 v2 重试）。
- `spool.pending` 是否持续增长。
- outbox/DLQ 是否有堆积。
- 进程重启后 `/ping` 是否仍可用。
- 权限/ACL 是否与 v1 一致（重点检查 owner/admin/黑名单用户）。

### 2.4 回滚（目标 < 5 分钟）

1. 停止 v2（SIGTERM），等待 outbox 排空与 lease 释放。
2. 确认 v2 进程退出，平台连接已断开。
3. 平台连接指回 v1，启动 v1。
4. 发送 `/ping`，确认 v1 恢复。
5. 保留 v2 的 spool/outbox/state 目录用于事后分析；不要把它们指给 v1。
6. 记录回滚原因、时间、v2 日志与 DLQ。

回滚后看到少量重复回复属于 at-least-once 预期；若出现持续重复或状态错乱，按事故处理并保留现场。

## 3. 演练记录模板

```text
日期/操作人：
账号：
v1 版本/配置：
v2 版本/配置：
切换开始/结束：
回滚开始/结束：
/ping 结果：
+doctor 报告（切换前/回滚前）：
重复消息：无 / 有（数量、时间）
spool.pending 峰值：
DLQ：
结论：通过 / 回滚
备注：
```
