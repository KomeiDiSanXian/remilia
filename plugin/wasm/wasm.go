// Package wasm 提供 v2 的 WASM 插件运行时（#186 / #424）。
//
// 运行时基于纯 Go 的 wazero，不需要 cgo；插件在独立的内存沙箱中执行，只能
// 调用宿主显式注册的 remilia_host 函数。Manifest 必须同时满足：
//
//   - APIVersion == "v2"
//   - Source == plugin.SourceWASM
//   - Isolation == plugin.IsolationSandbox
//
// # Capabilities（#424）
//
// 宿主能力默认全部拒绝。Manifest.Capabilities 显式声明 state/config/scheduler/
// audit/http/media/i18n 后，对应宿主函数才可调用；未授予能力时调用会返回结构化
// typed error、写入 wasm.capability.denied 审计记录并累计指标/日志。旧的无能力
// 声明 WASM 产物仍可加载并继续使用 host_log/host_now 与基础事件效果。
//
// # ABI
//
// guest 模块必须导出：
//
//	memory                        线性内存
//	alloc(size i32) -> ptr i32    在 guest 内存中分配 size 字节
//	handle(ptr i32, len i32) i64  处理一个 JSON 请求
//
// handle 的返回值把响应位置打包成 (outPtr<<32)|outLen；outLen 为 0 表示没有
// 效果。宿主把请求写入 alloc 返回的地址，调用 handle 后按打包的地址读取
// 响应。请求/响应都是版本化 JSON：
//
//	{"schema":1,"op":"event","event":{...}}
//	{"schema":1,"op":"command","event":{...},"command":{...}}
//	{"schema":1,"op":"timer","event":{...},"timer":{...}}
//	{"schema":1,"effects":[...],"error":""}
//
// guest 可以导入 remilia_host 模块：
//
//	host_log(level i32, ptr i32, len i32)  level: 0=debug 1=info 2=warn 3=error
//	host_now() -> i64                      Unix 毫秒
//	host_state(reqPtr, reqLen, outPtr, outCap) -> i64
//	host_config(...) / host_scheduler(...) / host_audit(...)
//	host_http(...) / host_media(...) / host_i18n(...)
//
// 能力函数的返回值为 (status<<32)|written，响应为 {"ok":true,"result":...} 或
// {"ok":false,"error":{"code":...,"message":...}}。所有能力都受 CallTimeout
// 与 ResponseSizeMax 限制。
//
// WASI 与其他导入默认全部拒绝；需要文件/网络能力的插件必须通过宿主函数
// 显式提供，而不是直接导入 wasi_snapshot_preview1。
//
// # 事件桥接
//
// Descriptor 在 plugin.Host 中 Setup 时，如果 Context.Engine 非空，会按
// Options.Events（默认 group_message/private_message/guild_message/interaction）
// 注册 engine matcher。命中后调用 guest，并把效果提交到 engine.Context 的
// EmitTo/EmitToTarget（Action/Target/Message 保留；event/command 操作默认 chat
// 固定为触发事件会话，effect.proactive=true 时允许显式跨会话）。node/cluster
// 作用域通过 plugin.Host.DispatchEvent 显式分发（#424）。
//
// # 沙箱限制
//
// 默认 256 页内存（16 MiB）、单次调用 5s 超时、单次响应 1 MiB、模块文件
// 50 MiB、并发 8。超时后 wazero 会关闭该实例（WithCloseOnContextDone），再次
// 调用会返回 ErrClosed，需要 Host 重载插件；其他插件实例不受影响。并发超限、
// 响应超限与 HTTP 策略拒绝只拒绝本次调用，不关闭实例。
//
// # 信任
//
// Load/Factory/New 本身不做任何信任校验。配置了 plugin.Registry 的信任
// 策略时，调用方必须通过 Options.Registry 传入同一个 Registry；加载器会在
// 编译/实例化之前调用 Registry.Verify（#239），校验失败时不会执行任何 guest
// 代码。直接使用 New 而不传 Registry 表示调用方自行承担验证责任。
//
// # 生命周期
//
// Factory 返回的 plugin.Factory 每次调用都产生新的 Descriptor；Setup 创建
// 独立 wazero.Runtime 并实例化模块，Teardown 关闭实例并停止该实例注册的
// 定时器（Host 也会对实现了 io.Closer 的实例再次 Close，*Plugin 的 Close 是
// 幂等的）。Reload 走 Teardown + Setup，因此会得到全新的线性内存与运行时。
package wasm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// APIVersion 声明 WASM 插件必须声明的插件 API 版本（与 plugin.APIVersion 一致）。
	APIVersion = plugin.APIVersion
	// SchemaVersion 是请求/响应 JSON 的 schema 版本。
	SchemaVersion uint32 = 1
	// HostModuleName 是宿主函数所在的导入模块名。
	HostModuleName = "remilia_host"

	// ExportMemory 是 guest 必须导出的线性内存。
	ExportMemory = "memory"
	// ExportAlloc 是 guest 必须导出的分配函数。
	ExportAlloc = "alloc"
	// ExportHandle 是 guest 必须导出的事件处理函数。
	ExportHandle = "handle"

	// HostLog 是日志宿主函数，签名 (level, ptr, len)。
	HostLog = "host_log"
	// HostNow 是返回 Unix 毫秒的宿主函数。
	HostNow = "host_now"
	// HostState 是作用域状态宿主函数（需要 state 能力）。
	HostState = "host_state"
	// HostConfig 是只读配置宿主函数（需要 config 能力）。
	HostConfig = "host_config"
	// HostScheduler 是定时器宿主函数（需要 scheduler 能力）。
	HostScheduler = "host_scheduler"
	// HostAudit 是审计写入宿主函数（需要 audit 能力）。
	HostAudit = "host_audit"
	// HostHTTP 是受控 HTTP 宿主函数（需要 http 能力）。
	HostHTTP = "host_http"
	// HostMedia 是媒体引用宿主函数（需要 media 能力）。
	HostMedia = "host_media"
	// HostI18N 是 i18n 文本宿主函数（需要 i18n 能力）。
	HostI18N = "host_i18n"

	// DefaultMemoryLimitPages 是默认内存上限（256 页 = 16 MiB）。
	DefaultMemoryLimitPages uint32 = 256
	// DefaultCallTimeout 是单次 handle/alloc 调用的默认超时。
	DefaultCallTimeout = 5 * time.Second
	// DefaultResponseSizeMax 是单次响应的默认字节上限（1 MiB）。
	DefaultResponseSizeMax uint32 = 1 << 20
	// DefaultMaxModuleBytes 是 .wasm 文件的默认上限（50 MiB）。
	DefaultMaxModuleBytes int64 = 50 << 20
	// DefaultMaxConcurrency 是同一插件实例允许的最大并发调用数（其余立即拒绝）。
	DefaultMaxConcurrency = 8
	// MaxConcurrencyLimit 是 MaxConcurrency 允许配置的上限。
	MaxConcurrencyLimit = 1024
	// maxMemoryPages 是 wazero 允许的最大内存页数（4 GiB）。
	maxMemoryPages uint32 = 65536
)

