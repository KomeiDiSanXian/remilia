package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// ManifestInfo 是从源码中静态提取的插件 manifest。
//
// pluginlint 不链接内置插件，只解析 plugin.Manifest 字面量；Name/Version
// 等字段允许引用同包字符串常量。无法静态求值的表达式会报错，避免漂移检查
// 静默跳过某个插件。
type ManifestInfo struct {
	Pos      token.Position
	Manifest plugin.Manifest
}

// LockIssue 是一条供应链检查结果。
type LockIssue struct {
	Pos     token.Position
	Plugin  string
	Message string
}

func (i LockIssue) String() string {
	if i.Pos.Filename != "" {
		return fmt.Sprintf("%s: %s: %s", i.Pos, i.Plugin, i.Message)
	}
	if i.Plugin != "" {
		return fmt.Sprintf("%s: %s", i.Plugin, i.Message)
	}
	return i.Message
}

type parsedGoFile struct {
	fset *token.FileSet
	path string
	file *ast.File
}

// ScanManifests 递归提取目录下的 plugin.Manifest 字面量。
func ScanManifests(dir string) ([]ManifestInfo, error) {
	groups := make(map[string][]parsedGoFile)
	var jsonManifests []ManifestInfo
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != dir && (name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() == "manifest.json" {
			// #425：外部 WASM 插件项目用 manifest.json 声明 plugin.Manifest，
			// pluginlint 同样将其纳入静态校验、lockfile 漂移与签名检查。
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return fmt.Errorf("%s: %w", path, readErr)
			}
			var probe map[string]any
			if unmarshalErr := jsonx.Unmarshal(data, &probe); unmarshalErr != nil {
				return fmt.Errorf("%s: parse manifest.json: %w", path, unmarshalErr)
			}
			if _, ok := probe["api_version"]; !ok {
				return nil
			}
			var manifest plugin.Manifest
			if unmarshalErr := jsonx.Unmarshal(data, &manifest); unmarshalErr != nil {
				return fmt.Errorf("%s: parse plugin manifest.json: %w", path, unmarshalErr)
			}
			if validateErr := manifest.Validate(); validateErr != nil {
				return fmt.Errorf("%s: plugin manifest.json: %w", path, validateErr)
			}
			jsonManifests = append(jsonManifests, ManifestInfo{
				Pos:      token.Position{Filename: path, Line: 1, Column: 1},
				Manifest: manifest,
			})
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		dirKey := filepath.Dir(path)
		groups[dirKey] = append(groups[dirKey], parsedGoFile{fset: fset, path: path, file: file})
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := append([]ManifestInfo(nil), jsonManifests...)
	for _, files := range groups {
		consts := collectStringConsts(files)
		for _, file := range files {
			found, err := scanFileManifests(file, consts)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Manifest.Name != out[j].Manifest.Name {
			return out[i].Manifest.Name < out[j].Manifest.Name
		}
		return out[i].Pos.String() < out[j].Pos.String()
	})
	return out, nil
}

func collectStringConsts(files []parsedGoFile) map[string]string {
	out := make(map[string]string)
	for _, file := range files {
		for _, decl := range file.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range value.Names {
					if i >= len(value.Values) {
						continue
					}
					if s, ok := evalString(value.Values[i], out); ok {
						out[name.Name] = s
					}
				}
			}
		}
	}
	return out
}

func scanFileManifests(file parsedGoFile, consts map[string]string) ([]ManifestInfo, error) {
	var out []ManifestInfo
	var scanErr error
	ast.Inspect(file.file, func(node ast.Node) bool {
		if scanErr != nil {
			return false
		}
		lit, ok := node.(*ast.CompositeLit)
		if !ok || !isManifestType(lit.Type) {
			return true
		}
		m, err := evalManifest(lit, consts)
		pos := file.fset.Position(lit.Pos())
		if err != nil {
			scanErr = fmt.Errorf("%s: pluginlint: cannot evaluate plugin.Manifest literal: %w", pos, err)
			return false
		}
		out = append(out, ManifestInfo{Pos: pos, Manifest: m})
		return true
	})
	if scanErr != nil {
		return nil, scanErr
	}
	return out, nil
}

func isManifestType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && pkg.Name == "plugin" && t.Sel.Name == "Manifest"
	case *ast.Ident:
		return t.Name == "Manifest"
	default:
		return false
	}
}

