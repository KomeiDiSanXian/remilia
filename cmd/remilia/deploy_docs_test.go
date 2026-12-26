package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
		"admin.tokens` 命名规则",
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

var deployEnvPlaceholderRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// setDeployPlaceholderEnv753 为示例配置中出现的 ${ENV} 占位符注入确定性的
// 测试值并返回映射；测试之间由 t.Setenv 自动清理，不依赖宿主环境变量。
func setDeployPlaceholderEnv753(t *testing.T, raw string) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for _, match := range deployEnvPlaceholderRE.FindAllStringSubmatch(raw, -1) {
		name := match[1]
		if _, ok := values[name]; ok {
			continue
		}
		value := "test-" + strings.ToLower(strings.ReplaceAll(name, "_", "-"))
		values[name] = value
		t.Setenv(name, value)
	}
	return values
}

func assertNonLoopbackEndpoint753(t *testing.T, label, addr string) {
	t.Helper()
	if strings.TrimSpace(addr) == "" {
		t.Fatalf("%s: shared endpoint must not be empty", label)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("%s: invalid endpoint %q: %v", label, addr, err)
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		t.Fatalf("%s: shared endpoint %q must not be loopback", label, addr)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		t.Fatalf("%s: shared endpoint %q must not be loopback", label, addr)
	}
}

// assertMarkdownLinksResolve753 校验仓库文档中的相对 Markdown 链接目标存在；
// 外部 URL、页内 anchor 和 mailto 跳过。
func assertMarkdownLinksResolve753(t *testing.T, repoRelPath string) {
	t.Helper()
	parts := strings.Split(filepath.ToSlash(repoRelPath), "/")
	content := readRepoFile(t, parts...)
	baseDir := filepath.Join(append([]string{"..", ".."}, parts[:len(parts)-1]...)...)
	linkRE := regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	for _, match := range linkRE.FindAllStringSubmatch(content, -1) {
		target := match[1]
		if target == "" || strings.HasPrefix(target, "#") ||
			strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
			strings.HasPrefix(target, "mailto:") {
			continue
		}
		target = strings.SplitN(target, "#", 2)[0]
		if target == "" {
			continue
		}
		full := filepath.Join(baseDir, filepath.FromSlash(target))
		if _, err := os.Stat(full); err != nil {
			t.Errorf("%s: relative link %q does not resolve to %s: %v", repoRelPath, match[1], full, err)
		}
	}
}

// TestDeployDocsSingleNodeExample753 覆盖 #753：单机示例配置可通过 --check
// 且默认使用持久化 sqlite state，README 明确持久化指引并链接 HA/部署模式文档。
func TestDeployDocsSingleNodeExample753(t *testing.T) {
	raw := readRepoFile(t, "config.example.yaml")
	path := writeConfig(t, raw)
	var stdout, stderr strings.Builder
	if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("config.example.yaml failed --check: %v (stderr=%s)", err, stderr.String())
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig config.example.yaml: %v", err)
	}
	if cfg.HA.Mode != "process" {
		t.Fatalf("single-node example ha.mode = %q, want process", cfg.HA.Mode)
	}
	if cfg.State.Backend != "sqlite" {
		t.Fatalf("single-node example state.backend = %q, want persistent sqlite", cfg.State.Backend)
	}
	if cfg.HA.Lease.Backend != "memory" && cfg.HA.Lease.Backend != "file" {
		t.Fatalf("single-node example lease backend = %q, want memory|file", cfg.HA.Lease.Backend)
	}
	if len(cfg.Accounts) == 0 {
		t.Fatal("single-node example has no accounts")
	}
	for i, account := range cfg.Accounts {
		if strings.TrimSpace(account.SpoolDir) == "" || strings.TrimSpace(account.OutboxDir) == "" || strings.TrimSpace(account.StateDir) == "" {
			t.Fatalf("account[%d] missing local persistent dirs: spool=%q outbox=%q state=%q",
				i, account.SpoolDir, account.OutboxDir, account.StateDir)
		}
	}

	readme := readRepoFile(t, "deploy", "v2", "README.md")
	for _, want := range []string{
		"state.backend: sqlite",
		"sqlite",
		"持久化",
		"memory",
		"docker-compose.ha.yaml",
		"ha/node-a.yaml",
		"ha/node-b.yaml",
		"deployment-modes.md",
		"stop_grace_period: 45s",
	} {
		if !strings.Contains(readme, want) {
			t.Fatalf("deploy/v2/README.md missing %q", want)
		}
	}
	if !strings.Contains(readme, "重启") && !strings.Contains(readme, "丢失") {
		t.Fatal("deploy/v2/README.md must warn that memory state is lost on restart")
	}
}

