# v2 启动前自检（`remilia doctor`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20）

`remilia --check` 只校验配置文件本身。`remilia doctor` 在启动或切换账号前，额外验证数据目录、
state/lease/spool/outbox 后端、admin 监听规则、平台凭据、插件清单与时钟偏差，并把结果输出为
稳定的 JSON 报告。它只做只读探测：**不消费事件、不写生产状态、不入队效果**。

## 用法

```bash
# 离线检查（默认，不联网）
remilia doctor --config=config.v2.yaml

# 机器可读报告：CI、切换脚本、#171 验收证据
remilia doctor --config=config.v2.yaml --json

# 只检查一个账号，并验证平台凭据
remilia doctor --config=config.v2.yaml --online --account=default/telegram/123456
```

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | v2 配置路径 |
| `--json` | `false` | 只输出 JSON 报告；不打印人类可读文本与日志 |
| `--online` | `false` | 探测平台凭据；默认离线，不发起任何平台请求 |
| `--account` | 空（全部） | 只检查 `tenant/platform/account`；凭据探测也只用该账号 |
| `--timeout` | `10s` | 单项检查超时；超时不会中断其余检查 |

退出码：

| 退出码 | 含义 |
|---|---|
| `0` | 没有 `fail`（可以有 `skip`/`unknown`） |
| `1` | 至少一项 `fail`；可直接用于 CI 与切换脚本门禁 |
| `2` | 参数错误（例如 `--timeout 0s`、未知参数） |

`--json` 模式下 stdout 只有一行 JSON；错误只写 stderr。报告中的任何 token、密码、AppSecret、
Authorization 头、URL 内嵌凭据以及通过 `secret:` 引用解析的密钥值、插件/连接器配置凭据都会被
替换为 `<redacted>`。密钥引用/provider/加密配置与 doctor `secrets` 检查细节见
[密钥引用与信封加密](../04-operations/SECRETS.md)。

## 检查项

