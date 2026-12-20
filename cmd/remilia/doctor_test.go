package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type doctorConfigOptions struct {
	AdminListen   string
	Platform      string
	TelegramToken string
	Extra         string
}

func writeDoctorConfig(t *testing.T, opts doctorConfigOptions) string {
	t.Helper()
	root := t.TempDir()
	adminListen := opts.AdminListen
	if adminListen == "" {
		adminListen = "127.0.0.1:18090"
	}
	platform := opts.Platform
	if platform == "" {
		platform = "onebot"
	}
	platformBlock := "    onebot: {mode: reverse, listen: \"127.0.0.1:18080\"}\n"
	if platform == "telegram" {
		platformBlock = fmt.Sprintf("    telegram: {token: %q, mode: polling}\n", opts.TelegramToken)
	}
	body := fmt.Sprintf(`version: 1
node: {id: doctor-test}
admin: {listen: %q}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
accounts:
  - tenant: t
    platform: %s
    account: "1"
%s    spool_dir: %q
    outbox_dir: %q
    state_dir: %q
%s`,
		adminListen,
		platform,
		platformBlock,
		filepath.ToSlash(filepath.Join(root, "spool")),
		filepath.ToSlash(filepath.Join(root, "outbox")),
		filepath.ToSlash(filepath.Join(root, "state")),
		opts.Extra,
	)
	return writeConfig(t, body)
}

func decodeDoctorReport(t *testing.T, out string) doctor.Report {
	t.Helper()
	var report doctor.Report
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(out)), &report); err != nil {
		t.Fatalf("decode doctor report: %v\n%s", err, out)
	}
	return report
}

