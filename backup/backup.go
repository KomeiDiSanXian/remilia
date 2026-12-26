// Package backup 实现 remilia v2 的版本化备份归档格式、manifest、校验与恢复辅助（#428）。
//
// 归档是流式分帧格式：
//
//	magic("REMILIA-BACKUP-V1\n")
//	manifest 帧（JSON header 行 + manifest JSON）
//	component 帧（JSON header 行 + 组件 payload 原始字节）
//	end 帧（JSON，包含组件数与整体滚动 sha256）
//
// manifest 记录组件分类、来源后端、格式/版本、记录数、大小与 sha256、组件级
// 信封加密元数据（key id/scope，不包含密钥材料）。state 组件 payload 为逐行
// JSON（可选信封加密），媒体等可重建组件使用独立 kind 与 manifest 项，默认不包含。
package backup

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

const (
	// Format 是归档 manifest 的格式标识。
	Format = "remilia.backup"
	// SchemaVersion 是当前支持的 manifest schema 版本。
	SchemaVersion = 1
	// ArchiveMagic 是归档文件头。
	ArchiveMagic = "REMILIA-BACKUP-V1\n"

	// StatePayloadFormat 是 state/rebuildable 组件的 payload 格式。
	StatePayloadFormat = "state-jsonl/v1"
	// MediaPayloadFormat 是 media 组件的 payload 格式。
	MediaPayloadFormat = "media-jsonl/v1"

	// KindState 是普通状态组件。
	KindState = "state"
	// KindMedia 是节点媒体缓存组件（默认排除，需显式 --include-media）。
	KindMedia = "media"
	// KindRebuildable 是可重建缓存组件（默认排除，需显式 --include-cache）。
	KindRebuildable = "rebuildable"
	// KindPluginScope 是 node/cluster 插件作用域状态组件（默认排除，需显式
	// --include-plugin-scope）；记录 namespace 使用 @node/<id>/... 与 @cluster/...。
	KindPluginScope = "plugin-scope"

	// EncryptionAlgorithm 是组件 payload 使用的信封加密算法标识。
	EncryptionAlgorithm = "envelope-aes-256-gcm"
)

// 类型化错误；所有解析/校验错误都应可回到这些哨兵之一。
var (
	ErrCorrupt              = errors.New("backup: corrupt archive")
	ErrTruncated            = errors.New("backup: truncated archive")
	ErrUnsupportedVersion   = errors.New("backup: unsupported manifest version")
	ErrChecksumMismatch     = errors.New("backup: checksum mismatch")
	ErrMissingComponent     = errors.New("backup: missing component")
	ErrUnexpectedComponent  = errors.New("backup: unexpected component")
	ErrInvalidComponent     = errors.New("backup: invalid component")
	ErrScopeViolation       = errors.New("backup: account scope violation")
	ErrUnsafePath           = errors.New("backup: unsafe path")
	ErrRecordTooLarge       = errors.New("backup: record exceeds size limit")
	ErrRecordCountMismatch  = errors.New("backup: record count mismatch")
	ErrTargetNotEmpty       = errors.New("backup: target is not empty")
	ErrUnsupportedOperation = errors.New("backup: unsupported operation")
	// ErrIncompatibleFramework 表示归档由比当前二进制更新的 framework 创建，
	// 读取/恢复会 fail closed 以避免静默写入无法解释的状态（#766）。
	ErrIncompatibleFramework = errors.New("backup: incompatible framework version")
)

// ToolInfo 是创建归档时的工具版本信息。
type ToolInfo struct {
	DistributionVersion string `json:"distribution_version,omitempty"`
	FrameworkVersion    string `json:"framework_version,omitempty"`
	Commit              string `json:"commit,omitempty"`
}

// SourceInfo 描述备份来源后端与存储格式版本。
type SourceInfo struct {
	Backend     string   `json:"backend"`
	StateFormat string   `json:"state_format"`
	Accounts    []string `json:"accounts,omitempty"`
}

// ComponentEncryption 是组件级加密元数据（只含算法、scope 与 key id，不含密钥值）。
type ComponentEncryption struct {
	Algorithm string   `json:"algorithm"`
	Scope     string   `json:"scope"`
	KeyIDs    []string `json:"key_ids,omitempty"`
}