| 名称 | 默认执行 | `--online` | 说明 |
|---|---|---|---|
| `config` | 是 | 是 | 严格 YAML（未知字段报错）、配置校验（含 `node.id` 规范校验：ASCII `[A-Za-z0-9._-]`、首尾字母数字、≤128、无 `..`；拒绝非法/显式空 `node.id` 并报告 `config: node.id ...`）、`${VAR}` 展开；列出引用的环境变量名，缺少变量直接 fail；同时复核规范化监听地址冲突（账号/admin/独立 pprof/启用 connector）、per-account spool/outbox/state 目录重叠与 `ha.mode: node` + file outbox，并记录显式 unsafe opt-in（`ha.allow_unsafe_shared_dirs`/`ha.outbox.allow_unsafe_file`）豁免详情 |
| `data-dir` | 是 | 是 | 只探测已存在的 state/spool/outbox/dlq/lease 目录：在其中创建并删除 `.doctor-*` 探针文件验证可写；缺失目录不创建，按未初始化/不可用报告；账号目录重叠/嵌套不再静默去重，而是失败并列出双方账号/字段/路径（显式 unsafe opt-in 时记录豁免） |
| `state-backend` | 是 | 是 | memory 直接通过；file/sqlite 只 `Open` + `List` 诊断 namespace；缺失的 state 路径报告为未初始化（skip）；redis 只 `PING`/`INFO` |
| `plugin-scope-state` | 仅检测到 `<state.dir>/plugin-scope`、`<state.dir>/plugin-scope.db`（含另一后端遗留工件）或 Redis `plugin-state:` 时 | 是 | 只读诊断 node/cluster 插件作用域状态（#677）：报告 `records`/`namespaces`、`active_key_records`、`old_key_records`、`unknown_key_records`、`plaintext_records`、`incompatible_records`、`invalid_namespace_records`、`leftover`/`leftover_paths`；旧 key/未知 key/不兼容密文/非法 namespace/遗留工件（及严格策略明文）fail 并提示 `remilia state reencrypt --offline` 或验证迁移后清理旧后端工件；不输出状态值或密钥材料 |
| `lease-backend` | 是 | 是 | file 目录可写且支持独占锁；redis `PING`；etcd 只读 `Get`；k8s 只检测 in-cluster 标记 |
| `spool` | 是 | 是 | wal 只读扫描 `wal.log` 帧与 `commit.json`；redis 只 `PING` |
| `outbox` | 是 | 是 | file 只读扫描 `outbox.log` 帧；redis 只 `PING` |
| `media-backend` | 是 | 是 | 媒体缓存关闭时 skip；local 通过；object 离线只校验配置（不联网），`--online` 先解析外部密钥引用再执行只读 `HEAD bucket` 连通性/凭据探测；密钥解析失败不访问 endpoint；不输出 endpoint/凭据 |
| `admin` | 是 | 是 | `admin.listen` 必须是 `host:port`；非回环监听必须至少配置一条 `admin.tokens` 命名规则 |
| `secrets` | 仅配置了密钥引用/provider/加密时 | 是 | 校验 provider 静态配置、本地 env/file 引用缺失/过期、provider 连通性（`--online` 才联网）与信封加密密钥（key id/解码/active）就绪；离线模式跳过外部 provider 网络检查并提示 `--online`；`--online` 在平台/媒体探测前解析全部外部引用；报告不包含任何密钥值。仅设置 `secrets.timeout` 不会追加此行 |
| `platform-credentials` | 否（skip） | 是 | Telegram `getMe`、Discord `/users/@me`、QQ app token、Satori 事件端点连通性、Milky `get_login_info`；`--online` 外部密钥解析失败时直接失败并跳过所有平台请求（#550） |
| `plugins` | 是 | 是 | 注册内置插件表，校验 `plugins.<name>` 是否存在、`enabled` 类型、依赖声明（`name@constraint` 版本约束、必选缺失/禁用、scope、必选依赖环与可选依赖缺失/禁用语义，与 Host 启动校验一致；#610），并按插件声明的 `ConfigSchema` 校验配置（类型/必填/枚举/未知键等，与 `--check`/启动一致；不执行插件 Setup） |
| `plugin-installations` | 是 | 是 | 只读报告 `external_plugins`/包管理器安装健康：配置/lockfile/制品哈希/manifest 副本/签名漂移与挂起事务（`fail`），手工条目无信任策略时标 `manual`；不执行 guest 代码、不恢复事务 |
| `clock-skew` | 是 | 是 | 配置了 Redis 时比较 Redis `TIME` 与本机时钟，超过 ±5s 判 fail；未配置 Redis 时 skip |

每个检查独立执行并单独计时；一项失败不会阻止其余检查。状态含义：

- `pass`：检查通过。
- `fail`：确定失败；命令退出码为 1。
- `skip`：当前配置/模式下不适用（例如离线模式下的凭据检查、尚未初始化的新账号 spool）。
- `unknown`：无法得出结论（例如 Redis 不可达导致时钟偏差未知），不算失败但需要人工确认。

### 只读保证

- WAL/outbox 检查**不调用** `wal.Open`/`fileoutbox.Open`。后者会在损坏或回收时重写日志；doctor
  只按帧格式扫描，尾部未写完的帧视为运行期正常现象。
- state 的 file/sqlite 检查只打开存储并 `List(doctor, "", 1)`；不 `Put`/`Delete`/`CAS`。
  未初始化的库标记为 skip，不会创建 `state.db`。`plugin-scope-state` 只读枚举
  `<state.dir>/plugin-scope` / `<state.dir>/plugin-scope.db` / Redis `plugin-state:` 记录并
  分类信封 key 状态，不创建目录/数据库、不写回、不迁移。
- Redis 只执行 `PING`/`INFO`/`TIME`；etcd 只 `Get` 一个不存在的 `doctor/probe` key。
- 不连接事件网关、不消费 update/事件、不 `Enqueue` 效果、不获取生产 lease。
- `media-backend` 离线模式只做对象存储配置/凭据字段校验（不访问 endpoint）；`--online`
  仅对对象存储执行只读 `HEAD bucket`（无 Put/Delete/List 写入副作用），错误与报告隐藏
  endpoint 与凭据。