func evalManifest(lit *ast.CompositeLit, consts map[string]string) (plugin.Manifest, error) {
	var m plugin.Manifest
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return m, errors.New("manifest literal must use keyed fields")
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return m, errors.New("manifest field name must be an identifier")
		}
		switch key.Name {
		case "APIVersion":
			value, err := evalRequiredString(key.Name, kv.Value, consts)
			m.APIVersion = value
			if err != nil {
				return m, err
			}
		case "Name":
			value, err := evalRequiredString(key.Name, kv.Value, consts)
			m.Name = value
			if err != nil {
				return m, err
			}
		case "Version":
			value, err := evalRequiredString(key.Name, kv.Value, consts)
			m.Version = value
			if err != nil {
				return m, err
			}
		case "Description":
			value, err := evalRequiredString(key.Name, kv.Value, consts)
			m.Description = value
			if err != nil {
				return m, err
			}
		case "Scope":
			value, err := evalEnum(key.Name, kv.Value, consts, map[string]string{
				"ScopeAccount": string(plugin.ScopeAccount),
				"ScopeNode":    string(plugin.ScopeNode),
				"ScopeCluster": string(plugin.ScopeCluster),
			})
			m.Scope = plugin.Scope(value)
			if err != nil {
				return m, err
			}
		case "Source":
			value, err := evalEnum(key.Name, kv.Value, consts, map[string]string{
				"SourceBuiltin": string(plugin.SourceBuiltin),
				"SourceNative":  string(plugin.SourceNative),
				"SourceWASM":    string(plugin.SourceWASM),
				"SourceProcess": string(plugin.SourceProcess),
			})
			m.Source = plugin.SourceKind(value)
			if err != nil {
				return m, err
			}
		case "Isolation":
			value, err := evalEnum(key.Name, kv.Value, consts, map[string]string{
				"IsolationInProc":  string(plugin.IsolationInProc),
				"IsolationSandbox": string(plugin.IsolationSandbox),
				"IsolationProcess": string(plugin.IsolationProcess),
			})
			m.Isolation = plugin.Isolation(value)
			if err != nil {
				return m, err
			}
		case "Deps":
			value, err := evalStringSlice(key.Name, kv.Value, consts)
			m.Deps = value
			if err != nil {
				return m, err
			}
		case "OptionalDeps":
			value, err := evalStringSlice(key.Name, kv.Value, consts)
			m.OptionalDeps = value
			if err != nil {
				return m, err
			}
		case "Capabilities":
			value, err := evalCapabilitySlice(key.Name, kv.Value, consts)
			m.Capabilities = value
			if err != nil {
				return m, err
			}
		case "StateNamespaces":
			value, err := evalStringSlice(key.Name, kv.Value, consts)
			m.StateNamespaces = value
			if err != nil {
				return m, err
			}
		case "RebuildableStateNamespaces":
			value, err := evalStringSlice(key.Name, kv.Value, consts)
			m.RebuildableStateNamespaces = value
			if err != nil {
				return m, err
			}
		case "StateSchemaVersion":
			if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.INT {
				value, err := strconv.Atoi(lit.Value)
				if err != nil {
					return m, fmt.Errorf("field %s must be an integer literal", key.Name)
				}
				m.StateSchemaVersion = value
				continue
			}
			return m, fmt.Errorf("field %s must be an integer literal", key.Name)
		default:
			return m, fmt.Errorf("unknown field %q (update tools/pluginlint when the manifest schema changes)", key.Name)
		}
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	return m, nil
}

func evalRequiredString(field string, expr ast.Expr, consts map[string]string) (string, error) {
	if value, ok := evalString(expr, consts); ok {
		return value, nil
	}
	return "", fmt.Errorf("field %s must be a string literal or a package-level string const", field)
}

func evalEnum(field string, expr ast.Expr, consts map[string]string, values map[string]string) (string, error) {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		if pkg, ok := e.X.(*ast.Ident); ok && pkg.Name == "plugin" {
			if value, ok := values[e.Sel.Name]; ok {
				return value, nil
			}
			return "", fmt.Errorf("field %s uses unknown plugin.%s", field, e.Sel.Name)
		}
	case *ast.Ident:
		if value, ok := consts[e.Name]; ok {
			return value, nil
		}
	case *ast.BasicLit:
		if value, ok := evalString(e, consts); ok {
			return value, nil
		}
	}
	return "", fmt.Errorf("field %s must be a plugin.%s constant or a string literal", field, field)
}