// TestDeployDocsHAConfigsPassCheck753 覆盖 #753：HA node-a/node-b 示例配置
// 在注入占位环境变量后可通过 --check，并满足 node 模式共享 Redis/etcd 与
// 每节点唯一 node.id/目录/监听/admin token 的约束。
func TestDeployDocsHAConfigsPassCheck753(t *testing.T) {
	rawA := readRepoFile(t, "deploy", "v2", "ha", "node-a.yaml")
	rawB := readRepoFile(t, "deploy", "v2", "ha", "node-b.yaml")
	setDeployPlaceholderEnv753(t, rawA)
	setDeployPlaceholderEnv753(t, rawB)

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"node-a", rawA},
		{"node-b", rawB},
	} {
		if !strings.Contains(tc.raw, "${ADMIN_TOKEN_"+strings.ToUpper(strings.TrimPrefix(tc.name, "node-"))+"}") {
			t.Fatalf("%s must inject admin token through ${ENV} placeholder", tc.name)
		}
	}

	type haExample struct {
		name string
		path string
		cfg  *Config
	}
	examples := make([]haExample, 0, 2)
	for _, name := range []string{"node-a", "node-b"} {
		path := filepath.Join("..", "..", "deploy", "v2", "ha", name+".yaml")
		var stdout, stderr strings.Builder
		if err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr); err != nil {
			t.Fatalf("%s.yaml failed --check: %v (stderr=%s)", name, err, stderr.String())
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig %s.yaml: %v", name, err)
		}
		examples = append(examples, haExample{name: name, path: path, cfg: cfg})
	}

	seenDirs := make(map[string]string)
	seenListeners := make(map[string]string)
	seenNodeIDs := make(map[string]string)
	var sharedRedisAddr, sharedRedisUser, sharedRedisPass string
	var sharedEtcdEndpoints string

	for _, ex := range examples {
		cfg := ex.cfg
		if cfg.Version != 1 {
			t.Fatalf("%s version = %d, want 1", ex.name, cfg.Version)
		}
		if cfg.HA.Mode != "node" || cfg.HA.Profile != "strict" {
			t.Fatalf("%s ha = mode:%q profile:%q, want node/strict", ex.name, cfg.HA.Mode, cfg.HA.Profile)
		}
		if cfg.HA.Lease.Backend != "etcd" {
			t.Fatalf("%s lease backend = %q, want etcd", ex.name, cfg.HA.Lease.Backend)
		}
		if len(cfg.HA.Lease.Endpoints) == 0 {
			t.Fatalf("%s missing etcd endpoints", ex.name)
		}
		endpoints := strings.Join(cfg.HA.Lease.Endpoints, ",")
		for _, endpoint := range cfg.HA.Lease.Endpoints {
			assertNonLoopbackEndpoint753(t, ex.name+" ha.lease.endpoints", endpoint)
		}
		if sharedEtcdEndpoints == "" {
			sharedEtcdEndpoints = endpoints
		} else if endpoints != sharedEtcdEndpoints {
			t.Fatalf("%s etcd endpoints = %q, want shared %q", ex.name, endpoints, sharedEtcdEndpoints)
		}

		if cfg.State.Backend != "redis" || cfg.HA.Spool.Backend != "redis" || cfg.HA.Outbox.Backend != "redis" {
			t.Fatalf("%s backends = state:%q spool:%q outbox:%q, want redis/redis/redis",
				ex.name, cfg.State.Backend, cfg.HA.Spool.Backend, cfg.HA.Outbox.Backend)
		}
		if cfg.State.Addr == "" || cfg.State.Addr != cfg.HA.Spool.Addr || cfg.State.Addr != cfg.HA.Outbox.Addr {
			t.Fatalf("%s shared Redis addresses must be explicit and equal: state=%q spool=%q outbox=%q",
				ex.name, cfg.State.Addr, cfg.HA.Spool.Addr, cfg.HA.Outbox.Addr)
		}
		assertNonLoopbackEndpoint753(t, ex.name+" shared Redis", cfg.State.Addr)
		if sharedRedisAddr == "" {
			sharedRedisAddr = cfg.State.Addr
			sharedRedisUser = cfg.HA.Spool.Username
			sharedRedisPass = cfg.HA.Spool.Password
		} else {
			if cfg.State.Addr != sharedRedisAddr {
				t.Fatalf("%s Redis addr = %q, want shared %q", ex.name, cfg.State.Addr, sharedRedisAddr)
			}
			if cfg.HA.Spool.Username != sharedRedisUser || cfg.HA.Spool.Password != sharedRedisPass {
				t.Fatalf("%s Redis credentials differ from sibling node", ex.name)
			}
		}
		if cfg.HA.Spool.Username == "" || cfg.HA.Spool.Password == "" {
			t.Fatalf("%s Redis shared username/password must be configured (resolved from placeholders)", ex.name)
		}

		if cfg.Node.ID == "" {
			t.Fatalf("%s node.id is empty", ex.name)
		}
		if other, dup := seenNodeIDs[cfg.Node.ID]; dup {
			t.Fatalf("%s node.id %q duplicates %s", ex.name, cfg.Node.ID, other)
		}
		seenNodeIDs[cfg.Node.ID] = ex.name

		if !cfg.HA.ClusterLeader {
			t.Fatalf("%s ha.cluster_leader = false, want true in HA example", ex.name)
		}

		rules, err := cfg.AdminTokenRules()
		if err != nil {
			t.Fatalf("%s AdminTokenRules: %v", ex.name, err)
		}
		if len(rules) == 0 || strings.TrimSpace(rules[0].Token) == "" {
			t.Fatalf("%s admin.tokens missing or empty after placeholder expansion", ex.name)
		}
		if cfg.Admin.Listen == "" {
			t.Fatalf("%s admin.listen is empty", ex.name)
		}
		if other, dup := seenListeners[cfg.Admin.Listen]; dup {
			t.Fatalf("%s admin.listen %q duplicates %s", ex.name, cfg.Admin.Listen, other)
		}
		seenListeners[cfg.Admin.Listen] = ex.name + " admin"

		if len(cfg.Accounts) != 1 {
			t.Fatalf("%s accounts = %d, want 1 shared account", ex.name, len(cfg.Accounts))
		}
		account := cfg.Accounts[0]
		if account.AccountRef().Key() != "default/onebot/10001" {
			t.Fatalf("%s account = %q, want shared default/onebot/10001", ex.name, account.AccountRef().Key())
		}
		if account.OneBot.Mode != "reverse" || account.OneBot.Listen == "" {
			t.Fatalf("%s onebot = mode:%q listen:%q, want reverse listener", ex.name, account.OneBot.Mode, account.OneBot.Listen)
		}
		if other, dup := seenListeners[account.OneBot.Listen]; dup {
			t.Fatalf("%s onebot.listen %q duplicates %s", ex.name, account.OneBot.Listen, other)
		}
		seenListeners[account.OneBot.Listen] = ex.name + " onebot"

		for _, entry := range []struct {
			label string
			path  string
		}{
			{"spool_dir", account.SpoolDir},
			{"outbox_dir", account.OutboxDir},
			{"state_dir", account.StateDir},
			{"admin.audit_path", cfg.Admin.AuditPath},
			{"admin.idempotency_path", cfg.Admin.IdempotencyPath},
		} {
			if strings.TrimSpace(entry.path) == "" {
				t.Fatalf("%s %s is empty", ex.name, entry.label)
			}
			if other, dup := seenDirs[entry.path]; dup {
				t.Fatalf("%s %s %q duplicates %s", ex.name, entry.label, entry.path, other)
			}
			seenDirs[entry.path] = ex.name + " " + entry.label
		}
	}

	if len(examples) != 2 {
		t.Fatalf("HA examples = %d, want 2", len(examples))
	}
	if examples[0].cfg.Node.ID == examples[1].cfg.Node.ID {
		t.Fatalf("HA node ids must differ, both = %q", examples[0].cfg.Node.ID)
	}
	firstA, errA := examples[0].cfg.AdminTokenRules()
	firstB, errB := examples[1].cfg.AdminTokenRules()
	if errA != nil || errB != nil {
		t.Fatalf("AdminTokenRules: node-a=%v node-b=%v", errA, errB)
	}
	if firstA[0].Token == firstB[0].Token {
		t.Fatal("HA admin token placeholders must resolve to distinct per-node example tokens")
	}
}

