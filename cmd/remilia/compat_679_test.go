package main

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

// #679：v2.0 前未发布的 plugins.lang / admin.token 别名移除后，--check /
// doctor / 启动 / 热加载统一拒绝并给出迁移路径，不再输出未发布移除窗口告警。
const preReleaseLegacyConfig679 = `version: 1
node: {id: pre-release-compat-679}
admin:
  listen: "127.0.0.1:18090"
  token: "legacy-admin-token-679"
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

const modernConfig679 = `version: 1
node: {id: pre-release-compat-679}
admin:
  listen: "127.0.0.1:18090"
  tokens:
    - {name: owner, token: "modern-owner-token-679", role: owner}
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

func writePreReleaseConfig679(t *testing.T, template string) string {
	t.Helper()
	root := t.TempDir()
	body := strings.ReplaceAll(template, "%STATE%", filepath.ToSlash(root))
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckRejectsPreReleaseConfigAliases679(t *testing.T) {
	legacyPath := writePreReleaseConfig679(t, preReleaseLegacyConfig679)
	var stdout, stderr bytes.Buffer
	err := runWith(t.Context(), []string{"--check", "--config", legacyPath}, &stdout, &stderr)
	if err == nil {
		t.Fatal("--check accepted pre-release aliases")
	}
	if stdout.Len() != 0 || strings.Contains(stderr.String(), "[warn]") {
		t.Fatalf("--check legacy stdout=%q stderr=%q, want no warnings", stdout.String(), stderr.String())
	}
	if strings.Contains(err.Error(), "legacy-admin-token-679") || strings.Contains(stderr.String(), "legacy-admin-token-679") {
		t.Fatal("--check error leaked admin token")
	}

	adminOnlyPath := writePreReleaseConfig679(t, strings.Replace(preReleaseLegacyConfig679, "plugins:\n  lang:\n    enabled: false\n", "", 1))
	err = runWith(t.Context(), []string{"--check", "--config", adminOnlyPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("--check admin.token error = %v, want unknown field token", err)
	}

	langPath := writePreReleaseConfig679(t, strings.Replace(preReleaseLegacyConfig679, `  token: "legacy-admin-token-679"`+"\n", "", 1))
	err = runWith(t.Context(), []string{"--check", "--config", langPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "plugins.lang was removed before v2.0") ||
		!strings.Contains(err.Error(), "plugins.i18n") {
		t.Fatalf("--check plugins.lang error = %v, want migration guidance", err)
	}

	modernPath := writePreReleaseConfig679(t, modernConfig679)
	stdout.Reset()
	stderr.Reset()
	if err := runWith(t.Context(), []string{"--check", "--config", modernPath}, &stdout, &stderr); err != nil {
		t.Fatalf("--check modern config: %v", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("--check modern output stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
	}
}

func TestDoctorRejectsPreReleaseConfigAliases679(t *testing.T) {
	legacyPath := writePreReleaseConfig679(t, preReleaseLegacyConfig679)
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", legacyPath, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "legacy-admin-token-679") {
		t.Fatal("doctor output leaked admin token")
	}
	report := decodeDoctorReport(t, stdout.String())
	foundConfig := false
	for _, check := range report.Checks {
		if check.Name != "config" {
			continue
		}
		foundConfig = true
		if check.Status != doctor.StatusFail {
			t.Fatalf("config check status = %s, message = %s", check.Status, check.Message)
		}
		if _, ok := check.Details["deprecation_warnings"]; ok {
			t.Fatalf("doctor still reports deprecation_warnings: %#v", check.Details)
		}
	}
	if !foundConfig {
		t.Fatalf("doctor report missing config check: %+v", report.Checks)
	}

	langOnlyPath := writePreReleaseConfig679(t, strings.Replace(preReleaseLegacyConfig679, `  token: "legacy-admin-token-679"`+"\n", "", 1))
	stdout.Reset()
	stderr.Reset()
	code = runDoctorCommand([]string{"--config", langOnlyPath, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doctor plugins.lang exit = %d, want 1; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	langReport := decodeDoctorReport(t, stdout.String())
	if len(langReport.Checks) == 0 || langReport.Checks[0].Name != "config" ||
		langReport.Checks[0].Status != doctor.StatusFail ||
		!strings.Contains(langReport.Checks[0].Message, "plugins.lang") {
		t.Fatalf("doctor plugins.lang report = %+v", langReport.Checks)
	}

	modernPath := writePreReleaseConfig679(t, modernConfig679)
	stdout.Reset()
	stderr.Reset()
	code = runDoctorCommand([]string{"--config", modernPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor modern exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if strings.Contains(stdout.String(), "deprecation") {
		t.Fatalf("doctor modern report mentions deprecation: %s", stdout.String())
	}
}

func TestStartupAndReloadRejectPreReleaseConfigAliases679(t *testing.T) {
	if _, err := app.ParseConfig([]byte(preReleaseLegacyConfig679)); err == nil {
		t.Fatal("startup parser accepted pre-release aliases")
	}
	modernPath := writePreReleaseConfig679(t, modernConfig679)
	cfg, err := LoadConfig(modernPath)
	if err != nil {
		t.Fatalf("LoadConfig modern: %v", err)
	}
	if cfg.AdminPrimaryToken() != "modern-owner-token-679" {
		t.Fatalf("AdminPrimaryToken = %q", cfg.AdminPrimaryToken())
	}
	raw, err := os.ReadFile(modernPath)
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("reload ParseConfig modern: %v", err)
	}
	r := &configReloader{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r.accept(raw, next, app.ConfigChangeClassification{})
	legacyRaw := []byte(strings.ReplaceAll(preReleaseLegacyConfig679, "%STATE%", t.TempDir()))
	if _, err := ParseConfig(legacyRaw); err == nil {
		t.Fatal("reload parser accepted pre-release aliases")
	}
}
