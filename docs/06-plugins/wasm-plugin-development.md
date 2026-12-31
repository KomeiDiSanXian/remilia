# WASM 插件开发指南（v2）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #186、#424、#425）
> **适用版本**：ABI v1（请求/响应 `schema: 1`；#424 增补能力宿主函数与 operation；#425 增补 Go guest SDK、脚手架与本地测试 harness）
> **最后更新**：2026-12-19

本文是 v2 的 WASM 插件开发入口：ABI 细节、能力/沙箱限制、HTTP 策略、生命周期、
信任与运维配置见 [WASM 运行时](WASM_RUNTIME.md)。v1 的 TLV ABI 和 `plugin_handle`
命名不再适用。

## 0. 先确认运行时边界

- 只支持 **WASM**。`source: process` 会被 `plugin.Manifest.Validate` 直接拒绝：
  `process runtime not implemented (use wasm)`。
- Manifest 必须是 `APIVersion: "v2"`、`Source: plugin.SourceWASM`、
  `Isolation: plugin.IsolationSandbox`。
- 默认禁止 WASI 与其他导入；guest 只能导入 `remilia_host` 的基础函数
  `host_log`/`host_now` 与能力函数 `host_state`/`host_config`/`host_scheduler`/
  `host_audit`/`host_http`/`host_media`/`host_i18n`。
- **能力默认全部拒绝**：Manifest/`external_plugins[].capabilities` 未声明能力时，
  能力宿主函数返回 typed `capability_denied`，并写审计与指标；不会执行对应操作。

## 0.5 官方脚手架、Go guest SDK 与本地测试 harness（#425）

仓库内的示例项目位于 `examples/wasm/echo`（由 `remilia plugin new` 生成，含 `plugin_test.go` 与
两个通过的真实沙箱 fixture），README 中的工作流与生成模板一致，可直接用
`remilia plugin test --dir examples/wasm/echo` 运行。

### 0.5.1 命令一览

```bash
remilia plugin new <name> [--dir path] [--version 1.0.0] [--scope account|node|cluster] \
  [--capability config,state] [--sdk /path/to/remilia] [--force]
remilia plugin test [--dir .] [--fixtures dir] [--artifact path] [--no-build] [--run name] [--json]
remilia plugin dev  [--dir .] [--config path] [--event json] [--no-watch] [--json]
remilia plugin inspect [--dir .] [--json]
```

- **`plugin new`**：生成可直接构建的外部 WASM 插件项目，包含 `manifest.json`、
  `config.schema.json`、`config.yaml`、`plugin.go`（SDK guest 程序声明）、`main.go`（构建器）、
  `plugin_test.go`、`fixtures/*.json`、`plugin.yaml`、`remilia.yaml` 与 `README.md`。
  生成项目只依赖 Go 标准库与 `plugin/wasm/sdk`（不依赖 TinyGo/Rust/wat2wasm/网络）；
  `--sdk`（或 `REMILIA_SDK_PATH`，或当前目录位于 Remilia 仓库内时自动探测）会在
  `go.mod` 写入本地 `replace`，使 `GOPROXY=off` 的离线构建/测试也能成功。
  重复生成需要 `--force`，只覆盖生成文件、不触碰目录中其他用户文件，内容逐字节确定。
- **`plugin test`**：构建项目（或复用 `--artifact`/`--no-build`）并在真实 wazero 沙箱中
  并发执行 fixtures；每个 fixture 使用独立 Session/状态 Store/虚拟时钟。失败返回非零退出码
  与带 JSON 路径的 diff（例如 `effects[0].message.segments[0].text: expected "pong", got "xxx"`）。
  `--run` 按名称/子串筛选；`--json` 输出单个稳定报告对象。
