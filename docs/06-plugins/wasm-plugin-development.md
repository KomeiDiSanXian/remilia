# WASM 插件开发指南（v2）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #186、#424）
> **适用版本**：ABI v1（请求/响应 `schema: 1`；#424 增补能力宿主函数与 operation）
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

1. `memory`/`alloc`/`handle` 三个导出齐全，`handle` 为 `(i32,i32)->i64`。
2. 没有 `wasi_snapshot_preview1` 或 `env` 导入。
3. 模块初始内存不超过 `limits.memory_limit_pages`（默认 256 页）。
4. `handle` 在 `limits.call_timeout`（默认 5s）内返回；超时会关闭当前实例。
5. 响应 JSON `schema` 为 `1`，效果字段/身份字段合法且无冲突。
6. 需要的能力已在 Manifest/`external_plugins[].capabilities` 显式声明；HTTP 目标
   在 `allowed_hosts`/`allowed_schemes`/`allowed_methods` 白名单内，secret 只引用名称。
7. 启用信任策略时，`plugin.lock` 中的 version/source/manifest（含 capabilities）/
   artifact 哈希与签名和实际文件一致。

## 8. 相关文档

- [WASM 运行时：ABI、能力、限制、HTTP、生命周期、信任](WASM_RUNTIME.md)
- [插件供应链：lockfile、签名与信任策略](SUPPLY_CHAIN.md)
- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
- [v2 变异与故障注入验证规范](../v2/mutation-validation.md)
