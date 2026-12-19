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
`${VAR}` / `$VAR` 环境变量展开仍在 YAML 解析前执行（缺失变量展开为空，保持旧语义）；
`secret:` 引用在其后解析。`secrets.providers` 内部不支持 `secret:` 引用（避免递归解析）。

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
| 账号状态 | `state.backend` file/sqlite/redis/memory + `encrypt_state` | `app.BuildState`/`OpenStateStore`/`WrapStateEncryption` 在 `secrets.encryption.enabled` 时包装 `state/encrypted.Store`，保留 `Store`/`TTLCAS`/`CondDelete` 语义并按账号 key 绑定 scope；备份/恢复/迁移与 `remilia-replay -state-dir` 复用同一包装，插件/回放只看到明文，keyring 不可用明确失败 |
| admin 审计 | `admin.audit_path` + `encrypt_audit` | 启动时用 `control.OpenEncryptedFileAuditLog(path, keyring, "audit")` 逐行加密；历史明文行仍可查询；`control.MigrateFileAuditLog` 可将历史明文/旧 key 行原子迁移到 active key（重复执行幂等）。加密行按 JSON 顶层结构（`remilia_encrypted` 整数 schema + `sealed`）识别，不因明文字段含同名子串误判；明文审计文件中的伪加密/损坏行按损坏行跳过并记录日志，加密审计模式下 authentic 密文包装的解密/密钥错误保持类型化错误（#564） |
| 备份记录 | `encrypt_backups` | `app.CreateStateBackup(ctx,cfg,account,namespaces)` / `RestoreStateBackup`、`secret/backup.Encode/Decode`；记录级加密，跨账号 scope 恢复失败；未加密 `schema=0` 备份按 legacy 策略读取 |
| 插件状态 | 继承 `pctx.State`（账号状态已包装） | 插件无需改动；UUID/状态读写语义保持不变 |
| 媒体缓存 | `media.encryption` / `media.encrypt_key`（#583） | 独立 keyring 与 `RMEDIAC1`/`RMEDIAC2` 格式：local/object 对象按头部 key id 解密，`remilia media rekey` 迁移旧 key/明文对象；doctor/metrics 报告 `old_key_objects`，详见 [MEDIA_CACHE.md](MEDIA_CACHE.md) 第 7 节 |

`state/encrypted` 语义：

- `Get/Put/CAS/Delete/DeleteIf/List` 与后端契约一致：CAS/DeleteIf 先解密比较明文，再用原始
  密文字节调用底层原子 CAS/DeleteIf，保留 TTL；
- `MigrateNamespace(ctx, ns)` 将历史明文与旧 key 密文重加密为 active key，重复执行幂等
  （已 active 且可解密的记录跳过）；并发写入用 CAS 检测并有限重试，不覆盖新值；损坏密文
  返回类型化错误且不影响其他 key；
- 类型化错误：`envelope.ErrUnknownKey`、`ErrWrongKey`、`ErrCorrupt`、`ErrScopeMismatch`、
  `ErrPlaintext`、`ErrNoKey`、`ErrInvalidKey`；`envelope.IsSealed`/`HeaderKeyID` 可检查密文头。

### 4.3 密钥轮换流程

1. 配置 `keys` 同时包含旧 key `k1` 与新 key `k2`，设置 `active_key_id: k2`；
2. 重启（加密配置变更需重启）后旧数据仍用 `k1` 解密、新写入使用 `k2`；
3. 状态：按 namespace 调用 `(*encrypted.Store).MigrateNamespace`（需从 `BuildState` 取得
   包装实例）；审计：`control.MigrateFileAuditLog(path, ring, "audit")`；备份：新旧备份
   在含 `k1`+`k2` 的 keyring 下均可恢复，新备份自动使用 `k2`；
4. 确认迁移完成后从 `keys` 移除 `k1`，再次重启；未迁移的旧密文将返回 `ErrUnknownKey`。

## 5. `remilia doctor` 行为

配置了密钥引用、provider（`providers.file.dir`、`providers.vault.url/token`）或加密时追加
`secrets` 检查；仅设置 `secrets.timeout` 不会追加，未配置时保持原有检查数量与输出：

- **离线（默认）**：不发起任何外部网络请求；校验 provider 静态配置、本地 env/file 引用
  缺失/过期、加密 key id/密钥解码与 active key 就绪；外部 provider 连通性标记为 skipped 并
  提示使用 `--online`。缺失/过期/损坏本地密钥使 `secrets` 检查 fail（退出码 1）。
- **在线（`--online`）**：解析所有引用并检查外部 provider 连通性/健康路径（按 `secrets.timeout`
  与单项超时限制），校验外部密钥引用的加密 key 就绪。
- 报告 details 包含引用路径/provider/name/version、provider 状态、加密 `active_key_id`/`key_ids`/
  `encrypt_*`/`ready`，**不包含密钥值、密钥材料或认证头**；`--json` 输出经统一 redactor 清洗。
- 离线解析外部引用时保留占位字符串（不影响配置静态校验），不写入 `SecretValues`；
  `--check`/启动/热加载仍会按在线模式解析并拒绝不可用引用。

## 6. 兼容性与限制

- **Public API**：仅新增 `secret`、`secret/envelope`、`secret/backup`、`state/encrypted` 与
  `internal/app` 的 `ParseOptions`/`ParseConfigWithOptions`/`LoadConfigForDoctor` 等；既有
  `ParseConfig`/`LoadConfig` 签名与行为保持兼容。
- **Config Schema**：新增顶层 `secrets`（仅增不改）、`plugins.updater.api_token`；现有明文/
  `${ENV}` 配置继续有效。字符串值若以 `secret:` 开头会被视为引用（语法保留）。
- **Event/Effect Wire**：不变；密钥值不会写入事件/effect 字段或 egress envelope。
- **Plugin API**：插件收到的 `Context.Config` 中引用已解析为值，且插件配置敏感值继续由
  Host/control/doctor 脱敏；插件不需要也不应自行持久化或打印凭据。
- **State 语义**：加密包装不改变 Get/Put/CAS/Delete/List/TTL 语义；历史明文的兼容策略见上。
- **限制**：
  - 发送端只使用当前 `secret` 签名；`secret_previous` 用于接收方双密钥校验/重叠窗口
    （egress 发送端与 connector webhook 接收端分别沿用既有流程）。
  - 仅 `logging.*` 与 egress 订阅密钥支持热加载；其余密钥/加密路径变更需要重启并显式报告。
  - 加密配置变更与 key 轮换需要重启进程后生效；`MigrateNamespace` 需调用方按实际 namespace
    列表执行。
  - 本版本不内置 Vault/KMS 集群部署；外部 provider 通过 `secret.Provider` 或 Vault HTTP
    兼容接口接入。
