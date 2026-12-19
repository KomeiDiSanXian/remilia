package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
)

func readRepoFile(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(append([]string{"..", ".."}, parts...)...)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func extractCommentedBlock(t *testing.T, content, startMarker, endMarker string) string {
	t.Helper()
	var out []string
	in := false
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == startMarker {
			in = true
			continue
		}
		if trimmed == endMarker {
			if !in {
				t.Fatalf("end marker %q without start", endMarker)
			}
			break
		}
		if !in {
			continue
		}
		line = strings.TrimPrefix(line, "# ")
		line = strings.TrimPrefix(line, "#")
		out = append(out, line)
	}
	if len(out) == 0 {
		t.Fatalf("empty commented block between %q and %q", startMarker, endMarker)
	}
	return strings.Join(out, "\n") + "\n"
}

func extractYAMLBlockAfter(t *testing.T, content, heading string) string {
	t.Helper()
	idx := strings.Index(content, heading)
	if idx < 0 {
		t.Fatalf("heading %q not found", heading)
	}
	rest := content[idx:]
	start := strings.Index(rest, "```yaml\n")
	if start < 0 {
		t.Fatal("yaml code fence not found after heading")
	}
	rest = rest[start+len("```yaml\n"):]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatal("unterminated yaml code fence")
	}
	return rest[:end]
}

// TestConfigExampleNodeModeSnippetPassesCheck551 回归 #551：config.example.yaml
// 中的 node 模式示例必须是完整可解析的（顶层 state.backend: redis 与显式
// state.addr/ha.spool.addr/ha.outbox.addr），复制后能通过 --check。
func TestConfigExampleNodeModeSnippetPassesCheck551(t *testing.T) {
	t.Setenv("ETCD_USERNAME", "")
	t.Setenv("ETCD_PASSWORD", "")
	t.Setenv("REDIS_USERNAME", "")
	t.Setenv("REDIS_PASSWORD", "")
	raw := readRepoFile(t, "config.example.yaml")
	snippet := extractCommentedBlock(t, raw,
		"# --- node 模式示例开始（#551）---",
		"# --- node 模式示例结束（#551）---")
	path := writeConfig(t, snippet)

	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("config.example node-mode snippet failed --check: %v (stderr=%s)", err, stderr.String())
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig node snippet: %v", err)
	}
	if cfg.HA.Mode != "node" || cfg.HA.Lease.Backend != "etcd" {
		t.Fatalf("node snippet ha = mode:%q lease:%q, want node/etcd", cfg.HA.Mode, cfg.HA.Lease.Backend)
	}
	if cfg.State.Backend != "redis" || cfg.HA.Spool.Backend != "redis" || cfg.HA.Outbox.Backend != "redis" {
		t.Fatalf("node snippet backends = state:%q spool:%q outbox:%q, want redis/redis/redis",
			cfg.State.Backend, cfg.HA.Spool.Backend, cfg.HA.Outbox.Backend)
	}
	if cfg.State.Addr == "" || cfg.State.Addr != cfg.HA.Spool.Addr || cfg.State.Addr != cfg.HA.Outbox.Addr {
		t.Fatalf("node snippet shared addresses must be explicit and equal: state=%q spool=%q outbox=%q",
			cfg.State.Addr, cfg.HA.Spool.Addr, cfg.HA.Outbox.Addr)
	}
}

