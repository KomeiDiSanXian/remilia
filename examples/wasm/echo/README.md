# echo — Remilia v2 WASM 插件

由 `remilia plugin new` 生成的官方 WASM 插件骨架（#425）。项目只依赖 Remilia Go guest SDK，
使用纯 Go 工具链即可生成真实 `.wasm` 模块，无需 TinyGo/Rust/wat2wasm，也不访问网络。

## 目录结构

| 文件 | 说明 |
|---|---|
| `manifest.json` | 插件 Manifest（v2 / wasm / sandbox / capabilities: config, state） |
| `config.schema.json` | plugins.echo 的 ConfigSchema（enum/pattern/min/max/secret/file_path/required_if 示例） |
| `config.yaml` | 本地 dev/test 使用的插件配置 |
| `plugin.go` | guest 程序声明（SDK HostCalls + Effects）；修改后 dev 自动重建热重载 |
| `main.go` | 构建器：`go run . -out plugin.wasm` |
| `plugin_test.go` | 项目单元测试（模块声明与确定性 WASM 输出） |
| `fixtures/*.json` | 契约测试 fixture（效果、宿主调用、能力拒绝、状态变更） |
| `plugin.yaml` | 项目元数据（构建命令、fixture 目录） |
| `remilia.yaml` | 分发版宿主配置模板（含 external_plugins 与 plugins.echo） |

## 快速开始

```bash
# 1. 构建真实 WASM 模块（离线、纯 Go）
go run . -out plugin.wasm
go test ./...

# 2. 运行 fixture 契约测试（真实 wasm 沙箱 + 确定性 harness）
remilia plugin test --dir .
remilia plugin test --dir . --json

# 3. 本地热重载开发（重建/配置变化自动生效；mock 平台；无真实网络）
remilia plugin dev --dir .
# 可选：处理一条事件后退出
remilia plugin dev --dir . --event '{"kind":"group_message","text":"ping"}'

# 4. 查看 manifest/配置 schema/fixtures 摘要
remilia plugin inspect --dir .
```

## ConfigSchema 示例

- `greeting` (string): 回复前缀（1..64 字符）
- `mode` (string): 运行模式
- `max_reply_chars` (int): 单条回复最大字符数
- `state_namespace` (string): 本地状态 namespace
- `tags` (string_list): 示例字符串列表（0..8 项）
- `fallback_chat` (string): mode=fallback 时必填的备用会话 ID
- `api_token` (secret): 可选敏感 token（错误/日志中脱敏）
- `data_file` (file_path): 可选数据文件路径

无效配置会被 `remilia --check`、`plugin dev` 与 `plugin test` 拒绝并给出字段路径；
`secret` 字段值不会出现在校验错误或日志中。

## 确定性测试 harness

- 虚拟时钟默认从 `2026-01-01T00:00:00Z` 开始，fixture 可用 `clock.start`/`clock.advance_ms` 控制；
- 事件 ID/NativeID 使用种子化 ID 生成器；fixture 未填 `native_id` 时固定为 `msg-1`；
- 状态通过账号+插件前缀隔离（`wasm/<account>/<plugin>/<namespace>`），fixture 的 `state` 断言使用 guest 可见 namespace；
- 默认 HTTP 客户端拒绝所有出站请求（`ErrNetworkDisabled`）；不会访问真实平台/用户数据；
- fixture `expect` 可断言 `effects`、`host_calls`、`capability_denials`、`state` 与 `error_contains`，
  失败时返回非零退出码与带路径的 diff。

## 签名 / lockfile / 校验工作流

在 Remilia 仓库根目录（或已安装 `plugin-sign`/`pluginlint` 的环境）执行：

```bash
# 仅 lint（不需要签名）
go run ./tools/pluginlint <项目目录>

# 1. 生成开发签名密钥（私钥不要提交；keys/ 已在 .gitignore 中；已存在时默认拒绝覆盖，轮换需显式加 -force）
go run ./cmd/plugin-sign keygen -out keys/dev.json -id dev

# 2. 把 keys/dev.json 的 public_key 填入 remilia.yaml 的 plugins.trust.keys，
#    取消 plugins.trust 注释，并按需修改 lockfile 路径

# 3. 签名 manifest 与 .wasm，生成/更新 plugin.lock
go run ./cmd/plugin-sign sign -key keys/dev.json \
  -manifest manifest.json -artifact plugin.wasm -lockfile plugin.lock

# 4. 离线校验签名、manifest 哈希与 artifact 哈希
go run ./cmd/plugin-sign verify -key keys/dev.json \
  -manifest manifest.json -artifact plugin.wasm -lockfile plugin.lock

# 5. pluginlint 校验 manifest.json/fixture 目录与 lockfile/签名
go run ./tools/pluginlint -lockfile plugin.lock -trust-config remilia.yaml <项目目录>

# 6. 分发版配置预检（在项目目录执行，使相对路径 ./plugin.wasm / plugin.lock 生效）
remilia --config remilia.yaml --check
```

启用 `plugins.trust` 后，宿主在编译/实例化前校验签名与哈希；修改 `manifest.json`
（含 capabilities）或 `plugin.wasm` 后必须重新执行 `plugin-sign sign`。

## 加载与事件调用

分发版通过 `external_plugins` 加载本项目（见 `remilia.yaml`）；Go 嵌入示例见
`docs/06-plugins/wasm-plugin-development.md`。fixture 覆盖：

- `fixtures/ping_emits_pong.json`：配置读取、state 写入、pong 效果与最终状态断言；
- `fixtures/state_denied.json`：覆盖 capabilities 去掉 `state`，断言 typed
  `capability_denied`、宿主调用记录、无状态变更。
