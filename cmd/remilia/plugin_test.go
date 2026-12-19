package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/pkgmgr"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

type cliUpdateReport struct {
	Plugins []pkgmgr.ChangeResult `json:"plugins"`
}

type cliTestRegistry struct {
	t     *testing.T
	dir   string
	keyID string
	priv  ed25519.PrivateKey
	index pkgmgr.Index
}

func (r *cliTestRegistry) writeIndex() {
	r.t.Helper()
	r.index.Schema = pkgmgr.IndexSchema
	data, err := jsonx.MarshalIndent(r.index)
	if err != nil {
		r.t.Fatalf("marshal registry index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "index.json"), append(data, '\n'), 0o600); err != nil {
		r.t.Fatalf("write registry index: %v", err)
	}
}

func (r *cliTestRegistry) add(name, version, scope string, wasmBytes []byte) {
	r.t.Helper()
	if scope == "" {
		scope = "account"
	}
	manifest := plugin.Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    version,
		Scope:      plugin.Scope(scope),
		Source:     plugin.SourceWASM,
		Isolation:  plugin.IsolationSandbox,
	}
	manifestPath := filepath.Join(r.dir, "packages", name, version, "manifest.json")
	artifactPath := filepath.Join(r.dir, "packages", name, version, "plugin.wasm")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		r.t.Fatalf("mkdir package: %v", err)
	}
	manifestData, err := jsonx.MarshalIndent(manifest)
	if err != nil {
		r.t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, append(manifestData, '\n'), 0o600); err != nil {
		r.t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(artifactPath, wasmBytes, 0o600); err != nil {
		r.t.Fatalf("write wasm: %v", err)
	}
	signer, err := trust.NewSigner(r.keyID, r.priv)
	if err != nil {
		r.t.Fatalf("NewSigner: %v", err)
	}
	entry, err := signer.SignDescriptor(trust.Descriptor{Name: name, Version: version, Source: string(plugin.SourceWASM)}, manifest, wasmBytes)
	if err != nil {
		r.t.Fatalf("SignDescriptor: %v", err)
	}
	ver := pkgmgr.Version{
		Version:        version,
		Source:         trust.SourceWASM,
		Manifest:       "packages/" + name + "/" + version + "/manifest.json",
		Artifact:       "packages/" + name + "/" + version + "/plugin.wasm",
		ManifestSHA256: entry.ManifestSHA256,
		ArtifactSHA256: entry.ArtifactSHA256,
		KeyID:          entry.KeyID,
		Signature:      entry.Signature,
	}
	found := false
	for i := range r.index.Packages {
		if r.index.Packages[i].Name == name {
			r.index.Packages[i].Versions = append(r.index.Packages[i].Versions, ver)
			found = true
			break
		}
	}
	if !found {
		r.index.Packages = append(r.index.Packages, pkgmgr.Package{Name: name, Versions: []pkgmgr.Version{ver}})
	}
	r.writeIndex()
}

type cliPluginFixture struct {
	t           *testing.T
	root        string
	configPath  string
	lockPath    string
	registryDir string
	installDir  string
	stateDir    string
	reg         *cliTestRegistry
}

