package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func writeManifestJSONProject(t *testing.T, manifest plugin.Manifest, extraFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	data, err := encodeJSON(manifest)
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range extraFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func wasmManifestForLint(name string) plugin.Manifest {
	var m plugin.Manifest
	m.APIVersion = "v2"
	m.Name = name
	m.Version = "1.0.0"
	m.Scope = plugin.ScopeAccount
	m.Source = plugin.SourceWASM
	m.Isolation = plugin.IsolationSandbox
	m.Capabilities = []plugin.Capability{plugin.CapabilityConfig}
	return m
}

func TestPluginlintScansManifestJSONAndVerifiesSignature(t *testing.T) {
	manifest := wasmManifestForLint("json-plugin")
	dir := writeManifestJSONProject(t, manifest, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	})
	infos, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests: %v", err)
	}
	if len(infos) != 1 || infos[0].Manifest.Name != "json-plugin" || infos[0].Manifest.Source != plugin.SourceWASM {
		t.Fatalf("infos = %+v", infos)
	}
	if infos[0].Pos.Filename == "" || !strings.HasSuffix(filepath.ToSlash(infos[0].Pos.Filename), "/manifest.json") {
		t.Fatalf("manifest json position = %+v", infos[0].Pos)
	}
	if findings, err := LintDir(dir); err != nil || len(findings) != 0 {
		t.Fatalf("LintDir findings=%v err=%v", findings, err)
	}
	// 未签名 lockfile 必须失败。
	lockPath := filepath.Join(t.TempDir(), "plugin.lock")
	if err := WriteLockfile(lockPath, infos); err == nil || !strings.Contains(err.Error(), "must be signed first") {
		t.Fatalf("WriteLockfile unsigned external = %v", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := trust.NewSigner("deploy", priv)
	if err != nil {
		t.Fatal(err)
	}
	artifact := []byte("\x00asm\x01\x00\x00\x00")
	entry, err := signer.SignDescriptor(trust.Descriptor{Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source)}, manifest, artifact)
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatal(err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatal(err)
	}
	cfg := &trust.Config{
		Keys:             []trust.Key{{ID: "deploy", PublicKey: base64.StdEncoding.EncodeToString(pub)}},
		Lockfile:         lockPath,
		RequireSignature: true,
	}
	issues, err := CheckLockfile(lockPath, infos, cfg)
	if err != nil || len(issues) != 0 {
		t.Fatalf("CheckLockfile issues=%v err=%v, want clean", issues, err)
	}
	// 篡改 manifest.json version → 漂移/哈希不匹配并失败。
	manifest.Version = "1.1.0"
	if err := writeManifestJSONFile(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		t.Fatal(err)
	}
	tampered, err := ScanManifests(dir)
	if err != nil {
		t.Fatalf("ScanManifests tampered: %v", err)
	}
	issues, err = CheckLockfile(lockPath, tampered, cfg)
	if err != nil {
		t.Fatalf("CheckLockfile tampered: %v", err)
	}
	if !hasLockIssue(issues, "lockfile drift") || !hasLockIssue(issues, "manifest hash mismatch") {
		t.Fatalf("tampered issues = %v", issues)
	}
	// 撤销 key 必须失败。
	cfg.Revoked = []string{"deploy"}
	issues, err = CheckLockfile(lockPath, infos, cfg)
	if err != nil {
		t.Fatalf("CheckLockfile revoked: %v", err)
	}
	if !hasLockIssue(issues, "revoked") {
		t.Fatalf("revoked issues = %v", issues)
	}
}

func TestPluginlintIgnoresGenericManifestJSONAndRejectsInvalidPluginManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"name":"not-a-plugin-manifest"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	infos, err := ScanManifests(dir)
	if err != nil || len(infos) != 0 {
		t.Fatalf("generic manifest.json infos=%v err=%v, want ignored", infos, err)
	}
	bad := wasmManifestForLint("bad-json")
	bad.Source = plugin.SourceKind("process")
	bad.Isolation = plugin.Isolation("process")
	badDir := writeManifestJSONProject(t, bad, nil)
	if _, err := ScanManifests(badDir); err == nil || !strings.Contains(err.Error(), "process runtime not implemented") {
		t.Fatalf("process manifest.json error = %v", err)
	}
	invalidPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(invalidPath, []byte(`{"api_version":"v2"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanManifests(filepath.Dir(invalidPath)); err == nil {
		t.Fatal("invalid manifest.json accepted")
	}
}
