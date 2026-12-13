// Package wasm 提供 v2 的 WASM 插件运行时（#186）。
//
// 运行时基于纯 Go 的 wazero，不需要 cgo；插件在独立的内存沙箱中执行，只能
// 调用宿主显式注册的 remilia_host 函数。Manifest 必须同时满足：
//
//   - APIVersion == "v2"
//   - Source == plugin.SourceWASM
//   - Isolation == plugin.IsolationSandbox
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
//	{"schema":1,"effects":[...],"error":""}
//
// guest 可以导入 remilia_host 模块：
//
//	host_log(level i32, ptr i32, len i32)  level: 0=debug 1=info 2=warn 3=error
//	host_now() -> i64                      Unix 毫秒
//
// WASI 与其他导入默认全部拒绝；需要文件/网络能力的插件必须通过宿主函数
// 显式提供，而不是直接导入 wasi_snapshot_preview1。
//
// # 事件桥接
//
// Descriptor 在 plugin.Host 中 Setup 时，如果 Context.Engine 非空，会按
// Options.Events（默认 group_message/private_message/guild_message/interaction）
// 注册 engine matcher。命中后调用 Handle，并把效果提交到
// engine.Context.Emit/EmitToTarget：Action/Target/Message 保留，chat 固定为
// 触发事件的会话。matcher 不 Block，其他插件仍会收到同一事件。guest 的
// error 字段作为 handler error 返回（进入 DLQ），不会影响后续事件。
//
// # 沙箱限制
//
// 默认 256 页内存（16 MiB）、单次调用 5s 超时、单次响应 1 MiB、模块文件
// 50 MiB。超时后 wazero 会关闭该实例（WithCloseOnContextDone），再次调用
// 会返回 ErrClosed，需要 Host 重载插件。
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
// 独立 wazero.Runtime 并实例化模块，Teardown 关闭实例（Host 也会对实现了
// io.Closer 的实例再次 Close，*Plugin 的 Close 是幂等的）。Reload 走
// Teardown + Setup，因此会得到全新的线性内存与运行时。
package wasm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const (
	// APIVersion 是 WASM 插件必须声明的 Manifest.APIVersion。
	APIVersion = "v2"
	// SchemaVersion 是请求/响应 JSON 的 schema 版本。
	SchemaVersion uint32 = 1
	// OpEvent 是当前唯一支持的操作。
	OpEvent = "event"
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

	// DefaultMemoryLimitPages 是默认内存上限（256 页 = 16 MiB）。
	DefaultMemoryLimitPages uint32 = 256
	// DefaultCallTimeout 是单次 handle/alloc 调用的默认超时。
	DefaultCallTimeout = 5 * time.Second
	// DefaultResponseSizeMax 是单次响应的默认字节上限（1 MiB）。
	DefaultResponseSizeMax uint32 = 1 << 20
	// DefaultMaxModuleBytes 是 .wasm 文件的默认上限（50 MiB）。
	DefaultMaxModuleBytes int64 = 50 << 20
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
)