// TestDeployDocsHAConfigsRejectInvalidSharing753 覆盖行为矩阵错误路径：以 HA
// 示例为基础构造回环 Redis、memory state、file outbox 与缺失共享地址的变异，
// 断言 --check 拒绝且给出可操作字段路径。
func TestDeployDocsHAConfigsRejectInvalidSharing753(t *testing.T) {
	raw := readRepoFile(t, "deploy", "v2", "ha", "node-a.yaml")
	setDeployPlaceholderEnv753(t, raw)
	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "loopback shared redis",
			old:  `"redis:6379"`,
			new:  `"127.0.0.1:6379"`,
			want: "loopback",
		},
		{
			name: "memory state backend",
			old:  "state:\n  backend: redis\n  addr: \"redis:6379\"",
			new:  "state:\n  backend: memory\n  addr: \"redis:6379\"",
			want: "state.backend redis",
		},
		{
			name: "file outbox",
			old:  "  outbox:\n    backend: redis",
			new:  "  outbox:\n    backend: file",
			want: "outbox",
		},
		{
			name: "missing spool address",
			old:  "  spool:\n    backend: redis\n    addr: \"redis:6379\"",
			new:  "  spool:\n    backend: redis\n    addr: \"\"",
			want: "ha.spool.addr",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(raw, tc.old) {
				t.Fatalf("fixture mutation target %q not found in node-a.yaml", tc.old)
			}
			mutated := strings.Replace(raw, tc.old, tc.new, 1)
			path := writeConfig(t, mutated)
			var stdout, stderr strings.Builder
			err := runWith(context.Background(), []string{"--check", "--config", path}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("--check accepted invalid HA config (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("--check error = %q, want substring %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("--check wrote stdout on error: %q", stdout.String())
			}
		})
	}
}

