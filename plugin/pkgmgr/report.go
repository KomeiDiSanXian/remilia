package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	core "github.com/KomeiDiSanXian/remilia/v2/plugin/core"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// ListEntry 是 remilia plugin list 的单行条目。
type ListEntry struct {
	Name            string   `json:"name"`
	Managed         bool     `json:"managed"`
	Version         string   `json:"version,omitempty"`
	ConfigVersion   string   `json:"config_version,omitempty"`
	LockfileVersion string   `json:"lockfile_version,omitempty"`
	Source          string   `json:"source,omitempty"`
	Path            string   `json:"path,omitempty"`
	ManifestPath    string   `json:"manifest_path,omitempty"`
	Registry        string   `json:"registry,omitempty"`
	Constraint      string   `json:"constraint,omitempty"`
	KeyID           string   `json:"key_id,omitempty"`
	ManifestSHA256  string   `json:"manifest_sha256,omitempty"`
	ArtifactSHA256  string   `json:"artifact_sha256,omitempty"`
	Status          string   `json:"status"`
	Issues          []string `json:"issues,omitempty"`
}

// ListReport 是 list 的稳定报告。
type ListReport struct {
	Plugins []ListEntry `json:"plugins"`
}

// OutdatedRequest 控制 outdated 的通道/来源解析。
type OutdatedRequest struct {
	Channel         string
	Source          string
	AllowPrerelease bool
}

// OutdatedEntry 描述已安装插件相对注册表最高匹配版本的差异。
type OutdatedEntry struct {
	Name             string   `json:"name"`
	InstalledVersion string   `json:"installed_version"`
	LockfileVersion  string   `json:"lockfile_version,omitempty"`
	Constraint       string   `json:"constraint,omitempty"`
	Channel          string   `json:"channel"`
	LatestVersion    string   `json:"latest_version,omitempty"`
	LatestSource     string   `json:"latest_source,omitempty"`
	Registry         string   `json:"registry,omitempty"`
	Status           string   `json:"status"`
	Drift            bool     `json:"drift,omitempty"`
	Issues           []string `json:"issues,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// OutdatedReport 是 outdated 的稳定报告。
type OutdatedReport struct {
	Plugins []OutdatedEntry `json:"plugins"`
}

// VerifyRequest 控制 verify 的目标插件。
type VerifyRequest struct {
	Name string
}

// VerifyEntry 是离线校验结果（也作为 SBOM 组件来源）。
type VerifyEntry struct {
	Name            string `json:"name"`
	Version         string `json:"version,omitempty"`
	Source          string `json:"source,omitempty"`
	Path            string `json:"path,omitempty"`
	ManifestPath    string `json:"manifest_path,omitempty"`
	Managed         bool   `json:"managed"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	Registry        string `json:"registry,omitempty"`
	Constraint      string `json:"constraint,omitempty"`
	KeyID           string `json:"key_id,omitempty"`
	Signature       string `json:"signature,omitempty"`
	ManifestSHA256  string `json:"manifest_sha256,omitempty"`
	ArtifactSHA256  string `json:"artifact_sha256,omitempty"`
	LockfileVersion string `json:"lockfile_version,omitempty"`
}

// VerifyReport 是 verify 的稳定报告。
type VerifyReport struct {
	OK      bool          `json:"ok"`
	Plugins []VerifyEntry `json:"plugins"`
}

