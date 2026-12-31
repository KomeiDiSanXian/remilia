package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// SourceWatcher 是 dev 热重载的文件变更信号源；Changes 发出信号后由 DevSession
// 自己重新计算文件指纹，watcher 只需报告"可能变化"。
type SourceWatcher interface {
	Changes() <-chan struct{}
	Close() error
}

// PollingWatcher 是默认的文件轮询 watcher（生产 CLI 使用）；测试可注入自定义
// SourceWatcher 获得完全确定性的触发。
type PollingWatcher struct {
	interval    time.Duration
	fingerprint func() (string, error)
	changes     chan struct{}
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
}

// NewPollingWatcher 创建轮询 watcher；interval <=0 时使用 250ms。
func NewPollingWatcher(interval time.Duration, fingerprint func() (string, error)) *PollingWatcher {
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	w := &PollingWatcher{
		interval:    interval,
		fingerprint: fingerprint,
		changes:     make(chan struct{}, 1),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *PollingWatcher) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	last, err := w.fingerprint()
	if err != nil {
		last = ""
	}
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			current, err := w.fingerprint()
			if err != nil {
				current = ""
			}
			if current != last {
				last = current
				select {
				case w.changes <- struct{}{}:
				default:
				}
			}
		}
	}
}

// Changes 实现 SourceWatcher。
func (w *PollingWatcher) Changes() <-chan struct{} { return w.changes }

// Close 停止轮询 goroutine 并等待退出；可重复调用。
func (w *PollingWatcher) Close() error {
	w.closeOnce.Do(func() { close(w.stop) })
	<-w.done
	return nil
}

// ReloadResult 描述一次 dev 热重载的结果。
type ReloadResult struct {
	Changed        bool   `json:"changed"`
	SourceRebuilt  bool   `json:"source_rebuilt"`
	ConfigReloaded bool   `json:"config_reloaded"`
	Reason         string `json:"reason,omitempty"`
}

// DevOptions 配置本地 dev 会话。
type DevOptions struct {
	Dir           string
	ConfigPath    string // 覆盖项目 config.yaml 路径
	TempBaseDir   string
	BuildFunc     func(ctx context.Context, outPath string) (string, error) // 可选，测试注入
	WatchInterval time.Duration
	Watcher       SourceWatcher // 可选，测试注入确定性 watcher
	Clock         *clock.Virtual
	Seed          uint64
	Logger        *slog.Logger
	HTTPPolicy    wasm.HTTPPolicy
	HTTPClient    wasm.HTTPDoer
	CallTimeout   time.Duration
	OnReload      func(ReloadResult, error)
}

// DevSession 运行一个可热重载的本地 guest 开发会话：
//   - 源文件/manifest/schema 变化时重新构建并原子切换 guest；
//   - 配置变化时重新校验并原子切换 guest；
//   - 构建或校验失败时保留旧 guest、旧配置与本地状态；
//   - 状态 Store 与虚拟时钟跨重载保留，事件/ID 确定性；
//   - Close 停止 watcher、关闭 guest，并清理临时构建目录。
type DevSession struct {
	mu sync.Mutex

	opts       DevOptions
	project    *Project
	configPath string
	session    *Session
	clock      *clock.Virtual
	state      *TrackedStore
	artifact   string
	tempDir    string
	snapshot   map[string]string
	attempted  map[string]string
	buildSeq   int
	closed     bool

	watcherCancel context.CancelFunc
	watcherDone   chan struct{}
}

