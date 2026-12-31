// Package harness 提供 Remilia v2 WASM 插件的本地开发与契约测试工具（#425）。
//
// 设计约束：
//   - 默认不访问真实网络：受控 HTTP 客户端默认一律拒绝（ErrNetworkDisabled），
//     HTTP 策略默认不允许任何 host；
//   - 确定性：时间来自可手动推进的虚拟时钟（默认 2026-01-01T00:00:00Z），
//     事件/ID 使用种子化 ID 生成器，状态使用按账号/插件前缀隔离的内存 Store；
//   - 真实沙箱：fixture 与 dev 都通过 plugin/wasm 的真实 wazero 运行时执行
//     guest，只 Mock 宿主外部边界（平台事件、状态、配置、audit、effects、HTTP）。
package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/i18n"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

const (
	// DefaultStartTime 是虚拟时钟默认起点（UTC）；保证所有 harness 测试可复现。
	DefaultStartTime = "2026-01-01T00:00:00Z"
	// DefaultTenant / DefaultPlatform / DefaultAccount 是 MockPlatform 默认账号。
	DefaultTenant   = "default"
	DefaultPlatform = "onebot"
	DefaultAccount  = "10001"
	// DefaultChatID / DefaultSenderID 是 MockPlatform 默认会话与用户。
	DefaultChatID   = "20002"
	DefaultSenderID = "30003"
)

// ErrNetworkDisabled 是 harness 默认 HTTP 客户端返回的错误：默认禁止任何真实网络访问。
var ErrNetworkDisabled = errors.New("harness: network access is disabled by default")

// DefaultStart 返回默认虚拟时钟起点。
func DefaultStart() time.Time {
	t, _ := time.Parse(time.RFC3339, DefaultStartTime)
	return t.UTC()
}

// DenyAllHTTPClient 是一个拒绝所有请求的 wasm.HTTPDoer，保证 harness 默认不触网。
type DenyAllHTTPClient struct{}

// Do 实现 http.RoundTripper 风格的 wasm.HTTPDoer。
func (DenyAllHTTPClient) Do(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		return nil, fmt.Errorf("%w: %s %s", ErrNetworkDisabled, req.Method, req.URL.Redacted())
	}
	return nil, ErrNetworkDisabled
}

// TrackedStore 包装 state.Store 并记录出现过的 namespace/key，用于确定性快照。
type TrackedStore struct {
	mu   sync.Mutex
	base state.Store
	keys map[string]map[string]struct{}
}

// NewTrackedStore 包装一个 state.Store；base 为 nil 时使用 state.NewMemory()。
func NewTrackedStore(base state.Store) *TrackedStore {
	if base == nil {
		base = state.NewMemory()
	}
	return &TrackedStore{base: base, keys: make(map[string]map[string]struct{})}
}

// Base 返回被包装的原始 Store。
func (s *TrackedStore) Base() state.Store { return s.base }

func (s *TrackedStore) track(namespace, key string) {
	if s.keys[namespace] == nil {
		s.keys[namespace] = make(map[string]struct{})
	}
	s.keys[namespace][key] = struct{}{}
}

func (s *TrackedStore) untrack(namespace, key string) {
	if entries := s.keys[namespace]; entries != nil {
		delete(entries, key)
		if len(entries) == 0 {
			delete(s.keys, namespace)
		}
	}
}

// Get 实现 state.Store。
func (s *TrackedStore) Get(ctx context.Context, namespace, key string) ([]byte, error) {
	return s.base.Get(ctx, namespace, key)
}

// Put 实现 state.Store。
func (s *TrackedStore) Put(ctx context.Context, namespace, key string, value []byte, opts ...state.Opt) error {
	if err := s.base.Put(ctx, namespace, key, value, opts...); err != nil {
		return err
	}
	s.mu.Lock()
	s.track(namespace, key)
	s.mu.Unlock()
	return nil
}

// CAS 实现 state.Store。
func (s *TrackedStore) CAS(ctx context.Context, namespace, key string, old, new []byte) (bool, error) {
	applied, err := s.base.CAS(ctx, namespace, key, old, new)
	if err != nil || !applied {
		return applied, err
	}
	s.mu.Lock()
	s.track(namespace, key)
	s.mu.Unlock()
	return true, nil
}

