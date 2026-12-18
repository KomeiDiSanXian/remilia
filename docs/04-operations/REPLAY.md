# v2 历史回放与切换前验证（remilia-replay）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18）
>
> 设计说明见 [`docs/notes/42-v2-replay.md`](../notes/42-v2-replay.md)，前置记录回收策略见 #213，
> 切换门禁见 #171。

`remilia-replay` 读取账号 spool 中**已经记录过**的入口事件，用账号 Codec 解码后
跑 `engine.Process`，把效果写进内存报告。它不会发送消息、不会调用平台 API、
不会写生产 outbox，也没有 `--send` 开关。离线回放注入 `offline=true`，持久化
插件使用空存储：`messagelog`/`auditlog` 不执行保留清理、不追加回放记录（导出
操作被拒绝），也不会创建、修改或删除插件数据目录。

## 1. 前置条件

- WAL 后端：spool 目录存在，且进程至少运行过一次。升级到包含 #231 的版本后，
  `Append` 会写入 `received_at`；旧记录没有该时间，只能“读取全部”，不能按
  时间窗口筛选。
- Redis Streams 后端：`ha.spool.addr` 可访问；历史长度受 Stream 保留策略限制。
- 配置与生产一致（同一个 `config.v2.yaml`），尤其是 `plugins`、`i18n.dir`、
  `state` 和账号平台字段。
- `external_plugins` 与 `plugins.trust` 会按生产入口相同顺序加载：先加载并应用
  信任策略，再注册 WASM 外部插件，最后校验 `plugins.*` 名称。模块缺失、编译失败
  或信任校验失败会直接失败退出（fail closed），不会静默忽略外部 handler 后输出
  “生产等价”报告。
- 离线回放默认使用**内存 state**，不会读写生产状态。需要更接近生产语义时，
  先复制状态目录，再显式传 `-state-dir`（file store）。插件数据目录
  （如 `plugins.messagelog.dir`、`plugins.auditlog.dir`）在回放中始终只读/不写入。

构建：

```bash
go build ./cmd/remilia-replay
# 或使用 release 资产 remilia-replay_<OS>_<ARCH>.tar.gz / .zip
```

## 2. 基本用法

```bash
remilia-replay \
  -config config.v2.yaml \
  -account default/onebot/10001 \
  -from 2026-12-01 \
  -to 2026-12-13 \
  -out replay.json
```

输出约定：

- `-out -`（默认）把 JSON 报告写到 stdout；摘要写到 stderr；
- `-out replay.json` 写文件，摘要仍写 stderr；
- 退出码：`0` 成功，`1` 运行错误，`2` 参数错误，`3` 仅在
  `-fail-on-diff` 且发现差异时返回。

参数：

| 参数 | 默认 | 说明 |
|---|---|---|
| `-config` | `config.v2.yaml` | v2 配置路径 |
| `-account` | 必填 | `tenant/platform/account`，必须在配置里存在 |
| `-from` | 空 | 包含下界，RFC3339 或 `YYYY-MM-DD`（UTC） |
| `-to` | 空 | 包含上界；日期形式取当天最后一纳秒 |
| `-limit` | `0` | 只回放排序后的前 N 条（最早优先） |
| `-out` | `-` | 报告输出路径 |
| `-baseline` | 空 | 基线报告路径，`-` 表示 stdin；设置后输出 diff |
| `-fail-on-diff` | `false` | diff 非空时退出 3 |
| `-state-dir` | 空 | 使用该目录的 file store（应指向生产状态的副本） |
| `-version` | `false` | 打印 `distribution_version`/`framework_version` 等构建信息后退出（无需 `-account`/`-config`） |

示例：Redis spool、复制状态、限制 500 条：

```bash
cp -a data/v2/default/telegram/123/state /tmp/replay-state
remilia-replay -config config.v2.yaml -account default/telegram/123 \
  -limit 500 -state-dir /tmp/replay-state -out replay.json
```

## 3. 报告

完整 schema 见设计说明第 6 节。要点：

- `summary.events/handled/matched/errors/effects/duration_ms`；
- `distribution_version`、`framework_version` 记录生成报告的构建版本，供 #171
  证据固定构建；`--version` 输出同一组版本信息；
- 每条事件包含 `receipt`、`event_id`、`dedup_key`、kind/chat/user、命中的
  `handlers`（按执行顺序去重）以及效果序列；
- 效果只保留 `action`、`chat_id`、`target`、`message_digest`、`dedup_key`；
  `message_digest = sha256(canonical JSON(effect.Message))`，跨运行/跨构建稳定；
- `latency_ms`、`generated_at`、`duration_ms` 是墙钟元数据，diff 不比较；
  `distribution_version`/`framework_version` 同样是报告元数据，不参与 diff。

快速检查：

```bash
jq '.summary' replay.json
jq '.events[] | select(.error != "") | {receipt,error}' replay.json
```

