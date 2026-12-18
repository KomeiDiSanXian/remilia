package pkgmgr

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func installOneForTest(t *testing.T) (*testEnv, *Manager) {
	t.Helper()
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("verify"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	return env, mgr
}

func assertAuditHasError(t *testing.T, env *testEnv, operation string) {
	t.Helper()
	audit := string(readTestFile(t, auditPath(env.stateDir)))
	if !strings.Contains(audit, `"operation":"`+operation+`"`) || !strings.Contains(audit, `"result":"error"`) {
		t.Fatalf("audit missing error record for %s: %s", operation, audit)
	}
	if strings.Contains(audit, env.key.privateString()) {
		t.Fatal("audit leaked private signing key")
	}
}

func TestInstallRejectsWrongSignatureRevokedKeyTamperedAndManifestDrift(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, env *testEnv, reg *testRegistry)
		want   string
		wantIs error
	}{
		{
			name: "wrong signature",
			mutate: func(t *testing.T, env *testEnv, reg *testRegistry) {
				reg.replaceVersion("secure", "1.0.0", func(v *Version) {
					v.Signature = base64.StdEncoding.EncodeToString(make([]byte, 64))
				})
			},
			want:   "signature verification failed",
			wantIs: ErrIntegrity,
		},
		{
			name: "revoked key",
			mutate: func(t *testing.T, env *testEnv, reg *testRegistry) {
				env.trust.Revoked = []string{"test-key"}
			},
			want:   "revoked",
			wantIs: trust.ErrRevoked,
		},
		{
			name: "tampered raw wasm",
			mutate: func(t *testing.T, env *testEnv, reg *testRegistry) {
				path := filepath.Join(reg.dir, filepath.FromSlash(artifactRef("secure", "1.0.0", "plugin.wasm")))
				data := readTestFile(t, path)
				data[len(data)-1] ^= 0xff
				writeTestFile(t, path, data)
			},
			want:   "artifact checksum mismatch",
			wantIs: ErrIntegrity,
		},
		{
			name: "manifest version mismatch",
			mutate: func(t *testing.T, env *testEnv, reg *testRegistry) {
				path := filepath.Join(reg.dir, filepath.FromSlash(manifestRef("secure", "1.0.0")))
				writeTestFile(t, path, mustJSONIndent(t, testManifest("secure", "9.9.9", "")))
			},
			want:   "does not match index version",
			wantIs: ErrIntegrity,
		},
		{
			name: "manifest hash mismatch",
			mutate: func(t *testing.T, env *testEnv, reg *testRegistry) {
				path := filepath.Join(reg.dir, filepath.FromSlash(manifestRef("secure", "1.0.0")))
				writeTestFile(t, path, mustJSONIndent(t, testManifest("secure", "1.0.0", "node")))
			},
			want:   "manifest hash mismatch",
			wantIs: ErrIntegrity,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			reg := env.newRegistry()
			reg.addWasm(env.key, "secure", "1.0.0", "", "", minimalWasm("install-integrity"))
			tc.mutate(t, env, reg)
			beforeConfig := readTestFile(t, env.configPath)
			mgr := env.manager()
			_, err := mgr.Install(context.Background(), InstallRequest{Name: "secure"})
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("Install err = %v, want contains %q", err, tc.want)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("Install err = %v, want errors.Is %v", err, tc.wantIs)
			}
			assertBytesEqual(t, "config after rejected install", readTestFile(t, env.configPath), beforeConfig)
			for _, path := range []string{ManagedArtifactPath(env.installDir, "secure"), ManagedManifestPath(env.installDir, "secure"), env.lockPath, statePath(env.stateDir), journalPath(env.stateDir)} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("%s exists after rejected install: %v", path, statErr)
				}
			}
			assertAuditHasError(t, env, "install")
		})
	}
}

