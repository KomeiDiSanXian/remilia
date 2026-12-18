// Package trust 提供插件供应链的 lockfile、ed25519 签名与信任策略。
//
// 设计要点（#239）：
//   - lockfile 固定插件名/版本/来源/manifest 哈希/artifact 哈希；CI 用它检测
//     manifest 漂移，运行期用它拒绝被替换的制品。
//   - 签名覆盖 domain、插件标识与 manifest/artifact 两个哈希；签名只放在
//     lockfile 中，插件目录本身无需附带签名文件。
//   - builtin/native 由构建过程信任，不要求签名；wasm 属于外部代码，
//     在加载前必须通过 Registry.Verify 或 Registry.Register 的信任策略检查。
//   - 密钥撤销优先于信任列表：被撤销的 key id 即使仍在 keys 中也会被拒绝，
//     这样轮换时可以保留旧公钥验证历史 lockfile，同时禁止旧私钥继续签名。
package trust

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const (
	// LockfileSchema 是当前 lockfile 的 schema 版本。
	LockfileSchema = 1
	// SignatureDomain 是签名 payload 的领域分隔符；改变签名算法时必须同时改它。
	SignatureDomain = "remilia.plugin.signature.v1"
)

// 插件来源。与 plugin.SourceKind 的取值保持一致；trust 包不导入 plugin，
// 避免 plugin -> trust -> plugin 的循环依赖。
const (
	SourceBuiltin = "builtin"
	SourceNative  = "native"
	SourceWASM    = "wasm"
	SourceProcess = "process"
)

// 可被 errors.Is 识别的失败原因；调用方（如 plugin/wasm 加载器）
// 可以据此决定是拒绝加载还是提示配置错误。
var (
	// ErrUnsigned 表示外部插件缺少签名。
	ErrUnsigned = errors.New("plugin trust: unsigned external plugin")
	// ErrRevoked 表示签名使用的 key id 已被撤销。
	ErrRevoked = errors.New("plugin trust: signing key is revoked")
	// ErrUnknownKey 表示签名使用的 key id 不在信任列表中。
	ErrUnknownKey = errors.New("plugin trust: unknown signing key")
	// ErrNoPolicy 表示调用方要求验证，但没有配置信任策略。
	ErrNoPolicy = errors.New("plugin trust: trust policy is not configured")
	// ErrNoLockfile 表示信任策略已启用但没有 lockfile。
	ErrNoLockfile = errors.New("plugin trust: lockfile is not configured")
)