type deployComposeHealthcheck753 struct {
	Test        []string `yaml:"test"`
	Interval    string   `yaml:"interval"`
	Timeout     string   `yaml:"timeout"`
	Retries     int      `yaml:"retries"`
	StartPeriod string   `yaml:"start_period"`
}

type deployComposeService753 struct {
	Image           string                      `yaml:"image"`
	Command         []string                    `yaml:"command"`
	StopGracePeriod string                      `yaml:"stop_grace_period"`
	Volumes         []string                    `yaml:"volumes"`
	Ports           []string                    `yaml:"ports"`
	Healthcheck     deployComposeHealthcheck753 `yaml:"healthcheck"`
	DependsOn       map[string]struct {
		Condition string `yaml:"condition"`
	} `yaml:"depends_on"`
}

type deployComposeFile753 struct {
	Services map[string]deployComposeService753 `yaml:"services"`
	Volumes  map[string]any                     `yaml:"volumes"`
}

func parseRedisMajorMinor753(t *testing.T, image string) (int, int) {
	t.Helper()
	if !strings.HasPrefix(image, "redis:") {
		t.Fatalf("redis image = %q, want redis:<version>", image)
	}
	tag := strings.TrimPrefix(image, "redis:")
	tag = strings.SplitN(tag, "-", 2)[0]
	parts := strings.Split(tag, ".")
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("redis image tag %q: %v", image, err)
	}
	minor := 0
	if len(parts) > 1 {
		minor, err = strconv.Atoi(parts[1])
		if err != nil {
			t.Fatalf("redis image tag %q: %v", image, err)
		}
	}
	return major, minor
}