- **`plugin dev`**：本地开发会话。它使用与宿主相同的 `plugin/wasm` 沙箱，配合 mock 平台适配器、
  隔离状态、校验后的本地配置、效果/宿主调用捕获和确定性时钟；修改源码/`manifest.json`/
  `config.schema.json`/`plugin.yaml` 时重新构建并原子切换 guest，修改 `config.yaml` 时重新校验
  并热切换配置，**无需重启进程**。构建/加载/配置校验失败时保留旧实例、旧配置与本地状态。
  无 `--event` 时从 stdin 逐行读取事件 JSON（`{"kind":"group_message","text":"ping"}`），
  `--event` 处理单条事件后退出（适合脚本/测试）。`Close` 停止 watcher、关闭 guest 并清理临时目录。
- **`plugin inspect`**：只读输出 manifest、能力、ConfigSchema 字段约束、fixtures 与构建命令摘要。

### 0.5.2 Guest SDK（`plugin/wasm/sdk`）

Scaffold 生成项目源码通过 SDK 声明 guest 行为：

```go
import "github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"

func guestModule() sdk.Module {
    return sdk.Module{
        Name: "echo",
        HostCalls: []sdk.HostCall{
            sdk.ConfigCall(),                        // host_config
            sdk.StatePut("echo", "last_event", "ping"), // host_state put
        },
        Effects: []sdk.Effect{sdk.TextEffect("pong")},
    }
}
```

`main.go` 调用 `sdk.WriteModule("plugin.wasm", guestModule())`（`go run . -out plugin.wasm`）
生成符合 v2 ABI 的真实 `.wasm`：只导出 `memory`/`alloc`/`handle`，只导入声明的
`remilia_host` 函数，响应/宿主调用布局确定性编码。支持 `sdk.LogCall`/`NowCall`/`ConfigCall`/
`StateCall`/`StatePut`/`SchedulerCall`/`AuditCall`/`HTTPCall`/`MediaCall`/`I18NCall`、
`ResponseJSON` 覆盖与 `Error`/`ErrorCode`（guest error）；非法声明（未知函数、空/非法 JSON
能力请求、非法日志级别、`ResponseJSON` 冲突等）在构建时返回 `sdk.ErrInvalidModule`。
该声明式 SDK 适合能力调用 + 效果响应类插件与 fixture/脚手架；需要任意动态 JSON 解析/字符串
处理时可直接使用 `ResponseJSON`，或继续按本文 ABI 用 Rust/C/TinyGo 手写 guest（不要导入 WASI）。
SDK 不改变线协议/宿主 ABI，raw ABI 仍完全可用。

### 0.5.3 本地 harness 与确定性约定（`plugin/wasm/harness`）

`harness` 是公开 testkit 包（`harness.Session` / `harness.RunFixture` /
`harness.RunFixtures` / `harness.DevSession` / `harness.LoadProject` / `harness.RunProjectTests`），
可直接用于 Go 测试/CI：

- **真实沙箱**：通过 `plugin/wasm.New`（wazero）执行 guest；只替换外部边界（mock 平台事件、
  内存 `state.Store`、配置校验、audit、effects、拒绝网络的 HTTP 客户端）。
- **确定性时间**：虚拟时钟默认 `2026-01-01T00:00:00Z`（`clock.Virtual`）；fixture 支持
  `clock.start` 与 `clock.advance_ms`（先推进再构造事件）；`Session.Advance(d)` 手动推进，
  可用于断言 `host_now` 毫秒值；不读取墙上时钟。
- **确定性 ID**：`MockPlatform.Event` 的事件 ID/NativeID 由 `clock.NewSeededIDGenerator(seed)`
  生成；fixture 未填 `native_id` 时固定为 `msg-1`，dedup key 由
  `event.MakeDedupKey(tenant, platform, account, chat, native_id)` 计算；`--seed` 默认 1。
- **确定性状态**：`state.NewMemoryWithClock(clock.Now)` + 账号/插件前缀
  `wasm/<accountKey>/<plugin>/<namespace>`；fixture 的 `state` 初始/断言均使用 guest 可见
  `namespace/key/value`；每个 fixture/dev 重载保留独立隔离状态。
