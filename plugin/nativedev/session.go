package nativedev

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/clock"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// ReloadResult 描述一次 Reload 对源码与配置的切换结果。
type ReloadResult struct {
	Changed        bool   `json:"changed"`
	SourceRebuilt  bool   `json:"source_rebuilt"`
	ConfigReloaded bool   `json:"config_reloaded"`
	Reason         string `json:"reason,omitempty"`
}

// Options 配置 Native dev 会话。
type Options struct {
	Dir           string
	ConfigPath    string
	TempBaseDir   string
	StateDir      string
	BuildFunc     func(ctx context.Context, moduleDir, outPath string) (string, error)
	WatchInterval time.Duration
	Watcher       SourceWatcher
	Seed          uint64
	OnLog         func(line string)
	OnReload      func(ReloadResult, error)
}

type runnerProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	exited  chan struct{}
	waitErr error

	mu     sync.Mutex
	closed bool
}

func startRunnerProcess(binary, configPath, stateDir string, onLog func(string)) (*runnerProcess, runnerResponse, error) {
	cmd := exec.Command(binary, "--config", configPath, "--state-dir", stateDir)
	cmd.Dir = filepath.Dir(binary)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, runnerResponse{}, fmt.Errorf("nativedev: open runner stdin: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, runnerResponse{}, fmt.Errorf("nativedev: open runner stdout: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, runnerResponse{}, fmt.Errorf("nativedev: open runner stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, runnerResponse{}, fmt.Errorf("nativedev: start runner: %w", err)
	}
	p := &runnerProcess{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdoutPipe, 64*1024),
		exited: make(chan struct{}),
	}
	go func() {
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			if onLog != nil {
				onLog(scanner.Text())
			}
		}
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	for {
		line, readErr := p.stdout.ReadBytes('\n')
		if readErr != nil {
			stopErr := p.stop()
			return nil, runnerResponse{}, errors.Join(
				fmt.Errorf("nativedev: read runner ready: %w", readErr),
				stopErr,
			)
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			continue
		}
		ready, decodeErr := decodeRunnerResponse(line)
		if decodeErr != nil {
			// 插件包 init() 可能在 RunMain 重定向 stdout 前打印内容；将其视为日志
			// 而不是控制协议，继续等待真正的 ready 帧。
			if onLog != nil {
				onLog("stdout: " + trimmed)
			}
			continue
		}
		if ready.Op != "ready" {
			if onLog != nil {
				onLog("stdout: " + trimmed)
			}
			continue
		}
		if ready.Error != "" {
			stopErr := p.stop()
			return nil, runnerResponse{}, errors.Join(errors.New(ready.Error), stopErr)
		}
		return p, ready, nil
	}
}

func decodeRunnerResponse(line []byte) (runnerResponse, error) {
	var resp runnerResponse
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(string(line))), &resp); err != nil {
		return resp, fmt.Errorf("nativedev: decode runner response: %w", err)
	}
	return resp, nil
}

func (p *runnerProcess) exchange(req runnerRequest) (runnerResponse, error) {
	if p == nil {
		return runnerResponse{}, errors.New("nativedev: runner is not running")
	}
	data, err := jsonx.Marshal(req)
	if err != nil {
		return runnerResponse{}, err
	}
	data = append(data, '\n')
	if _, err := p.stdin.Write(data); err != nil {
		return runnerResponse{}, fmt.Errorf("nativedev: write runner request: %w", err)
	}
	line, err := p.stdout.ReadBytes('\n')
	if err != nil {
		return runnerResponse{}, fmt.Errorf("nativedev: read runner response: %w", err)
	}
	return decodeRunnerResponse(line)
}

func (p *runnerProcess) stop() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.exited
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	if data, err := jsonx.Marshal(runnerRequest{Op: "shutdown"}); err == nil {
		data = append(data, '\n')
		_, _ = p.stdin.Write(data)
	}
	_ = p.stdin.Close()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-p.exited:
		return nil
	case <-timer.C:
		_ = p.cmd.Process.Kill()
		<-p.exited
		return errors.New("nativedev: runner did not exit within shutdown timeout")
	}
}

