package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := jsonx.MarshalIndent(value)
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func testManifest() plugin.Manifest {
	return plugin.Manifest{
		APIVersion: "v2",
		Name:       "weather",
		Version:    "1.0.0",
		Scope:      plugin.ScopeAccount,
		Source:     plugin.SourceWASM,
		Isolation:  plugin.IsolationSandbox,
	}
}

func TestKeygenWritesUsableKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", path, "-id", "test-key"}); err != nil {
		t.Fatalf("runKeygen: %v", err)
	}
	key, err := loadKeyFile(path)
	if err != nil {
		t.Fatalf("loadKeyFile: %v", err)
	}
	if key.KeyID != "test-key" || key.Algorithm != "ed25519" {
		t.Fatalf("key = %+v", key)
	}
	if _, err := decodePrivateKey(key.PrivateKey); err != nil {
		t.Fatalf("private key: %v", err)
	}
	if _, err := decodePublicKey(key.PublicKey); err != nil {
		t.Fatalf("public key: %v", err)
	}

	defaultPath := filepath.Join(dir, "default-key.json")
	if err := runKeygen([]string{"-out", defaultPath}); err != nil {
		t.Fatalf("runKeygen default id: %v", err)
	}
	def, err := loadKeyFile(defaultPath)
	if err != nil {
		t.Fatalf("loadKeyFile default: %v", err)
	}
	if !strings.HasPrefix(def.KeyID, "ed25519-") {
		t.Fatalf("default key id = %q", def.KeyID)
	}
	if err := runKeygen([]string{}); err == nil {
		t.Fatal("keygen without -out should fail")
	}
}

func TestSignAndVerifyExternalPlugin(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", keyPath, "-id", "deploy"}); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, testManifest())
	artifactPath := filepath.Join(dir, "plugin.wasm")
	if err := os.WriteFile(artifactPath, []byte("wasm-v1"), 0o600); err != nil {
		t.Fatalf("WriteFile artifact: %v", err)
	}
	lockPath := filepath.Join(dir, "plugin.lock")
	opts := signOptions{KeyPath: keyPath, ManifestPath: manifestPath, ArtifactPath: artifactPath, LockfilePath: lockPath}
	if err := signPlugin(opts); err != nil {
		t.Fatalf("signPlugin: %v", err)
	}
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	entry, ok := lock.Entry("weather")
	if !ok || !entry.Signed() || entry.KeyID != "deploy" {
		t.Fatalf("entry = %+v, ok=%v", entry, ok)
	}
	verify := verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath},
	}
	if err := verifyPlugin(verify); err != nil {
		t.Fatalf("verifyPlugin: %v", err)
	}

	tamperedArtifact := filepath.Join(dir, "tampered.wasm")
	if err := os.WriteFile(tamperedArtifact, []byte("wasm-v2"), 0o600); err != nil {
		t.Fatalf("WriteFile tampered artifact: %v", err)
	}
	verify.ArtifactPath = tamperedArtifact
	err = verifyPlugin(verify)
	if err == nil || !strings.Contains(err.Error(), "artifact hash mismatch") {
		t.Fatalf("tampered artifact = %v", err)
	}

	tamperedManifest := testManifest()
	tamperedManifest.Version = "1.0.1"
	tamperedPath := filepath.Join(dir, "tampered-manifest.json")
	writeJSON(t, tamperedPath, tamperedManifest)
	verify.ArtifactPath = artifactPath
	verify.ManifestPath = tamperedPath
	err = verifyPlugin(verify)
	if err == nil || !strings.Contains(err.Error(), "version drift") {
		t.Fatalf("tampered manifest = %v", err)
	}
}

func TestVerifyRejectsUnknownAndRevokedKeys(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", keyPath, "-id", "deploy"}); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, testManifest())
	artifactPath := filepath.Join(dir, "plugin.wasm")
	if err := os.WriteFile(artifactPath, []byte("wasm"), 0o600); err != nil {
		t.Fatalf("WriteFile artifact: %v", err)
	}
	lockPath := filepath.Join(dir, "plugin.lock")
	if err := signPlugin(signOptions{KeyPath: keyPath, ManifestPath: manifestPath, ArtifactPath: artifactPath, LockfilePath: lockPath}); err != nil {
		t.Fatalf("signPlugin: %v", err)
	}

	otherPath := filepath.Join(dir, "other.json")
	if err := runKeygen([]string{"-out", otherPath, "-id", "other"}); err != nil {
		t.Fatalf("keygen other: %v", err)
	}
	base := verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{otherPath},
	}
	if err := verifyPlugin(base); !errors.Is(err, trust.ErrUnknownKey) {
		t.Fatalf("unknown key = %v, want ErrUnknownKey", err)
	}
	base.KeyPaths = stringList{keyPath}
	base.Revoked = stringList{"deploy"}
	if err := verifyPlugin(base); !errors.Is(err, trust.ErrRevoked) {
		t.Fatalf("revoked key = %v, want ErrRevoked", err)
	}
}

func TestVerifyRejectsUnsignedEntry(t *testing.T) {
	manifest := testManifest()
	hash, err := trust.HashManifest(manifest)
	if err != nil {
		t.Fatalf("HashManifest: %v", err)
	}
	lock := trust.NewLockfile()
	entry := trust.Entry{
		Name:           manifest.Name,
		Version:        manifest.Version,
		Source:         string(manifest.Source),
		ManifestSHA256: hash,
		ArtifactSHA256: trust.HashBytes([]byte("wasm")),
	}
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set: %v", err)
	}
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "plugin.lock")
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, manifest)
	artifactPath := filepath.Join(dir, "plugin.wasm")
	if err := os.WriteFile(artifactPath, []byte("wasm"), 0o600); err != nil {
		t.Fatalf("WriteFile artifact: %v", err)
	}
	keyPath := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", keyPath}); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	err = verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath},
	})
	if !errors.Is(err, trust.ErrUnsigned) {
		t.Fatalf("unsigned entry = %v, want ErrUnsigned", err)
	}
}

func TestSignBuiltinWithoutArtifact(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.json")
	if err := runKeygen([]string{"-out", keyPath, "-id", "k"}); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	manifest := testManifest()
	manifest.Source = plugin.SourceBuiltin
	manifest.Isolation = plugin.IsolationInProc
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, manifest)
	lockPath := filepath.Join(dir, "plugin.lock")
	if err := signPlugin(signOptions{KeyPath: keyPath, ManifestPath: manifestPath, LockfilePath: lockPath}); err != nil {
		t.Fatalf("signPlugin builtin: %v", err)
	}
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	entry, ok := lock.Entry(manifest.Name)
	if !ok || entry.ArtifactSHA256 != "" {
		t.Fatalf("builtin entry = %+v, ok=%v", entry, ok)
	}
	if err := verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		KeyPaths:     stringList{keyPath},
	}); err != nil {
		t.Fatalf("verifyPlugin builtin: %v", err)
	}
}