// EncryptionSummary 是 manifest 顶层的加密元数据汇总。
type EncryptionSummary struct {
	Enabled   bool     `json:"enabled"`
	Algorithm string   `json:"algorithm,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	KeyIDs    []string `json:"key_ids,omitempty"`
}

// Component 是 manifest 中的一个组件条目。
type Component struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Kind            string               `json:"kind"`
	Account         string               `json:"account,omitempty"`
	Format          string               `json:"format"`
	Records         int                  `json:"records"`
	Size            int64                `json:"size"`
	SHA256          string               `json:"sha256"`
	DefaultExcluded bool                 `json:"default_excluded,omitempty"`
	IncludedBy      string               `json:"included_by,omitempty"`
	Encryption      *ComponentEncryption `json:"encryption,omitempty"`
}

// ExcludedComponent 记录因默认策略未包含的组件（显式提示，避免误解为丢失）。
type ExcludedComponent struct {
	Name    string `json:"name"`
	Account string `json:"account,omitempty"`
	Reason  string `json:"reason"`
	Flag    string `json:"flag,omitempty"`
}

// Manifest 是归档的版本化元数据。
type Manifest struct {
	Format            string              `json:"format"`
	SchemaVersion     int                 `json:"schema_version"`
	CreatedAt         time.Time           `json:"created_at"`
	Tool              ToolInfo            `json:"tool"`
	Source            SourceInfo          `json:"source"`
	Accounts          []string            `json:"accounts,omitempty"`
	Components        []Component         `json:"components"`
	Excluded          []ExcludedComponent `json:"excluded,omitempty"`
	UnknownNamespaces []string            `json:"unknown_namespaces,omitempty"`
	StateSchemaIssues []schema.Issue      `json:"state_schema_issues,omitempty"`
	Encryption        EncryptionSummary   `json:"encryption"`
}

// AccountScope 返回账号备份的加密作用域。
func AccountScope(accountKey string) string {
	return "backup:" + accountKey
}

// MediaScope 是节点媒体组件的加密作用域。
func MediaScope(accountKey string) string {
	if accountKey == "" {
		return "backup:media"
	}
	return "backup:media:" + accountKey
}

// PluginScopeScope 是 node/cluster 插件作用域状态组件的加密作用域。
func PluginScopeScope() string {
	return "backup:plugin-state"
}

// EncryptionMetadata 根据 keyring 生成组件加密元数据；keyring 为 nil 时返回 nil。
func EncryptionMetadata(scope string, keyring *envelope.Keyring) *ComponentEncryption {
	if keyring == nil {
		return nil
	}
	id := keyring.ActiveKeyID()
	meta := &ComponentEncryption{
		Algorithm: EncryptionAlgorithm,
		Scope:     scope,
	}
	if id != "" {
		meta.KeyIDs = []string{id}
	}
	return meta
}

// Validate 校验 manifest 的格式、版本与组件元数据。
func (m Manifest) Validate() error {
	if strings.TrimSpace(m.Format) == "" {
		return fmt.Errorf("%w: manifest format is empty", ErrCorrupt)
	}
	if m.Format != Format {
		return fmt.Errorf("%w: manifest format %q (expected %q)", ErrUnsupportedVersion, m.Format, Format)
	}
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("%w: manifest schema_version=%d (supported=%d); upgrade remilia or recreate the archive",
			ErrUnsupportedVersion, m.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(m.Source.Backend) == "" {
		return fmt.Errorf("%w: manifest source backend is empty", ErrCorrupt)
	}
	if m.Encryption.Enabled && m.Encryption.Algorithm != "" && m.Encryption.Algorithm != EncryptionAlgorithm {
		return fmt.Errorf("%w: unsupported encryption algorithm %q", ErrCorrupt, m.Encryption.Algorithm)
	}
	seenID := make(map[string]struct{}, len(m.Components))
	accountSet := make(map[string]struct{}, len(m.Accounts))
	for _, acct := range m.Accounts {
		if err := validateAccountKey(acct); err != nil {
			return fmt.Errorf("%w: manifest accounts: %v", ErrCorrupt, err)
		}
		if _, dup := accountSet[acct]; dup {
			return fmt.Errorf("%w: duplicate account %q in manifest", ErrCorrupt, acct)
		}
		accountSet[acct] = struct{}{}
	}
	for _, comp := range m.Components {
		if err := comp.Validate(m); err != nil {
			return err
		}
		if _, dup := seenID[comp.ID]; dup {
			return fmt.Errorf("%w: duplicate component id %q", ErrCorrupt, comp.ID)
		}
		seenID[comp.ID] = struct{}{}
		if (comp.Kind == KindState || comp.Kind == KindRebuildable) && comp.Account != "" {
			if _, ok := accountSet[comp.Account]; !ok {
				return fmt.Errorf("%w: component %q references account %q not listed in manifest", ErrCorrupt, comp.ID, comp.Account)
			}
		}
	}
	return nil
}

// Validate 校验单个组件条目与 manifest 的一致性。
func (c Component) Validate(m Manifest) error {
	if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("%w: component id/name is required", ErrInvalidComponent)
	}
	if c.Records < 0 || c.Size < 0 {
		return fmt.Errorf("%w: component %q has negative records/size", ErrInvalidComponent, c.ID)
	}
	if len(c.SHA256) != 64 {
		return fmt.Errorf("%w: component %q sha256 is invalid", ErrInvalidComponent, c.ID)
	}
	if _, err := parseHexSHA256(c.SHA256); err != nil {
		return fmt.Errorf("%w: component %q sha256 is invalid", ErrInvalidComponent, c.ID)
	}
	switch c.Kind {
	case KindState, KindRebuildable:
		if c.Format != StatePayloadFormat {
			return fmt.Errorf("%w: component %q has unsupported state payload format %q", ErrInvalidComponent, c.ID, c.Format)
		}
		if err := validateAccountKey(c.Account); err != nil {
			return fmt.Errorf("%w: component %q account: %v", ErrInvalidComponent, c.ID, err)
		}
	case KindPluginScope:
		if c.Format != StatePayloadFormat {
			return fmt.Errorf("%w: component %q has unsupported plugin-scope payload format %q", ErrInvalidComponent, c.ID, c.Format)
		}
		if c.Account != "" {
			return fmt.Errorf("%w: plugin-scope component %q must be node-scoped (empty account)", ErrInvalidComponent, c.ID)
		}
	case KindMedia:
		if c.Format != MediaPayloadFormat {
			return fmt.Errorf("%w: component %q has unsupported media payload format %q", ErrInvalidComponent, c.ID, c.Format)
		}
		if c.Account != "" {
			return fmt.Errorf("%w: media component %q must be node-scoped (empty account)", ErrInvalidComponent, c.ID)
		}
	default:
		return fmt.Errorf("%w: component %q has unsupported kind %q", ErrInvalidComponent, c.ID, c.Kind)
	}
	if c.Encryption == nil {
		if m.Encryption.Enabled && m.Encryption.Algorithm != "" && m.Encryption.Algorithm != EncryptionAlgorithm {
			return fmt.Errorf("%w: unsupported encryption algorithm %q", ErrCorrupt, m.Encryption.Algorithm)
		}
		return nil
	}
	if c.Encryption.Algorithm != EncryptionAlgorithm {
		return fmt.Errorf("%w: component %q uses unsupported encryption algorithm %q", ErrInvalidComponent, c.ID, c.Encryption.Algorithm)
	}
	if strings.TrimSpace(c.Encryption.Scope) == "" {
		return fmt.Errorf("%w: component %q encryption scope is empty", ErrInvalidComponent, c.ID)
	}
	if !m.Encryption.Enabled {
		return fmt.Errorf("%w: component %q is encrypted but manifest encryption summary is disabled", ErrCorrupt, c.ID)
	}
	expectedScope := AccountScope(c.Account)
	switch c.Kind {
	case KindMedia:
		expectedScope = MediaScope(c.Account)
	case KindPluginScope:
		expectedScope = PluginScopeScope()
	}
	if c.Encryption.Scope != expectedScope {
		return fmt.Errorf("%w: component %q encryption scope %q does not match expected scope %q", ErrScopeViolation, c.ID, c.Encryption.Scope, expectedScope)
	}
	return nil
}

// ValidPluginScopeNamespace 报告 namespace 是否位于 node/cluster 插件作用域保留前缀。
func ValidPluginScopeNamespace(namespace string) bool {
	ns := strings.TrimSpace(namespace)
	if ns == "@cluster" || strings.HasPrefix(ns, "@cluster/") {
		return true
	}
	if !strings.HasPrefix(ns, "@node/") {
		return false
	}
	rest := strings.TrimPrefix(ns, "@node/")
	id, _, ok := strings.Cut(rest, "/")
	return ok && id != "" && !strings.Contains(id, "..")
}

func validateAccountKey(account string) error {
	parts := strings.Split(account, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("invalid account key %q (want tenant/platform/account)", account)
	}
	for _, part := range parts {
		if strings.ContainsAny(part, "\x00") {
			return fmt.Errorf("account key %q contains NUL", account)
		}
	}
	return nil
}

func parseHexSHA256(s string) ([]byte, error) {
	if len(s) != 64 {
		return nil, errors.New("sha256 must be 64 hex characters")
	}
	out := make([]byte, 32)
	for i := range 64 {
		c := s[i]
		var v byte
		switch {
		case c >= '0' && c <= '9':
			v = c - '0'
		case c >= 'a' && c <= 'f':
			v = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			v = c - 'A' + 10
		default:
			return nil, fmt.Errorf("invalid hex character %q", c)
		}
		if i%2 == 0 {
			out[i/2] = v << 4
		} else {
			out[i/2] |= v
		}
	}
	return out, nil
}

// Normalize 填充 manifest 默认字段并排序 accounts/components 之外的摘要信息。
func (m *Manifest) Normalize() {
	if strings.TrimSpace(m.Format) == "" {
		m.Format = Format
	}
	if m.SchemaVersion == 0 {
		m.SchemaVersion = SchemaVersion
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	} else {
		m.CreatedAt = m.CreatedAt.UTC()
	}
	if m.Source.StateFormat == "" {
		m.Source.StateFormat = "state/v1"
	}
	accounts := make([]string, 0, len(m.Accounts))
	seen := make(map[string]struct{}, len(m.Accounts))
	for _, acct := range m.Accounts {
		if acct == "" {
			continue
		}
		if _, dup := seen[acct]; dup {
			continue
		}
		seen[acct] = struct{}{}
		accounts = append(accounts, acct)
	}
	sort.Strings(accounts)
	m.Accounts = accounts
}

// ComputeEncryptionSummary 根据组件加密元数据重建顶层汇总；空归档可保留显式 Enabled。
func (m *Manifest) ComputeEncryptionSummary() {
	enabled := false
	scopes := make(map[string]struct{})
	keyIDs := make(map[string]struct{})
	algorithm := ""
	for _, comp := range m.Components {
		if comp.Encryption == nil {
			continue
		}
		enabled = true
		algorithm = comp.Encryption.Algorithm
		if comp.Encryption.Scope != "" {
			scopes[comp.Encryption.Scope] = struct{}{}
		}
		for _, id := range comp.Encryption.KeyIDs {
			if id != "" {
				keyIDs[id] = struct{}{}
			}
		}
	}
	if !enabled {
		// 空加密归档（无组件）可显式保留 Enabled 元数据；其它情况关闭加密。
		if !m.Encryption.Enabled {
			m.Encryption = EncryptionSummary{Enabled: false}
			return
		}
		if m.Encryption.Algorithm == "" {
			m.Encryption.Algorithm = EncryptionAlgorithm
		}
		keyIDs := make(map[string]struct{}, len(m.Encryption.KeyIDs))
		for _, id := range m.Encryption.KeyIDs {
			if id != "" {
				keyIDs[id] = struct{}{}
			}
		}
		scopes := make(map[string]struct{}, len(m.Encryption.Scopes))
		for _, scope := range m.Encryption.Scopes {
			if scope != "" {
				scopes[scope] = struct{}{}
			}
		}
		m.Encryption.KeyIDs = sortedKeys(keyIDs)
		m.Encryption.Scopes = sortedKeys(scopes)
		return
	}
	m.Encryption = EncryptionSummary{
		Enabled:   true,
		Algorithm: algorithm,
		Scopes:    sortedKeys(scopes),
		KeyIDs:    sortedKeys(keyIDs),
	}
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateRelativePath 校验归档内媒体文件路径必须是安全的相对 slash 路径，
// 防止路径穿越、绝对路径、Windows 盘符/ADS 与空段。
func ValidateRelativePath(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrUnsafePath)
	}
	if len(p) > 4096 {
		return fmt.Errorf("%w: path too long", ErrUnsafePath)
	}
	if strings.ContainsAny(p, "\\\x00") || strings.ContainsRune(p, ':') {
		return fmt.Errorf("%w: %q contains forbidden characters", ErrUnsafePath, p)
	}
	if strings.HasPrefix(p, "/") || path.IsAbs(p) {
		return fmt.Errorf("%w: %q is absolute", ErrUnsafePath, p)
	}
	if path.Clean(p) != p {
		return fmt.Errorf("%w: %q is not clean", ErrUnsafePath, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: %q contains unsafe segment", ErrUnsafePath, p)
		}
	}
	return nil
}

// CloneManifest 返回 manifest 的深拷贝，避免调用方与报告共享切片。
func CloneManifest(m Manifest) Manifest {
	out := m
	out.Accounts = append([]string(nil), m.Accounts...)
	out.Components = make([]Component, len(m.Components))
	for i, comp := range m.Components {
		out.Components[i] = comp
		if comp.Encryption != nil {
			enc := *comp.Encryption
			enc.KeyIDs = append([]string(nil), comp.Encryption.KeyIDs...)
			out.Components[i].Encryption = &enc
		}
	}
	out.Excluded = append([]ExcludedComponent(nil), m.Excluded...)
	out.Encryption.Scopes = append([]string(nil), m.Encryption.Scopes...)
	out.Encryption.KeyIDs = append([]string(nil), m.Encryption.KeyIDs...)
	out.Source.Accounts = append([]string(nil), m.Source.Accounts...)
	return out
}

// MarshalManifest 以确定性 JSON 编码 manifest（供测试/外部诊断使用）。
func MarshalManifest(m Manifest) ([]byte, error) {
	return jsonx.Marshal(m)
}