- **默认无网络/无真实用户数据**：`harness.Options.HTTPClient` 为 nil 时使用
  `harness.DenyAllHTTPClient`（返回 `harness.ErrNetworkDisabled`），即使 HTTP 策略允许 host
  也不会触网；平台仅由 `MockPlatform` 构造本地事件。harness 不读取用户数据、不连接真实平台。
- **契约测试 fixture（`fixtures/*.json`，`schema: 1`）**：

```json
{
  "schema": 1,
  "name": "ping emits pong and mutates scoped state",
  "capabilities": ["config", "state"],
  "config": {"greeting": "hello"},
  "state": [{"namespace": "echo", "key": "seed", "value": "1"}],
  "clock": {"start": "2026-01-01T00:00:00Z", "advance_ms": 1000},
  "event": {"kind": "group_message", "text": "ping", "chat_id": "20002", "sender_id": "30003"},
  "expect": {
    "effects": [{"action": "send", "message": {"segments": [{"type": "text", "text": "pong"}]}}],
    "host_calls": [
      {"function": "host_config", "ok": true, "response": {"ok": true, "result": {"greeting": "hello"}}},
      {"function": "host_state", "ok": true, "request": {"op": "put"}, "response": {"ok": true, "result": {"stored": true}}}
    ],
    "capability_denials": [],
    "state": [{"namespace": "echo", "key": "last_event", "value": "ping"}],
    "error_contains": ""
  }
}
```

  - `capabilities` 非 nil 时覆盖 Manifest 能力（验证默认拒绝/能力拒绝）；
  - `config` 与项目 `config.yaml` 合并后经 ConfigSchema 校验/默认填充（secret 字段/值
    与敏感键值在 host_config 响应、Harness RunResult/HostCalls（含完整 effect 嵌套结构、
    state、audit、error 与 CLI `run_error`）与 CLI JSON 中替换为 `[REDACTED]`，含 JSON/URL
    转义形态；`ReloadConfig`/`ReloadArtifact`/`DevSession.Reload` 累积保留旧+新 secret
    模式以脱敏保留状态、旧观察与 `DevSession.StateSnapshot`；#915）；
  - `event.proactive=true` 走 `HandleProactive`；`event` 未填字段使用 MockPlatform 默认值；
  - `expect.effects` / `expect.host_calls` / `expect.capability_denials` 为**字段子集 + 数组严格**
    匹配（guest 可省略宿主补齐的 id/dedup/shard；数组长度严格以捕获多余/缺失项）；
  - `expect.state` 为**严格相等**（排序后的 guest 可见状态列表，显式 `[]` 表示必须为空）；
  - `host_calls` 的 `request`/`response` 按 JSON 解析后子集比较，且观察记录中的
    request/response/error 已脱敏 secret（#915）；`host_log`/`host_now` 也记录在
    `host_calls`（`function`、`request`/`level` 或 `response` 毫秒字符串）；
  - `expect.error_contains` 非空断言 guest/协议错误文本包含；否则任何执行错误都会失败；
  - 重复 fixture 名称、非 `schema: 1`、缺失 `event`、未知 capability 在加载阶段报错；
  - 所有断言失败汇总为带路径的 diff，`remilia plugin test` 返回退出码 1。
- **故障/恢复语义**：`DevSession.Reload` 同步重新扫描指纹；构建失败、新 guest 加载失败、
  或配置校验失败都会保留旧实例/旧配置/状态，修复后再次重载成功；`Session.ReloadConfig`/
  `ReloadArtifact` 同样失败保留旧实例；成功轮换后的 secret 脱敏模式与旧模式合并累积
  （`DevSession.Reload` 在替换 candidate 前继承旧 session 累积模式），保留状态/历史观察/
  `StateSnapshot` 中的旧 secret 与新 secret 均不会出现在 RunResult/CLI JSON 中。
  `DevSession.Close` 取消并等待 watcher、关闭 guest、
  重试清理临时目录（失败会报告错误）；`PollingWatcher.Close`/会话均无 goroutine 泄漏。