// Options 是沙箱资源限制与宿主函数配置；零值表示使用默认值。
type Options struct {
	// MemoryLimitPages 是线性内存上限（64 KiB/页），默认 256。
	MemoryLimitPages uint32
	// CallTimeout 是 alloc/handle 单次调用超时，默认 5s。
	CallTimeout time.Duration
	// ResponseSizeMax 是 handle 响应字节上限，默认 1 MiB。
	ResponseSizeMax uint32
	// MaxModuleBytes 是 .wasm 文件字节上限，默认 50 MiB。
	MaxModuleBytes int64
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
	Now func() time.Time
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
	if len(o.Events) == 0 {
		o.Events = DefaultEventKinds()
	} else {
		o.Events = dedupeEventKinds(o.Events)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func (o Options) validate() error {
	if o.MemoryLimitPages > maxMemoryPages {
		return fmt.Errorf("%w: memory_limit_pages %d exceeds %d", ErrInvalidOptions, o.MemoryLimitPages, maxMemoryPages)
	}
	for _, kind := range o.Events {
		if !isSupportedEventKind(kind) {
			return fmt.Errorf("%w: %q", ErrInvalidEventKind, kind)
		}
	}
	return nil
}

// Plugin 是一个已实例化的 WASM 插件。
//
// Plugin 不是并发安全的：Handle 内部串行化所有 guest 调用。Teardown 之后
// 的调用返回 ErrClosed。
type Plugin struct {
	manifest plugin.Manifest
	opts     Options

	runtime wazero.Runtime
	module  api.Module
	alloc   api.Function
	handle  api.Function

	mu     sync.Mutex
	closed bool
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
	return b.newPlugin(ctx, opts.Logger)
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
func probeArtifact(ctx context.Context, artifact []byte, manifest plugin.Manifest, opts Options) error {
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(opts.MemoryLimitPages).
		WithDebugInfoEnabled(false)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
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
		return nil, fmt.Errorf("%w: plugin module %s is %d bytes, limit %d", ErrModuleTooLarge, path, info.Size(), maxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("wasm: read module %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: plugin module %s is %d bytes, limit %d", ErrModuleTooLarge, path, len(data), maxBytes)
	}
	return data, nil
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
	d := &plugin.Descriptor{Manifest: b.manifest}
	d.Setup = func(pctx *plugin.Context) (any, error) {
		logger := b.opts.Logger
		ctx := context.Background()
		if pctx != nil {
			if pctx.Logger != nil {
				logger = pctx.Logger
			}
			if pctx.Ctx != nil {
				ctx = pctx.Ctx
			}
		}
		p, err := b.newPlugin(ctx, logger)
		if err != nil {
			return nil, err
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

func (b *builder) newPlugin(ctx context.Context, logger *slog.Logger) (*Plugin, error) {
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(b.opts.MemoryLimitPages).
		// 超时/取消必须能终止 guest 执行（含死循环）。
		WithCloseOnContextDone(true).
		WithDebugInfoEnabled(false)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	p := &Plugin{manifest: b.manifest, opts: b.opts, runtime: rt}
	if err := p.instantiate(ctx, b.artifact, logger); err != nil {
		_ = rt.Close(context.Background())
		return nil, err
	}
	return p, nil
}

func (p *Plugin) instantiate(ctx context.Context, artifact []byte, logger *slog.Logger) error {
	name := p.manifest.Name
	if logger == nil {
		logger = p.opts.Logger
	}
	now := p.opts.Now
	if now == nil {
		now = time.Now
	}
	hostLog := func(_ context.Context, m api.Module, level, ptr, length uint32) {
		if m == nil || m.Memory() == nil {
			return
		}
		data, ok := m.Memory().Read(ptr, length)
		if !ok {
			logger.Warn("wasm host_log: invalid memory range", "plugin", name, "ptr", ptr, "len", length)
			return
		}
		msg := string(data)
		switch level {
		case 0:
			logger.Debug(msg, "plugin", name)
		case 2:
			logger.Warn(msg, "plugin", name)
		case 3:
			logger.Error(msg, "plugin", name)
		default:
			logger.Info(msg, "plugin", name)
		}
	}
	hostNow := func(context.Context) uint64 {
		return uint64(now().UnixMilli())
	}
	// 宿主模块先实例化；guest 只能导入这里导出的函数。
	if _, err := p.runtime.NewHostModuleBuilder(HostModuleName).
		NewFunctionBuilder().WithFunc(hostLog).Export(HostLog).
		NewFunctionBuilder().WithFunc(hostNow).Export(HostNow).
		Instantiate(ctx); err != nil {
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
	name := p.manifest.Name
	if ev.Schema == 0 {
		ev.Schema = event.SchemaVersion
	}
	req, err := jsonx.Marshal(request{Schema: SchemaVersion, Op: OpEvent, Event: ev})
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

	results, err := p.alloc.Call(callCtx, uint64(len(req)))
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
	if uint64(ptr)+uint64(len(req)) > uint64(mem.Size()) {
		return nil, fmt.Errorf("%w: plugin %s: alloc(%d)=%d outside %d-byte memory", ErrMemoryAccess, name, len(req), ptr, mem.Size())
	}
	if !mem.Write(ptr, req) {
		return nil, fmt.Errorf("%w: plugin %s: write request at %d", ErrMemoryAccess, name, ptr)
	}

	results, err = p.handle.Call(callCtx, uint64(ptr), uint64(len(req)))
	if err != nil {
		return nil, p.callError(callCtx, "handle", err)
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
		return nil, fmt.Errorf("%w: plugin %s: %d bytes, limit %d", ErrResponseTooLarge, name, outLen, p.opts.ResponseSizeMax)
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
		return nil, fmt.Errorf("%w: plugin %s: decode response: %v", ErrProtocol, name, err)
	}
	if resp.Schema != SchemaVersion {
		return nil, fmt.Errorf("%w: plugin %s: response schema %d, want %d", ErrProtocol, name, resp.Schema, SchemaVersion)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("%w: plugin %s: %s", ErrGuest, name, resp.Error)
	}
	return normalizeEffects(name, ev, resp.Effects)
}

func (p *Plugin) callError(ctx context.Context, op string, err error) error {
	name := p.manifest.Name
	if ctx.Err() != nil {
		return fmt.Errorf("%w: plugin %s: %s: %v", ErrCallTimeout, name, op, ctx.Err())
	}
	return fmt.Errorf("%w: plugin %s: %s: %v", ErrCallFailed, name, op, err)
}

// Close 关闭实例与 wazero 运行时；可重复调用。
func (p *Plugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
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

// Manifest 返回插件的 Manifest 副本。
func (p *Plugin) Manifest() plugin.Manifest {
	return p.manifest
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
