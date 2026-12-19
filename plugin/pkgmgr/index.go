package pkgmgr

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// IndexSchema 是当前注册表索引 schema 版本。
const IndexSchema = 1

const (
	maxIndexPackages       = 10000
	maxIndexVersionsPerPkg = 1000
	maxPluginNameLen       = 100
)

// Index 是版本化注册表索引。
//
// 格式说明见 docs/06-plugins/PACKAGE_MANAGER.md。schema 必须为 1；包名/版本/
// 哈希/签名与路径引用在 ParseIndex 中即时校验，未知字段按 schema 只增不改忽略。
type Index struct {
	Schema   int       `json:"schema"`
	Packages []Package `json:"packages"`
}

// Package 是注册表中的一个插件包。
type Package struct {
	Name     string    `json:"name"`
	Versions []Version `json:"versions"`
}

// Version 是包的一个已签名版本。
type Version struct {
	Version        string `json:"version"`
	Source         string `json:"source,omitempty"`
	Channel        string `json:"channel,omitempty"`
	Manifest       string `json:"manifest"`
	Artifact       string `json:"artifact"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	ArchiveSHA256  string `json:"archive_sha256,omitempty"`
	KeyID          string `json:"key_id"`
	Signature      string `json:"signature"`
	Yanked         bool   `json:"yanked,omitempty"`
}

// parsedVersion 缓存解析后的语义化版本与派发通道。
type parsedVersion struct {
	entry   Version
	version plugin.Version
	channel string
}

// parsedPackage 是校验后的包视图。
type parsedPackage struct {
	name     string
	versions []parsedVersion
}

// parsedIndex 是校验后的索引视图。
type parsedIndex struct {
	packages []parsedPackage
}

// ParseIndex 解析并校验注册表索引字节。
func ParseIndex(data []byte) (*Index, error) {
	idx, _, err := parseIndex(data)
	return idx, err
}

func parseIndex(data []byte) (*Index, *parsedIndex, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil, fmt.Errorf("%w: empty index", ErrInvalidIndex)
	}
	var idx Index
	if err := jsonx.Unmarshal(data, &idx); err != nil {
		return nil, nil, fmt.Errorf("%w: decode JSON: %v", ErrInvalidIndex, err)
	}
	view, err := validateIndex(&idx)
	if err != nil {
		return nil, nil, err
	}
	return &idx, view, nil
}

func validateIndex(idx *Index) (*parsedIndex, error) {
	if idx == nil {
		return nil, fmt.Errorf("%w: nil index", ErrInvalidIndex)
	}
	if idx.Schema != IndexSchema {
		return nil, fmt.Errorf("%w: unsupported schema %d (want %d)", ErrInvalidIndex, idx.Schema, IndexSchema)
	}
	if len(idx.Packages) > maxIndexPackages {
		return nil, fmt.Errorf("%w: %d packages exceeds limit %d", ErrInvalidIndex, len(idx.Packages), maxIndexPackages)
	}
	out := &parsedIndex{packages: make([]parsedPackage, 0, len(idx.Packages))}
	seenNames := make(map[string]struct{}, len(idx.Packages))
	for i := range idx.Packages {
		pkg := &idx.Packages[i]
		name := strings.TrimSpace(pkg.Name)
		if name != pkg.Name {
			return nil, fmt.Errorf("%w: packages[%d]: name has leading/trailing whitespace", ErrInvalidIndex, i)
		}
		if err := validatePluginName(name); err != nil {
			return nil, fmt.Errorf("%w: packages[%d]: %v", ErrInvalidIndex, i, err)
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("%w: duplicate package name %q", ErrInvalidIndex, name)
		}
		seenNames[name] = struct{}{}
		if len(pkg.Versions) == 0 {
			return nil, fmt.Errorf("%w: package %q has no versions", ErrInvalidIndex, name)
		}
		if len(pkg.Versions) > maxIndexVersionsPerPkg {
			return nil, fmt.Errorf("%w: package %q has %d versions, limit %d", ErrInvalidIndex, name, len(pkg.Versions), maxIndexVersionsPerPkg)
		}
		pp := parsedPackage{name: name, versions: make([]parsedVersion, 0, len(pkg.Versions))}
		seenVersions := make(map[string]struct{}, len(pkg.Versions))
		for j := range pkg.Versions {
			entry := &pkg.Versions[j]
			pv, err := validateVersionEntry(name, entry)
			if err != nil {
				return nil, fmt.Errorf("%w: package %q versions[%d]: %v", ErrInvalidIndex, name, j, err)
			}
			canonical := pv.version.String()
			if _, dup := seenVersions[canonical]; dup {
				return nil, fmt.Errorf("%w: package %q has duplicate version %q", ErrInvalidIndex, name, entry.Version)
			}
			seenVersions[canonical] = struct{}{}
			pp.versions = append(pp.versions, pv)
		}
		out.packages = append(out.packages, pp)
	}
	return out, nil
}

func validateVersionEntry(pkgName string, entry *Version) (parsedVersion, error) {
	if entry == nil {
		return parsedVersion{}, errors.New("nil version entry")
	}
	rawVersion := strings.TrimSpace(entry.Version)
	if rawVersion == "" {
		return parsedVersion{}, errors.New("version is required")
	}
	if rawVersion != entry.Version {
		return parsedVersion{}, errors.New("version has leading/trailing whitespace")
	}
	v, err := plugin.ParseVersion(rawVersion)
	if err != nil {
		return parsedVersion{}, fmt.Errorf("invalid version %q: %w", entry.Version, err)
	}
	source := strings.TrimSpace(entry.Source)
	if source == "" {
		source = trust.SourceWASM
		entry.Source = source
	}
	if source != trust.SourceWASM {
		return parsedVersion{}, fmt.Errorf("unsupported source %q (only wasm external plugins are installable)", entry.Source)
	}
	entry.Channel = strings.ToLower(strings.TrimSpace(entry.Channel))
	derived := deriveChannel(v)
	if entry.Channel == "" {
		entry.Channel = derived
	} else if !ValidChannel(entry.Channel) {
		return parsedVersion{}, fmt.Errorf("channel must be stable|rc|beta, got %q", entry.Channel)
	} else if entry.Channel != derived {
		return parsedVersion{}, fmt.Errorf("channel %q does not match version %q prerelease channel %q", entry.Channel, entry.Version, derived)
	}
	if err := validateRef(entry.Manifest); err != nil {
		return parsedVersion{}, fmt.Errorf("manifest: %w", err)
	}
	if err := validateRef(entry.Artifact); err != nil {
		return parsedVersion{}, fmt.Errorf("artifact: %w", err)
	}
	kind, err := artifactKind(entry.Artifact)
	if err != nil {
		return parsedVersion{}, fmt.Errorf("artifact: %w", err)
	}
	if err := validateHash(entry.ManifestSHA256, "manifest_sha256"); err != nil {
		return parsedVersion{}, err
	}
	if err := validateHash(entry.ArtifactSHA256, "artifact_sha256"); err != nil {
		return parsedVersion{}, err
	}
	switch kind {
	case artifactWASM:
		if entry.ArchiveSHA256 != "" {
			return parsedVersion{}, errors.New("archive_sha256 is only valid for zip/tar.gz artifacts")
		}
	case artifactZip, artifactTarGz:
		if err := validateHash(entry.ArchiveSHA256, "archive_sha256"); err != nil {
			return parsedVersion{}, fmt.Errorf("archive artifact requires %w", err)
		}
	}
	entry.KeyID = strings.TrimSpace(entry.KeyID)
	if entry.KeyID == "" {
		return parsedVersion{}, errors.New("key_id is required for signed registry entries")
	}
	if strings.TrimSpace(entry.Signature) == "" {
		return parsedVersion{}, errors.New("signature is required for signed registry entries")
	}
	rawSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Signature))
	if err != nil {
		return parsedVersion{}, fmt.Errorf("signature is not valid base64: %w", err)
	}
	if len(rawSig) != ed25519.SignatureSize {
		return parsedVersion{}, fmt.Errorf("signature decoded to %d bytes, want %d", len(rawSig), ed25519.SignatureSize)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(trust.Entry{
		Name:           pkgName,
		Version:        entry.Version,
		Source:         entry.Source,
		ManifestSHA256: entry.ManifestSHA256,
		ArtifactSHA256: entry.ArtifactSHA256,
		KeyID:          entry.KeyID,
		Signature:      strings.TrimSpace(entry.Signature),
	}); err != nil {
		return parsedVersion{}, err
	}
	return parsedVersion{entry: *entry, version: v, channel: entry.Channel}, nil
}

func deriveChannel(v plugin.Version) string {
	if len(v.Pre) == 0 {
		return "stable"
	}
	if v.Pre[0] == "rc" {
		return "rc"
	}
	return "beta"
}

func validatePluginName(name string) error {
	if err := validateIdentifier(name); err != nil {
		return err
	}
	if name == "trust" || name == "registry" {
		return fmt.Errorf("name %q is reserved by plugins.%s", name, name)
	}
	return nil
}

func validateIdentifier(name string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if len(name) > maxPluginNameLen {
		return fmt.Errorf("name %q exceeds %d characters", name, maxPluginNameLen)
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			continue
		}
		return fmt.Errorf("name %q contains invalid character %q", name, r)
	}
	if strings.HasPrefix(name, ".") && strings.Trim(name, ".") == "" {
		return fmt.Errorf("name %q is not allowed", name)
	}
	return nil
}

func validateHash(value, field string) error {
	if len(value) != 64 {
		return fmt.Errorf("%s must be 64 lowercase hex characters, got %d", field, len(value))
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%s must be 64 lowercase hex characters", field)
		}
	}
	return nil
}

// validateRef 校验索引内 manifest/artifact 引用：只允许相对路径或绝对 HTTPS URL。
// 绝对 URL 的同源约束依赖源配置，在 resolveRef/fetchIndex 解析阶段强制校验。
func validateRef(ref string) error {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return errors.New("reference is required")
	}
	if raw != ref {
		return errors.New("reference has leading/trailing whitespace")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return errors.New("reference contains invalid character")
		}
	}
	loc, err := url.Parse(raw)
	if err != nil {
		// 不把原始引用写进错误，避免畸形 URL 中的凭据进入日志。
		return errors.New("reference is not a valid path or URL")
	}
	if loc.Scheme != "" {
		if !strings.EqualFold(loc.Scheme, "https") {
			return fmt.Errorf("unsupported URL scheme %q (only https or relative paths)", loc.Scheme)
		}
		if loc.RawQuery != "" || loc.ForceQuery || loc.Fragment != "" {
			return errors.New("URL reference must not contain query or fragment")
		}
		return validateHTTPSURL(raw)
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return errors.New("reference must be relative or an https URL")
	}
	if strings.ContainsAny(raw, "?#") {
		return errors.New("relative reference must not contain query or fragment")
	}
	for seg := range strings.SplitSeq(raw, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("reference contains invalid path segment")
		}
	}
	if path.Clean(raw) != raw {
		return errors.New("reference is not a clean path")
	}
	return nil
}

func validateHTTPSURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("URL is required")
	}
	if trimmed != raw {
		return errors.New("URL has leading/trailing whitespace")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Err != nil {
			// 仅保留原因，避免 url.Parse 错误文本回显内嵌凭据/查询串。
			return fmt.Errorf("invalid URL: %v", urlErr.Err)
		}
		return errors.New("invalid URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("unsupported URL scheme %q (only https is allowed)", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("URL host is required")
	}
	if u.User != nil {
		return errors.New("URL must not embed credentials; use token_env")
	}
	return nil
}

type artifactFormat int

const (
	artifactWASM artifactFormat = iota + 1
	artifactZip
	artifactTarGz
)

func artifactKind(ref string) (artifactFormat, error) {
	check := ref
	if u, err := url.Parse(ref); err == nil && u.Scheme != "" {
		check = u.Path
	}
	lower := strings.ToLower(check)
	switch {
	case strings.HasSuffix(lower, ".wasm"):
		return artifactWASM, nil
	case strings.HasSuffix(lower, ".zip"):
		return artifactZip, nil
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return artifactTarGz, nil
	default:
		return 0, fmt.Errorf("unsupported artifact format %q (want .wasm, .zip, .tar.gz or .tgz)", ref)
	}
}

// channelAllows 与 builtin/updater 相同：stable 只收正式版；rc 收 rc 预发布；
// beta 或 allow_prerelease 接受所有预发布。
func channelAllows(channel string, v plugin.Version, allowPrerelease bool) bool {
	if len(v.Pre) == 0 {
		return true
	}
	if allowPrerelease || channel == "beta" {
		return true
	}
	return channel == "rc" && v.Pre[0] == "rc"
}

// parseConstraint 解析仅版本约束文本（复用 plugin 依赖约束语法）。
func parseConstraint(pluginName, constraint string) (plugin.Dependency, error) {
	if strings.TrimSpace(constraint) == "" {
		return plugin.ParseDependency(pluginName)
	}
	dep, err := plugin.ParseDependency(pluginName + "@" + strings.TrimSpace(constraint))
	if err != nil {
		return plugin.Dependency{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return dep, nil
}
