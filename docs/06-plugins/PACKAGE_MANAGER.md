# 插件包管理器与注册表 CLI（#427）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）
>
> 适用对象：部署运维、插件发布者。实现 `remilia plugin install|update|rollback|remove|list|outdated|verify|recover`，
> 复用 [插件供应链](SUPPLY_CHAIN.md) 的 `plugin.lock`、ed25519 签名与 `plugins.trust` 策略。

## 1. 概述

包管理器负责把**已签名的外部 WASM 插件**从注册表安全地安装到本机：

- 从 `plugins.registry.sources` 配置的本地目录或 HTTPS 注册表索引解析版本；
- 下载 manifest 与 `.wasm`（或安全解包的 `.zip`/`.tar.gz` 归档），校验校验和、manifest/制品哈希、
  lockfile 条目签名与信任策略（受信任 key / 撤销列表 / `require_signature`）；
- 在 `state_dir/tmp` 暂存全部文件；通过事务 journal 原子提交制品、manifest 副本、
  `external_plugins` 配置条目、`plugin.lock` 与包管理器状态；
- 任何失败（网络、校验、配置校验、写入/落盘）都从 journal 备份恢复旧文件，既有制品/配置/lockfile 不变；
- 维护有界回滚历史（最近 3 个快照），`rollback` 可恢复上一次安装/更新/移除前的完整状态并继续通过离线 `verify`；
- 审计记录写入 `state_dir/audit.jsonl`；注册表凭据只从环境变量读取，且仅发送到配置源同源 HTTPS 地址，
  不会出现在日志、错误、审计或状态中。

设计边界：

- 只支持 `source: wasm` 的外部插件；`process` 运行时未实现，注册表索引会明确拒绝。
- 不替代手工 `external_plugins` + `plugin-sign` + `pluginlint` 工作流；手工条目仍由现有加载与信任校验处理，
  包管理器不会静默覆盖同名手工条目。
- 不包含在线市场/GUI、托管注册表服务、自动密钥管理或运行时 ABI 变更。

## 2. 配置

`plugins.registry` 与 `plugins.trust` 一样是 `plugins` 下的保留键（不是插件名），严格解码未知字段。
未配置时手工工作流完全不变；`plugins.registry: {}` 也不会隐式启用默认源。

```yaml
plugins:
  trust:                         # 安装/更新/验证外部插件必需
    keys:
      - id: deploy-2026
        public_key: "base64(ed25519 public key)"
    revoked: ["deploy-2025"]
    lockfile: plugin.lock
    require_signature: true
  registry:
    sources:
      - name: local
        type: directory
        path: ./plugin-registry          # 目录（读取 <dir>/index.json）或显式 .json 文件
      - name: team
        type: https
        url: https://plugins.example.com/registry/index.json
        token_env: PLUGIN_REGISTRY_TOKEN # 读取 Bearer token 的环境变量名
        ca_file: ./deploy/registry-ca.pem # 可选：私有 CA/自签证书 PEM
    install_dir: data/v2/plugins         # 活动 .wasm 与 .manifest.json 副本
    state_dir: data/v2/plugins/.state    # state.json、回滚备份、事务日志、audit.jsonl
    channel: stable                      # stable | rc | beta
    allow_prerelease: false              # true 时覆盖 channel 预发布限制
    allow_downgrade: false               # true 时允许降级（等价于 --allow-downgrade）
    retries: 2                           # 传输失败额外重试次数（0..5；默认 0）
    timeout: 15s                         # 单次 HTTPS 请求超时（<=5m）
    max_index_bytes: 2097152             # 索引最大字节（默认 2MiB，<=16MiB）
    max_artifact_bytes: 52428800         # 下载制品/归档最大字节（默认 50MiB，<=512MiB）
    max_extract_bytes: 104857600         # 解压累计字节上限（默认 100MiB，<=512MiB）
    max_extract_files: 64                # 归档条目数上限（默认 64，<=10000）
```

配置校验规则：

- `sources[].name` 必填且唯一，使用共享插件标识符规则（1..100 字节，首字符为 ASCII
  字母/数字，其余只允许字母/数字/`_`/`.`/`-`，禁止 `..`）；
