package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// materialized 是已下载、解包并通过 manifest/制品/签名校验的候选版本。
type materialized struct {
	candidate     *candidate
	manifest      plugin.Manifest
	manifestBytes []byte
	entry         trust.Entry
	wasmBytes     []byte
	wasmSum       string
	wasmSize      int64
}

func (m *Manager) materialize(ctx context.Context, stageDir string, cand *candidate) (*materialized, error) {
	if cand == nil {
		return nil, errors.New("plugin pkgmgr: nil candidate")
	}
	entry := cand.pv.entry
	desc := trust.Descriptor{Name: cand.pkgName, Version: entry.Version, Source: trust.SourceWASM}
	manifestData, err := m.tr.readRef(ctx, cand.source, cand.base, entry.Manifest, m.cfg.MaxIndexBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin %q version %s: fetch manifest: %w", cand.pkgName, entry.Version, err)
	}
	manifest, err := parseRegistryManifest(manifestData, cand.pkgName, entry.Version)
	if err != nil {
		return nil, err
	}
	manifestHash, err := trust.HashManifest(manifest)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: hash manifest: %w", cand.pkgName, err)
	}
	if manifestHash != entry.ManifestSHA256 {
		return nil, fmt.Errorf("%w: plugin %q version %s manifest hash mismatch: index=%s actual=%s",
			ErrIntegrity, cand.pkgName, entry.Version, entry.ManifestSHA256, manifestHash)
	}
	// 确认运行期 external_plugins 重建的 manifest 与签名版本一致。
	runtimeManifest := RuntimeManifest(ExternalPlugin{
		Name:               cand.pkgName,
		Version:            entry.Version,
		Scope:              string(manifest.Scope),
		Capabilities:       capabilityNames(manifest.Capabilities),
		StateSchemaVersion: manifest.StateSchemaVersion,
	})
	runtimeHash, err := trust.HashManifest(runtimeManifest)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: hash runtime manifest: %w", cand.pkgName, err)
	}
	if runtimeHash != entry.ManifestSHA256 {
		return nil, fmt.Errorf("%w: plugin %q manifest cannot be represented by external_plugins config (runtime hash %s, signed %s)",
			ErrIntegrity, cand.pkgName, runtimeHash, entry.ManifestSHA256)
	}

	kind, err := artifactKind(entry.Artifact)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedArtifact, err)
	}
	downloadPath := filepath.Join(stageDir, "artifact.download")
	downloadSum, downloadSize, err := m.tr.downloadRef(ctx, cand.source, cand.base, entry.Artifact, downloadPath, m.cfg.MaxArtifactBytes)
	if err != nil {
		return nil, fmt.Errorf("plugin %q version %s: fetch artifact: %w", cand.pkgName, entry.Version, err)
	}
	_ = downloadSize
	wasmPath := downloadPath
	var wasmSum string
	var wasmSize int64
	switch kind {
	case artifactWASM:
		if downloadSum != entry.ArtifactSHA256 {
			return nil, fmt.Errorf("%w: plugin %q version %s artifact checksum mismatch: index=%s downloaded=%s",
				ErrIntegrity, cand.pkgName, entry.Version, entry.ArtifactSHA256, downloadSum)
		}
		wasmSum, wasmSize = downloadSum, downloadSize
	case artifactZip, artifactTarGz:
		if downloadSum != entry.ArchiveSHA256 {
			return nil, fmt.Errorf("%w: plugin %q version %s archive checksum mismatch: index=%s downloaded=%s",
				ErrIntegrity, cand.pkgName, entry.Version, entry.ArchiveSHA256, downloadSum)
		}
		wasmPath = filepath.Join(stageDir, "artifact.wasm")
		res, err := extractArtifact(downloadPath, kind, wasmPath, defaultExtractLimits(m.cfg))
		if err != nil {
			return nil, fmt.Errorf("plugin %q version %s: %w", cand.pkgName, entry.Version, err)
		}
		if res.WasmSHA256 != entry.ArtifactSHA256 {
			return nil, fmt.Errorf("%w: plugin %q version %s extracted wasm checksum mismatch: index=%s extracted=%s",
				ErrIntegrity, cand.pkgName, entry.Version, entry.ArtifactSHA256, res.WasmSHA256)
		}
		wasmSum, wasmSize = res.WasmSHA256, res.WasmSize
		if len(res.ManifestBytes) > 0 {
			archivedManifest, err := parseRegistryManifest(res.ManifestBytes, cand.pkgName, entry.Version)
			if err != nil {
				return nil, fmt.Errorf("plugin %q archive manifest.json: %w", cand.pkgName, err)
			}
			archivedHash, err := trust.HashManifest(archivedManifest)
			if err != nil {
				return nil, fmt.Errorf("plugin %q: hash archive manifest: %w", cand.pkgName, err)
			}
			if archivedHash != entry.ManifestSHA256 {
				return nil, fmt.Errorf("%w: plugin %q archive manifest.json hash mismatch: index=%s archived=%s",
					ErrIntegrity, cand.pkgName, entry.ManifestSHA256, archivedHash)
			}
		}
	default:
		return nil, fmt.Errorf("%w: unsupported artifact format", ErrUnsupportedArtifact)
	}
	info, err := os.Stat(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: staged wasm: %w", cand.pkgName, err)
	}
	if info.Size() > m.cfg.MaxArtifactBytes {
		return nil, fmt.Errorf("%w: plugin %q wasm is %d bytes, limit %d", ErrLimitExceeded, cand.pkgName, info.Size(), m.cfg.MaxArtifactBytes)
	}
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: read staged wasm: %w", cand.pkgName, err)
	}
	if int64(len(wasmBytes)) > m.cfg.MaxArtifactBytes {
		return nil, fmt.Errorf("%w: plugin %q wasm exceeds %d bytes", ErrLimitExceeded, cand.pkgName, m.cfg.MaxArtifactBytes)
	}
	actualSum := trust.HashBytes(wasmBytes)
	if actualSum != entry.ArtifactSHA256 {
		return nil, fmt.Errorf("%w: plugin %q wasm checksum mismatch: index=%s actual=%s",
			ErrIntegrity, cand.pkgName, entry.ArtifactSHA256, actualSum)
	}
	lockEntry := trust.Entry{
		Name:           cand.pkgName,
		Version:        entry.Version,
		Source:         entry.Source,
		ManifestSHA256: entry.ManifestSHA256,
		ArtifactSHA256: entry.ArtifactSHA256,
		KeyID:          entry.KeyID,
		Signature:      strings.TrimSpace(entry.Signature),
	}
	tempLock, err := m.loadLockOrNew()
	if err != nil {
		return nil, err
	}
	if err := tempLock.Set(lockEntry); err != nil {
		return nil, fmt.Errorf("%w: invalid candidate lockfile entry: %v", ErrIntegrity, err)
	}
	policy, err := m.policyForLock(tempLock)
	if err != nil {
		return nil, err
	}
	if err := policy.VerifyDescriptor(desc, manifest, wasmBytes); err != nil {
		return nil, fmt.Errorf("%w: plugin %q version %s trust verification failed: %w",
			ErrIntegrity, cand.pkgName, entry.Version, err)
	}
	prevHash, err := trust.HashManifest(runtimeManifest)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: verify runtime manifest hash: %w", cand.pkgName, err)
	}
	if prevHash != entry.ManifestSHA256 {
		return nil, fmt.Errorf("%w: plugin %q runtime manifest hash changed", ErrIntegrity, cand.pkgName)
	}
	canonical, err := canonicalManifestBytes(manifest)
	if err != nil {
		return nil, err
	}
	return &materialized{
		candidate:     cand,
		manifest:      manifest,
		manifestBytes: canonical,
		entry:         lockEntry,
		wasmBytes:     wasmBytes,
		wasmSum:       wasmSum,
		wasmSize:      wasmSize,
	}, nil
}

