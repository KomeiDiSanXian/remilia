package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// Options 构造包管理器。
type Options struct {
	// Config 是 plugins.registry 配置（零值使用默认目录/通道）。
	Config Config
	// Trust 是 plugins.trust 配置（lockfile + 受信任 key/撤销列表）。
	Trust trust.Config
	// ConfigPath 是待编辑的 v2 配置 YAML 路径。
	ConfigPath string
	// ValidateConfig 在替换配置前验证新 YAML（分发版传入 app.ParseConfig）。
	ValidateConfig func([]byte) error
	// HTTPClient 覆盖默认 HTTPS 客户端（测试注入，会跳过 ca_file 传输构建）。
	HTTPClient *http.Client
	// Sleep 覆盖重试等待（确定性测试注入）。
	Sleep func(context.Context, time.Duration) error
	// Env 覆盖环境变量读取（默认 os.LookupEnv）。
	Env func(string) (string, bool)
	// Now 覆盖时钟（审计/安装时间与 Retry-After 计算）。
	Now func() time.Time
	// ExtraSecrets 是额外需要脱敏的敏感值。
	ExtraSecrets []string
}

// ResolveOptions 控制版本约束、通道与来源选择。
type ResolveOptions struct {
	// Constraint 是 semver 约束（如 ^1.2.0、>=1.0.0,<2.0.0、1.0.0）；空表示任意版本。
	Constraint string
	// Channel 是 stable|rc|beta；空使用配置默认值。
	Channel string
	// Source 是限定使用的源名；空表示按配置顺序尝试所有源。
	Source string
	// AllowPrerelease 覆盖 channel 限制，接受任意预发布版本。
	AllowPrerelease bool
	// AllowDowngrade 允许安装/更新到低于当前已安装版本。
	AllowDowngrade bool
}

// InstallRequest 是 install 请求。
type InstallRequest struct {
	Name    string
	Options ResolveOptions
}

// UpdateRequest 是 update 请求；Name 为空表示更新全部已安装插件。
type UpdateRequest struct {
	Name    string
	Options ResolveOptions
}