func findComposeMount753(t *testing.T, volumes []string, source, target string) bool {
	t.Helper()
	for _, volume := range volumes {
		parts := strings.Split(volume, ":")
		if len(parts) >= 2 && parts[0] == source && parts[1] == target {
			return true
		}
	}
	return false
}

// TestDeployDocsHACompose753 覆盖 #753：解析 docker-compose.ha.yaml 并校验
// redis/etcd/remilia-a/remilia-b 服务、版本/策略、健康检查、配置与数据卷挂载、
// 独立端口及 stop_grace_period >= shutdownTimeout+20s。
func TestDeployDocsHACompose753(t *testing.T) {
	raw := readRepoFile(t, "deploy", "v2", "docker-compose.ha.yaml")
	var compose deployComposeFile753
	if err := yaml.Unmarshal([]byte(raw), &compose); err != nil {
		t.Fatalf("parse docker-compose.ha.yaml: %v", err)
	}
	for _, name := range []string{"redis", "etcd", "remilia-a", "remilia-b"} {
		if _, ok := compose.Services[name]; !ok {
			t.Fatalf("docker-compose.ha.yaml missing service %q", name)
		}
	}
	for _, volume := range []string{"redis-data", "etcd-data", "remilia-a-data", "remilia-b-data"} {
		if _, ok := compose.Volumes[volume]; !ok {
			t.Fatalf("docker-compose.ha.yaml missing top-level volume %q", volume)
		}
	}

	redisSvc := compose.Services["redis"]
	major, minor := parseRedisMajorMinor753(t, redisSvc.Image)
	if major < 6 || (major == 6 && minor < 2) {
		t.Fatalf("redis image %q is below required >=6.2", redisSvc.Image)
	}
	redisCommand := strings.Join(redisSvc.Command, " ")
	for _, want := range []string{"maxmemory-policy", "noeviction", "appendonly", "yes"} {
		if !strings.Contains(redisCommand, want) {
			t.Fatalf("redis command %q missing %q", redisCommand, want)
		}
	}
	if len(redisSvc.Healthcheck.Test) == 0 || !strings.Contains(strings.Join(redisSvc.Healthcheck.Test, " "), "redis-cli") {
		t.Fatalf("redis healthcheck = %v, want redis-cli probe", redisSvc.Healthcheck.Test)
	}
	for _, entry := range []struct {
		label string
		value string
	}{
		{"interval", redisSvc.Healthcheck.Interval},
		{"timeout", redisSvc.Healthcheck.Timeout},
	} {
		if _, err := time.ParseDuration(entry.value); err != nil {
			t.Fatalf("redis healthcheck %s = %q: %v", entry.label, entry.value, err)
		}
	}
	if redisSvc.Healthcheck.Retries <= 0 {
		t.Fatalf("redis healthcheck retries = %d, want > 0", redisSvc.Healthcheck.Retries)
	}

	etcdSvc := compose.Services["etcd"]
	if !strings.Contains(etcdSvc.Image, "etcd:v3") {
		t.Fatalf("etcd image = %q, want etcd v3 image", etcdSvc.Image)
	}
	etcdCommand := strings.Join(etcdSvc.Command, " ")
	for _, want := range []string{"--listen-client-urls", "--advertise-client-urls"} {
		if !strings.Contains(etcdCommand, want) {
			t.Fatalf("etcd command %q missing %q", etcdCommand, want)
		}
	}
	etcdHealth := strings.Join(etcdSvc.Healthcheck.Test, " ")
	if !strings.Contains(etcdHealth, "etcdctl") || !strings.Contains(etcdHealth, "endpoint") || !strings.Contains(etcdHealth, "health") {
		t.Fatalf("etcd healthcheck = %v, want etcdctl endpoint health", etcdSvc.Healthcheck.Test)
	}
	if etcdSvc.Healthcheck.Retries <= 0 {
		t.Fatalf("etcd healthcheck retries = %d, want > 0", etcdSvc.Healthcheck.Retries)
	}

	publishedHostPorts := make(map[string]string)
	nodeCases := []struct {
		service      string
		configSource string
		dataVolume   string
		adminPort    string
	}{
		{"remilia-a", "./ha/node-a.yaml", "remilia-a-data", "8090"},
		{"remilia-b", "./ha/node-b.yaml", "remilia-b-data", "8091"},
	}
	for _, tc := range nodeCases {
		svc, ok := compose.Services[tc.service]
		if !ok {
			t.Fatalf("missing service %q", tc.service)
		}
		if strings.Join(svc.Command, " ") != "--config=/app/config/config.v2.yaml" {
			t.Fatalf("%s command = %v, want --config=/app/config/config.v2.yaml", tc.service, svc.Command)
		}
		if svc.StopGracePeriod == "" {
			t.Fatalf("%s missing stop_grace_period", tc.service)
		}
		grace, err := time.ParseDuration(svc.StopGracePeriod)
		if err != nil {
			t.Fatalf("%s stop_grace_period %q: %v", tc.service, svc.StopGracePeriod, err)
		}
		if grace < shutdownTimeout+20*time.Second {
			t.Fatalf("%s stop_grace_period = %s, want >= shutdownTimeout(%s)+20s margin", tc.service, grace, shutdownTimeout)
		}
		if !findComposeMount753(t, svc.Volumes, tc.configSource, "/app/config/config.v2.yaml") {
			t.Fatalf("%s missing config mount %s:/app/config/config.v2.yaml; volumes=%v", tc.service, tc.configSource, svc.Volumes)
		}
		otherSource := "./ha/node-b.yaml"
		if tc.service == "remilia-b" {
			otherSource = "./ha/node-a.yaml"
		}
		if findComposeMount753(t, svc.Volumes, otherSource, "/app/config/config.v2.yaml") {
			t.Fatalf("%s must not mount sibling config %s", tc.service, otherSource)
		}
		if !findComposeMount753(t, svc.Volumes, tc.dataVolume, "/app/data") {
			t.Fatalf("%s missing data volume %s:/app/data; volumes=%v", tc.service, tc.dataVolume, svc.Volumes)
		}
		health := strings.Join(svc.Healthcheck.Test, " ")
		if !strings.Contains(health, "http://127.0.0.1:"+tc.adminPort+"/healthz") {
			t.Fatalf("%s healthcheck = %q, want own admin /healthz on port %s", tc.service, health, tc.adminPort)
		}
		for _, entry := range []struct {
			label string
			value string
		}{
			{"interval", svc.Healthcheck.Interval},
			{"timeout", svc.Healthcheck.Timeout},
			{"start_period", svc.Healthcheck.StartPeriod},
		} {
			if _, err := time.ParseDuration(entry.value); err != nil {
				t.Fatalf("%s healthcheck %s = %q: %v", tc.service, entry.label, entry.value, err)
			}
		}
		if svc.Healthcheck.Retries <= 0 {
			t.Fatalf("%s healthcheck retries = %d, want > 0", tc.service, svc.Healthcheck.Retries)
		}
		for _, dep := range []string{"redis", "etcd"} {
			entry, ok := svc.DependsOn[dep]
			if !ok || entry.Condition != "service_healthy" {
				t.Fatalf("%s depends_on[%s] = %+v (found=%v), want condition service_healthy", tc.service, dep, entry, ok)
			}
		}
		if len(svc.Ports) == 0 {
			t.Fatalf("%s has no published ports", tc.service)
		}
		for _, port := range svc.Ports {
			parts := strings.Split(port, ":")
			if len(parts) < 2 {
				t.Fatalf("%s invalid port mapping %q", tc.service, port)
			}
			hostPort := parts[len(parts)-2]
			if other, dup := publishedHostPorts[hostPort]; dup {
				t.Fatalf("%s host port %s duplicates %s", tc.service, hostPort, other)
			}
			publishedHostPorts[hostPort] = tc.service
		}
	}
	if len(publishedHostPorts) != 4 {
		t.Fatalf("published host ports = %v, want 4 unique ports across HA nodes", publishedHostPorts)
	}
}

