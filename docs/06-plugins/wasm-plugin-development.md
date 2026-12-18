# WASM 插件开发指南（v2）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-18；实现 #186）
> **适用版本**：ABI v1（请求/响应 `schema: 1`）
> **最后更新**：2026-12-18

本文是 v2 的 WASM 插件开发入口：ABI 细节、沙箱限制、生命周期、信任与运维配置
见 [WASM 运行时](WASM_RUNTIME.md)。v1 的 TLV ABI 和 `plugin_handle` 命名不再
适用，v1 插件需要按本文重新编译。

## 0. 先确认运行时边界

- 只支持 **WASM**。`source: process` 会被 `plugin.Manifest.Validate` 直接拒绝：
  `process runtime not implemented (use wasm)`。
- Manifest 必须是 `APIVersion: "v2"`、`Source: plugin.SourceWASM`、
  `Isolation: plugin.IsolationSandbox`。
- 默认禁止 WASI 与其他导入；guest 只能导入 `remilia_host.host_log` 和
  `remilia_host.host_now`。

## 1. 最小 ABI

guest 必须导出：

| 导出 | 签名 | 作用 |
|------|------|------|
| `memory` | 线性内存 | 宿主读写请求/响应 |
| `alloc` | `(i32) -> i32` | 分配请求缓冲区 |
| `handle` | `(i32, i32) -> i64` | 处理 JSON 请求，返回 `(outPtr<<32)|outLen` |

请求：

```json
{"schema":1,"op":"event","event":{"schema":1,"id":"...","dedup_key":"...","tenant":"default","platform":"onebot","account":"10001","kind":"group_message","occurred_at":"...","received_at":"...","chat":{"id":"20002"},"sender":{"id":"30003"},"segments":[{"type":"text","text":"ping"}]}}
```

响应：

```json
{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"pong"}]}}],"error":""}
```

`chat`、`reply_to`、`ordinal`、`shard_key`、`dedup_key`、`id` 可以省略，宿主会
按事件补齐；`error` 非空时本次调用失败，不会产生任何效果。

## 2. Rust 示例（`wasm32-unknown-unknown`）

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
    // 读取请求（示例只读不解析）：
    // unsafe { std::slice::from_raw_parts(ptr as *const u8, len as usize) }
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
# 产物：target/wasm32-unknown-unknown/release/<crate>.wasm
```

不要使用 `wasm32-wasip1`/`wasm32-wasi` 目标：它们通常导入
`wasi_snapshot_preview1.fd_write`/`proc_exit`，会被宿主拒绝
（`wasm: import denied`）。

## 3. C 示例

```c
#include <stdint.h>
#include <stddef.h>

static uint8_t arena[64 * 1024];
static const char resp[] =
  "{\"schema\":1,\"effects\":[{\"action\":\"send\","
  "\"message\":{\"segments\":[{\"type\":\"text\",\"text\":\"pong\"}]}}]}";

__attribute__((export_name("alloc")))
uint32_t alloc(uint32_t size) {
  (void)size;
  return (uint32_t)(uintptr_t)arena;
}

__attribute__((export_name("handle")))
uint64_t handle(uint32_t ptr, uint32_t len) {
  (void)ptr;
  (void)len;
  return ((uint64_t)(uintptr_t)resp << 32) | (uint64_t)(sizeof(resp) - 1);
}
```

```bash
clang --target=wasm32 -nostdlib \
  -Wl,--no-entry -Wl,--export-memory \
  -o plugin.wasm plugin.c
```

用 `wasm-objdump -x plugin.wasm` 或 `wasm-tools print plugin.wasm` 检查导出是否
包含 `memory`、`alloc`、`handle`，且没有 `wasi_snapshot_preview1` 导入。

## 4. TinyGo / Go 的现状

- `GOOS=wasip1 GOARCH=wasm` 的 Go 程序会导入 WASI 并在 `_start` 后退出，不能
  作为 poll 式插件。
- TinyGo `-target=wasip1 -buildmode=c-shared` 生成的 reactor 模块仍可能保留
  WASI 导入；本运行时默认拒绝。
- 如果必须使用 TinyGo，请自行移除/替换 WASI 导入，或等待后续提供显式启用
  WASI 的选项。当前推荐 Rust/C 的 `wasm32-unknown-unknown`。

## 5. 日志与时间

```rust
#[link(wasm_import_module = "remilia_host")]
extern "C" {
    fn host_log(level: i32, ptr: u32, len: u32);
    fn host_now() -> i64;
}

pub fn log_info(msg: &str) {
    unsafe { host_log(1, msg.as_ptr() as u32, msg.len() as u32) };
}
```

- `host_log` 的 level：`0=debug`、`1=info`、`2=warn`、`3=error`。
- `host_now` 返回 Unix 毫秒；测试可用 `wasm.Options.Now` 固定时间。
- 日志进入插件 logger，带 `plugin=<name>` 属性。

## 6. 在宿主中加载与调用

生产配置（分发版）：

```yaml
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    version: 1.0.0
    scope: account
    events: [group_message, private_message]  # 默认四类见 WASM_RUNTIME.md
```

启用 `plugins.trust` 时，`.wasm` 与 Manifest 都必须被 `cmd/plugin-sign` 签名；
具体步骤见 [插件供应链](SUPPLY_CHAIN.md)。插件 Setup 时自动注册 engine
matcher，事件会调用 `Handle` 并提交效果；效果只能发到触发事件的会话。

在 Go 测试/嵌入代码中：

```go
factory, err := wasm.Factory("plugin.wasm", plugin.Manifest{
    APIVersion: "v2",
    Name:       "echo",
    Version:    "1.0.0",
    Scope:      plugin.ScopeNode,
    Source:     plugin.SourceWASM,
    Isolation:  plugin.IsolationSandbox,
}, wasm.Options{})
if err != nil {
    return err
}
registry := plugin.NewRegistry()
if err := registry.Register(factory); err != nil {
    return err
}
host, err := plugin.NewHost(plugin.HostConfig{Scope: plugin.ScopeNode, Registry: registry})
if err != nil {
    return err
}
if err := host.Start(ctx); err != nil {
    return err
}
inst, _ := host.Get("echo")
effects, err := inst.(*wasm.Plugin).Handle(ctx, ev)
```

`wasm.Factory` 只编译并静态检查 ABI，不执行 guest；`host.Start` 才实例化模块。
测试中也可以直接用 `wasm.New(ctx, path, manifest, opts)` 跳过 Host。

## 7. 本地验证清单

1. `memory`/`alloc`/`handle` 三个导出齐全，`handle` 为 `(i32,i32)->i64`。
2. 没有 `wasi_snapshot_preview1` 或 `env` 导入。
3. 模块初始内存不超过 256 页（或显式提高 `MemoryLimitPages`）。
4. `handle` 在 5s 内返回；死循环会触发超时并关闭实例。
5. 响应 JSON 的 `schema` 为 `1`，效果字段能被 `effect.Effect` 解析。
6. 启用信任策略时，`plugin.lock` 中的 version/source/manifest/artifact 哈希与
   实际文件一致。

## 8. 相关文档

- [WASM 运行时：ABI、限制、生命周期、信任](WASM_RUNTIME.md)
- [插件供应链：lockfile、签名与信任策略](SUPPLY_CHAIN.md)
- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
