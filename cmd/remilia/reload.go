package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

// defaultReloadDebounce 是检测到文件变化后等待文件写入稳定的时长。
const defaultReloadDebounce = 300 * time.Millisecond

// reloadOptions 是 configReloader 的构造参数。
type reloadOptions struct {
	// Enabled 对应 config 的 reload.enabled；false 时 Start 是空操作。
	Enabled bool
	Path    string
	// Interval 是轮询间隔；启动时已经过配置校验（>=1s）。
	Interval time.Duration
	// Debounce 是快速连续写入的静默窗口；<=0 表示不防抖。
	Debounce time.Duration
	Logger   *slog.Logger
	// Initial 是启动时已生效的配置；用于计算重启专属字段差异，并让
	// 未修改的启动文件在首次轮询时被识别为“无变化”。
	Initial *Config
	// Apply 应用可热加载子集（当前只有 logging.*）。失败时整份配置被拒绝。
	Apply func(*Config) error
	// ApplyWithRollback 可选：与 Apply 二选一，设置时优先。返回的 rollback
	// 用于后续 ApplyConfig 失败时恢复 Apply 已产生的运行时副作用（#607）。
	ApplyWithRollback func(previous, next *Config) (rollback func() error, err error)
	// ApplyTransition 是 Apply 的上下文/差异增强版本（#554）：previous 是已接受
	// 配置，next 是候选配置；实现负责插件/scheduler.jobs/logging 的事务应用与
	// 失败回滚。设置后优先于 Apply。
	ApplyTransition func(ctx context.Context, previous, next *Config) error
	// RollbackTransition 在 ApplyTransition 成功但 ApplyConfig 失败时撤销本次
	// 已应用的热加载变更（例如恢复旧插件配置/logging）。
	RollbackTransition func(ctx context.Context, previous, next *Config) error
	// Classify 覆盖变更分类（插件热重载能力、scheduler.jobs 热应用）；为空时使用
	// #440 之前的静态顶层段分类。
	Classify app.ConfigClassifier
	// ApplyConfig 可选；在所有热加载子集应用后执行额外的密钥/egress 轮换应用
	//（#429）。失败时整份配置被拒绝（运行期状态回滚到 previous）。
	ApplyConfig func(previous, next *Config) error
	// Validate 是启动路径附加的校验（例如 plugins.* 必须匹配已注册 manifest）。
	// 为空时只使用 ParseConfig 的 schema 校验。
	Validate func(*Config) error
	// WriteValidate 是 PUT /api/v1/config 额外的校验（例如插件 ConfigSchema）；
	// 在 Validate 之后执行。热加载轮询不调用它，保持既有 reload 语义不变。
	WriteValidate func(*Config) error
	// WriteOps 可注入配置原子写入/重命名的失败与取消钩子，仅测试使用。
	WriteOps *app.ConfigWriteOps
	// Parse 可替换解析函数，测试使用；默认 ParseConfig。
	Parse func([]byte) (*Config, error)
	// ReadFile 可替换读取函数，测试使用；默认 os.ReadFile。
	ReadFile func(string) ([]byte, error)
	// NewTicker 可注入确定性 ticker 源，仅测试使用；nil 时使用 time.NewTicker。
	NewTicker func(time.Duration) (<-chan time.Time, func())
	// WaitDebounce 可注入 debounce 等待，仅测试使用；nil 时使用 time.NewTimer。
	WaitDebounce func(ctx context.Context, d time.Duration) bool
}