// 沙箱错误。调用方用 errors.Is 判断类别，错误文本包含插件名。
var (
	// ErrInvalidManifest 表示 Manifest 与 WASM 运行时要求不符。
	ErrInvalidManifest = errors.New("wasm: invalid manifest")
	// ErrInvalidOptions 表示 Options 超出 wazero 支持的范围。
	ErrInvalidOptions = errors.New("wasm: invalid options")
	// ErrInvalidEventKind 表示 events 配置包含未知事件类型。
	ErrInvalidEventKind = errors.New("wasm: invalid event kind")
	// ErrUnsupportedSource 表示 Manifest.Source 不是 wasm。
	ErrUnsupportedSource = errors.New("wasm: unsupported plugin source")
	// ErrUntrusted 表示 Registry.Verify 拒绝加载。
	ErrUntrusted = errors.New("wasm: trust verification failed")
	// ErrModuleTooLarge 表示 .wasm 文件超过 MaxModuleBytes。
	ErrModuleTooLarge = errors.New("wasm: module file too large")
	// ErrImportDenied 表示模块导入了 remilia_host 之外的模块/函数。
	ErrImportDenied = errors.New("wasm: import denied")
	// ErrCompile 表示模块无法编译。
	ErrCompile = errors.New("wasm: compile module")
	// ErrInstantiate 表示模块无法实例化（内存超限、导入签名不符等）。
	ErrInstantiate = errors.New("wasm: instantiate module")
	// ErrMissingExport 表示缺少必需导出。
	ErrMissingExport = errors.New("wasm: missing required export")
	// ErrExportSignature 表示导出签名与 ABI 不符。
	ErrExportSignature = errors.New("wasm: export signature mismatch")
	// ErrCallTimeout 表示 handle/alloc 超过 CallTimeout。
	ErrCallTimeout = errors.New("wasm: call timed out")
	// ErrCallFailed 表示 guest trap 或调用失败。
	ErrCallFailed = errors.New("wasm: call failed")
	// ErrMemoryAccess 表示 guest 返回的指针/长度越界，或 alloc 返回值非法。
	ErrMemoryAccess = errors.New("wasm: invalid guest memory access")
	// ErrResponseTooLarge 表示响应超过 ResponseSizeMax。
	ErrResponseTooLarge = errors.New("wasm: response too large")
	// ErrProtocol 表示请求/响应 JSON 不符合 schema。
	ErrProtocol = errors.New("wasm: protocol error")
	// ErrGuest 表示 guest 在响应 error 字段中报告失败。
	ErrGuest = errors.New("wasm: guest returned error")
	// ErrClosed 表示插件实例已关闭（Teardown 或超时后）。
	ErrClosed = errors.New("wasm: plugin is closed")
	// ErrCapabilityDenied 表示宿主函数对应的能力未被授予（#424）。
	ErrCapabilityDenied = errors.New("wasm: capability denied")
	// ErrLimitExceeded 是沙箱/宿主资源限制错误的公共基类（#424）。
	ErrLimitExceeded = errors.New("wasm: limit exceeded")
	// ErrConcurrencyLimit 表示同一实例并发调用超过 MaxConcurrency（#424）。
	ErrConcurrencyLimit = errors.New("wasm: concurrency limit exceeded")
	// ErrHostCall 表示宿主函数调用返回内部错误。
	ErrHostCall = errors.New("wasm: host call failed")
	// ErrHostRequest 表示宿主函数请求参数非法/畸形。
	ErrHostRequest = errors.New("wasm: invalid host request")
	// ErrHostDenied 表示宿主策略拒绝（例如 HTTP allowlist/secret 引用）。
	ErrHostDenied = errors.New("wasm: host request denied")
	// ErrHTTPTargetDenied 表示受控 HTTP 的目标地址（字面量 IP 或 DNS 解析结果）
	// 命中回环/私有/链路本地/ULA/多播/未指定/元数据等禁止网络策略（#683）。
	// 它是 ErrHostDenied 的子类，便于同时按 denied 与 SSRF 目标拒绝分类。
	ErrHTTPTargetDenied = fmt.Errorf("%w: http target address denied", ErrHostDenied)
	// ErrHostTimeout 表示宿主函数内部操作超时（例如受控 HTTP）。
	ErrHostTimeout = errors.New("wasm: host operation timed out")
	// ErrUnavailable 表示能力可用但宿主侧依赖未配置（scheduler/i18n/media 等）。
	ErrUnavailable = errors.New("wasm: capability backend unavailable")
	// ErrConflict 表示定时器/状态等宿主资源冲突。
	ErrConflict = errors.New("wasm: conflict")
	// ErrNotFound 表示宿主资源不存在。
	ErrNotFound = errors.New("wasm: not found")
)

// ValidateOptions 校验一份 wasm.Options（含默认值归一化后的范围与 HTTP 策略）。
//
// 供配置层在 --check/解析阶段不触碰文件系统时预检沙箱限制与 HTTP allowlist。
func ValidateOptions(opts Options) error {
	opts = opts.normalized()
	return opts.validate()
}

