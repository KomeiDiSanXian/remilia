package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// PluginScopeInspection 是 node/cluster 插件作用域状态存储的只读诊断结果（#677）。
//
// 不包含记录值或密钥材料；只报告位置、记录/命名空间计数、信封 key 分布、
// 非法命名空间与遗留（leftover）工件。Doctor 与 storage inspect 复用同一结果。
type PluginScopeInspection struct {
	Backend                 string   `json:"backend"`
	Location                string   `json:"location,omitempty"`
	Present                 bool     `json:"present"`
	Records                 int      `json:"records"`
	Namespaces              []string `json:"namespaces,omitempty"`
	Encrypted               bool     `json:"encrypted"`
	ActiveKeyID             string   `json:"active_key_id,omitempty"`
	KeyIDs                  []string `json:"key_ids,omitempty"`
	ActiveKeyRecords        int      `json:"active_key_records"`
	OldKeyRecords           int      `json:"old_key_records"`
	UnknownKeyRecords       int      `json:"unknown_key_records"`
	PlaintextRecords        int      `json:"plaintext_records"`
	IncompatibleRecords     int      `json:"incompatible_records"`
	InvalidNamespaceRecords int      `json:"invalid_namespace_records"`
	Leftover                bool     `json:"leftover"`
	LeftoverPaths           []string `json:"leftover_paths,omitempty"`
	Error                   string   `json:"error,omitempty"`
}

// HasFindings 报告检查结果是否包含需要运维关注的项。
func (r PluginScopeInspection) HasFindings() bool {
	return r.Error != "" || r.OldKeyRecords > 0 || r.UnknownKeyRecords > 0 ||
		r.PlaintextRecords > 0 || r.IncompatibleRecords > 0 ||
		r.InvalidNamespaceRecords > 0 || r.Leftover
}

func pluginScopePathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// PluginScopeArtifactsPresent 以只读方式检查当前配置的 file/sqlite 插件作用域
// 工件（含另一后端的遗留工件）是否存在；Redis 返回 true（需实际连接探测）。
func PluginScopeArtifactsPresent(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	backend := normalizePluginScopeBackend(cfg, PluginScopeStoreSpec{})
	switch backend {
	case "file", "sqlite":
		root := strings.TrimSpace(cfg.State.Dir)
		if root == "" {
			return false
		}
		return pluginScopePathExists(filepath.Join(root, PluginScopeFileDirName)) ||
			pluginScopePathExists(filepath.Join(root, PluginScopeSQLiteFileName))
	case "redis":
		return true
	default:
		return false
	}
}

// ValidPluginScopeNamespace 报告 namespace 是否属于 node/cluster 插件作用域保留前缀。
func ValidPluginScopeNamespace(namespace string) bool {
	ns := strings.TrimSpace(namespace)
	if ns == ClusterScopePrefix || strings.HasPrefix(ns, ClusterScopePrefix+"/") {
		return true
	}
	if !strings.HasPrefix(ns, NodeScopePrefix) {
		return false
	}
	rest := strings.TrimPrefix(ns, NodeScopePrefix)
	id, after, ok := strings.Cut(rest, "/")
	if !ok || id == "" || strings.Contains(id, "..") {
		return false
	}
	_ = after
	return true
}

// InspectPluginScopeState 只读检查 node/cluster 插件作用域状态存储（#677）。
func InspectPluginScopeState(ctx context.Context, cfg *Config, spec PluginScopeStoreSpec) PluginScopeInspection {
	report := PluginScopeInspection{Backend: normalizePluginScopeBackend(cfg, spec), Encrypted: cfg != nil && cfg.EncryptsState()}
	if cfg == nil {
		report.Error = "config is nil"
		return report
	}
	if ctx == nil {
		ctx = context.Background()
	}
	switch report.Backend {
	case "memory":
		return report
	case "file", "sqlite":
		root := PluginScopeRootDir(cfg, spec)
		currentPath := PluginScopeArtifactPath(cfg, spec)
		report.Location = currentPath
		var siblingBackend, siblingPath string
		if strings.TrimSpace(spec.Path) == "" && root != "" {
			if report.Backend == "file" {
				siblingBackend = "sqlite"
				siblingPath = filepath.Join(root, PluginScopeSQLiteFileName)
			} else {
				siblingBackend = "file"
				siblingPath = filepath.Join(root, PluginScopeFileDirName)
			}
			if pluginScopePathExists(siblingPath) {
				report.Leftover = true
				report.LeftoverPaths = append(report.LeftoverPaths, siblingPath)
			}
		}
		currentExists := pluginScopePathExists(currentPath)
		siblingExists := siblingPath != "" && pluginScopePathExists(siblingPath)
		switch {
		case currentExists:
			report.Present = true
			inspectPluginScopeArtifact(ctx, cfg, spec, report.Backend, currentPath, &report)
		case siblingExists:
			// 当前后端还没有工件，但另一后端的插件作用域存储仍在：检查该遗留工件。
			inspectPluginScopeArtifact(ctx, cfg, spec, siblingBackend, siblingPath, &report)
		}
		sort.Strings(report.LeftoverPaths)
		return report
	case "redis":
		prefix := PluginScopeRedisPrefixOrDefault(spec)
		addr := pluginScopeRedisAddr(cfg, spec)
		if addr == "" {
			addr = "127.0.0.1:6379"
		}
		report.Location = fmt.Sprintf("%s (prefix %s)", addr, prefix)
		inspectPluginScopeRedis(ctx, cfg, spec, &report)
		return report
	default:
		report.Error = fmt.Sprintf("unsupported state backend %q", report.Backend)
		return report
	}
}

