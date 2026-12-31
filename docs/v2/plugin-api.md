# v2 插件 API 参考

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文只列插件作者最常用的 v2 符号；稳定性等级与完整包清单见 [v2 API 稳定性承诺](api-stability.md)（本文常用入口默认 Extension API；`plugin/` 源码为最终签名参考，外部插件不应导入 `internal/`）。

## plugin.Manifest

```go
type Manifest struct {
    APIVersion   string
    Name         string
    Version      string
    Description  string
    Scope        Scope
    Source       SourceKind
    Isolation    Isolation
    Deps         []string // 必选依赖，支持 "name@>=1.2.0"
    OptionalDeps []string // 可选依赖，缺失/禁用不阻塞
    Capabilities []Capability // 显式能力授予（state/config/scheduler/audit/http/media/i18n），默认空
    // StateNamespaces / RebuildableStateNamespaces：插件拥有的状态 namespace（#650）；
    // 未声明时默认映射到 plugin/<name>/<namespace>。
    StateNamespaces            []string
    RebuildableStateNamespaces []string
    // StateSchemaVersion：0 = 未版本化遗留；>0 = 版本化运行时状态 JSON 记录
    // （#649，仅 builtin/native；WASM/外部插件必须为 0，#676）。
    StateSchemaVersion int
}
```

`Validate()` 校验 name/scope/source/isolation 组合、依赖语法与能力名（重复/未知能力会被拒绝）。`Name` 使用 `plugin.ValidatePluginName` 共享标识符规则（1..100 字节，首字符 ASCII 字母/数字，其余只允许字母/数字/`_`/`.`/`-`，拒绝 `/`、`\`、`:`、控制字符、`..`、前导 `.`/`-`/`_` 与保留名 `trust`/`registry`）；`external_plugins[]`、pkgmgr 索引/状态、scaffold 与 pluginlint 复用同一规则（#609）。`SourceBuiltin`/`SourceNative` 必须是 `IsolationInProc`；`SourceWASM` 必须是 `IsolationSandbox`；`source: process` 会被显式拒绝（`process runtime not implemented (use wasm)`；不导出已废弃的 process 枚举/隔离值/哨兵，#679）。`APIVersion` 必须严格等于 `plugin.APIVersion`（`"v2"`），builtin/native/WASM/pkgmgr/harness 一致执行（#652），拒绝空/`v1`/未来版本/大小写与空白变体；`StateSchemaVersion < 0` 始终拒绝，`SourceWASM` 声明 `StateSchemaVersion > 0` 返回 `plugin.ErrStateSchemaMigrationUnsupported`（#676）。完整矩阵见 [v2 兼容性矩阵](compatibility.md)。

状态 namespace 声明校验规则：名称匹配 `^[a-z][a-z0-9._-]{0,63}$`，不得使用核心保留 namespace（`fsm`/`fsm-end`/`scheduler`/`qos`/`state`/`cache`/`rebuildable`/`plugin`/`wasm`/`connector`/`identity`/`permission-import`/`doctor` 及其前缀；`qos` 为框架持久化配额状态保留，#673），同一 Manifest/注册表不得重复或跨插件冲突；Manifest 校验、Registry.Register、pluginlint 与 Host `Context.State` 拥有权视图一致拒绝，声明/未声明访问 `qos` 都返回 `plugin.ErrStateNamespaceForbidden` 并写 `plugin.state.denied` 审计。内置插件保留既有 namespace（如 `permission`、`ai.session`、`ai.policy`、`ai.budget`、`ai.kb`、`ai.quota`）。

依赖校验与 doctor/`Host.Prepare` 一致（#610）：`Deps` 必选依赖缺失、同 scope 禁用、scope 方向非法、版本约束不满足或必选依赖成环导致启动失败；`OptionalDeps` 缺失或被禁用允许启动，但存在且同 scope 时版本约束/scope 仍被校验。`remilia doctor --online` 先解析外部密钥引用再探测平台/对象存储，解析失败时不发送探测请求（#550）。

能力类型与解析：

```go
type Capability string
const (
    CapabilityState     Capability = "state"
    CapabilityConfig    Capability = "config"
    CapabilityScheduler Capability = "scheduler"
    CapabilityAudit     Capability = "audit"
    CapabilityHTTP      Capability = "http"
    CapabilityMedia     Capability = "media"
    CapabilityI18N      Capability = "i18n"
)
func ParseCapability(raw string) (Capability, error)
func ParseCapabilities(values []string) ([]Capability, error)
func (m Manifest) HasCapability(c Capability) bool
func (m Manifest) CapabilitySet() map[Capability]bool
```

能力默认全部拒绝，仅对 WASM 沙箱运行时强制生效；builtin/native 插件不受影响。`external_plugins[].capabilities` 会写入 `Manifest.Capabilities` 并参与 `plugins.trust` 的 manifest 哈希/签名。

## 事件路由扩展（#424）

```go
// 可选由插件实例实现：node/cluster Host 显式分发事件到外部插件。
type EventReceiver interface {
    HandlePluginEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error
}
type EventDispatcher interface {
    DispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error
}
func (h *Host) DispatchEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error
```

- account scope 的 WASM 插件仍通过 engine matcher 接收事件（#186 兼容）；node/cluster scope 由 `Host.DispatchEvent` 显式分发，未实现 `EventReceiver` 的普通 Go 插件被跳过。
- `HostConfig.EventDispatcher` 不存在于插件层；分发入口由分发版在账号 runtime 的 `EventDispatch` 钩子中接到 node/cluster Host。`Host.DispatchEvent` 与 `runtime.Config.EventDispatch` 均可单独测试/嵌入。
- 分发按插件名排序，单实例错误聚合返回且不阻止其他实例；Disable/Reload/Stop 后实例不在表中，不再收到事件。

## plugin.Descriptor / Factory

```go
type Descriptor struct {
    Manifest     Manifest
    ConfigSchema   []ConfigField
    ValidateConfig func(map[string]any) error // 可选：schema 校验后的无 IO 语义校验（#440）
    MigrateState   StateMigrateFunc           // 可选：旧 schema 状态记录迁移钩子（#649，仅 builtin/native）
    Setup          func(*Context) (any, error)
    Activate       func(*Context) error
    Deactivate     func(*Context) error
    Teardown       func(*Context) error
    Reload         func(prev any, ctx *Context) (any, error)
}

type Factory func() *Descriptor
```

`MigrateState`（#649）在 `Manifest.StateSchemaVersion > 0` 时启用：`Context.State.Get/List` 遇到旧版本记录会调用 `func(ctx context.Context, req plugin.StateMigration) ([]byte, error)`，其中 `req` 含逻辑 `Namespace`/`Key`、`FromVersion`、`ToVersion` 与 `Raw` 副本。钩子必须返回带 `schema_version == ToVersion` 的 JSON 对象；Host 校验结果后以 CAS 写回并重试并发竞争。钩子返回错误、结果非法、未来版本、无钩子或 JSON 损坏时分别返回 `plugin.ErrStateSchemaIncompatible`/`plugin.ErrStateSchemaCorrupt`，并保留原始字节。`Registry.Register` 拒绝 `MigrateState != nil` 但 `StateSchemaVersion <= 0` 的组合；`Put`/`CAS` 写入记录必须带当前 `schema_version`。`MigrateState` 与 `StateSchemaVersion > 0` 仅支持 builtin/native（inproc Go）插件；外部 WASM guest 没有迁移导出 ABI，因此 `SourceWASM` 的非零 schema 在 `Manifest.Validate`/`Registry.Register`/`wasm.Factory`/pkgmgr materialize/`external_plugins` 配置解析与 `--check` 阶段统一以 `plugin.ErrStateSchemaMigrationUnsupported` 拒绝（#676），不加载 guest、不触碰既有状态字节；WASM 状态固定走 schema `0` 的原始字节语义。

写入/删除侧的未来版本保护（#674）：当 `Manifest.StateSchemaVersion = N > 0` 且目标 key 已存在 `schema_version > N` 的记录时，`Get`/`List` 以及 `Put`/`CAS`/`CASWithTTL`/`Delete`/`DeleteIf` 全部返回 typed `plugin.ErrStateSchemaIncompatible`，存储字节与 TTL 保持不变（即使 `CAS`/`DeleteIf` 的 `old` 传入未来版本字节也不会匹配覆盖）；已存在损坏记录同样 fail closed 返回 `ErrStateSchemaCorrupt`。`N=0` 保持未版本化原始 `Put`/`Delete` 语义；当前版本 N 与 legacy 0 的读迁移/显式 CAS/`Put`/`Delete` 路径继续工作。官方后端通过 `TTLCAS`/`CondDelete` 条件操作关闭并发窗口；`Put` 与未实现 `CondDelete` 的自定义后端使用读取校验后写入，存在文档化残余窗口（升级/降级期间不要混用旧/新 schema 写入者）。

- `Setup` 返回插件实例（`any`），可被其他插件通过依赖解析使用。
- `Bus` 订阅按订阅顺序同步投递；退订函数幂等且并发安全，退订/`closeOwner` 返回后即使
  `Publish` 已捕获快照也不会再调用该订阅的 handler（#608）。Host 在 `Disable`/`Reload`/
  `Stop` 的 `Teardown`/`Deactivate` 前关闭并等待在途 Bus handler 退出，避免旧实例销毁后
  继续收到事件；handler 内同步退订自身或触发 Host 停用不会自锁。
- `Setup` 在 standby 也会执行；`Activate` 只在拿到租约后执行。
- `Factory` 每次返回新 Descriptor；不得捕获共享可变状态。
- `ConfigSchema` 非空时，Host 在 `Setup` 前用 `plugin.ValidateConfig` 校验 `plugins.<name>`（未知键/类型/必填），并把填好默认值的新 map 放入 `Context.Config`；`plugins.<name>.enabled` 是保留键。
- `ValidateConfig` 可选钩子（#440）在 `ConfigSchema` 通用校验通过后执行，输入是填充默认值后的配置副本；必须无 IO、无副作用，返回带配置路径的错误。Host Setup 与 `remilia --check`（`Registry.ValidatePluginConfigs`）共用该钩子，供 `builtin/workflow` 校验嵌套规则文档。
- `Reload` 可选：原地重载并返回替换实例；返回 error 时保留旧实例，matcher/定时器/Bus 订阅保留。Host 在调用原地 Reload 前会重新执行该插件的最新 `ConfigSchema` + `ValidateConfig`；校验失败直接返回且旧实例/旧配置不变（#440）。

## plugin.ConfigSchema / ValidateConfig

### 类型化配置（#793）

```go
func SchemaFor[T any]() ([]ConfigField, error)
func MustSchemaFor[T any]() []ConfigField
func DecodeConfig[T any](raw map[string]any) (T, error)
```

- 从 Go 结构体导出字段派生 `ConfigSchema`：键取 `yaml` 标签、其次 `json`、否则 `snake_case` 字段名；`plugin:"-"`/`yaml:"-"` 跳过；支持 `string`/整数/`float32|64`/`bool`/`time.Duration`/`[]string`/`any` 与指向标量的指针。
- `plugin` 标签（`;` 分隔）：`required`、`secret`、`file_path`、`must_exist`、`description=...`、`default=...`、`enum=a,b`、`pattern=...`/`regex=...`、`min=...`/`max=...`、`required_if=<key>:<op>[:<value>]`、`when=<key>:<op>[:<value>]`；`required` 与 `default` 不可同时使用。
- `SchemaFor` 校验结构体/标签并返回错误（`MustSchemaFor` 在 Descriptor 字面量中 panic 包装错误）；`DecodeConfig` 用同一 schema 执行 `ValidateConfig` 语义（保留键 `enabled` 容忍、默认值、类型转换、secret 脱敏）并解码为 `T`；与 `ValidateConfig`/`Registry.ValidatePluginConfigs`/Host Setup/Reload 接受/拒绝一致。详见 [类型化配置](plugin-config.md)。

### 显式 ConfigSchema

```go
type ConfigField struct {
    // #425 新增（均可选）：
    Enum       []string
    Pattern    string
    Regex      string
    Min        *float64
    Max        *float64
    Secret     bool
    MustExist  bool
    RequiredIf *ConfigCondition
    When       *ConfigCondition
    Key         string
    Type        string // string | int | float | bool | duration | string_list | secret | file_path | any
    Required    bool
    Default     any
    Description string
}

