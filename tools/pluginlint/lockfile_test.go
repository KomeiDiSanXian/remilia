package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/builtin/all"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func writeFixture(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return dir
}

const builtinFixture = `package sample

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

const version = "1.2.3"

func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "sample",
			Version:     version,
			Description: "sample" + " plugin",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
			Deps:        []string{"permission", "acl@>=2.0.0"},
		},
	}
}
`

const wasmFixture = `package external

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       "weather",
			Version:    "1.0.0",
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceWASM,
			Isolation:  plugin.IsolationSandbox,
		},
	}
}
`

func TestScanManifestsRejectsProcessSource(t *testing.T) {
	dir := writeFixture(t, processFixture)
	_, err := ScanManifests(dir)
	if err == nil {
		t.Fatal("ScanManifests accepted process source")
	}
	if !strings.Contains(err.Error(), "process runtime not implemented (use wasm)") {
		t.Fatalf("error = %v, want unsupported runtime message", err)
	}
}

const processFixture = `package external

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: "v2",
			Name:       "legacy",
			Version:    "1.0.0",
			Scope:      plugin.ScopeNode,
			Source:     plugin.SourceProcess,
			Isolation:  plugin.IsolationProcess,
		},
	}
}
`

func TestScanManifests(t *testing.T) {
	dir := writeFixture(t, builtinFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("got %d manifests, want 1", len(infos))
	}
	m := infos[0].Manifest
	if m.Name != "sample" || m.Version != "1.2.3" || m.Source != plugin.SourceBuiltin ||
		m.Scope != plugin.ScopeAccount || m.Isolation != plugin.IsolationInProc {
		t.Fatalf("manifest = %+v", m)
	}
	if m.Description != "sample plugin" {
		t.Fatalf("description = %q", m.Description)
	}
	if len(m.Deps) != 2 || m.Deps[0] != "permission" || m.Deps[1] != "acl@>=2.0.0" {
		t.Fatalf("deps = %v", m.Deps)
	}
}

func TestScanManifestsCapabilities(t *testing.T) {
	src := strings.Replace(wasmFixture, `Isolation:  plugin.IsolationSandbox,`,
		`Isolation:  plugin.IsolationSandbox,
			Capabilities: []plugin.Capability{plugin.CapabilityState, "http"},`, 1)
	dir := writeFixture(t, src)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("infos = %v", infos)
	}
	m := infos[0].Manifest
	if len(m.Capabilities) != 2 || m.Capabilities[0] != plugin.CapabilityState || m.Capabilities[1] != plugin.CapabilityHTTP {
		t.Fatalf("capabilities = %v", m.Capabilities)
	}
	bad := strings.Replace(wasmFixture, `Isolation:  plugin.IsolationSandbox,`,
		`Isolation:  plugin.IsolationSandbox,
			Capabilities: []plugin.Capability{plugin.Capability("bogus")},`, 1)
	if _, err := ScanManifests(writeFixture(t, bad)); err == nil {
		t.Fatal("ScanManifests accepted unknown capability")
	}
}

func TestScanManifestsRejectsDynamicExpressions(t *testing.T) {
	src := strings.Replace(builtinFixture, `const version = "1.2.3"`, `var version = "1.2.3"`, 1)
	dir := writeFixture(t, src)
	_, err := ScanManifests(dir)
	if err == nil || !strings.Contains(err.Error(), "field Version") {
		t.Fatalf("ScanManifests error = %v, want actionable field Version error", err)
	}
}