- file lease 探测只对 `doctor-*.lock` 临时文件加锁并立即删除。
- 数据目录检查只在**已存在**的目录中写入/删除一个探针文件；缺失目录不会被
  `MkdirAll` 创建，而是报告为不可用/未初始化。file lease 只会在已存在的目录中创建/删除
  临时锁文件。除此之外 doctor 不写入生产状态（sqlite 的 WAL/SHM 由驱动按只读查询维护）。
- `GET /api/v1/doctor` 会执行上述目录探针与本地 state 打开，因此要求 operator/owner
  token；viewer token 调用返回 `403`，不会触发任何文件系统写入或 SQLite 打开（#354）。

## 插件 doctor 检查（#426）

运行中的插件可通过 `pctx.DoctorChecks.Add(plugin.DoctorCheck{...})` 注册检查；`doctor.Run` 在固定检查（12 项，配置了密钥/provider/加密时为 13 项）之后按名称顺序追加插件检查（报告名称 `plugin.<plugin>.<check>`，account scope 含 `tenant/platform/account` 段）。每个插件检查有独立超时（注册声明的超时或 `--timeout` 取较小值，最大 10s）、panic 恢复与 goroutine 隔离：单项失败、超时或 panic 只影响该条目，不中止其他检查；`details` 限制深度/条目/字符串长度。插件检查输出与固定检查一样经过密钥脱敏（配置凭据与注册表密钥）。

`GET /api/v1/doctor`（operator/owner）把运行中 Host 的注册表传入 doctor，因此会包含插件检查；离线 CLI `remilia doctor` 没有运行中的插件 Host，只执行固定 12 项检查（配置了密钥/provider/加密时追加 secrets 为 13 项）。插件 Disable/Reload/Teardown 会原子移除/替换其检查条目。

## 在线模式与实时账号安全

默认离线模式完全不联网，可在运行中的账号旁边安全执行。`--online` 先通过在线配置加载
路径解析所有 `secret:<provider>/<name>` 引用（遵循 `secrets.timeout`），再探测平台凭据
与媒体对象存储；外部 provider 拒绝/超时/缺失时 `secrets` 与相应凭据检查报告明确的
密钥解析失败，不向平台或对象存储发送含引用路径的请求（#550）。所有解析值只进入
报告脱敏集合，不会出现在 JSON/文本输出中。离线模式不访问任何外部 provider。

`--online` 只做身份/连通性读取：

| 平台 | 探测 | 实时账号 |
|---|---|---|
| Telegram | `GET /bot<token>/getMe` | 安全（不消费 update） |
| Discord | `GET /users/@me`（`Authorization: Bot`） | 安全 |
| Satori | `GET /<version>/events`，不做 WebSocket 升级 | 安全（只验证可达性/鉴权） |
| Milky | `POST /api/get_login_info` | 安全 |
| QQ 官方 | `POST token_url` 申请 app access token | 建议在维护窗口/摘流后执行：会消耗一次 token 签发，可能触发平台频率限制 |
| OneBot / WeChat / Terminal | 无只读凭据端点 | skip |

结论：**没有任何检查需要先摘流（fence）才能保证安全**。如果切换窗口要求“零额外平台调用”，
先跑离线模式；`--online` 放在切换前、账号已停止入站但尚未接管的窗口执行即可。

按实时账号划分：

- **运行中可安全执行**：`config`、`data-dir`、`state-backend`、`lease-backend`、`spool`、`outbox`、
  `admin`、`plugins`、`plugin-installations`、`clock-skew`，以及 Telegram/Discord/Satori/Milky 的 `--online` 探测。
- **建议先摘流/维护窗口**：QQ 的 `--online` 探测（会签发一次 app access token）。
- **必须先摘流**：无。所有检查都不消费事件、不获取生产 lease；个别后端（sqlite 第二连接）由驱动
  自行加锁，可能短暂等待 busy_timeout，但不会改变业务状态。

## JSON 报告

```json
{
  "generated_at": "2026-12-13T04:00:00Z",
  "node": "node-a",
  "version": "remilia-v2.0.0",
  "summary": {"pass": 7, "fail": 0, "skip": 3, "unknown": 0},
  "checks": [
    {
      "name": "admin",
      "status": "pass",
      "message": "admin listen/token rule is valid",
      "duration_ms": 0,
      "details": {"listen": "127.0.0.1:8090", "loopback": true, "token_set": false}
    }
  ]
}
```

