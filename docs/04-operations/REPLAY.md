# v2 历史回放与切换前验证（remilia-replay）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
>
> 设计说明见 [`docs/notes/42-v2-replay.md`](../notes/42-v2-replay.md)，前置记录回收策略见 #213，
> 切换门禁见 #171；确定性模式与外部调用 cassette 录制/回放见 #441。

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
- `-state-dir` 按当前 `-config` 使用与生产相同的账号作用域状态包装：当
  `secrets.encryption.enabled: true` 且 `encrypt_state` 生效时，回放会自动用配置中的
  keyring 解密并重新按账号 scope 打开加密状态，插件 `Get/List` 只看到明文，效果与生产
  等价；`allow_legacy_plaintext` 策略同样生效。若加密已启用但密钥缺失、未解析、key id
  未知或密钥不匹配，回放会在插件读取状态时以明确错误失败退出（如 `wrong key` /
  `unresolved secret reference`），不会把 `REMILIA-SEAL-V1...` 密文交给插件后静默
  输出“生产等价”报告。`encrypt_state` 关闭时按配置保持未加密读取。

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
| `-state-dir` | 空 | 使用该目录的 file store（应指向生产状态的副本）；按配置套用与生产相同的账号作用域信封加密包装，密钥不可用/不匹配时明确失败 |
| `-version` | `false` | 打印 `distribution_version`/`framework_version` 等构建信息后退出（无需 `-account`/`-config`） |
| `-deterministic` | `false` | 启用确定性模式（也可由配置 `replay.deterministic: true` 开启，#441） |
| `-seed` | `0` | 确定性模式的随机/ID 种子；相同 seed 跨运行可复现 |
| `-virtual-start` | 空 | 虚拟时钟起点（RFC3339 或 `YYYY-MM-DD` UTC；空回落到 `-from` 或 Unix epoch） |
| `-virtual-end` | 空 | 虚拟时钟终点（空回落到 `-to` 或最后一个事件时间） |
| `-cassette-dir` | 空 | 外部调用 cassette 目录（每个服务一个 `<service>.json`） |
| `-cassette-mode` | `off` | `off` \| `record` \| `replay` |
| `-cassette-miss` | `fail` | replay 缓存缺失策略：`fail` \| `record` \| `passthrough` \| `fallback` |
| `-cassette-max-response-bytes` | `0`（默认 4 MiB） | 录制/回放单条响应正文大小上限 |
| `-cassette-max-request-bytes` | `0`（默认 4 MiB） | 请求体读取/匹配大小上限 |
| `-cassette-max-entries` | `0`（默认 10000） | 单个服务磁带条目上限 |

这些参数也可写在配置顶层 `replay:`（`deterministic`、`seed`、`virtual_start`、`virtual_end`、`cassette.*`），命令行显式传入的同名参数优先；`config.example.yaml` 提供注释示例。未启用确定性/cassette 时保持与旧版本一致的非确定性回放行为。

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
- 确定性模式（#441）追加 `determinism`（enabled/seed/virtual_clock/virtual_start/virtual_end/normalized）、`scheduled_effects`（虚拟时间触发的定时任务效果序列）和 `nondeterminism`（未录制外部调用、passthrough/fallback、未虚拟化的平台 service/插件直接系统调用等边界）；`summary.scheduled_effects` 仅在非零时出现。`generated_at` 取虚拟时间，`duration_ms`/`latency_ms` 为 0，事件时间统一为 UTC，使相同历史/seed/时区下报告字节一致。
- 外部调用录制/回放的计数与未录制调用列表通过 `nondeterminism` 明确展示，不会静默回退到真实网络（默认 miss 策略 `fail`）。
- 配置了 `plugins.workflow` 规则时，离线回放自动进入工作流 dry-run 预览（不发送消息/HTTP/egress、不写外部状态），报告追加可选 `workflow` 字段（`remilia.workflow.report/v1`：规则数、逐事件/规则计划动作、条件结果、隔离状态 `state_diffs`、虚拟时钟定时器计划与脱敏错误）；未配置 workflow 规则时省略该字段，旧报告字节保持不变（#440）。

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

## 6. 确定性模式（#441）

```bash
remilia-replay \
  -config config.v2.yaml \
  -account default/onebot/10001 \
  -from 2026-12-01 -to 2026-12-13 \
  -deterministic -seed 42 \
  -virtual-start 2026-12-01T00:00:00Z \
  -virtual-end 2026-12-13T23:59:59Z \
  -out deterministic.json
```

