# WASM 插件运行时（`plugin/wasm`）

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-20；实现 #186、#424、#676、#683）
> **适用版本**：ABI v1（请求/响应 `schema: 1`；#424 增补能力宿主函数与 operation）
> **最后更新**：2026-12-20

v2 通过 `plugin/wasm` 在 [wazero](https://wazero.io/) 纯 Go 沙箱中运行 WebAssembly
插件。wazero 不需要 cgo，也不依赖宿主操作系统的 WASM 运行时；插件与宿主共享
进程，但只能访问自己的线性内存和宿主显式注册的 `remilia_host` 函数。

**运行时选择**：只实现 WASM。`source: process` 会被
`plugin.Manifest.Validate` 和 `plugin.Registry.Register` 显式拒绝，错误为
`process runtime not implemented (use wasm)`。进程插件加载器不在 v2 的支持范围内，
也不再导出废弃的 process 来源/隔离枚举或哨兵（#679）。

---

## 1. Manifest 与能力模型（#424）

### 1.1 Manifest 要求

| 字段 | 要求 |
|------|------|
| `APIVersion` | `"v2"` |
| `Source` | `plugin.SourceWASM`（`"wasm"`） |
| `Isolation` | `plugin.IsolationSandbox`（`"sandbox"`） |
| `Name` | 非空，且在 Registry 中唯一 |
| `Capabilities` | `[]plugin.Capability`，**默认空 = 不授予任何能力** |
| `StateSchemaVersion` | 必须为 `0` 或省略；外部 WASM 插件不支持非零版本化状态迁移（#676，`>0` 显式拒绝） |

`SourceNative`/`SourceBuiltin` 仍走 Go 工厂（`IsolationInProc`）；把 Go 工厂
声明成 `wasm` 会在加载阶段失败。反之，WASM 文件也不能通过 builtin/native
注册路径执行。`Capabilities` 只对 WASM 沙箱运行时强制生效，不影响 builtin/native。

### 1.2 能力列表与默认拒绝

| 能力 | 字符串 | 授予后可用的宿主函数 |
|------|--------|----------------------|
| 状态 | `state` | `host_state` |
| 配置 | `config` | `host_config` |
| 定时器 | `scheduler` | `host_scheduler` |
| 审计 | `audit` | `host_audit` |
| 受控 HTTP | `http` | `host_http` |
| 媒体引用 | `media` | `host_media` |
| 国际化 | `i18n` | `host_i18n` |

能力名解析使用 `plugin.ParseCapability` / `plugin.ParseCapabilities`；未知或重复
能力名会让 `Manifest.Validate` / 配置校验失败。`external_plugins[].capabilities`
会写入加载器构造的 Manifest 并参与 `plugins.trust` 的 manifest 哈希/签名。

**未授予能力的调用**：宿主在读取/解析 guest 请求前直接拒绝，返回结构化错误：

```json
{"ok":false,"error":{"code":"capability_denied","capability":"state","message":"capability state is not granted"}}
```

状态码为 `HostStatusDenied (2)`；同时写入审计记录
`action=wasm.capability.denied`、`meta={"plugin":..., "capability":...}`，并累计
`wasm_events{category="capability_denied",capability="..."}` 指标与插件日志。
Go 侧可用 `errors.Is(err, wasm.ErrCapabilityDenied)` 分类。

> 旧的无能力声明 WASM 产物仍可加载，并继续使用 `host_log`/`host_now` 与
> event/command 基础效果，不会因为新增能力模型而破坏 #186 fixture。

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

即高 32 位是响应起始地址，低 32 位是响应字节数。`outLen == 0` 表示本次调用
不产生任何效果。宿主在调用返回后会校验 `outPtr + outLen` 是否落在当前线性内存
内，越界会返回 `wasm: invalid guest memory access`。

### 2.2 请求 operation

宿主写入 `alloc` 返回地址的请求为版本化 JSON：

```json
{"schema":1,"op":"event","event":{...}}
```

| `op` | 触发条件 | 附加字段 |
|------|----------|----------|
| `event` | 普通事件 | `event` |
| `command` | 事件正文是 `/` 前缀命令（`command.Parse` 解析成功） | `command: {name,args,flags,bool_flags,prefix}` |
| `timer` | 定时器（`scheduler` 能力）触发 | `timer: {id,kind,fired_at}`；`event.kind="synthetic"` |
| `proactive` | 宿主调用 `Plugin.HandleProactive(ctx, ev)` | `event`（基础上下文） |

`event` 字段与 `event.Event` 的 wire schema 一致（JSON 使用 `internal/jsonx`；
未知字段被忽略，缺失 `schema` 由宿主补成当前版本）。

`Plugin.Handle(ctx, ev)` 保持 #186 行为（`op=event`）；`HandleProactive` 用于
主动/跨会话效果；`HandlePluginEvent` 供 node/cluster 显式路由使用。

### 2.3 响应与效果身份

```json
{
  "schema": 1,
  "effects": [
    {
      "action": "send",
      "message": {"segments": [{"type": "text", "text": "pong"}]}
    }
  ],
  "error": "",
  "error_code": ""
}
```

- `schema` 必须等于 `1`，否则整次调用失败。
- `error` 非空时宿主返回 `wasm: guest returned error: <text>`（`errors.Is(err, wasm.ErrGuest)`），
  并丢弃全部 `effects`。可选 `error_code` 为宿主已知类型（如 `capability_denied`）
  时会同时包装对应 sentinel。
- `effects` 使用 `effect.Effect` 的 JSON 结构；每个效果可额外带
  `"proactive": true` 表示显式跨会话/主动目标（见下）。
- 宿主补齐并校验以下身份字段：

| 字段 | 规则 |
|------|------|
| `chat` | event/command 且非 proactive：强制为触发事件 `event.chat`（忽略 guest 填写，保持 #186 兼容）；timer/proactive operation 或 `proactive:true`：**必须显式提供 `chat.id`** |
| `ordinal` | 缺省（0）使用数组下标；负数报错；重复 ordinal 报错 |
| `dedup_key` | 空时生成 `MakeDedupKey(event.dedup_key, "wasm:<plugin>", ordinal)`；guest 填写但与规范值冲突 → 拒绝 |
| `shard_key` | 空时生成 `MakeShardKey(event.AccountRef(), chat.id)`；冲突 → 拒绝 |
| `reply_to` | 空时使用触发事件 `dedup_key`（timer 为合成事件 dedup key） |
| `id` | 空时复用补齐后的 `dedup_key`；重复 id → 拒绝 |
| `media_hash` | message/segment/forward segment 的 `media_hash` 必须是合法 sha256 引用（允许 `sha256:` 前缀），否则拒绝 |

补齐后执行 `effect.Effect.Validate`。任何 malformed/冲突效果都会让整次调用返回
`wasm: protocol error` 且**不返回部分效果**。timer 效果的合成事件在每次触发时
使用 fired_at 毫秒生成不同 base dedup key，避免周期性定时器被同一幂等键吞掉；
同一触发时刻的重复提交仍按 `dedup_key` 幂等。

### 2.4 宿主函数

guest 只能导入模块 `remilia_host`；WASI/其他模块一律在加载阶段返回
`wasm: import denied`。

#### 基础函数（无需能力）

| 导入 | 签名 | 说明 |
|------|------|------|
| `host_log` | `(level: i32, ptr: i32, len: i32) -> ()` | 读取 guest 内存并写入插件日志。`0=debug`、`1=info`、`2=warn`、`3=error`，其他值按 info；输出会脱敏已配置的 HTTP secret 并限制长度 |
| `host_now` | `() -> (i64)` | 当前 Unix 毫秒；`Options.Now` 或 Host 注入 Clock 可固定 |

#### 能力函数（需要对应 `Capabilities` 授权）

统一签名：

```
host_state|host_config|host_scheduler|host_audit|host_http|host_media|host_i18n
  (reqPtr: i32, reqLen: i32, outPtr: i32, outCap: i32) -> (i64)
```

返回值 `i64 = (status << 32) | written`：

- `status` 见下表；`written` 是写入 `outPtr` 的 JSON 字节数（≤ `outCap`）。
- `reqPtr/reqLen` 必须落在当前线性内存内；请求大小上限 64 KiB（若
  `ResponseSizeMax` 更小则取更小值）。超出返回 `status=3 limit_exceeded`。
- 宿主先检查能力授予，再解析请求；未授予能力时不会解析/记录 guest 请求内容。
- `outPtr/outCap` 必须落在内存内且 `outCap > 0`；响应受 `outCap` 与
  `ResponseSizeMax` 限制，超限返回 `status=3` 与精简 `limit_exceeded` JSON。
- 响应 JSON 为 `{"ok":true,"result":...}` 或
  `{"ok":false,"error":{"code":"...","capability":"...","message":"..."}}`。

状态码：`0 ok`、`1 invalid_argument`、`2 denied`（能力或策略拒绝）、
`3 limit_exceeded`、`4 not_found`、`5 conflict`、`6 canceled`、`7 unavailable`、
`8 internal`、`9 timeout`。错误码字符串包括 `capability_denied`、`invalid_argument`、
`limit_exceeded`、`not_found`、`conflict`、`canceled`、`timeout`、`unavailable`、
`denied`、`state_error`、`internal`。

#### `host_state`（能力 `state`）

请求：

```json
{"op":"get","namespace":"demo","key":"k"}
{"op":"put","namespace":"demo","key":"k","value":"v","ttl_ms":60000}
{"op":"cas","namespace":"demo","key":"k","old":"v1","new":"v2"}
{"op":"delete","namespace":"demo","key":"k"}
{"op":"list","namespace":"demo","prefix":"k","limit":100}
```

| op | result |
|----|--------|
| `get` | `{"value":"..."}`；不存在返回 `not_found` |
| `put` | `{"stored":true}`；`ttl_ms` 可选且必须 ≥0 |
| `cas` | `{"applied":true|false}`；`old` 缺省/nil 表示 key 不存在；`new` 必填；不匹配返回 `applied:false` 而非错误 |
| `delete` | `{"deleted":true}`（幂等） |
| `list` | `{"items":[{"key":"...","value":"..."}]}`；`limit` 默认 100、上限 1000；按 key 字节序；响应累计字节在构造/序列化前受 `ResponseSizeMax` 约束，超限返回 `limit_exceeded` 且不会先 materialize 全部大值 |

- 访问的是注入的账号 `state.Store`，宿主再叠加 `wasm/<accountKey>/<plugin>/` 前缀
  （node/cluster 无账号时为 `wasm/<plugin>/`），guest 的 `namespace` 在其下隔离；
  因此 guest 不能访问其他账号或其他插件/宿主 namespace。该前缀与 #650 的 native/builtin
  namespace 拥有权规则一致：native/builtin 未声明 namespace 时默认映射到
  `plugin/<plugin>/<namespace>`，显式声明后只能访问自身声明；任何越界访问返回
  `plugin.ErrStateNamespaceForbidden` 并写 `plugin.state.denied` 审计。
- 外部 WASM 插件只支持未版本化状态（`state_schema_version` 必须为 `0` 或省略，#676）：
  当前沙箱 ABI 没有状态迁移钩子，`state_schema_version > 0` 会在 Manifest 校验、
  `Registry.Register`/`Verify`、WASM 加载器、`external_plugins` 配置解析/`--check`/启动
  以及 pkgmgr 签名 manifest 材料化阶段显式拒绝（`plugin.ErrStateSchemaMigrationUnsupported`；
  WASM loader 同时返回 `wasm.ErrInvalidManifest`，pkgmgr 同时返回 `ErrIntegrity`）。
  拒绝发生在加载 guest、安装/升级制品或写入状态之前，已有磁盘状态字节保持不变且不会被
  静默重置；`host_state` 按原始字节存取。版本化状态与 `Descriptor.MigrateState` 迁移
  （#649）仅适用于内置/原生 Go 插件。详见 [v2 兼容性矩阵](../v2/compatibility.md)。
- 每次调用使用当前 `handle` 的调用 context（受 `CallTimeout` 与父 context 取消约束）；
  取消/超时返回 `canceled`/`timeout` 并让整次调用返回 `ErrCallTimeout`。
- 存储错误返回 `state_error`（不崩溃宿主，不影响后续调用）；CAS 语义沿用 v2 state
  后端契约。
- `namespace` 1..128 字节、`key` 1..512 字节、值上限 1 MiB，禁止控制字符。

#### `host_config`（能力 `config`）

请求 `{}` 或 `{"op":"get"}`；返回经 Host `ConfigSchema`/`plugins.<name>` 校验并
填充默认值后的配置对象。`wasm.Options.ConfigSchema` 会写入 Descriptor，由
`Registry.Register`/Host 在 `Setup` 前校验；`external_plugins[].config_schema` 可在
YAML 声明规则。配置在 Setup 时做 JSON 快照，guest 只能读取不能修改；未配置时返回 `{}`。
`ConfigTypeSecret`/`Secret:true` 字段值与键名启发式敏感配置值不会回显，快照与
`host_config` 结果中替换为 `[REDACTED]`（#915）。

#### `host_scheduler`（能力 `scheduler`）

请求：

```json
{"op":"every","id":"tick","interval_ms":1000}
{"op":"after","id":"once","delay_ms":500}
{"op":"cancel","id":"tick"}
{"op":"list"}
```

- `id` 仅允许 `[A-Za-z0-9_.-]`，1..64 字节；时长 >0 且上限 30 天；同实例重复 id 返回
  `conflict`；每实例同时注册的定时器上限 64 个，超限返回 typed `limit_exceeded`（#915）。
  `list` 返回 `{"timers":[{"id","kind","next","interval_ms"}]}`。
- 定时器注册到注入的 Host/账号 `scheduler.Scheduler`，job 名为
  `<plugin>/wasm-timer/<id>`，由 Host 生命周期与插件实例共同管理。
- 触发时宿主调用 guest `op=timer`（`timer.id/kind/fired_at`），将响应效果通过
  `Context.Emitter` 提交（正常 outbox 路径）；效果必须显式指定 `chat.id`。
- 无 scheduler 时返回 `unavailable`；Reload/Disable/Stop/超时/Close 都会停止本实例
  定时器并清理 job，旧实例不再收到触发。

#### `host_audit`（能力 `audit`）

请求：

```json
{"action":"plugin.probe","content":"...","user_id":"u1","chat_id":"c1","meta":{"k":"v"}}
```

写入 `plugin.AuditRecord`（账号由宿主补齐、时间为注入时钟；`action` 必填 ≤128，
`content` ≤1024，`meta` JSON ≤4096 字节）。写入前对所有字段与 meta 递归脱敏已配置
的 HTTP secret。无 audit sink（直接使用 `New` 且未设置 `Options.Audit`）返回
`unavailable`；经 Host 时沿用 `Context.Audit`（未启用 auditlog 插件时为安全空操作）。

#### `host_i18n`（能力 `i18n`）

请求：

```json
{"op":"t","locale":"en","key":"hello","args":["world"]}
{"op":"tdata","locale":"en","key":"welcome","data":{"name":"Alice"}}
```

返回 `{"text":"..."}`；使用注入的 `*i18n.Bundle` 的 `T`/`TData`。未配置 bundle 返回
`unavailable`；模板错误返回 `invalid_argument`。不暴露 locale 文件系统路径。

#### `host_media`（能力 `media`）

请求：

```json
{"op":"normalize","hash":"sha256:..."}
{"op":"stat","hash":"<sha256>"}
```

- `normalize`/`ref`：校验并归一化 64 位十六进制 sha256 引用，返回 `{"hash":"..."}`。
- `stat`：只返回媒体缓存元数据 `{hash,size,mime,name,exists}`，**不返回媒体字节**；
  无缓存或不存在分别返回 `unavailable`/`not_found`。
- 非法 hash 返回 `invalid_argument`。

#### `host_http`（能力 `http`）

默认禁用；只有 Manifest/配置显式授予 `http` 才可用。策略（`wasm.HTTPPolicy` /
`external_plugins[].http`）：

| 策略字段 | 默认 | 说明 |
|----------|------|------|
| `AllowedHosts` / `allowed_hosts` | 空（拒绝所有） | 精确匹配 host（小写，忽略末尾`.`）；带 `:port` 的条目精确匹配 `host:port`，不带的仅匹配 hostname；IPv6 可用 `[addr]:port` 或 `[addr]` |
| `AllowedSchemes` / `allowed_schemes` | `["https"]` | 仅支持 `http`/`https`；拒绝 URL userinfo |
| `AllowedMethods` / `allowed_methods` | `["GET"]` | 请求方法白名单（大写） |
| `AllowedHeaders` / `allowed_headers` | 空 | 允许 guest 设置的自定义请求头白名单；`Host`/`Content-Length`/`Transfer-Encoding`/`Connection` 等禁止 |
| `MaxRequestBytes` / `max_request_bytes` | 64 KiB | 请求体上限 |
| `MaxResponseBytes` / `max_response_bytes` | 256 KiB | 响应体读取上限（超限返回 `limit_exceeded`） |
| `Timeout` / `timeout` | 5s | 单次请求超时上限；请求 `timeout_ms` 只能缩小不能放大 |
| `Secrets` / `secrets` | 空 | secret 名 → 真实值；guest 只能引用名称 |
| `AllowPrivateNetworks` / `allow_private_networks` | `false` | 显式 opt-in 才允许回环/RFC1918/ULA/CGNAT/非元数据链路本地目标（#683）；已知云元数据、多播/未指定地址始终拒绝 |

请求：

```json
{
  "method":"GET",
  "url":"https://api.example.com/path",
  "headers":{"Accept":"application/json"},
  "body":"",
  "timeout_ms":2000,
  "auth":{"secret":"api_key","header":"Authorization","prefix":"Bearer "}
}
```

- 请求头 `auth`：宿主从策略 secrets 解析真实值并注入指定 header（默认
  `Authorization`，默认前缀 `Bearer `）；未知/未配置 secret 名称返回 `denied`。
- 拒绝策略（host/scheme/method/header/secret/IP 网络策略）返回 `status=denied`、错误码
  `denied`，不发起网络请求，并记录 `wasm.host.denied` 审计、日志与指标。
- SSRF/DNS rebinding 防护（#683/#915）：字面量 IP 主机与 DNS 解析返回的全部 IPv4/IPv6 地址
  都按 IP 策略校验；默认拒绝回环（`127.0.0.0/8`、`::1`）、RFC1918 私有地址、链路本地
  （`169.254.0.0/16`、`fe80::/10`）、ULA（`fc00::/7`）、CGNAT（`100.64.0.0/10`）、多播、
  未指定、保留/文档地址、IPv4-mapped IPv6、IPv4-compatible IPv6 与已知云元数据地址
  （`169.254.169.254`、`169.254.170.2`、`100.100.100.200`、`192.0.0.192`、`fd00:ec2::254`）。
  嵌入 IPv4 的 IPv6 形式（NAT64 `64:ff9b::/96` 与 local-use `64:ff9b:1::/48`、6to4
  `2002::/16`、Teredo `2001::/32`、IPv4-translated）会提取其 IPv4 目标并复用同一
  私网/元数据策略：公共嵌入目标仍可访问，私有/元数据嵌入目标按上述策略拒绝，显式
  `allow_private_networks: true` 也不会放行元数据目标。local-use NAT64 默认按 RFC 6052
  `/48` 布局提取，并兼容低 32 位嵌入形式（两种布局的嵌入目标都受同一策略约束）。
  解析在受控拨号器内完成：多条记录必须全部通过，任一非公网/元数据记录即整体拒绝；校验
  通过后使用字面量 IP（而非原始主机名）拨号以固定目标，防止验证与连接之间的 DNS
  rebinding；每次新建连接重新解析校验，连接池仅复用已校验连接。显式设置
  `allow_private_networks: true` 才允许回环/RFC1918/ULA/CGNAT/非元数据链路本地目标，
  已知云元数据与多播/未指定始终拒绝；不要在不可信第三方插件上开启该 opt-in。
  目标拒绝错误 unwrap 为 `wasm.ErrHostDenied`（guest 侧 `denied`）并带
  `wasm.ErrHTTPTargetDenied` 分类；错误消息不回显目标 IP、解析器内部地址或原始解析错误。
- 使用禁止环境代理与重定向跟随的客户端（3xx 原样返回，不跟随），避免重定向/代理
  绕过 allowlist；测试/回放可通过 `Options.HTTPClient` 注入 `HTTPDoer`（注入客户端会
  绕过默认受控拨号器的 IP 校验，只应用于受信任回放/测试）。确定性测试/嵌入可通过
  `Options.HTTPResolver` 注入主机名解析器、`Options.HTTPDialContext` 注入校验并固定
  IP 后的直连拨号钩子；默认客户端仍保持 allowlist/method/header/大小/超时/脱敏行为。
- 响应返回 `{status, headers, body}`；非 UTF-8 响应体使用 `body_base64`。响应头
  value、响应体与错误消息在返回 guest 前替换所有已配置 secret 值为 `[REDACTED]`；
  `host_log`、错误、审计、日志同样脱敏，真实 secret 不会进入 guest 可见结果或日志。
- 超时返回 `status=timeout`（`errors.Is(err, wasm.ErrHostTimeout)`），取消返回
  `canceled`，大小超限返回 `limit_exceeded`；这些策略拒绝/超限只影响本次调用，不关闭实例。

### 2.5 内存所有权

- 请求/能力调用请求写入 guest `alloc` 返回区域；能力响应写入 guest 提供的
  `outPtr/outCap` 缓冲。
- 响应区域由 guest 拥有；宿主在 `handle` 返回后立即复制再解析 JSON。
- `alloc` 可以返回固定地址（测试 fixture 就是这样做的），但必须保证请求不会
  越界；生产实现应维护简单的 bump/free 逻辑，避免覆盖响应或静态数据。

### 2.6 事件桥接与 scope 路由（#186 / #424）

`external_plugins` 配置的插件在 Host `Setup` 时注册 engine matcher（当
`plugin.Context.Engine` 非空）；`events` 为空时默认：

```
group_message, private_message, guild_message, interaction
```

可配置的事件类型为 `event.Kind` 的所有非 `unknown` 值。拼写错误会让配置校验/
启动失败（`wasm: invalid event kind`）。每个 kind 注册一个 matcher（ID 为
`wasm:<name>:<kind>`），**不调用 `Block()`**，因此其他插件仍会收到同一事件。

**scope 路由矩阵**：

| scope | 事件投递路径 | 说明 |
|-------|--------------|------|
| `account`（默认） | engine matcher → `Plugin.dispatch` | 每个账号独立实例；保持 #186 行为 |
| `node` | `Host.DispatchEvent`（`runtime.Config.EventDispatch` 显式路由） | 分发版账号 runtime 将事件交给 node Host；只调用实现 `plugin.EventReceiver` 的已加载实例 |
| `cluster` | 同上，指向当前 cluster leader Host | Leader 失租/切换后旧 Host 停止，不再收到事件 |

`Host.DispatchEvent` 按插件名排序分发，过滤 `events` 配置；普通 Go 插件被跳过；
Disable/Reload/Stop 后实例不在实例表中。node/cluster 外部插件通过 `host_*`
能力仍可使用 node/cluster Host 注入的 state/config/audit/i18n/media/scheduler
（分发版为 node/cluster Host 接线了内存 state 与独立 scheduler；node/cluster
Host 未注入 Emitter 时定时器效果提交会报 `emitter is not configured`，需要嵌入方
显式提供 Emitter；账号 scope 使用 runtime emitter 正常进入 outbox）。

处理流程：

1. engine/分发路径命中后用 context 调用 guest（受 `CallTimeout` 约束）。
2. 按响应顺序把每个效果提交到引擎/正常 emitter 路径：
   - `Action`、`Target`、`Message`（Segments/Markdown/ARK/Forward/Stream/Buttons/
     Embeds/Ephemeral/Duration 等）原样保留；
   - `Target` 非空使用带目标接口，否则普通发射；
   - event/command 且未标记 `proactive` 时 `chat` 固定为触发事件会话（#186）；
   - `effect.proactive=true` 或 timer/proactive operation 时可指定其他会话，宿主
     生成对应目标 chat 的 `shard_key` 与规范 `dedup_key`；
   - account engine 路径由引擎按 handler 身份重新生成最终身份，timer/node 分发
     路径直接使用补齐并校验后的身份，均进入正常 runtime/outbox。
3. guest `error` 或协议错误作为 handler error 返回，进入运行时错误/DLQ；不 panic、
   不影响后续事件；握手/调用超时只关闭受影响实例。
4. 单个响应多个效果按顺序尝试提交；某个 emitter 失败不阻止剩余效果，最终聚合错误。

---

## 3. 沙箱限制与 YAML 配置（#424）

| 限制 | 默认值 | YAML (`external_plugins[].limits`) | `wasm.Options` | 超限表现 |
|------|--------|-------------------------------------|----------------|----------|
| 线性内存 | 256 页（16 MiB） | `memory_limit_pages` | `MemoryLimitPages` | 编译/实例化失败（`ErrCompile`） |
| 单次调用超时 | 5s | `call_timeout` | `CallTimeout` | `ErrCallTimeout`；关闭/回收该实例 |
| 响应大小 | 1 MiB | `response_size_max` | `ResponseSizeMax` | `ErrResponseTooLarge`+`ErrLimitExceeded`；拒绝本次响应，不关闭实例 |
| `.wasm` 文件大小 | 50 MiB | `max_module_bytes` | `MaxModuleBytes` | `ErrModuleTooLarge`+`ErrLimitExceeded`；加载失败 |
| 并发调用 | 8 | `max_concurrency` | `MaxConcurrency` | `ErrConcurrencyLimit`+`ErrLimitExceeded`；立即拒绝多余调用，不关闭实例 |
| 导入白名单 | 仅 `remilia_host` | 固定 | 固定 | `ErrImportDenied` |
| 能力 | 全部拒绝 | `capabilities` | Manifest.Capabilities | typed `capability_denied` + 审计/指标 |

YAML 校验（`ParseConfig`/`--check`/`RegisterExternalPlugins`）会拒绝非法时长、
负大小、超过 wazero/运行时上限的页数/并发、非法 HTTP 策略等；零值使用安全默认。
`call_timeout` 超时/父 context 取消后，wazero 实例被关闭并立即回收 runtime、停止
该实例定时器，后续调用返回 `ErrClosed`，**仅影响该插件实例**，其他插件继续工作；
Host 重载/下一生命周期会创建全新实例。Host 启动阶段整个 Prepare 失败回滚仍遵循
Host 既有原子语义。

错误都可用 `errors.Is` 分类：

```go
switch {
case errors.Is(err, wasm.ErrCapabilityDenied): // 能力未授予
case errors.Is(err, wasm.ErrLimitExceeded):    // 限制超限（含下列具体错误）
case errors.Is(err, wasm.ErrModuleTooLarge):   // 模块过大
case errors.Is(err, wasm.ErrResponseTooLarge): // 响应过大
case errors.Is(err, wasm.ErrConcurrencyLimit): // 并发超限
case errors.Is(err, wasm.ErrCallTimeout):      // 超时/取消
case errors.Is(err, wasm.ErrCallFailed):       // trap
case errors.Is(err, wasm.ErrMemoryAccess):     // 指针越界
case errors.Is(err, wasm.ErrProtocol):         // JSON/schema/效果冲突
case errors.Is(err, wasm.ErrGuest):            // 响应 error 非空
case errors.Is(err, wasm.ErrHostDenied):       // HTTP 策略拒绝
case errors.Is(err, wasm.ErrHostTimeout):      // HTTP 超时
}
```

所有错误文本都带插件名；编译/实例化/导入错误还带 wazero 的原始原因；错误/日志
会脱敏 secret。

### 可观测性（#424）

- 每个实例提供 `Stats()` 快照：`calls/host_calls/capability_denied/timeouts/traps/
  limit_breaches/malformed/http_requests/http_denied/timer_fires` 与按能力统计。
- 经 `plugin.Context.Metrics` 注册 `remilia_v2_plugin_<name>_wasm_events` 计数器
  （labels `category`,`capability`）；无 Metrics 的嵌入模式仍保留 `Stats()`。
- 能力拒绝、HTTP 策略拒绝、超时、trap、限制超限均写日志并更新计数；HTTP 拒绝还会
  写 `wasm.host.denied` 审计；secret 在日志、错误、审计、guest 结果、`HostCallObserver`
  的请求/响应/错误以及 harness RunResult/CLI JSON 中统一脱敏（含 JSON 与 URL 转义形态，
  覆盖 effect 全部字符串字段/嵌套 segment/button/embed/forward/card/ARK/template/extra
  与审计 account；配置/产物 reload（含 `Session.ReloadConfig`/`ReloadArtifact` 与
  `DevSession.Reload`）会累积保留旧+新 secret 模式以脱敏保留状态、旧观察与
  `DevSession.StateSnapshot`，CLI `run_error` 文本同样脱敏，#915）。

---

## 4. 生命周期

```
Factory(path, manifest, opts)
  ├─ 读取 .wasm，校验大小
  ├─ 校验 manifest（v2 + wasm + sandbox + capabilities）
  ├─ 配置了 plugins.trust 时 Registry.Verify(manifest, artifact)
  └─ CompileModule + ABI 静态检查（不实例化，不执行 start 段）
        ↓
Descriptor.Setup（每个 Host 实例化一次）
  ├─ 新建 wazero.Runtime（独立内存）
  ├─ 实例化 remilia_host（基础 + 能力宿主函数）
  ├─ 实例化 guest，缓存 alloc/handle
  ├─ 捕获 Context 中的 account/state/scheduler/audit/i18n/media/emitter/clock/metrics
  └─ Context.Engine 非空时按 events 注册 matcher
        ↓
engine / Host.DispatchEvent / timer ➜ Plugin.Handle*  ← 并发受控，内部串行
        ↓
Descriptor.Teardown / Plugin.Close（幂等）
  └─ 停止定时器、关闭 HTTP 空闲连接、关闭 wazero.Runtime 与模块
```

- **Factory 不执行 guest**：`remilia --check` 不运行 start 段。
- **每次 Setup 都是新运行时**：node/cluster/account Host 各自独立内存，互不影响。
- **matcher 生命周期**：Setup 分组内注册；Host Reload/Disable/失败回滚 `RemoveGroup`
  清理，不会留下旧实例继续收事件。
- **Reload**：Descriptor.Reload 为 nil，Host 走 Teardown + Setup；旧实例关闭并
  停止定时器，状态不会跨 reload 保留（state.Store 数据仍在）。
- **Teardown/Close**：停止本实例定时器（`RemoveByPrefix(name+"/wasm-timer/")`）、
  清理 HTTP idle 连接、关闭 runtime；`*Plugin.Close` 幂等；超时关闭路径也会立即
  停止定时器并释放 runtime。Host 的 Disable/Reload/Stop 会在调用 Teardown/Deactivate
  前关闭该插件的 Bus 订阅并等待在途 handler 退出，旧实例不会在销毁后继续收到事件
  （#608）；外部插件/Manifest 名称使用共享标识符规则（首字符 ASCII 字母/数字，仅
  `A-Za-z0-9._-`，禁止 `..`，保留 `trust`/`registry`，#609）。
- 直接嵌入：`wasm.New(ctx, path, manifest, opts)` 可传入 `Options` 直接提供
  config/state/scheduler/emitter/i18n/media/audit/account 等依赖；需要 engine
  matcher 或显式 Host 生命周期时使用 `Factory`/`Load` + `plugin.Host`。

---

## 5. 信任与供应链

加载器**不绕过** #239 的信任门禁：

1. `Registry.Register` 校验 Manifest 时，如果配置了信任策略，会按 lockfile
   固定项检查 name/version/source/manifest 哈希（`Capabilities` 也是 Manifest
   字段，能力变更会改变 manifest 哈希，必须重新签名）。
2. `wasm.Factory`/`Load`/`New` 在**编译 guest 之前**，如果
   `Options.Registry` 指向配置了策略的 Registry，会调用
   `Registry.Verify(&Descriptor{Manifest}, artifact)`，同时校验 `.wasm` 的
   `artifact_sha256` 与签名。
3. 未传 `Options.Registry` 表示调用方自行负责验证；生产 wiring 不要这样做。

配置了 `plugins.trust` 就没有“仅警告”模式：未签名/哈希不符的 WASM 插件会让启动
失败。签名流程见 [SUPPLY_CHAIN.md](SUPPLY_CHAIN.md)。
[PACKAGE_MANAGER.md](PACKAGE_MANAGER.md)。

分发版配置示例：

```yaml
external_plugins:
  - name: weather
    path: ./plugins/weather.wasm
    version: 1.0.0
    scope: account
    events: [group_message, private_message]
    capabilities: [state, config, scheduler, audit, http, media, i18n]
    config_schema:
      - {key: greeting, type: string, required: true}
      - {key: limit, type: int, default: 3}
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
      allowed_headers: [Accept, Content-Type]
      max_request_bytes: 65536
      max_response_bytes: 262144
      timeout: 5s
      # allow_private_networks: false  # 显式 opt-in 才允许回环/私有目标；默认拒绝
      secrets:
        api_key: "${WEATHER_API_KEY}"

plugins:
  weather:
    greeting: "hello"
  trust:
    keys:
      - id: deploy-2026
        public_key: "base64-ed25519-public-key"
    lockfile: plugin.lock
    require_signature: true
```

`external_plugins` 的 `name/version/scope/capabilities` 组成加载器 Manifest；
`source` 固定为 `wasm`、`isolation` 固定为 `sandbox`。version 默认 `0.0.0`，scope
默认 `account`。`state_schema_version` 必须省略或为 `0`（>0 在配置 `--check`/注册/
WASM 加载/pkgmgr 安装更新阶段被显式拒绝，#676）。加载失败（文件缺失、编译失败、
ABI 不符、限制非法、信任校验失败、非法 state_schema_version）会中止启动并包含
插件名/路径。`path` 按进程工作目录解析。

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

能力宿主函数声明示例：

```rust
#[link(wasm_import_module = "remilia_host")]
extern "C" {
    fn host_log(level: i32, ptr: u32, len: u32);
    fn host_now() -> i64;
    fn host_state(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_config(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_scheduler(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_audit(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_http(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_media(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
    fn host_i18n(req_ptr: u32, req_len: u32, out_ptr: u32, out_cap: u32) -> u64;
}
```

`wasm32-unknown-unknown` 不会引入 WASI 导入。`wasm32-wasip1` 产物通常导入
`fd_write`/`proc_exit` 等函数，会被本运行时拒绝；Go/TinyGo WASI 产物同理。

### 6.2 C

```c
#include <stdint.h>

__attribute__((export_name("alloc")))
uint32_t alloc(uint32_t size) { (void)size; return 2048; }

static const char resp[] = "{\"schema\":1,\"effects\":[]}";

__attribute__((export_name("handle")))
uint64_t handle(uint32_t ptr, uint32_t len) {
  (void)ptr; (void)len;
  return ((uint64_t)4096 << 32) | (sizeof(resp) - 1);
}
```

```bash
clang --target=wasm32 -nostdlib -Wl,--no-entry -Wl,--export-memory -o plugin.wasm plugin.c
```

### 6.3 日志

```c
__attribute__((import_module("remilia_host"), import_name("host_log")))
void host_log(int32_t level, int32_t ptr, int32_t len);
```

日志进入插件 logger；`host_log` 读取 guest 内存失败时只记录宿主警告，不 trap。
经 Host 注入的 logger 已带 plugin/scope 属性，直接 `New` 使用自定义 logger 时宿主
补 `plugin=<name>`。所有日志输出都会脱敏已配置 secret。

---

## 7. 测试与最小模块

外部插件作者可使用 `remilia plugin new/dev/test/inspect`、`plugin/wasm/sdk`（纯 Go guest SDK 模块
构建器）与 `plugin/wasm/harness`（确定性本地 harness/fixture 测试）；`wasm.Options.HostCallObserver`
提供每次 guest→宿主函数调用的观察记录（函数、能力、脱敏后的请求/响应 JSON、状态码/错误），供 harness 与
测试断言使用；请求/响应/错误与 harness RunResult（含全部 effect 字段、审计与 CLI JSON）
不会包含当前或 reload 前已配置的 secret（#915）。详见
[WASM 插件开发指南](wasm-plugin-development.md) 的 #425 章节。

`plugin/wasm` 测试在 `fixture_test.go` 中手工拼装最小 WASM 模块（LEB128 +
section + 能力宿主调用/请求日志模式），不依赖 TinyGo/wat2wasm/网络：

| 测试 | 覆盖 |
|------|------|
| `TestLoadAndHandle` / `TestLoadAndInvokeThroughHost` | 基础 ABI、`host_log`、效果补齐、Host 启停 |
| `TestRejectsMalformedManifest` / `TestRejectsMissingOrBadExports` / `TestRejectsDeniedImport` | manifest（含 process 拒绝）、导出/导入校验 |
| `TestMemoryLimitSurfaced` / `TestLimitErrorsAreTypedAndConfigValidated` | 内存页/模块大小/响应/并发限制与 typed 错误 |
| `TestCallTimeoutAndClosedInstanceState` / `TestTimeoutIsolatesOnlyAffectedInstance` | 超时关闭实例且不影响其他插件 |
| `TestTrapSurfaced` / `TestResponseLimitsAndProtocol` | trap、响应超限、guest error、schema、越界 |
| `TestCapabilityDefaultDenyAllWithAuditAndMetrics` / `TestCapabilityGrantOnlyDeclared` | 能力默认全拒绝、按声明授予、审计/指标/日志 |
| `TestStateHostScopedOperations` / `TestStateHostCrossAccountAndPluginIsolation` | 状态 CRUD/CAS/List、namespace/账号/插件隔离 |
| `TestStateHostCancellationStopsOperationWithoutCommit` / `TestStateHostStoreErrorIsTypedAndInstanceSurvives` | 取消/超时/无部分提交、后端错误 typed/实例存活 |
| `TestConfigAuditI18nMediaCapabilitiesThroughHost` / `TestConfigSchemaValidationRunsBeforeWASMInvocation` | 校验配置读取、审计写入、i18n、媒体引用、Schema 校验 |
| `TestHTTPCapabilityPolicyAllowlistLimitsAndSecretRedaction` / `TestHTTPCapabilityTimeoutIsTyped` | HTTP allowlist/限额/secret 脱敏/不跟随重定向/超时 |
| `TestProactiveEffectsIdentityAndEnginePath` / `TestHandleProactiveRequiresDestinationChat` / `TestMalformedOrConflictingEffectsRejected` | proactive/跨会话、身份补齐、冲突/畸形拒绝、无部分效果 |
| `TestCommandOperationRequestMetadata` / `TestSchedulerCapabilityTimersFireAndStopOnReload` | command op 元数据、timer 注册/触发/身份/reload 停止 |
| `TestConcurrencyLimitRejectsOnlyExcessCallAndKeepsInstance` | 并发上限拒绝、不关闭实例、指标/日志 |
| `TestNodeAndClusterScopeEventDispatch` / `TestAccountScopeEngineBridgePreservesFixtureBehavior` | node/cluster 显式路由、Disable/Enable/Stop、#186 兼容 |
| `TestWasmMetricsRegisteredInHostExtensions` | 指标注册与 Collect 样本 |
| `TestWasmTrustPolicyCheckedBeforeInstantiation` / `TestWasmModuleSizeAndPathLimits` / `FuzzWASMProtocolJSON` / `FuzzParseEventKindsList` | 信任、模块限制、协议/fixture fuzz |
| `TestHostCallObserverRedactsConfigAndPayloadSecrets915` / `TestHostCallObserverRedactsErrorSecrets915` / `TestHarnessRunResultRedactsSecrets915` / `TestHarnessRunResultRedactsAllEffectStringFields915` / `TestHarnessSecretRotationAccumulatesRedactionAcrossReloads915` / `TestDevSessionReloadAccumulatesSecretRedaction915` / `TestPluginDevJSONRedactsEffectSecrets915` | observer/harness/配置快照/全部 effect 字段/DevSession reload/StateSnapshot/CLI JSON secret 脱敏与累积轮换 |
| `TestHTTPSSRFEmbeddedIPv6PolicyMatrix915` / `TestHTTPAllowlistBracketedIPv6Forms915` / `TestHTTPSSRFEmbeddedIPv6AndBracketedAllowlistEndToEnd915` | NAT64/6to4/Teredo/mapped SSRF 策略与 bracketed IPv6 allowlist |
| `TestHostStateListEnforcesCumulativeResponseLimit915` / `TestHostSchedulerTimerCapEnforced915` | state 累计响应字节上限与每插件定时器上限 |

变异/故障注入红绿证据记录在 [`docs/v2/mutation-validation.md`](../v2/mutation-validation.md)。

---

## 8. 与 v1 的差异

| 项目 | v1 | v2 |
|---|---|---|
| 序列化 | TLV | JSON（`internal/jsonx`） |
| 导出名 | `plugin_init`/`plugin_handle`/`malloc` | `alloc`/`handle` |
| 返回值 | 多值优先，回退 i64 | 固定 i64 打包 |
| 宿主函数 | `remilia_host.log/storage_*` 等 | `host_log`/`host_now` + 7 个能力函数 |
| 能力 | 宿主约定/全局可用 | 默认全拒绝，Manifest/配置显式授予 |
| 配置 | v1 `Manager/Descriptor` | `plugin.Manifest` + `external_plugins`（含 limits/http/config_schema） |
| 信任 | 无 | lockfile + ed25519（#239），能力变更需重新签名 |

v2 不提供 v1 WASM ABI 兼容层；v1 插件需要按本文重新编译。

---

## 9. 故障排查

| 现象 | 可能原因 | 处理 |
|------|----------|------|
| `process runtime not implemented (use wasm)` | manifest 声明 `source: process` | 改为 `source: wasm` 并实现本文 ABI |
| `wasm: capability denied` / `capability_denied` | 调用未授予能力的宿主函数 | 在 Manifest / `external_plugins[].capabilities` 显式授予；检查审计 `wasm.capability.denied` |
| `wasm: invalid host request` / `invalid_argument` | JSON 参数、namespace/key、URL/header/secret 名称非法 | 按宿主函数请求 schema 修正 |
| `wasm: host request denied` / `denied` | HTTP host/scheme/method/header/secret 策略拒绝 | 检查 `http.allowed_*` 与 `secrets`；查看 `wasm.host.denied` 审计/日志 |
| `wasm: limit exceeded` / `limit_exceeded` | 模块/响应/请求/并发/HTTP 大小或定时器上限 | 调整 `limits`/HTTP 策略或减小负载；查看 `wasm_events` 指标 |
| `wasm: concurrency limit exceeded` | 同实例并发超过 `max_concurrency` | 提高限制或减少并发；超限只拒绝本次调用，实例不关闭 |
| `wasm: call timed out` | `handle`/host 调用超过 `call_timeout` 或 context 取消 | 修复插件；实例已回收，需重载恢复 |
| `wasm: guest returned error` | guest 响应 `error` 非空 | 查看错误文本（secret 已脱敏） |
| `wasm: protocol error` | schema/effect 冲突（dedup/shard/ordinal/id）或非法 media hash | 按 §2.3 修复效果身份或媒体引用 |
| `wasm: import denied` | 导入 WASI/其他模块或未提供宿主函数 | 使用 `wasm32-unknown-unknown` 并只导入 §2.4 函数 |
| `wasm: missing required export` / `export signature mismatch` | 导出不全/签名不符 | 检查编译参数与 `alloc`/`handle` 签名 |
| `wasm: compile module ... over limit` | 模块 min 内存超过 `memory_limit_pages` | 降低模块内存或提高限制 |
| `wasm: trust verification failed` | 未签名/哈希漂移/缺 lockfile（含能力变更） | 用 `cmd/plugin-sign` 重新签名并更新 `plugin.lock` |
| `wasm: invalid event kind` | `external_plugins[].events` 拼写错误 | 使用 `event.Kind` 常量名（如 `group_message`） |
| `external plugin ... is not readable` | `external_plugins[].path` 错误 | 构建模块或修正路径 |
| node/cluster 插件收不到事件 | 未通过 `Host.DispatchEvent`/`EventDispatch` 接线，或事件 kind 不在 `events` | 检查分发版 runtime 路由与 `events` 配置；account scope 走 engine matcher |

相关文档：

- [插件供应链](SUPPLY_CHAIN.md)
- [WASM 插件开发](wasm-plugin-development.md)
- [v2 插件开发指南](../v2/plugin-development.md)
- [v2 插件 API 参考](../v2/plugin-api.md)
- [v2 变异与故障注入验证规范](../v2/mutation-validation.md)
