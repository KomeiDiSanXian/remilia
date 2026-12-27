package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func runValidateCLI799(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runPluginCommand(append([]string{"validate"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func parseValidateReport799(t *testing.T, stdout string) pluginValidateReport {
	t.Helper()
	var report pluginValidateReport
	if err := jsonx.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("parse validate JSON: %v\n%s", err, stdout)
	}
	return report
}

func findValidateCheck799(report pluginValidateReport, stage string, severity string, substr string) *plugin.Diagnostic {
	for i := range report.Checks {
		check := report.Checks[i]
		if check.Stage == stage && check.Severity == severity && (substr == "" || strings.Contains(check.Reason, substr)) {
			return &report.Checks[i]
		}
	}
	return nil
}

func generateWasmScaffold799(t *testing.T, name string) (string, string) {
	t.Helper()
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), name)
	var stdout, stderr bytes.Buffer
	if code := runPluginCommand([]string{"new", name, "--dir", dir, "--sdk", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("plugin new exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	return dir, root
}

func copyProjectDir799(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy project: %v", err)
	}
}

func writeManifestFile799(t *testing.T, dir string, manifest plugin.Manifest) {
	t.Helper()
	data, err := jsonx.MarshalIndent(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readManifestFile799(t *testing.T, dir string) plugin.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest plugin.Manifest
	if err := jsonx.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	return manifest
}

func TestPluginValidateWasmScaffoldAndMutations799(t *testing.T) {
	baseDir, _ := generateWasmScaffold799(t, "validate-demo")

	code, stdout, stderr := runValidateCLI799(t, "--dir", baseDir, "--json")
	if code != 0 {
		t.Fatalf("valid scaffold validate exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	report := parseValidateReport799(t, stdout)
	if !report.OK || report.Type != "wasm" || report.Plugin != "validate-demo" {
		t.Fatalf("valid report = %+v", report)
	}
	for _, want := range []struct{ stage, severity, reason string }{
		{validateStageProject, plugin.DiagnosticInfo, "project type wasm detected"},
		{"config", plugin.DiagnosticInfo, "config validated"},
		{validateStageFixtures, plugin.DiagnosticInfo, "fixture(s) loaded"},
		{validateStageTrust, plugin.DiagnosticInfo, "signature not required for this distribution mode"},
		{plugin.DiagnosticStageCapabilityEnforcement, plugin.DiagnosticInfo, "enforced by the WASM sandbox"},
	} {
		if got := findValidateCheck799(report, want.stage, want.severity, want.reason); got == nil {
			t.Fatalf("valid report missing check stage=%s severity=%s reason~%q: %+v", want.stage, want.severity, want.reason, report.Checks)
		}
	}
	// 确定性：重复验证相同输入得到相同 checks 顺序与内容。
	code, stdout2, _ := runValidateCLI799(t, "--dir", baseDir, "--json")
	if code != 0 {
		t.Fatalf("repeat validate exit=%d", code)
	}
	if stdout != stdout2 {
		t.Fatalf("validate output not deterministic:\n%s\n%s", stdout, stdout2)
	}

	code, human, _ := runValidateCLI799(t, "--dir", baseDir)
	if code != 0 {
		t.Fatalf("human validate exit=%d", code)
	}
	for _, want := range []string{"validation: OK", "INFO [trust]", "suggested action:", "INFO [capability_enforcement]"} {
		if !strings.Contains(human, want) {
			t.Fatalf("human validate output missing %q:\n%s", want, human)
		}
	}

	mutations := []struct {
		name    string
		mutate  func(t *testing.T, dir string)
		stage   string
		substr  string
		args    []string
		details string
	}{
		{
			name: "invalid manifest JSON",
			mutate: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{`), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			stage: "manifest", substr: "parse manifest",
		},
		{
			name: "invalid plugin id",
			mutate: func(t *testing.T, dir string) {
				m := readManifestFile799(t, dir)
				m.Name = "bad/name"
				writeManifestFile799(t, dir, m)
			},
			stage: plugin.DiagnosticStageIdentifier, substr: "invalid",
		},
		{
			name: "invalid API version",
			mutate: func(t *testing.T, dir string) {
				m := readManifestFile799(t, dir)
				m.APIVersion = "v1"
				writeManifestFile799(t, dir, m)
			},
			stage: plugin.DiagnosticStageAPIVersion, substr: `unsupported api_version "v1"`,
		},
		{
			name: "invalid source",
			mutate: func(t *testing.T, dir string) {
				m := readManifestFile799(t, dir)
				m.Source = plugin.SourceNative
				m.Isolation = plugin.IsolationInProc
				writeManifestFile799(t, dir, m)
			},
			stage: "source", substr: "must declare source=wasm and isolation=sandbox",
		},
		{
			name: "unknown capability",
			mutate: func(t *testing.T, dir string) {
				m := readManifestFile799(t, dir)
				m.Capabilities = []plugin.Capability{"teleport"}
				writeManifestFile799(t, dir, m)
			},
			stage: plugin.DiagnosticStageCapability, substr: "teleport",
		},
		{
			name: "duplicate capability",
			mutate: func(t *testing.T, dir string) {
				m := readManifestFile799(t, dir)
				m.Capabilities = []plugin.Capability{plugin.CapabilityState, plugin.CapabilityState}
				writeManifestFile799(t, dir, m)
			},
			stage: plugin.DiagnosticStageCapability, substr: "duplicate",
		},
		{
			name: "invalid config schema",
			mutate: func(t *testing.T, dir string) {
				schema := `[{"key":"same","type":"string"},{"key":"same","type":"string"}]`
				if err := os.WriteFile(filepath.Join(dir, "config.schema.json"), []byte(schema), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			stage: plugin.DiagnosticStageConfigSchema, substr: "duplicate",
		},
		{
			name: "invalid config",
			mutate: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("unknown_key: value\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			stage: plugin.DiagnosticStageConfig, substr: "unknown config key",
		},
		{
			name: "missing referenced config schema",
			mutate: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "config.schema.json")); err != nil {
					t.Fatal(err)
				}
			},
			stage: plugin.DiagnosticStageConfigSchema, substr: "is missing",
		},
		{
			name: "missing referenced fixtures",
			mutate: func(t *testing.T, dir string) {
				if err := os.RemoveAll(filepath.Join(dir, "fixtures")); err != nil {
					t.Fatal(err)
				}
			},
			stage: validateStageFixtures, substr: "fixtures directory",
		},
		{
			name: "missing required package file",
			mutate: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
					t.Fatal(err)
				}
			},
			stage: validateStagePackage, substr: "go.mod",
		},
		{
			name: "path traversal in plugin.yaml",
			mutate: func(t *testing.T, dir string) {
				raw, err := os.ReadFile(filepath.Join(dir, "plugin.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				mutated := strings.Replace(string(raw), "manifest: manifest.json", "manifest: ../escape.json", 1)
				if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(mutated), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			stage: validateStagePackage, substr: "escapes the project directory",
		},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "project")
			copyProjectDir799(t, baseDir, dir)
			tc.mutate(t, dir)
			code, stdout, stderr := runValidateCLI799(t, append([]string{"--dir", dir, "--json"}, tc.args...)...)
			if code == 0 {
				t.Fatalf("mutation %q unexpectedly passed: %s %s", tc.name, stdout, stderr)
			}
			report := parseValidateReport799(t, stdout)
			if report.OK {
				t.Fatalf("report.OK=true for failing mutation: %+v", report)
			}
			check := findValidateCheck799(report, tc.stage, plugin.DiagnosticError, tc.substr)
			if check == nil {
				t.Fatalf("mutation %q missing check stage=%s reason~%q: %+v", tc.name, tc.stage, tc.substr, report.Checks)
			}
			if len(check.Suggestions) == 0 {
				t.Fatalf("failing check has no suggestion: %+v", check)
			}
		})
	}

	t.Run("secret values are redacted", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "project")
		copyProjectDir799(t, baseDir, dir)
		schemaData, err := os.ReadFile(filepath.Join(dir, "config.schema.json"))
		if err != nil {
			t.Fatal(err)
		}
		var schema []plugin.ConfigField
		if err := jsonx.Unmarshal(schemaData, &schema); err != nil {
			t.Fatal(err)
		}
		for i := range schema {
			if schema[i].Key == "api_token" {
				schema[i].Pattern = `^tok-`
			}
		}
		mutatedSchema, err := jsonx.MarshalIndent(schema)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.schema.json"), append(mutatedSchema, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		const secret = "plain-secret-value-validate-799"
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("api_token: "+secret+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runValidateCLI799(t, "--dir", dir, "--json")
		if code == 0 {
			t.Fatalf("invalid secret config accepted: %s %s", stdout, stderr)
		}
		if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
			t.Fatalf("secret value leaked in validate output: stdout=%s stderr=%s", stdout, stderr)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, plugin.DiagnosticStageConfig, plugin.DiagnosticError, "[REDACTED]")
		if check == nil {
			t.Fatalf("redacted config error missing: %+v", report.Checks)
		}
	})
}

func TestPluginValidateWasmTrustChecks799(t *testing.T) {
	dir, _ := generateWasmScaffold799(t, "validate-demo")
	manifest := readManifestFile799(t, dir)
	artifact := []byte("validate-demo-wasm-artifact-bytes")
	artifactPath := filepath.Join(dir, "plugin.wasm")
	if err := os.WriteFile(artifactPath, artifact, 0o644); err != nil {
		t.Fatal(err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signer, err := trust.NewSigner("dev", priv)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	entry, err := signer.SignDescriptor(trust.Descriptor{Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source)}, manifest, artifact)
	if err != nil {
		t.Fatalf("SignDescriptor: %v", err)
	}
	lockPath := filepath.Join(dir, "plugin.lock")
	lock := trust.NewLockfile()
	if err := lock.Set(entry); err != nil {
		t.Fatalf("lock.Set: %v", err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	writeTrustConfig := func(t *testing.T, lockfile string, revoked []string, publicKey string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "trust.yaml")
		cfg := trust.Config{
			Keys:             []trust.Key{{ID: "dev", PublicKey: publicKey}},
			Revoked:          revoked,
			Lockfile:         lockfile,
			RequireSignature: true,
		}
		data, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	publicKey := base64.StdEncoding.EncodeToString(pub)
	trustPath := writeTrustConfig(t, lockPath, nil, publicKey)

	code, stdout, stderr := runValidateCLI799(t, "--dir", dir, "--trust-config", trustPath, "--artifact", artifactPath, "--json")
	if code != 0 {
		t.Fatalf("signed validate exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	report := parseValidateReport799(t, stdout)
	check := findValidateCheck799(report, validateStageTrust, plugin.DiagnosticInfo, "trust policy verified")
	if check == nil {
		t.Fatalf("verified trust pass missing: %+v", report.Checks)
	}
	if check.Details["key"] != nil { // key id appears in reason; details stays stable
		t.Fatalf("unexpected details: %+v", check.Details)
	}

	t.Run("artifact hash drift", func(t *testing.T) {
		tampered := filepath.Join(t.TempDir(), "plugin.wasm")
		data := append(append([]byte(nil), artifact...), []byte("-tampered")...)
		if err := os.WriteFile(tampered, data, 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runValidateCLI799(t, "--dir", dir, "--trust-config", trustPath, "--artifact", tampered, "--json")
		if code == 0 {
			t.Fatalf("tampered artifact passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "artifact hash mismatch")
		if check == nil || len(check.Suggestions) == 0 {
			t.Fatalf("artifact drift diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("manifest hash drift", func(t *testing.T) {
		mutatedDir := filepath.Join(t.TempDir(), "project")
		copyProjectDir799(t, dir, mutatedDir)
		m := readManifestFile799(t, mutatedDir)
		m.Description = "changed after signing"
		writeManifestFile799(t, mutatedDir, m)
		code, stdout, _ := runValidateCLI799(t, "--dir", mutatedDir, "--trust-config", trustPath, "--artifact", filepath.Join(mutatedDir, "plugin.wasm"), "--json")
		if code == 0 {
			t.Fatalf("tampered manifest passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		if findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "manifest hash mismatch") == nil {
			t.Fatalf("manifest drift diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("unsigned plugin when signature required", func(t *testing.T) {
		manifestHash, err := trust.HashManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
		unsigned := trust.Entry{
			Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source),
			ManifestSHA256: manifestHash, ArtifactSHA256: trust.HashBytes(artifact),
		}
		unsignedLockPath := filepath.Join(t.TempDir(), "unsigned.lock")
		unsignedLock := trust.NewLockfile()
		if err := unsignedLock.Set(unsigned); err != nil {
			t.Fatal(err)
		}
		if err := trust.SaveLockfile(unsignedLockPath, unsignedLock); err != nil {
			t.Fatal(err)
		}
		unsignedTrust := writeTrustConfig(t, unsignedLockPath, nil, publicKey)
		code, stdout, _ := runValidateCLI799(t, "--dir", dir, "--trust-config", unsignedTrust, "--artifact", artifactPath, "--json")
		if code == 0 {
			t.Fatalf("unsigned plugin passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "unsigned")
		if check == nil || len(check.Suggestions) == 0 {
			t.Fatalf("unsigned diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("revoked signature", func(t *testing.T) {
		revokedTrust := writeTrustConfig(t, lockPath, []string{"dev"}, publicKey)
		code, stdout, _ := runValidateCLI799(t, "--dir", dir, "--trust-config", revokedTrust, "--artifact", artifactPath, "--json")
		if code == 0 {
			t.Fatalf("revoked key plugin passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "revoked")
		if check == nil || len(check.Suggestions) == 0 {
			t.Fatalf("revoked diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("invalid signature", func(t *testing.T) {
		invalidLockPath := filepath.Join(t.TempDir(), "invalid.lock")
		badEntry := entry
		badEntry.Signature = strings.Repeat("A", 86) + "==" // 64 zero bytes, valid base64 shape
		badLock := trust.NewLockfile()
		if err := badLock.Set(badEntry); err != nil {
			t.Fatalf("badLock.Set: %v", err)
		}
		if err := trust.SaveLockfile(invalidLockPath, badLock); err != nil {
			t.Fatal(err)
		}
		invalidTrust := writeTrustConfig(t, invalidLockPath, nil, publicKey)
		code, stdout, _ := runValidateCLI799(t, "--dir", dir, "--trust-config", invalidTrust, "--artifact", artifactPath, "--json")
		if code == 0 {
			t.Fatalf("invalid signature passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		if findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "signature") == nil {
			t.Fatalf("invalid signature diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("missing artifact with trust config", func(t *testing.T) {
		missingArtifact := filepath.Join(t.TempDir(), "missing.wasm")
		code, stdout, _ := runValidateCLI799(t, "--dir", dir, "--trust-config", trustPath, "--artifact", missingArtifact, "--json")
		if code == 0 {
			t.Fatalf("missing artifact passed: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		if findValidateCheck799(report, validateStagePackage, plugin.DiagnosticError, "artifact") == nil &&
			findValidateCheck799(report, validateStageTrust, plugin.DiagnosticError, "artifact") == nil {
			t.Fatalf("missing artifact diagnostic absent: %+v", report.Checks)
		}
	})
}

func writeNativeValidateProject799(t *testing.T, dir, name, root string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	descriptor := "schema: 1\nname: " + name + "\ntype: native\n"
	if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(descriptor), 0o644); err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/" + name + "\n\ngo 1.27\n\nrequire github.com/KomeiDiSanXian/remilia/v2 v2.0.0\n\nreplace github.com/KomeiDiSanXian/remilia/v2 => " + filepath.ToSlash(root) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if sum, err := os.ReadFile(filepath.Join(root, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pluginGo := `package native_demo

import "github.com/KomeiDiSanXian/remilia/v2/plugin"

func Descriptor() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion: plugin.APIVersion,
			Name:       "` + name + `",
			Version:    "1.0.0",
			Scope:      plugin.ScopeAccount,
			Source:     plugin.SourceNative,
			Isolation:  plugin.IsolationInProc,
		},
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "plugin.go"), []byte(pluginGo), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginTest := `package native_demo

import "testing"

func TestManifestValid(t *testing.T) {
	if err := Descriptor().Manifest.Validate(); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "plugin_test.go"), []byte(pluginTest), 0o644); err != nil {
		t.Fatal(err)
	}
	tidy := exec.CommandContext(context.Background(), "go", "mod", "tidy")
	tidy.Dir = dir
	tidy.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
	if output, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("prepare native test project go mod tidy: %v\n%s", err, output)
	}
}

func TestPluginValidateNativeProject799(t *testing.T) {
	root := cmdRepoRoot(t)
	dir := filepath.Join(t.TempDir(), "native-demo")
	writeNativeValidateProject799(t, dir, "native-demo", root)

	code, stdout, stderr := runValidateCLI799(t, "--dir", dir, "--json")
	if code != 0 {
		t.Fatalf("valid native validate exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	report := parseValidateReport799(t, stdout)
	if !report.OK || report.Type != "native" || report.Plugin != "native-demo" {
		t.Fatalf("native report = %+v", report)
	}
	for _, want := range []struct{ stage, severity, reason string }{
		{validateStageProject, plugin.DiagnosticInfo, "project type native detected"},
		{validateStageImports, plugin.DiagnosticInfo, "imports use only public framework packages"},
		{validateStageTests, plugin.DiagnosticInfo, "go test ./... passed"},
		{validateStageTrust, plugin.DiagnosticInfo, "signature requirement N/A for native"},
	} {
		if findValidateCheck799(report, want.stage, want.severity, want.reason) == nil {
			t.Fatalf("native report missing %s/%s/%q: %+v", want.stage, want.severity, want.reason, report.Checks)
		}
	}

	t.Run("no tests", func(t *testing.T) {
		noTestsDir := filepath.Join(t.TempDir(), "native-no-tests")
		writeNativeValidateProject799(t, noTestsDir, "native-demo", root)
		code, stdout, _ := runValidateCLI799(t, "--dir", noTestsDir, "--no-tests", "--json")
		if code != 0 {
			t.Fatalf("no-tests validate exit=%d: %s", code, stdout)
		}
		report := parseValidateReport799(t, stdout)
		if findValidateCheck799(report, validateStageTests, plugin.DiagnosticInfo, "skipped (--no-tests)") == nil {
			t.Fatalf("no-tests info missing: %+v", report.Checks)
		}
	})

	t.Run("forbidden internal import", func(t *testing.T) {
		badDir := filepath.Join(t.TempDir(), "native-internal")
		writeNativeValidateProject799(t, badDir, "native-demo", root)
		source, err := os.ReadFile(filepath.Join(badDir, "plugin.go"))
		if err != nil {
			t.Fatal(err)
		}
		mutated := strings.Replace(string(source),
			`import "github.com/KomeiDiSanXian/remilia/v2/plugin"`,
			"import (\n\t_ \"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx\"\n\t\"github.com/KomeiDiSanXian/remilia/v2/plugin\"\n)", 1)
		if err := os.WriteFile(filepath.Join(badDir, "plugin.go"), []byte(mutated), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runValidateCLI799(t, "--dir", badDir, "--no-tests", "--json")
		if code == 0 {
			t.Fatalf("forbidden import accepted: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, validateStageImports, plugin.DiagnosticError, "internal")
		if check == nil || len(check.Suggestions) == 0 || check.Details["import"] != "github.com/KomeiDiSanXian/remilia/v2/internal/jsonx" {
			t.Fatalf("forbidden import diagnostic = %+v checks=%+v", check, report.Checks)
		}
	})

	t.Run("failing tests", func(t *testing.T) {
		badDir := filepath.Join(t.TempDir(), "native-failing")
		writeNativeValidateProject799(t, badDir, "native-demo", root)
		if err := os.WriteFile(filepath.Join(badDir, "plugin_test.go"), []byte("package native_demo\n\nimport \"testing\"\n\nfunc TestFail(t *testing.T) { t.Fatal(\"plugin contract boom\") }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runValidateCLI799(t, "--dir", badDir, "--json")
		if code == 0 {
			t.Fatalf("failing tests accepted: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		check := findValidateCheck799(report, validateStageTests, plugin.DiagnosticError, "go test ./... failed")
		if check == nil || len(check.Suggestions) == 0 || !strings.Contains(check.Details["output"].(string), "plugin contract boom") {
			t.Fatalf("failing test diagnostic = %+v", check)
		}
	})

	t.Run("missing plugin.yaml metadata fields and files", func(t *testing.T) {
		badDir := filepath.Join(t.TempDir(), "native-missing")
		writeNativeValidateProject799(t, badDir, "native-demo", root)
		if err := os.Remove(filepath.Join(badDir, "go.mod")); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runValidateCLI799(t, "--dir", badDir, "--no-tests", "--json")
		if code == 0 {
			t.Fatalf("missing go.mod accepted: %s", stdout)
		}
		report := parseValidateReport799(t, stdout)
		if findValidateCheck799(report, validateStagePackage, plugin.DiagnosticError, "go.mod") == nil {
			t.Fatalf("missing go.mod diagnostic absent: %+v", report.Checks)
		}
	})

	t.Run("context cancellation kills go test", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		report := validatePluginProject(ctx, pluginValidateOptions{Dir: dir})
		if report.OK {
			t.Fatal("canceled validation reported OK")
		}
		check := findValidateCheck799(report, validateStageTests, plugin.DiagnosticError, "canceled")
		if check == nil {
			t.Fatalf("cancellation diagnostic missing: %+v", report.Checks)
		}
	})

	t.Run("generated native scaffold", func(t *testing.T) {
		scaffoldDir := filepath.Join(t.TempDir(), "generated-native")
		var stdout, stderr bytes.Buffer
		if code := runPluginCommand([]string{"new", "generated-native", "--type", "native", "--dir", scaffoldDir, "--sdk", root}, &stdout, &stderr); code != 0 {
			t.Fatalf("plugin new --type native exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		code, stdoutText, stderrText := runValidateCLI799(t, "--dir", scaffoldDir, "--json")
		if code != 0 {
			t.Fatalf("validate generated native scaffold exit=%d stdout=%s stderr=%s", code, stdoutText, stderrText)
		}
		report := parseValidateReport799(t, stdoutText)
		if !report.OK || report.Type != "native" || report.Plugin != "generated-native" {
			t.Fatalf("generated native scaffold report = %+v", report)
		}
		if findValidateCheck799(report, validateStageTests, plugin.DiagnosticInfo, "go test ./... passed") == nil {
			t.Fatalf("generated native scaffold tests check missing: %+v", report.Checks)
		}
		if findValidateCheck799(report, validateStageImports, plugin.DiagnosticInfo, "public framework packages") == nil {
			t.Fatalf("generated native scaffold imports check missing: %+v", report.Checks)
		}
		if findValidateCheck799(report, validateStageTrust, plugin.DiagnosticInfo, "signature requirement N/A for native") == nil {
			t.Fatalf("generated native scaffold trust N/A check missing: %+v", report.Checks)
		}
	})
}

func TestPluginValidateCLIUsageAndUnknownType799(t *testing.T) {
	dir, _ := generateWasmScaffold799(t, "validate-demo")
	if code, _, _ := runValidateCLI799(t, "--dir", dir, "extra"); code != 2 {
		t.Fatalf("extra positional exit = %d, want 2", code)
	}
	if code, _, _ := runValidateCLI799(t, "pos", "--dir", dir); code != 2 {
		t.Fatalf("duplicate dir exit = %d, want 2", code)
	}
	if code, _, _ := runValidateCLI799(t, "--bogus"); code != 2 {
		t.Fatalf("unknown flag exit = %d, want 2", code)
	}

	badTypeDir := filepath.Join(t.TempDir(), "bad-type")
	if err := os.MkdirAll(badTypeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badTypeDir, "plugin.yaml"), []byte("schema: 1\nname: bad-type\ntype: process\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := runValidateCLI799(t, "--dir", badTypeDir, "--json")
	if code == 0 {
		t.Fatalf("unsupported project type accepted: %s", stdout)
	}
	report := parseValidateReport799(t, stdout)
	if findValidateCheck799(report, validateStageProject, plugin.DiagnosticError, "unsupported project type") == nil {
		t.Fatalf("unsupported type diagnostic missing: %+v", report.Checks)
	}

	// Path passed positionally works.
	code, stdout, stderr := runValidateCLI799(t, dir, "--json")
	if code != 0 {
		t.Fatalf("positional dir validate exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var help bytes.Buffer
	if code := runPluginCommand([]string{"help"}, &help, &bytes.Buffer{}); code != 0 || !strings.Contains(help.String(), "plugin validate") {
		t.Fatalf("plugin help missing validate: code=%d %s", code, help.String())
	}
}