// configReloader 轮询配置文件并把可热加载字段应用到运行中的组件。
//
// 语义：
//   - 只有 parse+validate+apply 全部成功才替换当前配置；否则旧配置继续生效；
//   - 相同内容（包括上一次被拒绝的内容）只处理一次，避免日志刷屏；
//   - 应用阶段只改 logging.*，不重启 runtime、不丢弃事件；
//   - 重启专属字段变化时接受配置但记录 restart_required，由 /healthz 暴露。
type configReloader struct {
	enabled           bool
	path              string
	interval          time.Duration
	debounce          time.Duration
	parse             func([]byte) (*Config, error)
	apply             func(*Config) error
	applyWithRollback func(previous, next *Config) (func() error, error)
	applyTrans        func(context.Context, *Config, *Config) error
	rollbackTrans     func(context.Context, *Config, *Config) error
	applyConfig       func(previous, next *Config) error
	classify          app.ConfigClassifier
	validate          func(*Config) error
	writeValidate     func(*Config) error
	writeOps          *app.ConfigWriteOps
	readFile          func(string) ([]byte, error)
	newTicker         func(time.Duration) (<-chan time.Time, func())
	waitDebounce      func(ctx context.Context, d time.Duration) bool
	logger            *slog.Logger

	// applyMu 串行化 Reload，保证解析/应用/记录是一个整体。
	applyMu sync.Mutex

	mu           sync.Mutex
	current      *Config
	lastApplied  []byte
	lastRejected []byte
	lastAttempt  time.Time
	lastSuccess  time.Time
	lastError    string
	readError    string
	restart      []string
	restartDiag  []string
	appliedSects []string
	appliedPlugs []string
	restartPlugs []string

	cancel context.CancelFunc
	done   chan struct{}
}

// newConfigReloader 构造配置监听器；路径与间隔必须合法。
func newConfigReloader(opts reloadOptions) (*configReloader, error) {
	if opts.Path == "" {
		return nil, errors.New("config reloader: path is required")
	}
	if opts.Interval <= 0 {
		return nil, errors.New("config reloader: interval must be positive")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Parse == nil {
		opts.Parse = ParseConfig
	}
	if opts.ReadFile == nil {
		opts.ReadFile = os.ReadFile
	}
	if opts.Apply == nil {
		opts.Apply = func(*Config) error { return nil }
	}
	newTicker := opts.NewTicker
	if newTicker == nil {
		newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			ticker := time.NewTicker(d)
			return ticker.C, ticker.Stop
		}
	}
	r := &configReloader{
		enabled:           opts.Enabled,
		path:              opts.Path,
		interval:          opts.Interval,
		debounce:          opts.Debounce,
		parse:             opts.Parse,
		apply:             opts.Apply,
		applyWithRollback: opts.ApplyWithRollback,
		applyTrans:        opts.ApplyTransition,
		rollbackTrans:     opts.RollbackTransition,
		applyConfig:       opts.ApplyConfig,
		classify:          opts.Classify,
		validate:          opts.Validate,
		writeValidate:     opts.WriteValidate,
		writeOps:          opts.WriteOps,
		readFile:          opts.ReadFile,
		newTicker:         newTicker,
		waitDebounce:      opts.WaitDebounce,
		logger:            opts.Logger,
		current:           opts.Initial,
	}
	if r.enabled {
		r.seed()
	}
	return r, nil
}

// Start 启动轮询协程；enabled=false 时是空操作。
func (r *configReloader) Start(ctx context.Context) {
	if r == nil || !r.enabled {
		return
	}
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.cancel = cancel
	r.done = done
	r.mu.Unlock()
	go r.loop(ctx, done)
}

// CurrentConfig 返回最近一次被接受（含 restart_required 变更）的配置快照。
func (r *configReloader) CurrentConfig() *Config {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

// Close 停止轮询协程并等待退出；重复调用安全。
func (r *configReloader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel = nil
	r.done = nil
	r.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// seed 把与启动配置一致的当前文件内容记为已应用，避免启动后立即
// 触发一次无意义的重载。文件在此期间变化时不记录，交给轮询正常处理。
func (r *configReloader) seed() {
	r.mu.Lock()
	initial := r.current
	r.mu.Unlock()
	if initial == nil {
		return
	}
	raw, err := r.readFile(r.path)
	if err != nil {
		return
	}
	parsed, err := r.parse(raw)
	if err != nil {
		return
	}
	if !reflect.DeepEqual(parsed, initial) {
		return
	}
	r.mu.Lock()
	r.lastApplied = append([]byte(nil), raw...)
	r.mu.Unlock()
}

// loop 按固定间隔读取配置；检测到变化后等待防抖窗口再应用。
func (r *configReloader) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticks, stop := r.newTicker(r.interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		raw, err := r.readFile(r.path)
		if err != nil {
			r.recordReadError(err)
			continue
		}
		r.clearReadError()
		if !r.changed(raw) {
			continue
		}
		stable, ok := r.settle(ctx, raw)
		if !ok {
			return
		}
		if stable == nil {
			continue
		}
		// 失败已在 reloadLocked 内部记录并打日志；继续等待下一次修改。
		_ = r.reloadWatched(stable)
	}
}

// reloadWatched 在串行化锁内重新读取当前文件并应用已防抖的快照。
//
// 持锁后重读文件，避免 watcher 在读取/防抖与拿锁之间被并发配置写入替换后，
// 用陈旧快照覆盖新配置；若文件在 settle 后又变化，则交给下一轮轮询重新防抖。
func (r *configReloader) reloadWatched(stable []byte) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	current, err := r.readFile(r.path)
	if err != nil {
		r.recordReadError(err)
		return err
	}
	r.clearReadError()
	if !r.changed(current) {
		return nil
	}
	if !bytes.Equal(current, stable) {
		return nil
	}
	return r.reloadLocked(context.Background(), stable)
}

