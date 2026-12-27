# v2 插件资源作用域（plugin.Resources）

> 状态：当前（Extension API；#795）。适用于 framework v2.x 的原生 Go 插件。

`plugin.Resources` 是插件作者可选使用的生命周期绑定资源作用域，用来统一管理后台
worker goroutine、派生 context、`io.Closer`、清理函数与 cancel 函数。它是增量 API：
Host 生命周期顺序（`Setup → Activate → Deactivate → Teardown`，以及可选原地
`Reload`）不变，已有手写生命周期代码继续有效；Host 不会自动接管插件内部创建的
每个资源。

## API

```go
type Resources struct{ /* ... */ }

func NewResources(ctx *plugin.Context) *plugin.Resources

func (r *plugin.Resources) Go(fn func(context.Context))
func (r *plugin.Resources) AddCloser(c io.Closer)
func (r *plugin.Resources) AddCleanup(name string, fn func() error)
func (r *plugin.Resources) AddCancel(fn context.CancelFunc)

func (r *plugin.Resources) Start(ctx context.Context) error
func (r *plugin.Resources) Stop(ctx context.Context) error
func (r *plugin.Resources) Close(ctx context.Context) error
func (r *plugin.Resources) Running() int

var ErrResourcesClosed = errors.New("plugin: resources: scope is closed")
var ErrResourcesActive = errors.New("plugin: resources: previous workers are still running")
```

`NewResources` 捕获 `pctx.Ctx` 的值作为基础 context；传入 `nil` 或 `Ctx == nil`
时回退到 `context.Background()`。Host 传给 `Setup`/`Activate` 的 `pctx.Ctx` 是带
超时的操作 context，并在钩子返回后立即取消；因此 `NewResources` 使用
`context.WithoutCancel` 只继承其中的 Value，不继承取消与截止时间，worker 的取消由
`Stop`/`Close` 显式控制。所有方法对 `nil` `*Resources`、`nil` context、
`nil` worker/cleanup/closer/cancel 都是安全的空操作或默认行为。

## 生命周期阶段归属

| 阶段 | 应做的操作 | 语义 |
|---|---|---|
| `Setup`（含 standby/Prepare） | `NewResources(pctx)`；用 `Go`、`AddCloser`、`AddCleanup`、`AddCancel` 登记资源 | 只登记，不启动 worker；不得在 `Setup` 中直接起后台 goroutine |
| `Activate` | `res.Start(pctx.Ctx)` | 启动所有已登记 worker；若此前已启动，`Start` 幂等无副作用 |
| `Deactivate` | `res.Stop(pctx.Ctx)` | 取消并等待 worker 退出；保留注册，便于再次 `Start` |
| `Teardown` | `res.Close(pctx.Ctx)` | 停止 worker，按 LIFO 执行全部清理，标记作用域关闭并拒绝新注册 |
| `Reload`（原地） | 成功提交后由插件关闭被替换的旧作用域；失败时不动旧作用域 | 失败必须保持旧实例/旧作用域继续运行；见下文失败与回滚 |

```go
type pluginInstance struct {
    res *plugin.Resources
}

func newDescriptor() *plugin.Descriptor {
    var inst *pluginInstance
    return &plugin.Descriptor{
        Manifest: plugin.Manifest{/* ... */},
        Setup: func(pctx *plugin.Context) (any, error) {
            res := plugin.NewResources(pctx)
            res.Go(func(ctx context.Context) {
                // 只在 Activate/Start 之后运行；从派生 ctx 感知取消。
                <-ctx.Done()
            })
            res.AddCleanup("flush-cache", func() error {
                return flushCache()
            })

            if err := openBackend(); err != nil {
                // Host 不会替失败且未返回实例的 Setup 关闭资源；必须自行回收。
                _ = res.Close(pctx.Ctx)
                return nil, err
            }
            res.AddCloser(backend)
            res.AddCancel(cancelSomething)

            inst = &pluginInstance{res: res}
            return inst, nil
        },
        Activate: func(pctx *plugin.Context) error {
            return inst.res.Start(pctx.Ctx)
        },
        Deactivate: func(pctx *plugin.Context) error {
            return inst.res.Stop(pctx.Ctx)
        },
        Teardown: func(pctx *plugin.Context) error {
            return inst.res.Close(pctx.Ctx)
        },
    }
}
```

## 取消与并列语义

- **不在 standby 启动**：`Setup` 中通过 `Go` 登记的 worker 在 `Start` 前不会运行，
  因此 Prepare/standby 阶段不会提前产生副作用。
- **每次运行独立派生 context**：每个 worker 每次启动都通过
  `context.WithCancel(基础 context)` 获得独立 context，保留父 context 的 Value；
  基础 context 使用 `context.WithoutCancel(pctx.Ctx)` 脱离 Host 的 Setup/Activate
  超时操作 context（否则 hook 返回即取消，后台 worker 会被误杀）。`Stop` 只取消这些
  派生 context，不会取消生命周期父 context。
- **运行中新增**：`Start` 后调用 `Go` 会立即启动该新增 worker；`Stop` 后、下一次
  `Start` 前调用 `Go` 只登记，等下一次 `Start` 一起启动。