func newCLIPluginFixture(t *testing.T) *cliPluginFixture {
	t.Helper()
	root := t.TempDir()
	var seed [ed25519.SeedSize]byte
	for i := range seed {
		seed[i] = byte(11 + i*5)
	}
	priv := ed25519.NewKeyFromSeed(seed[:])
	pub := priv.Public().(ed25519.PublicKey)
	keyID := "cli-key"
	pub64 := base64.StdEncoding.EncodeToString(pub)
	f := &cliPluginFixture{
		t:           t,
		root:        root,
		configPath:  filepath.Join(root, "config.yaml"),
		lockPath:    filepath.Join(root, "plugin.lock"),
		registryDir: filepath.Join(root, "registry"),
		installDir:  filepath.Join(root, "installed"),
		stateDir:    filepath.Join(root, "plugin-state"),
	}
	if err := os.MkdirAll(f.registryDir, 0o755); err != nil {
		t.Fatalf("mkdir registry: %v", err)
	}
	f.reg = &cliTestRegistry{t: t, dir: f.registryDir, keyID: keyID, priv: priv}
	f.reg.writeIndex()
	body := fmt.Sprintf(`version: 1
plugins:
  trust:
    keys:
      - id: %s
        public_key: %q
    lockfile: %q
    require_signature: true
  registry:
    sources:
      - name: local
        type: directory
        path: %q
    install_dir: %q
    state_dir: %q
    channel: stable
    retries: 0
    timeout: 5s
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
`, keyID, pub64, filepath.ToSlash(f.lockPath), filepath.ToSlash(f.registryDir), filepath.ToSlash(f.installDir), filepath.ToSlash(f.stateDir),
		filepath.ToSlash(filepath.Join(root, "spool")), filepath.ToSlash(filepath.Join(root, "outbox")), filepath.ToSlash(filepath.Join(root, "state")))
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return f
}