func inspectPluginScopeArtifact(ctx context.Context, cfg *Config, baseSpec PluginScopeStoreSpec, backend, path string, report *PluginScopeInspection) {
	if backend == "file" {
		// 确保目录存在；调用方已检查路径存在。
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			report.Error = fmt.Sprintf("plugin scope file store path %s is not a directory", path)
			return
		}
	}
	spec := baseSpec
	spec.Backend = backend
	spec.Path = path
	spec.RootDir = ""
	raw, closeFn, err := OpenPluginScopeRawStore(ctx, cfg, spec)
	if err != nil {
		report.Error = err.Error()
		return
	}
	defer func() { _ = closeFn() }()
	inspectPluginScopeStore(ctx, cfg, raw, report)
}

func inspectPluginScopeRedis(ctx context.Context, cfg *Config, spec PluginScopeStoreSpec, report *PluginScopeInspection) {
	raw, closeFn, err := OpenPluginScopeRawStore(ctx, cfg, spec)
	if err != nil {
		report.Error = err.Error()
		return
	}
	defer func() { _ = closeFn() }()
	inspectPluginScopeStore(ctx, cfg, raw, report)
}

func inspectPluginScopeStore(ctx context.Context, cfg *Config, raw state.Store, report *PluginScopeInspection) {
	exp, ok := raw.(state.Exporter)
	if !ok {
		report.Error = fmt.Sprintf("%T does not implement state.Exporter", raw)
		return
	}
	namespaces, err := exp.ListNamespaces(ctx)
	if err != nil {
		report.Error = err.Error()
		return
	}
	sort.Strings(namespaces)
	var entries []state.Entry
	for _, ns := range namespaces {
		items, exportErr := exp.ExportNamespace(ctx, ns)
		if exportErr != nil {
			report.Error = exportErr.Error()
			return
		}
		entries = append(entries, items...)
	}
	if len(namespaces) > 0 {
		report.Present = true
	}
	report.Namespaces = append([]string(nil), namespaces...)
	report.Records = len(entries)
	for _, entry := range entries {
		if !ValidPluginScopeNamespace(entry.Namespace) {
			report.InvalidNamespaceRecords++
		}
	}
	if !cfg.EncryptsState() {
		return
	}
	ring, err := cfg.EncryptionKeyring()
	if err != nil {
		report.Error = err.Error()
		return
	}
	if ring == nil {
		return
	}
	report.ActiveKeyID = ring.ActiveKeyID()
	report.KeyIDs = ring.KeyIDs()
	for _, entry := range entries {
		rawValue := entry.Value
		switch {
		case !envelope.IsSealed(rawValue):
			report.PlaintextRecords++
		default:
			keyID, idErr := envelope.HeaderKeyID(rawValue)
			if idErr != nil {
				report.IncompatibleRecords++
				continue
			}
			if keyID == report.ActiveKeyID {
				if _, openErr := ring.Open(PluginScopeEncryptionScope, rawValue); openErr != nil {
					report.IncompatibleRecords++
					continue
				}
				report.ActiveKeyRecords++
				continue
			}
			report.OldKeyRecords++
			if !ring.HasKey(keyID) {
				report.UnknownKeyRecords++
			}
			if _, openErr := ring.Open(PluginScopeEncryptionScope, rawValue); openErr != nil && !errors.Is(openErr, envelope.ErrUnknownKey) {
				report.IncompatibleRecords++
			}
		}
	}
}