// Session 是一个 Native 插件本地开发会话。
type Session struct {
	mu sync.Mutex

	opts           Options
	project        *Project
	configOverride string
	configPath     string
	stateDir       string
	tempDir        string
	moduleDir      string
	buildSeq       int
	configSeq      int
	binary         string
	proc           *runnerProcess
	configJSONPath string
	effectiveCfg   map[string]any
	snapshot       map[string]string
	attempted      map[string]string
	seq            uint64
	ids            clock.IDGenerator
	closed         bool

	watcherCancel context.CancelFunc
	watcherDone   chan struct{}
}

// NewSession 构建并启动 Native 插件 Runner，返回可处理事件的 dev 会话。
func NewSession(ctx context.Context, opts Options) (session *Session, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	project, err := LoadProject(opts.Dir)
	if err != nil {
		return nil, err
	}
	configPath := resolveConfigPath(project.Dir, opts.ConfigPath)
	rawConfig, err := LoadPluginConfig(configPath, project.Name)
	if err != nil {
		return nil, err
	}
	project.ConfigPath = configPath
	project.Config = rawConfig

	tempDir, err := os.MkdirTemp(opts.TempBaseDir, "remilia-native-dev-*")
	if err != nil {
		return nil, fmt.Errorf("nativedev: create dev temp directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tempDir)
		}
	}()
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = filepath.Join(tempDir, "state")
	} else if !filepath.IsAbs(stateDir) {
		stateDir = filepath.Join(project.Dir, stateDir)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("nativedev: create state directory %s: %w", stateDir, err)
	}
	moduleDir := filepath.Join(tempDir, "runner-module")
	if err := writeRunnerModule(moduleDir, project.Dir, project.Module, project.Name); err != nil {
		return nil, err
	}
	session = &Session{
		opts:           opts,
		project:        project,
		configOverride: strings.TrimSpace(opts.ConfigPath),
		configPath:     configPath,
		stateDir:       stateDir,
		tempDir:        tempDir,
		moduleDir:      moduleDir,
		ids:            clock.NewSeededIDGenerator(opts.Seed),
	}
	defer func() {
		if err != nil && session != nil {
			_ = session.closeResources()
		}
	}()
	binaryPath := filepath.Join(tempDir, runnerBinaryName(session.nextBuildSeq()))
	if _, buildErr := buildRunner(ctx, moduleDir, binaryPath, opts.BuildFunc); buildErr != nil {
		return nil, buildErr
	}
	configJSONPath, err := session.writeConfigJSON(rawConfig)
	if err != nil {
		return nil, err
	}
	proc, ready, err := startRunnerProcess(binaryPath, configJSONPath, stateDir, opts.OnLog)
	if err != nil {
		return nil, err
	}
	session.binary = binaryPath
	session.proc = proc
	session.configJSONPath = configJSONPath
	session.applyReady(project, ready)
	snapshot, fpErr := session.computeFingerprint()
	if fpErr == nil {
		session.snapshot = snapshot
	}
	return session, nil
}

func (s *Session) nextBuildSeq() int {
	s.buildSeq++
	return s.buildSeq
}

func (s *Session) nextConfigSeq() int {
	s.configSeq++
	return s.configSeq
}

func (s *Session) applyReady(project *Project, ready runnerResponse) {
	project.Manifest = ready.Manifest
	project.Schema = append([]plugin.ConfigField(nil), ready.Schema...)
	s.project = project
	s.effectiveCfg = cloneMap(ready.Config)
}

func (s *Session) writeConfigJSON(raw map[string]any) (string, error) {
	data, err := jsonx.Marshal(cloneMap(raw))
	if err != nil {
		return "", fmt.Errorf("nativedev: encode config: %w", err)
	}
	path := filepath.Join(s.tempDir, fmt.Sprintf("config-%d.json", s.nextConfigSeq()))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("nativedev: write config JSON: %w", err)
	}
	return path, nil
}