// NewDevSession 加载项目、构建初始产物并启动一个可执行的 guest 会话。
// 初始构建/加载失败会清理临时目录并返回错误。
func NewDevSession(ctx context.Context, opts DevOptions) (dev *DevSession, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	project, err := LoadProject(opts.Dir)
	if err != nil {
		return nil, err
	}
	configPath := strings.TrimSpace(opts.ConfigPath)
	if configPath == "" {
		configPath = project.ConfigPath
	} else if !filepath.IsAbs(configPath) {
		configPath = filepath.Join(project.Dir, configPath)
	}
	clk := opts.Clock
	if clk == nil {
		clk = clock.NewVirtual(DefaultStart())
	}
	tempDir, err := os.MkdirTemp(opts.TempBaseDir, "remilia-plugin-dev-*")
	if err != nil {
		return nil, fmt.Errorf("harness: create dev temp directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tempDir)
		}
	}()
	stateStore := NewTrackedStore(state.NewMemoryWithClock(clk.Now))
	rawConfig, err := LoadPluginConfigFile(configPath)
	if err != nil {
		return nil, err
	}
	validated, err := project.ValidateConfig(rawConfig)
	if err != nil {
		return nil, err
	}
	artifact := filepath.Join(tempDir, "plugin-0.wasm")
	if opts.BuildFunc != nil {
		_, err = opts.BuildFunc(ctx, artifact)
	} else {
		_, err = project.Build(ctx, artifact)
	}
	if err != nil {
		return nil, err
	}
	sessionOpts := Options{
		Manifest:     project.Manifest,
		ArtifactPath: artifact,
		ConfigSchema: project.Schema,
		Config:       validated,
		Clock:        clk,
		State:        stateStore,
		Seed:         opts.Seed,
		HTTPPolicy:   opts.HTTPPolicy,
		HTTPClient:   opts.HTTPClient,
		Logger:       opts.Logger,
		CallTimeout:  opts.CallTimeout,
	}
	session, err := NewSession(ctx, sessionOpts)
	if err != nil {
		return nil, err
	}
	dev = &DevSession{
		opts:       opts,
		project:    project,
		configPath: configPath,
		session:    session,
		clock:      clk,
		state:      stateStore,
		artifact:   artifact,
		tempDir:    tempDir,
	}
	snapshot, fpErr := dev.computeFingerprint()
	if fpErr == nil {
		dev.snapshot = snapshot
	}
	return dev, nil
}

// Clock 返回 dev 会话的虚拟时钟。
func (d *DevSession) Clock() *clock.Virtual { return d.clock }

// Project 返回当前项目元数据副本（不复制 schema 内部指针；只读使用）。
func (d *DevSession) Project() *Project {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.project == nil {
		return nil
	}
	copied := *d.project
	copied.Schema = append([]plugin.ConfigField(nil), d.project.Schema...)
	copied.Config = cloneMap(d.project.Config)
	return &copied
}

// Config 返回当前已校验配置副本。
func (d *DevSession) Config() map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return nil
	}
	return d.session.Config()
}

// ProcessEvent 使用当前 guest 实例处理事件（重载期间串行化）。
func (d *DevSession) ProcessEvent(ctx context.Context, ev event.Event) (RunResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.session == nil {
		return RunResult{}, wasm.ErrClosed
	}
	return d.session.ProcessEvent(ctx, ev)
}

// ProcessEventSpec 用紧凑 FixtureEvent 描述构造事件并处理（CLI dev 输入使用）。
func (d *DevSession) ProcessEventSpec(ctx context.Context, spec FixtureEvent) (RunResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.session == nil {
		return RunResult{}, wasm.ErrClosed
	}
	fx := Fixture{Schema: FixtureSchema, Name: "dev-event", Event: &spec}
	ev := buildFixtureEvent(d.session, fx)
	if spec.Proactive {
		return d.session.ProcessProactive(ctx, ev)
	}
	return d.session.ProcessEvent(ctx, ev)
}

// StateSnapshot 返回跨重载保留的 guest 可见状态快照（已按当前会话累积
// secret 模式脱敏，与 RunResult/CLI JSON 一致；#915）。
func (d *DevSession) StateSnapshot(ctx context.Context) []StateEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return nil
	}
	session := d.session
	session.mu.Lock()
	entries := session.snapshotStateLocked(ctx)
	patterns := append([]string(nil), session.secretPatterns...)
	session.mu.Unlock()
	return redactHarnessStateEntries(entries, patterns)
}