func ValidateConfig(schema []ConfigField, raw map[string]any) (map[string]any, error)
```

- 类型常量：`ConfigTypeString`、`ConfigTypeInt`、`ConfigTypeFloat`、`ConfigTypeBool`、`ConfigTypeDuration`、`ConfigTypeStringList`、`ConfigTypeSecret`、`ConfigTypeFilePath`、`ConfigTypeAny`（空串等价 `any`）。
 - #425 扩展字段：`Enum []string`、`Pattern`/`Regex`、`Min`/`Max *float64`（数值/字符串 rune 长度/列表长度，闭区间）、`Secret bool`、`MustExist bool`（file_path）、`RequiredIf *ConfigCondition`、`When *ConfigCondition`；`ConfigCondition{Key, Op, Value, Values}` 支持 `equals`/`not_equals`/`in`/`not_in`/`non_empty`/`empty`。`ConfigField.IsSecret()` 判定脱敏字段；错误/日志不回显 secret 值。`plugin.ConfigSecretsWithSchema`/`ConfigSchemaSecrets`/`ConfigSecrets` 供控制面与扩展会话收集声明/启发式凭据值（#606）。详见 [v2 插件开发指南](plugin-development.md) 与 [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)。
- 未声明的键报错（未知键）；`null` 等价缺失（`Required` 报错，否则填 `Default`）；已知键按类型归一化（如整数值 float → int、`[]any` → `[]string`）；`ConfigTypeInt` 仅在平台 `int` 精确范围内接受整数值 float（含 `MinInt`，`>= 2^(bits-1)` 等越界值拒绝而不回绕）；`ConfigTypeFloat` 拒绝 `NaN`/`±Inf`（无论是否声明 `Min`/`Max`），只接受有限浮点与整数归一化结果。
- `ValidateConfig` 不修改 `raw`，返回独立 map；schema 定义非法（重复键、未知类型、`Required`+`Default`、默认值类型不符）会在 `Registry.Register` 阶段被拒绝。
- Host 校验（`validatePluginConfig`）、`--check` 与原地 Reload 前的配置快照复用同一规则；`Registry.ConfigSchema(name)` 可查询已注册 schema，`Registry.ValidatePluginConfigs` 同时执行已注册的 `ValidateConfig` 钩子。
- 插件配置中的字符串字段支持密钥引用 `secret:<provider>/<name>[@<version>]`：Host 收到的
  `Context.Config` 已是解析后的值；解析值、插件敏感配置键值与注册表 token 会从日志、
  admin API、doctor 与审计中脱敏，插件不应自行打印或持久化凭据。详见
  [密钥引用与信封加密](../04-operations/SECRETS.md)。

## plugin.Registry

| 方法 | 说明 |
|---|---|
| `NewRegistry() *Registry` | 创建空注册表 |
| `Register(Factory) error` | 调用一次工厂校验 Manifest 与 ConfigSchema；重名/非法组合报错 |
| `Names() []string` | 排序后的插件名 |
| `Manifest(name) (Manifest, bool)` | 查询已注册 Manifest |
| `ConfigSchema(name) ([]ConfigField, bool)` | 查询已注册配置 schema |
| `ValidatePluginConfigs(configs map[string]map[string]any) error` | 按已注册 schema 与可选 `ValidateConfig` 钩子校验全部 `plugins.*`（`--check` 复用） |

## plugin.Host

```go
host, err := plugin.NewHost(plugin.HostConfig{
    Scope:    plugin.ScopeAccount,
    Account:  &account,
    Registry: reg,
    Engine:   eng,
    State:    store,
    Emitter:  emitter,
    Config:   map[string]map[string]any{"hello": {"greeting": "hi"}},
})
```

| 方法 | 说明 |
|---|---|
| `Prepare(ctx)` | 按依赖顺序执行 `Setup`，不 `Activate` |
| `Activate(ctx)` | 执行 `Activate`；通常由 runtime 在拿到 lease 后调用 |
| `Start(ctx)` | `Prepare` + `Activate` |
| `Stop(ctx)` | `Deactivate` + `Teardown` |
| `Get(name)` | 获取插件实例 |
| `PluginStats()` | 汇总实现 `StatsProvider` 的已加载插件只读健康/指标快照（按插件名排序，填充插件名与账号；#438） |
| `Generation()` | 当前 Host incarnation |
| `ResolveGeneration(scope, name)` | 解析依赖的 generation |
| `DependencyStatus()` | 依赖状态（stale/present） |
| `ReloadPlugin(ctx, name)` | 同 scope 运行期 reload |
| `ReloadPluginConfig(ctx, name, raw)` | 校验新 `plugins.<name>` 配置后原子重载（#440；失败保留旧配置与实例；`AccountManager.ReloadPluginConfig` 广播到各账号） |
| `DisablePlugin(ctx, name)` / `EnablePlugin(ctx, name)` | 运行期启停 |

`HostConfig` 关键字段：`Scope`、`Account`、`Registry`、`Emitter`、`State`、`Engine`、`FSM`、`Scheduler`、`I18n`、`Logs`、`Config`、`Services`、`Disabled`、`Logger`、`Bus`、`Resolver`、`SetupTimeout`、`Primitives`（`clock.Source`，#441；缺省为真实实现）。`HostConfig.Logs` 与 `Context.Logs` 在账号 scope 下是仅含本账号条目的有界视图，node/cluster scope 下为进程级缓冲（#563）。

## plugin.Stats / StatsProvider

```go
type Stats struct {
    Plugin  string
    Account identity.AccountRef
    Healthy bool
    State   string
    Metrics map[string]float64
}