// Options 是沙箱资源限制与宿主能力配置；零值表示使用安全默认值。
type Options struct {
	// MemoryLimitPages 是线性内存上限（64 KiB/页），默认 256。
	MemoryLimitPages uint32
	// CallTimeout 是 alloc/handle 单次调用超时，默认 5s。
	CallTimeout time.Duration
	// ResponseSizeMax 是 handle 响应字节上限，默认 1 MiB。
	ResponseSizeMax uint32
	// MaxModuleBytes 是 .wasm 文件字节上限，默认 50 MiB。
	MaxModuleBytes int64
	// MaxConcurrency 是同一实例同时接受的最大调用数，默认 8。
	// 超限调用立即返回 typed ErrConcurrencyLimit，不关闭实例。
	MaxConcurrency int
	// Logger 接收 guest 通过 host_log 输出的日志；默认 slog.Default()。
	// Host Setup 时优先使用 plugin.Context.Logger。
	Logger *slog.Logger
	// Registry 是宿主插件注册表；配置了信任策略时，加载器会在执行 guest
	// 代码前调用 Registry.Verify。nil 表示不做加载期信任校验。
	Registry *plugin.Registry
	// Events 是桥接到引擎的事件类型；nil/空表示 DefaultEventKinds()。
	// 仅在 plugin.Context.Engine 非空时生效。
	Events []event.Kind
	// Now 覆盖 host_now 的时间源，便于确定性测试；nil 表示 time.Now。
	// Host Setup 时会优先使用 plugin.Context.Clock。
	Now func() time.Time
	// Config 是直接使用 New 时的只读插件配置；经 Host 加载时使用
	// Host 已按 ConfigSchema 校验的 Context.Config。
	Config map[string]any
	// ConfigSchema 声明 plugins.<name> 的配置校验规则；Factory 返回的
	// Descriptor 会携带它，由 Host/Registry 在 Setup 前完成校验与默认值填充。
	ConfigSchema []plugin.ConfigField
	// State 是直接使用 New 时的状态存储；经 Host 加载时使用 Context.State。
	// 实际访问总是再叠加账号 + 插件名前缀实现命名空间隔离。
	State state.Store
	// Scheduler 是直接使用 New 时的定时器后端；经 Host 加载时使用 Context.Scheduler。
	Scheduler *scheduler.Scheduler
	// Emitter 是直接使用 New 时定时器/主动效果的出口；经 Host 加载时使用 Context.Emitter。
	Emitter effect.Emitter
	// I18n 是直接使用 New 时的 locale bundle；经 Host 加载时使用 Context.I18n。
	I18n *i18n.Bundle
	// Media 是直接使用 New 时的媒体缓存；经 Host 加载时读取 Context.Services[ServiceMedia]。
	Media media.Store
	// Audit 是直接使用 New 时的审计回调；经 Host 加载时使用 Context.Audit。
	Audit func(plugin.AuditRecord)
	// Account 是直接使用 New 时的账号标识；经 Host 加载时使用 Context.Account。
	Account *identity.AccountRef
	// HTTPPolicy 是 http 能力的 allowlist/大小/超时/secret 策略（#424/#683）。
	HTTPPolicy HTTPPolicy
	// HTTPClient 覆盖受控 HTTP 的客户端（测试/回放注入）；nil 使用禁止代理与
	// 重定向、带 DNS 解析校验与 IP pinning 的默认客户端。注入客户端会绕过
	// 默认拨号器，仅应用于受信任的回放/测试场景。
	HTTPClient HTTPDoer
	// HTTPResolver 覆盖默认受控 HTTP 的主机名解析（确定性测试/嵌入注入）；
	// nil 使用 net.DefaultResolver.LookupNetIP。解析结果会逐条校验 IP 策略，
	// 选中地址以字面量 IP 拨号（防止 DNS rebinding）。
	HTTPResolver HTTPResolveFunc
	// HTTPDialContext 覆盖默认受控 HTTP 在校验并固定目标 IP 后的底层直连拨号
	// （确定性测试/嵌入注入）；nil 使用带超时/keepalive 的 net.Dialer。
	HTTPDialContext HTTPDialFunc
	// HostCallObserver 在每次 guest 调用宿主函数后收到一份观察记录（#425）。
	//
	// 记录包含函数名、能力、脱敏后的请求/响应 JSON（能力函数）、状态码与
	// 结构化错误；host_log/host_now 也会被记录。请求/响应/错误中的已配置
	// secret 与 JSON 转义形态统一替换为 [REDACTED]（#915）。观察者在 guest
	// 调用期间同步执行（持有实例调用锁），必须快速返回且不得回调 Plugin 方法。
	// nil 表示不观察。
	HostCallObserver func(HostCall)
}

func (o Options) normalized() Options {
	if o.MemoryLimitPages == 0 {
		o.MemoryLimitPages = DefaultMemoryLimitPages
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = DefaultCallTimeout
	}
	if o.ResponseSizeMax == 0 {
		o.ResponseSizeMax = DefaultResponseSizeMax
	}
	if o.MaxModuleBytes <= 0 {
		o.MaxModuleBytes = DefaultMaxModuleBytes
	}
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = DefaultMaxConcurrency
	}
	if len(o.Events) == 0 {
		o.Events = DefaultEventKinds()
	} else {
		o.Events = dedupeEventKinds(o.Events)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	o.ConfigSchema = append([]plugin.ConfigField(nil), o.ConfigSchema...)
	o.HTTPPolicy = normalizedHTTPPolicy(o.HTTPPolicy)
	return o
}

func (o Options) validate() error {
	if o.MemoryLimitPages > maxMemoryPages {
		return fmt.Errorf("%w: memory_limit_pages %d exceeds %d", ErrInvalidOptions, o.MemoryLimitPages, maxMemoryPages)
	}
	if o.MaxConcurrency > MaxConcurrencyLimit {
		return fmt.Errorf("%w: max_concurrency %d exceeds %d", ErrInvalidOptions, o.MaxConcurrency, MaxConcurrencyLimit)
	}
	for _, kind := range o.Events {
		if !isSupportedEventKind(kind) {
			return fmt.Errorf("%w: %q", ErrInvalidEventKind, kind)
		}
	}
	if err := validateHTTPPolicy(o.HTTPPolicy); err != nil {
		return err
	}
	return nil
}