- 运行时注入 `clock.Source`：事件处理使用固定种子随机/ID 生成器；engine TTL/one-shot、FSM 会话 TTL 与插件 `pctx.Now()`/`c.NewID` 等跟随虚拟时钟；scheduler 的任务按虚拟时间顺序通过 `NextDue`/`RunDue` 同步推进（`Every`/`After`/cron 与 `remind`/`subscription` 等 Setup 注册的任务在虚拟时间到期时确定性触发），效果进入报告的 `scheduled_effects`，不在事件循环里起真实时间 goroutine。
- 相同 spool 历史 fixture、seed、`virtual_start`/`virtual_end` 在不同墙钟时间与时区下产生逐字节一致的报告；`generated_at` 为虚拟终点，`duration_ms`/`latency_ms` 固定为 0，事件时间统一为 UTC。取消 replay context 会在推进事件/虚拟时间前返回错误，不留下 goroutine 或临时资源。
- 报告明确列出未能虚拟化的边界（`nondeterminism`）：平台适配器 service（离线回放不注入）、直接调用 `time.Now`/`math/rand`/`net/http` 而未使用注入原语的插件、未配置 cassette 时的外部 HTTP guard 拦截、cassette miss/passthrough/fallback，以及定时任务错误/孤儿效果。未配置 cassette 时确定性模式安装 reject guard：任何通过 `pctx.HTTPClient` 的外部调用都不会访问网络，而是返回 `cassette.ErrUnrecorded` 并记入报告。
- 兼容性：未传 `-deterministic` 且配置未开启时，报告不包含确定性附加字段，`generated_at`/耗时仍为墙钟元数据，旧 baseline/diff 与退出码（0/1/2/3）不变。

## 7. 外部调用录制/回放（cassette，#441）

`cassette` 覆盖配置的外部 HTTP/MCP/AI Provider 客户端边界（`builtin/ai` 的 `openai`/`mcp:<server>`、`builtin/subscription` 的 `subscription`，以及通过 `plugin.ServiceHTTPClient`/`egress.WithHTTPClient` 注入的客户端）：

```bash
# 1) 录制：真实访问并写出版物磁带（目录自动创建）
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -deterministic -seed 42 -virtual-start 2026-12-01T00:00:00Z -virtual-end 2026-12-01T01:00:00Z \
  -cassette-dir data/v2/replay/cassettes -cassette-mode record -out record.json

# 2) 回放：网络关闭也可运行；默认 miss 失败且不访问网络
remilia-replay -config config.v2.yaml -account default/onebot/10001 \
  -deterministic -seed 42 -virtual-start 2026-12-01T00:00:00Z -virtual-end 2026-12-01T01:00:00Z \
  -cassette-dir data/v2/replay/cassettes -cassette-mode replay \
  -cassette-miss fail -out replay.json -baseline record.json -fail-on-diff
```

- 存储格式：每个服务一个 `<dir>/<service>.json`（schema `remilia.cassette/v1`，文件权限 `0600`，目录 `0700`）；写盘采用同目录临时文件 + fsync + 原子 rename，失败/中断清理临时文件，重复 replay 不修改或追加磁带，重复 record 覆盖生成确定性文件（不包含墙钟时间戳）。
- 请求匹配：方法 + 规范化 URL（scheme/host/path/排序 query）+ 排除敏感请求头/按脱敏配置规范化后的其余请求头（`redact_values` 同步作用）+ 请求体 SHA-256 指纹；请求正文不写入磁带。`redact_headers`/`redact_query` 及内置敏感头/查询名的值被轮换时仍命中同一录制交互，非敏感头/查询差异仍返回 miss；预发布旧版指纹磁带不再兼容（#679），需重新录制。相同指纹按录制顺序逐次消费，额外调用按 miss 策略处理；请求体/URL/方法变化会返回包含服务、脱敏 URL、相似条目数与磁带路径的 `MissError`（`errors.Is(err, cassette.ErrCacheMiss)`）。
- 响应回放：保存状态码、响应头与正文（utf8 或 base64）；响应/请求大小由 `max_response_bytes`/`max_request_bytes` 限制，超限返回 `ErrResponseTooLarge`/`ErrRequestTooLarge`，条目数超限返回 `ErrTooManyEntries`。损坏/截断/版本不符/哈希不符/非法编码返回 `ErrCorrupt` 并指出路径与原因。
- miss 策略：`fail`（默认，不访问网络）、`record`（显式真实调用并写入磁带）、`passthrough`（真实调用不录制，报告标记）、`fallback`（使用 Fallback/Base 传输层，报告标记）；任何真实调用发生前失败路径都会脱敏请求 URL，避免 `url.Error`/日志/报告带出查询 token。
- 脱敏：默认对 `Authorization`、`Cookie`/`Set-Cookie`、`X-Api-Key`/`*token*`/`*secret*`/`*session-id*` 等敏感请求/响应头、URL userinfo 与敏感 query 参数（`token`/`secret`/`password`/`api_key`/`key`/`auth`/`signature`/`code` 等）、JSON 响应中的敏感字段（`token`/`secret`/`password`/`api_key` 等；保留 `total_tokens` 等非秘密用量字段）替换为 `REDACTED`；`redact_values` 中的显式秘密值同时替换原始字节与 JSON 转义形态（含引号/反斜杠/换行/控制字符），JSON 正文按嵌套字符串字段逐个脱敏并保持合法 JSON，畸形 JSON 与非 JSON 正文回退为转义安全替换。调用方在 record 模式仍拿到原始实时响应；磁带与回放响应使用脱敏副本。
- 已知边界：cassette 只覆盖经过配置边界/注入 HTTP 客户端的调用；直接自建 `http.Client`、平台适配器网络流、WASM 外部插件网络仍不受控，确定性报告会以 `plugin_direct_syscall`/`platform_service` 等条目提示。回放响应必须满足 JSON/SSE 客户端解析（脱敏只替换敏感值，不改变协议结构）。