// changed 报告内容是否既不是当前配置也不是上一次被拒绝的内容。
func (r *configReloader) changed(raw []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastApplied != nil && bytes.Equal(raw, r.lastApplied) {
		return false
	}
	if r.lastRejected != nil && bytes.Equal(raw, r.lastRejected) {
		return false
	}
	return true
}

// settle 等待文件安静 debounce；期间内容变化则重新计时。
// 返回 nil,true 表示文件暂时不可读，交给下一轮轮询。
func (r *configReloader) settle(ctx context.Context, raw []byte) ([]byte, bool) {
	if r.debounce <= 0 {
		return raw, true
	}
	stable := raw
	// 上限避免持续写入把监听协程永久卡住。
	for range 10 {
		if r.waitDebounce != nil {
			if !r.waitDebounce(ctx, r.debounce) {
				return nil, false
			}
		} else {
			timer := time.NewTimer(r.debounce)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, false
			case <-timer.C:
			}
		}
		next, err := r.readFile(r.path)
		if err != nil {
			r.recordReadError(err)
			return nil, true
		}
		if bytes.Equal(next, stable) {
			return stable, true
		}
		stable = next
	}
	return stable, true
}

// Reload 解析并应用一份配置内容。
//
// 返回 nil 表示内容被接受；返回 error 时旧配置保持不变。内容与上次成功
// 应用或上次被拒绝的字节完全一致时不做任何事（被拒绝的内容返回原错误）。
func (r *configReloader) Reload(raw []byte) error {
	if r == nil {
		return nil
	}
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	return r.reloadLocked(context.Background(), raw)
}

func (r *configReloader) classifyChanges(previous, next *Config) app.ConfigChangeClassification {
	if r.classify != nil {
		return r.classify(previous, next)
	}
	return app.LegacyConfigChangeClassification(previous, next)
}

func (r *configReloader) validateForWrite(next *Config) error {
	if r.validate != nil {
		if err := r.validate(next); err != nil {
			return err
		}
	}
	if r.writeValidate != nil {
		if err := r.writeValidate(next); err != nil {
			return err
		}
	}
	return nil
}

// applyChanges 执行热加载变更与附加密钥/egress 变更；ApplyConfig 失败时尝试撤销
// 已应用的热加载变更，避免新旧配置与运行期状态分裂。
func (r *configReloader) applyChanges(ctx context.Context, previous, next *Config) error {
	var err error
	switch {
	case r.applyTrans != nil:
		err = r.applyTrans(ctx, previous, next)
	case r.apply != nil:
		err = r.apply(next)
	}
	if err != nil {
		return fmt.Errorf("config: apply: %w", err)
	}
	if r.applyConfig != nil {
		if err := r.applyConfig(previous, next); err != nil {
			if r.rollbackTrans != nil {
				if rbErr := r.rollbackTrans(context.Background(), previous, next); rbErr != nil {
					return fmt.Errorf("config: apply secrets: %w (rollback failed: %v)", err, rbErr)
				}
			}
			return fmt.Errorf("config: apply secrets: %w", err)
		}
	}
	return nil
}

