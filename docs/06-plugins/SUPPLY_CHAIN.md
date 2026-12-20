# 插件供应链：lockfile、签名与信任策略

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #239）
>
> 适用对象：分发构建者、插件作者、部署运维。`builtin/native` 插件由构建过程信任；
> 本文的验签流程针对 `wasm` 外部插件（运行时见 [WASM_RUNTIME.md](WASM_RUNTIME.md)）。
> `process` 运行时未实现，`source: process` 会被 Manifest 校验拒绝。

## 1. 威胁模型

| 来源 | 信任边界 | 是否验签 |
| --- | --- | --- |
| `builtin` | 与主程序一起编译、发布 | 否，构建期信任；lockfile 只固定版本/manifest 哈希 |
| `native` | 与主程序一起编译（或由运维显式链接） | 否，构建期信任 |
| `wasm` | 外部制品，加载后拥有 bot 凭据 | 是，必须命中 lockfile；`require_signature: true` 时必须签名 |
| `process` | 外部可执行文件，权限更高 | 未实现；`Manifest.Validate` 直接拒绝 |

没有 lockfile/签名校验时，替换一个 `.wasm` 文件就能以 bot 身份执行任意操作。
本机制的目标是：**部署目录里的外部代码必须与签名过的 lockfile 完全一致**。

## 2. lockfile

仓库根目录的 `plugin.lock` 是部署的一部分，必须提交到版本库：

```json
{
  "schema": 1,
  "entries": [
    {
      "name": "about",
      "version": "2.0.0",
      "source": "builtin",
      "manifest_sha256": "75708d82640f1ffbcef6b0d38bfa26ac0936393e90c65ff1f1d02433146dc42e"
    },
    {
      "name": "weather",
      "version": "1.0.0",
      "source": "wasm",
      "manifest_sha256": "…64 位小写 hex…",
      "artifact_sha256": "…64 位小写 hex…",
      "key_id": "deploy-2026",
      "signature": "base64(ed25519 signature)"
    }
  ]
}
```

字段说明：

- `name/version/source`：与 `plugin.Manifest` 一致；任何一项变化都是漂移。
- `manifest_sha256`：`plugin.Manifest` 经 `internal/jsonx` 确定性编码后的 SHA-256。
  因此 JSON 的缩进/字段顺序不影响结果，但字段值变化一定会改变哈希。
- #424 起 `Capabilities` 也是 `plugin.Manifest` 字段：增加/移除能力会改变
  `manifest_sha256`；外部插件能力变更必须用 `cmd/plugin-sign` 重新签名并更新
  lockfile。空的 `Capabilities` 通过 `omitempty` 省略，不改变既有 manifest 哈希。
- `artifact_sha256`：`.wasm`/进程可执行文件的 SHA-256；`builtin/native` 为空。
- `key_id`/`signature`：外部插件必填；`builtin/native` 留空（不签名）。

`internal/jsonx` 使用 Go 1.27 的 `encoding/json/v2` 确定性编码，map 键自动排序；
签名端与验签端必须使用同一种 manifest 表示（见 `trust.HashManifest`）。

## 3. 签名流程

### 3.1 生成密钥

```powershell
go run ./cmd/plugin-sign keygen -out keys/deploy-2026.json -id deploy-2026
```

输出 JSON（权限 `0600`）包含：

```json
{
  "schema": 1,
  "key_id": "deploy-2026",
  "algorithm": "ed25519",
  "private_key": "base64(64 bytes)",
  "public_key": "base64(32 bytes)"
}
```

- 私钥只放在发布机/CI secret 中，**不要提交**。
- 公钥可以提交到部署配置；`plugin-sign verify` 也接受裸 base64 公钥文件。
- 未指定 `-id` 时，key id 由公钥 SHA-256 前 8 字节派生（`ed25519-<hex>`）。
- **默认拒绝覆盖已存在的文件**：`keygen -out <existing>` 会失败并提示使用 `-force`，原文件字节/权限保持不变；确需轮换同一路径时显式传入 `-force`（`-force` 失败时原密钥仍可用）。
- 密钥文件通过同目录临时文件（`0600`）+ `fsync` 后原子发布；无 `-force` 时以排他发布保证并发调用至多一个成功，`-force` 原子替换后新文件权限仍为 `0600`（Unix；Windows 无 POSIX 权限位）。符号链接路径默认被拒绝；`-force` 替换链接本身而不会写入链接目标。
- `-force` 会生成全新密钥并覆盖原路径，签名/信任配置需同步更新公钥；已发布密钥不要在没有备份的情况下覆盖。

### 3.2 为外部插件签名

