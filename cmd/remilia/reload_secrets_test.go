package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/secret"
)

type receivedWebhook struct {
	signature string
	timestamp string
	body      []byte
}

func startEgressReceiver(t *testing.T) (*httptest.Server, <-chan receivedWebhook) {
	t.Helper()
	received := make(chan receivedWebhook, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case received <- receivedWebhook{
			signature: r.Header.Get(egress.HeaderSignature),
			timestamp: r.Header.Get(egress.HeaderTimestamp),
			body:      body,
		}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, received
}

func secretEgressConfig(secretDir, egressName, dlqDir, receiverURL string) string {
	return fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
secrets:
  providers:
    file:
      dir: %q
egress:
  enabled: true
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: %q
      secret: secret:file/%s@v2
      secret_previous: secret:file/%s@v1
`, secretDir, dlqDir, receiverURL, egressName, egressName)
}

func waitReceived(t *testing.T, ch <-chan receivedWebhook) receivedWebhook {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for egress delivery")
		return receivedWebhook{}
	}
}

func testEnvelope(id string) egress.Envelope {
	ev := event.Event{
		Schema:     1,
		ID:         id,
		DedupKey:   "dedup-" + id,
		Kind:       event.KindGroupMessage,
		Tenant:     "default",
		Platform:   "onebot",
		Account:    "10001",
		OccurredAt: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Chat:       event.Chat{ID: "chat-1", IsGroup: true},
		Sender:     event.User{ID: "user-1"},
	}
	return egress.EnvelopeForEvent(ev)
}

func TestConfigReloadHotAppliesEgressSecretRotationWithoutRestart(t *testing.T) {
	secretDir := t.TempDir()
	const oldSecret = "EGRESS-OLD-SECRET-429"
	const newSecret = "EGRESS-NEW-SECRET-429"
	writeFile := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(secretDir, name), []byte(value), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}
	writeFile("egress@v1", oldSecret)
	writeFile("egress@v2", oldSecret)
	// 初始生效 v1，轮换后同一 dispatcher 使用 v2（无需重启）。
	srv, received := startEgressReceiver(t)
	dlqDir := filepath.Join(t.TempDir(), "dlq")
	rawInitial := []byte(secretEgressConfig(secretDir, "egress", dlqDir, srv.URL))
	initialCfg, err := ParseConfig(rawInitial)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	if initialCfg.Egress.Subscriptions[0].Secret != oldSecret {
		t.Fatalf("initial egress secret = %+v", initialCfg.Egress.Subscriptions[0])
	}
	dispatcher, err := app.BuildEgress(initialCfg, discardLogger())
	if err != nil {
		t.Fatalf("BuildEgress: %v", err)
	}
	if dispatcher == nil {
		t.Fatal("egress dispatcher is nil")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = dispatcher.Close(ctx)
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	registry := secret.NewRegistry(initialCfg.SecretValues()...)
	reloader, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
		Interval: time.Second,
		Logger:   logger,
		Initial:  initialCfg,
		ApplyConfig: func(previous, next *Config) error {
			registry.Add(next.SecretValues()...)
			if app.SecretOnlyEgressChange(previous, next) {
				settings, err := next.EgressSettings()
				if err != nil {
					return err
				}
				return dispatcher.UpdateSecrets(settings)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}

	publishAndVerify := func(id string) receivedWebhook {
		t.Helper()
		dispatcher.Publish(context.Background(), testEnvelope(id))
		return waitReceived(t, received)
	}
	first := publishAndVerify("delivery-1")
	if err := egress.VerifySignature(first.signature, first.timestamp, first.body, time.Now(), 5*time.Minute, oldSecret); err != nil {
		t.Fatalf("first delivery not signed with old secret: %v", err)
	}
	if err := egress.VerifySignature(first.signature, first.timestamp, first.body, time.Now(), 5*time.Minute, newSecret); err == nil {
		t.Fatalf("first delivery unexpectedly verified with new secret")
	}

	// 轮换文件内容并重写配置引用（@v2 值变为 newSecret），热重载不要求重启。
	writeFile("egress@v2", newSecret)
	rawNext := []byte(secretEgressConfig(secretDir, "egress", dlqDir, srv.URL))
	if err := reloader.Reload(rawNext); err != nil {
		t.Fatalf("Reload rotated config: %v", err)
	}
	status := reloader.Health()
	if status.Error != "" {
		t.Fatalf("reload status error = %q", status.Error)
	}
	if len(status.RestartRequired) != 0 {
		t.Fatalf("secret-only egress rotation should not restart: %+v", status.RestartRequired)
	}
	second := publishAndVerify("delivery-2")
	if err := egress.VerifySignature(second.signature, second.timestamp, second.body, time.Now(), 5*time.Minute, newSecret); err != nil {
		t.Fatalf("delivery after hot reload not signed with new secret: %v", err)
	}
	if err := egress.VerifySignature(second.signature, second.timestamp, second.body, time.Now(), 5*time.Minute, oldSecret); err == nil {
		t.Fatalf("delivery after hot reload still verified with old secret")
	}
}

func TestConfigReloadUnsupportedSecretPathsReportRestartRequiredDiagnostics(t *testing.T) {
	base := func(token, egressURL string) []byte {
		return []byte(fmt.Sprintf(`
logging: {level: info, format: text}
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:18080"
      token: %q
egress:
  enabled: true
  dlq_dir: %q
  subscriptions:
    - name: audit
      url: %q
      secret: "egress-secret-value"
`, token, filepath.Join(t.TempDir(), "dlq"), egressURL))
	}
	initialRaw := base("account-token-v1", "https://hooks.example.com/a")
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	reloader, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
		Interval: time.Second,
		Logger:   logger,
		Initial:  initialCfg,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	// 账号 token 与 egress URL 变化（非可热重载密钥路径）-> restart_required + 诊断。
	nextRaw := base("account-token-v2-SENTINEL", "https://hooks.example.com/b")
	if err := reloader.Reload(nextRaw); err != nil {
		t.Fatalf("Reload unsupported secret path: %v", err)
	}
	status := reloader.Health()
	if status.Error != "" {
		t.Fatalf("status error = %q", status.Error)
	}
	if !strings.Contains(strings.Join(status.RestartRequired, ","), "accounts") {
		t.Fatalf("restart_required missing accounts: %+v", status.RestartRequired)
	}
	if !strings.Contains(strings.Join(status.RestartRequired, ","), "egress") {
		t.Fatalf("restart_required missing egress: %+v", status.RestartRequired)
	}
	diag := strings.Join(status.RestartDiagnostics, " | ")
	if !strings.Contains(diag, "accounts:") || !strings.Contains(diag, "restart required") ||
		!strings.Contains(diag, "egress:") || !strings.Contains(diag, "only subscription secrets hot-reload") {
		t.Fatalf("restart diagnostics = %q", diag)
	}
	if strings.Contains(diag, "account-token-v2-SENTINEL") || strings.Contains(logBuf.String(), "account-token-v2-SENTINEL") {
		t.Fatalf("restart diagnostics/log leaked secret value: diag=%q logs=%s", diag, logBuf.String())
	}
}

func TestReloadRejectsUnresolvedSecretRefWithPathOnlyNoValueLeak(t *testing.T) {
	secretDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretDir, "token@v1"), []byte("VALID-TOKEN-SENTINEL-429"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	makeBody := func(ref string) []byte {
		return []byte(fmt.Sprintf(`
accounts:
  - tenant: default
    platform: telegram
    account: "20002"
    telegram:
      token: %s
      mode: polling
secrets:
  providers:
    file:
      dir: %q
`, ref, secretDir))
	}
	initialRaw := makeBody("secret:file/token@v1")
	initialCfg, err := ParseConfig(initialRaw)
	if err != nil {
		t.Fatalf("ParseConfig initial: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	reloader, err := newConfigReloader(reloadOptions{
		Enabled:  false,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
		Interval: time.Second,
		Logger:   logger,
		Initial:  initialCfg,
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	missingRaw := makeBody("secret:file/missing@v1")
	err = reloader.Reload(missingRaw)
	if err == nil {
		t.Fatal("Reload with missing secret ref should fail")
	}
	if !strings.Contains(err.Error(), "accounts[0].telegram.token") {
		t.Fatalf("reload error missing config path: %v", err)
	}
	if strings.Contains(err.Error(), "VALID-TOKEN-SENTINEL-429") {
		t.Fatalf("reload error leaked old value: %v", err)
	}
	status := reloader.Health()
	if status.Error == "" || strings.Contains(status.Error, "VALID-TOKEN-SENTINEL-429") {
		t.Fatalf("health error = %q", status.Error)
	}
	if strings.Contains(logBuf.String(), "VALID-TOKEN-SENTINEL-429") {
		t.Fatalf("reload logs leaked secret: %s", logBuf.String())
	}
	// 旧配置保持生效，仍可发布/解析引用值。
	if got := reloader.current.Accounts[0].Telegram.Token; got != "VALID-TOKEN-SENTINEL-429" {
		t.Fatalf("current config changed after rejected reload: %q", got)
	}

	// --check 同样失败且仅报告配置路径。
	badPath := writeConfig(t, string(missingRaw))
	var stdout, stderr bytes.Buffer
	err = runWith(context.Background(), []string{"--config", badPath, "--check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check should reject unresolved secret reference")
	}
	if !strings.Contains(err.Error(), "accounts[0].telegram.token") {
		t.Fatalf("--check error missing path: %v", err)
	}
	if strings.Contains(err.Error(), "VALID-TOKEN-SENTINEL-429") || strings.Contains(stdout.String(), "VALID-TOKEN-SENTINEL-429") {
		t.Fatalf("--check leaked secret value: err=%v out=%s", err, stdout.String())
	}

	// 插件 ConfigSchema 校验错误同样不得泄漏解析后的密钥值。
	pluginDir := t.TempDir()
	pluginSecret := "PLUGIN-SENTINEL-429"
	if err := os.WriteFile(filepath.Join(pluginDir, "bad-grace"), []byte(pluginSecret), 0o600); err != nil {
		t.Fatalf("WriteFile plugin secret: %v", err)
	}
	pluginPath := writeConfig(t, fmt.Sprintf(`
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
secrets:
  providers:
    file:
      dir: %q
plugins:
  updater:
    boot_grace: secret:file/bad-grace
`, pluginDir))
	stdout.Reset()
	stderr.Reset()
	err = runWith(context.Background(), []string{"--config", pluginPath, "--check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check should reject invalid plugin duration")
	}
	if strings.Contains(err.Error(), pluginSecret) || strings.Contains(stderr.String(), pluginSecret) {
		t.Fatalf("--check plugin error leaked resolved secret: err=%v stderr=%s", err, stderr.String())
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("--check plugin error missing redaction marker: %v", err)
	}
}
