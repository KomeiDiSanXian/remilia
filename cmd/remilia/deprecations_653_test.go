package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

// 回归 #653：弃用配置告警与兼容别名（plugins.lang/admin.token）在 --check/doctor/启动/热加载输出且脱敏。
const legacyConfig653 = `version: 1
node: {id: deprecation-test}
admin:
  listen: "127.0.0.1:18090"
  token: "legacy-admin-token-653"
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
plugins:
  lang:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: "%STATE%/spool"
    outbox_dir: "%STATE%/outbox"
    state_dir: "%STATE%/state"
`

const modernConfig653 = `version: 1
node: {id: deprecation-test}
admin:
  listen: "127.0.0.1:18090"
  tokens:
    - {name: owner, token: "modern-owner-token-653", role: owner}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
plugins:
  i18n:
    enabled: false
accounts:
  - tenant: default
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: "%STATE%/spool"
    outbox_dir: "%STATE%/outbox"
    state_dir: "%STATE%/state"
`

func writeDeprecationConfig653(t *testing.T, template string) string {
	t.Helper()
	root := t.TempDir()
	body := strings.ReplaceAll(template, "%STATE%", filepath.ToSlash(root))
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckEmitsDeprecationWarningsOnce653(t *testing.T) {
	path := writeDeprecationConfig653(t, legacyConfig653)
	var stdout, stderr bytes.Buffer
	if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("--check legacy config: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("--check stdout = %q, want empty", stdout.String())
	}
	errOut := stderr.String()
	if strings.Count(errOut, "[warn] config: deprecated") != 2 {
		t.Fatalf("--check warnings = %q, want exactly 2", errOut)
	}
	for _, want := range []string{"plugins.lang", "admin.token", "remilia v2.9.0"} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("--check warnings missing %q: %q", want, errOut)
		}
	}
	if strings.Contains(errOut, "legacy-admin-token-653") {
		t.Fatalf("--check leaked admin token: %q", errOut)
	}

	// 同一配置重复 --check 仍恰好两条（无累积副作用），现代配置无告警。
	stdout.Reset()
	stderr.Reset()
	if err := runWith(t.Context(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("repeat --check: %v", err)
	}
	if strings.Count(stderr.String(), "[warn] config: deprecated") != 2 {
		t.Fatalf("repeat --check warnings = %q", stderr.String())
	}
	modernPath := writeDeprecationConfig653(t, modernConfig653)
	stdout.Reset()
	stderr.Reset()
	if err := runWith(t.Context(), []string{"--check", "--config", modernPath}, &stdout, &stderr); err != nil {
		t.Fatalf("--check modern config: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("--check modern stderr = %q, want empty", stderr.String())
	}
}

func TestDoctorDeprecationWarningsReported653(t *testing.T) {
	path := writeDeprecationConfig653(t, legacyConfig653)
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor exit = %d, stderr = %s, stdout = %s", code, stderr.String(), stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "legacy-admin-token-653") {
		t.Fatalf("doctor output leaked admin token")
	}
	report := decodeDoctorReport(t, stdout.String())
	foundConfig := false
	for _, check := range report.Checks {
		if check.Name != "config" {
			continue
		}
		foundConfig = true
		if check.Status != doctor.StatusPass {
			t.Fatalf("config check status = %s, message = %s", check.Status, check.Message)
		}
		if !strings.Contains(check.Message, "2 deprecation warnings") {
			t.Fatalf("doctor config check missing deprecation summary: %s", check.Message)
		}
		for _, want := range []string{"plugins.lang", "admin.token", "remilia v2.9.0"} {
			if !strings.Contains(check.Message, want) {
				t.Fatalf("doctor config check missing %q: %s", want, check.Message)
			}
		}
		raw, ok := check.Details["deprecation_warnings"].([]any)
		if !ok || len(raw) != 2 {
			t.Fatalf("doctor deprecation_warnings details = %#v", check.Details["deprecation_warnings"])
		}
	}
	if !foundConfig {
		t.Fatalf("doctor report missing config check: %+v", report.Checks)
	}
}

func TestStartupAndReloadWarnDeprecatedAliases653(t *testing.T) {
	path := writeDeprecationConfig653(t, legacyConfig653)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig legacy: %v", err)
	}
	var startup bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&startup, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg.LogDeprecationWarnings(logger)
	if strings.Count(startup.String(), "config: deprecated") != 2 {
		t.Fatalf("startup warnings = %q, want 2", startup.String())
	}

	// 热加载 accept 路径每条告警记录一次，且不泄露 token。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded bytes.Buffer
	r := &configReloader{logger: slog.New(slog.NewTextHandler(&reloaded, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	r.accept(raw, next, app.ConfigChangeClassification{})
	logged := reloaded.String()
	if strings.Count(logged, "config: deprecated") != 2 {
		t.Fatalf("reload warnings = %q, want 2", logged)
	}
	if strings.Contains(logged, "legacy-admin-token-653") {
		t.Fatalf("reload warning leaked token: %q", logged)
	}
}