func (f *cliPluginFixture) installedConfig() *Config {
	f.t.Helper()
	cfg, err := LoadConfig(f.configPath)
	if err != nil {
		f.t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func runCLIPlugin(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runPluginCommand(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func decodeCLIJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(raw)), &out); err != nil {
		t.Fatalf("decode JSON: %v\nraw=%s", err, raw)
	}
	return out
}

func TestDoctorRedactsPluginRegistryTokenEnv(t *testing.T) {
	const token = "REGISTRY_DOCTOR_TOKEN_SENTINEL"
	t.Setenv("PKG_DOCTOR_TOKEN", token)
	cfg := &Config{PluginRegistry: pkgmgr.Config{Sources: []pkgmgr.SourceConfig{{
		Name: "team", Type: "https", URL: "https://example.com/index.json", TokenEnv: "PKG_DOCTOR_TOKEN",
	}}}}
	secrets := pluginRegistrySecrets(cfg)
	if len(secrets) != 1 || secrets[0] != token {
		t.Fatalf("pluginRegistrySecrets = %v", secrets)
	}
	// 未配置 token_env 时不收集空值。
	if got := pluginRegistrySecrets(&Config{PluginRegistry: pkgmgr.Config{Sources: []pkgmgr.SourceConfig{{Name: "local", Type: "directory", Path: "p"}}}}); len(got) != 0 {
		t.Fatalf("unexpected secrets = %v", got)
	}
}

func TestRemiliaPluginCLIEndToEnd(t *testing.T) {
	f := newCLIPluginFixture(t)
	f.reg.add("echo", "1.0.0", "", cliMinimalWasm("cli-1.0.0"))

	code, stdout, stderr := runCLIPlugin(t, "install", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("install exit=%d stderr=%s", code, stderr)
	}
	installed := decodeCLIJSON[pkgmgr.ChangeResult](t, stdout)
	if installed.Status != "installed" || installed.Version != "1.0.0" || installed.Plugin != "echo" {
		t.Fatalf("install result = %+v", installed)
	}
	cfg := f.installedConfig()
	if len(cfg.ExternalPlugins) != 1 || cfg.ExternalPlugins[0].Name != "echo" || cfg.ExternalPlugins[0].Version != "1.0.0" {
		t.Fatalf("installed config = %+v", cfg.ExternalPlugins)
	}
	var checkOut, checkErr bytes.Buffer
	if err := runWith(context.Background(), []string{"--check", "--config", f.configPath}, &checkOut, &checkErr); err != nil {
		t.Fatalf("--check after install: %v\nstderr=%s", err, checkErr.String())
	}

	// list / verify / sbom
	code, stdout, stderr = runCLIPlugin(t, "list", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("list exit=%d stderr=%s", code, stderr)
	}
	list := decodeCLIJSON[pkgmgr.ListReport](t, stdout)
	if len(list.Plugins) != 1 || list.Plugins[0].Status != "ok" || list.Plugins[0].Version != "1.0.0" || list.Plugins[0].LockfileVersion != "1.0.0" {
		t.Fatalf("list = %+v", list)
	}
	code, stdout, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("verify exit=%d stderr=%s", code, stderr)
	}
	verify := decodeCLIJSON[pkgmgr.VerifyReport](t, stdout)
	if !verify.OK || len(verify.Plugins) != 1 || verify.Plugins[0].Status != "ok" {
		t.Fatalf("verify = %+v", verify)
	}
	code, stdout, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--sbom")
	if code != 0 {
		t.Fatalf("verify --sbom exit=%d stderr=%s", code, stderr)
	}
	sbom := decodeCLIJSON[pkgmgr.SBOM](t, stdout)
	if sbom.Schema != 1 || len(sbom.Components) != 1 || sbom.Components[0].Name != "echo" {
		t.Fatalf("sbom = %+v", sbom)
	}
	if strings.Contains(stdout, "OK   ") {
		t.Fatalf("--sbom output contains human text: %s", stdout)
	}

	// outdated + update
	f.reg.add("echo", "1.1.0", "", cliMinimalWasm("cli-1.1.0"))
	code, stdout, stderr = runCLIPlugin(t, "outdated", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("outdated exit=%d stderr=%s", code, stderr)
	}
	outdated := decodeCLIJSON[pkgmgr.OutdatedReport](t, stdout)
	if len(outdated.Plugins) != 1 || outdated.Plugins[0].Status != "outdated" || outdated.Plugins[0].LatestVersion != "1.1.0" {
		t.Fatalf("outdated = %+v", outdated)
	}
	code, stdout, stderr = runCLIPlugin(t, "update", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("update exit=%d stderr=%s", code, stderr)
	}
	upd := decodeCLIJSON[cliUpdateReport](t, stdout)
	if len(upd.Plugins) != 1 || upd.Plugins[0].Status != "updated" || upd.Plugins[0].Version != "1.1.0" {
		t.Fatalf("update = %+v", upd)
	}
	code, stdout, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("verify after update exit=%d stderr=%s", code, stderr)
	}
	if verify = decodeCLIJSON[pkgmgr.VerifyReport](t, stdout); verify.Plugins[0].Version != "1.1.0" {
		t.Fatalf("verify after update = %+v", verify)
	}

	// rollback restores 1.0.0 and passes verify.
	code, stdout, stderr = runCLIPlugin(t, "rollback", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("rollback exit=%d stderr=%s", code, stderr)
	}
	rb := decodeCLIJSON[pkgmgr.ChangeResult](t, stdout)
	if rb.Status != "rolled-back" || rb.Version != "1.0.0" {
		t.Fatalf("rollback = %+v", rb)
	}
	code, stdout, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("verify after rollback exit=%d stderr=%s", code, stderr)
	}
	if verify = decodeCLIJSON[pkgmgr.VerifyReport](t, stdout); !verify.OK || verify.Plugins[0].Version != "1.0.0" {
		t.Fatalf("verify after rollback = %+v", verify)
	}

	// remove and check config clean.
	code, stdout, stderr = runCLIPlugin(t, "remove", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("remove exit=%d stderr=%s", code, stderr)
	}
	removed := decodeCLIJSON[pkgmgr.ChangeResult](t, stdout)
	if removed.Status != "removed" || removed.FromVersion != "1.0.0" {
		t.Fatalf("remove = %+v", removed)
	}
	if cfg = f.installedConfig(); len(cfg.ExternalPlugins) != 0 {
		t.Fatalf("config after remove = %+v", cfg.ExternalPlugins)
	}
	code, stdout, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("verify after remove exit=%d stderr=%s", code, stderr)
	}
	if verify = decodeCLIJSON[pkgmgr.VerifyReport](t, stdout); !verify.OK || len(verify.Plugins) != 0 {
		t.Fatalf("verify after remove = %+v", verify)
	}
	code, stdout, stderr = runCLIPlugin(t, "recover", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("recover exit=%d stderr=%s", code, stderr)
	}
	if rec := decodeCLIJSON[pkgmgr.RecoveryResult](t, stdout); rec.Recovered {
		t.Fatalf("recover with no pending transaction = %+v", rec)
	}

	// usage errors return 2 and write no stdout.
	for _, args := range [][]string{
		{"install", "--config", f.configPath},
		{"install", "--config", f.configPath, "--channel", "nightly", "echo"},
		{"unknown"},
	} {
		code, stdout, stderr = runCLIPlugin(t, args...)
		if code != 2 {
			t.Fatalf("args %v exit=%d stderr=%s, want 2", args, code, stderr)
		}
		if stdout != "" {
			t.Fatalf("args %v wrote stdout on usage error: %s", args, stdout)
		}
	}
}

