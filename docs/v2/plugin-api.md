# v2 插件 API 参考

> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）

本文只列插件作者最常用的 v2 符号；以 `plugin/` 源码为准。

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
}
```

`Validate()` 校验 name/scope/source/isolation 组合、依赖语法与能力名（重复/未知能力会被拒绝）。`SourceBuiltin`/`SourceNative` 必须是 `IsolationInProc`；`SourceWASM` 必须是 `IsolationSandbox`；`SourceProcess` 会被显式拒绝（`process runtime not implemented (use wasm)`）。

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
    Setup          func(*Context) (any, error)
    Activate       func(*Context) error
    Deactivate     func(*Context) error
    Teardown       func(*Context) error
    Reload         func(prev any, ctx *Context) (any, error)
}

type Factory func() *Descriptor
```

- `Setup` 返回插件实例（`any`），可被其他插件通过依赖解析使用。
- `Setup` 在 standby 也会执行；`Activate` 只在拿到租约后执行。
- `Factory` 每次返回新 Descriptor；不得捕获共享可变状态。
- `ConfigSchema` 非空时，Host 在 `Setup` 前用 `plugin.ValidateConfig` 校验 `plugins.<name>`（未知键/类型/必填），并把填好默认值的新 map 放入 `Context.Config`；`plugins.<name>.enabled` 是保留键。
- `ValidateConfig` 可选钩子（#440）在 `ConfigSchema` 通用校验通过后执行，输入是填充默认值后的配置副本；必须无 IO、无副作用，返回带配置路径的错误。Host Setup 与 `remilia --check`（`Registry.ValidatePluginConfigs`）共用该钩子，供 `builtin/workflow` 校验嵌套规则文档。
- `Reload` 可选：原地重载并返回替换实例；返回 error 时保留旧实例，matcher/定时器/Bus 订阅保留。Host 在调用原地 Reload 前会重新执行该插件的最新 `ConfigSchema` + `ValidateConfig`；校验失败直接返回且旧实例/旧配置不变（#440）。

## plugin.ConfigSchema / ValidateConfig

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
- #425 扩展字段：`Enum []string`、`Pattern`/`Regex`、`Min`/`Max *float64`（数值/字符串 rune 长度/列表长度，闭区间）、`Secret bool`、`MustExist bool`（file_path）、`RequiredIf *ConfigCondition`、`When *ConfigCondition`；`ConfigCondition{Key, Op, Value, Values}` 支持 `equals`/`not_equals`/`in`/`not_in`/`non_empty`/`empty`。`ConfigField.IsSecret()` 判定脱敏字段；错误/日志不回显 secret 值。详见 [v2 插件开发指南](plugin-development.md) 与 [WASM 插件开发指南](../06-plugins/wasm-plugin-development.md)。
- 未声明的键报错（未知键）；`null` 等价缺失（`Required` 报错，否则填 `Default`）；已知键按类型归一化（如整数值 float → int、`[]any` → `[]string`）。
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

`HostConfig` 关键字段：`Scope`、`Account`、`Registry`、`Emitter`、`State`、`Engine`、`FSM`、`Scheduler`、`I18n`、`Logs`、`Config`、`Services`、`Disabled`、`Logger`、`Bus`、`Resolver`、`SetupTimeout`、`Primitives`（`clock.Source`，#441；缺省为真实实现）。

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
| `Emitter` | `effect.Emitter` |
| `State` | `state.Store`（账号隔离） |
| `Engine` | `*engine.Engine` |
| `Services` | `map[string]any`；账号 Host 注入 `platform` |
| `FSM` | `*fsm.Manager` |
| `Scheduler` | `*scheduler.Scheduler` |
| `I18n` | `*i18n.Bundle` |
| `Logs` | `*logbuf.Buffer` |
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

## 依赖生命周期

依赖在 `Setup` 时一次性注入 `Context.Services`，之后的生命周期规则如下：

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
plugin.SourceProcess // process（未实现；Validate 拒绝，使用 wasm）

plugin.IsolationInProc
plugin.IsolationSandbox
plugin.IsolationProcess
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
| `Get(key) (any, bool)` / `Set(key, value)` | 请求内扩展 |
| `Context() context.Context` | 标准 context |
| `HandlerID()` / `MatcherGroup()` | 稳定标识/插件分组 |
| `Clock()` / `Random()` / `IDGenerator()` | 注入的时间/随机/ID 原语（#441）；默认真实实现 |
| `Now()` / `NewID(prefix)` / `RandIntN(n)` / `RandFloat64()` | 使用注入原语的便捷方法 |