func parseRegistryManifest(data []byte, pkgName, expectedVersion string) (manifest plugin.Manifest, err error) {
	if err := jsonx.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("%w: plugin %q manifest decode: %v", ErrIntegrity, pkgName, err)
	}
	if err := manifest.Validate(); err != nil {
		return manifest, fmt.Errorf("%w: plugin %q manifest invalid: %v", ErrIntegrity, pkgName, err)
	}
	switch {
	case manifest.APIVersion != plugin.APIVersion:
		return manifest, fmt.Errorf("%w: plugin %q manifest api_version %q, want %s", ErrIntegrity, pkgName, manifest.APIVersion, plugin.APIVersion)
	case manifest.Source != plugin.SourceWASM:
		return manifest, fmt.Errorf("%w: plugin %q manifest source %q, want wasm", ErrIntegrity, pkgName, manifest.Source)
	case manifest.Isolation != plugin.IsolationSandbox:
		return manifest, fmt.Errorf("%w: plugin %q manifest isolation %q, want sandbox", ErrIntegrity, pkgName, manifest.Isolation)
	case manifest.Name != pkgName:
		return manifest, fmt.Errorf("%w: plugin %q manifest name %q mismatch", ErrIntegrity, pkgName, manifest.Name)
	case manifest.Version != expectedVersion:
		return manifest, fmt.Errorf("%w: plugin %q manifest version %q does not match index version %q",
			ErrIntegrity, pkgName, manifest.Version, expectedVersion)
	case manifest.Description != "" || len(manifest.Deps) > 0 || len(manifest.OptionalDeps) > 0:
		return manifest, fmt.Errorf("%w: plugin %q manifest contains fields not representable by external_plugins (description/deps/optional_deps)",
			ErrIntegrity, pkgName)
	}
	return manifest, nil
}