type StatsProvider interface {
    PluginStats() Stats
}
```

插件实例可选实现 `StatsProvider`，由 `Host.PluginStats()` 汇总（未实现的插件不出现；
已停用/加载失败的不在实例集合中）。实现必须轻量、只读、并发安全且不发起阻塞网络请求，
通常读取进程内计数器或缓存快照；`State` 为有限枚举（如 `ready`/`degraded`/`missing`），
`Metrics` 为稳定数值指标名（如 `kb_documents`/`kb_chunks`），不得包含密钥或高基数标签。
Host 汇总时填充 `Plugin` 与 `Account`（插件已显式填写 `Account` 时保留）。当前
`builtin/ai` 通过该接口暴露知识库文档/块计数、索引状态与查询/回退/延迟指标（#438）。

## plugin.Context

| 字段 | 类型/说明 |
|---|---|
| `Ctx` | `context.Context` |
| `Account` | `*identity.AccountRef` |
| `Scope` | `plugin.Scope` |
| `PluginName` | `string`：当前插件 Manifest `Name`；Setup/Activate/Deactivate/Teardown/Reload 均填充（#794） |
| `Emitter` | `effect.Emitter` |
| `State` | `state.Store`（账号隔离 + 插件 namespace 拥有权视图）。native/builtin 未声明 namespace 时默认映射 `plugin/<name>/<namespace>`；声明后仅可访问自身声明；核心/其他插件 namespace 拒绝并返回 `plugin.ErrStateNamespaceForbidden`、写 `plugin.state.denied` 审计（#650）。WASM 保持 `wasm/<account>/<name>` 前缀。`StateSchemaVersion > 0` 时 builtin/native 按 §plugin.Descriptor 执行 schema 校验/迁移（#649）；WASM 仅支持 `0`，非零声明在加载前拒绝（#676） |
| `Engine` | `*engine.Engine` |
| `Services` | `map[string]any`；账号 Host 注入 `platform` |
| `FSM` | `*fsm.Manager` |
| `Scheduler` | `*scheduler.Scheduler` |
| `I18n` | `*i18n.Bundle` |
| `Logs` | `plugin.LogBuffer`；账号 Host 为按账号隔离的有界只读视图（不返回其他账号/未归属全局日志，写入前脱敏；#563） |
| `Audit` | `func(AuditRecord)` 结构化审计写入（未启用 auditlog 时为空操作） |
| `Config` | `map[string]any`（`plugins.<name>`，经 ConfigSchema 校验/填默认值） |
| `Logger` | `*slog.Logger` |
| `Bus` | `*plugin.Bus`（HostConfig.Bus 未配置时为 nil） |
| `PluginNames` | `func() []string` |
| `PluginManifests` | `func() []Manifest` |
| `ReloadPlugin` / `DisablePlugin` / `EnablePlugin` | `func(name string) error` |
| `Resolver` | `plugin.Resolver` |
| `Generation` / `Generations` | `plugin.Generation` / `map[string]Generation` |
| `ResolveDep(name)` | 重新解析已声明的依赖（同 scope 与更宽 scope 都支持） |
| `DepStale(name)` | 依赖是否已不是注入时的实例 |
| `Clock` / `Random` / `IDGenerator` | 可注入的 `clock.Clock` / `clock.Random` / `clock.IDGenerator`；默认真实实现（#441） |
| `Now()` / `NewID(prefix)` / `RandIntN(n)` / `RandFloat64()` | 使用注入原语的便捷方法 |
| `HTTPClient(service)` | 读取 `Context.Services[ServiceHTTPClient]` 注入的外部 HTTP 客户端（`HTTPClientProvider` / `func(string) *http.Client` / `*http.Client`），未配置返回 nil；用于 cassette 录制/回放边界（#441） |
| `AITools` | `*plugin.AIToolRegistrar`（nil-safe）；`Register`/`Unregister`/`List` 向 `builtin/ai` 提供插件 AI 工具，随生命周期原子提交/回滚与清理（#435）；详见“插件 AI 工具提供者与命令工具” |

## 类型化服务与依赖访问（#794 / #817）

```go
func (ctx *Context) RequireService[T any](name string) (T, error)
func (ctx *Context) OptionalService[T any](name string) (T, bool)
func (ctx *Context) WatchDependency[T any](name string) (*DependencyHandle[T], error)
func (ctx *Context) DecodeConfig[T any]() (T, error)
func (s ServiceInstance) As[T any]() (T, bool)

// 兼容包装（包级 API 保留；新代码优先使用方法形式）
func RequireService[T any](ctx *Context, name string) (T, error)
func OptionalService[T any](ctx *Context, name string) (T, bool)
func WatchDependency[T any](ctx *Context, name string) (*DependencyHandle[T], error)

type DependencyHandle[T any] struct{ /* ... */ }
func (d *DependencyHandle[T]) Name() string
func (d *DependencyHandle[T]) Current() (T, bool)
func (d *DependencyHandle[T]) MustCurrent() (T, error)
func (d *DependencyHandle[T]) Stale() (stale, known bool)
```

- `(*Context).RequireService[T](name)` 读取 `Context.Services` 的 Setup 快照；缺失/类型不匹配/nil（含 typed nil）/nil receiver 返回含插件名、服务键、期望类型与实际可用键（排序，`available: none`）的错误。
- `(*Context).OptionalService[T](name)` 对匹配值返回 `(value,true)`，缺失/错误类型/nil/nil receiver 返回 `(zero,false)` 且不 panic。
- `(*Context).WatchDependency[T](name)` 只接受 Manifest `Deps`/`OptionalDeps` 中声明的依赖名；未声明时立即返回错误并列出已声明名称。`Current` 每次通过 `Context.ResolveDep` 解析当前 generation/实例，`MustCurrent` 显式返回缺失/nil/类型不匹配错误，`Stale` 与 `Context.DepStale` 一致。类型名使用 `DependencyHandle` 以避免与 Manifest 约束别名 `plugin.Dependency` 冲突。
- `(*Context).DecodeConfig[T]()` 以与包级 `plugin.DecodeConfig[T](raw)` 相同的 schema/校验/默认值/脱敏规则解码 `Context.Config`（nil receiver 或 nil Config 按空配置处理）；包级函数继续用于原始 map 场景。
- `ServiceInstance.As[T]()` 安全提取 `ResolveDep` 返回实例的类型化非 nil 值；类型不匹配、缺失或 typed nil 返回 `(zero, false)`。
- 快照与实时语义不可混用：`Context.Services`/`RequireService`/`OptionalService` 永不自动更新；依赖 Reload/Disable/Enable 后需要刷新时使用 `WatchDependency` 或订阅 `TopicPluginDependencyChanged`。常用服务常量：`ServiceVersion`、`ServiceShutdown`、`ServiceDraining`、`ServiceOffline`、`ServiceMedia`、`ServiceInteractions`、`ServiceScheduler`、`ServiceAITools`、`ServiceHTTPClient`。详见 [服务与依赖](plugin-services.md)。

## 插件资源作用域（#795）

```go
func NewResources(ctx *Context) *Resources

func (r *Resources) Go(fn func(context.Context))
func (r *Resources) AddCloser(c io.Closer)
func (r *Resources) AddCleanup(name string, fn func() error)
func (r *Resources) AddCancel(fn context.CancelFunc)
func (r *Resources) Start(ctx context.Context) error
func (r *Resources) Stop(ctx context.Context) error
func (r *Resources) Close(ctx context.Context) error
func (r *Resources) Running() int

var (
    ErrResourcesClosed = errors.New("plugin: resources: scope is closed")
    ErrResourcesActive = errors.New("plugin: resources: previous workers are still running")
)
```

- `NewResources` 从 `Context.Ctx` 继承 Values 并用 `context.WithoutCancel` 脱离操作 context 的取消链；nil Context/Ctx 回退 `context.Background()`。
- Setup 中 `Go(fn)` 只登记 worker，不运行（standby 安全）；`Activate` 调用 `Start` 后运行；`Stop` 取消派生 context 并等待退出（尊重 ctx 截止时间，返回 `errors.Join` 且不泄漏 waiter goroutine；保留注册以便再次 `Start`）；`Close` 停止 worker 并按 LIFO 执行 closer/cleanup/cancel，`errors.Join` 合并错误；`Close` 幂等、首次返回错误、后续返回 nil；`Start` 在 `Close` 后返回 `ErrResourcesClosed`；`Go`/`Add*` 在 Close 后忽略；并发 `Go/Start/Stop/Close` race-free。详见 [资源作用域](plugin-resources.md)。

## 命令注册辅助（#798）

```go
type CommandOptions struct {
    Rules    []engine.Rule
    Block    bool
    OnDenied engine.Handler
}