// TestV2MigrationNodeModeSnippetPassesCheck551 回归 #551：迁移手册的 node
// 示例同样包含显式 state.backend/state.addr/ha.outbox.addr 并能通过 --check。
func TestV2MigrationNodeModeSnippetPassesCheck551(t *testing.T) {
	t.Setenv("ETCD_USERNAME", "")
	t.Setenv("ETCD_PASSWORD", "")
	t.Setenv("REDIS_USERNAME", "")
	t.Setenv("REDIS_PASSWORD", "")
	doc := readRepoFile(t, "docs", "02-user-guides", "V2_MIGRATION.md")
	snippet := extractYAMLBlockAfter(t, doc, "## 5. HA 模式")
	base := `version: 1
node:
  id: node-a
accounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:18080"
    spool_dir: data/v2/default/onebot/10001/spool
    outbox_dir: data/v2/default/onebot/10001/outbox
    state_dir: data/v2/default/onebot/10001/state
`
	path := writeConfig(t, base+snippet)
	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("V2_MIGRATION node snippet failed --check: %v (stderr=%s)", err, stderr.String())
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig migration snippet: %v", err)
	}
	if cfg.HA.Mode != "node" || cfg.State.Backend != "redis" ||
		cfg.State.Addr == "" || cfg.State.Addr != cfg.HA.Spool.Addr || cfg.State.Addr != cfg.HA.Outbox.Addr {
		t.Fatalf("migration snippet state/ha not consistent: state=%q addr=%q spool=%q outbox=%q mode=%q",
			cfg.State.Backend, cfg.State.Addr, cfg.HA.Spool.Addr, cfg.HA.Outbox.Addr, cfg.HA.Mode)
	}
}

// TestDoctorDocsMatchBehavior551 回归 #551：DOCTOR.md 不得再描述不存在的
// pprof/ConfigSchema 缺失，且 admin/secrets 行为说明与实现一致。
func TestDoctorDocsMatchBehavior551(t *testing.T) {
	doc := readRepoFile(t, "docs", "02-user-guides", "DOCTOR.md")
	for _, stale := range []string{
		"v2 尚未提供 `observability.pprof` 配置",
		"插件配置没有声明式 schema",
	} {
		if strings.Contains(doc, stale) {
			t.Fatalf("DOCTOR.md still contains stale claim %q", stale)
		}
	}
	for _, want := range []string{
		"admin.token` 或至少一个 `admin.tokens",
		"observability.pprof",
		"ConfigSchema",
		"secrets.timeout",
		"仅设置 `secrets.timeout`",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("DOCTOR.md missing behavior statement %q", want)
		}
	}
	secrets := readRepoFile(t, "docs", "04-operations", "SECRETS.md")
	if !strings.Contains(secrets, "仅设置 `secrets.timeout` 不会追加") {
		t.Fatal("SECRETS.md must document that secrets.timeout alone does not append the doctor secrets check")
	}
}