func TestVerifyOfflineAgainstLockfileTrustPolicy(t *testing.T) {
	env, _ := installOneForTest(t)
	// 移除所有注册表源并重新构造 Manager，确认 verify 完全离线。
	env.cfg.Sources = nil
	mgr := env.manager()
	report, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !report.OK || len(report.Plugins) != 1 {
		t.Fatalf("Verify = %+v err=%v", report, err)
	}
	entry := report.Plugins[0]
	if entry.Name != "weather" || entry.Version != "1.0.0" || entry.Status != "ok" || !entry.Managed ||
		entry.KeyID != "test-key" || entry.ArtifactSHA256 == "" || entry.ManifestSHA256 == "" {
		t.Fatalf("verify entry = %+v", entry)
	}
	sbom := BuildSBOM(report.Plugins)
	if sbom.Schema != 1 || len(sbom.Components) != 1 || sbom.Components[0].Name != "weather" || sbom.Components[0].Type != "wasm-plugin" {
		t.Fatalf("SBOM = %+v", sbom)
	}
}

func TestVerifyRejectsTamperedWrongSignatureRevokedMissingAndMismatched(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, env *testEnv, mgr *Manager)
		want   string
	}{
		{
			name: "tampered artifact",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				path := ManagedArtifactPath(env.installDir, "weather")
				data := readTestFile(t, path)
				data[len(data)-1] ^= 0xff
				writeTestFile(t, path, data)
			},
			want: "artifact hash mismatch",
		},
		{
			name: "wrong signature",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				lock, err := trust.LoadLockfile(env.lockPath)
				if err != nil {
					t.Fatalf("load lock: %v", err)
				}
				entry, _ := lock.Entry("weather")
				entry.Signature = base64.StdEncoding.EncodeToString(make([]byte, 64))
				if err := lock.Set(entry); err != nil {
					t.Fatalf("set lock: %v", err)
				}
				if err := trust.SaveLockfile(env.lockPath, lock); err != nil {
					t.Fatalf("save lock: %v", err)
				}
			},
			want: "signature verification failed",
		},
		{
			name: "revoked key",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				env.trust.Revoked = []string{"test-key"}
			},
			want: "revoked",
		},
		{
			name: "missing artifact file",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				if err := os.Remove(ManagedArtifactPath(env.installDir, "weather")); err != nil {
					t.Fatalf("remove artifact: %v", err)
				}
			},
			want: "missing or unreadable",
		},
		{
			name: "missing installed manifest",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				if err := os.Remove(ManagedManifestPath(env.installDir, "weather")); err != nil {
					t.Fatalf("remove manifest: %v", err)
				}
			},
			want: "installed manifest",
		},
		{
			name: "tampered installed manifest",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				path := ManagedManifestPath(env.installDir, "weather")
				writeTestFile(t, path, []byte(`{"api_version":"v2","name":"weather","version":"9.9.9","scope":"account","source":"wasm","isolation":"sandbox"}`))
			},
			want: "manifest hash differs",
		},
		{
			name: "mismatched config version",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				entries := configExternalPlugins(t, env.configPath)
				entry := entries[0]
				entry.Version = "9.9.9"
				if _, err := editExternalPluginsInto(env.configPath, "weather", &entry); err != nil {
					t.Fatalf("edit config: %v", err)
				}
			},
			want: "version drift",
		},
		{
			name: "missing lockfile entry",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				if err := trust.SaveLockfile(env.lockPath, trust.NewLockfile()); err != nil {
					t.Fatalf("save empty lock: %v", err)
				}
			},
			want: "missing from lockfile",
		},
		{
			name: "missing trust policy",
			mutate: func(t *testing.T, env *testEnv, mgr *Manager) {
				env.trust = trust.Config{}
			},
			want: "trust policy is not configured",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, mgr := installOneForTest(t)
			tc.mutate(t, env, mgr)
			// 恢复/吊销类变更需要新建 Manager 读取最新的 trust 配置。
			if tc.name == "revoked key" || tc.name == "missing trust policy" {
				mgr = env.manager()
			}
			report, err := mgr.Verify(context.Background(), VerifyRequest{Name: "weather"})
			if err == nil || report.OK {
				t.Fatalf("Verify succeeded: %+v", report)
			}
			if len(report.Plugins) != 1 || report.Plugins[0].Status != "fail" {
				t.Fatalf("report = %+v", report)
			}
			if !strings.Contains(strings.ToLower(report.Plugins[0].Error), strings.ToLower(tc.want)) {
				t.Fatalf("error = %q, want contains %q", report.Plugins[0].Error, tc.want)
			}
			assertAuditHasError(t, env, "verify")
		})
	}
}