func RegisterCommand(ctx *Context, def command.Definition, handler engine.Handler, kinds ...event.Kind) error
func RegisterCommandWith(ctx *Context, def command.Definition, handler engine.Handler, opts CommandOptions, kinds ...event.Kind) error
```

- 立即校验 nil Context/Engine、空 `PluginName`、nil handler、`Definition.Validate()`、空/重复 kind 以及同一 Setup 内重复 ID；校验失败不注册任何 matcher。错误包含插件名、命令名与原因。
- matcher ID 为 `<plugin>/<command>/<kind>`，跨 Host Reload/Disable/Enable 稳定，随 Host 注册分组清理，不同插件同名命令互不冲突；`Rules`/`Block`/`OnDenied` 与手写 `Engine.OnDefinition` 链行为一致；完整 Engine API（Regex/Prefix/Once/TTL/Priority/Use 等）仍可混用。详见 [命令注册辅助](plugin-commands.md)。

## 诊断 API 与交付前校验（#799）

```go
const (
    DiagnosticError = "error"; DiagnosticWarning = "warning"; DiagnosticInfo = "info"
    // Stages: manifest/identifier/api_version/scope/source/isolation/dependency/
    // capability/config_schema/config/capability_enforcement
)
type Diagnostic struct {
    Plugin      string         `json:"plugin,omitempty"`
    Stage       string         `json:"stage"`
    Severity    string         `json:"severity"`
    Reason      string         `json:"reason"`
    Details     map[string]any `json:"details,omitempty"`
    Suggestions []string       `json:"suggestions,omitempty"`
}
func (d Diagnostic) IsError() bool
func HasDiagnosticError(diags []Diagnostic) bool
func DiagnoseDescriptor(desc *Descriptor, registry *Registry) []Diagnostic
func DiagnoseConfig(desc *Descriptor, raw map[string]any) []Diagnostic
```

- `DiagnoseDescriptor` 校验 Manifest 各字段、依赖语法与 Registry 中依赖可用性/scope/版本（可选依赖缺失为 warning）、能力与 ConfigSchema，并始终附加 `capability_enforcement` 说明（Native/Builtin warning：Capabilities 仅元数据；WASM info：沙箱默认拒绝强制生效）；输出顺序稳定。
- `DiagnoseConfig` 用同一 ConfigSchema 校验配置并运行 `Descriptor.ValidateConfig` 钩子；reason 按声明 secret/启发式敏感键脱敏，诊断不携带原始配置值。
- CLI `remilia plugin validate [dir] [--dir path] [--json] [--trust-config path] [--lockfile path] [--artifact path] [--no-tests]`：WASM 检查 plugin.yaml/manifest/schema/config/fixtures/package/trust（lockfile、manifest/artifact 哈希、签名、吊销/未知 key）；Native 检查 plugin.yaml/go.mod/公共导入边界并运行 `go test ./...`（签名要求 N/A）；`--json` 输出 `{dir,plugin,type,ok,checks[]}`。详见 [交付前校验](plugin-validation.md)。

## plugin/plugintest（#796）

公共测试工具包 `github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest` 提供不依赖 `internal/`、真实平台、Redis/etcd 的 Plugin Integration Test 环境：

```go
env := plugintest.New(t,
    plugintest.WithConfig("hello", map[string]any{"greeting": "hi"}),
    plugintest.WithService("platform", fakePlatform),
)
_ = env.Install(hello.New()) // 或 env.Register(factory)
_ = env.Start()
_ = env.SendMessage("/hello Remilia")
env.AssertReply("hi, Remilia")
_ = env.ReloadConfig("hello", map[string]any{"greeting": "welcome"})
state := env.PluginState("hello")
_ = env.Close()
```

核心 API：`New(t, opts...)`、`Option`（`WithConfig`/`WithService`/`WithState`/`WithAccount`/`WithPrimitives`/`WithLogger`/`WithScope`/`WithSetupTimeout`）、`Install`/`Register`、`Start`/`Stop`/`Reload`/`ReloadConfig`/`Disable`/`Enable`/`Instance`/`Generation`/`DependencyStatus`/`Close`、`Account`/`Engine`/`Host`/`Registry`/`Bus`/`Service`/`State`/`PluginState`/`Outbox`/`Manifest`/`HasCapability`、`SendMessage`/`SendGroupMessage`/`SendPrivateMessage`/`Emit`、`AssertReply`/`AssertReplies`/`AssertNoReplies`。Capabilities 对 Native 仅为元数据（与 WASM harness 的拒绝执行区分）。详见 [插件测试指南](plugin-testing.md)。

## plugin/nativedev（#820）

Native 插件本地开发 Runner 的公共工具包 `github.com/KomeiDiSanXian/remilia/v2/plugin/nativedev`（Extension API，供 `remilia plugin dev` 与程序化 dev 工具使用）：

```go
dev, _ := nativedev.NewSession(ctx, nativedev.Options{Dir: "./my-plugin"})
defer dev.Close()
res, _ := dev.ProcessEventSpec(ctx, nativedev.EventSpec{Kind: "group_message", Text: "/hello Remilia"})
_, _ = dev.Reload(ctx) // 源码/配置变化时重建/重启，失败保留旧 Runner
```

核心 API：`NewSession(ctx, Options)`、`Session.ProcessEventSpec`/`Reload`/`StartWatcher`/`Close`/`Project`/`Config`/`StateDir`、`EventSpec`/`Result`/`StateEntry`/`ReloadResult`、`LoadProject`/`LoadPluginConfig`、`SourceWatcher`/`NewPollingWatcher`、`RunMain`（生成 Runner 的入口）。Runner 生成临时独立 Go module 并编译为子进程（不使用 Go 标准库 plugin 动态加载），组合真实 `plugin.Registry`/`Host`/`engine.Engine` 与文件 State；日志经 `Options.OnLog` 转发、事件错误在 `Result.Error`。`--state-dir`/`Options.StateDir` 可跨会话保留状态。Native Runner 是进程内可信代码，不是 WASM 沙箱，不提供网络/能力隔离。CLI 用法：`remilia plugin dev --dir <native-project> [--type native] [--event json] [--config path] [--state-dir path] [--json]`。

## 依赖生命周期

依赖在 `Setup` 时一次性注入 `Context.Services`，之后的生命周期规则如下（推荐通过 `(*Context).RequireService`/`OptionalService`/`WatchDependency` 方法访问）：

- **必选依赖（`Manifest.Deps`）**：`Prepare`、`EnablePlugin`、`ReloadPlugin` 都会按
  “已加载且已启用”的插件集合校验必选依赖闭包（#306）。不满足时操作失败、插件保持停用
  （或保留旧实例），错误会指出缺失的依赖并提示先启用它。
- **可选依赖（`Manifest.OptionalDeps`）**：永远不阻止启动、启用、reload 或 disable；
  缺失时只是不会出现在 `Context.Services` 中。
- **依赖的 reload/disable**：仍有必选依赖方加载时显式拒绝，需先停用依赖方（#308）。
  可选依赖方不受阻止，`Context.Services` 里的旧引用不会自动更新（文档化的快照语义）；
  Host 会为每个依赖方发布 `TopicPluginDependencyChanged`，用 `Context.ResolveDep(name)`
  取当前实例（同 scope 依赖同样可用），`DepStale(name)` 与 `DependencyStatus()` 按实例
  revision 报告陈旧状态。

```go
pctx.Bus.Subscribe(plugin.TopicPluginDependencyChanged, func(_ context.Context, payload any) error {
    event := payload.(plugin.DependencyChangedEvent)
    if event.Plugin != "hello" || event.Name != "storage" {
        return nil // 不是我的依赖
    }
    if !event.Present {
        return nil // 依赖暂不可用；等 enabled 通知
    }
    inst, ok := pctx.ResolveDep("storage")
    if ok {
        store = inst.Value.(*storage.Client)
    }
    return nil
})
```

## Scope / Source / Isolation

```go
plugin.ScopeAccount  // account
plugin.ScopeNode     // node
plugin.ScopeCluster  // cluster

plugin.SourceBuiltin // builtin
plugin.SourceNative  // native
plugin.SourceWASM    // wasm（plugin/wasm 沙箱运行时）
// source: "process" 未实现：Validate 显式拒绝（process runtime not implemented (use wasm)）