func TestRemiliaCheckAndDoctorDetectPluginDriftWithoutRepair(t *testing.T) {
	f := newCLIPluginFixture(t)
	f.reg.add("echo", "1.0.0", "", cliMinimalWasm("doctor-1.0.0"))
	code, _, stderr := runCLIPlugin(t, "install", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("install exit=%d stderr=%s", code, stderr)
	}

	// 健康状态：--check 通过，doctor plugin-installations pass。
	var out, errOut bytes.Buffer
	if err := runWith(context.Background(), []string{"--check", "--config", f.configPath}, &out, &errOut); err != nil {
		t.Fatalf("--check healthy: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = runDoctorCommand([]string{"--config", f.configPath, "--json"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("doctor healthy exit=%d stderr=%s report=%s", code, errOut.String(), out.String())
	}
	report := decodeCLIJSON[doctor.Report](t, out.String())
	if check := reportCheck(t, report, "plugin-installations"); check.Status != doctor.StatusPass {
		t.Fatalf("plugin-installations healthy = %+v", check)
	}

	cfg := f.installedConfig()
	artifactPath := filepath.FromSlash(cfg.ExternalPlugins[0].Path)
	original := append([]byte(nil), mustReadTest(t, artifactPath)...)
	tampered := append([]byte(nil), original...)
	tampered[len(tampered)-1] ^= 0x7f
	if err := os.WriteFile(artifactPath, tampered, 0o600); err != nil {
		t.Fatalf("tamper artifact: %v", err)
	}

	errOut.Reset()
	err := runWith(context.Background(), []string{"--check", "--config", f.configPath}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "plugin") || !strings.Contains(err.Error(), "echo") {
		t.Fatalf("--check tampered artifact err = %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = runDoctorCommand([]string{"--config", f.configPath, "--json"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("doctor tampered exit=%d stderr=%s", code, errOut.String())
	}
	report = decodeCLIJSON[doctor.Report](t, out.String())
	failCheck := reportCheck(t, report, "plugin-installations")
	if failCheck.Status != doctor.StatusFail || !strings.Contains(failCheck.Message, "echo") {
		t.Fatalf("plugin-installations tampered = %+v", failCheck)
	}
	// doctor/--check 只读检查，不修复制品也不写新事务。
	if got := mustReadTest(t, artifactPath); !bytes.Equal(got, tampered) {
		t.Fatal("--check/doctor modified tampered artifact")
	}
	if _, statErr := os.Stat(filepath.Join(f.stateDir, "transaction.json")); !os.IsNotExist(statErr) {
		t.Fatalf("read-only checks created transaction journal: %v", statErr)
	}

	// 缺失制品同样被 --check/doctor 检出。
	if err := os.Remove(artifactPath); err != nil {
		t.Fatalf("remove artifact: %v", err)
	}
	errOut.Reset()
	err = runWith(context.Background(), []string{"--check", "--config", f.configPath}, &out, &errOut)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "read") && !strings.Contains(strings.ToLower(err.Error()), "missing") {
		t.Fatalf("--check missing artifact err = %v", err)
	}
	// remove 清理安装状态后可重新安装恢复健康。
	code, _, stderr = runCLIPlugin(t, "remove", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("remove drifted exit=%d stderr=%s", code, stderr)
	}
	code, _, stderr = runCLIPlugin(t, "install", "--config", f.configPath, "echo", "--json")
	if code != 0 {
		t.Fatalf("reinstall exit=%d stderr=%s", code, stderr)
	}
	out.Reset()
	errOut.Reset()
	code = runDoctorCommand([]string{"--config", f.configPath, "--json"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("doctor after reinstall exit=%d report=%s", code, out.String())
	}
}

func TestRemiliaPluginCrashJournalRecoveredByCLIAndCheck(t *testing.T) {
	f := newCLIPluginFixture(t)
	f.reg.add("echo", "1.0.0", "", cliMinimalWasm("recover-1.0.0"))
	if code, _, stderr := runCLIPlugin(t, "install", "--config", f.configPath, "echo", "--json"); code != 0 {
		t.Fatalf("install exit=%d stderr=%s", code, stderr)
	}
	cfg := f.installedConfig()
	artifactPath := filepath.FromSlash(cfg.ExternalPlugins[0].Path)
	original := append([]byte(nil), mustReadTest(t, artifactPath)...)

	writeCrashJournal := func(t *testing.T, tampered []byte) {
		t.Helper()
		stageDir := filepath.Join(f.stateDir, "tmp", "txn-cli-crash")
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			t.Fatalf("mkdir stage: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "old-0"), original, 0o600); err != nil {
			t.Fatalf("write old backup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "new-0"), tampered, 0o600); err != nil {
			t.Fatalf("write new staged: %v", err)
		}
		journal := struct {
			Schema    int    `json:"schema"`
			ID        string `json:"id"`
			Operation string `json:"operation"`
			Plugin    string `json:"plugin"`
			State     string `json:"state"`
			StageDir  string `json:"stage_dir"`
			Ops       []struct {
				Path      string `json:"path"`
				Mode      uint32 `json:"mode"`
				OldExists bool   `json:"old_exists"`
				NewExists bool   `json:"new_exists"`
				OldFile   string `json:"old_file"`
				NewFile   string `json:"new_file"`
			} `json:"ops"`
		}{
			Schema: 1, ID: "txn-cli-crash", Operation: "update", Plugin: "echo",
			State: "prepared", StageDir: "tmp/txn-cli-crash",
		}
		journal.Ops = append(journal.Ops, struct {
			Path      string `json:"path"`
			Mode      uint32 `json:"mode"`
			OldExists bool   `json:"old_exists"`
			NewExists bool   `json:"new_exists"`
			OldFile   string `json:"old_file"`
			NewFile   string `json:"new_file"`
		}{Path: artifactPath, Mode: 0o600, OldExists: true, NewExists: true, OldFile: "old-0", NewFile: "new-0"})
		data, err := jsonx.MarshalIndent(journal)
		if err != nil {
			t.Fatalf("marshal journal: %v", err)
		}
		if err := os.WriteFile(filepath.Join(f.stateDir, "transaction.json"), append(data, '\n'), 0o600); err != nil {
			t.Fatalf("write journal: %v", err)
		}
		if err := os.WriteFile(artifactPath, tampered, 0o600); err != nil {
			t.Fatalf("write tampered artifact: %v", err)
		}
	}

	tampered := append([]byte(nil), original...)
	tampered[len(tampered)-1] ^= 0x33
	writeCrashJournal(t, tampered)
	code, stdout, stderr := runCLIPlugin(t, "recover", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("recover exit=%d stderr=%s", code, stderr)
	}
	rec := decodeCLIJSON[pkgmgr.RecoveryResult](t, stdout)
	if !rec.Recovered || rec.Action != "rolled-back" || rec.Operation != "update" || rec.Plugin != "echo" {
		t.Fatalf("recover result = %+v", rec)
	}
	if got := mustReadTest(t, artifactPath); !bytes.Equal(got, original) {
		t.Fatal("recover did not restore original artifact")
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "transaction.json")); !os.IsNotExist(err) {
		t.Fatalf("journal remains after recover: %v", err)
	}

	// 再次制造准备态事务，由 remilia --check 启动自检前自动恢复。
	writeCrashJournal(t, tampered)
	var out, errOut bytes.Buffer
	if err := runWith(context.Background(), []string{"--check", "--config", f.configPath}, &out, &errOut); err != nil {
		t.Fatalf("--check with pending journal: %v\nstderr=%s", err, errOut.String())
	}
	if got := mustReadTest(t, artifactPath); !bytes.Equal(got, original) {
		t.Fatal("--check startup recovery did not restore original artifact")
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "transaction.json")); !os.IsNotExist(err) {
		t.Fatalf("journal remains after --check recovery: %v", err)
	}
	// 恢复后 verify 仍然通过。
	code, _, stderr = runCLIPlugin(t, "verify", "--config", f.configPath, "--json")
	if code != 0 {
		t.Fatalf("verify after recovery exit=%d stderr=%s", code, stderr)
	}
}

func reportCheck(t *testing.T, report doctor.Report, name string) doctor.Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("doctor check %q not found: %+v", name, report.Checks)
	return doctor.Check{}
}