// TestDeployTemplatesAndDocsConsistency551_644_645 回归 #551/#644/#645：
// systemd 单元、Compose 模板与 README 的用户/路径/权限/停机宽限必须一致，
// 且 stop_grace_period 大于运行时 20s 停机预算并留有余量。
func TestDeployTemplatesAndDocsConsistency551_644_645(t *testing.T) {
	unit := readRepoFile(t, "deploy", "v2", "remilia.service")
	for _, want := range []string{
		"User=remilia",
		"Group=remilia",
		"WorkingDirectory=/var/lib/remilia",
		"ExecStartPre=/usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check",
		"ExecStart=/usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml",
		"EnvironmentFile=-/etc/remilia/remilia.env",
		"StateDirectory=remilia",
		"ConfigurationDirectory=remilia",
		"StateDirectoryMode=0750",
		"ConfigurationDirectoryMode=0750",
		"ProtectSystem=strict",
		"ReadWritePaths=/var/lib/remilia /etc/remilia",
		"TimeoutStopSec=45s",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("remilia.service missing %q", want)
		}
	}

	composeRaw := readRepoFile(t, "deploy", "v2", "docker-compose.yaml")
	var compose struct {
		Services map[string]struct {
			Command         []string `yaml:"command"`
			StopGracePeriod string   `yaml:"stop_grace_period"`
			Volumes         []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeRaw), &compose); err != nil {
		t.Fatalf("parse docker-compose.yaml: %v", err)
	}
	svc, ok := compose.Services["remilia"]
	if !ok {
		t.Fatal("docker-compose.yaml missing remilia service")
	}
	if strings.Join(svc.Command, " ") != "--config=/app/config/config.v2.yaml" {
		t.Fatalf("compose command = %v, want --config=/app/config/config.v2.yaml", svc.Command)
	}
	if svc.StopGracePeriod == "" {
		t.Fatal("docker-compose.yaml missing stop_grace_period")
	}
	grace, err := time.ParseDuration(svc.StopGracePeriod)
	if err != nil {
		t.Fatalf("stop_grace_period %q: %v", svc.StopGracePeriod, err)
	}
	if grace < shutdownTimeout+20*time.Second {
		t.Fatalf("stop_grace_period = %s, want >= shutdownTimeout(%s)+20s margin", grace, shutdownTimeout)
	}
	configMount := false
	for _, volume := range svc.Volumes {
		if volume == "./config:/app/config" {
			configMount = true
		}
		if strings.Contains(volume, "config.v2.yaml") {
			t.Fatalf("compose must mount config directory (atomic rename/.bak), got volume %q", volume)
		}
	}
	if !configMount {
		t.Fatalf("compose missing writable config directory mount ./config:/app/config; volumes=%v", svc.Volumes)
	}
	if !strings.Contains(composeRaw, "PUT /api/v1/config") || !strings.Contains(composeRaw, ".bak") {
		t.Fatal("docker-compose.yaml must document config-write directory mount requirement")
	}

	readme := readRepoFile(t, "deploy", "v2", "README.md")
	for _, want := range []string{
		"groupadd --system remilia",
		"useradd --system",
		"/etc/remilia/config.v2.yaml",
		"/var/lib/remilia",
		"0640 root:remilia",
		"sudo install -o root -g remilia -m 0640 config.example.yaml /etc/remilia/config.v2.yaml",
		"0600",
		"sudo install -o root -g root -m 0600 .env.example /etc/remilia/remilia.env",
		"sudo -u remilia /usr/local/bin/remilia --config=/etc/remilia/config.v2.yaml --check",
		"systemd-analyze verify /etc/systemd/system/remilia.service",
		"systemctl enable --now remilia",
		"systemctl is-active remilia",
		"curl -sSf http://127.0.0.1:8090/healthz",
		"systemctl stop remilia",
		"PUT /api/v1/config",
		".bak",
		"deploy/v2/config",
		"chown -R",
		"stop_grace_period: 45s",
		"TimeoutStopSec=45s",
		"terminationGracePeriodSeconds: 45",
		"SIGKILL",
		"20 秒",
	} {
		if !strings.Contains(readme, want) {
			t.Fatalf("deploy/v2/README.md missing %q", want)
		}
	}
}

// TestDoctorSecretsTimeoutAloneDoesNotAddCheck551 回归 #551：仅配置
// secrets.timeout 不应追加 secrets 检查（与 SECRETS.md 一致）。
func TestDoctorSecretsTimeoutAloneDoesNotAddCheck551(t *testing.T) {
	path := writeDoctorConfig(t, doctorConfigOptions{Extra: "secrets:\n  timeout: 5s\n"})
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor exit = %d, stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	for _, check := range report.Checks {
		if check.Name == "secrets" {
			t.Fatalf("secrets.timeout alone must not append secrets check: %+v", check)
		}
	}
	if len(report.Checks) != 12 {
		t.Fatalf("doctor checks = %d, want baseline 12 when only secrets.timeout is set", len(report.Checks))
	}
}

// TestDoctorPluginsCheckValidatesConfigSchema551 回归 #551：doctor 的
// plugins 检查与 --check/启动一致地执行插件 ConfigSchema 校验。
func TestDoctorPluginsCheckValidatesConfigSchema551(t *testing.T) {
	path := writeDoctorConfig(t, doctorConfigOptions{Extra: "plugins:\n  updater:\n    boot_grace: not-a-duration\n"})
	var stdout, stderr strings.Builder
	code := runDoctorCommand([]string{"--config", path, "--json"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	report := decodeDoctorReport(t, stdout.String())
	check, ok := findDoctorCheck(report, "plugins")
	if !ok || check.Status != doctor.StatusFail {
		t.Fatalf("plugins check = %+v (found=%v), want fail", check, ok)
	}
	if !strings.Contains(check.Message, `plugin: config "updater"`) || !strings.Contains(check.Message, "not-a-duration") {
		t.Fatalf("plugins check message = %q, want updater ConfigSchema error", check.Message)
	}
}
