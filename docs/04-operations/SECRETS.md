# 密钥引用、Provider 抽象与静态数据信封加密（#429）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

v2 支持在配置中使用统一密钥引用 `secret:<provider>/<name>[@<version>]`，通过可插拔
`secret.Provider` 接口解析；内置 `env` 与 `file` provider，并提供 Vault KV v2 兼容的
外部 HTTP provider 实现。解析后的密钥值会从日志、错误链、admin API、doctor JSON、
审计记录与调试输出中统一脱敏。可选的信封加密（AES-256-GCM + key id）可保护账号状态、
admin 审计记录与备份记录。**未配置密钥引用或 `secrets.encryption.enabled: false` 时行为与
旧版本完全一致。**

## 1. 配置

```yaml
secrets:
  timeout: 5s                    # 单次 provider 解析/健康检查超时（默认 5s，最大 30s）
  providers:
    file:
      dir: data/secrets          # file provider 根目录；引用名为该目录下相对路径
      max_bytes: 1048576         # 单文件上限（默认 1MiB，最大 16MiB）
    vault:
      url: "https://vault.example.com/v1/secret/data"  # https 或回环 http；禁止内嵌凭据
      token: "${VAULT_TOKEN}"    # X-Vault-Token；不写入日志/错误/审计
      health_path: /v1/sys/health?standbyok=true
  encryption:
    enabled: false               # 默认关闭
    active_key_id: "2026-12"     # 新写入使用的 key id；只有一把 key 时可省略
    keys:
      - id: "2026-12"
        key: "base64-or-hex-key"   # 16/24/32 字节；支持 hex:/base64:/raw: 前缀与 secret 引用
    encrypt_state: true          # 默认 true
    encrypt_audit: true          # 默认 true
    encrypt_backups: true        # 默认 true
    allow_legacy_plaintext: true # 默认 true：可读历史明文，新写入始终加密
```

`secret` 引用可出现在任意字符串字段（账号凭据、egress/connector 密钥、插件配置、
`plugins.trust.keys[].public_key`、`plugins.updater.api_token`、`secrets.encryption.keys[].key` 等）。
`${VAR}` / `$VAR` 环境变量展开在 YAML 解析后仅作用于标量节点（缺失变量展开为空，保持旧
语义；未加引号的普通标量仍按原 YAML 类型解析）。环境变量值中的 `#`、`: `、引号、反斜杠、
换行等按字面标量字符串保留，不会截断标量或注入新键；`secret:` 引用在其后解析。
`secrets.providers` 内部不支持 `secret:` 引用（避免递归解析）。

### 引用语法

```text
secret:<provider>/<name>[@<version>]
```

- `provider`：`[a-z][a-z0-9_-]{0,31}`，内置 `env`、`file`、`vault`，或通过
  `secret.NewResolver(..., secret.ResolverOptions{Providers: ...})` 注入的外部实现。