func mustReadTest(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	return data
}

// cliMinimalWasm 构造可被 plugin/wasm 编译的最小模块（测试 fixture）。
func cliMinimalWasm(tag string) []byte {
	response := `{"schema":1,"effects":[]}`
	types := cliWasmVec(
		cliWasmFuncType([]byte{0x7f}, []byte{0x7f}),
		cliWasmFuncType([]byte{0x7f, 0x7f}, []byte{0x7e}),
	)
	functions := cliWasmVec(cliWasmU32(0), cliWasmU32(1))
	memory := cliWasmVec([]byte{0x00, 0x01})
	exports := cliWasmVec(
		cliWasmExport("memory", 0x02, 0),
		cliWasmExport("alloc", 0x00, 0),
		cliWasmExport("handle", 0x00, 1),
	)
	funcBody := func(body []byte) []byte {
		out := cliWasmU32(uint32(len(body)))
		return append(out, body...)
	}
	allocBody := append(cliWasmU32(0), append([]byte{0x41}, cliAppendSigned32(nil, 2048)...)...)
	allocBody = append(allocBody, 0x0b)
	packed := uint64(4096)<<32 | uint64(len(response))
	handleBody := append(cliWasmU32(0), append([]byte{0x42}, cliAppendSigned64(nil, int64(packed))...)...)
	handleBody = append(handleBody, 0x0b)
	code := cliWasmVec(funcBody(allocBody), funcBody(handleBody))
	data := cliWasmVec(
		cliWasmDataSegment(4096, []byte(response)),
		cliWasmDataSegment(8192, []byte(tag)),
	)
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, section := range [][]byte{
		cliWasmSection(1, types),
		cliWasmSection(3, functions),
		cliWasmSection(5, memory),
		cliWasmSection(7, exports),
		cliWasmSection(10, code),
		cliWasmSection(11, data),
	} {
		out = append(out, section...)
	}
	return out
}

func cliWasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, cliWasmU32(uint32(len(payload)))...)
	return append(out, payload...)
}

func cliWasmVec(items ...[]byte) []byte {
	out := cliWasmU32(uint32(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func cliWasmFuncType(params, results []byte) []byte {
	out := []byte{0x60}
	out = append(out, cliWasmU32(uint32(len(params)))...)
	out = append(out, params...)
	out = append(out, cliWasmU32(uint32(len(results)))...)
	return append(out, results...)
}

func cliWasmExport(name string, kind byte, index uint32) []byte {
	out := cliWasmU32(uint32(len(name)))
	out = append(out, name...)
	out = append(out, kind)
	return append(out, cliWasmU32(index)...)
}

func cliWasmDataSegment(offset uint32, data []byte) []byte {
	out := []byte{0x00, 0x41}
	out = append(out, cliAppendSigned32(nil, int32(offset))...)
	out = append(out, 0x0b)
	out = append(out, cliWasmU32(uint32(len(data)))...)
	return append(out, data...)
}

func cliWasmU32(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func cliAppendSigned32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func cliAppendSigned64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}