### 0.5.4 ConfigSchema 扩展与校验（#425）

`plugin.ConfigField` 在原有 `key/type/required/default/description` 基础上新增可选字段
（Go API/YAML/JSON 同名，全部向后兼容；旧的 schema 无需修改）：

| 字段 | 说明 |
|---|---|
| `type: secret` | 敏感字符串；等价于 `Secret: true`，校验错误/日志/审计显示 `"[REDACTED]"` |
| `type: file_path` | 文件路径字符串；拒绝空/空白、NUL/控制字符与 `.`；可配 `must_exist: true`（要求存在且为普通文件） |
| `enum` | 允许值列表（支持 string/secret/file_path/int/float/bool；int/float 按值比较） |
| `pattern` / `regex` | RE2 正则（二者互为别名不可同设）；适用于 string/secret/file_path 及 string_list 每个元素 |
| `min` / `max` | 闭区间：int/float 数值、string/secret/file_path 的 rune 长度、string_list 元素个数 |
| `secret: true` | 任意字段敏感标记；错误/日志/审计不回显原值（`ConfigField.IsSecret()`） |
| `required_if` | 条件必填：`{key, op, value|values}`；op 支持 `equals`(默认)、`not_equals`、`in`、`not_in`、`non_empty`、`empty`；错误会说明触发的条件 |
| `when` | 条件校验：条件不满足时跳过 enum/pattern/min/max（类型转换仍执行） |

校验语义：
- 条件基于"显式值优先，否则默认值"的有效配置求值；`Default` 可满足 `required_if`；
- schema 定义非法（重复键、未知类型、`Required+Default`、默认值违反约束、非法正则、
  `min>max`、类型不支持的 enum/pattern/min/max、未知/自引用条件键、非法条件 op/缺 values、
  `must_exist` 用于非 file_path）在 `Registry.Register`/`ValidateConfigSchema`/`--check` 阶段失败；
- `remilia --check`、Host Setup 与 `harness` 共用同一 `ValidateConfig`；错误包含
  `plugin: config "<name>": config key "<key>": ...` 路径与可操作原因；
- `ConfigSchema` 中 secret/type=secret 的值会进入 `app.CollectConfigSecrets` 与 wasm 实例的
  脱敏集合，错误/日志/审计/guest 可见结果不回显真实值；原生/内置插件同样由 Host 扩展会话
  按 schema 声明收集进 `Extensions.Secrets()`，用于插件日志、健康、指标与 admin 路由/控制面
  脱敏（#606），`plugin.ConfigSchemaSecrets`/`ConfigSecretsWithSchema` 可供宿主/工具复用。

### 0.5.5 签名 / lockfile / 校验工作流

Scaffold 生成的 README 固定了以下流程（`remilia.yaml` 内含注释形式的 `plugins.trust` 模板）：

```bash
# 仅静态 lint（同时扫描 Go Manifest 字面量与外部项目 manifest.json）
go run ./tools/pluginlint <plugin-dir>

# 生成签名密钥 → 把 public_key 填入 remilia.yaml 的 plugins.trust 并取消注释
go run ./cmd/plugin-sign keygen -out keys/dev.json -id dev
go run ./cmd/plugin-sign sign -key keys/dev.json \
  -manifest <plugin-dir>/manifest.json -artifact <plugin-dir>/plugin.wasm -lockfile <plugin-dir>/plugin.lock
go run ./cmd/plugin-sign verify -key keys/dev.json \
  -manifest <plugin-dir>/manifest.json -artifact <plugin-dir>/plugin.wasm -lockfile <plugin-dir>/plugin.lock
go run ./tools/pluginlint -lockfile <plugin-dir>/plugin.lock -trust-config <host-config> <plugin-dir>
remilia --config <host-config> --check
```