- `name`：1..256 字节，`/` 分隔的 `[A-Za-z0-9._-]` 段；禁止空段、`.`、`..`、控制字符。
- `version`：可选 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`，用于轮换重叠。
- 引用/名称/版本解析失败、provider 未知、密钥缺失/过期/拒绝/超时都会使 `--check`、
  启动或热加载失败；错误只包含配置路径与 provider/name/version 分类，**绝不包含密钥值**。

### 内置 provider

| provider | 解析规则 | 过期/版本 |
|---|---|---|
| `env` | 读取同名环境变量 | `NAME@v2` 读取 `NAME_V2`（版本转大写，非字母数字转 `_`）；可选 `NAME_EXPIRES_AT`（RFC3339） |
| `file` | 读取 `<dir>/<name>` | `name@v2` 读取 `<dir>/name@v2`；末尾 CR/LF 去除；可选同名 `.expires`（RFC3339） |
| `vault` | `GET <url>/<name>[?version=<version>]`，请求头 `X-Vault-Token` | 响应支持 `{"value":"..."}` 或 Vault KV v2 `data.data.value` / `data.metadata.version` / `expiration_time`；默认客户端拒绝跨源（scheme/host/有效端口变化）与 HTTPS→HTTP 降级重定向，仅允许同源 HTTPS 或回环 HTTP；拒绝前清除请求头，错误只返回固定 `redirect rejected` 分类且不含 token 或 Location；注入的 `HTTPClient` 保留调用方自身重定向策略 |

### 外部 Provider 契约

```go
type Provider interface {
    Name() string
    Resolve(ctx context.Context, req secret.Request) (secret.Value, error)
    Check(ctx context.Context) error
}
```

契约要求（`secret/contract` 套件）：

- 只按 `name/version` 查找，不读取配置中的明文；
- 尊重 `ctx` 截止/取消；超时返回可被 `errors.Is(err, secret.ErrTimeout)` 识别的错误；
- 缺失 `ErrNotFound`、拒绝访问 `ErrDenied`、暂不可用 `ErrUnavailable`；过期由 `Value.ExpiresAt`
  或 `ErrExpired` 表达；
- 错误文本/错误链不包含密钥值、认证头或响应正文（resolver 还会用固定短语归一化错误）；
- `Check` 只读且受超时约束，不产生写副作用。

`secret.NewVaultProvider` 是外部 HTTP 实现，测试中用 `httptest` + `secret/contract.Run` 验证
与 env/file/自定义 fake provider 相同的行为契约。`remilia doctor --online` 对 `vault`
执行 `health_path`（或根路径）健康检查与密钥解析；离线模式跳过外部网络。

### 内置 provider 示例

```yaml
accounts:
  - tenant: default
    platform: telegram
    account: "123456"
    telegram:
      token: secret:file/telegram/token@2026-12
      mode: polling
egress:
  enabled: true
  subscriptions:
    - name: audit
      url: "https://audit.example.com/remilia/events"
      secret: secret:file/egress/key@v2
      secret_previous: secret:file/egress/key@v1
      # 也可继续使用 ${EGRESS_AUDIT_SECRET} / secret:env/EGRESS_AUDIT_SECRET