// Delete 实现 state.Store。
func (s *TrackedStore) Delete(ctx context.Context, namespace, key string) error {
	if err := s.base.Delete(ctx, namespace, key); err != nil {
		return err
	}
	s.mu.Lock()
	s.untrack(namespace, key)
	s.mu.Unlock()
	return nil
}

// List 实现 state.Store。
func (s *TrackedStore) List(ctx context.Context, namespace, prefix string, limit int) ([]state.KV, error) {
	items, err := s.base.List(ctx, namespace, prefix, limit)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for _, item := range items {
		s.track(namespace, item.Key)
	}
	s.mu.Unlock()
	return items, nil
}

// Snapshot 返回当前所有未过期条目的确定性快照（按 namespace/key 排序）。
func (s *TrackedStore) Snapshot(ctx context.Context) []StateEntry {
	s.mu.Lock()
	namespaces := make([]string, 0, len(s.keys))
	for namespace := range s.keys {
		namespaces = append(namespaces, namespace)
	}
	s.mu.Unlock()
	sort.Strings(namespaces)
	var out []StateEntry
	for _, namespace := range namespaces {
		s.mu.Lock()
		keys := make([]string, 0, len(s.keys[namespace]))
		for key := range s.keys[namespace] {
			keys = append(keys, key)
		}
		s.mu.Unlock()
		sort.Strings(keys)
		for _, key := range keys {
			value, err := s.base.Get(ctx, namespace, key)
			if err != nil {
				if errors.Is(err, state.ErrNotFound) {
					continue
				}
				continue
			}
			out = append(out, StateEntry{Namespace: namespace, Key: key, Value: string(value)})
		}
	}
	return out
}

// StateEntry 是 guest 可见 namespace/key/value 的确定性快照项。
type StateEntry struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

// Denial 描述一次宿主能力拒绝（来自真实的 wasm capability_denied 结果）。
type Denial struct {
	Capability string `json:"capability"`
	Function   string `json:"function"`
	Message    string `json:"message,omitempty"`
}

// RunResult 是一次事件执行的可观察结果。
type RunResult struct {
	Effects           []effect.Effect      `json:"effects"`
	HostCalls         []wasm.HostCall      `json:"host_calls"`
	CapabilityDenials []Denial             `json:"capability_denials"`
	Audits            []plugin.AuditRecord `json:"audits"`
	State             []StateEntry         `json:"state"`
	Error             string               `json:"error,omitempty"`
}

// Options 配置一个隔离的 harness Session。
type Options struct {
	// Manifest 是已经过签名/加载策略校验的插件 Manifest（能力声明决定 host_* 是否可用）。
	Manifest plugin.Manifest
	// ArtifactPath 是 .wasm 模块路径。
	ArtifactPath string
	// ConfigSchema 与 Config 模拟 Host 的 plugins.<name> 配置校验/默认值填充。
	ConfigSchema []plugin.ConfigField
	Config       map[string]any
	// Account 是模拟账号（默认 default/onebot/10001）；决定状态隔离前缀。
	Account *identity.AccountRef
	// Clock 是可注入虚拟时钟（默认 DefaultStart）；重载时保留同一时钟。
	Clock *clock.Virtual
	// State 是底层状态 Store（默认内存 Store + 虚拟时钟）；Dev 重载复用它保留状态。
	State state.Store
	// Seed 是确定性 ID 生成器种子（0 也确定；默认 0）。
	Seed uint64
	// HTTPPolicy 是 http 能力策略；HTTPClient 未设置时总是使用 DenyAllHTTPClient。
	HTTPPolicy wasm.HTTPPolicy
	// HTTPClient 覆盖受控 HTTP 客户端（测试显式注入；nil 表示默认禁止网络）。
	HTTPClient  wasm.HTTPDoer
	I18n        *i18n.Bundle
	Media       media.Store
	Logger      *slog.Logger
	CallTimeout time.Duration
	// 可选沙箱限制覆盖（零值使用 plugin/wasm 默认）。
	MemoryLimitPages uint32
	ResponseSizeMax  uint32
	MaxModuleBytes   int64
	MaxConcurrency   int
}