```powershell
go run ./cmd/plugin-sign sign `
  -key keys/deploy-2026.json `
  -manifest dist/weather/manifest.json `
  -artifact dist/weather/plugin.wasm `
  -lockfile plugin.lock
```

行为：

- 解析并校验 `plugin.Manifest`（`source` 必须是 `wasm`/`process`）；
- 计算 manifest 与 artifact 的 SHA-256；
- 用 ed25519 对 domain 分隔的 payload 签名：

  ```json
  {"domain":"remilia.plugin.signature.v1","name":"weather","version":"1.0.0",
   "source":"wasm","manifest_sha256":"…","artifact_sha256":"…"}
  ```

- 新增或覆盖 `plugin.lock` 中同名条目，其余条目保持不变；
- 输出确定性缩进 JSON，条目按插件名排序，便于 code review。

`builtin/native` 条目可以省略 `-artifact`，但**不签名**：它们由构建过程信任。
`pluginlint -write-lock` 负责生成这些条目。

### 3.3 手动校验

```powershell
go run ./cmd/plugin-sign verify `
  -lockfile plugin.lock `
  -key keys/deploy-2026.json `
  -manifest dist/weather/manifest.json `
  -artifact dist/weather/plugin.wasm
```

`verify` 会检查：

1. lockfile 中存在该插件；
2. manifest 的 name/version/source/hash 与 lockfile 一致；
3. artifact 文件哈希与 lockfile 一致；
4. 签名可以用指定公钥验证，key 未被 `-revoked` 撤销。

`-key` 可重复，`-revoked` 接受逗号分隔或重复参数，方便轮换期同时校验新旧 key。

## 4. 配置

```yaml
plugins:
  trust:                     # 保留键，不是插件名
    keys:
      - id: deploy-2026
        public_key: "base64(ed25519 public key)"
    revoked: ["deploy-2025"]
    lockfile: plugin.lock    # 相对进程工作目录
    require_signature: true
```

加载路径：

1. `internal/app.ParseConfig` 在从 `plugins` 映射中提取 `plugins.trust` 前会先解析配置中的
   `secret:` 引用（`public_key` 可用 `secret:file/...` 引用，解析失败仅报告配置路径）；
   随后对字段做严格解码（未知字段立即报错），`trust` 不会再被当成插件配置。
2. 启动/`--check` 调用 `Config.PluginTrustPolicy()`：解析公钥、加载 lockfile、
   构造 `trust.Policy`。
3. `cmd/remilia` 调用 `Registry.SetTrustPolicy(policy)`。

校验规则：

- `keys[].id` 必填且唯一；`public_key` 必须是 32 字节 ed25519 公钥；
- `revoked` 中的 id 不能为空或重复；
- 配置了 `keys`/`revoked` 时必须提供 `lockfile`；
- `require_signature: true` 时至少需要一个可信 key；
- 未配置 `plugins.trust` 时行为与旧版本一致，但外部插件的显式
  `Registry.Verify` 会失败（fail-closed）。

## 5. 运行期执行点

```go
policy, err := cfg.PluginTrustPolicy() // 加载 lockfile + 公钥
registry.SetTrustPolicy(policy)

// 注册阶段：wasm 有策略时校验 manifest/version/source 与签名；
// 此时还没有 artifact 字节，所以只校验 lockfile 中的 artifact 哈希被签名覆盖。
err = registry.Register(factory)

// 加载外部代码前（plugin/wasm 已内置该调用）：
err = registry.Verify(desc, artifactBytes)
if err != nil {
    return fmt.Errorf("external plugin rejected: %w", err)
}
// 只有 Verify 返回 nil 才能实例化/执行 wasm。
```

- `builtin/native`：`Register`/`Verify` 直接放行（构建期信任）。
- `wasm`：
  - 未配置策略：`Verify` 返回 `trust.ErrNoPolicy`（fail-closed）；
  - lockfile 缺条目、版本/来源漂移、manifest/artifact 哈希不符：拒绝；
  - `require_signature: true` 且无签名：`trust.ErrUnsigned`；
  - 未知 key：`trust.ErrUnknownKey`；
  - 已撤销 key：`trust.ErrRevoked`；
  - 签名错误：`signature verification failed`。

所有错误都带插件名与具体字段，便于部署时定位到 “lockfile 太旧” 还是 “制品被替换”。

## 6. 密钥轮换与撤销

推荐流程：

1. **新增**新 key 到 `plugins.trust.keys`（旧 key 暂时保留）；
2. 用新 key 重新执行 `plugin-sign sign`，更新 `plugin.lock`；
3. 部署新配置 + 新 lockfile 并滚动重启；确认日志无验签失败
   （信任策略只在启动/`--check` 时装载，运行期热加载不更新策略）；