// Reload 重新扫描项目文件并在需要时原子热重载 guest/config。
//
// 构建失败、配置校验失败或新 guest 加载失败时保持旧实例/旧配置/旧状态不变，
// 返回具体错误；调用方可在修复后再次 Reload。
func (d *DevSession) Reload(ctx context.Context) (ReloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ReloadResult{}, wasm.ErrClosed
	}
	fp, err := d.computeFingerprint()
	if err != nil {
		return ReloadResult{}, err
	}
	if fingerprintEqual(fp, d.snapshot) {
		return ReloadResult{Changed: false}, nil
	}
	if fingerprintEqual(fp, d.attempted) {
		// 上次尝试失败且文件未再变化：不重复刷错误；若调用方显式调用则仍报告当前状态。
		return ReloadResult{Changed: false}, nil
	}
	attemptAndFail := func(rerr error) (ReloadResult, error) {
		d.attempted = fp
		return ReloadResult{}, rerr
	}
	sourceChanged := fingerprintChangedFor(fp, d.snapshot, func(path string) bool {
		return !samePath(path, d.configPath) && !samePath(path, filepath.Join(d.project.Dir, "config.yaml"))
	})
	configChanged := fingerprintEntryChanged(fp, d.snapshot, d.configPath)
	if !sourceChanged && !configChanged {
		// 只有非构建/非配置输入变化（例如注释文件被删除）：忽略。
		d.snapshot = fp
		d.attempted = nil
		return ReloadResult{Changed: false}, nil
	}

	project := d.project
	if sourceChanged {
		reloaded, lerr := LoadProject(d.project.Dir)
		if lerr != nil {
			return attemptAndFail(fmt.Errorf("harness: dev reload project: %w", lerr))
		}
		project = reloaded
	}
	rawConfig, cerr := LoadPluginConfigFile(d.configPath)
	if cerr != nil {
		return attemptAndFail(cerr)
	}
	validated, verr := project.ValidateConfig(rawConfig)
	if verr != nil {
		return attemptAndFail(verr)
	}

	result := ReloadResult{Changed: true, SourceRebuilt: sourceChanged, ConfigReloaded: configChanged || sourceChanged}
	artifact := d.artifact
	if sourceChanged {
		d.buildSeq++
		candidatePath := filepath.Join(d.tempDir, fmt.Sprintf("plugin-%d.wasm", d.buildSeq))
		var buildErr error
		if d.opts.BuildFunc != nil {
			_, buildErr = d.opts.BuildFunc(ctx, candidatePath)
		} else {
			_, buildErr = project.Build(ctx, candidatePath)
		}
		if buildErr != nil {
			_ = os.Remove(candidatePath)
			return attemptAndFail(buildErr)
		}
		artifact = candidatePath
	}
	sessionOpts := Options{
		Manifest:     project.Manifest,
		ArtifactPath: artifact,
		ConfigSchema: project.Schema,
		Config:       validated,
		Clock:        d.clock,
		State:        d.state,
		Seed:         d.opts.Seed,
		HTTPPolicy:   d.opts.HTTPPolicy,
		HTTPClient:   d.opts.HTTPClient,
		Logger:       d.opts.Logger,
		CallTimeout:  d.opts.CallTimeout,
	}
	candidate, nerr := NewSession(ctx, sessionOpts)
	if nerr != nil {
		if sourceChanged {
			_ = os.Remove(artifact)
		}
		return attemptAndFail(fmt.Errorf("harness: dev reload load: %w", nerr))
	}
	oldSession := d.session
	if oldSession != nil {
		// 跨 config/artifact 热重载累积保留旧 secret 模式，确保保留状态与
		// 旧观察中的历史 secret 仍被脱敏（#915）。
		oldSession.mu.Lock()
		inheritedPatterns := append([]string(nil), oldSession.secretPatterns...)
		oldSession.mu.Unlock()
		candidate.mu.Lock()
		candidate.secretPatterns = mergeHarnessSecretPatterns(inheritedPatterns, candidate.secretPatterns)
		candidate.mu.Unlock()
	}
	oldArtifact := d.artifact
	d.session = candidate
	d.project = project
	d.project.Config = rawConfig
	d.artifact = artifact
	if oldSession != nil {
		_ = oldSession.Close()
	}
	if sourceChanged && oldArtifact != "" && oldArtifact != artifact {
		_ = os.Remove(oldArtifact)
	}
	d.snapshot = fp
	d.attempted = nil
	return result, nil
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return strings.EqualFold(filepath.Clean(aa), filepath.Clean(bb))
}

func fingerprintEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

func fingerprintEntryChanged(next, prev map[string]string, path string) bool {
	if path == "" {
		return false
	}
	key := filepath.Clean(path)
	if next[key] != prev[key] {
		return true
	}
	// case-insensitive path fallback (Windows)
	for k, v := range next {
		if samePath(k, path) {
			for pk, pv := range prev {
				if samePath(pk, path) {
					return v != pv
				}
			}
			return true
		}
	}
	return false
}