## 4. 基线 diff（插件升级/候选构建）

```bash
# A：当前构建
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -from 2026-12-01 -to 2026-12-13 -out baseline.json

# 升级插件/切换候选二进制后
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -from 2026-12-01 -to 2026-12-13 -out candidate.json

# 对比（diff 报告）
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -from 2026-12-01 -to 2026-12-13 \
  -baseline baseline.json -out diff.json -fail-on-diff
echo $?   # 3 表示存在差异
```

基线报告与候选报告必须属于同一账号且 `from`/`to` 窗口完全一致；账号或窗口不一致
时直接报错退出（退出码 `1`），不会输出把错误账号/窗口误判为“无变化”的 diff。

diff 事件按 `receipt` 匹配，输出：

- `handlers_changed`：handler 集合变化；
- `effect_added`/`effect_removed`/`effect_changed`：按效果序列位置；
- `error_changed`：handler 错误变化；
- `event_added`/`event_removed`：候选/基线独有的事件（注意窗口或 spool 内容
  不同也会触发）。

CI 用法：

```bash
if ! remilia-replay ... -baseline expected.json -fail-on-diff -out diff.json; then
  cat diff.json
  exit 1
fi
```

## 5. 影子模式（生产继续运行）

`remilia-replay` 对 WAL 使用 `wal.OpenHistory`：只读打开 `wal.log` 快照和
`history/*.jsonl`，不恢复、不压缩、不 trim；对 Redis 只发 `XRANGE`。因此可以
在生产进程运行时并行执行：

```bash
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -from 2026-12-13 -out shadow.json
```

把 `shadow.json` 与生产基线（上一次回放/候选构建报告）做 diff，即可在不发送
消息的前提下比较效果。不要在回放进程里调用 `wal.Open`/启动 `remilia` 本体：
那会执行恢复与压缩。

## 6. 切换前证据（#171）

建议按账号记录以下材料，作为 #171 的门禁证据：

1. 回放窗口：`from`/`to`（通常覆盖最近 3–14 天，或一个完整业务周期）；
2. 报告：`summary.errors == 0`，且 `matched/effects` 与预期量级一致；
3. 基线 diff：与上一稳定构建对比，差异逐条确认（预期变化/无变化）；
4. 运行环境：`remilia-replay --version` 输出的 `distribution_version`/
   `framework_version`（报告内同样记录）、插件版本、state 来源（memory 或副本）；
5. 命令与退出码（CI 日志）。

注意：回放证明的是“录制事件在离线 state 下的处理结果”，不能替代 `/ping`、
outbox 观测和真实平台回归；它用于发现 handler/effect 的语义漂移。

## 7. 保留与隐私

- WAL 归档位于 `<spool_dir>/history/<YYYY-MM-DD>.jsonl`（UTC 日期），默认保留
  14 天；通过 `ha.spool.history_retention` 调整（负数永久保留）。
- 归档包含平台原始 `Raw.Payload`，可能有消息正文、昵称、用户/群 ID、媒体 URL。
  文件权限 `0600`、目录 `0755`，**不加密**；请按内部敏感数据管理访问权限。
- 报告只含摘要和 ID，不含消息正文，但仍可能含用户/群 ID。
- 合规删除：缩短 `history_retention` 并重启，或直接删除对应日期文件
  （`remilia` 正在运行时先确认没有并发回放读取）；Redis 使用部署方的 Stream
  保留/删除策略。
- `-state-dir` 必须指向副本；不要把它指到生产 `state_dir`。回放本身不会写入
  `messagelog`/`auditlog` 等插件数据目录，也不会执行其保留清理。

## 8. 故障排查

| 现象 | 原因/处理 |
|---|---|
| `history` 为空但账号有流量 | WAL 未触发压缩归档，且记录已被回收；确认升级后是否运行过、`history_retention` 是否太短 |
| 旧事件出现在任何窗口之外 | 旧记录 `received_at` 为零，只能在 `-from/-to` 都为空时读取 |
| `account ... not found` | `-account` 与配置 `tenant/platform/account` 不一致 |
| 报告里 handler 很少/没有 | 插件未启用、state 为空、平台 service 缺失或事件 kind 不匹配；`external_plugins` 加载/信任失败会直接报错退出而非静默缺失；用 `-state-dir` 副本重试 |
| 两次回放效果不同 | 插件内部使用墙钟/随机数，或状态在两次运行间发生变化（见设计说明第 5 节） |
| diff 出现大量 `event_added/removed` | 两次窗口或 spool 内容不同；先固定 `-from/-to`/`-limit`；账号或窗口不一致会直接报错 |
| `diff account/window mismatch` | 基线与候选报告不是同一账号或 `from`/`to` 不一致；用相同账号和窗口重新生成 |
| Redis 窗口缺事件 | Stream 已被 `XTRIM`/`MAXLEN` 裁剪，或时间窗口跨越 Stream 保留边界 |