// reloadLocked 是 Reload 的持锁实现；调用方必须持有 applyMu。
func (r *configReloader) reloadLocked(ctx context.Context, raw []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.lastApplied != nil && bytes.Equal(raw, r.lastApplied) {
		r.mu.Unlock()
		return nil
	}
	if r.lastRejected != nil && bytes.Equal(raw, r.lastRejected) {
		errText := r.lastError
		r.mu.Unlock()
		if errText == "" {
			return errors.New("config: previously rejected")
		}
		return errors.New(errText)
	}
	r.lastAttempt = time.Now().UTC()
	previous := r.current
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		r.reject(raw, err)
		return err
	}

	next, err := r.parse(raw)
	if err != nil {
		r.reject(raw, err)
		return err
	}
	if r.validate != nil {
		if err := r.validate(next); err != nil {
			err = r.redactErr(err, previous, next)
			r.reject(raw, err)
			return err
		}
	}
	rollback, err := r.applyRuntime(ctx, previous, next)
	if err != nil {
		err = fmt.Errorf("config: apply: %w", err)
		err = r.redactErr(err, previous, next)
		r.reject(raw, err)
		return err
	}
	if r.applyConfig != nil {
		if applyErr := r.applyConfig(previous, next); applyErr != nil {
			err := fmt.Errorf("config: apply secrets: %w", applyErr)
			if rbErr := runRollback(rollback); rbErr != nil {
				err = fmt.Errorf("config: apply secrets: %w (rollback failed: %v)", applyErr, rbErr)
			}
			err = r.redactErr(err, previous, next)
			r.reject(raw, err)
			return err
		}
	}
	classification := r.classifyChanges(previous, next)
	r.accept(raw, next, classification)
	return nil
}

// applyRuntime 执行 Apply 阶段并返回幂等回滚函数；ApplyWithRollback 优先于
// 旧 Apply 选项（#607）。
func (r *configReloader) applyRuntime(ctx context.Context, previous, next *Config) (func() error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.applyWithRollback != nil {
		rollback, err := r.applyWithRollback(previous, next)
		if err != nil {
			return nil, err
		}
		if rollback == nil {
			return func() error { return nil }, nil
		}
		return rollback, nil
	}
	if r.applyTrans != nil {
		if err := r.applyTrans(ctx, previous, next); err != nil {
			return nil, err
		}
		return func() error {
			if r.rollbackTrans == nil {
				return nil
			}
			return r.rollbackTrans(context.WithoutCancel(ctx), previous, next)
		}, nil
	}
	if r.apply != nil {
		if err := r.apply(next); err != nil {
			return nil, err
		}
		// 兼容旧 Apply 回调：ApplyConfig 失败时重新应用 previous 配置以恢复
		// 可逆的运行时状态（#607）；新代码应使用 ApplyWithRollback 精确回滚。
		if previous == nil {
			return func() error { return nil }, nil
		}
		return func() error {
			if err := r.apply(previous); err != nil {
				return fmt.Errorf("restore previous config: %w", err)
			}
			return nil
		}, nil
	}
	return func() error { return nil }, nil
}

func runRollback(rollback func() error) error {
	if rollback == nil {
		return nil
	}
	return rollback()
}

func (r *configReloader) redactErr(err error, configs ...*Config) error {
	if err == nil {
		return nil
	}
	var values []string
	for _, cfg := range configs {
		if cfg != nil {
			values = append(values, cfg.SecretValues()...)
		}
	}
	if len(values) == 0 {
		return err
	}
	text := err.Error()
	redacted := secret.Redact(text, values...)
	if redacted == text {
		return err
	}
	return errors.New(redacted)
}

// reject 记录失败并保留旧配置。
func (r *configReloader) reject(raw []byte, err error) {
	r.mu.Lock()
	r.lastRejected = append([]byte(nil), raw...)
	r.lastError = err.Error()
	r.mu.Unlock()
	// 只记录错误文本，绝不输出配置内容（可能含 token/secret）。
	r.logger.Warn("config: reload rejected; keeping previous configuration",
		"path", r.path, "error", err)
}

// accept 记录成功；重启专属字段变化只告警，由运维择机重启。
func (r *configReloader) accept(raw []byte, next *Config, classification app.ConfigChangeClassification) {
	r.mu.Lock()
	r.lastApplied = append([]byte(nil), raw...)
	r.lastRejected = nil
	r.current = next
	r.lastError = ""
	r.restart = append([]string(nil), classification.RestartRequired...)
	r.restartDiag = append([]string(nil), classification.RestartDiagnostics...)
	r.appliedSects = append([]string(nil), classification.AppliedSections...)
	r.appliedPlugs = append([]string(nil), classification.AppliedPlugins...)
	r.restartPlugs = append([]string(nil), classification.RestartRequiredPlugins...)
	r.lastSuccess = time.Now().UTC()
	r.mu.Unlock()

	r.logger.Info("config: reloaded", "path", r.path)
	next.LogDeprecationWarnings(r.logger)
	if len(r.restart) > 0 || len(r.restartPlugs) > 0 {
		r.logger.Warn("config: restart required for changed fields; hot-reloadable fields were applied",
			"fields", r.restart, "plugins", r.restartPlugs, "diagnostics", r.restartDiag)
	}
}