// Plugin 是一个已实例化的 WASM 插件。
//
// guest 调用在内部串行化；并发超过 MaxConcurrency 的调用立即返回
// ErrConcurrencyLimit。Teardown/Close 之后的调用返回 ErrClosed。
type Plugin struct {
	manifest        plugin.Manifest
	opts            Options
	name            string
	logger          *slog.Logger
	loggerHasPlugin bool

	runtime wazero.Runtime
	module  api.Module
	alloc   api.Function
	handle  api.Function

	mu            sync.Mutex // 串行化 guest 调用并保护 closed/runtime 关闭
	closed        bool
	runtimeClosed bool
	slots         chan struct{}

	scope      plugin.Scope
	account    *identity.AccountRef
	stateStore state.Store
	configJSON []byte
	configErr  error
	scheduler  *scheduler.Scheduler
	emitter    effect.Emitter
	audit      func(plugin.AuditRecord)
	i18n       *i18n.Bundle
	media      media.Store
	now        func() time.Time

	httpPolicy       HTTPPolicy
	httpClient       HTTPDoer
	httpResolver     HTTPResolveFunc
	httpDialContext  HTTPDialFunc
	ownHTTP          *http.Client
	secretValues     []string
	hostCallObserver func(HostCall)

	timersMu sync.Mutex
	timers   map[string]hostTimerState

	stats pluginStats
}

// Factory 读取并校验 path，返回可注册到 plugin.Registry 的工厂。
//
// 工厂会在返回前编译模块并静态检查 ABI，以提前暴露缺失导出、被拒导入与
// 内存超限；该阶段不会实例化 guest，因此 start 段不会在 --check/注册时执行。
// 之后每次调用工厂都返回全新的 Descriptor，Setup 创建独立的 wazero 运行时。
//
// manifest 必须是 APIVersion v2 + SourceWASM + IsolationSandbox；process
// 来源会被明确拒绝（v2 尚未实现进程插件运行时）。
func Factory(path string, manifest plugin.Manifest, opts Options) (plugin.Factory, error) {
	artifact, err := prepare(path, manifest, opts)
	if err != nil {
		return nil, err
	}
	opts = opts.normalized()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	b := &builder{manifest: manifest, artifact: artifact, opts: opts}
	// 只编译、不实例化：既能提前暴露缺失导出/被拒导入/内存超限，又不会在
	// --check 或注册阶段执行 guest 的 start 段。真正实例化发生在 Host Setup。
	if err := probeArtifact(context.Background(), artifact, manifest, opts); err != nil {
		return nil, err
	}
	return b.factory, nil
}

// Load 是 Factory 的便利包装：返回一个已通过 ABI 校验的 Descriptor。
func Load(path string, manifest plugin.Manifest, opts Options) (plugin.Descriptor, error) {
	factory, err := Factory(path, manifest, opts)
	if err != nil {
		return plugin.Descriptor{}, err
	}
	d := factory()
	if d == nil {
		return plugin.Descriptor{}, fmt.Errorf("%w: plugin %s: factory returned nil", ErrInvalidManifest, manifest.Name)
	}
	return *d, nil
}

// New 读取、校验并立即实例化一个插件，不经过 plugin.Host。
//
// 测试或嵌入场景可以直接用 Handle 调用；生产环境应使用 Factory/Load，让
// Host 管理 Setup/Teardown 与依赖顺序。
func New(ctx context.Context, path string, manifest plugin.Manifest, opts Options) (*Plugin, error) {
	artifact, err := prepare(path, manifest, opts)
	if err != nil {
		return nil, err
	}
	opts = opts.normalized()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	b := &builder{manifest: manifest, artifact: artifact, opts: opts}
	return b.newPlugin(ctx, nil)
}

func prepare(path string, manifest plugin.Manifest, opts Options) ([]byte, error) {
	if err := validateManifest(manifest); err != nil {
		return nil, err
	}
	opts = opts.normalized()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	artifact, err := readArtifact(path, opts.MaxModuleBytes)
	if err != nil {
		return nil, err
	}
	if err := verify(manifest, artifact, opts.Registry); err != nil {
		return nil, err
	}
	return artifact, nil
}

func validateManifest(m plugin.Manifest) error {
	if err := m.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	if m.Source != plugin.SourceWASM {
		return fmt.Errorf("%w: plugin %s: source %q, want %q", ErrUnsupportedSource, m.Name, m.Source, plugin.SourceWASM)
	}
	if m.Isolation != plugin.IsolationSandbox {
		return fmt.Errorf("%w: plugin %s: isolation %q, want %q", ErrInvalidManifest, m.Name, m.Isolation, plugin.IsolationSandbox)
	}
	if m.APIVersion != APIVersion {
		return fmt.Errorf("%w: plugin %s: api_version %q, want %q", ErrInvalidManifest, m.Name, m.APIVersion, APIVersion)
	}
	return nil
}

func dedupeEventKinds(in []event.Kind) []event.Kind {
	out := make([]event.Kind, 0, len(in))
	for _, kind := range in {
		if slices.Contains(out, kind) {
			continue
		}
		out = append(out, kind)
	}
	return out
}

// probeArtifact 只编译并静态检查导入/导出，不实例化 guest。
//
// start 段会在实例化时执行；加载/注册阶段（包括 --check）不应运行 guest
// 代码，因此这里刻意不做 InstantiateModule。
// wazeroRuntimeMu 串行化 wazero runtime 创建。wazero v1.12 的
// version.GetWazeroVersion 懒初始化全局缓存不是并发安全的，多实例并发加载会
// 触发 -race 竞态（#425 并行 dev/test harness 暴露）；这里只保护创建窗口，
// 不串行化 guest 调用/执行。
//
//pluginlint:allow: serializes wazero v1.12 lazy global version cache initialization across concurrent runtimes.
var wazeroRuntimeMu sync.Mutex

func newWazeroRuntime(ctx context.Context, cfg wazero.RuntimeConfig) wazero.Runtime {
	wazeroRuntimeMu.Lock()
	defer wazeroRuntimeMu.Unlock()
	return wazero.NewRuntimeWithConfig(ctx, cfg)
}

func probeArtifact(ctx context.Context, artifact []byte, manifest plugin.Manifest, opts Options) error {
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(opts.MemoryLimitPages).
		WithDebugInfoEnabled(false)
	rt := newWazeroRuntime(ctx, cfg)
	defer func() { _ = rt.Close(context.Background()) }()
	compiled, err := rt.CompileModule(ctx, artifact)
	if err != nil {
		return fmt.Errorf("%w: plugin %s: %v", ErrCompile, manifest.Name, err)
	}
	if err := checkImports(compiled); err != nil {
		return fmt.Errorf("%w: plugin %s: %v", ErrImportDenied, manifest.Name, err)
	}
	if err := checkExports(compiled); err != nil {
		return fmt.Errorf("plugin %s: %w", manifest.Name, err)
	}
	return nil
}

