package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
)

func doctorSecretConfig(root, secretRef, secretsBlock string) string {
	return fmt.Sprintf(`version: 1
node: {id: doctor-secrets}
admin: {listen: "127.0.0.1:18090"}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
egress:
  enabled: true
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: "https://hooks.example.com/remilia"
      secret: %s
%s`, filepath.Join(root, "spool"), filepath.Join(root, "outbox"), filepath.Join(root, "state"),
		filepath.Join(root, "dlq"), secretRef, secretsBlock)
}

func findDoctorCheck(report doctor.Report, name string) (doctor.Check, bool) {
	for _, check := range report.Checks {
		if check.Name == name {
			return check, true
		}
	}
	return doctor.Check{}, false
}

func TestDoctorSecretsOfflineExternalProviderNoNetworkAndOnlineConnectivity(t *testing.T) {
	const remoteSentinel = "REMOTE-VAULT-SECRET-429"
	var valueHits, healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			healthHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/app/egress":
			valueHits.Add(1)
			_, _ = w.Write([]byte(`{"value":"` + remoteSentinel + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	root := t.TempDir()
	secretsBlock := fmt.Sprintf(`secrets:
  timeout: 2s
  providers:
    vault:
      url: %q
      health_path: /health
`, srv.URL)
	path := writeConfig(t, doctorSecretConfig(root, "secret:vault/app/egress", secretsBlock))

	// 离线 doctor：不触网，外部 provider skipped，无密钥值泄漏。
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("offline doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if valueHits.Load() != 0 || healthHits.Load() != 0 {
		t.Fatalf("offline doctor performed network calls: value=%d health=%d", valueHits.Load(), healthHits.Load())
	}
	report := decodeDoctorReport(t, stdout.String())
	check, ok := findDoctorCheck(report, "secrets")
	if !ok || check.Status != doctor.StatusPass {
		t.Fatalf("secrets check = %+v (found=%v)", check, ok)
	}
	if !strings.Contains(check.Message, "skipped") && !strings.Contains(check.Message, "external") {
		t.Fatalf("offline secrets message = %q, want skipped external hint", check.Message)
	}
	if strings.Contains(stdout.String(), remoteSentinel) {
		t.Fatalf("offline doctor leaked remote secret: %s", stdout.String())
	}

	// 在线 doctor：验证 provider 配置/连通性并解析密钥。
	stdout.Reset()
	stderr.Reset()
	code = runDoctorCommand([]string{"--config", path, "--json", "--online"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("online doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if valueHits.Load() == 0 || healthHits.Load() == 0 {
		t.Fatalf("online doctor did not check provider: value=%d health=%d", valueHits.Load(), healthHits.Load())
	}
	report = decodeDoctorReport(t, stdout.String())
	check, ok = findDoctorCheck(report, "secrets")
	if !ok || check.Status != doctor.StatusPass {
		t.Fatalf("online secrets check = %+v (found=%v)", check, ok)
	}
	if strings.Contains(stdout.String(), remoteSentinel) {
		t.Fatalf("online doctor leaked secret: %s", stdout.String())
	}
}

func TestDoctorSecretsMissingAndExpiredLocalKeysFailWithoutLeak(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, dir string)
		want    string
	}{
		{
			name:    "missing-file",
			prepare: func(t *testing.T, dir string) {},
			want:    "egress.subscriptions[0].secret",
		},
		{
			name: "expired-file",
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "egress"), []byte("EXPIRED-SECRET-SENTINEL-429"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "egress.expires"), []byte("2000-01-01T00:00:00Z"), 0o600); err != nil {
					t.Fatalf("WriteFile expires: %v", err)
				}
			},
			want: "expired",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.prepare(t, dir)
			root := t.TempDir()
			secretsBlock := fmt.Sprintf(`secrets:
  providers:
    file:
      dir: %q
`, dir)
			path := writeConfig(t, doctorSecretConfig(root, "secret:file/egress", secretsBlock))
			var stdout, stderr strings.Builder
			code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("doctor exit = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			output := stdout.String()
			if !strings.Contains(strings.ToLower(output), strings.ToLower(tc.want)) {
				t.Fatalf("doctor output missing %q: %s", tc.want, output)
			}
			if strings.Contains(output, "EXPIRED-SECRET-SENTINEL-429") {
				t.Fatalf("doctor output leaked secret value: %s", output)
			}
		})
	}
}

func TestDoctorReportRedactsResolvedSecretValuesFromFailedChecks(t *testing.T) {
	const sentinel = "DOCTOR-RESOLVED-SENTINEL-429"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "egress-sentinel"), []byte(sentinel), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	root := t.TempDir()
	secretsBlock := fmt.Sprintf(`secrets:
  providers:
    file:
      dir: %q
`, dir)
	path := writeConfig(t, doctorSecretConfig(root, "secret:file/egress-sentinel", secretsBlock))
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	projected := projectDoctorConfig(cfg, path)
	report := doctor.Run(context.Background(), doctor.Input{
		Node:       "doctor-secrets",
		Config:     projected,
		ConfigPath: path,
		ConfigErr:  fmt.Errorf("config failure echoing %s", sentinel),
	})
	check, ok := findDoctorCheck(report, "config")
	if !ok || check.Status != doctor.StatusFail {
		t.Fatalf("config check = %+v (found=%v)", check, ok)
	}
	if strings.Contains(check.Message, sentinel) || strings.Contains(fmt.Sprintf("%+v", report), sentinel) {
		t.Fatalf("doctor report leaked resolved secret: %+v", report)
	}
	if !strings.Contains(check.Message, doctor.Redacted) {
		t.Fatalf("doctor report did not redact secret: %+v", check)
	}
}

func TestDoctorSecretsEncryptionReadinessAndMissingKeyConfigFailure(t *testing.T) {
	root := t.TempDir()
	keyHex := strings.Repeat("ab", 32)
	secretsBlock := fmt.Sprintf(`secrets:
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: hex:%s
`, keyHex)
	path := writeConfig(t, doctorSecretConfig(root, `"plain-egress-secret"`, secretsBlock))
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	check, ok := findDoctorCheck(report, "secrets")
	if !ok || check.Status != doctor.StatusPass {
		t.Fatalf("secrets check = %+v (found=%v)", check, ok)
	}
	if !strings.Contains(check.Message, "encryption ready") || !strings.Contains(check.Message, "active_key_id=k1") {
		t.Fatalf("encryption readiness message = %q", check.Message)
	}
	if strings.Contains(stdout.String(), keyHex) {
		t.Fatalf("doctor output leaked encryption key material: %s", stdout.String())
	}

	// 缺少密钥导致配置校验失败；错误不得包含密钥材料。
	badRoot := t.TempDir()
	badSecrets := `secrets:
  encryption:
    enabled: true
    active_key_id: k1
    keys:
      - id: k1
        key: "not-a-valid-key-SENTINEL-429"
`
	badPath := writeConfig(t, doctorSecretConfig(badRoot, `"plain-egress-secret"`, badSecrets))
	stdout.Reset()
	stderr.Reset()
	code = runDoctorCommand([]string{"--config", badPath, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("bad encryption doctor exit = %d, want 1", code)
	}
	if strings.Contains(stdout.String(), "not-a-valid-key-SENTINEL-429") {
		t.Fatalf("doctor config error leaked key material: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), doctor.Redacted) && !strings.Contains(stdout.String(), "<redacted>") && !strings.Contains(stdout.String(), "invalid key") && !strings.Contains(stdout.String(), "16, 24 or 32") {
		t.Fatalf("unexpected bad encryption output: %s", stdout.String())
	}
}