// Project 返回当前项目元数据副本。
func (s *Session) Project() *Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.project == nil {
		return nil
	}
	copied := *s.project
	copied.Schema = append([]plugin.ConfigField(nil), s.project.Schema...)
	copied.Config = cloneMap(s.project.Config)
	return &copied
}

// Config 返回最近一次成功加载并校验/填充默认值后的有效配置。
func (s *Session) Config() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneMap(s.effectiveCfg)
}

// StateDir 返回当前 dev 会话使用的持久化状态目录。
func (s *Session) StateDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateDir
}

// ProcessEventSpec 用当前 Runner 处理一条本地测试事件。
func (s *Session) ProcessEventSpec(ctx context.Context, spec EventSpec) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.proc == nil {
		return Result{}, errors.New("nativedev: session is closed")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	ev, err := s.buildEvent(spec)
	if err != nil {
		return Result{}, err
	}
	resp, err := s.proc.exchange(runnerRequest{Op: "event", Event: &ev})
	if err != nil {
		return Result{}, err
	}
	if resp.Result == nil {
		if resp.Error != "" {
			return Result{}, errors.New(resp.Error)
		}
		return Result{}, errors.New("nativedev: runner returned empty event result")
	}
	res := *resp.Result
	if res.Error != "" {
		return res, errors.New(res.Error)
	}
	if resp.Error != "" {
		return res, errors.New(resp.Error)
	}
	return res, nil
}

func (s *Session) buildEvent(spec EventSpec) (event.Event, error) {
	seq := s.seq + 1
	tenant, platform, acct := defaultTenant, defaultPlatform, defaultAccount
	if spec.Tenant != "" {
		tenant = spec.Tenant
	}
	if spec.Platform != "" {
		platform = spec.Platform
	}
	if spec.Account != "" {
		acct = spec.Account
	}
	kind := event.Kind(strings.TrimSpace(spec.Kind))
	if kind == "" {
		kind = event.KindGroupMessage
	}
	isGroup := kind == event.KindGroupMessage || kind == event.KindGuildMessage
	if spec.IsGroup != nil {
		isGroup = *spec.IsGroup
	}
	chatID := spec.ChatID
	if chatID == "" {
		chatID = defaultChatID
	}
	senderID := spec.SenderID
	if senderID == "" {
		senderID = defaultSenderID
	}
	chatName := spec.ChatName
	if chatName == "" {
		chatName = "harness-chat"
	}
	senderName := spec.SenderName
	if senderName == "" {
		senderName = "harness-user"
	}
	start, _ := time.Parse(time.RFC3339, DefaultStartTime)
	now := start.UTC()
	nativeID := strings.TrimSpace(spec.NativeID)
	if nativeID == "" {
		nativeID = fmt.Sprintf("msg-%d", seq)
	}
	dedup := strings.TrimSpace(spec.DedupKey)
	if dedup == "" {
		dedup = event.MakeDedupKey(tenant, platform, acct, chatID, nativeID)
	}
	ev := event.Event{
		Schema:     event.SchemaVersion,
		ID:         fmt.Sprintf("evt-%d", seq),
		DedupKey:   dedup,
		NativeID:   nativeID,
		Tenant:     tenant,
		Platform:   platform,
		Account:    acct,
		Kind:       kind,
		OccurredAt: now,
		ReceivedAt: now,
		Seq:        seq,
		Chat:       event.Chat{ID: chatID, Name: chatName, IsGroup: isGroup},
		Sender:     event.User{ID: senderID, DisplayName: senderName},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: spec.Text}},
	}
	if err := ev.Validate(); err != nil {
		return event.Event{}, fmt.Errorf("nativedev: invalid event: %w", err)
	}
	s.seq = seq
	return ev, nil
}