func fingerprintChangedFor(next, prev map[string]string, include func(string) bool) bool {
	keys := make(map[string]struct{}, len(next)+len(prev))
	for key := range next {
		keys[key] = struct{}{}
	}
	for key := range prev {
		keys[key] = struct{}{}
	}
	for key := range keys {
		if !include(key) {
			continue
		}
		if next[key] != prev[key] {
			return true
		}
	}
	return false
}

// watchInputs 返回 dev 需要监听的文件（源码/manifest/schema/配置/plugin.yaml/go.mod）。
func (d *DevSession) watchInputs() ([]string, error) {
	seen := make(map[string]struct{})
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		clean := filepath.Clean(path)
		seen[clean] = struct{}{}
	}
	add(d.configPath)
	add(filepath.Join(d.project.Dir, "config.yaml"))
	add(filepath.Join(d.project.Dir, "plugin.yaml"))
	add(d.project.ManifestPath)
	add(d.project.SchemaPath)
	add(filepath.Join(d.project.Dir, "go.mod"))
	add(filepath.Join(d.project.Dir, "go.sum"))
	_ = filepath.WalkDir(d.project.Dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != d.project.Dir && (name == ".git" || name == "vendor" || name == "keys" || name == "dist" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") || entry.Name() == "go.mod" || entry.Name() == "go.sum" {
			add(path)
		}
		return nil
	})
	files := make([]string, 0, len(seen))
	for path := range seen {
		files = append(files, path)
	}
	sort.Strings(files)
	return files, nil
}

func (d *DevSession) computeFingerprint() (map[string]string, error) {
	files, err := d.watchInputs()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(files))
	for _, path := range files {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				out[path] = "missing"
				continue
			}
			return nil, fmt.Errorf("harness: read watch input %s: %w", path, readErr)
		}
		sum := sha256.Sum256(data)
		out[path] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

func (d *DevSession) fingerprintString() (string, error) {
	fp, err := d.computeFingerprint()
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(fp))
	for key := range fp {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(fp[key])
		builder.WriteByte('\n')
	}
	return builder.String(), nil
}

// StartWatcher 启动后台 watcher goroutine；ctx 取消或 Close 时退出并释放 watcher。
// 同一个 DevSession 只能启动一次 watcher。
func (d *DevSession) StartWatcher(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return wasm.ErrClosed
	}
	if d.watcherDone != nil {
		d.mu.Unlock()
		return errors.New("harness: dev watcher already started")
	}
	watcher := d.opts.Watcher
	interval := d.opts.WatchInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.watcherCancel = cancel
	d.watcherDone = done
	if watcher == nil {
		watcher = NewPollingWatcher(interval, d.fingerprintString)
	}
	d.mu.Unlock()
	go func() {
		defer close(done)
		defer func() { _ = watcher.Close() }()
		for {
			select {
			case <-watchCtx.Done():
				return
			case _, ok := <-watcher.Changes():
				if !ok {
					return
				}
				result, err := d.Reload(watchCtx)
				if d.opts.OnReload != nil {
					d.opts.OnReload(result, err)
				}
			}
		}
	}()
	return nil
}

// Close 停止 watcher、关闭 guest 并清理临时构建目录；可重复调用。
func (d *DevSession) Close() error {
	d.mu.Lock()
	if d.closed {
		done := d.watcherDone
		d.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	d.closed = true
	cancel := d.watcherCancel
	done := d.watcherDone
	session := d.session
	d.session = nil
	tempDir := d.tempDir
	d.tempDir = ""
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var errs []error
	if session != nil {
		if err := session.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if done != nil {
		<-done
	}
	if tempDir != "" {
		if err := removeAllWithRetry(tempDir); err != nil {
			errs = append(errs, fmt.Errorf("harness: cleanup dev temp directory %s: %w", tempDir, err))
		}
	}
	return errors.Join(errs...)
}

func removeAllWithRetry(dir string) error {
	var err error
	for range 3 {
		err = os.RemoveAll(dir)
		if err == nil {
			return nil
		}
	}
	return err
}