`pluginlint` 现在会把项目根/子目录中的 `manifest.json`（含 `api_version` 字段）作为
`plugin.Manifest` 解析，校验 Manifest 合法性、lockfile 版本/来源/manifest 哈希漂移与签名；
不带 `api_version` 的普通 `manifest.json` 会被忽略。重复 `plugin-sign sign` 只更新同名 lockfile
条目，不会追加重复项。`plugin-sign keygen` 默认拒绝覆盖已存在密钥文件，原子写入且权限为
`0600`；仅在明确轮换时使用 `-force`，语义见 [SUPPLY_CHAIN.md](SUPPLY_CHAIN.md#31-生成密钥)。

## 1. 最小 ABI 与 operation

guest 必须导出：

| 导出 | 签名 | 作用 |
|------|------|------|
| `memory` | 线性内存 | 宿主读写请求/响应 |
| `alloc` | `(i32) -> i32` | 分配请求缓冲区 |
| `handle` | `(i32, i32) -> i64` | 处理 JSON 请求，返回 `(outPtr<<32)|outLen` |

请求（`op` 可为 `event`/`command`/`timer`/`proactive`）：

```json
{"schema":1,"op":"event","event":{"schema":1,"id":"...","dedup_key":"...","tenant":"default","platform":"onebot","account":"10001","kind":"group_message","occurred_at":"...","received_at":"...","chat":{"id":"20002"},"sender":{"id":"30003"},"segments":[{"type":"text","text":"ping"}]}}
```

命令事件附带解析结果：

```json
{"schema":1,"op":"command","event":{...},"command":{"name":"ping","args":["alice"],"flags":{"loud":"1"},"prefix":"/"}}
```

定时器触发（`scheduler` 能力）附带 `timer`：

```json
{"schema":1,"op":"timer","timer":{"id":"tick","kind":"every","fired_at":"..."},"event":{"kind":"synthetic",...}}
```

响应：

```json
{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"pong"}]}}],"error":""}
```

`chat`、`reply_to`、`ordinal`、`shard_key`、`dedup_key`、`id` 可省略，宿主会按
事件补齐并校验冲突/重复；`error` 非空时本次调用失败且不产生部分效果。
event/command 下 guest 填写的 `chat` 被忽略（保持 #186 行为）；需要跨会话/主动
发送时在效果上加 `"proactive": true` 并显式提供 `chat`（timer/proactive operation
也必须显式提供 `chat`）。

## 2. 能力宿主函数

统一签名 `(reqPtr, reqLen, outPtr, outCap) -> i64`，返回值高 32 位为状态码、低 32
位为写入 `outPtr` 的响应 JSON 长度。响应为 `{"ok":true,"result":...}` 或
`{"ok":false,"error":{"code":"...","capability":"...","message":"..."}}`。

| 函数 | 能力 | 请求摘要 |
|------|------|----------|
| `host_state` | `state` | `{"op":"get|put|cas|delete|list","namespace":"...","key":"...","value":"...","old":"...","new":"...","prefix":"...","limit":100,"ttl_ms":0}` |
| `host_config` | `config` | `{}` → 返回经 `config_schema`/Host 校验后的配置 |
| `host_scheduler` | `scheduler` | `{"op":"every","id":"t","interval_ms":1000}` / `{"op":"after","id":"o","delay_ms":500}` / `{"op":"cancel","id":"t"}` / `{"op":"list"}` |
| `host_audit` | `audit` | `{"action":"...","content":"...","user_id":"...","chat_id":"...","meta":{...}}` |
| `host_http` | `http` | `{"method":"GET","url":"https://...","headers":{...},"body":"","timeout_ms":1000,"auth":{"secret":"api_key"}}` |
| `host_media` | `media` | `{"op":"normalize|stat","hash":"<sha256>"}`（只返回引用/元数据，不返回字节） |
| `host_i18n` | `i18n` | `{"op":"t|tdata","locale":"en","key":"...","args":[...],"data":{...}}` |

详细请求/响应、错误码、状态码见 [WASM 运行时](WASM_RUNTIME.md)（宿主函数与状态码章节）。

## 3. Rust 示例（`wasm32-unknown-unknown`）

```rust
use std::cell::RefCell;

const RESP: &[u8] = br#"{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"pong"}]}}]}"#;

thread_local! {
    static ARENA: RefCell<Vec<u8>> = RefCell::new(Vec::new());
    static OUT: RefCell<Vec<u8>> = RefCell::new(Vec::new());
}

#[no_mangle]
pub extern "C" fn alloc(size: u32) -> u32 {
    ARENA.with(|arena| {
        let mut arena = arena.borrow_mut();
        arena.resize(size as usize, 0);
        arena.as_mut_ptr() as u32
    })
}

#[no_mangle]
pub extern "C" fn handle(ptr: u32, len: u32) -> u64 {
    let _ = (ptr, len); // 解析请求 JSON；按 op 分发，必要时调用宿主能力函数
    OUT.with(|out| {
        let mut out = out.borrow_mut();
        out.clear();
        out.extend_from_slice(RESP);
        ((out.as_ptr() as u64) << 32) | out.len() as u64
    })
}
```

`Cargo.toml`：

```toml
[lib]
crate-type = ["cdylib"]

[profile.release]
opt-level = "s"
lto = true
panic = "abort"
```

```bash
cargo build --release --target wasm32-unknown-unknown
```

不要使用 `wasm32-wasip1`/`wasm32-wasi` 目标：它们通常导入
`wasi_snapshot_preview1.fd_write`/`proc_exit`，会被宿主拒绝（`wasm: import denied`）。

## 4. C 示例

```c
#include <stdint.h>
#include <stddef.h>

static uint8_t arena[64 * 1024];
static const char resp[] =
  "{\"schema\":1,\"effects\":[{\"action\":\"send\","
  "\"message\":{\"segments\":[{\"type\":\"text\",\"text\":\"pong\"}]}}]}";

__attribute__((export_name("alloc")))
uint32_t alloc(uint32_t size) { (void)size; return (uint32_t)(uintptr_t)arena; }

__attribute__((export_name("handle")))
uint64_t handle(uint32_t ptr, uint32_t len) {
  (void)ptr; (void)len;
  return ((uint64_t)(uintptr_t)resp << 32) | (uint64_t)(sizeof(resp) - 1);
}
```

```bash
clang --target=wasm32 -nostdlib \
  -Wl,--no-entry -Wl,--export-memory \
  -o plugin.wasm plugin.c
```

用 `wasm-objdump -x plugin.wasm` 或 `wasm-tools print plugin.wasm` 检查导出包含
`memory`、`alloc`、`handle`，且没有 `wasi_snapshot_preview1` 导入。

## 5. 日志、时间与能力调用

```rust
#[link(wasm_import_module = "remilia_host")]
extern "C" {
    fn host_log(level: i32, ptr: u32, len: u32);
    fn host_now() -> i64;
    fn host_state(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
}
```

- `host_log` level：`0=debug`、`1=info`、`2=warn`、`3=error`；日志会脱敏 HTTP secret。
- `host_now` 返回 Unix 毫秒；测试可用 `wasm.Options.Now` 或 Host 注入 Clock 固定。
- 调用能力函数前请确保 Manifest/配置已授予对应能力；未授予时返回
  `capability_denied` 并写审计记录，不要依赖重试。

## 6. 在宿主中加载与调用

生产配置（分发版）：

```yaml
external_plugins:
  - name: weather
    path: ./plugins/weather.wasm
    version: 1.0.0
    scope: account          # account 走 engine matcher；node/cluster 走 Host.DispatchEvent 显式路由
    events: [group_message, private_message]
    capabilities: [state, config, scheduler, audit, http, media, i18n]
    config_schema:
      - {key: greeting, type: string, required: true}
    limits:
      memory_limit_pages: 256
      call_timeout: 5s
      response_size_max: 1048576
      max_module_bytes: 52428800
      max_concurrency: 8
    http:
      allowed_hosts: [api.example.com]
      allowed_schemes: [https]
      allowed_methods: [GET]
      allowed_headers: [Accept]
      timeout: 5s
      secrets:
        api_key: "${WEATHER_API_KEY}"

plugins:
  weather:
    greeting: "hello"
```

启用 `plugins.trust` 时，`.wasm` 与 Manifest（含 `capabilities`）都必须被
`cmd/plugin-sign` 签名；具体步骤见 [插件供应链](SUPPLY_CHAIN.md)。

在 Go 测试/嵌入代码中：

```go
factory, err := wasm.Factory("plugin.wasm", plugin.Manifest{
    APIVersion: "v2",
    Name:       "weather",
    Version:    "1.0.0",
    Scope:      plugin.ScopeAccount,
    Source:     plugin.SourceWASM,
    Isolation:  plugin.IsolationSandbox,
    Capabilities: []plugin.Capability{
        plugin.CapabilityState,
        plugin.CapabilityConfig,
    },
}, wasm.Options{
    ConfigSchema: []plugin.ConfigField{
        {Key: "greeting", Type: plugin.ConfigTypeString, Required: true},
    },
    State:   store,
    Account: &account,
})
if err != nil {
    return err
}
registry := plugin.NewRegistry()
if err := registry.Register(factory); err != nil {
    return err
}
host, err := plugin.NewHost(plugin.HostConfig{
    Scope:    plugin.ScopeAccount,
    Account:  &account,
    Registry: registry,
    Config:   map[string]map[string]any{"weather": {"greeting": "hello"}},
})
if err := host.Start(ctx); err != nil {
    return err
}
inst, _ := host.Get("weather")
effects, err := inst.(*wasm.Plugin).Handle(ctx, ev)
```

`wasm.Factory` 只编译并静态检查 ABI，不执行 guest；`host.Start` 才实例化模块。
定时器/主动效果可使用 `HandleProactive(ctx, ev)` 或由 Host/`Options.Scheduler` 驱动；
node/cluster 插件事件由 `Host.DispatchEvent` 显式路由。测试中也可以直接用
`wasm.New(ctx, path, manifest, opts)` 跳过 Host。

## 7. 本地验证清单

0. 推荐先运行 `remilia plugin new` 生成项目，并使用 `remilia plugin test`/`remilia plugin dev`
   在本地真实沙箱验证 fixtures、热重载与能力拒绝；示例 fixture 覆盖效果、宿主调用、能力拒绝与状态变更。
1. `memory`/`alloc`/`handle` 三个导出齐全，`handle` 为 `(i32,i32)->i64`。
2. 没有 `wasi_snapshot_preview1` 或 `env` 导入。
3. 模块初始内存不超过 `limits.memory_limit_pages`（默认 256 页）。
4. `handle` 在 `limits.call_timeout`（默认 5s）内返回；超时会关闭当前实例。
5. 响应 JSON `schema` 为 `1`，效果字段/身份字段合法且无冲突。
6. 需要的能力已在 Manifest/`external_plugins[].capabilities` 显式声明；HTTP 目标
   在 `allowed_hosts`/`allowed_schemes`/`allowed_methods` 白名单内，secret 只引用名称；
   默认拒绝回环/私有/链路本地/ULA/元数据等非公网解析地址（SSRF/DNS rebinding 防护，
   #683），确需访问本地/私有目标时由运维显式设置 `http.allow_private_networks: true`
   （已知云元数据始终拒绝）。WASM 外部插件 `state_schema_version` 必须为 `0`/省略（#676）。
7. 启用信任策略时，`plugin.lock` 中的 version/source/manifest（含 capabilities）/
   artifact 哈希与签名和实际文件一致。

## 8. 相关文档

- [WASM 运行时：ABI、能力、限制、HTTP、生命周期、信任](WASM_RUNTIME.md)
- [插件供应链：lockfile、签名与信任策略](SUPPLY_CHAIN.md)
- [插件包管理器与注册表 CLI](PACKAGE_MANAGER.md)
- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
- [v2 变异与故障注入验证规范](../v2/mutation-validation.md)