func TestWriteAndCheckLockfile(t *testing.T) {
	dir := writeFixture(t, builtinFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	if err := WriteLockfile(lockPath, infos); err != nil {
		t.Fatalf("WriteLockfile: %v", err)
	}
	issues, err := CheckLockfile(lockPath, infos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("issues = %v, want none", issues)
	}
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	entry, ok := lock.Entry("sample")
	if !ok || entry.Version != "1.2.3" || entry.Source != "builtin" || entry.ArtifactSHA256 != "" {
		t.Fatalf("entry = %+v, ok=%v", entry, ok)
	}

	// 修改 manifest 版本后必须报告漂移，-write-lock 后恢复。
	driftDir := writeFixture(t, strings.Replace(builtinFixture, `const version = "1.2.3"`, `const version = "1.3.0"`, 1))
	driftInfos, err := ScanManifests(driftDir)
	if err != nil {
		t.Fatalf("ScanManifests drift: %v", err)
	}
	issues, err = CheckLockfile(lockPath, driftInfos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile drift: %v", err)
	}
	if !hasLockIssue(issues, "lockfile drift") {
		t.Fatalf("issues = %v, want lockfile drift", issues)
	}
	if err := WriteLockfile(lockPath, driftInfos); err != nil {
		t.Fatalf("WriteLockfile drift: %v", err)
	}
	issues, err = CheckLockfile(lockPath, driftInfos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile after rewrite: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("issues after rewrite = %v", issues)
	}
}

func TestCheckLockfileManifestHashMismatch(t *testing.T) {
	dir := writeFixture(t, builtinFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(trust.Entry{
		Name:           "sample",
		Version:        "1.2.3",
		Source:         "builtin",
		ManifestSHA256: trust.HashBytes([]byte("tampered")),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	issues, err := CheckLockfile(lockPath, infos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if !hasLockIssue(issues, "manifest hash mismatch") {
		t.Fatalf("issues = %v, want manifest hash mismatch", issues)
	}
}

func TestCheckLockfileStaleEntry(t *testing.T) {
	dir := writeFixture(t, builtinFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(trust.Entry{
		Name:           "removed",
		Version:        "1.0.0",
		Source:         "builtin",
		ManifestSHA256: trust.HashBytes([]byte("removed")),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	issues, err := CheckLockfile(lockPath, infos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if !hasLockIssue(issues, "stale lockfile entry") {
		t.Fatalf("issues = %v, want stale entry", issues)
	}
	if !hasLockIssue(issues, "missing lockfile entry") {
		t.Fatalf("issues = %v, want missing entry", issues)
	}
}

func TestUnsignedExternalPluginRejected(t *testing.T) {
	dir := writeFixture(t, wasmFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	err = WriteLockfile(lockPath, infos)
	if err == nil || !strings.Contains(err.Error(), "must be signed first") {
		t.Fatalf("WriteLockfile unsigned external = %v", err)
	}

	m := infos[0].Manifest
	hash, err := trust.HashManifest(m)
	if err != nil {
		t.Fatalf("HashManifest: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(trust.Entry{
		Name:           m.Name,
		Version:        m.Version,
		Source:         string(m.Source),
		ManifestSHA256: hash,
		ArtifactSHA256: trust.HashBytes([]byte("wasm")),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	issues, err := CheckLockfile(lockPath, infos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if !hasLockIssue(issues, "unsigned external plugin") {
		t.Fatalf("issues = %v, want unsigned external", issues)
	}
}

func TestSignedExternalPluginWithTrustConfig(t *testing.T) {
	dir := writeFixture(t, wasmFixture)
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	m := infos[0].Manifest
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signer, err := trust.NewSigner("deploy", priv)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	entry, err := signer.SignDescriptor(trust.Descriptor{
		Name:    m.Name,
		Version: m.Version,
		Source:  string(m.Source),
	}, m, []byte("wasm"))
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	cfg := &trust.Config{
		Keys:             []trust.Key{{ID: "deploy", PublicKey: base64Key(pub)}},
		Lockfile:         lockPath,
		RequireSignature: true,
	}
	issues, err := CheckLockfile(lockPath, infos, cfg)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("issues = %v, want none", issues)
	}

	// 撤销旧 key 后必须报错。
	cfg.Revoked = []string{"deploy"}
	issues, err = CheckLockfile(lockPath, infos, cfg)
	if err != nil {
		t.Fatalf("CheckLockfile revoked: %v", err)
	}
	if !hasLockIssue(issues, "revoked") {
		t.Fatalf("issues = %v, want revoked", issues)
	}
}

func TestLoadTrustConfigFromRemiliaConfig(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := `
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  trust:
    keys:
      - id: deploy
        public_key: ` + base64Key(pub) + `
    lockfile: plugin.lock
    require_signature: true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := LoadTrustConfig(path, "")
	if err != nil {
		t.Fatalf("LoadTrustConfig: %v", err)
	}
	if cfg.Lockfile != "plugin.lock" || !cfg.RequireSignature || len(cfg.Keys) != 1 {
		t.Fatalf("config = %+v", cfg)
	}

	standalone := filepath.Join(dir, "trust.yaml")
	body = "keys:\n  - id: deploy\n    public_key: " + base64Key(pub) + "\nlockfile: plugin.lock\n"
	if err := os.WriteFile(standalone, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile standalone: %v", err)
	}
	if _, err := LoadTrustConfig(standalone, ""); err != nil {
		t.Fatalf("LoadTrustConfig standalone: %v", err)
	}

	keysOnly := filepath.Join(dir, "keys-only.yaml")
	body = "keys:\n  - id: deploy\n    public_key: " + base64Key(pub) + "\n"
	if err := os.WriteFile(keysOnly, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile keys-only: %v", err)
	}
	cfg, err = LoadTrustConfig(keysOnly, "override.lock")
	if err != nil {
		t.Fatalf("LoadTrustConfig with -lockfile override: %v", err)
	}
	if cfg.Lockfile != "override.lock" {
		t.Fatalf("lockfile override = %q", cfg.Lockfile)
	}
	if _, err := LoadTrustConfig(standalone, "other.lock"); err == nil {
		t.Fatal("conflicting -lockfile and plugins.trust.lockfile should fail")
	}
}

// TestPluginLockMatchesRuntimeManifests 校验 pluginlint 的 AST 提取结果与真实
// 内置插件 factory 完全一致；仓库里的 plugin.lock 必须能通过同样的比较。
func TestPluginLockMatchesRuntimeManifests(t *testing.T) {
	root := filepath.Join("..", "..")
	infos, err := ScanManifests(filepath.Join(root, "builtin"))
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	scanned := make(map[string]plugin.Manifest, len(infos))
	for _, info := range infos {
		scanned[info.Manifest.Name] = info.Manifest
	}
	factories := all.Factories()
	if len(scanned) != len(factories) {
		t.Fatalf("scanned %d manifests, runtime has %d factories", len(scanned), len(factories))
	}
	for _, factory := range factories {
		d := factory()
		m := d.Manifest
		got, ok := scanned[m.Name]
		if !ok {
			t.Fatalf("runtime plugin %q not found by pluginlint", m.Name)
		}
		if got.Version != m.Version || got.Source != m.Source || got.Scope != m.Scope || got.Isolation != m.Isolation {
			t.Fatalf("manifest drift for %q: scanned=%+v runtime=%+v", m.Name, got, m)
		}
		scannedHash, err := trust.HashManifest(got)
		if err != nil {
			t.Fatalf("HashManifest(%s): %v", m.Name, err)
		}
		runtimeHash, err := trust.HashManifest(m)
		if err != nil {
			t.Fatalf("HashManifest(%s): %v", m.Name, err)
		}
		if scannedHash != runtimeHash {
			t.Fatalf("manifest hash mismatch for %q: scanned=%s runtime=%s", m.Name, scannedHash, runtimeHash)
		}
	}

	lock, err := trust.LoadLockfile(filepath.Join(root, "plugin.lock"))
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	issues, err := CheckLockfile(filepath.Join(root, "plugin.lock"), infos, nil)
	if err != nil {
		t.Fatalf("CheckLockfile: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("plugin.lock issues = %v", issues)
	}
	if len(lock.Entries) != len(factories) {
		t.Fatalf("plugin.lock has %d entries, want %d", len(lock.Entries), len(factories))
	}
}

func hasLockIssue(issues []LockIssue, substr string) bool {
	for _, issue := range issues {
		if strings.Contains(issue.Message, substr) || strings.Contains(issue.String(), substr) {
			return true
		}
	}
	return false
}

func base64Key(pub ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(pub)
}