// TestDeployDocsLinksAndContent753 覆盖 #753：deployment-modes 文档存在、被
// getting-started/README/deploy README/docs 索引/mkdocs 导航链接，并包含双模式
// 矩阵、5 个问题、依赖清单（Redis/etcd/K8s/NTP/共享媒体/密钥/插件制品/停机宽限/
// node.id/cluster_leader）与节点本地组件说明。
func TestDeployDocsLinksAndContent753(t *testing.T) {
	for _, rel := range []string{
		"docs/v2/deployment-modes.md",
		"docs/v2/getting-started.md",
		"docs/README.md",
		"deploy/v2/README.md",
		"README.md",
	} {
		assertMarkdownLinksResolve753(t, rel)
	}

	doc := readRepoFile(t, "docs", "v2", "deployment-modes.md")
	for _, want := range []string{
		"Single Node",
		"Distributed",
		"ha.mode: process",
		"ha.mode: node",
		"sqlite",
		"WAL",
		"outbox",
		"5 个发布问题",
		"单机是否正式完整支持",
		"分布式依赖清单",
		"插件 API 是否一致",
		"切换是否需要业务代码修改",
		"单机持久化、插件与恢复能力",
		"Redis",
		"6.2",
		"noeviction",
		"单 endpoint",
		"Sentinel",
		"etcd v3",
		"Kubernetes Lease",
		"RBAC",
		"coordination.k8s.io",
		"NTP",
		"media.backend: object",
		"S3",
		"keyring",
		"secrets.encryption",
		"media.encryption",
		"plugin.lock",
		"external_plugins",
		"stop_grace_period",
		"45s",
		"terminationGracePeriodSeconds",
		"node.id",
		"cluster_leader",
		"admin.audit_path",
		"admin.idempotency_path",
		"Handler DLQ",
		"egress.dlq_dir",
		"messagelog",
		"auditlog",
		"plugins.updater.data_dir",
		"media.dir",
		"logging.file",
		"plugins.registry.install_dir",
		"remilia backup",
		"state migrate",
		"docker-compose.ha.yaml",
		"node-a.yaml",
		"node-b.yaml",
		"docker-compose.yaml",
		"config.example.yaml",
		"TestRunWithStartupShutdownWiringRealComponents",
		"TestRuntimeWALFileOutboxPipelineRestartAndReplay",
		"TestAccountManagerFileLeaseHandoffRealStateOutbox",
		"TestTwoNodeTakeoverDeliversPendingEffects",
		"TestNodeRedisOutboxFailoverDeliversPendingEffect646",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("docs/v2/deployment-modes.md missing %q", want)
		}
	}

	links := []struct {
		file string
		want []string
	}{
		{"docs/v2/getting-started.md", []string{"deployment-modes.md"}},
		{"README.md", []string{"docs/v2/deployment-modes.md"}},
		{"docs/README.md", []string{"./v2/deployment-modes.md", "deploy/v2/docker-compose.ha.yaml"}},
		{"mkdocs.yml", []string{"v2/deployment-modes.md"}},
		{"deploy/v2/README.md", []string{
			"deployment-modes.md",
			"docker-compose.ha.yaml",
			"ha/node-a.yaml",
			"ha/node-b.yaml",
			"state.backend: sqlite",
		}},
	}
	for _, tc := range links {
		parts := strings.Split(filepath.ToSlash(tc.file), "/")
		content := readRepoFile(t, parts...)
		for _, want := range tc.want {
			if !strings.Contains(content, want) {
				t.Fatalf("%s missing link/content %q", tc.file, want)
			}
		}
	}
}
