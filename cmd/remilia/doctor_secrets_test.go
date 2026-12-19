package main

// 回归 #550：对应修复/增强的确定性回归测试。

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

func doctor550SecretsConfig(root, vaultURL, telegramBase, mediaEndpoint, timeout string) string {
	return fmt.Sprintf(`version: 1
node: {id: doctor-550}
admin: {listen: "127.0.0.1:18090"}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
media:
  backend: object
  max_bytes: 1048576
  max_entries: 100
  ttl: 1h
  upload_ttl: 1h
  gc_interval: 1h
  object_store:
    endpoint: %q
    bucket: media-bucket
    region: us-east-1
    access_key: secret:vault/media/access
    secret_key: secret:vault/media/secret
    timeout: 2s
    max_retries: 0
accounts:
  - tenant: t
    platform: telegram
    account: "1"
    telegram:
      token: secret:vault/app/telegram-token
      base_url: %q
      mode: polling
    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
secrets:
  timeout: %s
  providers:
    vault:
      url: %q
      health_path: /health
`, mediaEndpoint, telegramBase,
		filepath.Join(root, "spool"), filepath.Join(root, "outbox"), filepath.Join(root, "state"),
		timeout, vaultURL)
}

func TestDoctorOnlineResolvesExternalSecretsBeforePlatformAndMediaProbes550(t *testing.T) {
	const (
		resolvedToken  = "123456:DOCTOR550_RESOLVED_TOKEN"
		resolvedAccess = "DOCTOR550_ACCESS_KEY"
		resolvedSecret = "DOCTOR550_SECRET_KEY"
	)
	var vaultHits, platformReqs, mediaReqs atomic.Int32
	var badPlatform, badMedia atomic.Bool
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vaultHits.Add(1)
		switch r.URL.Path {
		case "/vault/health":
			w.WriteHeader(http.StatusOK)
		case "/vault/app/telegram-token":
			_, _ = w.Write([]byte(`{"value":"` + resolvedToken + `"}`))
		case "/vault/media/access":
			_, _ = w.Write([]byte(`{"value":"` + resolvedAccess + `"}`))
		case "/vault/media/secret":
			_, _ = w.Write([]byte(`{"value":"` + resolvedSecret + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(vault.Close)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		platformReqs.Add(1)
		if strings.Contains(r.URL.Path, "secret:") || strings.Contains(r.URL.Path, "vault") {
			badPlatform.Store(true)
		}
		if r.URL.Path != "/bot"+resolvedToken+"/getMe" {
			badPlatform.Store(true)
			http.Error(w, `{"ok":false,"error_code":401,"description":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"username":"doctor550"}}`))
	}))
	t.Cleanup(platform.Close)
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaReqs.Add(1)
		if r.Method != http.MethodHead || r.URL.Path != "/media-bucket" {
			badMedia.Store(true)
		}
		auth := r.Header.Get("Authorization")
		if !strings.Contains(auth, resolvedAccess) || strings.Contains(auth, "secret:") || strings.Contains(auth, "vault") {
			badMedia.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(media.Close)

	root := t.TempDir()
	path := writeConfig(t, doctor550SecretsConfig(root, vault.URL+"/vault", platform.URL, media.URL, "2s"))

	input := doctorInputFromFlags(doctorOptions{ConfigPath: path, Online: true, Timeout: doctor.DefaultTimeout})
	if input.ConfigErr != nil || input.SecretResolveErr != nil {
		t.Fatalf("doctorInputFromFlags online = ConfigErr %v, SecretResolveErr %v", input.ConfigErr, input.SecretResolveErr)
	}
	if input.Config == nil || len(input.Config.Accounts) != 1 {
		t.Fatalf("projected config missing account: %+v", input.Config)
	}
	if got := input.Config.Accounts[0].Telegram.Token; got != resolvedToken {
		t.Fatalf("projected telegram token = %q, want resolved token", got)
	}
	if got := input.Config.Media.ObjectStore.AccessKey; got != resolvedAccess {
		t.Fatalf("projected media access_key = %q, want resolved access key", got)
	}
	if got := input.Config.Media.ObjectStore.SecretKey; got != resolvedSecret {
		t.Fatalf("projected media secret_key = %q, want resolved secret key", got)
	}
	if platformReqs.Load() != 0 || mediaReqs.Load() != 0 {
		t.Fatalf("projection performed probes: platform=%d media=%d", platformReqs.Load(), mediaReqs.Load())
	}

	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json", "--online"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("online doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if platformReqs.Load() != 1 || mediaReqs.Load() != 1 {
		t.Fatalf("online probe counts platform=%d media=%d, want 1/1", platformReqs.Load(), mediaReqs.Load())
	}
	if badPlatform.Load() || badMedia.Load() {
		t.Fatalf("online probes observed unresolved reference or wrong endpoint (platform=%v media=%v)", badPlatform.Load(), badMedia.Load())
	}
	report := decodeDoctorReport(t, stdout.String())
	for name, want := range map[string]doctor.Status{
		"secrets":              doctor.StatusPass,
		"platform-credentials": doctor.StatusPass,
		"media-backend":        doctor.StatusPass,
	} {
		check, ok := findDoctorCheck(report, name)
		if !ok || check.Status != want {
			t.Fatalf("%s check = %+v (found=%v), want %s", name, check, ok, want)
		}
	}
	for _, leaked := range []string{resolvedToken, resolvedAccess, resolvedSecret, "secret:vault/"} {
		if strings.Contains(stdout.String(), leaked) {
			t.Fatalf("online doctor output leaked %q: %s", leaked, stdout.String())
		}
	}

	// 离线模式必须保持零外部 provider/平台/对象存储请求，且不泄漏解析值。
	beforeVault, beforePlatform, beforeMedia := vaultHits.Load(), platformReqs.Load(), mediaReqs.Load()
	stdout.Reset()
	stderr.Reset()
	code = runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("offline doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if vaultHits.Load() != beforeVault || platformReqs.Load() != beforePlatform || mediaReqs.Load() != beforeMedia {
		t.Fatalf("offline doctor performed external calls: vault=%d->%d platform=%d->%d media=%d->%d",
			beforeVault, vaultHits.Load(), beforePlatform, platformReqs.Load(), beforeMedia, mediaReqs.Load())
	}
	for _, leaked := range []string{resolvedToken, resolvedAccess, resolvedSecret} {
		if strings.Contains(stdout.String(), leaked) {
			t.Fatalf("offline doctor output leaked %q: %s", leaked, stdout.String())
		}
	}
}

func TestDoctorOnlineProviderFailureRedactsAndSkipsProbes550(t *testing.T) {
	cases := []struct {
		name    string
		timeout string
		handler http.HandlerFunc
	}{
		{
			name:    "denied",
			timeout: "2s",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "forbidden", http.StatusForbidden)
			},
		},
		{
			name:    "timeout",
			timeout: "50ms",
			handler: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				resolvedToken  = "DOCTOR550_MUST_NOT_APPEAR_TOKEN"
				resolvedAccess = "DOCTOR550_MUST_NOT_APPEAR_ACCESS"
				resolvedSecret = "DOCTOR550_MUST_NOT_APPEAR_SECRET"
			)
			var platformReqs, mediaReqs atomic.Int32
			vault := httptest.NewServer(tc.handler)
			t.Cleanup(vault.Close)
			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				platformReqs.Add(1)
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"should-not-be-called"}}`))
			}))
			t.Cleanup(platform.Close)
			media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mediaReqs.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(media.Close)

			root := t.TempDir()
			path := writeConfig(t, doctor550SecretsConfig(root, vault.URL+"/vault", platform.URL, media.URL, tc.timeout))
			var stdout, stderr strings.Builder
			code := runDoctorCommand([]string{"--config", path, "--json", "--online"}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("online provider failure exit = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			if platformReqs.Load() != 0 || mediaReqs.Load() != 0 {
				t.Fatalf("provider failure sent probe requests: platform=%d media=%d", platformReqs.Load(), mediaReqs.Load())
			}
			report := decodeDoctorReport(t, stdout.String())
			secretsCheck, ok := findDoctorCheck(report, "secrets")
			if !ok || secretsCheck.Status != doctor.StatusFail {
				t.Fatalf("secrets check = %+v (found=%v), want fail", secretsCheck, ok)
			}
			credCheck, ok := findDoctorCheck(report, "platform-credentials")
			if !ok || credCheck.Status != doctor.StatusFail ||
				!strings.Contains(credCheck.Message, "secret resolution failed") ||
				strings.Contains(credCheck.Message, "getMe") {
				t.Fatalf("platform-credentials check = %+v (found=%v), want secret resolution failure not platform probe", credCheck, ok)
			}
			mediaCheck, ok := findDoctorCheck(report, "media-backend")
			if !ok || mediaCheck.Status != doctor.StatusFail || !strings.Contains(mediaCheck.Message, "secret resolution failed") {
				t.Fatalf("media-backend check = %+v (found=%v), want secret resolution failure", mediaCheck, ok)
			}
			output := stdout.String()
			for _, leaked := range []string{resolvedToken, resolvedAccess, resolvedSecret} {
				if strings.Contains(output, leaked) {
					t.Fatalf("provider failure report leaked %q: %s", leaked, output)
				}
			}
			if strings.Contains(output, "secret:vault/") {
				t.Fatalf("provider failure report leaked unresolved reference text: %s", output)
			}
		})
	}
}