// recordReadError 记录读取失败；只在错误文本变化时打日志，避免刷屏。
func (r *configReloader) recordReadError(err error) {
	text := fmt.Sprintf("read config: %v", err)
	r.mu.Lock()
	changed := r.readError != text
	r.readError = text
	r.mu.Unlock()
	if changed {
		r.logger.Warn("config: read failed; keeping previous configuration",
			"path", r.path, "error", err)
	}
}

// clearReadError 在文件重新可读后清掉读取错误。
func (r *configReloader) clearReadError() {
	r.mu.Lock()
	r.readError = ""
	r.mu.Unlock()
}

// Health 返回 /healthz 的 config_reload 字段。
func (r *configReloader) Health() control.ReloadStatus {
	if r == nil {
		return control.ReloadStatus{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	errText := r.lastError
	if errText == "" {
		errText = r.readError
	}
	return control.ReloadStatus{
		Enabled:                r.enabled,
		LastAttempt:            r.lastAttempt,
		LastSuccess:            r.lastSuccess,
		AppliedSections:        append([]string(nil), r.appliedSects...),
		AppliedPlugins:         append([]string(nil), r.appliedPlugs...),
		RestartRequired:        append([]string(nil), r.restart...),
		RestartRequiredPlugins: append([]string(nil), r.restartPlugs...),
		RestartDiagnostics:     append([]string(nil), r.restartDiag...),
		Error:                  errText,
	}
}

// ReloadNow 读取当前配置文件并立即应用一次（#187）。
//
// 与轮询监听共用 Reload 的校验/应用/去重逻辑；即使 reload.enabled=false 也可
// 通过 owner-only 的 POST /api/v1/config/reload 手动触发。错误时旧配置保持不变。
func (r *configReloader) ReloadNow(ctx context.Context) (control.ConfigReloadResult, error) {
	if r == nil {
		return control.ConfigReloadResult{}, errors.New("config reloader is not available")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return control.ConfigReloadResult{Status: r.Health()}, err
		}
	}
	if _, err := r.readFile(r.path); err != nil {
		r.recordReadError(err)
		return control.ConfigReloadResult{Status: r.Health()}, err
	}
	r.clearReadError()
	// 与配置写入/监听器共用 applyMu；持锁后重读文件，避免把加锁前读到的
	// 陈旧快照覆盖到刚完成的配置写入之上。
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return control.ConfigReloadResult{Status: r.Health()}, err
		}
	}
	latest, err := r.readFile(r.path)
	if err != nil {
		r.recordReadError(err)
		return control.ConfigReloadResult{Status: r.Health()}, err
	}
	r.clearReadError()
	reloadErr := r.reloadLocked(ctx, latest)
	status := r.Health()
	result := control.ConfigReloadResult{
		Applied:                reloadErr == nil,
		AppliedSections:        append([]string(nil), status.AppliedSections...),
		AppliedPlugins:         append([]string(nil), status.AppliedPlugins...),
		RestartRequired:        append([]string(nil), status.RestartRequired...),
		RestartRequiredPlugins: append([]string(nil), status.RestartRequiredPlugins...),
		RestartDiagnostics:     append([]string(nil), status.RestartDiagnostics...),
		Status:                 status,
	}
	if reloadErr != nil {
		return result, reloadErr
	}
	return result, nil
}

// restartOnlyChanges 返回发生变化且需要重启才能生效的顶层配置段。
//
// 这里只比较“段”而非逐字段：错误信息只需要告诉运维改了什么大类，
// 同时避免把敏感值写进日志。可热加载子集是 logging.* 与仅涉及订阅密钥轮换的
// egress.*，由 app.RestartRequiredConfigSections 统一分类。
func restartOnlyChanges(old, next *Config) []string {
	return app.RestartRequiredConfigSections(old, next)
}