func canonicalManifestBytes(manifest plugin.Manifest) ([]byte, error) {
	data, err := jsonx.MarshalIndent(manifest)
	if err != nil {
		return nil, fmt.Errorf("plugin pkgmgr: encode manifest: %w", err)
	}
	return append(data, '\n'), nil
}

// policyForLock 使用配置的受信任公钥/撤销列表与给定 lockfile 构造策略。
func (m *Manager) policyForLock(lock *trust.Lockfile) (*trust.Policy, error) {
	if err := m.trustCfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: plugins.trust: %v", ErrInvalidConfig, err)
	}
	if strings.TrimSpace(m.trustCfg.Lockfile) == "" {
		return nil, fmt.Errorf("%w: plugins.trust.lockfile is required for plugin installation and verification", ErrInvalidConfig)
	}
	keys, err := m.trustCfg.TrustedKeys()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	revoked := make([]string, 0, len(m.trustCfg.Revoked))
	for _, id := range m.trustCfg.Revoked {
		revoked = append(revoked, strings.TrimSpace(id))
	}
	policy := &trust.Policy{
		TrustedKeys:          keys,
		RevokedKeys:          revoked,
		RequireSignature:     m.trustCfg.RequireSignature,
		AllowUnsignedBuiltin: true,
		Lockfile:             lock,
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("%w: plugins.trust: %v", ErrInvalidConfig, err)
	}
	return policy, nil
}

func (m *Manager) lockfilePath() (string, error) {
	path := strings.TrimSpace(m.trustCfg.Lockfile)
	if path == "" {
		return "", fmt.Errorf("%w: plugins.trust.lockfile is required", ErrInvalidConfig)
	}
	return filepath.Clean(path), nil
}

func (m *Manager) loadLockOrNew() (*trust.Lockfile, error) {
	path, err := m.lockfilePath()
	if err != nil {
		return nil, err
	}
	lock, err := trust.LoadLockfile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return trust.NewLockfile(), nil
		}
		return nil, fmt.Errorf("plugin pkgmgr: load lockfile %s: %w", path, err)
	}
	return lock, nil
}

func removeLockEntry(lock *trust.Lockfile, name string) bool {
	if lock == nil {
		return false
	}
	for i, entry := range lock.Entries {
		if entry.Name == name {
			lock.Entries = append(lock.Entries[:i], lock.Entries[i+1:]...)
			return true
		}
	}
	return false
}

func lockEntriesEqual(a, b trust.Entry) bool {
	return a.Name == b.Name && a.Version == b.Version && a.Source == b.Source &&
		a.ManifestSHA256 == b.ManifestSHA256 && a.ArtifactSHA256 == b.ArtifactSHA256 &&
		a.KeyID == b.KeyID && a.Signature == b.Signature
}