// evalCapabilitySlice 解析 []plugin.Capability 字面量（#424）。
//
// 元素只能是 plugin.Capability* 常量或字符串字面量；未知能力名由
// Manifest.Validate 继续拒绝。
func evalCapabilitySlice(field string, expr ast.Expr, consts map[string]string) ([]plugin.Capability, error) {
	if ident, ok := expr.(*ast.Ident); ok && ident.Name == "nil" {
		return nil, nil
	}
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil, fmt.Errorf("field %s must be a []plugin.Capability literal", field)
	}
	known := map[string]string{
		"CapabilityState":     string(plugin.CapabilityState),
		"CapabilityConfig":    string(plugin.CapabilityConfig),
		"CapabilityScheduler": string(plugin.CapabilityScheduler),
		"CapabilityAudit":     string(plugin.CapabilityAudit),
		"CapabilityHTTP":      string(plugin.CapabilityHTTP),
		"CapabilityMedia":     string(plugin.CapabilityMedia),
		"CapabilityI18N":      string(plugin.CapabilityI18N),
	}
	out := make([]plugin.Capability, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		if sel, ok := elt.(*ast.SelectorExpr); ok {
			pkg, _ := sel.X.(*ast.Ident)
			if pkg == nil || pkg.Name != "plugin" {
				return nil, fmt.Errorf("field %s element must be plugin.Capability* or a string literal", field)
			}
			value, ok := known[sel.Sel.Name]
			if !ok {
				return nil, fmt.Errorf("field %s uses unknown plugin.%s", field, sel.Sel.Name)
			}
			out = append(out, plugin.Capability(value))
			continue
		}
		if value, ok := evalString(elt, consts); ok {
			out = append(out, plugin.Capability(value))
			continue
		}
		return nil, fmt.Errorf("field %s element must be plugin.Capability* or a string literal", field)
	}
	return out, nil
}

func evalStringSlice(field string, expr ast.Expr, consts map[string]string) ([]string, error) {
	if ident, ok := expr.(*ast.Ident); ok && ident.Name == "nil" {
		return nil, nil
	}
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil, fmt.Errorf("field %s must be a []string literal", field)
	}
	out := make([]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		value, ok := evalString(elt, consts)
		if !ok {
			return nil, fmt.Errorf("field %s element must be a string literal or a package-level string const", field)
		}
		out = append(out, value)
	}
	return out, nil
}

func evalString(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return value, true
	case *ast.Ident:
		value, ok := consts[e.Name]
		return value, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, ok := evalString(e.X, consts)
		if !ok {
			return "", false
		}
		right, ok := evalString(e.Y, consts)
		if !ok {
			return "", false
		}
		return left + right, true
	default:
		return "", false
	}
}

// WriteLockfile 生成/更新 lockfile 中的 builtin/native 条目。
//
// 外部条目必须先用 cmd/plugin-sign 签名；这里只保留已有外部条目，不会凭空
// 生成未签名条目。builtin/native 条目不带签名，只固定版本与 manifest 哈希。
func WriteLockfile(path string, manifests []ManifestInfo) error {
	lock, err := trust.LoadLockfile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		lock = trust.NewLockfile()
	}
	existing := make(map[string]trust.Entry, len(lock.Entries))
	for _, entry := range lock.Entries {
		existing[entry.Name] = entry
	}
	out := trust.NewLockfile()
	// 保留外部条目（签名不能由 pluginlint 生成）。
	for _, entry := range lock.Entries {
		if !isBuiltinLike(entry.Source) {
			if err := out.Set(entry); err != nil {
				return err
			}
		}
	}
	for _, info := range manifests {
		m := info.Manifest
		if !isBuiltinLike(string(m.Source)) {
			if _, ok := existing[m.Name]; !ok {
				return fmt.Errorf("%s: external plugin %q must be signed first (cmd/plugin-sign sign)", info.Pos, m.Name)
			}
			continue
		}
		hash, err := trust.HashManifest(m)
		if err != nil {
			return err
		}
		if err := out.Set(trust.Entry{
			Name:           m.Name,
			Version:        m.Version,
			Source:         string(m.Source),
			ManifestSHA256: hash,
		}); err != nil {
			return err
		}
	}
	return trust.SaveLockfile(path, out)
}