- `type: directory` 必须提供 `path`，拒绝 `url`、`scheme://` 路径以及 `token_env`/`ca_file`；
- `type: https` 必须提供 `url`，只允许 `https`、必须有 host、禁止内嵌 `user:pass@` 凭据；
- `token_env` 必须是环境变量名；`ca_file` 必须是可读 PEM（在构造 Manager 时加载）；
- `channel` 只能是 `stable|rc|beta`；`retries` 0..5；`timeout` >0 且 <=5m；各大小上限非负并有上界（`max_extract_files` <=10000）；
- 保留名 `trust`/`registry` 不能作为插件包名或 `external_plugins[].name`；
- 插件标识符（`Manifest.Name`、`external_plugins[].name`、索引包名、包管理器状态、
  脚手架生成与 `pluginlint` 静态校验）统一使用 `plugin.ValidatePluginName`：1..100
  字节，首字符 ASCII 字母/数字，其余只允许字母/数字/`_`/`.`/`-`，拒绝 `/`、`\`、`:`、
  控制字符、路径穿越 `..`、前导 `.`/`-`/`_` 与保留名 `trust`/`registry`（#609）。
  因此接受的名称不会产生调度器 `name/` 前缀碰撞、状态命名空间冒号歧义或 admin 路由
  路径冲突。

## 3. CLI

```bash
remilia plugin install [--config config.v2.yaml] <name[@constraint]> [flags]
remilia plugin update  [--config config.v2.yaml] [<name[@constraint]>] [flags]
remilia plugin rollback [--config config.v2.yaml] <name> [--json]
remilia plugin remove  [--config config.v2.yaml] <name> [--json]
remilia plugin list    [--config config.v2.yaml] [--json] [--sbom]
remilia plugin outdated [--config config.v2.yaml] [flags]
remilia plugin verify  [--config config.v2.yaml] [<name>] [--json] [--sbom]
remilia plugin recover [--config config.v2.yaml] [--json]
```

- 退出码：`0` 成功；`1` 操作/校验/网络失败；`2` 参数或用法错误。
- 位置参数与 flag 可任意交替（`remilia plugin install echo --json` 与 `--json echo` 等价）。
- `--json` 在 stdout 输出**单个**稳定 JSON 对象，人类可读文本与错误写 stderr；
  `verify`/`outdated` 失败时仍先输出报告，再写脱敏错误并以 1 退出。
- `--sbom` 输出 `schema: 1` 的精简组件清单（name/version/type/source/registry/path/hashes/
  key_id/signature/status；见 `internal/jsonx` 确定性编码）。用于 `verify`、`list`、`install`。

### 3.1 安装与更新

```bash
# 安装指定约束（约束复用 plugin 依赖语法：=、>=、<=、^、~、逗号组合）
remilia plugin install weather@^1.0.0 --config config.v2.yaml
remilia plugin install weather --constraint ">=1.0.0,<2.0.0" --channel rc
remilia plugin install weather --version 1.2.0 --source local --json