```

## 2. 解析错误与脱敏

- 解析后的值记录在配置级 `SecretValues()` 中，并同时记录小写变体用于脱敏验证错误里被
  归一化的值；`secret.Registry` 不支持包级全局状态，每个节点/配置独立持有。
- 日志：`remilia` 的 slog handler 与标准库 log writer 在格式化前/写出前按 Registry 脱敏；
  控制台、日志文件与 `logbuf` 环形缓冲均覆盖。账号级 `/logs` 使用按账号隔离的有界视图，
  写入账号视图前再次脱敏；未归属该账号的进程全局日志不会出现在账号视图（#563）。
- admin API：`control.Config.Secrets`/`SecretValues` 参与响应中间件、审计脱敏、
  config.write 差异与插件扩展输出；`/api/v1/logs` 查询结果同样二次脱敏。
- doctor：投影的配置密钥值、插件配置凭据、连接器凭据与 `SecretValues()` 进入报告 redactor；
  JSON/文本报告均不输出密钥值。
- 错误链：配置解析/校验错误用敏感值（含小写变体）脱敏；provider 错误只保留类型化分类；
  加密错误不包含明文或密钥材料。
- 审计记录：写入 `FileAuditLog`/外部 `AuditStore` 前脱敏；审计文件加密时落盘内容是密文行。

## 3. 轮换与热加载

- **版本化引用**：`secret` 与 `secret_previous`（egress/webhook connector）可分别指向
  `@v1`/`@v2`；`plugins.trust.keys` 可在重叠窗口同时保留新旧公钥；`plugins.updater.api_token`
  可引用版本化密钥；加密 `keys` 可同时保留旧 key id + active key id。
- **热加载**：`secrets` 引用的值在配置变更时重新解析。`egress.subscriptions[].secret` /
  `secret_previous` 的变更由 `egress.Dispatcher.UpdateSecrets` 原子替换 HTTP sink 密钥，
  保留队列/worker 与在途投递，不丢事件、无需重启；`/healthz` 的 `config_reload` 不将该
  变更列入 `restart_required`。
- **需要重启的路径**：`restart_required` 保留变化段列表，并新增 `restart_diagnostics`
  说明原因（例如 `accounts: ... restart required (runtime transports are not hot-reloaded)`、
  `plugins: ...`、`secrets: provider or encryption configuration changed`、`egress: ... only
  subscription secrets hot-reload`）。账号 transport/connector 密钥、admin token、provider/
  加密配置、trust/updater 密钥与状态/审计配置变更均报告需要重启；被拒绝的配置保持旧配置。

## 4. 可选信封加密

### 4.1 设计

- 算法：AES-256-GCM 认证加密；主密钥经 HMAC-SHA256 KDF 按 `key_id` 与 `scope`（账号 key、
  `audit`、`backup:<account>`）派生，跨账号/跨作用域密文不可互解。
- 密文头：`REMILIA-SEAL-V1\n` + 头长度 + JSON 头（版本、key id、scope、密钥指纹、nonce）+ 密文；
  整个前缀作为 AAD 认证。密钥指纹用于区分同 id 错误密钥（`ErrWrongKey`）与密文损坏
  （`ErrCorrupt`）；未知 key id 返回 `ErrUnknownKey`；scope 不匹配返回 `ErrScopeMismatch`。
- `secret/envelope.Keyring` 持有 active key 与轮换期间保留的旧 key：新写入使用 active key，
  旧密文用保留的旧 key 解密。`DecodeKey` 支持 16/24/32 字节密钥与大小写不敏感的显式前缀
  `hex:`、`base64:`、`raw:`；无前缀时按确定性顺序解析：合法 hex → 合法 base64（标准/Raw/URL）
  → 长度 16/24/32 的原文。因此 32 位 hex 按 16 字节 hex 解析，32 位 base64 字母表文本按
  24 字节 base64 解析（字面 32 字节原文需写 `raw:`；纯 hex 文本按 base64 解析需写 `base64:`）。
  非法格式/长度返回带 `ErrInvalidKey` 的错误且不含密钥文本；配置校验、`--check`、启动与
  doctor 会提前拒绝非法密钥。
- **兼容策略**：`allow_legacy_plaintext` 默认 `true`，未加密历史记录按原明文读取；新写入始终
  加密。设为 `false` 后读取历史明文返回类型化 `envelope.ErrPlaintext`。关闭 `encryption.enabled`
  时完全不包装、不改变旧行为。

### 4.2 集成面

| 数据面 | 配置 | 行为/API |
|---|---|---|
| 账号状态 | `state.backend` file/sqlite/redis/memory + `encrypt_state` | `app.BuildState`/`OpenStateStore`/`WrapStateEncryption` 在 `secrets.encryption.enabled` 时包装 `state/encrypted.Store`，保留 `Store`/`TTLCAS`/`CondDelete` 语义并按账号 key 绑定 scope；备份/恢复/迁移与 `remilia-replay -state-dir` 复用同一包装，插件/回放只看到明文，keyring 不可用明确失败；`remilia state reencrypt` 离线轮换 namespace/审计/备份 |
| 插件作用域状态（node/cluster，#677） | 继承 `state.backend` + `encrypt_state`，位置：file `<state.dir>/plugin-scope`、sqlite `<state.dir>/plugin-scope.db`、Redis 前缀 `plugin-state:` | `app.OpenPluginStateStores`/`OpenPluginScopeStore` 在 `encrypt_state` 启用时以独立 scope `plugin-state` 包装 `state/encrypted.Store`；`@node/<node-id>/...`（`node.id` 经 #700 规范校验并字面无损映射，省略时为保留 `_auto-<主机名hex>` 且显式配置不可占用）与 `@cluster/...` 记录可被 `remilia state migrate`（同源/目标后端与加密选项、预检+原子替换+校验）、`remilia state reencrypt`（扫描/迁移/验证 Scope `plugin-state`，报告 `plugin_scope`）、`remilia backup create --include-plugin-scope` / `restore`（独立 `plugin-scope` 组件，备份加密 scope `backup:plugin-state`）覆盖；doctor/storage inspect 报告 old-key/plaintext/incompatible/leftover |
| admin 审计 | `admin.audit_path` + `encrypt_audit` | 启动时用 `control.OpenEncryptedFileAuditLog(path, keyring, "audit")` 逐行加密；历史明文行仍可查询；`control.MigrateFileAuditLog` 可将历史明文/旧 key 行原子迁移到 active key（重复执行幂等，active 行字节不变）；`MigrateFileAuditLogWithOptions` 支持 dry-run 统计，`VerifyMigratedFileAuditLog` 用 active-only keyring 验证。加密行按 JSON 顶层结构（`remilia_encrypted` 整数 schema + `sealed`）识别，不因明文字段含同名子串误判；明文审计文件中的伪加密/损坏行按损坏行跳过并记录日志，加密审计模式下 authentic 密文包装的解密/密钥错误保持类型化错误（#564） |
| 备份记录 | `encrypt_backups` | 生产备份/恢复统一走 `backup` 包的 `.rbk` 归档（`backup.EncodeStateRecords`/`backup.ReencryptFile`），按 `backup:<account>` scope 记录级加密，跨账号 scope 恢复失败；未加密 `schema=0` 备份按 legacy 策略读取。`secret/backup` 旧 JSONL 记录格式仅保留给 `cmd/remilia/state_reencrypt.go --backup` 的旧备份重加密/迁移路径（无生产备份创建入口）；已移除 dead `app.CreateStateBackup/RestoreStateBackup` 与 `secret/backup.Snapshot/Restore`（#653） |
| 插件状态 | 继承 `pctx.State`（账号状态已包装） | 插件无需改动；UUID/状态读写语义保持不变 |
| 媒体缓存 | `media.encryption` / `media.encrypt_key`（#583/#679/#907） | 独立 keyring 与 `RMEDIAC2` 新格式；`encrypt_key`/`RMEDIAC1` 仅作预发布缓存显式迁移输入，由 `remilia media rekey` 迁移旧 key/明文对象并移除 `encrypt_key`；密钥材料 `DecodeKey` 与 `envelope.DecodeKey` 一致（`hex:`/`base64:`/`raw:` 前缀，无前缀按 hex→base64→raw 解析）；doctor/metrics 报告 `old_key_objects`，详见 [MEDIA_CACHE.md](MEDIA_CACHE.md) 第 7 节与 [预发布兼容性策略](../v2/pre-release-compatibility.md) |

`state/encrypted` 语义：

- `Get/Put/CAS/Delete/DeleteIf/List` 与后端契约一致：CAS/DeleteIf 先解密比较明文，再用原始
  密文字节调用底层原子 CAS/DeleteIf，保留 TTL；
- `MigrateNamespace(ctx, ns)` 将历史明文与旧 key 密文重加密为 active key，重复执行幂等
  （已 active 且可解密的记录跳过）；并发写入用 CAS 检测并有限重试，不覆盖新值；损坏密文
  返回类型化错误且不影响其他 key；
- 类型化错误：`envelope.ErrUnknownKey`、`ErrWrongKey`、`ErrCorrupt`、`ErrScopeMismatch`、
  `ErrPlaintext`、`ErrNoKey`、`ErrInvalidKey`；`envelope.IsSealed`/`HeaderKeyID` 可检查密文头。

### 4.3 密钥轮换流程（`remilia state reencrypt`）

离线轮换 CLI 已内置（#552），无需再编写 Go wrapper：

```bash
# 1) 配置 keys 同时包含旧 key k1 与新 key k2，active_key_id: k2（加密配置变更需重启）
# 2) 预演：只读取/统计，不写 state/audit/backup；可先检查将迁移的数量
remilia state reencrypt --config config.v2.yaml --dry-run --json --offline