// ChangeResult 描述一次安装/更新/移除/回滚的可观察结果。
type ChangeResult struct {
	Operation      string `json:"operation"`
	Plugin         string `json:"plugin"`
	Status         string `json:"status"`
	Changed        bool   `json:"changed"`
	FromVersion    string `json:"from_version,omitempty"`
	Version        string `json:"version,omitempty"`
	Source         string `json:"source,omitempty"`
	Registry       string `json:"registry,omitempty"`
	ArtifactPath   string `json:"artifact_path,omitempty"`
	ManifestPath   string `json:"manifest_path,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	KeyID          string `json:"key_id,omitempty"`
	Constraint     string `json:"constraint,omitempty"`
}

// Manager 是文件系统元数据驱动的插件包管理器。
//
// 所有变更在 state_dir 文件锁内串行执行；每次变更先通过事务 journal 备份
// 目标文件，全部替换成功后才标记 committed。失败或重启后的 Recover 会
// 恢复旧文件，因此不会出现部分激活。
type Manager struct {
	cfg            Config
	trustCfg       trust.Config
	configPath     string
	validateConfig func([]byte) error
	tr             *transport
	now            func() time.Time
	secrets        []string
	txnHook        txnHook
}

// New 构造 Manager；不访问文件系统状态（仅校验配置与构建 HTTPS 客户端）。
func New(opts Options) (*Manager, error) {
	cfg := opts.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	trustCfg := opts.Trust
	if err := trustCfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: plugins.trust: %v", ErrInvalidConfig, err)
	}
	env := opts.Env
	if env == nil {
		env = os.LookupEnv
	}
	secrets := append([]string(nil), opts.ExtraSecrets...)
	for _, source := range cfg.Sources {
		name := strings.TrimSpace(source.TokenEnv)
		if name == "" {
			continue
		}
		if value, ok := env(name); ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, strings.TrimSpace(value))
		}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	tr, err := newTransport(cfg, transportOptions{
		Client:  opts.HTTPClient,
		Sleep:   opts.Sleep,
		Env:     env,
		Now:     now,
		Secrets: secrets,
	})
	if err != nil {
		return nil, err
	}
	return &Manager{
		cfg:            cfg,
		trustCfg:       trustCfg,
		configPath:     strings.TrimSpace(opts.ConfigPath),
		validateConfig: opts.ValidateConfig,
		tr:             tr,
		now:            now,
		secrets:        secrets,
	}, nil
}

// Close 释放自建 HTTP 连接（不改变磁盘状态）。
func (m *Manager) Close() {
	if m != nil && m.tr != nil {
		m.tr.CloseIdleConnections()
	}
}

// Config 返回默认化后的配置副本。
func (m *Manager) Config() Config {
	if m == nil {
		return Config{}
	}
	return m.cfg
}

func (m *Manager) stateDir() string { return m.cfg.StateDir }

func (m *Manager) stateDirExists() bool {
	info, err := os.Stat(m.stateDir())
	return err == nil && info.IsDir()
}

// withMutationLock 创建 state_dir、持有排他文件锁并先执行崩溃恢复。
func (m *Manager) withMutationLock(ctx context.Context, fn func() error) error {
	return m.withLock(ctx, true, true, fn)
}

func (m *Manager) withLock(ctx context.Context, createDir, recoverFirst bool, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if createDir {
		if err := os.MkdirAll(m.stateDir(), 0o700); err != nil {
			return fmt.Errorf("plugin pkgmgr: create state dir: %w", err)
		}
	}
	lock := flock.New(filepath.Join(m.stateDir(), ".lock"))
	locked, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		_ = lock.Close()
		return err
	}
	if !locked {
		_ = lock.Close()
		return errors.New("plugin pkgmgr: could not acquire state lock")
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()
	if recoverFirst {
		if _, err := Recover(ctx, m.stateDir()); err != nil {
			return err
		}
	}
	return fn()
}

// withReadLock 在没有 state_dir 时直接执行；存在时加排他锁并恢复挂起事务，
// 以便读操作也能在崩溃后看到一致状态。
func (m *Manager) withReadLock(ctx context.Context, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !m.stateDirExists() {
		return fn()
	}
	return m.withMutationLock(ctx, fn)
}

// Recover 显式恢复挂起事务；无 state_dir/journal 时为 no-op。
func (m *Manager) Recover(ctx context.Context) (RecoveryResult, error) {
	if m == nil {
		return RecoveryResult{}, errors.New("plugin pkgmgr: nil manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !m.stateDirExists() {
		return RecoveryResult{}, nil
	}
	var result RecoveryResult
	err := m.withLock(ctx, false, false, func() error {
		var err error
		result, err = Recover(ctx, m.stateDir())
		return err
	})
	return result, err
}

// EffectiveResolveOptions 归一化请求的通道/约束并解析源列表。
func (m *Manager) effectiveResolve(name string, opts ResolveOptions) (ResolveOptions, plugin.Dependency, []SourceConfig, error) {
	if err := validatePluginName(strings.TrimSpace(name)); err != nil {
		return opts, plugin.Dependency{}, nil, fmt.Errorf("%w: plugin name: %v", ErrInvalidConfig, err)
	}
	opts.Constraint = strings.TrimSpace(opts.Constraint)
	channel := strings.ToLower(strings.TrimSpace(opts.Channel))
	if channel == "" {
		channel = m.cfg.Channel
	}
	if !ValidChannel(channel) {
		return opts, plugin.Dependency{}, nil, fmt.Errorf("%w: channel must be stable|rc|beta, got %q", ErrInvalidConfig, opts.Channel)
	}
	opts.Channel = channel
	dep, err := parseConstraint(strings.TrimSpace(name), opts.Constraint)
	if err != nil {
		return opts, plugin.Dependency{}, nil, err
	}
	var sources []SourceConfig
	if src := strings.TrimSpace(opts.Source); src != "" {
		source, ok := m.cfg.SourceByName(src)
		if !ok {
			return opts, plugin.Dependency{}, nil, fmt.Errorf("%w: unknown registry source %q", ErrInvalidConfig, src)
		}
		sources = []SourceConfig{source}
	} else {
		sources = append([]SourceConfig(nil), m.cfg.Sources...)
	}
	if len(sources) == 0 {
		return opts, plugin.Dependency{}, nil, ErrNoSources
	}
	return opts, dep, sources, nil
}

// resolveCandidate 在所有匹配约束/通道的候选中选择最高语义化版本。
func (m *Manager) resolveCandidate(ctx context.Context, name string, opts ResolveOptions) (*candidate, error) {
	effective, dep, sources, err := m.effectiveResolve(name, opts)
	if err != nil {
		return nil, err
	}
	allowPre := effective.AllowPrerelease || m.cfg.AllowPrerelease
	var errs []error
	var best *candidate
	packageSeen := false
	versionSeen := false
	for _, source := range sources {
		view, base, err := m.tr.fetchIndex(ctx, source)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, pkg := range view.packages {
			if pkg.name != name {
				continue
			}
			packageSeen = true
			for _, pv := range pkg.versions {
				versionSeen = true
				if pv.entry.Yanked {
					continue
				}
				if !channelAllows(effective.Channel, pv.version, allowPre) {
					continue
				}
				if !dep.Matches(pv.version) {
					continue
				}
				if best == nil || pv.version.Compare(best.pv.version) > 0 {
					sourceCopy := source
					best = &candidate{
						pkgName: name,
						source:  sourceCopy,
						base:    base,
						pv:      pv,
					}
				}
			}
		}
	}
	if best != nil {
		return best, nil
	}
	if len(errs) > 0 && len(errs) == len(sources) {
		return nil, errors.Join(errs...)
	}
	switch {
	case !packageSeen:
		return nil, fmt.Errorf("plugin pkgmgr: plugin %q is not present in configured registry sources (constraint=%q channel=%s)",
			name, effective.Constraint, effective.Channel)
	case !versionSeen:
		return nil, fmt.Errorf("plugin pkgmgr: plugin %q has no published versions", name)
	default:
		return nil, fmt.Errorf("plugin pkgmgr: plugin %q has no non-yanked version matching constraint=%q channel=%s (use --channel beta or --allow-prerelease for prereleases)",
			name, effective.Constraint, effective.Channel)
	}
}

type candidate struct {
	pkgName string
	source  SourceConfig
	base    string
	pv      parsedVersion
}

// Install 安装指定插件（可带版本约束），成功后原子更新配置/lockfile/制品。
func (m *Manager) Install(ctx context.Context, req InstallRequest) (ChangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(req.Name)
	var result ChangeResult
	var opErr error
	err := m.withMutationLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		if _, active := state.activeRecord(name); !active {
			rawCfg, cfgErr := m.readConfigRaw()
			if cfgErr != nil {
				return cfgErr
			}
			entries, parseErr := parseExternalPlugins(rawCfg)
			if parseErr != nil {
				return parseErr
			}
			for _, ep := range entries {
				if strings.TrimSpace(ep.Name) == name {
					return fmt.Errorf("%w: %s is declared in external_plugins; remove it before using remilia plugin install", ErrManualPlugin, name)
				}
			}
		}
		cand, err := m.resolveCandidate(ctx, name, req.Options)
		if err != nil {
			return err
		}
		result, opErr = m.applyCandidateLocked(ctx, state, name, req.Options, cand, "install")
		return opErr
	})
	if err == nil {
		err = opErr
	}
	if err != nil {
		if !errors.Is(err, errCrashSimulated) {
			_ = m.appendAudit(AuditRecord{Operation: "install", Plugin: name, Result: "error", Error: m.redact(err.Error())})
		}
		return result, err
	}
	result.Operation = "install"
	auditResult := "ok"
	if !result.Changed {
		auditResult = "noop"
	}
	if auditErr := m.appendAudit(AuditRecord{
		Operation: "install", Plugin: result.Plugin, Version: result.Version, Source: result.Source,
		Registry: result.Registry, KeyID: result.KeyID, Result: auditResult,
		ArtifactSHA256: result.ArtifactSHA256, ManifestSHA256: result.ManifestSHA256,
	}); auditErr != nil {
		return result, auditErr
	}
	return result, nil
}

// Update 更新指定插件；Name 为空时更新全部已安装插件。
func (m *Manager) Update(ctx context.Context, req UpdateRequest) ([]ChangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(req.Name)
	if name != "" {
		result, err := m.updateOne(ctx, name, req.Options)
		if err != nil {
			if !errors.Is(err, errCrashSimulated) {
				_ = m.appendAudit(AuditRecord{Operation: "update", Plugin: name, Result: "error", Error: m.redact(err.Error())})
			}
			return nil, err
		}
		return []ChangeResult{result}, nil
	}
	if strings.TrimSpace(req.Options.Constraint) != "" {
		return nil, fmt.Errorf("%w: --constraint requires a plugin name", ErrInvalidConfig)
	}
	var names []string
	err := m.withReadLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		for _, rec := range state.Plugins {
			if !rec.Removed && rec.Data != nil {
				names = append(names, rec.Name)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var results []ChangeResult
	var errs []error
	for _, n := range names {
		result, uErr := m.updateOne(ctx, n, req.Options)
		if uErr != nil {
			if !errors.Is(uErr, errCrashSimulated) {
				_ = m.appendAudit(AuditRecord{Operation: "update", Plugin: n, Result: "error", Error: m.redact(uErr.Error())})
			}
			errs = append(errs, fmt.Errorf("plugin %q: %w", n, uErr))
			continue
		}
		results = append(results, result)
	}
	return results, errors.Join(errs...)
}

func (m *Manager) updateOne(ctx context.Context, name string, opts ResolveOptions) (ChangeResult, error) {
	var result ChangeResult
	var opErr error
	err := m.withMutationLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		rec, ok := state.activeRecord(name)
		if !ok {
			return fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		if strings.TrimSpace(opts.Constraint) == "" && rec.Data != nil && strings.TrimSpace(rec.Data.Constraint) != "" {
			opts.Constraint = rec.Data.Constraint
		}
		cand, err := m.resolveCandidate(ctx, name, opts)
		if err != nil {
			return err
		}
		result, opErr = m.applyCandidateLocked(ctx, state, name, opts, cand, "update")
		return opErr
	})
	if err == nil {
		err = opErr
	}
	if err != nil {
		return result, err
	}
	result.Operation = "update"
	auditResult := "ok"
	if !result.Changed {
		auditResult = "noop"
	}
	if auditErr := m.appendAudit(AuditRecord{
		Operation: "update", Plugin: result.Plugin, Version: result.Version, Source: result.Source,
		Registry: result.Registry, KeyID: result.KeyID, Result: auditResult,
		ArtifactSHA256: result.ArtifactSHA256, ManifestSHA256: result.ManifestSHA256,
	}); auditErr != nil {
		return result, auditErr
	}
	return result, nil
}

func cloneRecordData(in *RecordData) *RecordData {
	if in == nil {
		return nil
	}
	out := *in
	out.Events = append([]string(nil), in.Events...)
	return &out
}

func cloneState(in *State) *State {
	if in == nil {
		return &State{Schema: StateSchema, Plugins: make([]Record, 0)}
	}
	out := &State{Schema: StateSchema, NextSnapshotID: in.NextSnapshotID, Plugins: make([]Record, len(in.Plugins))}
	for i, rec := range in.Plugins {
		copyRec := rec
		copyRec.Data = cloneRecordData(rec.Data)
		copyRec.History = append([]Snapshot(nil), rec.History...)
		out.Plugins[i] = copyRec
	}
	return out
}

func normalizePathForConfig(p string) string {
	return filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
}

func pathsEqual(a, b string) bool {
	cleanA := filepath.Clean(strings.TrimSpace(a))
	cleanB := filepath.Clean(strings.TrimSpace(b))
	if cleanA == cleanB {
		return true
	}
	absA, errA := filepath.Abs(cleanA)
	absB, errB := filepath.Abs(cleanB)
	return errA == nil && errB == nil && absA == absB
}

// checkManagedState 验证已安装 record 与配置/lockfile/制品/manifest 完全一致。
// 用于防止在漂移或损坏状态上继续 update/install。
func (m *Manager) checkManagedState(name string, rec *Record, cfgEntry ExternalPlugin, cfgPresent bool, lock *trust.Lockfile) error {
	if rec == nil || rec.Data == nil {
		return fmt.Errorf("%w: plugin %q has no installed metadata", ErrInvalidConfig, name)
	}
	if !cfgPresent {
		return fmt.Errorf("plugin pkgmgr: plugin %q is installed but missing from external_plugins (drift)", name)
	}
	entry := cfgEntry.Normalize()
	data := rec.Data
	if entry.Name != name {
		return fmt.Errorf("plugin pkgmgr: plugin %q config name mismatch %q (drift)", name, entry.Name)
	}
	if !pathsEqual(entry.Path, data.ArtifactPath) {
		return fmt.Errorf("plugin pkgmgr: plugin %q config path %s differs from installed artifact %s (drift)", name, entry.Path, data.ArtifactPath)
	}
	if entry.Version != data.Version {
		return fmt.Errorf("plugin pkgmgr: plugin %q config version %s differs from installed version %s (drift)", name, entry.Version, data.Version)
	}
	if data.Scope != "" && entry.Scope != data.Scope {
		return fmt.Errorf("plugin pkgmgr: plugin %q config scope %s differs from signed manifest scope %s (drift)", name, entry.Scope, data.Scope)
	}
	if lock == nil {
		return fmt.Errorf("plugin pkgmgr: plugin %q lockfile unavailable (drift)", name)
	}
	lockEntry, ok := lock.Entry(name)
	if !ok {
		return fmt.Errorf("plugin pkgmgr: plugin %q is missing from lockfile (drift)", name)
	}
	expectedEntry := trust.Entry{
		Name:           name,
		Version:        data.Version,
		Source:         trust.SourceWASM,
		ManifestSHA256: data.ManifestSHA256,
		ArtifactSHA256: data.ArtifactSHA256,
		KeyID:          data.KeyID,
		Signature:      data.Signature,
	}
	if !lockEntriesEqual(lockEntry, expectedEntry) {
		return fmt.Errorf("plugin pkgmgr: plugin %q lockfile entry differs from installed metadata (drift)", name)
	}
	artifactPath := filepath.FromSlash(data.ArtifactPath)
	artifact, err := os.ReadFile(artifactPath)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed artifact %s is unreadable (drift): %w", name, data.ArtifactPath, err)
	}
	if trust.HashBytes(artifact) != data.ArtifactSHA256 {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed artifact %s hash differs from metadata (drift)", name, data.ArtifactPath)
	}
	manifestPath := filepath.FromSlash(data.ManifestPath)
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed manifest %s is unreadable (drift): %w", name, data.ManifestPath, err)
	}
	var manifest plugin.Manifest
	if err := jsonx.Unmarshal(manifestData, &manifest); err != nil {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed manifest %s is invalid (drift): %w", name, data.ManifestPath, err)
	}
	manifestHash, err := trust.HashManifest(manifest)
	if err != nil {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed manifest hash: %w", name, err)
	}
	if manifestHash != data.ManifestSHA256 {
		return fmt.Errorf("plugin pkgmgr: plugin %q installed manifest hash differs from metadata (drift)", name)
	}
	return nil
}

// applyCandidateLocked 在 mutation lock 内验证/暂存/提交候选版本。
func (m *Manager) applyCandidateLocked(ctx context.Context, state *State, name string, opts ResolveOptions, cand *candidate, operation string) (ChangeResult, error) {
	workRoot := filepath.Join(m.stateDir(), "tmp")
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return ChangeResult{}, fmt.Errorf("plugin pkgmgr: create work dir: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, "work-")
	if err != nil {
		return ChangeResult{}, fmt.Errorf("plugin pkgmgr: create work dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	mat, err := m.materialize(ctx, workDir, cand)
	if err != nil {
		return ChangeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ChangeResult{}, err
	}

	rawConfig, err := m.readConfigRaw()
	if err != nil {
		return ChangeResult{}, err
	}
	entries, err := parseExternalPlugins(rawConfig)
	if err != nil {
		return ChangeResult{}, err
	}
	var cfgEntry ExternalPlugin
	cfgPresent := false
	for _, ep := range entries {
		if strings.TrimSpace(ep.Name) == name {
			cfgEntry = ep
			cfgPresent = true
			break
		}
	}
	lockPath, err := m.lockfilePath()
	if err != nil {
		return ChangeResult{}, err
	}
	lock, err := m.loadLockOrNew()
	if err != nil {
		return ChangeResult{}, err
	}
	lockEntry, lockPresent := lock.Entry(name)
	recIdx, recPtr := state.findRecord(name)
	var prevActive *Record
	var prevData *RecordData
	var oldHistory []Snapshot
	var oldTombstoneBackups []string
	if recIdx >= 0 && recPtr != nil {
		if recPtr.Removed {
			oldHistory = nil
			oldTombstoneBackups = prunedBackups(recPtr.History)
		} else if recPtr.Data != nil {
			prevActive = recPtr
			prevData = recPtr.Data
			oldHistory = recPtr.History
		}
	}
	if prevActive == nil {
		if cfgPresent {
			return ChangeResult{}, fmt.Errorf("%w: %s is declared in external_plugins; remove it before using remilia plugin install", ErrManualPlugin, name)
		}
		managedArtifact := ManagedArtifactPath(m.cfg.InstallDir, name)
		managedManifest := ManagedManifestPath(m.cfg.InstallDir, name)
		for _, p := range []string{managedArtifact, managedManifest} {
			if _, statErr := os.Stat(p); statErr == nil {
				return ChangeResult{}, fmt.Errorf("%w: %s exists but plugin is not tracked in package state; remove it or use rollback/verify", ErrInvalidConfig, normalizePathForConfig(p))
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return ChangeResult{}, fmt.Errorf("plugin pkgmgr: stat %s: %w", p, statErr)
			}
		}
	} else {
		if err := m.checkManagedState(name, prevActive, cfgEntry, cfgPresent, lock); err != nil {
			return ChangeResult{}, err
		}
		prevVer, parseErr := plugin.ParseVersion(prevData.Version)
		if parseErr != nil {
			return ChangeResult{}, fmt.Errorf("%w: installed plugin %q version %q is not semver: %v", ErrInvalidConfig, name, prevData.Version, parseErr)
		}
		cmp := cand.pv.version.Compare(prevVer)
		if cmp == 0 {
			if mat.entry.ManifestSHA256 == prevData.ManifestSHA256 && mat.entry.ArtifactSHA256 == prevData.ArtifactSHA256 {
				return ChangeResult{
					Operation:      operation,
					Plugin:         name,
					Status:         "up-to-date",
					Changed:        false,
					Version:        prevData.Version,
					Source:         prevData.Source,
					Registry:       prevData.Registry,
					ArtifactPath:   prevData.ArtifactPath,
					ManifestPath:   prevData.ManifestPath,
					ManifestSHA256: prevData.ManifestSHA256,
					ArtifactSHA256: prevData.ArtifactSHA256,
					KeyID:          prevData.KeyID,
					Constraint:     prevData.Constraint,
				}, nil
			}
			return ChangeResult{}, fmt.Errorf("%w: plugin %q version %s is already installed with different manifest/artifact content; bump the version instead of replacing signed content",
				ErrIntegrity, name, prevData.Version)
		}
		if cmp < 0 && !opts.AllowDowngrade && !m.cfg.AllowDowngrade {
			return ChangeResult{}, fmt.Errorf("%w: plugin %q installed=%s target=%s (use --allow-downgrade or plugins.registry.allow_downgrade=true)",
				ErrDowngrade, name, prevData.Version, mat.manifest.Version)
		}
		if prevData.StateSchemaVersion > mat.manifest.StateSchemaVersion {
			// 旧二进制可能无法读取新格式运行时状态：显式拒绝降级写入/覆盖。
			return ChangeResult{}, fmt.Errorf("%w: plugin %q runtime state schema installed=%d target=%d",
				ErrRuntimeStateIncompatible, name, prevData.StateSchemaVersion, mat.manifest.StateSchemaVersion)
		}
	}

	managedArtifactOS := ManagedArtifactPath(m.cfg.InstallDir, name)
	managedManifestOS := ManagedManifestPath(m.cfg.InstallDir, name)
	managedArtifactDisplay := normalizePathForConfig(managedArtifactOS)
	managedManifestDisplay := normalizePathForConfig(managedManifestOS)
	events := []string(nil)
	if cfgPresent {
		events = append([]string(nil), cfgEntry.Events...)
	}

	snapID := state.nextSnapshot()
	snap := Snapshot{ID: snapID, Operation: operation, At: formatTime(m.now())}
	var snapArtifactData, snapManifestData []byte
	if prevActive != nil {
		dataCopy := cloneRecordData(prevData)
		snap.Previous = dataCopy
		snap.StateSchemaVersion = prevData.StateSchemaVersion
		ce := cfgEntry
		ce.Events = append([]string(nil), cfgEntry.Events...)
		ce.Capabilities = append([]string(nil), cfgEntry.Capabilities...)
		if len(cfgEntry.Extra) > 0 {
			ce.Extra = make(map[string]any, len(cfgEntry.Extra))
			maps.Copy(ce.Extra, cfgEntry.Extra)
		}
		snap.ConfigEntry = &ce
		snap.ConfigPresent = true
		if lockPresent {
			le := lockEntry
			snap.LockEntry = &le
			snap.LockPresent = true
		}
		artifactPath := filepath.FromSlash(prevData.ArtifactPath)
		artifactData, readErr := os.ReadFile(artifactPath)
		if readErr != nil {
			return ChangeResult{}, fmt.Errorf("plugin pkgmgr: backup installed artifact %s: %w", prevData.ArtifactPath, readErr)
		}
		manifestData, readErr := os.ReadFile(filepath.FromSlash(prevData.ManifestPath))
		if readErr != nil {
			return ChangeResult{}, fmt.Errorf("plugin pkgmgr: backup installed manifest %s: %w", prevData.ManifestPath, readErr)
		}
		snap.ArtifactPresent = true
		snap.ArtifactBackup = backupRelPath(name, snapID, ".wasm")
		snap.ManifestPresent = true
		snap.ManifestBackup = backupRelPath(name, snapID, ".manifest.json")
		snapArtifactData = artifactData
		snapManifestData = manifestData
	} else if lockPresent {
		le := lockEntry
		snap.LockEntry = &le
		snap.LockPresent = true
	}

	history := append([]Snapshot{snap}, oldHistory...)
	cappedHistory, prunedRel := capHistory(history, maxHistorySnapshots)

	now := formatTime(m.now())
	installedAt := now
	if prevData != nil && prevData.InstalledAt != "" {
		installedAt = prevData.InstalledAt
	}
	constraint := strings.TrimSpace(opts.Constraint)
	newData := &RecordData{
		Version:            mat.manifest.Version,
		Source:             trust.SourceWASM,
		Registry:           cand.source.Name,
		ArtifactPath:       managedArtifactDisplay,
		ManifestPath:       managedManifestDisplay,
		ManifestSHA256:     mat.entry.ManifestSHA256,
		ArtifactSHA256:     mat.entry.ArtifactSHA256,
		KeyID:              mat.entry.KeyID,
		Signature:          mat.entry.Signature,
		Scope:              string(mat.manifest.Scope),
		Events:             append([]string(nil), events...),
		Constraint:         constraint,
		InstalledAt:        installedAt,
		UpdatedAt:          now,
		StateSchemaVersion: mat.manifest.StateSchemaVersion,
	}
	newRecord := Record{Name: name, Data: newData, History: cappedHistory}

	newCfgEntry := ExternalPlugin{
		Name:               name,
		Path:               managedArtifactDisplay,
		Version:            mat.manifest.Version,
		Scope:              string(mat.manifest.Scope),
		Events:             append([]string(nil), events...),
		Capabilities:       capabilityNames(mat.manifest.Capabilities),
		StateSchemaVersion: mat.manifest.StateSchemaVersion,
	}
	if cfgPresent {
		newCfgEntry.Extra = cfgEntry.Extra
	}
	newConfigBytes, err := editExternalPlugins(rawConfig, name, &newCfgEntry)
	if err != nil {
		return ChangeResult{}, err
	}
	if err := m.validateConfigBytes(newConfigBytes); err != nil {
		return ChangeResult{}, fmt.Errorf("%w: updated config rejected: %v", ErrInvalidConfig, err)
	}

	if err := lock.Set(mat.entry); err != nil {
		return ChangeResult{}, fmt.Errorf("plugin pkgmgr: update lockfile entry: %w", err)
	}
	lockBytes, err := trust.MarshalLockfile(lock)
	if err != nil {
		return ChangeResult{}, fmt.Errorf("plugin pkgmgr: marshal lockfile: %w", err)
	}
	newState := cloneState(state)
	newState.setRecord(newRecord)
	stateBytes, err := MarshalState(newState)
	if err != nil {
		return ChangeResult{}, err
	}

	t, err := newTxn(m.stateDir(), operation, name)
	if err != nil {
		return ChangeResult{}, err
	}
	cleanupTxn := true
	defer func() {
		if cleanupTxn {
			t.cleanupStage()
		}
	}()
	if prevActive != nil {
		if err := t.write(backupAbsPath(m.stateDir(), snap.ArtifactBackup), snapArtifactData, 0o600); err != nil {
			return ChangeResult{}, err
		}
		if err := t.write(backupAbsPath(m.stateDir(), snap.ManifestBackup), snapManifestData, 0o600); err != nil {
			return ChangeResult{}, err
		}
	}
	for _, rel := range append(prunedRel, oldTombstoneBackups...) {
		if err := t.remove(backupAbsPath(m.stateDir(), rel)); err != nil {
			return ChangeResult{}, err
		}
	}
	if err := t.write(managedArtifactOS, mat.wasmBytes, 0o644); err != nil {
		return ChangeResult{}, err
	}
	if err := t.write(managedManifestOS, mat.manifestBytes, 0o644); err != nil {
		return ChangeResult{}, err
	}
	lockMode := lockFileMode(lockPath)
	if err := t.write(lockPath, lockBytes, lockMode); err != nil {
		return ChangeResult{}, err
	}
	if err := t.write(m.configPath, newConfigBytes, 0); err != nil {
		return ChangeResult{}, err
	}
	if err := t.write(statePath(m.stateDir()), stateBytes, 0o600); err != nil {
		return ChangeResult{}, err
	}
	if err := t.commit(ctx, m.txnHook); err != nil {
		if errors.Is(err, errCrashSimulated) {
			cleanupTxn = false
		}
		return ChangeResult{}, err
	}
	cleanupTxn = false

	fromVersion := ""
	outStatus := "installed"
	if prevData != nil {
		fromVersion = prevData.Version
		outStatus = "updated"
	}
	return ChangeResult{
		Operation:      operation,
		Plugin:         name,
		Status:         outStatus,
		Changed:        true,
		FromVersion:    fromVersion,
		Version:        mat.manifest.Version,
		Source:         trust.SourceWASM,
		Registry:       cand.source.Name,
		ArtifactPath:   managedArtifactDisplay,
		ManifestPath:   managedManifestDisplay,
		ManifestSHA256: mat.entry.ManifestSHA256,
		ArtifactSHA256: mat.entry.ArtifactSHA256,
		KeyID:          mat.entry.KeyID,
		Constraint:     constraint,
	}, nil
}

func lockFileMode(path string) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return 0o644
}