func TestInspectReadOnlyDetectsDriftAndPendingTransaction(t *testing.T) {
	env := newTestEnv(t)
	mgr := env.manager()
	inspection := mgr.Inspect(context.Background())
	if !inspection.OK() || len(inspection.Plugins) != 0 {
		t.Fatalf("empty inspection = %+v", inspection)
	}
	if _, err := os.Stat(env.stateDir); !os.IsNotExist(err) {
		t.Fatalf("Inspect created state_dir for unused manager: %v", err)
	}

	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("inspect"))
	mgr = env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	inspection = mgr.Inspect(context.Background())
	if !inspection.OK() || len(inspection.Plugins) != 1 || inspection.Plugins[0].Status != "ok" || !inspection.Plugins[0].Managed {
		t.Fatalf("healthy inspection = %+v", inspection)
	}

	artifactPath := ManagedArtifactPath(env.installDir, "weather")
	originalArtifact := readTestFile(t, artifactPath)
	originalState := readTestFile(t, statePath(env.stateDir))
	tampered := append([]byte(nil), originalArtifact...)
	tampered[len(tampered)-1] ^= 0x55
	writeTestFile(t, artifactPath, tampered)
	inspection = mgr.Inspect(context.Background())
	if inspection.OK() || len(inspection.Plugins) != 1 || inspection.Plugins[0].Status != "fail" {
		t.Fatalf("tampered inspection = %+v", inspection)
	}
	assertBytesEqual(t, "Inspect must not repair artifact", readTestFile(t, artifactPath), tampered)
	assertBytesEqual(t, "Inspect must not rewrite state", readTestFile(t, statePath(env.stateDir)), originalState)
	writeTestFile(t, artifactPath, originalArtifact)

	// 制造一次崩溃（journal 停留在 prepared），Inspect 只能报告挂起事务，不能自行修改文件。
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("inspect-1.1"))
	hookMgr := env.manager()
	hookMgr.txnHook = func(event string, index int, _ string) error {
		if event == "after-op" && index == 1 {
			return errCrashSimulated
		}
		return nil
	}
	if _, err := hookMgr.Update(context.Background(), UpdateRequest{Name: "weather"}); !errors.Is(err, errCrashSimulated) {
		t.Fatalf("crash update err = %v", err)
	}
	if _, err := os.Stat(journalPath(env.stateDir)); err != nil {
		t.Fatalf("journal missing after simulated crash: %v", err)
	}
	inspector := env.manager()
	inspection = inspector.Inspect(context.Background())
	if inspection.OK() || !inspection.PendingTransaction || inspection.PendingOperation != "update" || inspection.PendingPlugin != "weather" {
		t.Fatalf("pending inspection = %+v", inspection)
	}
	if _, err := os.Stat(journalPath(env.stateDir)); err != nil {
		t.Fatalf("Inspect removed journal (must be read-only): %v", err)
	}
	// 下一个命令自动恢复并回到 1.0.0 完整状态。
	report, err := env.manager().Verify(context.Background(), VerifyRequest{})
	if err != nil || !report.OK || report.Plugins[0].Version != "1.0.0" {
		t.Fatalf("verify after auto recovery = %+v err=%v", report, err)
	}
	assertBytesEqual(t, "recovered artifact", readTestFile(t, artifactPath), originalArtifact)
	if _, err := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("journal remains after recovery: %v", err)
	}
}

func TestVerifyAuditNeverLeaksSigningPrivateKey(t *testing.T) {
	env, _ := installOneForTest(t)
	env.trust.Revoked = []string{"test-key"}
	mgr, err := New(Options{Config: env.cfg, Trust: env.trust, ConfigPath: env.configPath, Now: deterministicNow})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	report, verifyErr := mgr.Verify(context.Background(), VerifyRequest{})
	if verifyErr == nil || report.OK {
		t.Fatalf("expected failure: %+v", report)
	}
	if strings.Contains(verifyErr.Error(), env.key.privateString()) {
		t.Fatalf("verify error leaked private key: %v", verifyErr)
	}
	assertAuditHasError(t, env, "verify")
}