// Reload 扫描项目文件并在源码或配置变化时重建/重启 Runner。
//
// 构建、配置校验或候选启动失败时保留旧的可用 Runner 与配置。
func (s *Session) Reload(ctx context.Context) (ReloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ReloadResult{}, errors.New("nativedev: session is closed")
	}
	fp, err := s.computeFingerprint()
	if err != nil {
		return ReloadResult{}, err
	}
	if fingerprintEqual(fp, s.snapshot) {
		return ReloadResult{Changed: false}, nil
	}
	if fingerprintEqual(fp, s.attempted) {
		return ReloadResult{Changed: false}, nil
	}
	failAttempt := func(rerr error) (ReloadResult, error) {
		s.attempted = fp
		return ReloadResult{}, rerr
	}
	configChanged := fingerprintEntryChanged(fp, s.snapshot, s.configPath)
	sourceChanged := fingerprintChangedFor(fp, s.snapshot, func(path string) bool {
		return !samePath(path, s.configPath)
	})
	if !sourceChanged && !configChanged {
		s.snapshot = fp
		s.attempted = nil
		return ReloadResult{Changed: false}, nil
	}

	var candidateProject *Project
	if sourceChanged {
		reloaded, lerr := LoadProject(s.project.Dir)
		if lerr != nil {
			return failAttempt(lerr)
		}
		if s.configOverride != "" {
			reloaded.ConfigPath = resolveConfigPath(reloaded.Dir, s.configOverride)
		}
		candidateProject = reloaded
	} else {
		copied := *s.project
		candidateProject = &copied
	}
	configPath := candidateProject.ConfigPath
	rawConfig, err := LoadPluginConfig(configPath, candidateProject.Name)
	if err != nil {
		return failAttempt(err)
	}
	candidateProject.ConfigPath = configPath
	candidateProject.Config = rawConfig
	if !sourceChanged {
		if _, err := validateSessionConfig(candidateProject.Name, candidateProject.Schema, rawConfig); err != nil {
			return failAttempt(err)
		}
	}
	candidateConfigPath, err := s.writeConfigJSON(rawConfig)
	if err != nil {
		return failAttempt(err)
	}

	result := ReloadResult{Changed: true, SourceRebuilt: sourceChanged, ConfigReloaded: true}
	if sourceChanged {
		if err := os.RemoveAll(s.moduleDir); err != nil {
			return failAttempt(fmt.Errorf("nativedev: reset runner module: %w", err))
		}
		if err := writeRunnerModule(s.moduleDir, candidateProject.Dir, candidateProject.Module, candidateProject.Name); err != nil {
			return failAttempt(err)
		}
	}
	candidateBinary := s.binary
	if sourceChanged {
		candidateBinary = filepath.Join(s.tempDir, runnerBinaryName(s.nextBuildSeq()))
		if _, buildErr := buildRunner(ctx, s.moduleDir, candidateBinary, s.opts.BuildFunc); buildErr != nil {
			_ = os.Remove(candidateBinary)
			return failAttempt(buildErr)
		}
	}
	oldBinary := s.binary
	oldConfigPath := s.configJSONPath
	oldProc := s.proc
	if oldProc != nil {
		_ = oldProc.stop()
	}
	s.proc = nil
	candidateProc, ready, startErr := startRunnerProcess(candidateBinary, candidateConfigPath, s.stateDir, s.opts.OnLog)
	if startErr != nil {
		if sourceChanged && candidateBinary != oldBinary {
			_ = os.Remove(candidateBinary)
		}
		restartErr := s.restoreOldRunner(oldBinary, oldConfigPath)
		if restartErr != nil {
			return failAttempt(errors.Join(startErr, fmt.Errorf("nativedev: restore previous runner: %w", restartErr)))
		}
		return failAttempt(startErr)
	}
	s.proc = candidateProc
	s.binary = candidateBinary
	s.configJSONPath = candidateConfigPath
	s.configPath = configPath
	s.applyReady(candidateProject, ready)
	if sourceChanged && oldBinary != candidateBinary && oldBinary != "" {
		_ = os.Remove(oldBinary)
	}
	s.snapshot = fp
	s.attempted = nil
	return result, nil
}