稳定字段：`generated_at`（UTC RFC3339）、`node`、`version`、`summary.{pass,fail,skip,unknown}`、
`checks[].{name,status,message,duration_ms}`；`hint`、`details` 可选。`details` 只包含计数、路径、
后端类型、检查结果等非敏感信息，所有字符串仍会经过脱敏。

## CI 与切换门禁

```bash
# 失败即非零退出；报告留档
remilia doctor --config=config.v2.yaml --json > doctor-preflight.json || exit 1

# 生成证据指纹
sha256sum doctor-preflight.json
```

切换脚本可以只依赖退出码，也可以解析 JSON：

```bash
remilia doctor --config=config.v2.yaml --json > doctor-before.json
python -c 'import json,sys; r=json.load(open("doctor-before.json")); sys.exit(1 if r["summary"]["fail"] else 0)'
```

该报告可直接附到 [#171](https://github.com/KomeiDiSanXian/remilia/issues/171) 的真实账号切换记录：
保留 `generated_at`、`version`、账号、`--online` 与否、失败项与对应修复。切换后回滚前再跑一次，
两次报告都无 `fail` 才算通过。

## Admin 端点

启动 admin 后（`admin.listen` 非空）：

```bash
curl -s -H "Authorization: Bearer $REMILIA_ADMIN_TOKEN" \
  http://127.0.0.1:8090/api/v1/doctor
```

- 运行与 CLI 相同的**离线安全子集**；始终跳过平台凭据探测。
- 无 `fail` 返回 `200`，存在 `fail` 返回 `503`；响应体是同一份 JSON 报告。
- 和其他 admin 端点一样受 token 保护；由于会执行目录探针和本地 state 打开，
  需要 **operator 或 owner** 角色，viewer token 返回 `403`（#354）。`/healthz`、`/readyz` 仍公开。

## 已知限制

- v2 没有独立的插件数据目录：日志默认写 stderr，配置 `logging.file` 时同时写文件；
  插件状态走 state 后端。doctor 只检查实际存在的 state/spool/outbox/dlq/lease 目录。
- 插件配置支持声明式 `ConfigSchema`（`plugin/config_schema.go`）：`--check`、启动/Host
  加载和 `doctor` 的 `plugins` 检查都会校验 `plugins.<name>` 的类型、必填、枚举、模式、
  条件字段与未知键；`doctor` 不实例化插件、不执行 `Setup` 或依赖运行环境的插件自定义检查。
- v2 已提供 `observability.pprof` 配置（见 [可观测性](OBSERVABILITY.md)），其字段、token
  规则与非回环监听约束由 `config` 检查（与 `--check` 同一加载校验路径）检查；`admin`
  检查只验证 `admin.listen` 与 `admin.tokens` 规则，不探测 pprof listener 连通性；预发布别名 `plugins.lang`/`admin.token` 会在配置校验阶段直接失败（不再输出弃用告警）。
- `secrets` 检查只在配置了密钥引用、provider（`providers.file.dir`、`providers.vault.url/token`）
  或 `secrets.encryption` 时追加；仅设置 `secrets.timeout` 不改变默认检查数量与输出
  （见 [密钥引用与信封加密](../04-operations/SECRETS.md)）。`plugin-scope-state` 仅在存在
  插件作用域工件（或配置 Redis 后端）时追加，没有 node/cluster 状态的既有部署保持原检查数量。
- Redis spool 探测复刻运行期连接参数；如果实际部署依赖 Redis AUTH 而运行期未传凭据，doctor 会
  如实报 `NOAUTH`，不会用 lease 凭据掩盖问题。
- `unknown` 不会让命令失败；切换门禁应以 `summary.fail == 0` 且人工确认 `unknown` 为准。

## 相关

- [管理 API（只读）](API_SERVER.md)
- [v2 运维与故障排查](V2_TROUBLESHOOTING.md)
- [v1 → v2 切换 / 回滚演练](V2_CUTOVER_DRILL.md)
- [v2 配置参考](CONFIGURATION_QUICKREF.md)