# 3) 在停机的维护窗口实际迁移（可选同时重加密备份记录文件与 .rbk 归档）
remilia state reencrypt --config config.v2.yaml --offline \
  --backup data/backup/state-records.jsonl \
  --backup data/backup/remilia-backup.rbk \
  --audit-path data/admin-audit.jsonl

# 4) 再次运行确认幂等（migrated=0，already_active 覆盖全部记录）
remilia state reencrypt --config config.v2.yaml --offline --json

# 5) 从 keys 移除 k1，仅保留 k2 并重启；可用 doctor/正常读取验证
remilia doctor --config config.v2.yaml --offline
```

| flag | 默认 | 说明 |
|---|---|---|
| `--config` | `config.v2.yaml` | v2 配置；使用现有 `secrets.encryption.keys` / `active_key_id` / `encrypt_*` 策略 |
| `--account` | 全部账号 | 仅迁移指定 `tenant/platform/account` |
| `--dry-run` | false | 扫描并输出将迁移数量；不写 state/审计/备份，不创建缺失目录，不追加审计事件 |
| `--json` | false | 输出稳定 JSON 报告（每账号/namespace 与 `plugin_scope` 的 `scanned`/`migrated`/`already_active`/`legacy_plaintext`/`would_migrate`/`failed`/`verified` 以及 audit/backup 统计） |
| `--offline` / `--lease-protected` | auto | 一致性保护模式（见 BACKUP.md 第 1 节）：`--lease-protected` 持有并续约账号租约，活跃 owner 持有时拒绝；`--offline` 为操作者确认停机并探测活跃租约（`memory` 租约无法跨进程探测）；两者互斥 |
| `--backup <path>` | 空（可重复） | 额外重加密备份文件：自动识别 `secret/backup` JSONL 记录文件与 `remilia.backup` `.rbk` 归档 |
| `--backup-scope` | 自动推断 | 无密文头可推断作用域的历史明文 `secret/backup` 记录所用 fallback scope（通常从记录 namespace 或加密行头部推断） |
| `--audit-path` | `admin.audit_path` 或 `data/admin-audit.jsonl` | 迁移后的审计写入路径；启用 `encrypt_audit` 时逐行信封加密 |

执行语义：

- **状态**：通过 `app.BuildState` 正常打开账号加密包装（`*encrypted.Store`），经 `state.Exporter`
  枚举全部 namespace，对旧 key 密文与历史明文执行 `MigrateNamespace`（原地 CAS 重加密，
  保留 namespace/key/TTL/比较语义）；已使用 active key 的记录跳过且字节不变。每条 namespace
  迁移后重新枚举并验证：所有存活记录均为 active key 密文且可解密、无历史明文/旧 key 残留。
- **插件作用域状态（#677）**：独立打开 `<state.dir>/plugin-scope`、`<state.dir>/plugin-scope.db`
  或 Redis `plugin-state:` 基础存储，以 Scope `plugin-state` 包装 `*encrypted.Store`，枚举全部
  namespace（`@node/<node-id>/...`、`@cluster/...`，含 durable scheduler 作业/状态）执行同一
  `MigrateNamespace` 与 `VerifyNamespace` 流程；JSON/文本报告包含 `plugin_scope` 及逐 namespace
  计数（`scope=plugin-state`）。`--dry-run` 不写入且不创建缺失目录/文件；缺失 file/sqlite 工件
  或 `encrypt_state` 关闭时为成功 no-op（报告 skipped）；任何 namespace 记录损坏/旧 key 无法
  解密/验证失败都会使 `plugin_scope.failed>0`、`ok=false`、`verified=false` 并返回非零退出码，
  不会在未迁移时报告成功。成功并移除旧 key 后，仅保留新 key 的配置仍可读取全部已迁移
  `plugin-scope` 记录。`--account` 仅过滤账号范围，插件作用域状态仍按节点整体迁移。
- **审计日志**：`control.MigrateFileAuditLog` 流式重写历史明文行与旧 key 行，写临时文件并在
  原子替换前使用 **active-key-only keyring** 回读验证；已 active 行保持字节不变；文件不存在
  视为零条。
- **备份**：`secret/backup` JSONL 与 `.rbk` 归档按记录/组件重加密到 active key，验证通过
  active-key-only keyring 回读后再原子替换；已完全由 active key 加密的输入不重写（字节不变）。
  历史明文行按每条记录 namespace 的 `tenant/platform/account` 前缀分别封装到对应 backup
  作用域，混合账号文件逐行隔离；namespace 无法推导作用域且无显式 `--backup-scope` 或唯一密文
  作用域、或与显式 fallback 冲突时返回类型化 `ErrScopeMismatch`，不修改原文件（#921）。
- **错误与部分失败**：损坏密文、错误密钥材料、未知 key id 分别返回类型化 envelope 错误
  （`ErrCorrupt`/`ErrWrongKey`/`ErrUnknownKey` 等），命令非零退出；单条失败不会覆盖损坏记录，
  已迁移记录保持完整，可从失败点重跑恢复。错误/JSON 输出经过配置 `SecretValues()` 脱敏，
  **绝不打印密钥材料或状态/备份明文**。
- **审计与幂等**：非 dry-run 发生实际迁移或失败时向审计日志追加 `state.reencrypt` /
  `audit.reencrypt` / `backup.reencrypt` 事件（失败时 `result=failure`）；重跑无变化时不再改写
  数据文件也不追加新事件。
- **退出码**：`0` 成功且验证通过；`1` 运行/校验/租约/doctor 失败；`2` 用法错误。
- 租约丢失/续约失败会取消操作上下文并返回 typed `lease.ErrLeaseLost`；加密配置变更仍需重启
  进程生效，本命令不提供在线自动轮换 daemon 或 KMS 集成。

## 5. `remilia doctor` 行为

配置了密钥引用、provider（`providers.file.dir`、`providers.vault.url/token`）或加密时追加
`secrets` 检查；仅设置 `secrets.timeout` 不会追加，未配置时保持原有检查数量与输出：

- **离线（默认）**：不发起任何外部网络请求；校验 provider 静态配置、本地 env/file 引用
  缺失/过期、加密 key id/密钥解码与 active key 就绪；外部 provider 连通性标记为 skipped 并
  提示使用 `--online`。缺失/过期/损坏本地密钥使 `secrets` 检查 fail（退出码 1）。
- **在线（`--online`）**：先按在线配置加载路径解析所有引用（遵循 `secrets.timeout`），
  再检查外部 provider 连通性/健康路径并校验外部密钥引用的加密 key 就绪；`doctor`
  的平台凭据与媒体对象存储探测只在解析成功后发起，不会把 `secret:<provider>/...`
  引用原文发送给外部端点。provider 拒绝/超时/缺失时 `secrets` 检查失败，平台/媒体
  检查明确报告密钥解析失败且不发起探测请求（#550）。平台凭据与媒体探测的重定向策略
  只允许同源 http/https 跳转，拒绝跨源、HTTPS→HTTP 降级、userinfo、非法目标与超过
  10 跳；策略拒绝、调用方 CheckRedirect 拒绝与畸形 Location 解析失败均归一化为固定重定向
  错误，拒绝前清空请求头与请求体，错误文本不包含重定向 Location/路径/查询或凭据（#921）。
- 报告 details 包含引用路径/provider/name/version、provider 状态、加密 `active_key_id`/`key_ids`/
  `encrypt_*`/`ready`，**不包含密钥值、密钥材料或认证头**；`--json` 输出经统一 redactor 清洗。
- 存在 node/cluster 插件作用域工件（`<state.dir>/plugin-scope`、`<state.dir>/plugin-scope.db`
  或另一后端的遗留工件）或使用 Redis 后端时追加 `plugin-scope-state` 检查：报告记录数、
  namespace、`old_key_records`/`unknown_key_records`/`plaintext_records`/`incompatible_records`/
  `invalid_namespace_records`/`leftover`/`leftover_paths`；旧 key、未知 key、不兼容密文、非法
  namespace、遗留工件以及严格策略下的明文均 fail 并提示运行 `remilia state reencrypt --offline`
  或清理已迁移的旧后端工件。无插件作用域工件的既有部署不追加该检查（保持原检查数量）。
- 离线解析外部引用时保留占位字符串（不影响配置静态校验），不写入 `SecretValues`；
  `--check`/启动/热加载仍会按在线模式解析并拒绝不可用引用。

## 6. 兼容性与限制

- **Public API**：仅新增 `secret`、`secret/envelope`、`secret/backup`（旧格式迁移/重加密，保留给 state reencrypt）、`state/encrypted` 与
  `internal/app` 的 `ParseOptions`/`ParseConfigWithOptions`/`LoadConfigForDoctor` 等；既有
  `ParseConfig`/`LoadConfig` 签名与行为保持兼容。预发布配置别名 `plugins.lang`/`admin.token`
  已在 v2.0 前移除（分别改用 `plugins.i18n` / `admin.tokens`），不再输出弃用告警；数据格式边界见
  [v2 预发布兼容性策略](../v2/pre-release-compatibility.md) 与 [v2 兼容性矩阵](../v2/compatibility.md)。
- **Config Schema**：新增顶层 `secrets`（仅增不改）、`plugins.updater.api_token`；现有明文/
  `${ENV}` 配置继续有效。字符串值若以 `secret:` 开头会被视为引用（语法保留）。
- **Event/Effect Wire**：不变；密钥值不会写入事件/effect 字段或 egress envelope。
- **Plugin API**：插件收到的 `Context.Config` 中引用已解析为值，且插件配置敏感值继续由
  Host/control/doctor 脱敏；插件不需要也不应自行持久化或打印凭据。
- **State 语义**：加密包装不改变 Get/Put/CAS/Delete/List/TTL 语义；历史明文的兼容策略见上。
- **限制**：
  - 发送端只使用当前 `secret` 签名；`secret_previous` 用于接收方双密钥校验/重叠窗口
    （egress 发送端与 connector webhook 接收端分别沿用既有流程）。
  - 仅 `logging.*` 与 egress 订阅密钥（以及 #554 下声明 `Descriptor.Reload` 的插件配置内密钥字段与仅 `scheduler.jobs[]` 变化）支持热加载；其余密钥/加密路径变更需要重启并显式报告。
  - 加密配置变更与 key 轮换需要重启进程后生效；离线迁移使用 `remilia state reencrypt`（或库 API `(*encrypted.Store).MigrateNamespace` / `control.MigrateFileAuditLog` / `secret/backup.MigrateFile` / `backup.ReencryptFile`）；`MigrateNamespace` 需调用方按实际 namespace 列表执行。CLI `state reencrypt` 已覆盖账号状态与 node/cluster 插件作用域状态（`plugin-state` scope）；手写库调用者若直接使用 `(*encrypted.Store).MigrateNamespace` 需自行枚举并包含 `<state.dir>/plugin-scope` / `<state.dir>/plugin-scope.db` / Redis `plugin-state:` 的 namespace。
  - 本版本不内置 Vault/KMS 集群部署；外部 provider 通过 `secret.Provider` 或 Vault HTTP
    兼容接口接入。