## 8. 切换前证据（#171）

建议按账号记录以下材料，作为 #171 的门禁证据：

1. 回放窗口：`from`/`to`（通常覆盖最近 3–14 天，或一个完整业务周期）；
2. 报告：`summary.errors == 0`，且 `matched/effects` 与预期量级一致；
3. 基线 diff：与上一稳定构建对比，差异逐条确认（预期变化/无变化）；
4. 运行环境：`remilia-replay --version` 输出的 `distribution_version`/
   `framework_version`（报告内同样记录）、插件版本、state 来源（memory 或副本）；
5. 命令与退出码（CI 日志）。

注意：回放证明的是“录制事件在离线 state 下的处理结果”，不能替代 `/ping`、
outbox 观测和真实平台回归；它用于发现 handler/effect 的语义漂移。

## 9. 保留与隐私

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

## 10. 故障排查

| 现象 | 原因/处理 |
|---|---|
| `history` 为空但账号有流量 | WAL 未触发压缩归档，且记录已被回收；确认升级后是否运行过、`history_retention` 是否太短 |
| 旧事件出现在任何窗口之外 | 旧记录 `received_at` 为零，只能在 `-from/-to` 都为空时读取 |
| `account ... not found` | `-account` 与配置 `tenant/platform/account` 不一致 |
| 报告里 handler 很少/没有 | 插件未启用、state 为空、平台 service 缺失或事件 kind 不匹配；`external_plugins` 加载/信任失败会直接报错退出而非静默缺失；用 `-state-dir` 副本重试 |
| `-state-dir` 回放报 `state/encrypted` / `wrong key` / `unresolved secret reference` / `plaintext not allowed` | 配置启用了 `secrets.encryption`（或 `encrypt_state`）但状态副本由不同 key/scope 加密、密钥缺失或历史明文被严格策略拒绝；使用与生产一致的 keyring/策略，或在副本与配置匹配后重试；回放不会把密文交给插件 |
| 两次回放效果不同 | 未启用 `-deterministic` 时插件内部可能使用墙钟/随机数，或状态在两次运行间发生变化（见设计说明第 5 节）；启用确定性模式后检查报告 `nondeterminism` 中列出的未虚拟化边界 |
| `cassette: miss in service ...` | 回放遇到未录制/已变化请求；按错误中的服务/脱敏 URL/磁带路径核对，确认请求未变后重新用 `-cassette-mode record` 录制，或显式选择 `-cassette-miss passthrough|fallback` 并在报告确认标记 |
| `cassette: corrupt cassette ...` | 磁带 JSON 损坏、schema 版本不符或正文哈希不符；删除并重新录制该服务磁带，检查是否被外部修改/截断 |
| `cassette: unrecorded external call` | 确定性模式未配置 cassette（reject guard）或外部插件绕过注入客户端；配置 `-cassette-mode record/replay` 或让插件改用 `pctx.HTTPClient` |
| `replay: virtual_end ... is before ...` | 显式 `-virtual-end` 早于虚拟起点或已处理事件/最后事件时间；调整窗口或省略 `-virtual-end` |
| diff 出现大量 `event_added/removed` | 两次窗口或 spool 内容不同；先固定 `-from/-to`/`-limit`；账号或窗口不一致会直接报错 |
| `diff account/window mismatch` | 基线与候选报告不是同一账号或 `from`/`to` 不一致；用相同账号和窗口重新生成 |
| Redis 窗口缺事件 | Stream 已被 `XTRIM`/`MAXLEN` 裁剪，或时间窗口跨越 Stream 保留边界 |