plugin.IsolationInProc
plugin.IsolationSandbox
```

依赖方向：Account → Account/Node/Cluster；Node → Node/Cluster；Cluster → Cluster。

## state.Store

```go
type Store interface {
    Get(ctx, namespace, key string) ([]byte, error)
    Put(ctx, namespace, key string, value []byte, opts ...Opt) error
    CAS(ctx, namespace, key string, old, new []byte) (bool, error)
    Delete(ctx, namespace, key string) error
    List(ctx, namespace, prefix string, limit int) ([]KV, error)
}
```

后端：`state.NewMemory()`、`state/filestore`、`state/sqlitestore`、`state/redisstore`；`state.Scoped` 做账号隔离。值是 `[]byte`，JSON 用 `internal/jsonx`。

插件状态 schema（#649）：

```go
const (
    SessionSchemaVersion  = 1 // ai.session
    PolicySchemaVersion   = 1 // ai.policy
    BudgetSchemaVersion   = 1 // ai.budget
    DocumentSchemaVersion = 2 // ai.kb documents（索引 idx:meta / idx:g:...:doc: 为 1）
)
type StateMigration struct {
    Namespace, Key     string
    FromVersion, ToVersion int
    Raw                []byte
}
type StateMigrateFunc func(context.Context, StateMigration) ([]byte, error)
```

- `Manifest.StateSchemaVersion == 0`：正式支持的未版本化插件状态模式，沿用原始 `Get/Put` 语义（不是 schema-0 迁移路径，#679；builtin/native 与所有外部 WASM 插件；外部 WASM 的 `state_schema_version > 0` 在配置/Manifest/WASM loader/pkgmgr 阶段以 `plugin.ErrStateSchemaMigrationUnsupported` 拒绝，#676）。
- `> 0`（仅 builtin/native）：该插件 namespace 中记录必须为 JSON 对象并带整数 `"schema_version"`。`0`/缺失字段按 legacy 读取；当前版本直接返回；旧版本调用 `Descriptor.MigrateState`；高于当前版本/无钩子/迁移失败/JSON 损坏返回 typed error 并保留原字节。写入/删除未来版本记录被拒绝（`ErrStateSchemaIncompatible`），损坏记录返回 `ErrStateSchemaCorrupt`（#674）。
- 核心记录按完整 namespace + key 形状由 `state/schema` 统一检查：`fsm` / `scheduler`（job、claim）/ `jobs`、`job` / `ai.session` / `ai.policy` / `ai.budget` / `ai.quota`（`account:*`）/ `ai.kb`（`doc:` v2、`idx:` v1，仅显式 schema_version=1 文档可由 MigrateScopes 迁移）/ `interaction`（`approval:` v1）/ `connector:<name>`（`cursor` v1）；必须带当前 `schema_version`，缺失/0 返回 `schema.ErrMissingSchemaVersion`；WASM/外部 `state_schema_version > 0` 在加载/安装前显式拒绝且保留状态字节（#676）；未知 namespace、插件子命名空间（如 `<account>/my.ns/ai.kb`）与未定义 key 形状不误判；未来版本/损坏记录在迁移、备份、恢复、读取时 fail closed，不静默重置。详见 [v2 兼容性矩阵](compatibility.md)。

## effect

```go
type Emitter interface {
    Emit(ctx context.Context, e Effect) error
}
```

`Effect` 的关键字段：`DedupKey`、`GroupID`、`Ordinal`、`ShardKey`、`Seq`、`Epoch`、`ReplyTo`、`Target`、`Action`、`Chat`、`Message`。插件通常通过 `engine.Context.Reply/Emit` 构造，不要手填 `DedupKey`。

## engine.Context

| 方法 | 说明 |
|---|---|
| `Event() event.Event` | 当前事件 |
| `Reply(...event.Segment) error` | 回复当前会话 |
| `Emit(action, effect.Message) error` | 发效果到当前会话 |
| `EmitTo(chat, action, msg) error` | 发到指定会话 |
| `Args() []string` | 位置参数 |
| `Flag(name) (string, bool)` / `BoolFlag(name)` | flag |
| `Invocation() (command.Invocation, bool)` | 完整解析结果 |
| `Definition() (command.Definition, bool)` | 命中定义 |
| `Get(key) (any, bool)` / `Set(key, value)` | 字符串键请求内扩展（事件内跨 matcher 共享） |
| `Delete(key)` / `All() map[string]any` | 删除/浅拷贝全部字符串键扩展（不含内部序号记录） |
| `GetAs[T](key)` / `MustGetAs[T](key)` | Go 1.27 泛型方法：nil 安全的字符串键类型读取；缺失/类型不匹配返回零值与 `false`（`MustGetAs` 仅返回零值） |
| `GetString` / `MustGetString` / `GetInt` / `GetInt64` / `GetBool` / `GetFloat64` | 兼容便捷方法，委托到 `GetAs`/`MustGetAs`，行为不变 |
| `Ext() *Extensions` | 类型键扩展存储（`SetTyped[T]`/`GetTyped[T]`/`GetOrInitTyped[T]`/`DeleteTyped[T]`、`Get`/`Set`/`Delete`/`GetOrInit`/`Snapshot`/`Clear`），与字符串键完全隔离；键为 `reflect.Type`，nil 安全且并发安全 |
| `SetStdContext(context.Context)` | 中间件注入/恢复派生标准 context（trace/deadline）；保存原值并在返回前恢复，避免泄漏到后续 matcher |
| `Clone() *Context` / `Cancel()` | 创建可脱离原事件生命周期的副本；保留 deadline 与扩展快照、隔离取消链路，独立 `Cancel()` |
| `Context() context.Context` | 标准 context |
| `HandlerID()` / `MatcherGroup()` | 稳定标识/插件分组 |
| `Clock()` / `Random()` / `IDGenerator()` | 注入的时间/随机/ID 原语（#441）；默认真实实现 |
| `Now()` / `NewID(prefix)` / `RandIntN(n)` / `RandFloat64()` | 使用注入原语的便捷方法 |

`Clone()` 的复制语义（#708）：字符串键 map 与类型键 map 都是浅拷贝，副本与原 Context 后续写入互不影响；map 中的可变值（切片、map、指针、带锁结构体）仍与原始引用共享，需要独立修改时调用方必须自行深拷贝或加锁。副本的 `Context()` 保留原 deadline 与值（含 trace span），但用 `context.WithoutCancel` 脱离原取消链路并可独立 `Cancel()`；`Cancel()` 幂等，对非 Clone 上下文为空操作。副本保留事件、emitter、交互服务与当前 matcher 身份，因此可在 handler 返回后异步使用；但 `Reply`/`Emit` 仍是异步入队（无同步发送结果 Future），与原始 Context 共享事件/HandlerID，重复 emit 按 DedupKey 去重且重试/故障窗口保持 at-least-once，不承诺 exactly-once。`Clone()` 不会复制 effect ordinal 状态，后台任务应把它当作新的消费/发送起点，不要与原 handler 并发重复发送同一条消息。标准 context 的相关值/取消隔离由调用方根据异步任务生命周期调用 `Cancel()` 释放 timer 资源。

`Engine.SetPrimitives(clock.Source)` / `Engine.SetClock(func() time.Time)` 用于在测试或确定性回放中注入这些原语；`SetPrimitives` 未设置字段保留现有实现。插件 handler 应优先使用 `engine.Context`/`plugin.Context` 的便捷方法或 `HTTPClient(service)`，而不是直接调用 `time.Now`、`math/rand` 或自建 `http.Client`，这样确定性模式和 cassette record/replay 才能覆盖该行为。

## middleware：超时、重试与熔断（#710）

`middleware` 包在 `Dedup`/`Cooldown` 之外新增可组合的 handler 弹性中间件：

```go
timeoutMW, err := middleware.NewTimeout(2*time.Second, middleware.WithTimeoutHook(func(ev middleware.TimeoutEvent) {
    slog.Warn("handler timeout", "handler", ev.HandlerID, "group", ev.MatcherGroup)
}))
retryMW, err := middleware.NewRetry(middleware.RetryConfig{
    MaxAttempts: 3, BackoffBase: 100 * time.Millisecond, BackoffMax: time.Second,
})
cb, err := middleware.NewCircuitBreaker(middleware.CircuitBreakerConfig{
    FailureThreshold: 5, SuccessThreshold: 2,
    ResetTimeout: 30 * time.Second, HalfOpenMaxRequests: 2, HalfOpenTimeout: 10 * time.Second,
}, middleware.WithCircuitStatePersister(middleware.StateCircuitPersister{
    Store: state.Scoped(pctx.State, accountKey), Namespace: "circuit", Key: pctx.HandlerID,
}))
eng.Use(timeoutMW)
eng.Use(retryMW)
eng.Use(cb.Middleware())
```

- **`NewTimeout`**：为 handler 派生带 deadline 的标准 context 并写入 `Context.SetStdContext`，返回后恢复原 context；到期且父 context 未先取消时返回包装 `ErrTimeout` 的错误（`errors.Is(err, middleware.ErrTimeout)` 与 `context.DeadlineExceeded` 均为 true）。超时是协作式的：handler 必须观察 `c.Context().Done()/Err()` 或把 context 传给下游调用；中间件不启动无法回收的 goroutine，不满足取消契约的阻塞 handler 不会被强行终止。
- **`NewRetry`**：`MaxAttempts` 是包含首次执行的总尝试次数；仅重试 `ShouldRetry(err)`（默认排除 `context.Canceled`/`context.DeadlineExceeded`）；退避为可取消 timer（`testing/synctest` 下确定性推进），非可重试错误和 context 取消立即停止，次数耗尽返回最后一次错误。handler 内可用 `middleware.RetryAttempt(c)` 读取当前 1-based 尝试序号。重试会在同一 Context 上再次执行 handler，已经 emit 的效果已经进入 emitter/outbox；重复尝试使用递增 ordinal 生成新的 effect ID/DedupKey，可能在 outbox 产生重复发送，框架不破坏 effect 记账且仍为 at-least-once，handler 应尽量幂等。运行期 DLQ/outbox 重试仍由 runtime/effect 层负责，与此中间件不冲突、不重复包装同一层。
- **`NewCircuitBreaker`**：实现 `closed`→`open`（连续失败达到阈值）→`half-open`（`ResetTimeout` 后）→`closed`（连续成功达到阈值）或重新 `open`（探测失败 / `HalfOpenTimeout`）的状态机；`half-open` 并发探测受 `HalfOpenMaxRequests` 限制，超出返回 `*CircuitOpenError`（`errors.Is(err, middleware.ErrCircuitOpen)`）并带 `RetryAfter`。`context.Canceled` 默认不计失败且释放探测槽；可通过 `IsFailure` 自定义。失败阈值/成功阈值/超时/并发槽位为零或负数在构造时返回错误。
- **持久化**：`CircuitStatePersister` 以版本化 JSON（`schema_version: 1`）保存状态；`StateCircuitPersister` 使用调用方提供的 `state.Scoped(store, account)` 和独立 `Key`，因此天然按账号隔离并跨重启恢复。损坏 JSON、非法字段、旧/未来版本或加载失败会让 `NewCircuitBreaker` 失败（fail-closed），不会静默重置；保存失败通过 `OnPersistError` 报告且不改变 handler 返回值，内存状态仍保持有效。Load/Save 不应回调同一个 breaker 实例。
- **可观测性**：`TimeoutEvent`/`RetryEvent`/`CircuitRejectEvent`/`CircuitStateChange` 与 hooks 只包含 handler/分组/事件类型等低基数、非敏感字段，不记录用户、会话、消息内容或密钥；回调 panic 会被隔离，不改变控制流或返回错误。Prometheus 指标可在外层 hook 中按这些固定字段累计。
- 所有中间件不启动后台 goroutine；退避 timer 在取消/返回时停止。测试覆盖 `testing/synctest` 虚拟时钟、fake clock、并发半开探测、状态持久化/损坏/未来版本与 hook panic 隔离。

## 命令参数绑定（command）

```go
type Argument struct {
    Name     string
    Type     ArgType // text | int | float | bool | duration | user
    Required bool
    Default  string
    Choices  []string
    Pattern  string
    Min, Max *float64
    Usage    string
    Example  string
}