remilia plugin update weather --channel stable
remilia plugin update                # 更新全部已安装插件
remilia plugin update weather --version 1.1.0 --allow-downgrade
```

版本解析：

- 按 `sources` 配置顺序遍历所有源（或 `--source` 指定源）；同版本优先保留先出现的源；
  某个源失败但其他源提供候选时使用可用候选，所有源都失败才返回聚合错误。
- 版本必须为 semver（`1.0.0`、`1.2.0-rc.1` 等；允许 `v` 前缀/1-3 段与构建元数据，比较遵循 semver 2.0.0）。
- 通道规则与更新器一致：`stable` 只接受正式版；`rc` 接受正式版与首个预发布标识为 `rc` 的版本；
  `beta` 接受所有预发布版；`--allow-prerelease` 覆盖上述限制。`channel` 字段若显式写出必须与版本预发布形态一致。
- 选择满足约束与通道的最高版本；`yanked: true` 的版本不参与选择。
- **降级保护**：目标版本低于已安装版本时默认返回 `downgrade refused`；必须显式传 `--allow-downgrade`
  或配置 `plugins.registry.allow_downgrade: true`。
- **幂等**：同版本且 manifest/制品哈希相同返回 `up-to-date`（`changed: false`，不重写配置/lockfile/状态）；
  同版本不同内容被拒绝（需要提升版本号并重新签名），不会覆盖已签名内容。
- `install` 的 `@constraint`/`--constraint` 会记录到安装元数据；后续 `update <name>` 未显式指定约束时
  继承该约束，`update` 显式约束覆盖记录。`update` 不支持同时给全部插件指定约束。
- 已安装插件但在配置/锁定/制品/manifest 上存在漂移时，`install`/`update` 拒绝继续并提示先 `verify`/修复，
  防止在损坏状态上叠加事务。

### 3.2 列表、过期检查与离线校验

```bash
remilia plugin list --json
remilia plugin outdated --json --channel stable
remilia plugin verify --json
remilia plugin verify weather --sbom
```

- `list`：合并已安装元数据与 `external_plugins`（含手工条目），报告
  `version`（已安装/配置版本）、`config_version`、`lockfile_version`、`status`
  （`ok`/`drift`/`unmanaged`）与漂移 `issues`（含手工条目的 lockfile 缺失/版本/manifest 哈希/
  制品哈希漂移）。不访问网络。
- `outdated`：对每个受管插件按约束/通道查询注册表最高匹配版本，报告
  `installed_version`、`lockfile_version`、`latest_version`、`latest_source`、`status`
  （`outdated`/`up-to-date`/`ahead`/`error`）以及 `drift`/`issues`（配置/lockfile/制品漂移）；
  查询失败逐条列出错误且以 1 退出。需要注册表源。
- `verify`：**完全离线**（不访问任何注册表源）。使用 `plugins.trust` 的 `keys`、`revoked`、`lockfile`
  与 `external_plugins` 重建运行期 `plugin.Manifest`，读取制品字节并执行与 `Registry.Verify`
  等价的校验（lockfile 条目、版本/来源漂移、manifest 哈希、artifact 哈希、签名、未知/已撤销 key、`require_signature`），
  并校验受管插件的配置路径/版本/作用域、lockfile 一致性、manifest 副本与元数据。
  失败会给出可操作错误（如 `version drift`、`artifact hash mismatch`、`signature verification failed`、
  `signing key is revoked`、`artifact ... is missing or unreadable`），并写入审计记录。

### 3.3 回滚、移除与恢复

```bash
remilia plugin rollback weather
remilia plugin remove weather
remilia plugin recover --json
```

- 每次成功的 install/update/remove 前都会保存上一状态快照（配置条目、lockfile 条目、
  artifact/manifest 备份、安装元数据，最多保留 3 个）。`rollback` 在进入事务前校验快照元数据、
  备份哈希/签名与当前信任策略；校验失败（随时拒绝损坏或被篡改的备份）时现有状态保持不变。
  校验通过后恢复最近快照并删除该快照备份；若恢复到首次安装前，则移除插件配置/lockfile 条目/活动制品与状态记录。
- **运行时状态 schema 保护（#649/#676）**：安装/更新记录的 `state_schema_version` 来自签名
  manifest（`external_plugins[].state_schema_version` 同步写入签名 manifest 哈希，签名字段
  不可由配置绕过）。外部 WASM 插件当前没有状态迁移 ABI，签名 manifest 声明
  `state_schema_version > 0` 时 `install`/`update`/`rollback` 在材料化/解析阶段返回
  `ErrIntegrity`（同时保留 `plugin.ErrStateSchemaMigrationUnsupported` 分类），不写任何配置、
  lockfile、制品或状态记录；配置中的非零值同样在 `external_plugins` 配置校验与 `--check`
  被拒绝。对 #676 之前已安装的 legacy 记录，若活动/快照记录的 runtime state schema 高于
  目标 manifest schema，`update`/`rollback` 仍返回 `ErrRuntimeStateIncompatible` 且不写任何
  文件；回滚也不会激活 schema>0 的 legacy manifest 快照。快照/记录保留
  `state_schema_version` 字段并在解析时校验非负；相同 schema（WASM 即 `0`）的升级与回滚正常，
  不会把旧二进制暴露给已按新 schema 写入的插件状态。
- 回滚提交前会重新校验快照的元数据一致性、备份 artifact/manifest 哈希，以及当前 `plugins.trust`
  策略下的 manifest/制品/签名/lockfile（含撤销 key）；备份缺失、损坏或被篡改（或快照在当前策略下
  无法通过 verify）时拒绝回滚且不修改现有状态。
- `remove` 原子删除活动 `.wasm`、manifest 副本、`external_plugins` 条目、lockfile 条目并记录移除状态；
  移除后仍可 `rollback` 恢复。
- 修复/回滚后可用 `verify` 验证；恢复后的条目仍满足 `Registry.Verify`。
- 任何 `remilia plugin` 命令、`remilia --check` 与正常启动都会在执行前恢复挂起的 prepared 事务；
  `remilia plugin recover` 显式执行并输出恢复结果。`doctor` 只读报告挂起事务，不自动修改文件。

## 4. 注册表索引格式（schema 1）

本地目录源的 `index.json` 与 HTTPS 源的 URL 返回同一格式：

```json
{
  "schema": 1,
  "packages": [
    {
      "name": "weather",
      "versions": [
        {
          "version": "1.0.0",
          "source": "wasm",
          "channel": "stable",
          "manifest": "packages/weather/1.0.0/manifest.json",
          "artifact": "packages/weather/1.0.0/plugin.wasm",
          "manifest_sha256": "64 lowercase hex",
          "artifact_sha256": "64 lowercase hex",
          "key_id": "deploy-2026",
          "signature": "base64(64-byte ed25519 signature)"
        },
        {
          "version": "1.1.0-rc.1",
          "manifest": "packages/weather/1.1.0-rc.1/manifest.json",
          "artifact": "packages/weather/1.1.0-rc.1/plugin.zip",
          "manifest_sha256": "64 lowercase hex",
          "artifact_sha256": "64 lowercase hex (解包后的 .wasm 哈希)",
          "archive_sha256": "64 lowercase hex (下载的 .zip 字节哈希)",
          "key_id": "deploy-2026",
          "signature": "base64(64-byte ed25519 signature)"
        }
      ]
    }
  ]
}
```

字段与约束：

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `schema` | 是 | 固定为 `1`；其它值立即拒绝 |
| `packages[].name` | 是 | 插件名；整体唯一；共享标识符规则（1..100 字节，首字符 ASCII 字母/数字，其余字母/数字/`_`/`.`/`-`，禁止 `..`）；保留名 `trust`/`registry` 拒绝（#609） |
| `versions[].version` | 是 | semver 文本；同一包内按规范化语义版本去重（如 `1.0.0` 与 `v1.0.0` 冲突）；版本必须与签名 manifest 的 `version` 完全一致 |
| `source` | 否 | 省略即 `wasm`；仅支持 `wasm`，`process` 等拒绝 |
| `channel` | 否 | `stable`/`rc`/`beta`；省略时按版本预发布推导（无预发布=stable，`rc.*`=rc，其它预发布=beta）；显式值必须与推导一致 |
| `manifest` | 是 | manifest JSON 引用：相对路径或 HTTPS URL；不允许 `..`/绝对路径/查询串/片段/反斜杠/非 https scheme |
| `artifact` | 是 | 制品引用；扩展名决定格式：`.wasm`（原始字节）、`.zip`、`.tar.gz`/`.tgz`（安全归档） |
| `manifest_sha256` | 是 | 64 位小写 hex；对解析后的 `plugin.Manifest` 规范化 JSON（`trust.HashManifest`）的 SHA-256 |
| `artifact_sha256` | 是 | 64 位小写 hex；对最终加载的 `.wasm` 字节的 SHA-256（归档格式为解包后的 `.wasm`） |
| `archive_sha256` | 归档时必填 | 64 位小写 hex；下载的 `.zip`/`.tar.gz` 原始字节 SHA-256；`.wasm` 必须省略 |
| `key_id` | 是 | 签名 key id；必须出现在 `plugins.trust.keys` 且不在 `revoked` |
| `signature` | 是 | base64 编码的 64 字节 ed25519 签名；覆盖 `remilia.plugin.signature.v1` domain + name/version/source/manifest/artifact 哈希 |
| `yanked` | 否 | `true` 时不参与版本选择 |

补充规则：

- 索引大小受 `max_index_bytes` 限制；包数上限 10000、单包版本数上限 1000；未知字段按 schema 只增不改忽略。
- 索引校验在解析阶段拒绝重复包名、重复版本、缺失/非法哈希、非法签名、非法/不支持 scheme 与保留插件名。
- 签名 manifest 必须能被 `external_plugins` 运行期重建：`api_version: v2`、`source: wasm`、
  `isolation: sandbox`、`name` 与包名一致、`version` 与索引条目完全一致；当前拒绝
  `description`/`deps`/`optional_deps`（运行期配置无法承载这些字段会导致哈希漂移）。
- 本地源只允许相对引用（清理并校验不逃出注册表根目录）；HTTPS 源只允许相对引用或与配置源**同源**
  （scheme、host、有效端口一致，忽略 host 大小写并按默认端口归一化）的绝对 HTTPS URL：相对引用以
  最终索引 URL（仅允许同源重定向）为基准解析；跨主机/跨端口/子域的绝对引用在请求前按
  `invalid registry index` 拒绝，不发送任何请求或凭据。引用禁止内嵌凭据、查询串与片段；
  HTTP/`file:`/`data:` 等 scheme 一律拒绝。
- 归档（`.zip`/`.tar.gz`）拒绝绝对路径、`..`、反斜杠、Windows 盘符路径、符号链接/硬链接/设备文件、
  多个 `.wasm`、重复 `manifest.json` 与超限条目；允许一个 `.wasm` 与可选 `manifest.json`
  （其内容必须与 `manifest_sha256` 一致）。归档必须提供 `archive_sha256`，解包后 `.wasm` 必须匹配
  `artifact_sha256`；`max_extract_bytes`/`max_extract_files` 限制解压规模。

## 5. HTTPS 源行为、重试与凭据脱敏

- 只允许 `https`；每一跳重定向都必须保持配置源同源（scheme、host、有效端口一致）且为 HTTPS，
  最多 10 跳；跨主机/跨端口/子域重定向、HTTPS→HTTP 降级、非 HTTPS scheme 与内嵌 userinfo 的
  重定向在发出目标请求前拒绝，且作为确定性错误不重试。拒绝前清空重定向请求头，registry bearer
  token 不会跨源或明文转发；错误文本不包含目标 URL/Location 查询串或 token。
- `token_env` 非空时每次请求读取环境变量，仅对配置源同源 HTTPS URL 附加 `Authorization: Bearer <token>`；
  跨源引用在解析阶段即被拒绝，不会读取或附带 token；变量未设置/为空直接报错，不发送匿名请求也不回退。
- `ca_file` 为私有 CA/自签证书提供根证书；未配置时使用系统根证书与 `ProxyFromEnvironment`。
  客户端超时由 `plugins.registry.timeout` 控制。
- 可重试错误：网络错误、HTTP `429`、`500/502/503/504`；按 `Retry-After`（秒，封顶 30s）或指数退避
  （200ms 起，封顶 5s）等待后重试，最多 `retries` 次额外重试。`4xx`（除 429）、校验失败、
  超出大小上限、本地文件/校验失败不重试。
- 错误文本只包含源名与脱敏 URL（移除 userinfo、查询串、片段）；`Bearer` 形态与配置的 token 值替换为
  `<redacted>`。HTTP 响应体不会写入错误或审计；配置、状态、错误、审计与 `--json` 输出都不包含 token。

## 6. 原子事务与崩溃恢复

状态目录布局：

```
<state_dir>/
  state.json            # 受管插件元数据与有界回滚历史（schema 1；预发布 schema 0 已移除，不再兼容读取；未来/损坏 schema 拒绝）
  transaction.json      # 当前事务 journal（仅提交窗口存在）
  tmp/                  # 暂存下载/解包/事务输入，提交或恢复后清理
  backups/<name>/       # 回滚快照的旧 artifact/manifest 备份
  audit.jsonl           # 追加式审计记录（schema 1）
  .lock                 # 跨进程排他文件锁（gofrs/flock）