4. 把旧 key 加入 `revoked`（撤销优先于 `keys`，旧签名立即失效）；
5. 确认不再有旧签名后，从 `keys` 删除旧公钥。

注意：

- 撤销列表**优先于**信任列表：即使旧 key 仍在 `keys` 中，`revoked` 也让它失效；
- 轮换期间 `Registry.Verify` 只接受新 lockfile 中的新签名；

  > 验收要求“rotated key still verifies the lockfile”：新 key 在 `keys` 中、
  > 新签名在 lockfile 中即可通过；旧条目会因为 `revoked` 被拒绝。
- 私钥泄露：立即把 key id 加入 `revoked`，重新生成 key、重签全部外部插件、
  重新部署；不要仅删除 `keys` 中的公钥（历史 lockfile 仍可能被误用）。

## 7. CI 校验

`.github/workflows/ci.yml` 的 Plugin lint 步骤：

```bash
go run ./tools/pluginlint -lockfile plugin.lock ./builtin/... ./plugin
```

`pluginlint` 会：

- 静态提取 `plugin.Manifest` 字面量（支持同包字符串常量）；
- #425 起同时扫描项目目录中的 `manifest.json`（仅当包含 `api_version` 字段时视为插件 Manifest，
  普通 `manifest.json` 被忽略），对外部 WASM 项目执行相同 Manifest 校验、lockfile 漂移与签名校验；
- 每个 builtin/native manifest 必须有 lockfile 条目，且 `version/source/
  manifest_sha256` 一致；
- lockfile 中已删除插件的 builtin/native 条目视为 stale；
- 外部插件必须有带 `key_id/signature` 的 lockfile 条目（未签名直接失败）；
- 提供 `-trust-config config.v2.yaml` 时，用可信 key/revoked 列表验证所有签名。

生成/刷新 builtin 条目（外部条目不会被删除，也不会被凭空签名）：

```bash
go run ./tools/pluginlint -lockfile plugin.lock -write-lock ./builtin/... ./plugin
```

`pluginlint` 的 AST 提取结果有回归测试（`tools/pluginlint/lockfile_test.go`）
与 `builtin/all` 的真实 factory 对比，保证 `plugin.lock` 中的哈希就是运行期哈希。

## 8. 常见失败信息

| 信息 | 含义 | 处理 |
| --- | --- | --- |
| `lockfile drift: manifest version X, lockfile Y` | manifest 改了但 lockfile 没更新 | 内置插件重跑 `-write-lock`；外部插件重新 `sign` |
| `manifest hash mismatch` | manifest 内容与 lockfile 不一致 | 同上；确认不是被篡改 |
| `artifact hash mismatch` | 制品被替换或版本不对 | 重新构建/重新签名，不要跳过校验 |
| `unsigned external plugin` | 外部插件没有签名 | `plugin-sign sign` |
| `unknown signing key` | 部署配置缺少对应公钥 | 把签名者公钥加入 `plugins.trust.keys` |
| `signing key is revoked` | key 已撤销 | 用新 key 重签，或恢复 key（不推荐） |
| `trust policy is not configured` | 调用 `Registry.Verify` 但未配置策略 | 配置 `plugins.trust` 并加载 lockfile，或不要用 Verify 加载外部插件 |

## 9. 边界与后续

- `wasm` 运行时由 `plugin/wasm` 实现；`Registry.Verify` 在编译/实例化 guest 之前执行。
- `process` 运行时未实现；声明 `source: process` 的插件会在 Manifest 校验阶段失败（`process runtime not implemented (use wasm)`）。
- `builtin/native` 不签名；它们由构建与发布流水线保证完整性。
- 未知 manifest 字段当前由 `internal/jsonx` 忽略（与 v2 的 schema 只增不改一致）；
  manifest schema 扩展时 `pluginlint` 会因 “unknown field” 明确报错，提醒更新工具。
- lockfile 路径按进程工作目录解析；部署时请从仓库根目录或显式绝对路径启动。

## 10. 相关：包管理器与注册表 CLI

#427 在此 lockfile/签名/信任模型之上提供 `remilia plugin install|update|rollback|remove|list|outdated|verify|recover`：
从本地目录或 HTTPS 注册表索引解析版本、校验签名与校验和、原子暂存/激活、保留最近 3 个回滚快照、
写入 `state_dir/audit.jsonl`，并在 `--check`/`doctor` 中报告安装漂移。
索引格式（schema 1）、配置 `plugins.registry`、频道/约束/降级策略、事务恢复与安全边界见
[插件包管理器与注册表 CLI](PACKAGE_MANAGER.md)。手工 `external_plugins` + `plugin-sign` + `pluginlint`
工作流保持可用；包管理器写出的 lockfile 条目就是本文定义的签名条目。