func readArtifact(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("wasm: stat module: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("wasm: module path %s is a directory", path)
	}
	if info.Size() > maxBytes {
		return nil, limitError(ErrModuleTooLarge, "plugin module %s is %d bytes, limit %d", path, info.Size(), maxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("wasm: read module %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, limitError(ErrModuleTooLarge, "plugin module %s is %d bytes, limit %d", path, len(data), maxBytes)
	}
	return data, nil
}

func limitError(sentinel error, format string, args ...any) error {
	inner := fmt.Errorf("%w: "+format, append([]any{sentinel}, args...)...)
	return fmt.Errorf("%w: %w", ErrLimitExceeded, inner)
}

// verify 在编译/实例化之前执行 #239 的信任门禁。
//
// Registry 没有配置策略时跳过（与 builtin/native 的注册语义一致）；配置了
// 策略时必须通过 Verify，包括 manifest 哈希与 artifact 哈希。
func verify(manifest plugin.Manifest, artifact []byte, registry *plugin.Registry) error {
	if registry == nil || registry.TrustPolicy() == nil {
		return nil
	}
	desc := &plugin.Descriptor{Manifest: manifest}
	if err := registry.Verify(desc, artifact); err != nil {
		return fmt.Errorf("%w: plugin %s: %w", ErrUntrusted, manifest.Name, err)
	}
	return nil
}

type builder struct {
	manifest plugin.Manifest
	artifact []byte
	opts     Options
}

// factory 每次返回新的 Descriptor；Setup 实例化，Teardown 关闭。
func (b *builder) factory() *plugin.Descriptor {
	var (
		mu   sync.Mutex
		inst *Plugin
	)
	d := &plugin.Descriptor{
		Manifest:     b.manifest,
		ConfigSchema: append([]plugin.ConfigField(nil), b.opts.ConfigSchema...),
	}
	d.Setup = func(pctx *plugin.Context) (any, error) {
		p, err := b.newPlugin(context.Background(), pctx)
		if err != nil {
			return nil, err
		}
		if pctx != nil && pctx.Metrics != nil {
			p.registerMetrics(pctx.Metrics)
		}
		// Host 已在 Setup 外层设置注册分组；在组内注册 matcher，Reload/Disable
		// 时由 Host 的 RemoveGroup 一并清理。
		if pctx != nil && pctx.Engine != nil {
			p.attachEngine(pctx.Engine)
		}
		mu.Lock()
		inst = p
		mu.Unlock()
		return p, nil
	}
	d.Teardown = func(*plugin.Context) error {
		mu.Lock()
		p := inst
		inst = nil
		mu.Unlock()
		if p == nil {
			return nil
		}
		return p.Close()
	}
	return d
}

func (b *builder) newPlugin(baseCtx context.Context, pctx *plugin.Context) (*Plugin, error) {
	ctx := baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	logger := b.opts.Logger
	loggerHasPlugin := false
	if pctx != nil && pctx.Logger != nil {
		logger = pctx.Logger
		// Host 注入的 Context.Logger 已带 plugin/scope 属性，避免 JSON 日志出现重复键。
		loggerHasPlugin = true
	}
	if pctx != nil && pctx.Ctx != nil {
		ctx = pctx.Ctx
	}
	p := &Plugin{
		manifest:         b.manifest,
		opts:             b.opts,
		name:             b.manifest.Name,
		logger:           logger,
		loggerHasPlugin:  loggerHasPlugin,
		scope:            b.manifest.Scope,
		now:              b.opts.Now,
		timers:           make(map[string]hostTimerState),
		httpPolicy:       b.opts.HTTPPolicy,
		httpResolver:     b.opts.HTTPResolver,
		httpDialContext:  b.opts.HTTPDialContext,
		hostCallObserver: b.opts.HostCallObserver,
	}
	p.slots = make(chan struct{}, b.opts.MaxConcurrency)
	if pctx != nil {
		p.scope = pctx.Scope
		p.account = cloneAccountRef(pctx.Account)
		p.scheduler = pctx.Scheduler
		p.emitter = pctx.Emitter
		p.audit = pctx.Audit
		p.i18n = pctx.I18n
		p.now = firstNow(b.opts.Now, pctx.Clock)
		p.stateStore = scopedState(pctx.State, p.account, b.manifest.Name)
		if pctx.Services != nil {
			if raw, ok := pctx.Services[plugin.ServiceMedia]; ok {
				p.media = extractMediaStore(raw)
			}
		}
	}
	if p.account == nil {
		p.account = cloneAccountRef(b.opts.Account)
	}
	if p.scheduler == nil {
		p.scheduler = b.opts.Scheduler
	}
	if p.emitter == nil {
		p.emitter = b.opts.Emitter
	}
	if p.audit == nil {
		p.audit = b.opts.Audit
	}
	if p.i18n == nil {
		p.i18n = b.opts.I18n
	}
	if p.media == nil {
		p.media = b.opts.Media
	}
	if p.stateStore == nil {
		p.stateStore = scopedState(b.opts.State, p.account, b.manifest.Name)
	}
	if p.now == nil {
		p.now = time.Now
	}
	if b.opts.HTTPClient != nil {
		p.httpClient = b.opts.HTTPClient
	} else {
		p.ownHTTP = newSafeHTTPClient(p.httpPolicy, p.httpResolver, p.httpDialContext)
		p.httpClient = p.ownHTTP
	}
	effectiveConfig := configForSecrets(pctx, b.opts.Config)
	p.secretValues = buildSecretRedactionPatterns(collectSecretValues(b.opts.HTTPPolicy.Secrets, b.opts.ConfigSchema, effectiveConfig))
	if pctx != nil {
		p.configJSON, p.configErr = p.configSnapshotJSON(pctx.Config)
	}
	if p.configJSON == nil && p.configErr == nil && len(b.opts.Config) > 0 {
		p.configJSON, p.configErr = p.configSnapshotJSON(b.opts.Config)
	}

	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(b.opts.MemoryLimitPages).
		// 超时/取消必须能终止 guest 执行（含死循环）。
		WithCloseOnContextDone(true).
		WithDebugInfoEnabled(false)
	rt := newWazeroRuntime(ctx, cfg)
	p.runtime = rt
	if err := p.instantiate(ctx, b.artifact); err != nil {
		_ = rt.Close(context.Background())
		if p.ownHTTP != nil {
			p.ownHTTP.CloseIdleConnections()
		}
		p.stopTimers()
		return nil, err
	}
	return p, nil
}

func cloneAccountRef(in *identity.AccountRef) *identity.AccountRef {
	if in == nil {
		return nil
	}
	copied := *in
	return &copied
}

func firstNow(explicit func() time.Time, clockSource interface{ Now() time.Time }) func() time.Time {
	if explicit != nil {
		return explicit
	}
	if clockSource != nil {
		return clockSource.Now
	}
	return nil
}

func marshalConfig(cfg map[string]any) ([]byte, error) {
	if cfg == nil {
		return nil, nil
	}
	data, err := jsonx.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// configSnapshotJSON 生成 guest 可见的只读配置快照。
//
// ConfigSchema 声明为 secret（ConfigTypeSecret 或 Secret:true）的字段值
// 以 "[REDACTED]" 占位，其余所有已配置 secret 值（含键名启发式、HTTP
// policy secrets）也会在序列化后统一脱敏（#915），因此 host_config 结果、
// HostCallObserver 与 harness/CLI JSON 都不会回显真实 secret。
func (p *Plugin) configSnapshotJSON(cfg map[string]any) ([]byte, error) {
	if cfg == nil {
		return nil, nil
	}
	safe := make(map[string]any, len(cfg))
	maps.Copy(safe, cfg)
	if p != nil {
		for _, field := range p.opts.ConfigSchema {
			if !field.IsSecret() {
				continue
			}
			if _, ok := safe[field.Key]; ok {
				safe[field.Key] = "[REDACTED]"
			}
		}
	}
	data, err := marshalConfig(safe)
	if err != nil {
		return nil, err
	}
	return p.redactJSONBytes(data), nil
}

func scopedState(base state.Store, account *identity.AccountRef, pluginName string) state.Store {
	if base == nil {
		return nil
	}
	prefix := "wasm/" + pluginName
	if account != nil {
		prefix = "wasm/" + account.Key() + "/" + pluginName
	}
	return state.Scoped(base, prefix)
}

func extractMediaStore(raw any) media.Store {
	switch value := raw.(type) {
	case *media.Cache:
		if value == nil {
			return nil
		}
		return value.Store
	case media.Store:
		return value
	default:
		return nil
	}
}

func configForSecrets(pctx *plugin.Context, fallback map[string]any) map[string]any {
	if pctx != nil && pctx.Config != nil {
		return pctx.Config
	}
	return fallback
}

// collectSecretValues 合并 HTTP secret、ConfigSchema 中声明为 secret 的
// 配置值与键名启发式敏感配置值（#425/#606/#915），确保它们不会出现在
// 宿主错误、日志、审计、观察记录或 guest 可见结果中。
func collectSecretValues(httpSecrets map[string]string, schema []plugin.ConfigField, cfg map[string]any) []string {
	values := make([]string, 0, len(httpSecrets))
	for _, value := range httpSecrets {
		values = append(values, value)
	}
	values = append(values, plugin.ConfigSecretsWithSchema(cfg, schema)...)
	return normalizeSecretValues(values)
}

func normalizeSecretValues(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	slices.SortFunc(out, func(a, b string) int {
		if len(a) > len(b) {
			return -1
		}
		if len(a) < len(b) {
			return 1
		}
		return strings.Compare(a, b)
	})
	return out
}

func (p *Plugin) instantiate(ctx context.Context, artifact []byte) error {
	name := p.manifest.Name
	if err := p.registerHostModule(ctx); err != nil {
		return fmt.Errorf("%w: plugin %s: register host module: %v", ErrInstantiate, name, err)
	}
	compiled, err := p.runtime.CompileModule(ctx, artifact)
	if err != nil {
		return fmt.Errorf("%w: plugin %s: %v", ErrCompile, name, err)
	}
	if err := checkImports(compiled); err != nil {
		return fmt.Errorf("%w: plugin %s: %v", ErrImportDenied, name, err)
	}
	if err := checkExports(compiled); err != nil {
		return fmt.Errorf("plugin %s: %w", name, err)
	}
	module, err := p.runtime.InstantiateModule(ctx, compiled, wazero.NewModuleConfig())
	if err != nil {
		return fmt.Errorf("%w: plugin %s: %v", ErrInstantiate, name, err)
	}
	p.module = module
	p.alloc = module.ExportedFunction(ExportAlloc)
	p.handle = module.ExportedFunction(ExportHandle)
	if p.alloc == nil || p.handle == nil {
		// checkExports 已经检查过；这里防御性兜底。
		return fmt.Errorf("%w: plugin %s: %s/%s unavailable after instantiate", ErrMissingExport, name, ExportAlloc, ExportHandle)
	}
	return nil
}

func checkImports(compiled wazero.CompiledModule) error {
	for _, fn := range compiled.ImportedFunctions() {
		module, name, imported := fn.Import()
		if !imported {
			continue
		}
		if module != HostModuleName {
			return fmt.Errorf("function %s.%s: only %s is importable", module, name, HostModuleName)
		}
		switch name {
		case HostLog:
			if !hasSignature(fn, []api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, nil) {
				return fmt.Errorf("import %s.%s must be (i32,i32,i32)->()", module, name)
			}
		case HostNow:
			if !hasSignature(fn, nil, []api.ValueType{api.ValueTypeI64}) {
				return fmt.Errorf("import %s.%s must be ()->(i64)", module, name)
			}
		case HostState, HostConfig, HostScheduler, HostAudit, HostHTTP, HostMedia, HostI18N:
			if !hasSignature(fn, []api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{api.ValueTypeI64}) {
				return fmt.Errorf("import %s.%s must be (i32,i32,i32,i32)->(i64)", module, name)
			}
		default:
			return fmt.Errorf("function %s.%s is not provided", module, name)
		}
	}
	if mems := compiled.ImportedMemories(); len(mems) > 0 {
		module, name, _ := mems[0].Import()
		return fmt.Errorf("memory import %s.%s is not allowed", module, name)
	}
	return nil
}

func checkExports(compiled wazero.CompiledModule) error {
	if _, ok := compiled.ExportedMemories()[ExportMemory]; !ok {
		return fmt.Errorf("%w %q", ErrMissingExport, ExportMemory)
	}
	funcs := compiled.ExportedFunctions()
	alloc, ok := funcs[ExportAlloc]
	if !ok {
		return fmt.Errorf("%w %q", ErrMissingExport, ExportAlloc)
	}
	if !hasSignature(alloc, []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}) {
		return fmt.Errorf("%w: %s must be (i32)->(i32)", ErrExportSignature, ExportAlloc)
	}
	handle, ok := funcs[ExportHandle]
	if !ok {
		return fmt.Errorf("%w %q", ErrMissingExport, ExportHandle)
	}
	if !hasSignature(handle, []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{api.ValueTypeI64}) {
		return fmt.Errorf("%w: %s must be (i32,i32)->(i64)", ErrExportSignature, ExportHandle)
	}
	return nil
}

func hasSignature(fn api.FunctionDefinition, params, results []api.ValueType) bool {
	if len(fn.ParamTypes()) != len(params) || len(fn.ResultTypes()) != len(results) {
		return false
	}
	for i, want := range params {
		if fn.ParamTypes()[i] != want {
			return false
		}
	}
	for i, want := range results {
		if fn.ResultTypes()[i] != want {
			return false
		}
	}
	return true
}

// Handle 把一个事件序列化为 JSON 请求交给 guest，并解析其效果响应。
//
// 调用在 CallTimeout 内完成；超时、trap、越界指针与协议错误都会带插件名
// 返回。超时后实例被 wazero 关闭，后续调用返回 ErrClosed。
func (p *Plugin) Handle(ctx context.Context, ev event.Event) ([]effect.Effect, error) {
	if ev.Schema == 0 {
		ev.Schema = event.SchemaVersion
	}
	req := request{Schema: SchemaVersion, Op: OpEvent, Event: ev}
	return p.invoke(ctx, req, normalizeOptions{name: p.manifest.Name, base: ev, op: OpEvent})
}

// HandleProactive 以 proactive 操作调用 guest，用于宿主侧主动/跨会话效果生成。
//
// guest 返回的每个效果必须显式提供 chat.id；返回的效果已补齐并校验
// ID/DedupKey/ShardKey/Ordinal，可直接交给 Emitter（不会自动提交）。
func (p *Plugin) HandleProactive(ctx context.Context, ev event.Event) ([]effect.Effect, error) {
	if ev.Schema == 0 {
		ev.Schema = event.SchemaVersion
	}
	req := request{Schema: SchemaVersion, Op: OpProactive, Event: ev}
	return p.invoke(ctx, req, normalizeOptions{name: p.manifest.Name, base: ev, op: OpProactive})
}

// HandlePluginEvent 实现 plugin.EventReceiver，供 node/cluster Host 显式分发事件。
func (p *Plugin) HandlePluginEvent(ctx context.Context, ev event.Event, emitter effect.Emitter) error {
	if emitter == nil {
		return fmt.Errorf("wasm plugin %s: nil event emitter", p.manifest.Name)
	}
	if !slices.Contains(p.opts.Events, ev.Kind) {
		return nil
	}
	req, norm := p.eventRequest(ev)
	effects, err := p.invoke(ctx, req, norm)
	if err != nil {
		return err
	}
	return p.emitEffects(ctx, emitter, effects)
}

func (p *Plugin) eventRequest(ev event.Event) (request, normalizeOptions) {
	if ev.Schema == 0 {
		ev.Schema = event.SchemaVersion
	}
	req := request{Schema: SchemaVersion, Op: OpEvent, Event: ev}
	op := OpEvent
	if content := event.Content(ev); strings.HasPrefix(strings.TrimSpace(content), "/") {
		if inv, ok := command.Parse(content, "/"); ok && inv.Name != "" {
			op = OpCommand
			req.Op = OpCommand
			req.Command = &CommandRequest{
				Name:      inv.Name,
				Args:      append([]string(nil), inv.Args...),
				Flags:     inv.Flags,
				BoolFlags: inv.BoolFlags,
				Prefix:    "/",
			}
		}
	}
	return req, normalizeOptions{name: p.manifest.Name, base: ev, op: op}
}

func (p *Plugin) emitEffects(ctx context.Context, emitter effect.Emitter, effects []effect.Effect) error {
	if len(effects) == 0 {
		return nil
	}
	if emitter == nil {
		return fmt.Errorf("wasm plugin %s: emitter is not configured", p.manifest.Name)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	for i, eff := range effects {
		if err := emitter.Emit(ctx, eff); err != nil {
			errs = append(errs, fmt.Errorf("wasm plugin %s: effect[%d]: %w", p.manifest.Name, i, err))
		}
	}
	return errors.Join(errs...)
}

func (p *Plugin) invoke(ctx context.Context, req request, norm normalizeOptions) ([]effect.Effect, error) {
	name := p.name
	p.stats.calls.Add(1)
	if ctx == nil {
		ctx = context.Background()
	}
	if !p.acquireSlot() {
		detail := fmt.Sprintf("concurrency limit %d reached", p.opts.MaxConcurrency)
		p.logCallFailure("limit", detail)
		return nil, fmt.Errorf("%w: %w: plugin %s: %s", ErrLimitExceeded, ErrConcurrencyLimit, name, detail)
	}
	defer p.releaseSlot()

	req.Schema = SchemaVersion
	payload, err := jsonx.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin %s: encode request: %v", ErrProtocol, name, err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.module == nil || p.module.IsClosed() {
		p.closed = true
		return nil, fmt.Errorf("%w: plugin %s", ErrClosed, name)
	}
	callCtx, cancel := context.WithTimeout(ctx, p.opts.CallTimeout)
	defer cancel()

	results, err := p.alloc.Call(callCtx, uint64(len(payload)))
	if err != nil {
		return nil, p.callError(callCtx, "alloc", err)
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("%w: plugin %s: alloc returned %d values", ErrProtocol, name, len(results))
	}
	ptr := uint32(results[0])
	mem := p.module.Memory()
	if mem == nil {
		return nil, fmt.Errorf("%w: plugin %s: memory unavailable", ErrClosed, name)
	}
	if uint64(ptr)+uint64(len(payload)) > uint64(mem.Size()) {
		return nil, fmt.Errorf("%w: plugin %s: alloc(%d)=%d outside %d-byte memory", ErrMemoryAccess, name, len(payload), ptr, mem.Size())
	}
	if !mem.Write(ptr, payload) {
		return nil, fmt.Errorf("%w: plugin %s: write request at %d", ErrMemoryAccess, name, ptr)
	}

	results, err = p.handle.Call(callCtx, uint64(ptr), uint64(len(payload)))
	if err != nil {
		return nil, p.callError(callCtx, "handle", err)
	}
	if callCtx.Err() != nil {
		// guest 可能吞掉宿主函数返回的取消/超时结果并继续返回成功响应；宿主必须
		// 以调用上下文状态为准，避免取消后仍提交效果。
		return nil, p.callError(callCtx, "handle", callCtx.Err())
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("%w: plugin %s: handle returned %d values", ErrProtocol, name, len(results))
	}
	packed := results[0]
	outPtr := uint32(packed >> 32)
	outLen := uint32(packed)
	if outLen == 0 {
		return nil, nil
	}
	if outLen > p.opts.ResponseSizeMax {
		detail := fmt.Sprintf("response %d bytes exceeds limit %d", outLen, p.opts.ResponseSizeMax)
		p.logCallFailure("limit", detail)
		return nil, limitError(ErrResponseTooLarge, "plugin %s: %s", name, detail)
	}
	if uint64(outPtr)+uint64(outLen) > uint64(mem.Size()) {
		return nil, fmt.Errorf("%w: plugin %s: response [%d,%d) outside %d-byte memory", ErrMemoryAccess, name, outPtr, uint64(outPtr)+uint64(outLen), mem.Size())
	}
	data, ok := mem.Read(outPtr, outLen)
	if !ok {
		return nil, fmt.Errorf("%w: plugin %s: read response at %d", ErrMemoryAccess, name, outPtr)
	}
	// mem.Read 返回底层视图；guest 下一次调用可能改写它，解析前先复制。
	buf := bytes.Clone(data)
	var resp response
	if err := jsonx.Unmarshal(buf, &resp); err != nil {
		p.logCallFailure("malformed", "decode response: "+err.Error())
		return nil, fmt.Errorf("%w: plugin %s: decode response: %v", ErrProtocol, name, err)
	}
	if resp.Schema != SchemaVersion {
		return nil, fmt.Errorf("%w: plugin %s: response schema %d, want %d", ErrProtocol, name, resp.Schema, SchemaVersion)
	}
	if resp.Error != "" {
		guestErr := fmt.Errorf("%w: plugin %s: %s", ErrGuest, name, p.redactString(resp.Error))
		if resp.ErrorCode != "" {
			if sentinel := hostErrorSentinel(HostErrorCode(resp.ErrorCode)); sentinel != nil {
				return nil, fmt.Errorf("%w: %w", sentinel, guestErr)
			}
		}
		return nil, guestErr
	}
	var flags responseFlags
	_ = jsonx.Unmarshal(buf, &flags)
	proactive := make([]bool, len(resp.Effects))
	for i := range proactive {
		if i < len(flags.Effects) {
			proactive[i] = flags.Effects[i].Proactive
		}
	}
	norm.proactive = proactive
	return normalizeEffectsWithOptions(norm, resp.Effects)
}

func hostErrorSentinel(code HostErrorCode) error {
	herr := &HostError{Code: code}
	return herr.Unwrap()
}

func (p *Plugin) acquireSlot() bool {
	if p == nil || p.slots == nil {
		return true
	}
	select {
	case p.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (p *Plugin) releaseSlot() {
	if p == nil || p.slots == nil {
		return
	}
	select {
	case <-p.slots:
	default:
	}
}

func (p *Plugin) callError(ctx context.Context, op string, err error) error {
	name := p.manifest.Name
	detail := p.redactString(err.Error())
	if ctx.Err() != nil {
		// 超时/取消后实例必须不可复用：停止定时器并立即关闭 wazero runtime，
		// 避免依赖 WithCloseOnContextDone 的异步关闭窗口。
		p.stopTimers()
		p.closed = true
		_ = p.closeRuntimeLocked()
		p.logCallFailure("timeout", op+": "+ctx.Err().Error())
		return fmt.Errorf("%w: plugin %s: %s: %v", ErrCallTimeout, name, op, ctx.Err())
	}
	p.logCallFailure("trap", op+": "+detail)
	return fmt.Errorf("%w: plugin %s: %s: %s", ErrCallFailed, name, op, detail)
}

// closeRuntimeLocked 幂等关闭 wazero runtime；调用方必须持有 p.mu。
func (p *Plugin) closeRuntimeLocked() error {
	if p.runtimeClosed {
		return nil
	}
	p.runtimeClosed = true
	if p.runtime == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.runtime.Close(ctx); err != nil {
		return fmt.Errorf("wasm: plugin %s: close runtime: %w", p.manifest.Name, err)
	}
	return nil
}

// Close 关闭实例与 wazero 运行时，并停止该实例注册的定时器；可重复调用。
func (p *Plugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopTimers()
	if p.ownHTTP != nil {
		p.ownHTTP.CloseIdleConnections()
	}
	alreadyClosed := p.closed
	p.closed = true
	if alreadyClosed && p.runtimeClosed {
		return nil
	}
	return p.closeRuntimeLocked()
}

// Manifest 返回插件的 Manifest 副本。
func (p *Plugin) Manifest() plugin.Manifest {
	m := p.manifest
	m.Deps = append([]string(nil), m.Deps...)
	m.OptionalDeps = append([]string(nil), m.OptionalDeps...)
	m.Capabilities = append([]plugin.Capability(nil), m.Capabilities...)
	return m
}

// MemorySize 返回 guest 线性内存当前大小（字节）；已关闭时返回 0。
func (p *Plugin) MemorySize() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.module == nil || p.module.Memory() == nil || p.module.IsClosed() {
		return 0
	}
	return p.module.Memory().Size()
}

var _ plugin.EventReceiver = (*Plugin)(nil)
var _ interface{ Close() error } = (*Plugin)(nil)