`Engine.SetPrimitives(clock.Source)` / `Engine.SetClock(func() time.Time)` 用于在测试或确定性回放中注入这些原语；`SetPrimitives` 未设置字段保留现有实现。插件 handler 应优先使用 `engine.Context`/`plugin.Context` 的便捷方法或 `HTTPClient(service)`，而不是直接调用 `time.Now`、`math/rand` 或自建 `http.Client`，这样确定性模式和 cassette record/replay 才能覆盖该行为。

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
| `Remove(name)` / `RemoveByPrefix(prefix)` | 删除 |
| `RunNow(ctx, name) error` | 立即执行 |
| `RunDue(ctx) error` | 同步执行全部到期任务并等待完成（按注册顺序；确定性回放/测试使用，#441） |
| `NextDue() (time.Time, bool)` | 下一个待执行计划时间（确定性回放按虚拟时间推进，#441） |
| `Jobs() []string` / `Names() []string` | 查看 |
| `AddCronWithOptions(name, expr, CronJobOptions, fn) error` | 扩展 cron：IANA 时区、可选秒、描述符、jitter、singleton、missed policy（#431） |
| `Stats() Stats` | scheduler 累计指标快照（scheduled/runs/missed/leader skips/retention cleanup/corrupt/stale commits） |

账号 scheduler 在 `Activate` 后启动；`fn` 应使用 `pctx.Emitter` 发效果。`scheduler.New` 支持 `WithClock`、`WithPrimitives(clock.Source)` 与 `WithTimeSource(clock.TimerSource)`；传入 `*clock.Virtual` 时 ticker 也由虚拟时间驱动。持久化/HA 选项（additive）：`WithState(state.Store)`、`WithNamespace`、`WithOwnership(Ownership)`、`WithMissedPolicy`、`WithMaxBackfill`、`WithCronDefaults`、`WithHistoryRetention`、`WithMaxRetainedJobs`、`WithClaimRetention`。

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
- 保护上限：每实例 64 个指标族、每族每次抓取最多 256 个样本（按标签确定性排序后截断并去重）、标签值截断 256 字节；标签/help/原因中的 admin token 与插件配置密钥被替换为 `<redacted>`。
- 采集回调在独立超时（`control.Config.PluginMetricTimeout`，默认 2s）和 panic 恢复下运行；单个采集器 panic/超时只跳过该族，不使 `/metrics` 失败。
- Setup/Activate/Reload 会话暂存后原子发布；失败、超时、Disable、Teardown 移除，无重复采集。

### 健康

`pctx.Health.Set(state, reason)` 注册/更新当前实例健康：`healthy` 可空原因，`degraded`/`unhealthy` 必须带非空原因，原因截断至 512 字节。`GET /api/v1/plugins/health` 返回按插件/scope/账号稳定排序的条目（仅包含显式上报过的插件），原因经过 token/配置密钥脱敏。健康默认**不影响** `/readyz`；只有显式设置 `admin.plugin_health_affects_ready: true`（`control.Config.PluginHealthAffectsReady`）时，存在 `unhealthy` 插件才让 `/readyz` 返回 503（`degraded` 不阻塞）。`/healthz` 始终不受影响。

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
- 安全边界：请求体最多 1 MiB（超限 413）；响应在独立超时内缓冲，最多 256 KiB（超限 502）；handler panic 恢复为 500 `plugin_panic`；错误、响应头与响应体（含常见 Bearer/userinfo/query 凭据形态与 token/配置密钥）统一脱敏为 `<redacted>`；危险/非法响应头被丢弃。

### 生命周期

所有扩展注册属于当前 Setup/Activate/Reload 生命周期会话：`Setup`/`Activate`/`Reload` 成功后才原子替换当前生效集合；失败或超时丢弃暂存并关闭会话（迟到注册返回 `ErrExtensionClosed`），不留下指标/健康/检查/路由。Disable/Teardown 立即撤销全部注册；旧实例保存的 `Health` 句柄随后失效（返回 `ErrExtensionClosed`）。同实例 `Setup→Activate` 与幂等 `Reload` 保留健康句柄，替换实例的 `Reload` 轮换健康代次。

完整可运行示例与测试见 `examples/plugins/opsstatus`（[源码](https://github.com/KomeiDiSanXian/remilia/tree/master/examples/plugins/opsstatus)，含指标、健康状态、doctor 检查、viewer/operator admin 路由及 httptest 验收）。

## 相关

- [v2 插件开发指南](plugin-development.md)
- [v2 命令系统](command-system.md)
- [v2 平台能力](../02-user-guides/PLATFORM_CAPABILITIES.md)
- `plugin/manifest.go`、`plugin/host.go`、`plugin/registry.go`、`plugin/extensions.go`
