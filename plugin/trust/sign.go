package trust

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// signaturePayload 是实际签名的规范化 JSON。
//
// domain 字段把签名与 lockfile/其他协议隔离开；manifest 与 artifact 的哈希
// 分别占一个字段，任何一方变化都会使签名失效。
type signaturePayload struct {
	Domain         string `json:"domain"`
	Name           string `json:"name"`
	Version        string `json:"version"`
	Source         string `json:"source"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

// Signer 使用 ed25519 私钥为插件条目签名。
type Signer struct {
	KeyID      string
	PrivateKey ed25519.PrivateKey
}

// NewSigner 构造 Signer 并校验密钥长度。
func NewSigner(keyID string, privateKey ed25519.PrivateKey) (*Signer, error) {
	if keyID == "" {
		return nil, errors.New("plugin trust: signer key id is required")
	}
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("plugin trust: private key is %d bytes, want %d", len(privateKey), ed25519.PrivateKeySize)
	}
	return &Signer{KeyID: keyID, PrivateKey: privateKey}, nil
}

// SignDescriptor 计算 manifest/artifact 哈希并返回带签名的 lockfile 条目。
//
// artifact 为 nil 表示没有独立制品（builtin/native）；外部插件必须提供制品，
// 否则返回错误。签名覆盖 desc 与两个哈希，调用方不能只签名哈希。
func (s *Signer) SignDescriptor(desc Descriptor, manifest any, artifact []byte) (Entry, error) {
	if s == nil {
		return Entry{}, errors.New("plugin trust: nil signer")
	}
	if err := desc.Validate(); err != nil {
		return Entry{}, err
	}
	manifestHash, err := HashManifest(manifest)
	if err != nil {
		return Entry{}, err
	}
	artifactHash := ""
	if artifact != nil {
		artifactHash = HashBytes(artifact)
	} else if IsExternalSource(desc.Source) {
		return Entry{}, fmt.Errorf("plugin trust: %s plugin %q requires an artifact to sign", desc.Source, desc.Name)
	}
	signature, err := s.Sign(desc, manifestHash, artifactHash)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		Name:           desc.Name,
		Version:        desc.Version,
		Source:         desc.Source,
		ManifestSHA256: manifestHash,
		ArtifactSHA256: artifactHash,
		KeyID:          s.KeyID,
		Signature:      signature,
	}, nil
}

// Sign 对 domain 分隔后的 payload 签名，返回 base64 签名。
func (s *Signer) Sign(desc Descriptor, manifestSHA256, artifactSHA256 string) (string, error) {
	if s == nil {
		return "", errors.New("plugin trust: nil signer")
	}
	if err := desc.Validate(); err != nil {
		return "", err
	}
	if err := validateHash("manifest_sha256", manifestSHA256); err != nil {
		return "", fmt.Errorf("plugin trust: %w", err)
	}
	if artifactSHA256 != "" {
		if err := validateHash("artifact_sha256", artifactSHA256); err != nil {
			return "", fmt.Errorf("plugin trust: %w", err)
		}
	}
	message, err := signatureMessage(desc, manifestSHA256, artifactSHA256)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(s.PrivateKey, message)), nil
}

func signatureMessage(desc Descriptor, manifestSHA256, artifactSHA256 string) ([]byte, error) {
	payload := signaturePayload{
		Domain:         SignatureDomain,
		Name:           desc.Name,
		Version:        desc.Version,
		Source:         desc.Source,
		ManifestSHA256: manifestSHA256,
		ArtifactSHA256: artifactSHA256,
	}
	data, err := jsonx.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("plugin trust: encode signature payload: %w", err)
	}
	return data, nil
}

// VerifyEntrySignature 只校验条目的签名与 key 状态，不比较 manifest/artifact
// 字节。pluginlint 用它对 lockfile 里的外部条目做离线校验。
func VerifyEntrySignature(entry Entry, trusted map[string]ed25519.PublicKey, revoked []string) error {
	if err := entry.validate(); err != nil {
		return fmt.Errorf("plugin trust: %w", err)
	}
	if !entry.Signed() {
		return fmt.Errorf("%w: %q", ErrUnsigned, entry.Name)
	}
	if slices.Contains(revoked, entry.KeyID) {
		return fmt.Errorf("%w: plugin %q uses key %q", ErrRevoked, entry.Name, entry.KeyID)
	}
	key, ok := trusted[entry.KeyID]
	if !ok {
		return fmt.Errorf("%w: plugin %q uses key %q", ErrUnknownKey, entry.Name, entry.KeyID)
	}
	if len(key) != ed25519.PublicKeySize {
		return fmt.Errorf("plugin trust: key %q is %d bytes, want %d", entry.KeyID, len(key), ed25519.PublicKeySize)
	}
	signature, err := base64.StdEncoding.DecodeString(entry.Signature)
	if err != nil {
		return fmt.Errorf("plugin trust: plugin %q: decode signature: %w", entry.Name, err)
	}
	desc := Descriptor{Name: entry.Name, Version: entry.Version, Source: entry.Source}
	message, err := signatureMessage(desc, entry.ManifestSHA256, entry.ArtifactSHA256)
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, signature) {
		return fmt.Errorf("plugin trust: plugin %q: signature verification failed for key %q", entry.Name, entry.KeyID)
	}
	return nil
}