// Session 是一个已加载 guest 的隔离 harness 会话；可重复处理事件并观察宿主调用/状态。
type Session struct {
	mu sync.Mutex // 串行化 Process/Reload/Close

	captureMu sync.Mutex
	hostCalls []wasm.HostCall
	audits    []plugin.AuditRecord
	emitted   []effect.Effect

	opts           Options
	clock          *clock.Virtual
	ids            clock.IDGenerator
	manifest       plugin.Manifest
	schema         []plugin.ConfigField
	config         map[string]any
	account        *identity.AccountRef
	state          *TrackedStore
	plugin         *wasm.Plugin
	artifact       string
	secretPatterns []string
	closed         bool
}

// NewSession 校验配置、加载 .wasm 并返回可执行事件的 Session。
func NewSession(ctx context.Context, opts Options) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(opts.ArtifactPath) == "" {
		return nil, errors.New("harness: artifact path is required")
	}
	if err := opts.Manifest.Validate(); err != nil {
		return nil, fmt.Errorf("harness: manifest: %w", err)
	}
	clk := opts.Clock
	if clk == nil {
		clk = clock.NewVirtual(DefaultStart())
	}
	account := opts.Account
	if account == nil {
		account = &identity.AccountRef{Tenant: DefaultTenant, Platform: DefaultPlatform, Account: DefaultAccount}
	} else {
		copied := *account
		account = &copied
	}
	schema := append([]plugin.ConfigField(nil), opts.ConfigSchema...)
	rawConfig := cloneMap(opts.Config)
	validated, err := validateConfig(schema, rawConfig)
	if err != nil {
		return nil, err
	}
	var stateStore *TrackedStore
	switch value := opts.State.(type) {
	case *TrackedStore:
		stateStore = value
	case nil:
		stateStore = NewTrackedStore(state.NewMemoryWithClock(clk.Now))
	default:
		stateStore = NewTrackedStore(value)
	}
	s := &Session{
		opts:           opts,
		clock:          clk,
		ids:            clock.NewSeededIDGenerator(opts.Seed),
		manifest:       cloneManifest(opts.Manifest),
		schema:         schema,
		config:         validated,
		account:        account,
		state:          stateStore,
		artifact:       opts.ArtifactPath,
		secretPatterns: harnessSecretPatterns(opts.HTTPPolicy.Secrets, schema, validated),
	}
	if err := s.loadPluginLocked(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func validateConfig(schema []plugin.ConfigField, raw map[string]any) (map[string]any, error) {
	if len(schema) == 0 {
		if raw == nil {
			return map[string]any{}, nil
		}
		return raw, nil
	}
	validated, err := plugin.ValidateConfig(schema, raw)
	if err != nil {
		return nil, fmt.Errorf("harness: config: %w", err)
	}
	return validated, nil
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func cloneManifest(in plugin.Manifest) plugin.Manifest {
	out := in
	out.Deps = append([]string(nil), in.Deps...)
	out.OptionalDeps = append([]string(nil), in.OptionalDeps...)
	out.Capabilities = append([]plugin.Capability(nil), in.Capabilities...)
	return out
}

func (s *Session) logger() *slog.Logger {
	if s.opts.Logger != nil {
		return s.opts.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (s *Session) newWasmPlugin(ctx context.Context, artifact string, manifest plugin.Manifest, config map[string]any) (*wasm.Plugin, error) {
	httpClient := s.opts.HTTPClient
	if httpClient == nil {
		httpClient = DenyAllHTTPClient{}
	}
	wasmOpts := wasm.Options{
		MemoryLimitPages: s.opts.MemoryLimitPages,
		CallTimeout:      s.opts.CallTimeout,
		ResponseSizeMax:  s.opts.ResponseSizeMax,
		MaxModuleBytes:   s.opts.MaxModuleBytes,
		MaxConcurrency:   s.opts.MaxConcurrency,
		Logger:           s.logger(),
		Events:           nil,
		Now:              s.clock.Now,
		Config:           config,
		ConfigSchema:     s.schema,
		State:            s.state,
		Account:          s.account,
		Audit: func(rec plugin.AuditRecord) {
			s.captureMu.Lock()
			s.audits = append(s.audits, rec)
			s.captureMu.Unlock()
		},
		I18n:       s.opts.I18n,
		Media:      s.opts.Media,
		HTTPPolicy: s.opts.HTTPPolicy,
		HTTPClient: httpClient,
		HostCallObserver: func(call wasm.HostCall) {
			s.captureMu.Lock()
			s.hostCalls = append(s.hostCalls, call)
			s.captureMu.Unlock()
		},
	}
	p, err := wasm.New(ctx, artifact, manifest, wasmOpts)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Session) loadPluginLocked(ctx context.Context) error {
	pl, err := s.newWasmPlugin(ctx, s.artifact, s.manifest, s.config)
	if err != nil {
		return fmt.Errorf("harness: load %s: %w", s.artifact, err)
	}
	s.plugin = pl
	return nil
}

func (s *Session) closePluginLocked() error {
	if s.plugin == nil {
		return nil
	}
	err := s.plugin.Close()
	s.plugin = nil
	return err
}

// Close 关闭 guest 运行时并释放资源；可重复调用。
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closePluginLocked()
}

// Clock 返回会话使用的虚拟时钟。
func (s *Session) Clock() *clock.Virtual { return s.clock }

// Now 返回虚拟时钟当前时间（UTC）。
func (s *Session) Now() time.Time { return s.clock.Now() }

// Advance 推进虚拟时钟（确定性定时器/时间断言使用）。
func (s *Session) Advance(d time.Duration) error { return s.clock.Advance(d) }

// NewID 使用确定性 ID 生成器生成带前缀 ID。
func (s *Session) NewID(prefix string) string { return s.ids.NewID(prefix) }

// Manifest 返回当前插件 Manifest 副本。
func (s *Session) Manifest() plugin.Manifest { return cloneManifest(s.manifest) }

// Config 返回当前已校验配置副本。
func (s *Session) Config() map[string]any { return cloneMap(s.config) }

// State 返回会话底层 TrackedStore（可用于跨重载保留状态）。
func (s *Session) State() state.Store { return s.state }

// SeedState 在 guest 可见命名空间下预置初始状态（fixture 使用）。
func (s *Session) SeedState(ctx context.Context, entries []StateEntry) error {
	if ctx == nil {
		ctx = context.Background()
	}
	prefix := s.statePrefix()
	for _, entry := range entries {
		if err := s.state.Put(ctx, prefix+entry.Namespace, entry.Key, []byte(entry.Value)); err != nil {
			return fmt.Errorf("harness: seed state %s/%s: %w", entry.Namespace, entry.Key, err)
		}
	}
	return nil
}

func (s *Session) statePrefix() string {
	prefix := "wasm/" + s.manifest.Name + "/"
	if s.account != nil {
		prefix = "wasm/" + s.account.Key() + "/" + s.manifest.Name + "/"
	}
	return prefix
}

func (s *Session) snapshotStateLocked(ctx context.Context) []StateEntry {
	all := s.state.Snapshot(ctx)
	prefix := s.statePrefix()
	out := make([]StateEntry, 0, len(all))
	for _, entry := range all {
		if !strings.HasPrefix(entry.Namespace, prefix) {
			continue
		}
		out = append(out, StateEntry{
			Namespace: strings.TrimPrefix(entry.Namespace, prefix),
			Key:       entry.Key,
			Value:     entry.Value,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (s *Session) clearCapture() {
	s.captureMu.Lock()
	s.hostCalls = nil
	s.audits = nil
	s.emitted = nil
	s.captureMu.Unlock()
}

func (s *Session) snapshotCapture() (calls []wasm.HostCall, audits []plugin.AuditRecord, emitted []effect.Effect) {
	s.captureMu.Lock()
	defer s.captureMu.Unlock()
	calls = append([]wasm.HostCall(nil), s.hostCalls...)
	audits = append([]plugin.AuditRecord(nil), s.audits...)
	emitted = append([]effect.Effect(nil), s.emitted...)
	return calls, audits, emitted
}

// ProcessEvent 在真实 WASM 沙箱中处理一个事件，返回效果、宿主调用、能力拒绝与状态快照。
func (s *Session) ProcessEvent(ctx context.Context, ev event.Event) (RunResult, error) {
	return s.process(ctx, ev, false)
}

// ProcessProactive 以 proactive operation 处理事件（guest 必须显式提供 chat）。
func (s *Session) ProcessProactive(ctx context.Context, ev event.Event) (RunResult, error) {
	return s.process(ctx, ev, true)
}

func (s *Session) process(ctx context.Context, ev event.Event, proactive bool) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.plugin == nil {
		return RunResult{}, wasm.ErrClosed
	}
	s.clearCapture()
	var (
		effects []effect.Effect
		err     error
	)
	if proactive {
		effects, err = s.plugin.HandleProactive(ctx, ev)
	} else {
		effects, err = s.plugin.Handle(ctx, ev)
	}
	calls, audits, emitted := s.snapshotCapture()
	if len(emitted) > 0 {
		effects = append(effects, emitted...)
	}
	res := RunResult{
		Effects:           effects,
		HostCalls:         calls,
		Audits:            audits,
		CapabilityDenials: denialsFromCalls(calls),
		State:             s.snapshotStateLocked(ctx),
	}
	if err != nil {
		res.Error = err.Error()
	}
	s.redactRunResultLocked(&res)
	if err != nil {
		return res, s.redactSessionErrorLocked(err)
	}
	return res, nil
}

// redactRunResultLocked 对 RunResult 的观察/状态/错误/效果输出应用会话累积
// secret 脱敏，确保 harness 结果与 CLI JSON 不包含当前或历史配置/HTTP secret
// （#915）。调用方必须持有 s.mu。
func (s *Session) redactRunResultLocked(res *RunResult) {
	if res == nil || len(s.secretPatterns) == 0 {
		return
	}
	for i := range res.HostCalls {
		call := &res.HostCalls[i]
		call.Function = redactHarnessText(call.Function, s.secretPatterns)
		call.Capability = plugin.Capability(redactHarnessText(string(call.Capability), s.secretPatterns))
		call.Request = redactHarnessText(call.Request, s.secretPatterns)
		call.Response = redactHarnessText(call.Response, s.secretPatterns)
		call.ErrorCode = wasm.HostErrorCode(redactHarnessText(string(call.ErrorCode), s.secretPatterns))
		call.Error = redactHarnessText(call.Error, s.secretPatterns)
	}
	for i := range res.CapabilityDenials {
		denial := &res.CapabilityDenials[i]
		denial.Capability = redactHarnessText(denial.Capability, s.secretPatterns)
		denial.Function = redactHarnessText(denial.Function, s.secretPatterns)
		denial.Message = redactHarnessText(denial.Message, s.secretPatterns)
	}
	for i := range res.Audits {
		rec := &res.Audits[i]
		rec.Action = redactHarnessText(rec.Action, s.secretPatterns)
		rec.Content = redactHarnessText(rec.Content, s.secretPatterns)
		rec.UserID = redactHarnessText(rec.UserID, s.secretPatterns)
		rec.ChatID = redactHarnessText(rec.ChatID, s.secretPatterns)
		rec.Account = redactHarnessText(rec.Account, s.secretPatterns)
		if rec.Meta != nil {
			rec.Meta = redactHarnessValue(rec.Meta, s.secretPatterns).(map[string]any)
		}
	}
	for i := range res.State {
		res.State[i].Namespace = redactHarnessText(res.State[i].Namespace, s.secretPatterns)
		res.State[i].Key = redactHarnessText(res.State[i].Key, s.secretPatterns)
		res.State[i].Value = redactHarnessText(res.State[i].Value, s.secretPatterns)
	}
	for i := range res.Effects {
		redactHarnessEffect(&res.Effects[i], s.secretPatterns)
	}
	res.Error = redactHarnessText(res.Error, s.secretPatterns)
}

// redactSessionErrorLocked 脱敏 harness 返回的错误文本，同时保留原错误链以便
// errors.Is/errors.As 分类；防止 CLI 非 JSON/JSON 的 run_error 泄露 secret（#915）。
func (s *Session) redactSessionErrorLocked(err error) error {
	if err == nil || len(s.secretPatterns) == 0 {
		return err
	}
	message := redactHarnessText(err.Error(), s.secretPatterns)
	if message == err.Error() {
		return err
	}
	return &redactedHarnessError{err: err, message: message}
}

type redactedHarnessError struct {
	err     error
	message string
}

func (e *redactedHarnessError) Error() string { return e.message }
func (e *redactedHarnessError) Unwrap() error { return e.err }

func denialsFromCalls(calls []wasm.HostCall) []Denial {
	out := make([]Denial, 0)
	for _, call := range calls {
		if call.ErrorCode != wasm.HostErrCapabilityDenied {
			continue
		}
		out = append(out, Denial{
			Capability: string(call.Capability),
			Function:   call.Function,
			Message:    call.Error,
		})
	}
	return out
}

// ReloadConfig 校验并热替换配置；失败时保留旧配置与旧 guest 实例（恢复语义）。
func (s *Session) ReloadConfig(ctx context.Context, raw map[string]any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := validateConfig(s.schema, cloneMap(raw))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return wasm.ErrClosed
	}
	candidate, err := s.newWasmPlugin(ctx, s.artifact, s.manifest, validated)
	if err != nil {
		return fmt.Errorf("harness: reload config: %w", err)
	}
	old := s.plugin
	s.plugin = candidate
	s.config = validated
	reloadedPatterns := harnessSecretPatterns(s.opts.HTTPPolicy.Secrets, s.schema, validated)
	s.secretPatterns = mergeHarnessSecretPatterns(s.secretPatterns, reloadedPatterns)
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// ReloadArtifact 加载新的 .wasm 产物并原子替换当前 guest 实例（保留状态与时钟）。
// 加载/校验失败时保留旧实例。
func (s *Session) ReloadArtifact(ctx context.Context, artifactPath string, manifest plugin.Manifest, config map[string]any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(artifactPath) == "" {
		return errors.New("harness: artifact path is required")
	}
	if err := manifest.Validate(); err != nil {
		return fmt.Errorf("harness: manifest: %w", err)
	}
	validated, err := validateConfig(s.schema, cloneMap(config))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return wasm.ErrClosed
	}
	candidate, err := s.newWasmPlugin(ctx, artifactPath, manifest, validated)
	if err != nil {
		return fmt.Errorf("harness: reload artifact %s: %w", artifactPath, err)
	}
	old := s.plugin
	s.plugin = candidate
	s.artifact = artifactPath
	s.manifest = cloneManifest(manifest)
	s.config = validated
	reloadedPatterns := harnessSecretPatterns(s.opts.HTTPPolicy.Secrets, s.schema, validated)
	s.secretPatterns = mergeHarnessSecretPatterns(s.secretPatterns, reloadedPatterns)
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// MockPlatform 是确定性的本地平台适配器：只构造事件，不触网、不连接真实平台。
type MockPlatform struct {
	Tenant   string
	Platform string
	Account  string
	ChatID   string
	SenderID string
	clock    *clock.Virtual
	ids      clock.IDGenerator
}

// MockPlatform 返回绑定当前会话账号/时钟/ID 生成器的 mock 平台适配器。
func (s *Session) MockPlatform() MockPlatform {
	p := MockPlatform{
		Tenant:   DefaultTenant,
		Platform: DefaultPlatform,
		Account:  DefaultAccount,
		ChatID:   DefaultChatID,
		SenderID: DefaultSenderID,
		clock:    s.clock,
		ids:      s.ids,
	}
	if s.account != nil {
		if s.account.Tenant != "" {
			p.Tenant = s.account.Tenant
		}
		if s.account.Platform != "" {
			p.Platform = s.account.Platform
		}
		if s.account.Account != "" {
			p.Account = s.account.Account
		}
	}
	return p
}

// Event 构造一条确定性事件：ID/NativeID 来自种子化生成器，时间来自虚拟时钟。
func (p MockPlatform) Event(kind event.Kind, text string) event.Event {
	if kind == "" {
		kind = event.KindGroupMessage
	}
	now := DefaultStart()
	if p.clock != nil {
		now = p.clock.Now().UTC()
	}
	evtID := "evt-1"
	nativeID := "msg-1"
	if p.ids != nil {
		evtID = p.ids.NewID("evt")
		nativeID = p.ids.NewID("msg")
	}
	tenant, platform, account := p.Tenant, p.Platform, p.Account
	if tenant == "" {
		tenant = DefaultTenant
	}
	if platform == "" {
		platform = DefaultPlatform
	}
	if account == "" {
		account = DefaultAccount
	}
	return event.Event{
		Schema:     event.SchemaVersion,
		ID:         evtID,
		DedupKey:   event.MakeDedupKey(tenant, platform, account, p.ChatID, nativeID),
		NativeID:   nativeID,
		Tenant:     tenant,
		Platform:   platform,
		Account:    account,
		Kind:       kind,
		OccurredAt: now,
		ReceivedAt: now,
		Chat:       event.Chat{ID: p.ChatID, IsGroup: kind == event.KindGroupMessage},
		Sender:     event.User{ID: p.SenderID, DisplayName: "harness-user"},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: text}},
	}
}