func TestParseDoctorArgs(t *testing.T) {
	opts, err := parseDoctorArgs([]string{
		"--config", "custom.yaml",
		"--json",
		"--online",
		"--account", "t/onebot/1",
		"--timeout", "2s",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseDoctorArgs: %v", err)
	}
	if opts.ConfigPath != "custom.yaml" || !opts.JSON || !opts.Online || opts.Account != "t/onebot/1" || opts.Timeout != 2*time.Second {
		t.Fatalf("unexpected options: %+v", opts)
	}

	if _, err := parseDoctorArgs(nil, io.Discard); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if opts, err := parseDoctorArgs(nil, io.Discard); err != nil || opts.Timeout != doctor.DefaultTimeout {
		t.Fatalf("default timeout = %v, %v", opts.Timeout, err)
	}
	for _, args := range [][]string{
		{"--timeout", "0s"},
		{"--timeout", "-1s"},
		{"extra"},
		{"--nope"},
	} {
		if _, err := parseDoctorArgs(args, io.Discard); err == nil {
			t.Fatalf("parseDoctorArgs(%v) should fail", args)
		}
	}
	if _, err := parseDoctorArgs([]string{"--help"}, io.Discard); err == nil {
		t.Fatal("--help should return flag.ErrHelp")
	}
}

func TestRunDoctorCommandJSON(t *testing.T) {
	path := writeDoctorConfig(t, doctorConfigOptions{})
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	trimmed := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		t.Fatalf("--json must print only JSON, got %q", trimmed)
	}
	if strings.Contains(stdout.String(), "[PASS]") {
		t.Fatalf("--json must not print human output: %s", stdout.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	if report.Summary.Fail != 0 || report.Summary.Unknown != 0 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if report.Node != "doctor-test" || report.Version != version {
		t.Fatalf("unexpected header: %+v", report)
	}
}

func TestRunDoctorCommandFailExitCode(t *testing.T) {
	path := writeDoctorConfig(t, doctorConfigOptions{AdminListen: "0.0.0.0:18090"})
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1; stderr = %s", code, stderr.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	if report.Summary.Fail != 1 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	// #285: a non-loopback admin listener without a token is now rejected by
	// config validation, so doctor reports a config failure before the admin
	// check can run. This is the intended fail-fast behavior for --check.
	found := false
	for _, check := range report.Checks {
		if check.Name == "config" && check.Status == doctor.StatusFail && strings.Contains(check.Message, "admin.tokens") {
			found = true
		}
	}
	if !found {
		t.Fatalf("config check should reject public admin without token: %+v", report.Checks)
	}
}

func TestRunDoctorCommandConfigError(t *testing.T) {
	path := writeConfig(t, `
version: 2
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:18080"}
`)
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	report := decodeDoctorReport(t, stdout.String())
	if report.Summary.Fail != 1 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if report.Checks[0].Name != "config" || report.Checks[0].Status != doctor.StatusFail {
		t.Fatalf("first check = %+v", report.Checks[0])
	}
	if !strings.Contains(report.Checks[0].Message, "unsupported version") {
		t.Fatalf("config message = %q", report.Checks[0].Message)
	}
}

func TestRunDoctorCommandConfigErrorRedaction(t *testing.T) {
	const secret = "CLI_SUPER_SECRET_VALUE"
	path := writeConfig(t, `
version: 1
admin:
  listen: "127.0.0.1:18090"
  tokens:
    - {name: owner, token: `+secret+`, role: owner}
ha:
  lease:
    ttl: `+secret+`
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:18080"}
`)
	var stdout, stderr strings.Builder
	if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if strings.Contains(stdout.String(), secret) {
		t.Fatalf("config error leaked token: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), doctor.Redacted) {
		t.Fatalf("expected redaction marker: %s", stdout.String())
	}
}

func TestRunDoctorCommandUsageExitCode(t *testing.T) {
	cases := [][]string{
		{"--timeout", "0s"},
		{"--timeout", "nope"},
		{"unexpected"},
		{"--nope"},
	}
	for _, args := range cases {
		var stdout, stderr strings.Builder
		if code := runDoctorCommand(args, &stdout, &stderr); code != 2 {
			t.Fatalf("args %v: exit = %d, want 2", args, code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("args %v: usage errors must not write stdout: %s", args, stdout.String())
		}
	}
}

func TestRunDoctorCommandNoSecretLeak(t *testing.T) {
	const token = "123456:DOCTOR_CLI_SECRET"
	path := writeDoctorConfig(t, doctorConfigOptions{Platform: "telegram", TelegramToken: token})
	var stdout, stderr strings.Builder
	if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), token) {
		t.Fatalf("JSON report leaked token: %s", stdout.String())
	}
}

func TestRunDoctorCommandOnlineSkipsWithoutNetwork(t *testing.T) {
	// 离线模式必须完全不联网；这里用 --online 之外的默认值确认 credentials 为 skip。
	path := writeDoctorConfig(t, doctorConfigOptions{})
	var stdout, stderr strings.Builder
	if code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	report := decodeDoctorReport(t, stdout.String())
	for _, check := range report.Checks {
		if check.Name == "platform-credentials" && check.Status != doctor.StatusSkip {
			t.Fatalf("offline credentials = %+v", check)
		}
	}
}

func TestDoctorAdminCheckOffline(t *testing.T) {
	path := writeDoctorConfig(t, doctorConfigOptions{})
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	registry, err := builtinRegistry()
	if err != nil {
		t.Fatalf("builtinRegistry: %v", err)
	}
	report := doctorAdminCheck(cfg, path, registry, nil)(context.Background())
	if report.Summary.Fail != 0 {
		t.Fatalf("unexpected failures: %+v", report.Summary)
	}
	for _, check := range report.Checks {
		if check.Name == "platform-credentials" && check.Status != doctor.StatusSkip {
			t.Fatalf("admin doctor must stay offline: %+v", check)
		}
	}
}

func TestBuiltinRegistryMatchesConfigExamplePlugins(t *testing.T) {
	registry, err := builtinRegistry()
	if err != nil {
		t.Fatalf("builtinRegistry: %v", err)
	}
	for _, name := range []string{"i18n", "ping", "welcome", "permission"} {
		if _, ok := registry.Manifest(name); !ok {
			t.Fatalf("builtin registry missing %q (known: %v)", name, registry.Names())
		}
	}
}

func TestProjectDoctorConfigRedisDefaultAddr(t *testing.T) {
	path := writeConfig(t, `
version: 1
state: {backend: redis}
ha:
  mode: process
  lease: {backend: memory}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	projected := projectDoctorConfig(cfg, path)
	if got := projected.State.Addr; got != "127.0.0.1:6379" {
		t.Fatalf("State.Addr = %q, want default 127.0.0.1:6379", got)
	}
}

// TestProjectDoctorConfigSpoolCredentials 回归 #305：doctor 必须复刻
// BuildSpool 的凭据解析，显式 ha.spool 凭据优先，否则继承 ha.lease。
func TestProjectDoctorConfigSpoolCredentials(t *testing.T) {
	cases := []struct {
		name      string
		spoolUser string
		spoolPass string
		wantUser  string
		wantPass  string
	}{
		{name: "falls back to lease", wantUser: "lease-user", wantPass: "lease-pass"},
		{
			name:      "explicit spool credentials win",
			spoolUser: "spool-user",
			spoolPass: "spool-pass",
			wantUser:  "spool-user",
			wantPass:  "spool-pass",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{HA: HAConfig{
				Lease: LeaseConfig{Backend: "redis", Username: "lease-user", Password: "lease-pass"},
				Spool: SpoolConfig{
					Backend:  "redis",
					Addr:     "redis.internal:6379",
					Username: tc.spoolUser,
					Password: tc.spoolPass,
				},
			}}
			projected := projectDoctorConfig(cfg, "config.yaml")
			if projected.Spool.Username != tc.wantUser || projected.Spool.Password != tc.wantPass {
				t.Fatalf("spool credentials = %q/%q, want %q/%q",
					projected.Spool.Username, projected.Spool.Password, tc.wantUser, tc.wantPass)
			}
		})
	}
}

// TestProjectDoctorConfigNodeModeSharedRedisCredentials 回归 #536：node 模式
// 显式 ha.spool 凭据必须投影到 state/spool/outbox，etcd/k8s 租约凭据只保留
// 在 lease 后端，绝不发送给 Redis 探测。
func TestProjectDoctorConfigNodeModeSharedRedisCredentials(t *testing.T) {
	cases := []struct {
		name       string
		leaseYAML  string
		spoolCreds string
		wantUser   string
		wantPass   string
		leaseUser  string
		leasePass  string
	}{
		{
			name:       "etcd lease with explicit shared credentials",
			leaseYAML:  `{backend: etcd, endpoints: ["etcd.internal:2379"], username: etcd-user, password: etcd-pass}`,
			spoolCreds: "    username: shared-user\n    password: shared-pass\n",
			wantUser:   "shared-user",
			wantPass:   "shared-pass",
			leaseUser:  "etcd-user",
			leasePass:  "etcd-pass",
		},
		{
			name:      "etcd lease credentials not projected to redis",
			leaseYAML: `{backend: etcd, endpoints: ["etcd.internal:2379"], username: etcd-user, password: etcd-pass}`,
			leaseUser: "etcd-user",
			leasePass: "etcd-pass",
		},
		{
			name:      "k8s lease credentials not projected to redis",
			leaseYAML: `{backend: k8s, username: k8s-user, password: k8s-pass}`,
			leaseUser: "k8s-user",
			leasePass: "k8s-pass",
		},
		{
			name:      "redis lease falls back to lease credentials",
			leaseYAML: `{backend: redis, addr: "redis.internal:6379", allow_unsafe_redis: true, username: lease-user, password: lease-pass}`,
			wantUser:  "lease-user",
			wantPass:  "lease-pass",
			leaseUser: "lease-user",
			leasePass: "lease-pass",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`
version: 1
state: {backend: redis}
ha:
  mode: node
  profile: standard
  lease: %s
  spool:
    backend: redis
    addr: "redis.internal:6379"
%s  outbox: {backend: redis}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`, tc.leaseYAML, tc.spoolCreds)
			path := writeConfig(t, body)
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			projected := projectDoctorConfig(cfg, path)
			for _, got := range []struct {
				name string
				user string
				pass string
			}{
				{"state", projected.State.Username, projected.State.Password},
				{"spool", projected.Spool.Username, projected.Spool.Password},
				{"outbox", projected.Outbox.Username, projected.Outbox.Password},
			} {
				if got.user != tc.wantUser || got.pass != tc.wantPass {
					t.Fatalf("%s credentials = %q/%q, want %q/%q", got.name, got.user, got.pass, tc.wantUser, tc.wantPass)
				}
			}
			if projected.Lease.Username != tc.leaseUser || projected.Lease.Password != tc.leasePass {
				t.Fatalf("lease credentials = %q/%q, want %q/%q",
					projected.Lease.Username, projected.Lease.Password, tc.leaseUser, tc.leasePass)
			}
		})
	}
}

func TestProjectDoctorConfigSQLitePath(t *testing.T) {
	root := t.TempDir()
	path := writeConfig(t, fmt.Sprintf(`
version: 1
state: {backend: sqlite, dir: %q}
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    state_dir: %q
`, filepath.ToSlash(filepath.Join(root, "base")), filepath.ToSlash(filepath.Join(root, "state"))))
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	projected := projectDoctorConfig(cfg, path)
	want := filepath.Join(root, "base", "t", "onebot", "1", "state.db")
	if got := projected.Accounts[0].StatePath; got != want {
		t.Fatalf("StatePath = %q, want %q", got, want)
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("projection must not create state.db: %v", err)
	}
}