// Entry 是 lockfile 中的一个插件条目。
//
// ManifestSHA256 与 ArtifactSHA256 是十六进制（小写）的 SHA-256；
// builtin/native 没有独立制品，ArtifactSHA256 为空且不签名。
type Entry struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	Source         string `json:"source"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	KeyID          string `json:"key_id,omitempty"`
	Signature      string `json:"signature,omitempty"`
}

// Signed 报告条目是否携带签名。
func (e Entry) Signed() bool {
	return e.KeyID != "" && e.Signature != ""
}

// Lockfile 是插件供应链锁文件。
type Lockfile struct {
	Schema  int     `json:"schema"`
	Entries []Entry `json:"entries"`
}

// NewLockfile 创建空 lockfile。
func NewLockfile() *Lockfile {
	return &Lockfile{Schema: LockfileSchema}
}

// LoadLockfile 读取并校验 lockfile。
func LoadLockfile(path string) (*Lockfile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: read lockfile %s: %w", path, err)
	}
	lock, err := ParseLockfile(data)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: %s: %w", path, err)
	}
	return lock, nil
}

// ParseLockfile 解析并校验 lockfile 字节。
func ParseLockfile(data []byte) (*Lockfile, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, errors.New("empty lockfile")
	}
	var lock Lockfile
	if err := jsonx.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("decode lockfile: %w", err)
	}
	if err := lock.Validate(); err != nil {
		return nil, err
	}
	return &lock, nil
}

// saveMu 串行化进程内并发 SaveLockfile；临时文件+rename 已保证跨进程不会
// 留下半截 JSON，但 Windows 上并发 rename 到同一目标会短暂报 Access denied。
//
//pluginlint:allow: saveMu is process-local framework state serializing SaveLockfile on Windows.
var saveMu sync.Mutex

// SaveLockfile 以确定性的缩进 JSON 原子写入 lockfile（条目按插件名排序）。
//
// 先写同目录临时文件并 fsync，再 rename 替换目标；写入/落盘失败不会破坏已有
// lockfile，也不会留下临时文件。
func SaveLockfile(path string, lock *Lockfile) error {
	data, err := MarshalLockfile(lock)
	if err != nil {
		return err
	}
	saveMu.Lock()
	defer saveMu.Unlock()
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("plugin trust: write lockfile %s: %w", path, err)
	}
	return nil
}

// MarshalLockfile 返回确定性的缩进 JSON（带结尾换行）。
func MarshalLockfile(lock *Lockfile) ([]byte, error) {
	if lock == nil {
		return nil, errors.New("plugin trust: nil lockfile")
	}
	normalized := lock.normalized()
	if err := normalized.Validate(); err != nil {
		return nil, err
	}
	data, err := jsonx.MarshalIndent(normalized)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: encode lockfile: %w", err)
	}
	return append(data, '\n'), nil
}

// Validate 校验 schema 与全部条目。
func (l *Lockfile) Validate() error {
	if l == nil {
		return errors.New("plugin trust: nil lockfile")
	}
	if l.Schema != LockfileSchema {
		return fmt.Errorf("plugin trust: unsupported lockfile schema %d (want %d)", l.Schema, LockfileSchema)
	}
	seen := make(map[string]struct{}, len(l.Entries))
	for i, entry := range l.Entries {
		if err := entry.validate(); err != nil {
			return fmt.Errorf("plugin trust: lockfile entry[%d]: %w", i, err)
		}
		if _, dup := seen[entry.Name]; dup {
			return fmt.Errorf("plugin trust: lockfile has duplicate entry %q", entry.Name)
		}
		seen[entry.Name] = struct{}{}
	}
	return nil
}

// Entry 查找指定插件的条目。
func (l *Lockfile) Entry(name string) (Entry, bool) {
	if l == nil {
		return Entry{}, false
	}
	for _, entry := range l.Entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return Entry{}, false
}

// Set 新增或替换一个条目。
func (l *Lockfile) Set(entry Entry) error {
	if l == nil {
		return errors.New("plugin trust: nil lockfile")
	}
	if err := entry.validate(); err != nil {
		return fmt.Errorf("plugin trust: invalid lockfile entry %q: %w", entry.Name, err)
	}
	for i := range l.Entries {
		if l.Entries[i].Name == entry.Name {
			l.Entries[i] = entry
			return nil
		}
	}
	l.Entries = append(l.Entries, entry)
	return nil
}

// Names 返回排序后的条目名。
func (l *Lockfile) Names() []string {
	if l == nil {
		return nil
	}
	out := make([]string, 0, len(l.Entries))
	for _, entry := range l.Entries {
		out = append(out, entry.Name)
	}
	sort.Strings(out)
	return out
}

func (l *Lockfile) normalized() *Lockfile {
	out := &Lockfile{Schema: l.Schema, Entries: append([]Entry(nil), l.Entries...)}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Name < out.Entries[j].Name })
	return out
}

func (e Entry) validate() error {
	if strings.TrimSpace(e.Name) == "" {
		return errors.New("name is required")
	}
	if strings.TrimSpace(e.Version) == "" {
		return fmt.Errorf("plugin %q: version is required", e.Name)
	}
	if !validSource(e.Source) {
		return fmt.Errorf("plugin %q: invalid source %q (builtin|native|wasm|process)", e.Name, e.Source)
	}
	if err := validateHash("manifest_sha256", e.ManifestSHA256); err != nil {
		return fmt.Errorf("plugin %q: %w", e.Name, err)
	}
	if e.ArtifactSHA256 == "" {
		if IsExternalSource(e.Source) {
			return fmt.Errorf("plugin %q: %s plugin requires artifact_sha256", e.Name, e.Source)
		}
	} else if err := validateHash("artifact_sha256", e.ArtifactSHA256); err != nil {
		return fmt.Errorf("plugin %q: %w", e.Name, err)
	}
	if e.KeyID == "" && e.Signature == "" {
		return nil
	}
	if e.KeyID == "" {
		return fmt.Errorf("plugin %q: signature requires key_id", e.Name)
	}
	if e.Signature == "" {
		return fmt.Errorf("plugin %q: key_id %q requires a signature", e.Name, e.KeyID)
	}
	raw, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil {
		return fmt.Errorf("plugin %q: signature is not valid base64: %w", e.Name, err)
	}
	if len(raw) != 64 {
		return fmt.Errorf("plugin %q: signature decoded to %d bytes, want 64", e.Name, len(raw))
	}
	return nil
}

func validateHash(field, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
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

// IsExternalSource 报告来源是否为需要验签的外部代码。
func IsExternalSource(source string) bool {
	return source == SourceWASM || source == SourceProcess
}

func validSource(source string) bool {
	switch source {
	case SourceBuiltin, SourceNative, SourceWASM, SourceProcess:
		return true
	default:
		return false
	}
}

// Descriptor 是验签所需的插件标识投影；plugin.Manifest 由调用方转换。
type Descriptor struct {
	Name    string
	Version string
	Source  string
}

// Validate 校验描述符。
func (d Descriptor) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return errors.New("plugin trust: descriptor name is required")
	}
	if strings.TrimSpace(d.Version) == "" {
		return fmt.Errorf("plugin trust: %s: version is required", d.Name)
	}
	if !validSource(d.Source) {
		return fmt.Errorf("plugin trust: %s: invalid source %q (builtin|native|wasm|process)", d.Name, d.Source)
	}
	return nil
}

// HashBytes 返回 SHA-256 的小写十六进制表示。
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// CanonicalManifest 返回 manifest 的规范化 JSON（jsonx 确定性编码）。
//
// manifest 可以是 plugin.Manifest、*plugin.Manifest 或任意可编码值；
// 同一份 manifest 在签名与验签两端必须使用同一种表示。
func CanonicalManifest(manifest any) ([]byte, error) {
	if manifest == nil {
		return nil, errors.New("plugin trust: nil manifest")
	}
	data, err := jsonx.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: encode manifest: %w", err)
	}
	return data, nil
}

// HashManifest 返回 manifest 规范化 JSON 的 SHA-256。
func HashManifest(manifest any) (string, error) {
	data, err := CanonicalManifest(manifest)
	if err != nil {
		return "", err
	}
	return HashBytes(data), nil
}
