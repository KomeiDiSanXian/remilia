# WASM 插件运行时（`plugin/wasm`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19；实现 #186）
> **适用版本**：ABI v1（请求/响应 `schema: 1`）
> **最后更新**：2026-12-19

v2 通过 `plugin/wasm` 在 [wazero](https://wazero.io/) 纯 Go 沙箱中运行 WebAssembly
插件。wazero 不需要 cgo，也不依赖宿主操作系统的 WASM 运行时；插件与宿主共享
进程，但只能访问自己的线性内存和宿主显式注册的 `remilia_host` 函数。

**运行时选择**：本次只实现 WASM。`plugin.SourceProcess` 会被
`plugin.Manifest.Validate` 和 `plugin.Registry.Register` 显式拒绝，错误为
`process runtime not implemented (use wasm)`。进程插件加载器不在 v2 的支持范围内，
不要依赖 v1 的 pluginstore 行为。

---

## 1. Manifest 要求

WASM 插件的 `plugin.Manifest` 必须同时满足：

| 字段 | 要求 |
|------|------|
| `APIVersion` | `"v2"` |
| `Source` | `plugin.SourceWASM`（`"wasm"`） |
| `Isolation` | `plugin.IsolationSandbox`（`"sandbox"`） |
| `Name` | 非空，且在 Registry 中唯一 |

`SourceNative`/`SourceBuiltin` 仍然走 Go 工厂（`IsolationInProc`）；把 Go 工厂
声明成 `wasm` 会在加载阶段失败。反之，WASM 文件也不能通过 builtin/native
注册路径执行。

---

## 2. ABI

### 2.1 必需导出

| 导出 | 签名 | 说明 |
|------|------|------|
| `memory` | 线性内存 | 宿主通过它读写请求/响应 |
| `alloc` | `(size: i32) -> (ptr: i32)` | 在 guest 内存中分配 `size` 字节，返回起始地址 |
| `handle` | `(ptr: i32, len: i32) -> (i64)` | 处理 JSON 请求，返回打包的响应位置 |

`handle` 的返回值按下面的方式打包：

```
i64 = (outPtr << 32) | outLen
```

即低 32 位是响应起始地址，高 32 位是响应字节数。`outLen == 0` 表示本次调用
不产生任何效果。宿主在调用返回后会校验 `outPtr + outLen` 是否落在当前线性内存
内，越界会返回 `wasm: invalid guest memory access`。

### 2.2 请求

宿主把下面的 JSON 写入 `alloc` 返回的地址，然后调用 `handle`：

```json
{
  "schema": 1,
  "op": "event",
  "event": {
    "schema": 1,
    "id": "01J...",
    "dedup_key": "sha256:...",
    "tenant": "default",
    "platform": "onebot",
    "account": "10001",
    "kind": "group_message",
    "occurred_at": "2026-12-13T02:00:00Z",
    "received_at": "2026-12-13T02:00:00Z",
    "chat": {"id": "20002", "is_group": true},
    "sender": {"id": "30003", "display_name": "alice"},
    "segments": [{"type": "text", "text": "ping"}]
  }
}
```

`event` 的字段与 `event.Event` 的 wire schema 一致（JSON 使用 `internal/jsonx`；
未知字段会被忽略，缺失 schema 由宿主补成当前版本）。目前 `op` 只有 `"event"`。

### 2.3 响应

```json
{
  "schema": 1,
  "effects": [
    {
      "action": "send",
      "message": {"segments": [{"type": "text", "text": "pong"}]}
    }
  ],
  "error": ""
}
```

- `schema` 必须等于 `1`，否则整次调用失败。
- `error` 非空时宿主返回 `wasm: guest returned error: <error>`，并丢弃
  `effects`（不会产生部分效果）。
- `effects` 使用 `effect.Effect` 的 JSON 结构。guest 不必填写宿主内部字段，
  宿主会按顺序补齐：

| 字段 | 缺省时的行为 |
|------|--------------|
| `chat` | 使用触发事件的 `event.chat` |
| `reply_to` | 使用事件的 `dedup_key` |
| `ordinal` | 使用数组下标 |
| `shard_key` | `effect.MakeShardKey(event.AccountRef(), chat.id)` |
| `dedup_key` | `effect.MakeDedupKey(event.DedupKey, "wasm:<name>", ordinal)` |
| `id` | 复用补齐后的 `dedup_key`（ID 仅用于追踪） |

补齐后仍会执行 `effect.Effect.Validate`；任何一条效果非法都会让整次调用失败。

### 2.4 宿主函数

guest 只能导入模块 `remilia_host`：

| 导入 | 签名 | 说明 |
|------|------|------|
| `host_log` | `(level: i32, ptr: i32, len: i32) -> ()` | 读取 guest 内存并写入插件日志。`0=debug`、`1=info`、`2=warn`、`3=error`，其他值按 info |
| `host_now` | `() -> (i64)` | 当前 Unix 毫秒；测试可通过 `wasm.Options.Now` 固定 |

**WASI 默认拒绝**：`wasi_snapshot_preview1`、`env` 或任何其他模块的导入都会在
加载阶段返回 `wasm: import denied`。需要文件、网络或随机数的插件必须由宿主
提供显式函数，不能直接导入 WASI。

### 2.5 内存所有权

- 请求写入 `alloc` 返回的区域，guest 可以在 `handle` 期间任意读取。
- 响应区域由 guest 拥有；宿主在 `handle` 返回后立即复制，再解析 JSON。
- `alloc` 可以返回固定地址（测试 fixture 就是这样做的），但必须保证请求不会
  越界；生产实现应维护简单的 bump/free 逻辑，避免覆盖响应或静态数据。

---

### 2.6 事件桥接（engine matcher）

`external_plugins` 配置的插件在 Host `Setup` 时自动注册 engine matcher；
`events` 为空时默认：

```
group_message, private_message, guild_message, interaction
```

可配置的事件类型为 `event.Kind` 的所有非 `unknown` 值（`notice`、`request`、
`member_join`、`message_delete`、`reaction`、`synthetic` 等）。拼写错误会让
配置校验/启动失败（`wasm: invalid event kind`），不会静默注册一个永不命中的
matcher。每个 kind 注册一个 matcher（ID 为 `wasm:<name>:<kind>`），**不调用
`Block()`**，因此其他插件仍会收到同一事件。

桥接只在 `plugin.Context.Engine` 非空时注册；分发版目前只有 account Host 持有
engine，因此 `external_plugins` 默认 `scope: account`（每个账号一个独立实例）。
`node`/`cluster` 插件仍会加载，但不会收到引擎事件。

处理流程：

1. engine 命中 matcher 后，用 engine `Context` 的 `context.Context` 调用
   `Plugin.Handle(ctx, ev)`（仍受 5s `CallTimeout` 约束）。
2. 按响应顺序把每个效果提交到 engine：
   - `Action`、`Target`、`Message` 原样保留；
   - `Message` 中的 `Segments`、`Markdown`、`ARK`、`Forward`、`Stream`、
     `Buttons`、`Embeds`、`Ephemeral`、`Duration` 等全部保留；
   - `Target` 非空时使用 `Context.EmitToTarget`，否则 `Context.Emit`；
   - `effect.ID`、`DedupKey`、`ShardKey`、`ReplyTo`、`Seq` 由 engine 重新生成，
     guest 提供的这些字段被忽略（避免伪造幂等键/分片键）。
3. **chat 固定为触发事件的会话**：guest 即使填写 `effect.chat` 也无法向其他
   会话发送。需要跨会话通知时，应由宿主侧插件/命令完成。
4. guest 响应中的 `error` 或协议错误作为 handler error 返回，engine 会包装成
   `HandlerError`，由运行时记录/DLQ；**不会 panic，也不会阻止后续事件**。
   只有调用超时（实例被关闭）或显式 Close 之后，后续事件才会持续失败。
5. 单次响应包含多个效果时按顺序全部尝试提交；某个 emitter 失败不会阻止剩余
   效果，但最终会返回 `errors.Join` 给 engine。

> 注意：WASM 效果的 `Stream` 通过普通 `Emit` 提交，去重键按 ordinal 生成，
> 与原生 `Context.Stream` 的 `MakeStreamDedupKey` 不同。重复投递同一
> `(id, seq)` 的流式分片不会被 outbox 按流维度合并，插件应避免重复产出。

---

## 3. 沙箱限制

| 限制 | 默认值 | 配置方式 | 超限表现 |
|------|--------|----------|----------|
| 线性内存 | 256 页（16 MiB） | `wasm.Options.MemoryLimitPages` | 编译/实例化失败，`wasm: compile module` |
| 单次调用超时 | 5s | `wasm.Options.CallTimeout` | `wasm: call timed out`；实例被关闭 |
| 响应大小 | 1 MiB | `wasm.Options.ResponseSizeMax` | `wasm: response too large` |
| `.wasm` 文件大小 | 50 MiB | `wasm.Options.MaxModuleBytes` | `wasm: module file too large` |
| 导入白名单 | 仅 `remilia_host` | 固定 | `wasm: import denied` |
| 并发 | 每实例串行 | 固定 | `Handle` 内部加锁 |

内存上限同时限制模块声明的 `min` 和运行期 `memory.grow`。超时依赖 wazero 的
`WithCloseOnContextDone(true)`：deadline 到达后整个模块被关闭，**该实例不可继续
使用**，后续 `Handle` 返回 `wasm: plugin is closed`；Host 需要重载插件才能恢复。
这是刻意的隔离语义：不要假设超时后还能复用同一个线性内存。

错误都可以用 `errors.Is` 分类：

```go
switch {
case errors.Is(err, wasm.ErrCallTimeout):   // 超时
case errors.Is(err, wasm.ErrCallFailed):    // trap
case errors.Is(err, wasm.ErrMemoryAccess):  // 指针越界
case errors.Is(err, wasm.ErrProtocol):      // JSON/schema 错误
case errors.Is(err, wasm.ErrGuest):         // 响应 error 非空
}
```

所有错误文本都带插件名；编译/实例化/导入错误还带 wazero 的原始原因。

---

## 4. 生命周期

```
Factory(path, manifest, opts)
  ├─ 读取 .wasm，校验大小
  ├─ 校验 manifest（v2 + wasm + sandbox）
  ├─ 配置了 plugins.trust 时 Registry.Verify(manifest, artifact)
  └─ CompileModule + ABI 静态检查（不实例化，不执行 start 段）
        ↓
Descriptor.Setup（每个 Host 实例化一次）
  ├─ 新建 wazero.Runtime（独立内存）
  ├─ 实例化 remilia_host
  ├─ 实例化 guest，缓存 alloc/handle
  └─ Context.Engine 非空时按 events 注册 matcher
        ↓
engine ➜ Plugin.Handle(ctx, event)  ← 可重复调用，内部串行
        ↓
Descriptor.Teardown / Plugin.Close（幂等）
  └─ 关闭 wazero.Runtime 与模块
```

要点：

- **Factory 不执行 guest**：只编译并检查导入/导出，因此 `remilia --check`
  不会运行插件的 start 段。真正实例化发生在 Host `Setup`。
- **每次 Setup 都是新运行时**：node、cluster、account Host 各自拥有独立的
  wazero.Runtime 和线性内存，互不影响。
- **matcher 生命周期**：matcher 在 Setup 的注册分组内创建；Host 的
  Reload/Disable/失败回滚会 `RemoveGroup` 一并清理，不会出现旧实例继续收事件。
- **Reload**：`Descriptor.Reload` 为 nil，Host 走 Teardown + Setup，旧实例
  关闭后重新编译/实例化；状态不会跨 reload 保留。
- **Teardown**：Host 调用 `Descriptor.Teardown`，随后发现实例实现了
  `io.Closer` 会再调用一次 `Close`；`*Plugin.Close` 幂等，重复调用安全。

直接嵌入（不经过 Host）时可以用 `wasm.New(ctx, path, manifest, opts)`，然后
自行调用 `Handle`；`New` 没有 `plugin.Context`，因此不会注册 engine matcher。
需要事件桥接时使用 `Factory`/`Load` + `plugin.Host`（`HostConfig.Engine` 非空）。

---

## 5. 信任与供应链

加载器**不绕过** #239 的信任门禁：

1. `Registry.Register` 在校验 Manifest 时，如果配置了信任策略，会按 lockfile
   固定项检查 name/version/source/manifest 哈希。
2. `wasm.Factory`/`Load`/`New` 在**编译 guest 之前**，如果
   `Options.Registry` 指向配置了策略的 Registry，会调用
   `Registry.Verify(&Descriptor{Manifest}, artifact)`，同时校验 `.wasm` 文件的
   `artifact_sha256` 与签名。
3. 未传 `Options.Registry` 表示调用方自行负责验证；生产 wiring 不要这样做。

配置了 `plugins.trust` 就没有"仅警告"模式：未签名/哈希不符的 WASM 插件会让
启动失败。签名流程见 [SUPPLY_CHAIN.md](SUPPLY_CHAIN.md)；从注册表安装/更新/回滚与离线校验见
[PACKAGE_MANAGER.md](PACKAGE_MANAGER.md)。

分发版配置示例：

```yaml
external_plugins:
  - name: echo
    path: ./plugins/echo.wasm
    version: 1.0.0     # 必须与签名 manifest 一致
    scope: account     # account | node | cluster；默认 account
    events: [group_message, private_message]  # 省略时使用默认四类

plugins:
  trust:
    keys:
      - id: deploy-2026
        public_key: "base64-ed25519-public-key"
    lockfile: plugin.lock
    require_signature: true
```

`external_plugins` 的 `name/version/scope` 会组成加载器使用的 Manifest；
`source` 固定为 `wasm`、`isolation` 固定为 `sandbox`，配置不能覆盖。scope 默认
`account`：事件桥接要求 Host 提供 `Engine`，分发版目前只有 account Host 持有
engine；`node`/`cluster` 插件仍会加载，但不会收到引擎事件。version 默认
`0.0.0`。加载失败（文件缺失、编译失败、ABI 不符、信任校验失败）会中止启动，
错误文本包含插件名和路径。`path` 按进程工作目录解析，与 lockfile 一致；
systemd/Docker 部署请使用绝对路径。

> `external_plugins` 在 Host `Setup` 时按 `events` 注册 engine matcher，事件会
> 自动调用 `Plugin.Handle` 并提交效果。需要手动调用时也可以从 Host 取出实例：
> `inst, _ := host.Get("echo"); effects, err := inst.(*wasm.Plugin).Handle(ctx, ev)`。
>
> `remilia-replay` 会按与生产一致的顺序加载 `plugins.trust` 与
> `external_plugins`；加载或信任校验失败时直接报错退出，不会静默忽略外部
> handler 后输出“生产等价”报告（#345）。

---

## 6. 编写 WASM 插件

### 6.1 Rust（推荐 `wasm32-unknown-unknown`）

```rust
use std::cell::RefCell;

const RESP: &[u8] = br#"{"schema":1,"effects":[{"action":"send","message":{"segments":[{"type":"text","text":"pong"}]}}]}"#;

thread_local! {
    static OUT: RefCell<Vec<u8>> = RefCell::new(Vec::new());
    static ARENA: RefCell<Vec<u8>> = RefCell::new(vec![0; 64 * 1024]);
}

#[no_mangle]
pub extern "C" fn alloc(size: u32) -> u32 {
    ARENA.with(|a| {
        let mut a = a.borrow_mut();
        a.resize(size as usize, 0);
        a.as_mut_ptr() as u32
    })
}

#[no_mangle]
pub extern "C" fn handle(_ptr: u32, _len: u32) -> u64 {
    OUT.with(|o| {
        let mut o = o.borrow_mut();
        o.clear();
        o.extend_from_slice(RESP);
        ((o.as_ptr() as u64) << 32) | o.len() as u64
    })
}
```

```bash
cargo build --release --target wasm32-unknown-unknown
```

注意：`wasm32-unknown-unknown` 不会引入 WASI 导入。`wasm32-wasip1` 产物通常
导入 `fd_write`/`proc_exit` 等函数，会被本运行时拒绝；如果必须使用 WASI
工具链，请确认最终模块不导入 `wasi_snapshot_preview1`。

### 6.2 C

```c
#include <stdint.h>

__attribute__((export_name("alloc")))
uint32_t alloc(uint32_t size) { return 2048; }

static const char resp[] = "{\"schema\":1,\"effects\":[]}";

__attribute__((export_name("handle")))
uint64_t handle(uint32_t ptr, uint32_t len) {
  return ((uint64_t)4096 << 32) | (sizeof(resp) - 1);
}
```

```bash
clang --target=wasm32 -nostdlib -Wl,--no-entry -Wl,--export-memory -o plugin.wasm plugin.c
```

### 6.3 TinyGo / Go

`GOOS=wasip1 GOARCH=wasm` 的 Go 程序会调用 `proc_exit` 并导入 WASI，不能直接
作为 poll 式插件。TinyGo 可以用 `-target=wasip1 -buildmode=c-shared` 生成 reactor
模块，但仍可能保留 WASI 运行时导入；在本运行时下需要自行去掉这些导入，或者
等待后续允许显式启用 WASI 的选项。当前推荐 Rust/C 的 `wasm32-unknown-unknown`。

### 6.4 日志

```c
__attribute__((import_module("remilia_host"), import_name("host_log")))
void host_log(int32_t level, int32_t ptr, int32_t len);
```

日志会带 `plugin=<name>` 属性进入插件 logger；`host_log` 读取 guest 内存失败时
只记录一条宿主警告，不会 trap 插件。

---

## 7. 测试与最小模块

`plugin/wasm` 的测试在 `fixture_test.go` 中**手工拼装**最小 WASM 模块
（type/import/function/memory/export/code/data section + LEB128），不依赖
TinyGo、wat2wasm 或网络：

| 测试 | 覆盖 |
|------|------|
| `TestLoadAndHandle` | `New` + `alloc`/`handle` + `host_log` + 效果补齐 |
| `TestLoadAndInvokeThroughHost` | `Factory` → `Registry` → `Host.Start/Stop` 全链路 |
| `TestRejectsMalformedManifest` | process/native/错误 isolation/错误 API 版本 |
| `TestRejectsMissingOrBadExports` | 缺 memory/alloc/handle、签名不符 |
| `TestRejectsDeniedImport` | `wasi_snapshot_preview1` 被拒绝 |
| `TestMemoryLimitSurfaced` | 内存页超限 |
| `TestCallTimeoutAndClosedInstanceState` | 死循环超时 + 超时后实例关闭 |
| `TestTrapSurfaced` | `unreachable` trap |
| `TestResponseLimitsAndProtocol` | 响应超限、guest error、schema 错误、指针越界 |
| `TestRejectsUntrustedPlugin` | 信任策略 missing lockfile entry |
| `TestFactoryInstancesAreIndependent` | 每次 Setup 独立运行时 |
| `TestEventBridgeEmitsAndDoesNotBlock` | Host + engine 事件投递、效果提交、不 Block、未配置 kind 不投递 |
| `TestEventBridgeConfiguredKindsOnly` | `Options.Events` 只注册配置的 kind |
| `TestEventBridgeMapsEffectFieldsAndForcesChat` | Action/Target/Message 字段保留，chat 强制为事件会话 |
| `TestEventBridgeGuestErrorDoesNotStopLaterEvents` | guest error 返回 handler error，后续事件正常 |
| `TestParseEventKinds` | 默认列表、去重、未知 kind 拒绝 |

自己写测试时可以复用同样的思路，或把 `.wasm` 放进 `testdata/` 并在测试里
`os.ReadFile`。不要在 CI 中假设 TinyGo/wat2wasm 已安装。

---

## 8. 与 v1 的差异

| 项目 | v1 | v2 |
|------|----|----|
| 序列化 | TLV | JSON（`internal/jsonx`） |
| 导出名 | `plugin_init`/`plugin_handle`/`malloc` | `alloc`/`handle` |
| 返回值 | 多值优先，回退 i64 | 固定 i64 打包 |
| 宿主函数 | `remilia_host.log/storage_*` 等 | `host_log`/`host_now` |
| 配置 | v1 `Manager/Descriptor` | `plugin.Manifest` + `external_plugins` |
| 信任 | 无 | lockfile + ed25519（#239） |

v2 不提供 v1 WASM ABI 兼容层；v1 插件需要按本文重新编译。

---

## 9. 故障排查

| 现象 | 可能原因 | 处理 |
|------|----------|------|
| `process runtime not implemented (use wasm)` | manifest 声明了 `source: process` | 改为 `source: wasm` 并实现本文 ABI |
| `wasm: import denied` | 导入了 WASI/其他模块 | 改用 `wasm32-unknown-unknown` 或移除导入 |
| `wasm: missing required export` | 未导出 `memory`/`alloc`/`handle` | 检查编译参数与 `#[no_mangle]`/`export_name` |
| `wasm: export signature mismatch` | `handle` 返回类型不是 i64 | 按 ABI 改为 `(i32,i32)->(i64)` |
| `wasm: compile module ... over limit` | 模块 min 内存超过 `MemoryLimitPages` | 降低模块内存或提高 Options 上限 |
| `wasm: call timed out` | `handle` 死循环/阻塞 | 修复插件；重载插件恢复实例 |
| `wasm: trust verification failed` | 未签名/哈希漂移/缺 lockfile 条目 | 用 `cmd/plugin-sign` 重新签名并更新 `plugin.lock` |
| `wasm: invalid event kind` | `external_plugins[].events` 拼写错误 | 使用 `event.Kind` 常量名（如 `group_message`） |
| `external plugin ... is not readable` | `external_plugins[].path` 错误 | 构建模块或修正路径 |

相关文档：

- [插件供应链](SUPPLY_CHAIN.md)
- [v2 插件开发指南](../v2/plugin-development.md)
- [WASM 插件开发](wasm-plugin-development.md)
