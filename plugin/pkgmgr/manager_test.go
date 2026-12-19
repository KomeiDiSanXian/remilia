package pkgmgr

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm"
)

func TestInstallFromLocalRegistryStagesAtomicallyAndLoads(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	wasmBytes := minimalWasm("v1")
	reg.addWasm(env.key, "weather", "1.0.0", "", "stable", wasmBytes)

	mgr := env.manager()
	result, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if result.Status != "installed" || !result.Changed || result.Version != "1.0.0" || result.Registry != "local" {
		t.Fatalf("result = %+v", result)
	}
	artifactPath := ManagedArtifactPath(env.installDir, "weather")
	assertBytesEqual(t, "installed artifact", readTestFile(t, artifactPath), wasmBytes)
	manifestPath := ManagedManifestPath(env.installDir, "weather")
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("manifest not installed: %v", err)
	}
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 {
		t.Fatalf("external plugins = %+v", entries)
	}
	wantPath := normalizePathForConfig(artifactPath)
	if entries[0].Name != "weather" || entries[0].Version != "1.0.0" || entries[0].Path != wantPath || entries[0].Scope != "account" {
		t.Fatalf("config entry = %+v (want path %s)", entries[0], wantPath)
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	lockEntry, ok := lock.Entry("weather")
	if !ok || lockEntry.Version != "1.0.0" || lockEntry.Source != trust.SourceWASM ||
		lockEntry.ManifestSHA256 != result.ManifestSHA256 || lockEntry.ArtifactSHA256 != trust.HashBytes(wasmBytes) {
		t.Fatalf("lock entry = %+v ok=%v", lockEntry, ok)
	}
	if err := trust.VerifyEntrySignature(lockEntry, map[string]ed25519.PublicKey{
		"test-key": env.key.public,
	}, nil); err != nil {
		t.Fatalf("VerifyEntrySignature: %v", err)
	}
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if rec, ok := state.activeRecord("weather"); !ok || rec.Data.Version != "1.0.0" || len(rec.History) != 1 {
		t.Fatalf("state record = %+v ok=%v", rec, ok)
	}
	if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("journal remains after commit: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(env.stateDir, "tmp")); err == nil && len(entries) != 0 {
		t.Fatalf("tmp leftovers: %v", entries)
	}

	// 离线 verify 与 Registry.Verify / wasm.Factory 均必须通过。
	report, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !report.OK || len(report.Plugins) != 1 || report.Plugins[0].Status != "ok" {
		t.Fatalf("Verify = %+v err=%v", report, err)
	}
	policy, err := env.trust.Policy()
	if err != nil {
		t.Fatalf("trust Policy: %v", err)
	}
	registry := plugin.NewRegistry()
	registry.SetTrustPolicy(policy)
	manifest := RuntimeManifest(ExternalPlugin{Name: "weather", Path: wantPath, Version: "1.0.0", Scope: "account"})
	desc := &plugin.Descriptor{Manifest: manifest}
	if err := registry.Verify(desc, wasmBytes); err != nil {
		t.Fatalf("Registry.Verify: %v", err)
	}
	if _, err := wasm.Factory(artifactPath, manifest, wasm.Options{Registry: registry}); err != nil {
		t.Fatalf("wasm.Factory: %v", err)
	}

	auditRaw := string(readTestFile(t, auditPath(env.stateDir)))
	if !strings.Contains(auditRaw, `"operation":"install"`) || !strings.Contains(auditRaw, `"result":"ok"`) || !strings.Contains(auditRaw, `"plugin":"weather"`) {
		t.Fatalf("audit = %s", auditRaw)
	}
}
