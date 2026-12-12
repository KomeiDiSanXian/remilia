package trust

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Policy 是运行期信任策略。
//
// TrustedKeys 按 key id 索引；RevokedKeys 中的 key 即使仍在 TrustedKeys 中
// 也会被拒绝（撤销优先）。Lockfile 为 nil 时只能放行 builtin/native。
type Policy struct {
	TrustedKeys          map[string]ed25519.PublicKey
	RevokedKeys          []string
	RequireSignature     bool
	AllowUnsignedBuiltin bool
	Lockfile             *Lockfile
}

// Validate 校验策略自身的一致性。
func (p *Policy) Validate() error {
	if p == nil {
		return ErrNoPolicy
	}
	for id, key := range p.TrustedKeys {
		if strings.TrimSpace(id) == "" {
			return errors.New("plugin trust: trusted key id is empty")
		}
		if len(key) != ed25519.PublicKeySize {
			return fmt.Errorf("plugin trust: trusted key %q is %d bytes, want %d", id, len(key), ed25519.PublicKeySize)
		}
	}
	for _, id := range p.RevokedKeys {
		if strings.TrimSpace(id) == "" {
			return errors.New("plugin trust: revoked key id is empty")
		}
	}
	if p.RequireSignature && len(p.TrustedKeys) == 0 {
		return errors.New("plugin trust: require_signature is enabled but no trusted keys are configured")
	}
	if p.RequireSignature && p.Lockfile == nil {
		return fmt.Errorf("%w (require_signature is enabled)", ErrNoLockfile)
	}
	if p.Lockfile != nil {
		if err := p.Lockfile.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Revoked 报告 key id 是否被撤销。
func (p *Policy) Revoked(keyID string) bool {
	return p != nil && slices.Contains(p.RevokedKeys, keyID)
}

// VerifyDescriptor 校验一个插件描述是否满足信任策略。
//
// builtin/native 由构建过程信任：AllowUnsignedBuiltin 为 true 时允许没有
// lockfile 条目；如果条目存在，仍然校验 manifest/artifact 哈希以检测漂移。
// wasm/process 必须有 lockfile 条目；RequireSignature 为 true 时必须有签名。
// 只要条目携带签名就一定会验签，未知 key 与被撤销的 key 一律拒绝。
func (p *Policy) VerifyDescriptor(desc Descriptor, manifest any, artifact []byte) error {
	if p == nil {
		return ErrNoPolicy
	}
	if err := desc.Validate(); err != nil {
		return err
	}
	external := IsExternalSource(desc.Source)
	if p.Lockfile == nil {
		if !external && p.AllowUnsignedBuiltin {
			return nil
		}
		return fmt.Errorf("%w: cannot verify plugin %q (source %s)", ErrNoLockfile, desc.Name, desc.Source)
	}
	manifestHash, err := HashManifest(manifest)
	if err != nil {
		return err
	}
	entry, ok := p.Lockfile.Entry(desc.Name)
	if !ok {
		if !external && p.AllowUnsignedBuiltin {
			return nil
		}
		return fmt.Errorf("plugin trust: plugin %q is missing from lockfile %s", desc.Name, lockfileRef(p.Lockfile))
	}
	if entry.Version != desc.Version {
		return fmt.Errorf("plugin trust: plugin %q version drift: manifest=%s lockfile=%s", desc.Name, desc.Version, entry.Version)
	}
	if entry.Source != desc.Source {
		return fmt.Errorf("plugin trust: plugin %q source drift: manifest=%s lockfile=%s", desc.Name, desc.Source, entry.Source)
	}
	if entry.ManifestSHA256 != manifestHash {
		return fmt.Errorf("plugin trust: plugin %q manifest hash mismatch: lockfile=%s actual=%s", desc.Name, entry.ManifestSHA256, manifestHash)
	}
	if artifact != nil {
		actual := HashBytes(artifact)
		if entry.ArtifactSHA256 == "" {
			return fmt.Errorf("plugin trust: plugin %q lockfile has no artifact hash", desc.Name)
		}
		if actual != entry.ArtifactSHA256 {
			return fmt.Errorf("plugin trust: plugin %q artifact hash mismatch: lockfile=%s actual=%s", desc.Name, entry.ArtifactSHA256, actual)
		}
	}
	if external {
		if entry.ArtifactSHA256 == "" {
			return fmt.Errorf("plugin trust: plugin %q (%s) lockfile is missing artifact_sha256", desc.Name, desc.Source)
		}
		if !entry.Signed() {
			if p.RequireSignature {
				return fmt.Errorf("%w: plugin %q (source %s)", ErrUnsigned, desc.Name, desc.Source)
			}
			return nil
		}
		return VerifyEntrySignature(entry, p.TrustedKeys, p.RevokedKeys)
	}
	// builtin/native：没有签名条目直接放行（构建期信任）；有签名则验签。
	if !entry.Signed() {
		if !p.AllowUnsignedBuiltin {
			return fmt.Errorf("%w: builtin/native entry %q", ErrUnsigned, desc.Name)
		}
		return nil
	}
	return VerifyEntrySignature(entry, p.TrustedKeys, p.RevokedKeys)
}

func lockfileRef(lock *Lockfile) string {
	if lock == nil {
		return "(nil)"
	}
	return fmt.Sprintf("schema %d", lock.Schema)
}

// Key 是配置中的一个可信公钥。
type Key struct {
	ID        string `yaml:"id" json:"id"`
	PublicKey string `yaml:"public_key" json:"public_key"`
}

// Config 是 plugins.trust 的配置 schema。
type Config struct {
	// Keys 是可信公钥；轮换期间可以同时保留新旧两把。
	Keys []Key `yaml:"keys"`
	// Revoked 是已撤销的 key id；撤销优先于 Keys。
	Revoked []string `yaml:"revoked"`
	// Lockfile 是插件锁文件路径（相对进程工作目录）。
	Lockfile string `yaml:"lockfile"`
	// RequireSignature 要求所有外部插件（wasm/process）必须签名。
	RequireSignature bool `yaml:"require_signature"`
}

// Enabled 报告是否配置了任何信任策略。
func (c Config) Enabled() bool {
	return len(c.Keys) > 0 || len(c.Revoked) > 0 || c.Lockfile != "" || c.RequireSignature
}

// Validate 校验 key 编码、重复 id 与 require_signature 的前置条件。
func (c Config) Validate() error {
	seen := make(map[string]struct{}, len(c.Keys))
	for i, key := range c.Keys {
		id := strings.TrimSpace(key.ID)
		if id == "" {
			return fmt.Errorf("plugin trust: keys[%d]: id is required", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("plugin trust: duplicate trusted key id %q", id)
		}
		seen[id] = struct{}{}
		if _, err := decodePublicKey(key.PublicKey); err != nil {
			return fmt.Errorf("plugin trust: key %q: %w", id, err)
		}
	}
	revoked := make(map[string]struct{}, len(c.Revoked))
	for i, id := range c.Revoked {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return fmt.Errorf("plugin trust: revoked[%d]: key id is required", i)
		}
		if _, dup := revoked[trimmed]; dup {
			return fmt.Errorf("plugin trust: duplicate revoked key id %q", trimmed)
		}
		revoked[trimmed] = struct{}{}
	}
	if c.RequireSignature {
		if strings.TrimSpace(c.Lockfile) == "" {
			return errors.New("plugin trust: lockfile is required when require_signature is enabled")
		}
		if len(c.Keys) == 0 {
			return errors.New("plugin trust: at least one trusted key is required when require_signature is enabled")
		}
	}
	if strings.TrimSpace(c.Lockfile) == "" && (len(c.Keys) > 0 || len(c.Revoked) > 0) {
		return errors.New("plugin trust: lockfile is required when keys or revoked keys are configured")
	}
	return nil
}

// TrustedKeys 解析配置中的公钥。
func (c Config) TrustedKeys() (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(c.Keys))
	for _, key := range c.Keys {
		pub, err := decodePublicKey(key.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("plugin trust: key %q: %w", key.ID, err)
		}
		out[strings.TrimSpace(key.ID)] = pub
	}
	return out, nil
}

// Policy 加载 lockfile 并构造运行期策略；未配置时返回 (nil, nil)。
func (c Config) Policy() (*Policy, error) {
	if !c.Enabled() {
		return nil, nil
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.Lockfile) == "" {
		return nil, fmt.Errorf("%w: plugins.trust.lockfile is required", ErrNoLockfile)
	}
	keys, err := c.TrustedKeys()
	if err != nil {
		return nil, err
	}
	lock, err := LoadLockfile(c.Lockfile)
	if err != nil {
		return nil, err
	}
	revoked := make([]string, 0, len(c.Revoked))
	for _, id := range c.Revoked {
		revoked = append(revoked, strings.TrimSpace(id))
	}
	p := &Policy{
		TrustedKeys:          keys,
		RevokedKeys:          revoked,
		RequireSignature:     c.RequireSignature,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// LoadConfig 读取独立的信任策略 YAML 文件。
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("plugin trust: read config %s: %w", path, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("plugin trust: config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodePublicKey(encoded string) (ed25519.PublicKey, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, errors.New("public_key is required")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("public_key is not valid base64: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public_key decoded to %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}