func (s *Session) restoreOldRunner(oldBinary, oldConfigPath string) error {
	if oldBinary == "" || oldConfigPath == "" {
		return errors.New("no previous runner binary/config available")
	}
	proc, ready, err := startRunnerProcess(oldBinary, oldConfigPath, s.stateDir, s.opts.OnLog)
	if err != nil {
		return err
	}
	s.proc = proc
	s.binary = oldBinary
	s.configJSONPath = oldConfigPath
	if s.project != nil {
		project := *s.project
		s.applyReady(&project, ready)
	}
	return nil
}

func validateSessionConfig(pluginName string, schema []plugin.ConfigField, raw map[string]any) (map[string]any, error) {
	if len(schema) == 0 {
		return cloneMap(raw), nil
	}
	validated, err := plugin.ValidateConfig(schema, cloneMap(raw))
	if err != nil {
		return nil, fmt.Errorf("nativedev: config for plugin %q: %w", pluginName, err)
	}
	return validated, nil
}

// StartWatcher 启动后台 watcher；ctx 取消或 Close 时退出。
func (s *Session) StartWatcher(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("nativedev: session is closed")
	}
	if s.watcherDone != nil {
		s.mu.Unlock()
		return errors.New("nativedev: watcher already started")
	}
	watcher := s.opts.Watcher
	interval := s.opts.WatchInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.watcherCancel = cancel
	s.watcherDone = done
	s.mu.Unlock()
	if watcher == nil {
		watcher = NewPollingWatcher(interval, s.fingerprintString)
	}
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
				result, err := s.Reload(watchCtx)
				if s.opts.OnReload != nil {
					s.opts.OnReload(result, err)
				}
			}
		}
	}()
	return nil
}

// Close 停止 watcher 与 Runner 子进程并清理本次会话创建的临时资源；幂等。
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		done := s.watcherDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	s.closed = true
	cancel := s.watcherCancel
	done := s.watcherDone
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	err := s.closeResources()
	if done != nil {
		<-done
	}
	return err
}

func (s *Session) closeResources() error {
	s.mu.Lock()
	proc := s.proc
	s.proc = nil
	tempDir := s.tempDir
	s.tempDir = ""
	s.mu.Unlock()
	var errs []error
	if proc != nil {
		if err := proc.stop(); err != nil {
			errs = append(errs, err)
		}
	}
	if tempDir != "" {
		if err := removeAllWithRetry(tempDir); err != nil {
			errs = append(errs, fmt.Errorf("nativedev: cleanup temp directory %s: %w", tempDir, err))
		}
	}
	return errors.Join(errs...)
}

func removeAllWithRetry(dir string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		if attempt < 4 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return err
}

func (s *Session) watchInputs() ([]string, error) {
	seen := make(map[string]struct{})
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		seen[filepath.Clean(path)] = struct{}{}
	}
	if s.configPath != "" {
		add(s.configPath)
	} else {
		add(filepath.Join(s.project.Dir, "config.yaml"))
		add(filepath.Join(s.project.Dir, "examples", "config.yaml"))
	}
	add(filepath.Join(s.project.Dir, "plugin.yaml"))
	add(filepath.Join(s.project.Dir, "go.mod"))
	add(filepath.Join(s.project.Dir, "go.sum"))
	skipStateDir := s.stateDir
	skipTempDir := s.tempDir
	_ = filepath.WalkDir(s.project.Dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != s.project.Dir {
				if samePath(path, skipStateDir) || samePath(path, skipTempDir) {
					return filepath.SkipDir
				}
				name := entry.Name()
				if name == ".git" || name == "vendor" || name == "dist" || name == "node_modules" || name == "testdata" {
					return filepath.SkipDir
				}
			}
			return nil
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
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

func (s *Session) computeFingerprint() (map[string]string, error) {
	files, err := s.watchInputs()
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
			return nil, fmt.Errorf("nativedev: read watch input %s: %w", path, readErr)
		}
		sum := sha256.Sum256(data)
		out[path] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

func (s *Session) fingerprintString() (string, error) {
	fp, err := s.computeFingerprint()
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