// CheckLockfile 检查 lockfile 漂移、哈希不一致与外部插件签名。
//
// cfg 为 nil 时仍要求外部条目带签名，但无法验证签名本身；提供 cfg 后会按
// trusted keys/revoked 列表完整验签。
func CheckLockfile(path string, manifests []ManifestInfo, cfg *trust.Config) ([]LockIssue, error) {
	lock, err := trust.LoadLockfile(path)
	if err != nil {
		return nil, err
	}
	var trusted map[string]ed25519.PublicKey
	var revoked []string
	if cfg != nil {
		keys, err := cfg.TrustedKeys()
		if err != nil {
			return nil, err
		}
		trusted = keys
		revoked = make([]string, 0, len(cfg.Revoked))
		for _, id := range cfg.Revoked {
			revoked = append(revoked, strings.TrimSpace(id))
		}
	}

	var issues []LockIssue
	unsignedReported := make(map[string]bool)
	byName := make(map[string]ManifestInfo, len(manifests))
	for _, info := range manifests {
		m := info.Manifest
		if _, dup := byName[m.Name]; dup {
			issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name, Message: "duplicate manifest name"})
			continue
		}
		byName[m.Name] = info
		entry, ok := lock.Entry(m.Name)
		if !ok {
			if isBuiltinLike(string(m.Source)) {
				issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name, Message: "missing lockfile entry (run pluginlint -write-lock)"})
			} else {
				issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name, Message: "external plugin is missing a signed lockfile entry (run cmd/plugin-sign sign)"})
			}
			continue
		}
		if entry.Version != m.Version {
			issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name,
				Message: fmt.Sprintf("lockfile drift: manifest version %s, lockfile %s (re-run pluginlint -write-lock or re-sign)", m.Version, entry.Version)})
		}
		if entry.Source != string(m.Source) {
			issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name,
				Message: fmt.Sprintf("lockfile drift: manifest source %s, lockfile %s", m.Source, entry.Source)})
		}
		hash, err := trust.HashManifest(m)
		if err != nil {
			return nil, err
		}
		if entry.ManifestSHA256 != hash {
			issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name,
				Message: fmt.Sprintf("manifest hash mismatch: lockfile %s, actual %s (manifest changed; re-run pluginlint -write-lock or re-sign)", entry.ManifestSHA256, hash)})
		}
		if trust.IsExternalSource(string(m.Source)) && !entry.Signed() {
			issues = append(issues, LockIssue{Pos: info.Pos, Plugin: m.Name,
				Message: "unsigned external plugin; sign manifest and artifact with cmd/plugin-sign before loading"})
			unsignedReported[m.Name] = true
		}
	}
	for _, entry := range lock.Entries {
		if _, ok := byName[entry.Name]; !ok && isBuiltinLike(entry.Source) {
			issues = append(issues, LockIssue{Plugin: entry.Name,
				Message: "stale lockfile entry for a builtin/native plugin that is no longer in the scanned manifests"})
		}
		if trust.IsExternalSource(entry.Source) && !entry.Signed() && !unsignedReported[entry.Name] {
			issues = append(issues, LockIssue{Plugin: entry.Name,
				Message: "unsigned external plugin; sign manifest and artifact with cmd/plugin-sign before loading"})
		}
	}
	if cfg != nil {
		for _, entry := range lock.Entries {
			if !entry.Signed() {
				continue
			}
			if err := trust.VerifyEntrySignature(entry, trusted, revoked); err != nil {
				issues = append(issues, LockIssue{Plugin: entry.Name, Message: err.Error()})
			}
		}
	} else if hasSignedEntries(lock) {
		// 没有 trust-config 时无法完整验签；提示调用方补上，避免 CI 误报成功。
		issues = append(issues, LockIssue{Message: "lockfile has signed entries; pass -trust-config to verify signatures"})
	}
	sort.Slice(issues, func(i, j int) bool {
		if issues[i].Plugin != issues[j].Plugin {
			return issues[i].Plugin < issues[j].Plugin
		}
		return issues[i].Message < issues[j].Message
	})
	return issues, nil
}

func isBuiltinLike(source string) bool {
	return source == trust.SourceBuiltin || source == trust.SourceNative
}

func hasSignedEntries(lock *trust.Lockfile) bool {
	for _, entry := range lock.Entries {
		if entry.Signed() {
			return true
		}
	}
	return false
}

// LoadTrustConfig 读取 -trust-config 指定的文件。
//
// 既支持完整的 remilia 配置（取 plugins.trust），也支持只包含 keys/revoked/
// lockfile/require_signature 的独立 YAML。lockfileOverride 非空时覆盖文件中
// 的 lockfile（对应命令行 -lockfile），允许把“只有公钥/撤销列表的独立策略
// 文件”与显式 lockfile 路径组合使用。
func LoadTrustConfig(path, lockfileOverride string) (*trust.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read trust config %s: %w", path, err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("decode trust config %s: %w", path, err)
	}
	raw := data
	if plugins, ok := root["plugins"].(map[string]any); ok {
		value, ok := plugins["trust"]
		if !ok {
			return nil, fmt.Errorf("trust config %s has no plugins.trust", path)
		}
		raw, err = yaml.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("trust config %s: %w", path, err)
		}
	}
	var cfg trust.Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("trust config %s: %w", path, err)
	}
	if lockfileOverride != "" {
		if cfg.Lockfile != "" && cfg.Lockfile != lockfileOverride {
			return nil, fmt.Errorf("trust config %s: lockfile %q conflicts with -lockfile %q", path, cfg.Lockfile, lockfileOverride)
		}
		cfg.Lockfile = lockfileOverride
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("trust config %s: %w", path, err)
	}
	return &cfg, nil
}