- **保留注册**：`Stop` 保留全部 worker 注册；后续 `Start` 会重新启动一轮新 worker。
  `Close` 后 `Start` 返回 `ErrResourcesClosed`，`Go`/`Add*` 调用被静默忽略
  （不 panic、不启动、不泄漏）。
- **Stop 幂等与超时**：`Stop(ctx)` 取消当前 worker 并等待退出；若 `ctx` 先结束，
  立即返回 `errors.Join` 合并的上下文错误与未退出数量错误，不创建额外的等待
  goroutine；未退出的 worker 仍被记录，后续 `Stop`/`Close` 继续等待。重复 `Stop`
  幂等；若上一次 `Stop` 超时仍有 worker 未退出，`Start` 返回 `ErrResourcesActive`
  以避免同一 worker 注册并发重跑。
- **Start 幂等**：已运行时再次调用 `Start` 直接返回 `nil`，不会重复启动 worker。
  传入已取消的 `ctx` 时返回 `ctx.Err()` 且不启动。
- **Close 幂等**：首次 `Close` 返回合并错误；之后的 `Close` 返回 `nil`（即使首次
  返回过错误）。并发的后续 `Close` 会等待进行中的 `Close`，并受调用方 `ctx` 约束。
- **Running**：返回当前仍存活的 worker goroutine 数量，仅用于诊断/测试观察。

## 清理顺序、错误与 panic

`Close(ctx)` 的执行顺序固定为：

1. 标记作用域为已关闭，拒绝后续 `Go`/`Add*` 注册，并快照已登记清理项；
2. 停止并等待 worker（等价于 `Stop(ctx)`）；
3. 按 **LIFO** 顺序执行全部 `AddCleanup`、`AddCloser`、`AddCancel` 登记项；
4. 用 `errors.Join` 合并停止错误与全部清理错误后返回。

- 即使上一步 `Stop` 因上下文结束而超时，`Close` 仍会执行全部清理，并在返回值中
  同时包含停止错误与清理错误。
- 单个清理项返回错误不会中断后续清理；错误以 `plugin: resources: cleanup "<name>": ...`
  包装，保留 `errors.Is`/`errors.As` 链。
- 清理函数 panic 会被恢复为错误并继续执行剩余清理。
- worker panic 会被恢复并记录，在回收该 worker 的 `Stop`/`Close` 返回错误中体现，
  不会让进程崩溃。
- `Stop` 只停止 worker，不执行清理项；清理项只在 `Close` 执行且只执行一次。

## 失败与回滚规则

- **Setup 失败**：`Setup` 返回错误时 Host 只清理本次尝试的注册，不会关闭未返回实例；
  插件必须在返回错误前自行 `res.Close(pctx.Ctx)` 回滚已登记 worker/清理项。
- **Setup 超时**：Host 对超时 Setup 的迟到实例只做有限的 `io.Closer` 兜底；插件应把
  耗时 IO 放在可取消的 `pctx.Ctx` 上，并在错误路径显式 `Close`。由于 worker 在
  `Start` 前不运行，未 `Start` 的作用域不会在 standby 阶段产生后台工作。
- **Activate 失败**：Host 会回滚并调用 `Deactivate`/`Teardown`；若 `Start` 后
  `Activate` 返回错误，`Deactivate` 的 `Stop` 与 `Teardown` 的 `Close` 负责回收。
- **原地 Reload 失败**：不要提前 `Start` 新作用域或 `Close` 旧作用域；失败路径必须
  关闭本次尝试构造的半成品新作用域并返回错误，旧实例与旧作用域保持可继续使用。
- **原地 Reload 成功替换**：若返回了新实例/新作用域，由插件在确认提交成功后关闭旧
  作用域；返回 `prev` 的幂等重载不要重复关闭旧作用域。失败时 Host 若拿到不同的
  `io.Closer` 新实例会尝试关闭它，但插件仍应自行清理未返回的资源。
- **Teardown + Setup 路径（无 `Reload` 钩子）**：Host 先调用旧实例的 `Deactivate`
  与 `Teardown`（关闭旧作用域），再 `Setup`/`Activate` 新实例。
- **Disable/Teardown**：`Deactivate` 调用 `Stop`、`Teardown` 调用 `Close`；`Close`
  的错误会经 Host teardown 路径合并返回。

## 内置插件示例

`builtin/ratelimit`（清理过期封禁/窗口）、`builtin/auditlog` 与 `builtin/messagelog`（周期保留清理）已采用 `plugin.Resources` 管理后台 worker：`Setup` 创建作用域并登记 worker/存储 closer，`Activate` 启动、`Deactivate` 停止、`Teardown`/`Close` 关闭资源并等待 worker 退出后再关闭存储。测试钩子（`newTicker`、`onPurge`/`onRetention`、直接 `startPurge`/`startRetention` 与手工构造 `Plugin`）保持兼容。

## 确定性测试建议

测试 worker 启停、取消与清理顺序时使用 channel/barrier、`context.WithCancel` 或
`testing/synctest` 虚拟时钟，不依赖 `time.Sleep` 或真实耗时阈值；断言 `Stop`/`Close`
返回后 worker 已退出、`Running() == 0` 且清理顺序为 LIFO。