```

提交协议：

1. 在内存/暂存目录完成下载、解包、哈希/签名/信任校验、lockfile 与新配置 YAML 构造和配置校验；
   任何失败发生在事务前，不触碰目标文件。
2. 事务将每个目标文件的旧内容与新内容写入 `tmp/` 暂存并 `fsync`，写 `transaction.json`
   （`state: prepared`，列出每个目标的绝对路径、模式、旧文件/新文件备份名），再逐个以
   “同目录临时文件 + `fsync` + rename” 替换/删除目标。
3. 所有目标完成后将 journal 原子写为 `committed` 并清理暂存；中途任何错误立即按 journal
   备份逆序恢复旧文件并删除 journal。
4. 进程在提交窗口崩溃时，下一次操作（任意 `remilia plugin` 命令、`--check` 或正常启动）会读取 journal：
   `prepared` 一律**确定性回滚**到事务前完整状态；`committed` 只清理暂存与 journal。
   无 journal 时清理 `tmp/` 遗留目录。启动恢复若回滚了配置文件会重新加载配置后再继续。
5. 所有变更命令持有 `<state_dir>/.lock` 排他锁，并发安装/更新同一插件被串行化；后到的同版本安装返回
   `up-to-date`。验证/列表等操作在状态目录存在时也在锁内读取一致状态；`Inspect`（doctor/`--check` 的只读
   健康投影）不获取锁、不恢复事务、不写状态。

回滚历史最多保留 3 个快照，裁剪/弹出快照时删除不再引用的备份文件与目录引用；重复安装/更新/回滚不会无界
增长 `plugin.lock` 条目、配置条目或备份文件。

## 7. 审计与 SBOM

`<state_dir>/audit.jsonl` 每行一个确定性 JSON（schema 1）：

```json
{"schema":1,"at":"2026-12-19T00:00:00Z","operation":"install","plugin":"weather","version":"1.0.0","source":"wasm","registry":"local","key_id":"deploy-2026","result":"ok","artifact_sha256":"…","manifest_sha256":"…"}
```

- `operation`：`install`/`update`/`rollback`/`remove`/`verify`；`result`：`ok`/`noop`/`error`；
- `error` 字段经过脱敏；`rollback` 记录 `restored_version`；`verify` 按插件逐条记录成功/失败。
- 审计写入失败会使变更/verify 返回错误；失败操作也会尽力记录 error 行（不会覆盖原始错误）。

`--sbom` 输出 `{"schema":1,"components":[...]}`，组件类型为 `wasm-plugin`，包含已安装/待安装组件名、版本、
来源、注册表、路径、key id、签名、manifest/artifact 哈希与校验状态；字段经过 `internal/jsonx` 确定性编码。

## 8. `--check` 与 `doctor` 集成

- 正常启动与 `remilia --check` 在注册外部插件前：
  1. 对启用了包管理器/外部插件的配置先执行挂起事务恢复（必要时重新加载配置）；
  2. 运行只读安装健康检查：受管插件的配置/版本/路径/lockfile/制品哈希/manifest 副本/签名；
     手工 `external_plugins` 条目的文件可读性与（配置了 `plugins.trust` 时）lockfile/签名；挂起事务或状态损坏。
     任何失败都会让 `--check`/启动在加载/编译外部插件前失败，并提示运行 `remilia plugin verify`。
  3. 后续仍走现有 `cfg.RegisterExternalPlugins` → `Registry.Verify` / `wasm.Factory` 加载校验。
- `remilia doctor` 新增 `plugin-installations` 检查：只读报告每个外部插件安装健康
  （`ok`/`manual`/`fail`）与挂起事务，**不恢复事务、不写状态、不实例化或执行 guest 代码**；
  无外部插件且未启用包管理器时 skip。JSON 报告通过现有脱敏规则输出。
- 安装后的插件仍必须通过 `Registry.Verify` 才能加载；`plugin-sign`、`pluginlint` 与手工
  `external_plugins`/`plugin.lock` 流程保持兼容（`list` 把未受管条目显示为 `unmanaged`）。

## 9. 限制与后续

- 注册表索引是单文件、有大小上限的 schema 1；不提供分页协议、搜索服务或托管市场。
- 认证仅支持 Bearer token 环境变量与自定义 CA；不读取系统 keychain、不实现 OAuth/mTLS 客户端证书。
- 只支持已签名的 `wasm` 外部插件；`builtin`/`native` 仍走构建期信任与 `pluginlint`；`process` 未实现。所有来源 manifest 的 `api_version` 必须严格为 `v2`（#652）；外部 WASM 插件 `state_schema_version` 必须为 `0`/省略（>0 在材料化与配置校验显式拒绝，#676）；包管理状态 schema 1（预发布 schema 0 已移除，不再兼容读取）与 legacy 记录 `state_schema_version` 回滚保护见 [v2 兼容性矩阵](../v2/compatibility.md) 与 [预发布兼容性策略](../v2/pre-release-compatibility.md)。
- 回滚历史仅保留最近 3 个快照；更早状态需通过注册表重新安装或从备份恢复。
- SBOM 是精简的确定性组件清单（schema 1），不是完整 SPDX/CycloneDX 文档。
- 包管理器安装只维护 `external_plugins` 条目，不自动创建 `plugins.<name>` 配置段；插件配置仍由
  现有 `ConfigSchema` 校验。