// SBOMComponent 是 --sbom 输出的组件条目（schema=1）。
type SBOMComponent struct {
	Name           string `json:"name"`
	Version        string `json:"version,omitempty"`
	Type           string `json:"type"`
	Source         string `json:"source,omitempty"`
	Registry       string `json:"registry,omitempty"`
	Path           string `json:"path,omitempty"`
	KeyID          string `json:"key_id,omitempty"`
	Signature      string `json:"signature,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	Status         string `json:"status,omitempty"`
}

// SBOM 是稳定的 SPDX 风格精简清单（schema=1）。
type SBOM struct {
	Schema     int             `json:"schema"`
	Components []SBOMComponent `json:"components"`
}

// BuildSBOM 根据 verify 结果生成确定性 SBOM。
func BuildSBOM(entries []VerifyEntry) SBOM {
	out := SBOM{Schema: 1, Components: make([]SBOMComponent, 0, len(entries))}
	for _, entry := range entries {
		out.Components = append(out.Components, SBOMComponent{
			Name:           entry.Name,
			Version:        entry.Version,
			Type:           "wasm-plugin",
			Source:         entry.Source,
			Registry:       entry.Registry,
			Path:           entry.Path,
			KeyID:          entry.KeyID,
			Signature:      entry.Signature,
			ManifestSHA256: entry.ManifestSHA256,
			ArtifactSHA256: entry.ArtifactSHA256,
			Status:         entry.Status,
		})
	}
	return out
}

func readFileHash(path string) (string, int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
	}
	return trust.HashBytes(data), int64(len(data)), nil
}

func (m *Manager) loadLockOptional() (*trust.Lockfile, error) {
	path := strings.TrimSpace(m.trustCfg.Lockfile)
	if path == "" {
		return nil, nil
	}
	lock, err := trust.LoadLockfile(filepath.Clean(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return lock, nil
}

type configEntries struct {
	raw     []byte
	entries map[string]ExternalPlugin
}

func (m *Manager) readConfigEntries() (*configEntries, error) {
	raw, err := m.readConfigRaw()
	if err != nil {
		return nil, err
	}
	entries, err := parseExternalPlugins(raw)
	if err != nil {
		return nil, err
	}
	out := &configEntries{raw: raw, entries: make(map[string]ExternalPlugin, len(entries))}
	for _, ep := range entries {
		name := strings.TrimSpace(ep.Name)
		if _, dup := out.entries[name]; dup {
			return nil, fmt.Errorf("%w: duplicate external_plugins name %q", ErrInvalidConfig, name)
		}
		out.entries[name] = ep
	}
	return out, nil
}

// List 报告已安装/手工 external_plugins 与 lockfile/注册表元数据的漂移。
func (m *Manager) List(ctx context.Context) (ListReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var report ListReport
	err := m.withReadLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		cfg, err := m.readConfigEntries()
		if err != nil {
			return err
		}
		lock, err := m.loadLockOptional()
		if err != nil {
			return err
		}
		names := make(map[string]struct{})
		for _, rec := range state.Plugins {
			if !rec.Removed && rec.Data != nil {
				names[rec.Name] = struct{}{}
			}
		}
		for name := range cfg.entries {
			names[name] = struct{}{}
		}
		sorted := make([]string, 0, len(names))
		for name := range names {
			sorted = append(sorted, name)
		}
		slices.Sort(sorted)
		report.Plugins = make([]ListEntry, 0, len(sorted))
		for _, name := range sorted {
			entry := ListEntry{Name: name, Source: trust.SourceWASM}
			var lockEntry trust.Entry
			lockHas := false
			if lock != nil {
				lockEntry, lockHas = lock.Entry(name)
			}
			if lockHas {
				entry.LockfileVersion = lockEntry.Version
			}
			cfgEntry, cfgPresent := cfg.entries[name]
			if cfgPresent {
				n := cfgEntry.Normalize()
				entry.ConfigVersion = n.Version
				entry.Path = normalizePathForConfig(n.Path)
				if entry.Version == "" {
					entry.Version = n.Version
				}
			}
			rec, active := state.activeRecord(name)
			if active && rec.Data != nil {
				data := rec.Data
				entry.Managed = true
				entry.Version = data.Version
				entry.Source = data.Source
				if entry.Source == "" {
					entry.Source = trust.SourceWASM
				}
				entry.ManifestPath = data.ManifestPath
				entry.Registry = data.Registry
				entry.Constraint = data.Constraint
				entry.KeyID = data.KeyID
				entry.ManifestSHA256 = data.ManifestSHA256
				entry.ArtifactSHA256 = data.ArtifactSHA256
				if data.ArtifactPath != "" {
					entry.Path = data.ArtifactPath
				}
				if lockHas {
					entry.KeyID = lockEntry.KeyID
				}
				if err := m.checkManagedState(name, rec, cfgEntry, cfgPresent, lock); err != nil {
					entry.Status = "drift"
					entry.Issues = append(entry.Issues, m.redact(err.Error()))
				} else {
					entry.Status = "ok"
				}
				report.Plugins = append(report.Plugins, entry)
				continue
			}
			// 手工（非包管理器）external_plugins 条目：仍报告与 lockfile 的漂移。
			entry.Status = "unmanaged"
			if !cfgPresent {
				continue
			}
			var issues []string
			trustEnabled := m.trustCfg.Enabled()
			if lock == nil {
				if trustEnabled {
					issues = append(issues, "lockfile is not configured or missing")
				}
			} else if lockHas {
				n := cfgEntry.Normalize()
				if lockEntry.Version != n.Version {
					issues = append(issues, fmt.Sprintf("lockfile version %s differs from config version %s", lockEntry.Version, n.Version))
				}
				if lockEntry.Source != trust.SourceWASM {
					issues = append(issues, fmt.Sprintf("lockfile source %s differs from wasm", lockEntry.Source))
				}
				if manifestHash, hashErr := trust.HashManifest(RuntimeManifest(cfgEntry)); hashErr != nil {
					issues = append(issues, fmt.Sprintf("hash runtime manifest: %v", hashErr))
				} else if manifestHash != lockEntry.ManifestSHA256 {
					issues = append(issues, fmt.Sprintf("manifest hash %s differs from lockfile %s", manifestHash, lockEntry.ManifestSHA256))
				}
				entry.KeyID = lockEntry.KeyID
				entry.ManifestSHA256 = lockEntry.ManifestSHA256
				entry.ArtifactSHA256 = lockEntry.ArtifactSHA256
			} else if trustEnabled {
				issues = append(issues, "missing from lockfile")
			}
			artifactPath := filepath.FromSlash(entry.Path)
			if info, statErr := os.Stat(artifactPath); statErr != nil {
				issues = append(issues, fmt.Sprintf("artifact %s is missing/unreadable: %v", entry.Path, statErr))
			} else if info.IsDir() {
				issues = append(issues, fmt.Sprintf("artifact %s is a directory", entry.Path))
			} else if lockHas {
				if sum, _, err := readFileHash(artifactPath); err != nil {
					issues = append(issues, fmt.Sprintf("read artifact %s: %v", entry.Path, err))
				} else if sum != lockEntry.ArtifactSHA256 {
					issues = append(issues, fmt.Sprintf("artifact hash %s differs from lockfile %s", sum, lockEntry.ArtifactSHA256))
				}
			}
			if len(issues) > 0 {
				entry.Status = "drift"
				entry.Issues = issues
			}
			report.Plugins = append(report.Plugins, entry)
		}
		return nil
	})
	return report, err
}

// Outdated 解析每个已安装插件在通道/约束下的最新候选版本。
func (m *Manager) Outdated(ctx context.Context, req OutdatedRequest) (OutdatedReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	if channel == "" {
		channel = m.cfg.Channel
	}
	if !ValidChannel(channel) {
		return OutdatedReport{}, fmt.Errorf("%w: channel must be stable|rc|beta, got %q", ErrInvalidConfig, req.Channel)
	}
	report := OutdatedReport{Plugins: make([]OutdatedEntry, 0)}
	var errs []error
	err := m.withReadLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		cfg, err := m.readConfigEntries()
		if err != nil {
			return err
		}
		lock, err := m.loadLockOptional()
		if err != nil {
			return err
		}
		var records []Record
		for _, rec := range state.Plugins {
			if !rec.Removed && rec.Data != nil {
				records = append(records, rec)
			}
		}
		slices.SortFunc(records, func(a, b Record) int { return strings.Compare(a.Name, b.Name) })
		report.Plugins = make([]OutdatedEntry, 0, len(records))
		for i := range records {
			rec := &records[i]
			data := rec.Data
			entry := OutdatedEntry{
				Name:             rec.Name,
				InstalledVersion: data.Version,
				Constraint:       data.Constraint,
				Channel:          channel,
				Registry:         data.Registry,
			}
			if lock != nil {
				if lockEntry, ok := lock.Entry(rec.Name); ok {
					entry.LockfileVersion = lockEntry.Version
				}
			}
			cfgEntry, cfgPresent := cfg.entries[rec.Name]
			if driftErr := m.checkManagedState(rec.Name, rec, cfgEntry, cfgPresent, lock); driftErr != nil {
				entry.Drift = true
				entry.Issues = append(entry.Issues, m.redact(driftErr.Error()))
			}
			opts := ResolveOptions{
				Constraint:      data.Constraint,
				Channel:         channel,
				Source:          req.Source,
				AllowPrerelease: req.AllowPrerelease,
			}
			cand, resolveErr := m.resolveCandidate(ctx, rec.Name, opts)
			if resolveErr != nil {
				msg := m.redact(resolveErr.Error())
				entry.Status = "error"
				entry.Error = msg
				errs = append(errs, fmt.Errorf("plugin %q: %s", rec.Name, msg))
				report.Plugins = append(report.Plugins, entry)
				continue
			}
			entry.LatestVersion = cand.pv.entry.Version
			entry.LatestSource = cand.source.Name
			installed, parseErr := core.ParseVersion(data.Version)
			if parseErr != nil {
				msg := fmt.Sprintf("installed version %q is not semver: %v", data.Version, parseErr)
				entry.Status = "error"
				entry.Error = msg
				errs = append(errs, fmt.Errorf("plugin %q: %s", rec.Name, msg))
				report.Plugins = append(report.Plugins, entry)
				continue
			}
			cmp := cand.pv.version.Compare(installed)
			switch {
			case cmp > 0:
				entry.Status = "outdated"
			case cmp == 0:
				entry.Status = "up-to-date"
			default:
				entry.Status = "ahead"
			}
			report.Plugins = append(report.Plugins, entry)
		}
		return nil
	})
	if err == nil && len(errs) > 0 {
		err = errors.Join(errs...)
	}
	return report, err
}

// VerifyEntryChecked 计算单个插件的离线校验结果（不含审计写入）。
func (m *Manager) verifyOne(name string, rec *Record, cfg *configEntries, cfgPresent bool, policy *trust.Policy, policyErr error) (VerifyEntry, error) {
	entry := VerifyEntry{Name: name, Source: trust.SourceWASM}
	var cfgEntry ExternalPlugin
	if cfgPresent {
		cfgEntry = cfg.entries[name]
		runtimeManifest := RuntimeManifest(cfgEntry)
		entry.Version = runtimeManifest.Version
		entry.Path = normalizePathForConfig(cfgEntry.Path)
		entry.ManifestSHA256 = ""
	}
	if rec == nil || rec.Removed || rec.Data == nil {
		entry.Managed = false
	} else {
		entry.Managed = true
		data := rec.Data
		entry.Version = data.Version
		entry.Path = data.ArtifactPath
		entry.ManifestPath = data.ManifestPath
		entry.Registry = data.Registry
		entry.Constraint = data.Constraint
		entry.KeyID = data.KeyID
		entry.Signature = data.Signature
		entry.ManifestSHA256 = data.ManifestSHA256
		entry.ArtifactSHA256 = data.ArtifactSHA256
	}
	if !cfgPresent && entry.Managed {
		err := fmt.Errorf("plugin %q: installed but missing from external_plugins (config drift)", name)
		entry.Status = "fail"
		entry.Error = m.redact(err.Error())
		return entry, err
	}
	if !cfgPresent && !entry.Managed {
		err := fmt.Errorf("plugin %q: not found in external_plugins or installed state", name)
		entry.Status = "fail"
		entry.Error = m.redact(err.Error())
		return entry, err
	}
	artifactPath := filepath.FromSlash(entry.Path)
	artifact, err := os.ReadFile(artifactPath)
	if err != nil {
		verifyErr := fmt.Errorf("plugin %q: artifact %s is missing or unreadable: %v", name, entry.Path, err)
		entry.Status = "fail"
		entry.Error = m.redact(verifyErr.Error())
		return entry, verifyErr
	}
	runtimeManifest := RuntimeManifest(cfgEntry)
	if policyErr != nil {
		verifyErr := fmt.Errorf("plugin %q: %v", name, policyErr)
		entry.Status = "fail"
		entry.Error = m.redact(verifyErr.Error())
		return entry, verifyErr
	}
	if policy == nil {
		verifyErr := fmt.Errorf("plugin %q: %w", name, trust.ErrNoPolicy)
		entry.Status = "fail"
		entry.Error = m.redact(verifyErr.Error())
		return entry, verifyErr
	}
	lockEntry, lockOK := policy.Lockfile.Entry(name)
	if !lockOK {
		verifyErr := fmt.Errorf("plugin %q: missing from lockfile", name)
		entry.Status = "fail"
		entry.Error = m.redact(verifyErr.Error())
		return entry, verifyErr
	}
	entry.KeyID = lockEntry.KeyID
	entry.Signature = lockEntry.Signature
	entry.ManifestSHA256 = lockEntry.ManifestSHA256
	entry.ArtifactSHA256 = lockEntry.ArtifactSHA256
	entry.LockfileVersion = lockEntry.Version
	if err := policy.VerifyDescriptor(trust.Descriptor{
		Name: runtimeManifest.Name, Version: runtimeManifest.Version, Source: string(runtimeManifest.Source),
	}, runtimeManifest, artifact); err != nil {
		verifyErr := fmt.Errorf("plugin %q: %w", name, err)
		entry.Status = "fail"
		entry.Error = m.redact(verifyErr.Error())
		return entry, verifyErr
	}
	if entry.Managed && rec != nil && rec.Data != nil {
		data := rec.Data
		if err := m.checkManagedState(name, rec, cfgEntry, cfgPresent, policy.Lockfile); err != nil {
			verifyErr := fmt.Errorf("plugin %q: installed metadata drift: %v", name, err)
			entry.Status = "fail"
			entry.Error = m.redact(verifyErr.Error())
			return entry, verifyErr
		}
		// 存储的 manifest 副本必须与 lockfile 签名哈希一致。
		manifestData, readErr := os.ReadFile(filepath.FromSlash(data.ManifestPath))
		if readErr != nil {
			verifyErr := fmt.Errorf("plugin %q: installed manifest %s is missing or unreadable: %v", name, data.ManifestPath, readErr)
			entry.Status = "fail"
			entry.Error = m.redact(verifyErr.Error())
			return entry, verifyErr
		}
		var stored core.Manifest
		if err := jsonx.Unmarshal(manifestData, &stored); err != nil {
			verifyErr := fmt.Errorf("plugin %q: decode installed manifest %s: %v", name, data.ManifestPath, err)
			entry.Status = "fail"
			entry.Error = m.redact(verifyErr.Error())
			return entry, verifyErr
		}
		storedHash, hashErr := trust.HashManifest(stored)
		if hashErr != nil || storedHash != lockEntry.ManifestSHA256 {
			verifyErr := fmt.Errorf("plugin %q: installed manifest hash %s differs from lockfile %s", name, storedHash, lockEntry.ManifestSHA256)
			entry.Status = "fail"
			entry.Error = m.redact(verifyErr.Error())
			return entry, verifyErr
		}
	}
	entry.Status = "ok"
	return entry, nil
}

// Verify 离线校验 external_plugins/已安装插件与 lockfile、信任策略的一致性。
func (m *Manager) Verify(ctx context.Context, req VerifyRequest) (VerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nameFilter := strings.TrimSpace(req.Name)
	if nameFilter != "" {
		if err := validatePluginName(nameFilter); err != nil {
			return VerifyReport{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	report := VerifyReport{Plugins: make([]VerifyEntry, 0)}
	var entryErrs []error
	var fatal error
	err := m.withMutationLock(ctx, func() error {
		state, err := LoadState(m.stateDir())
		if err != nil {
			return err
		}
		cfg, err := m.readConfigEntries()
		if err != nil {
			return err
		}
		policy, policyErr := m.trustCfg.Policy()
		namesSet := make(map[string]struct{})
		for _, rec := range state.Plugins {
			if !rec.Removed && rec.Data != nil {
				namesSet[rec.Name] = struct{}{}
			}
		}
		for name := range cfg.entries {
			namesSet[name] = struct{}{}
		}
		if nameFilter != "" {
			if _, stateOK := state.activeRecord(nameFilter); !stateOK {
				if _, cfgOK := cfg.entries[nameFilter]; !cfgOK {
					return fmt.Errorf("%w: %s", ErrNotInstalled, nameFilter)
				}
			}
			namesSet = map[string]struct{}{nameFilter: {}}
		}
		names := make([]string, 0, len(namesSet))
		for name := range namesSet {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			rec, _ := state.activeRecord(name)
			_, cfgPresent := cfg.entries[name]
			entry, verifyErr := m.verifyOne(name, rec, cfg, cfgPresent, policy, policyErr)
			report.Plugins = append(report.Plugins, entry)
			if verifyErr != nil {
				entryErrs = append(entryErrs, verifyErr)
			}
		}
		report.OK = len(entryErrs) == 0
		return nil
	})
	if err != nil {
		fatal = err
		report.OK = false
		return report, fatal
	}
	var auditErrs []error
	for _, entry := range report.Plugins {
		result := "ok"
		if entry.Status != "ok" {
			result = "error"
		}
		if auditErr := m.appendAudit(AuditRecord{
			Operation: "verify", Plugin: entry.Name, Version: entry.Version, Source: entry.Source,
			Registry: entry.Registry, KeyID: entry.KeyID, Result: result, Error: entry.Error,
			ArtifactSHA256: entry.ArtifactSHA256, ManifestSHA256: entry.ManifestSHA256,
		}); auditErr != nil {
			auditErrs = append(auditErrs, auditErr)
		}
	}
	if len(entryErrs) > 0 {
		joined := errors.Join(entryErrs...)
		return report, fmt.Errorf("plugin pkgmgr: verification failed: %w", m.redactError(joined))
	}
	if len(auditErrs) > 0 {
		return report, errors.Join(auditErrs...)
	}
	return report, nil
}

// InspectionEntry 是 --check/doctor 使用的只读健康条目。
type InspectionEntry struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
	Path    string `json:"path,omitempty"`
	Managed bool   `json:"managed"`
	Status  string `json:"status"` // ok | fail | manual
	Message string `json:"message,omitempty"`
}

// Inspection 是只读安装健康报告。
type Inspection struct {
	Plugins            []InspectionEntry `json:"plugins"`
	PendingTransaction bool              `json:"pending_transaction,omitempty"`
	PendingOperation   string            `json:"pending_operation,omitempty"`
	PendingPlugin      string            `json:"pending_plugin,omitempty"`
	StateError         string            `json:"state_error,omitempty"`
}

// OK 报告是否没有失败项或挂起事务。
func (i Inspection) OK() bool {
	if i.PendingTransaction || i.StateError != "" {
		return false
	}
	for _, entry := range i.Plugins {
		if entry.Status == "fail" {
			return false
		}
	}
	return true
}

// Errors 返回可操作的失败信息列表。
func (i Inspection) Errors() []string {
	var out []string
	if i.StateError != "" {
		out = append(out, i.StateError)
	}
	if i.PendingTransaction {
		msg := fmt.Sprintf("pending plugin transaction (operation=%s plugin=%s); run remilia plugin recover",
			i.PendingOperation, i.PendingPlugin)
		out = append(out, msg)
	}
	for _, entry := range i.Plugins {
		if entry.Status == "fail" {
			msg := entry.Message
			if msg == "" {
				msg = "plugin installation is unhealthy"
			}
			out = append(out, fmt.Sprintf("plugin %q: %s", entry.Name, msg))
		}
	}
	return out
}

// Inspect 只读检查已安装/手工插件健康与挂起事务；不执行 guest 代码、不写状态、
// 不获取网络。供 remilia --check 与 doctor 使用。
func (m *Manager) Inspect(_ context.Context) Inspection {
	result := Inspection{Plugins: make([]InspectionEntry, 0)}
	if m == nil {
		result.StateError = "plugin manager is not configured"
		return result
	}
	// 不阻塞；并发 install 正在提交时读取 journal 或 state 可能看到暂时不一致。
	if m.stateDirExists() {
		if _, err := os.Stat(journalPath(m.stateDir())); err == nil {
			result.PendingTransaction = true
			if j, loadErr := loadJournal(m.stateDir()); loadErr == nil {
				result.PendingOperation = j.Operation
				result.PendingPlugin = j.Plugin
			} else {
				result.StateError = m.redact("pending transaction journal is invalid: " + loadErr.Error())
			}
		}
	}
	state := &State{Schema: StateSchema, Plugins: make([]Record, 0)}
	if m.stateDirExists() {
		loaded, err := LoadState(m.stateDir())
		if err != nil {
			result.StateError = m.redact(err.Error())
		} else {
			state = loaded
		}
	}
	cfg, configErr := m.readConfigEntries()
	if configErr != nil && result.StateError == "" {
		result.StateError = m.redact(configErr.Error())
	}
	lock, lockErr := m.loadLockOptional()
	if lockErr != nil && result.StateError == "" {
		result.StateError = m.redact(lockErr.Error())
	}
	namesSet := make(map[string]struct{})
	for _, rec := range state.Plugins {
		if !rec.Removed && rec.Data != nil {
			namesSet[rec.Name] = struct{}{}
		}
	}
	if cfg != nil {
		for name := range cfg.entries {
			namesSet[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(namesSet))
	for name := range namesSet {
		names = append(names, name)
	}
	slices.Sort(names)
	var policy *trust.Policy
	var policyErr error
	if m.trustCfg.Enabled() {
		policy, policyErr = m.trustCfg.Policy()
	}
	for _, name := range names {
		rec, active := state.activeRecord(name)
		cfgEntry, cfgPresent := ExternalPlugin{}, false
		if cfg != nil {
			cfgEntry, cfgPresent = cfg.entries[name]
		}
		entry := InspectionEntry{Name: name, Source: trust.SourceWASM, Managed: active}
		if active && rec != nil && rec.Data != nil {
			entry.Version = rec.Data.Version
			entry.Path = rec.Data.ArtifactPath
			if !cfgPresent {
				entry.Status = "fail"
				entry.Message = "installed but missing from external_plugins (run remilia plugin verify)"
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			if err := m.checkManagedState(name, rec, cfgEntry, true, lock); err != nil {
				entry.Status = "fail"
				entry.Message = m.redact(err.Error())
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			if policyErr != nil {
				entry.Status = "fail"
				entry.Message = m.redact(policyErr.Error())
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			if policy != nil {
				artifact, err := os.ReadFile(filepath.FromSlash(cfgEntry.Normalize().Path))
				if err != nil {
					entry.Status = "fail"
					entry.Message = m.redact(fmt.Sprintf("artifact is missing or unreadable: %v", err))
					result.Plugins = append(result.Plugins, entry)
					continue
				}
				runtimeManifest := RuntimeManifest(cfgEntry)
				if err := policy.VerifyDescriptor(trust.Descriptor{
					Name: runtimeManifest.Name, Version: runtimeManifest.Version, Source: string(runtimeManifest.Source),
				}, runtimeManifest, artifact); err != nil {
					entry.Status = "fail"
					entry.Message = m.redact(err.Error())
					result.Plugins = append(result.Plugins, entry)
					continue
				}
			}
			entry.Status = "ok"
			entry.Message = "installed artifact, manifest, lockfile and signature verified"
			result.Plugins = append(result.Plugins, entry)
			continue
		}
		if !cfgPresent {
			continue
		}
		normalized := cfgEntry.Normalize()
		entry.Version = normalized.Version
		entry.Path = normalizePathForConfig(normalized.Path)
		artifactPath := filepath.FromSlash(entry.Path)
		info, err := os.Stat(artifactPath)
		if err != nil || info.IsDir() {
			entry.Status = "fail"
			if err != nil {
				entry.Message = m.redact(fmt.Sprintf("artifact %s is missing or unreadable: %v", entry.Path, err))
			} else {
				entry.Message = fmt.Sprintf("artifact %s is a directory", entry.Path)
			}
			result.Plugins = append(result.Plugins, entry)
			continue
		}
		if m.trustCfg.Enabled() {
			if policyErr != nil {
				entry.Status = "fail"
				entry.Message = m.redact(policyErr.Error())
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			if policy == nil {
				entry.Status = "fail"
				entry.Message = "plugin trust policy is not configured"
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			artifact, readErr := os.ReadFile(artifactPath)
			if readErr != nil {
				entry.Status = "fail"
				entry.Message = m.redact(fmt.Sprintf("artifact %s is unreadable: %v", entry.Path, readErr))
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			runtimeManifest := RuntimeManifest(cfgEntry)
			if err := policy.VerifyDescriptor(trust.Descriptor{
				Name: runtimeManifest.Name, Version: runtimeManifest.Version, Source: string(runtimeManifest.Source),
			}, runtimeManifest, artifact); err != nil {
				entry.Status = "fail"
				entry.Message = m.redact(err.Error())
				result.Plugins = append(result.Plugins, entry)
				continue
			}
			entry.Status = "ok"
			entry.Message = "manual external_plugins entry verified against lockfile/trust policy"
		} else {
			entry.Status = "manual"
			entry.Message = "manual external_plugins entry (no plugins.trust policy configured)"
		}
		result.Plugins = append(result.Plugins, entry)
	}
	return result
}