func (d Definition) Bind(inv Invocation) (Bound, error)
func (b Bound) Validated() bool
```

- `Definition.Arguments` 声明位置参数（必填参数必须在可选参数之前）；`Definition.Bind` 按 `Invocation.Args` 消费、应用默认值、类型转换并执行 `Choices`/`Pattern`/`Min`/`Max` 校验；多余位置参数会被拒绝。
- `Bound` 提供 `Validated()`、`Definition()`、`Len()`、`Positional()`、`At(i)`、`Lookup(name)`、`String/Int/Float/Bool/Duration(name)`；只有成功绑定返回的 `Bound` 才满足 `Validated()`。
- handler 内可通过 `c.Invocation()` 取原始解析结果，或 `c.Definition()` 取定义后调用 `Bind`。

## scheduler.Scheduler

| 方法 | 说明 |
|---|---|
| `Every(name, interval, fn) error` | 固定间隔任务 |
| `After(name, delay, fn) error` | 一次性延迟任务 |
| `Remove(name)` / `RemoveByPrefix(prefix)` | 删除；持久化模式写入 canceled/removed 终态，同名重新注册会清除终态并恢复调度 |
| `RunNow(ctx, name) error` | 立即执行 |
| `RunDue(ctx) error` | 同步执行全部到期任务并等待完成（按注册顺序；确定性回放/测试使用，#441） |
| `NextDue() (time.Time, bool)` | 下一个待执行计划时间（确定性回放按虚拟时间推进，#441） |
| `Jobs() []string` / `Names() []string` | 查看 |
| `AddCronWithOptions(name, expr, CronJobOptions, fn) error` | 扩展 cron：IANA 时区、可选秒、描述符、jitter、singleton、missed policy（#431） |
| `Stats() Stats` | scheduler 累计指标快照（scheduled/runs/missed/leader skips/retention cleanup/corrupt/stale commits） |
| `Cron.Next` / `Cron.Prev` / `Cron.NextBase` / `Cron.PrevBase` | 正向/反向下一次（严格早于参数）触发时间，支持时区/DST/秒级/jitter（#688） |

账号 scheduler 在 `Activate` 后启动；`fn` 应使用 `pctx.Emitter` 发效果。`scheduler.New` 支持 `WithClock`、`WithPrimitives(clock.Source)` 与 `WithTimeSource(clock.TimerSource)`；传入 `*clock.Virtual` 时 ticker 也由虚拟时间驱动。持久化/HA 选项（additive）：`WithState(state.Store)`、`WithNamespace`、`WithOwnership(Ownership)`、`WithMissedPolicy`、`WithMaxBackfill`、`WithCronDefaults`、`WithHistoryRetention`、`WithMaxRetainedJobs`、`WithClaimRetention`。大间隔 missed 处理从 `now` 反向选择最近触发点并显式标记截断（`>=N truncated`，计数上限 `4*missedScanLimit`）；执行前取消/失去所有权/claim 失败保持 pending，持久化失败回滚内存状态并保留重试（#688/#689）。

`job.Manager` 同样支持 additive 选项：`WithState`、`WithNamespace`、`WithOwnership`、`WithMissedPolicy`、`WithMaxBackfill`、`WithCronDefaults`、`WithHistoryRetention`、`WithMaxRetainedJobs`、`WithOnPersistError`、`Stats()`；`job.Spec` 追加 `Timezone`、`Jitter`、`Singleton`、`MissedPolicy`、`MaxBackfill`。声明式 `scheduler.jobs` 通过 `plugin.Context.Services[plugin.ServiceScheduler]`（`scheduler.ServiceConfig`）由 builtin `jobs` 插件注册。持久化 schema、DST gap/fold（gap 跳过、fold 两次）、missed policy、cluster-singleton epoch fencing、重复执行窗口与指标详见 [持久化调度器与作业](../04-operations/SCHEDULER.md)。

## transport 可选接口

插件通过 `pctx.Services["platform"]` 获取账号适配器，用 `transport.As[T]` 探测：

```go
gm, ok := transport.As[transport.GroupManager](pctx.Services["platform"])
```

接口：`GroupManager`、`AutoModerator`、`GroupInfoProvider`、`UserInfoProvider`、`SessionNotifier`、`MessageHistoryProvider`、`TypingNotifier`、`MediaUploader`、`MediaResolver`。不支持时返回 `transport.ErrNotSupported`。

## 插件可观测性、健康、doctor 与受保护 admin 路由（#426）

`plugin.Context` 提供四个可选、nil-safe 的扩展注册器；未使用它们的既有插件行为不变：

| 字段 | 类型 | 说明 |
|---|---|---|
| `Metrics` | `*plugin.MetricsRegistrar` | `Add(MetricFamily) error` 注册命名空间指标族（counter/gauge） |
| `Health` | `*plugin.HealthRegistrar` | `Set(HealthState, reason string) error` 上报 `healthy`/`degraded`/`unhealthy` |
| `DoctorChecks` | `*plugin.DoctorRegistrar` | `Add(DoctorCheck) error` 注册带超时的 doctor 检查 |
| `AdminRoutes` | `*plugin.AdminRouteRegistrar` | `Add(AdminRoute) error` 注册显式角色保护的 admin 路由 |

宿主通过 `HostConfig.Extensions` 共享 `plugin.ExtensionRegistry`（nil 时 Host 自建，可用
`Host.Extensions()` 取出）；`control.Config.Extensions` 与 `doctor.Input.Extensions` 接入同一注册表。
`cmd/remilia` 已为 node/cluster/account Host、admin server 与 doctor 端点接线。

### 指标

```go
pctx.Metrics.Add(plugin.MetricFamily{
    Name: "pending_jobs",          // 最终名称：remilia_v2_plugin_<plugin>_pending_jobs
    Help: "当前积压任务数",
    Type: plugin.MetricGauge,      // counter | gauge
    Labels: []string{"queue"},     // 最多 8 个；禁止 node/plugin/scope/account 与凭据类标签名
    Collect: func(ctx context.Context) ([]plugin.MetricSample, error) {
        return []plugin.MetricSample{{Labels: map[string]string{"queue": "default"}, Value: 3}}, nil
    },
})
```

- 全名自动加前缀 `remilia_v2_plugin_` 并附加 `node`/`plugin`/`scope`/`account` 隐式标签；跨实例同名指标要求 help/type/标签一致，否则发布冲突被拒绝。
- 保护上限：每实例 64 个指标族、每族每次抓取最多 256 个样本（按标签确定性排序后截断并去重）、标签值截断 256 字节；标签/help/原因中的 admin token 与插件配置密钥（含 `ConfigSchema` 中 `ConfigTypeSecret`/`Secret:true` 任意键名的声明值，#606）被替换为 `<redacted>`。
- 采集回调在独立超时（`control.Config.PluginMetricTimeout`，默认 2s）和 panic 恢复下运行；单个采集器 panic/超时只跳过该族，不使 `/metrics` 失败。
- Setup/Activate/Reload 会话暂存后原子发布；失败、超时、Disable、Teardown 移除，无重复采集。

### 健康

`pctx.Health.Set(state, reason)` 注册/更新当前实例健康：`healthy` 可空原因，`degraded`/`unhealthy` 必须带非空原因，原因截断至 512 字节。`GET /api/v1/plugins/health` 返回按插件/scope/账号稳定排序的条目（仅包含显式上报过的插件），原因经过 token/配置密钥（含 schema 声明的任意键名 secret，#606）脱敏；`pctx.Logger` 输出同样过滤声明 secret。健康默认**不影响** `/readyz`；只有显式设置 `admin.plugin_health_affects_ready: true`（`control.Config.PluginHealthAffectsReady`）时，存在 `unhealthy` 插件才让 `/readyz` 返回 503（`degraded` 不阻塞）。`/healthz` 始终不受影响。

### Doctor 检查

```go
pctx.DoctorChecks.Add(plugin.DoctorCheck{
    Name:    "backlog",             // 报告名称：plugin.<plugin>.<name>（account scope 含账号 key 段）
    Timeout: 5 * time.Second,       // 0 默认 5s，最大 10s；仍受 doctor --timeout 约束
    Check: func(ctx context.Context) plugin.DoctorResult {
        return plugin.DoctorResult{Status: plugin.DoctorPass, Message: "ok"}
    },
})
```

`doctor.Run` 在固定检查之后追加按名称排序的插件检查；单项 panic 隔离为 `unknown`、超时/失败不中断其余检查，details 限制深度/条目/字符串长度，输出统一按配置与注册表密钥脱敏。`GET /api/v1/doctor` 使用运行中的注册表执行插件检查；离线 CLI `remilia doctor` 没有运行中 Host，不包含插件运行时检查。

### Admin 路由

```go
pctx.AdminRoutes.Add(plugin.AdminRoute{
    Method:       http.MethodGet,
    Path:         "status",          // 相对路径；禁止空段//通配符/{}/?/#/%/..与 reload/enable/disable/accounts 首段
    RequiredRole: plugin.AdminRoleViewer, // viewer | operator | owner（必填）
    Timeout:      10 * time.Second,  // 0 默认 10s，最大 30s
    Handler: func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) },
})
```

- 挂载路径：`/api/v1/plugins/<plugin>/<path>`；account scope 为 `/api/v1/plugins/<plugin>/accounts/<tenant>/<platform>/<account>/<path>`，天然按插件/账号命名空间隔离，冲突在发布时以 `ErrExtensionConflict` 拒绝。
- 派发沿用 admin auth 中间件，并再次校验 `RequiredRole`（viewer < operator < owner）；非 GET 方法仍受全局 operator 下限保护。未授权/缺 token 请求返回 401/403 并写审计，不进入 handler。
- 非读方法（POST/PUT/PATCH/DELETE，方法名按大小写规范化）进入控制面写 mutation 路径（#920）：支持 `Idempotency-Key` 重放/冲突与副作用去重，响应缓冲后按原始状态码/正文/白名单响应头（含 `Content-Type`）重放；成功、handler 失败、角色拒绝、超时、panic、请求/响应超限与未匹配写路由均写审计（`plugin.route.<plugin>`，target `<METHOD> <path>`，含 actor/role/request-id/status/result，秘密脱敏）。GET/HEAD 读方法保持原只读行为，不要求/不消费幂等键。5xx 与超时不写入幂等记录（与其他写端点一致）。
- 安全边界：请求体最多 1 MiB（超限 413）；响应在独立超时内缓冲，最多 256 KiB（超限 502）；handler panic 恢复为 500 `plugin_panic`；错误、响应头与响应体（含常见 Bearer/userinfo/query 凭据形态与 token/配置密钥，包括 `ConfigTypeSecret`/`Secret:true` 任意键名值，#606）以及 JSON 转义变体统一脱敏为 `<redacted>`；危险/非法响应头被丢弃。插件在请求处理期间被禁用/重载时，按请求开始时的路由快照脱敏响应与审计（旧配置秘密不会因注册表快照切换而泄漏）。

### 生命周期

所有扩展注册属于当前 Setup/Activate/Reload 生命周期会话：`Setup`/`Activate`/`Reload` 成功后才原子替换当前生效集合；失败或超时丢弃暂存并关闭会话（迟到注册返回 `ErrExtensionClosed`），不留下指标/健康/检查/路由。Disable/Teardown 立即撤销全部注册；旧实例保存的 `Health` 句柄随后失效（返回 `ErrExtensionClosed`）。同实例 `Setup→Activate` 与幂等 `Reload` 保留健康句柄，替换实例的 `Reload` 轮换健康代次。

完整可运行示例与测试见 `examples/plugins/opsstatus`（[源码](https://github.com/KomeiDiSanXian/remilia/tree/master/examples/plugins/opsstatus)，含指标、健康状态、doctor 检查、viewer/operator admin 路由及 httptest 验收）。

## 插件 AI 工具提供者与命令工具（#435）

内置/原生插件可在 `Setup`/`Activate`/`Reload` 中通过 `plugin.Context.AITools`
（`*plugin.AIToolRegistrar`，nil-safe）注册/注销 AI 工具；`builtin/ai` 从同一账号 Host
的 `Context.Services[plugin.ServiceAITools]`（`*ai.ToolHub`）读取并合并进 `/ai tools`、
模型工具列表与工具循环。`Host.AITools()` 返回该目录用于诊断/嵌入测试；`HostConfig.AITools`
或预先放入 `Services[plugin.ServiceAITools]` 的 `*ai.ToolHub` 可共享同一目录，否则 Host 自建。

- **跨 scope 目录聚合（#631）**：分发版为 node/cluster Host 注入同一个共享 `ToolHub`；
  每个账号 Host 通过 `HostConfig.AIToolCatalogs` 创建本地目录并只读聚合该父目录，因此
  node/cluster 插件工具可被账号 `builtin/ai` 发现/执行（仍遵循 `ai.tool.*` 权限与
  `ai.tool` 审计），账号本地工具保持隔离、不跨账号泄漏。与父目录同名冲突在发布时确定性地
  返回 `ai.ErrToolConflict`；Disable/Reload/Teardown/Leader 失租移除对应 owner 的工具。
- **node/cluster state 与 scheduler（#629/#677/#700）**：状态使用保留 namespace 前缀
  `@node/<node-id>` 与 `@cluster`（`state.backend=file|sqlite|redis`，持久化存储；
  `memory` 或缺少 `state.dir` 的配置在存在 node/cluster 插件时被 `--check`/启动/doctor 拒绝）。
  显式 `node.id` 必须是 1–128 字节 ASCII `[A-Za-z0-9._-]`、以字母/数字开头结尾且不含 `..`，
  合法 ID 逐字映射 `@node/<node-id>`（安全 ID `node-a`/`node-1`/UUID 布局不变）；非法/显式
  空值在配置校验/`--check`/doctor/启动/备份前拒绝，省略 `node.id` 使用保留回退
  `_auto-<主机名hex>`（显式配置不可占用，故不与任何显式 ID 碰撞）。
  存储位置：file 为 `<state.dir>/plugin-scope`，sqlite 为 `<state.dir>/plugin-scope.db`，
  Redis 使用前缀 `plugin-state:`；启用 `secrets.encryption` + `encrypt_state` 时使用独立
  `state/encrypted` scope `plugin-state`。cluster Host 的 scheduler 使用同一共享 state +
  `plugin.LeaderFence`（leader lease epoch fencing）；Leader 失租时立即撤销所有权并取消
  term 上下文，旧 leader 的迟到提交被 `scheduler.ErrStaleOwner` 拒绝，新 leader 从共享状态
  恢复插件状态与 durable 作业。运维命令已覆盖该存储：`remilia state migrate` 同步迁移
  `@node/@cluster` 记录（file/sqlite/redis，原子替换+校验），`remilia state reencrypt`
  以 Scope `plugin-state` 扫描/迁移/验证并报告 `plugin_scope` 统计，`remilia backup create
  --include-plugin-scope` 加入独立 `kind: plugin-scope` 组件（加密 scope `backup:plugin-state`；
  默认排除并在 `excluded[]` 列出 `--include-plugin-scope`），`backup restore` 恢复该组件并
  校验 `@node/<id>/`/`@cluster/` 作用域；doctor/storage inspect 报告旧 key/明文/不兼容/
  leftover 插件作用域数据。详见 [BACKUP.md](../04-operations/BACKUP.md)、
  [SECRETS.md](../04-operations/SECRETS.md)、[STORAGE.md](../04-operations/STORAGE.md)。

```go
pctx.AITools.Register(ai.Tool{
    Name:        "lookup",                 // 逻辑名；暴露名见下
    Description: "查询本地能力",
    Schema:      ai.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
    Permission:  "ai.tool.demo.lookup",    // 可为空（不额外检查）；仍受 tools.permissions 覆盖
    RequiresApproval: false,               // true 时需交互审批
    Timeout:          15 * time.Second,    // 0 使用 plugins.ai.tools.timeout（默认 30s，上限 5m）
}, ai.ToolExecutorFunc(func(ctx context.Context, args ai.RawMessage) (string, error) {
    return "结果", nil
}))
_ = pctx.AITools.Unregister("lookup")      // 幂等；不存在返回 nil
```

### 命名、冲突与生命周期

- 暴露名确定性命名空间化为 `plugin_<sanitized-plugin>_<sanitized-name>`（非 `[A-Za-z0-9_-]`
  字符替换为 `_`；长度仍需 `<=128`）；不同插件的同名逻辑工具不冲突。同一生命周期重复注册
  同一逻辑名返回 `plugin.ErrExtensionDuplicate`（同时满足 `errors.Is(err, ai.ErrToolConflict)`）；
  清洗后暴露名跨插件碰撞返回 `plugin.ErrExtensionConflict`/`ai.ErrToolConflict` 并保持旧工具。
- 单插件最多同时暴露 `ai.MaxToolsPerOwner`（128）个工具；非法名称/schema/负超时/nil executor
  在注册时拒绝（`ai.ErrInvalidTool`）。`ValidateTool` 与 `ai.Registry` 共用同一校验规则。
- 注册先进入当前生命周期扩展会话；`Setup`/`Activate`/`Reload`（含原地 `Reload`）成功提交后
  才原子发布到 Host 工具目录。失败/超时/取消关闭会话不留下孤儿工具；失败的 `Reload` 保留旧
  工具集合，`Disable`/`Teardown`/`Stop` 立即移除工具并取消该插件进行中的工具调用（旧调用
  即使忽略取消返回成功也返回 `ai.ErrToolNotFound`）。提交后仍可调用 `Register`/`Unregister`
  原子更新当前插件集合；失败时回滚。工具定义返回快照副本，调用方修改 schema 不影响目录。
- 删除后的工具调用、调用期间被移除/替换的旧代次结果都映射为模型安全的“工具不存在或已移除”
  消息，不泄漏内部错误；插件卸载在途调用随 owner context 取消。

### 工具执行边界（`builtin/ai`）

- 合并优先级确定：内置/MCP/直接注册目录 > 插件工具目录 > 显式 opt-in 命令工具；同名冲突按该
  顺序稳定解析。`plugins.ai.tools.allowed` 对插件工具与命令工具同样生效（空白名单=全部），
  `plugins.ai.tools.permissions.<暴露名>` 覆盖权限串并同样在预检查/执行前校验；内置
  `kb_search`（`ai.tool.kb.search`）与 MCP（`ai.tool.<server>.<tool>`）默认权限保持简单
  名称兼容；MCP 权限/暴露名对点号、下划线与其它特殊字符使用可逆转义（见
  `docs/04-operations/AI.md`），避免不同 server/tool 组合共享授权或工具身份。
- 每次调用前检查工具权限（命令工具还先检查命令自身 `Permissions`），然后按
  `tools.timeout`/`Tool.Timeout`（`(0,5m]`，默认 30s）创建有界 context，获取
  `tools.max_concurrency`（默认 4，1..64）并发槽位，在独立 goroutine 中恢复 panic，并统一
  写入 `Action=ai.tool` 审计（`Content`/`Meta.tool` 为脱敏截断工具名，`Meta.status` 与可选
  `Meta.error` 为脱敏截断错误；**永不记录参数/提示词/密钥**；`kb_search` 追加脱敏的
  caller/scope/query_sha256/query_runes/result IDs/citation 元数据，不含查询明文与正文）。失败返回模型安全消息（超时、
  取消、拒绝、参数无效、已移除等），不崩溃引擎/对话循环；既有 `max_tool_rounds` 与单轮
  8 次调用上限继续生效。handler 必须尊重 ctx；忽略 ctx 永久阻塞的第三方 handler 无法强杀，
  会尽快返回超时/取消并保持调用 goroutine 有界（文档化限制）。

### 知识库 scope、检索 ACL 与 citation（#556）

- framework `ai` 增量公开 `DocumentScope`（`visibility: public|restricted` +
  `namespaces`/`chats`/`users`/`roles` ACL）、`ScopeContext`、`ScopePolicy`、`Citation`、
  `DocumentSchemaVersion=2`、`ErrInvalidScope`/`ErrDocumentSchemaIncompatible`；
  `Document.Scope`/`SchemaVersion`、`IngestRequest.Scope`、`QueryOptions.Scope`/
  `ListOptions.Scope`、`Hit.Citation`、`DocumentSummary.Scope`/`EffectiveScope` 均为
  向后兼容增量字段。`Upsert`/`Ingest`/`Import`/`Query` 旧调用行为不变（默认
  `public`）；`QueryWithOptions`/`List` 可传显式调用方上下文，`Query` 无上下文时
  仅可见 public/默认 public 文档，显式 restricted 文档 fail closed。
- `KnowledgeBase.SetDocumentScope`/`DeleteDocumentScope`/`MigrateScopes` 提供管理员
  级 scope 更新/删除/增量迁移 API（调用方负责鉴权；`builtin/ai` 的 `/ai kb scope ...`
  统一要求 `admin` 并写入 `Action=ai.kb` 审计）。迁移按文档 ID 排序、支持
  `Limit`/`DryRun`/取消与幂等重跑，跳过损坏/不兼容记录且不触碰嵌入索引。
- `kb_search` 从事件派生调用方 chat/sender/群角色/账号命名空间并传入框架检索；
  工具输出与 `/ai kb query` 附带 `document_id`/`source`/`namespace`/`scope`/`score`
  citation 追踪串，`ai.tool` 审计对 `kb_search` 追加脱敏的 caller/scope/查询摘要/
  result IDs/citation 元数据（不记录查询明文、正文或密钥）；隐藏文档与不存在查询
  返回一致空结果。配置 `plugins.ai.kb.scope.default_visibility` 默认 `public`，
  可选 `restricted`，由 `--check` 静态校验。

### 显式 opt-in 的命令工具

`command.Definition.Tool`（`*command.ToolSpec`）非 nil 时才暴露为 AI 工具；默认 nil，**绝不**
自动暴露所有命令、管理命令或破坏性命令。`Definition.Flags []command.Argument` 可声明命名
flag（与位置参数同名/重复/非法类型会被 `Definition.Validate()` 拒绝）。

```go
def := command.Definition{
    Name:        "weather",
    Permissions: []string{"command:weather"},
    Arguments: []command.Argument{
        {Name: "city", Type: command.ArgText, Required: true},
        {Name: "days", Type: command.ArgInt, Default: "3", Min: ptr(1.0), Max: ptr(7.0)},
        {Name: "unit", Type: command.ArgText, Default: "c", Choices: []string{"c", "f"}},
    },
    Flags: []command.Argument{{Name: "verbose", Type: command.ArgBool, Default: "false"}},
    Tool: &command.ToolSpec{
        Name:            "cmd_weather",       // 空=cmd_<sanitized-name>
        Permission:      "ai.tool.cmd.weather", // 空=ai.tool.command.<name>
        RequireApproval: false,
    },
}
```

- `Definition.ToolName()`/`ToolPermission()`/`ToolDescription()`/`ToolRequiresApproval()`/
  `ToolTimeout()` 提供元数据；`ToolSchema()` 把位置参数/flag 映射为确定性 JSON Schema
  （`text/user→string`、`int→integer`、`float→number`、`bool→boolean`、`duration→string
  format=duration`；`Choices→enum`、`Default→default`、`Min/Max→minimum/maximum` 或
  duration 的 `x-min-seconds/x-max-seconds`、文本长度 `minLength/maxLength`、
  `Pattern→pattern`、`additionalProperties:false`；flag description 标注 `--name`）。
- `Definition.BuildToolInvocation(raw)` 严格按 schema 解码 JSON 参数（拒绝未知字段、错误类型、
  null、缺失必填参数/flag、Choices/Pattern/Min/Max 与 `Bind`/`BindFlags` 失败；缺省值与
  类型零值补齐；错误不回显原始参数值供审计）；`Definition.BindFlags(inv)` 独立校验已声明
  flags 并拒绝未声明 flag。
- `engine.Engine.CommandTools(kind)`/`CommandTool(kind,name)` 返回显式 opt-in 命令元数据与
  `Permissions`；停用分组/过期 matcher 不出现，不同命令定义声明相同暴露名由 `Engine.Validate()`
  报冲突且选择顺序确定（优先精确 kind、定义名、matcher ID、注册顺序）。
- `Engine.InvokeCommandTool(ctx, kind, ev, name, inv, emitter)` 在 handler 前再次校验命令权限
  （满足任一 `Permissions`；无 Authorizer 时 fail closed）与 `Bind`/`BindFlags`，用独立
  `engine.Context` 提供本次结构化 `Invocation`，效果写入传入 emitter（不触达平台），panic
  转为不含堆栈的错误。`builtin/ai` 在执行前同时校验工具权限与命令权限，因此仅持有工具权限
  无法提权执行管理员命令，仅持有命令权限也无法绕过工具权限；撤销任一权限后下一次调用/审批
  点击立即拒绝。

### 敏感工具审批（interaction tokens）

- `ai.Tool.RequiresApproval` 或命令 `ToolSpec.RequireApproval` 为 true 时，权限检查通过后不执行
  handler，而是通过 `engine.Context.OnInteractionChoiceResumable` 在既有 `interaction` 状态
  命名空间注册两个单次 token（“批准”/“拒绝”，描述符 kind=`ai.approval`，只保存
  `request_key`/`decision`）以及带 TTL 的待审批请求 `approval:<request_key>`，绑定当前用户与
  会话、TTL 由 `plugins.ai.tools.approval.ttl` 配置（默认 5m，`(0,1h]`），并发送带按钮的审批
  消息（标题与描述脱敏，不包含工具参数）。初始工具调用返回模型安全的待审批结果并审计
  `approval_pending`。
- 点击批准时 interaction Router 校验 TTL/用户/会话/单次消费；AI 插件重新解析工具、重新检查
  工具与命令权限，再经同一超时/并发/panic/审计管道执行，结果单独回复到会话并写入审计
  `ok`/`denied`/`error`。点击拒绝不执行 handler 并审计 `approval_denied`；过期
  `approval_expired`、错用户 `approval_wrong_user`、错会话 `approval_wrong_chat`、重放
  `approval_replayed`、取消 `approval_cancelled` 均不执行 handler 且写入 `ai.tool` 审计，
  无权限/已移除返回模型安全消息。
- 待审批参数/基础事件持久化在 `interaction` namespace 的 `approval:` key（启用 state 加密时
  随账号状态加密），终态/取消/过期立即清空参数并随 TTL 清理；token 记录不含参数。**Host 优雅
  Stop、滚动升级、重启、interactions/AI 插件 reload 后**，新实例按描述符加载请求、重新检查
  权限并执行一次；重放/过期/错用户/错会话仍拒绝并审计。`/ai stop` 取消当前 chat 待审批并
  审计；`Disable`/非优雅 `Close` 取消全部待审批、持久化 canceled 并审计；无描述符旧 token
  或禁用插件点击返回 `ErrNoHandler` 不执行；待审批 token 数与墓碑数均有上限。
- **非交互回退策略**：无 `interactions` 服务/无 emitter/令牌或审批状态创建/提示发送失败时固定
  fail closed 拒绝执行并审计 `approval_unavailable`；配置 `tools.approval.fallback` 仅接受
  `deny`（其他值配置校验失败），不提供静默放行。审批是同步工具循环的带外确认，不阻塞事件
  处理，也不持久化自动续跑原对话轮次。

### 可恢复交互 handler 描述符（#559）

- `interaction.Record` 新增可选 `handler_descriptor`（`version:1` + 稳定 `kind` + 有界
  字符串 `params`）；`engine.InteractionHandlerDescriptor.Validate()` 校验 schema 版本/长度/
  字符，错误为 `ErrInteractionDescriptorInvalid` / `ErrInteractionDescriptorUnsupported`。
- 注册 token：`Context.OnInteractionResumable` / `OnInteractionChoiceResumable` 或
  `InteractionSpec.HandlerDescriptor`；普通 `OnInteraction`/`OnInteractionChoice` 闭包保持
  进程内语义（重启后 `ErrNoHandler`）。
- 重建 handler：插件在 Setup 中用 `Context.Engine.RegisterResumableInteractionHandler(kind,
  factory)` 注册解析工厂（Engine 共享，Router 重载不丢失；同 kind 覆盖）；`interaction.NewRouter`
  新增 `Options.Engine`/`Options.FSM`，`Router.SetFSM`/`Router.RegisterResumableHandler` 为
  可选本地钩子。`builtin/interactions` 自动接线 `choice`（AwaitChoice）kind，`builtin/ai` 注册
  `ai.approval` kind。
- 点击时无进程内闭包但存在描述符：校验/解析成功则重建 handler 并照常 CAS 消费；缺失/未知/
  损坏描述符返回 `OutcomeNoHandler` + `ErrNoHandler`（可 `errors.Is` 识别 typed 描述符错误）
  且不消费记录；工厂存储错误返回非 nil error 并释放交互 ID claim 以重试。详见
  [交互回调与按钮路由](../04-operations/INTERACTIONS.md)。

### 范围限制

外部 WASM 插件工具注册尚未支持：需要 `#424` 能力宿主 ABI 扩展，当前不改变 WASM ABI；WASM
插件仍不能调用 `Context.AITools`。完整示例与测试见 `examples/plugins/aitools`（插件工具
`plugin_aitools_lookup` 与显式 opt-in 命令工具 `cmd_example`）。

## 相关

- [v2 插件 Quick Start](plugin-quickstart.md)
- [v2 兼容性矩阵](compatibility.md)
- [v2 架构约束](architecture.md)
- [v2 插件开发指南](plugin-development.md)
- [v2 插件类型化配置](plugin-config.md)
- [v2 插件服务与依赖](plugin-services.md)
- [v2 插件资源作用域](plugin-resources.md)
- [v2 插件测试指南](plugin-testing.md)
- [v2 插件命令注册辅助](plugin-commands.md)
- [v2 插件交付前校验](plugin-validation.md)
- [v2 插件 DX 审计与验收](plugin-dx-audit.md)
- [v2 命令系统](command-system.md)
- [v2 平台能力](../02-user-guides/PLATFORM_CAPABILITIES.md)
- 源码参考：`plugin/config_typed.go`、`plugin/services_typed.go`、`plugin/resources.go`、`plugin/commands.go`、`plugin/diagnose.go`、`plugin/plugintest/`、`plugin/nativedev/`、`plugin/core/`