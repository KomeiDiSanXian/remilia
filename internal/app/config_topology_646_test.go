package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func requireParseConfigError646(t *testing.T, body string, wants ...string) error {
	t.Helper()
	cfg, err := ParseConfig([]byte(body))
	if err == nil {
		t.Fatalf("ParseConfig unexpectedly succeeded (accounts=%d, dirs=%v)", len(cfg.Accounts), cfg.Accounts)
	}
	if cfg != nil {
		t.Fatalf("ParseConfig returned non-nil config on error: %+v", cfg)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("ParseConfig error = %q, want substring %q", err, want)
		}
	}
	return err
}

func mustParseConfig646(t *testing.T, body string) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

// TestConfigRejectsListenCollisions646 回归 #646：规范化后的账号监听、admin、
// 独立 pprof 与启用的 webhook connector 不得占用同一监听端口。
func TestConfigRejectsListenCollisions646(t *testing.T) {
	baseOpen := func(admin, accounts string) string {
		return "version: 1\n" + admin + accounts
	}
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "two accounts same listen",
			body: baseOpen("", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`),
			want: []string{"listen address collision", "account[0]", "account[1]", "127.0.0.1:18080", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "wildcard overlaps loopback host",
			body: baseOpen("", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "0.0.0.0:18081"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
`),
			want: []string{"listen address collision", "0.0.0.0:18081", "127.0.0.1:18081", "port 18081"},
		},
		{
			name: "localhost alias overlaps ipv6 loopback",
			body: baseOpen("", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "localhost:18082"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "[::1]:18082"}
`),
			want: []string{"listen address collision", "localhost:18082", "[::1]:18082"},
		},
		{
			name: "normalized leading zero port",
			body: baseOpen("", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18083"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: " 127.0.0.1:018083 "}
`),
			want: []string{"listen address collision", "18083"},
		},
		{
			name: "admin collides with account listener",
			body: baseOpen("admin:\n  listen: \"127.0.0.1:18084\"\n", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18084"}
`),
			want: []string{"listen address collision", "admin.listen", "account[0]", "127.0.0.1:18084"},
		},
		{
			name: "pprof dedicated listener collides with account",
			body: baseOpen("admin:\n  listen: \"127.0.0.1:18090\"\nobservability:\n  pprof: {enabled: true, listen: \"127.0.0.1:18085\"}\n", `
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18085"}
`),
			want: []string{"listen address collision", "observability.pprof.listen", "account[0]", "127.0.0.1:18085"},
		},
		{
			name: "connector collides with account",
			body: baseOpen("", `
accounts:
  - tenant: t
    platform: terminal
    account: a
    spool_dir: @SPOOL@
    outbox_dir: @OUTBOX@
    state_dir: @STATE@
    connectors:
      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:18086"
          path: "/hook"
          secret: "connector-secret"
          replay_window: 5m
          max_body_bytes: 4096
          queue_size: 16
        mapping: {kind: notice, chat_id: "ci", native_id: "n"}
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18086"}
`),
			want: []string{"listen address collision", "connectors[0] (ci).webhook.listen", "account[1]", "127.0.0.1:18086"},
		},
		{
			name: "two webhook platform adapters collide",
			body: baseOpen("", `
accounts:
  - tenant: t
    platform: telegram
    account: "1"
    telegram: {token: tok, mode: webhook, listen: "127.0.0.1:18087"}
  - tenant: t
    platform: satori
    account: "2"
    satori: {server_url: "http://127.0.0.1:5140", mode: webhook, listen: "127.0.0.1:18087"}
`),
			want: []string{"listen address collision", "telegram.listen", "satori.listen", "127.0.0.1:18087"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if strings.Contains(body, "@SPOOL@") {
				root := t.TempDir()
				body = strings.NewReplacer(
					"@SPOOL@", filepath.ToSlash(filepath.Join(root, "spool")),
					"@OUTBOX@", filepath.ToSlash(filepath.Join(root, "outbox")),
					"@STATE@", filepath.ToSlash(filepath.Join(root, "state")),
				).Replace(body)
			}
			requireParseConfigError646(t, body, tc.want...)
		})
	}
}

// TestConfigAllowsDistinctListenersAndSharedAdminPProf646 覆盖无冲突场景：
// 不同具体回环地址同端口、端口 0、admin/pprof 共享 mux、独立 pprof、禁用
// connector 与 forward 适配器不产生监听误报。
func TestConfigAllowsDistinctListenersAndSharedAdminPProf646(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "distinct loopback hosts same port",
			body: `version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.2:18080"}
`,
		},
		{
			name: "ephemeral port zero distinct listeners",
			body: `version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "0.0.0.0:0"}
  - tenant: t
    account: "3"
    onebot: {mode: reverse, listen: "[::1]:0"}
`,
		},
		{
			name: "pprof reuses admin listener by default",
			body: `version: 1
admin: {listen: "127.0.0.1:18090"}
observability:
  pprof: {enabled: true}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		},
		{
			name: "pprof explicitly same as admin",
			body: `version: 1
admin: {listen: "127.0.0.1:18090"}
observability:
  pprof: {enabled: true, listen: "127.0.0.1:18090"}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		},
		{
			name: "pprof distinct loopback listener",
			body: `version: 1
admin: {listen: "127.0.0.1:18090"}
observability:
  pprof: {enabled: true, listen: "127.0.0.1:18091"}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		},
		{
			name: "disabled connector duplicate listener ignored",
			body: `version: 1
accounts:
  - tenant: t
    platform: terminal
    account: a
    spool_dir: @DEFAULT@
    connectors:
      - name: ci
        type: webhook
        enabled: false
        webhook:
          listen: "127.0.0.1:18080"
          path: "/hook"
          secret: "connector-secret"
          replay_window: 5m
          max_body_bytes: 4096
        mapping: {kind: notice, chat_id: "ci", native_id: "n"}
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		},
		{
			name: "forward adapter listen field ignored",
			body: `version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: forward, ws_url: "ws://127.0.0.1:3001", listen: "127.0.0.1:18080"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if strings.Contains(body, "@DEFAULT@") {
				root := t.TempDir()
				body = strings.ReplaceAll(body, "@DEFAULT@", filepath.ToSlash(filepath.Join(root, "spool")))
			}
			mustParseConfig646(t, body)
		})
	}
}

func twoAccountDirsConfig646(spool0, outbox0, state0, spool1, outbox1, state1 string) string {
	q := func(s string) string { return fmt.Sprintf("%q", filepath.ToSlash(s)) }
	return fmt.Sprintf(`version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %s
    outbox_dir: %s
    state_dir: %s
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
    spool_dir: %s
    outbox_dir: %s
    state_dir: %s
`, q(spool0), q(outbox0), q(state0), q(spool1), q(outbox1), q(state1))
}

// TestConfigRejectsOverlappingAccountDirs646 回归 #646：相同、跨字段、
// 嵌套、尾斜杠/点段、同账号内部以及大小写（Windows 语义）目录重叠均在
// --check/启动拒绝并点名双方账号/字段/路径；显式 unsafe opt-in 放行。
func TestConfigRejectsOverlappingAccountDirs646(t *testing.T) {
	root := t.TempDir()
	spool0 := filepath.Join(root, "a", "spool")
	outbox0 := filepath.Join(root, "a", "outbox")
	state0 := filepath.Join(root, "a", "state")
	spool1 := filepath.Join(root, "b", "spool")
	outbox1 := filepath.Join(root, "b", "outbox")
	state1 := filepath.Join(root, "b", "state")

	if cfg := mustParseConfig646(t, twoAccountDirsConfig646(spool0, outbox0, state0, spool1, outbox1, state1)); len(cfg.Accounts) != 2 {
		t.Fatalf("distinct dirs accounts = %d", len(cfg.Accounts))
	}

	shared := filepath.Join(root, "shared")
	sharedSlash := filepath.Join(root, "other", "..", "shared") + string(filepath.Separator)
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "shared spool dir",
			body: twoAccountDirsConfig646(shared, outbox0, state0, shared, outbox1, state1),
			want: []string{"directory collision", "spool_dir", "t/onebot/1", "t/onebot/2", filepath.ToSlash(shared)},
		},
		{
			name: "shared outbox dir",
			body: twoAccountDirsConfig646(spool0, shared, state0, spool1, shared, state1),
			want: []string{"directory collision", "outbox_dir", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "shared state dir",
			body: twoAccountDirsConfig646(spool0, outbox0, shared, spool1, outbox1, shared),
			want: []string{"directory collision", "state_dir", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "cross-field spool vs state overlap",
			body: twoAccountDirsConfig646(shared, outbox0, state0, spool1, outbox1, shared),
			want: []string{"directory collision", "spool_dir", "state_dir", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "nested directories overlap",
			body: twoAccountDirsConfig646(filepath.Join(root, "data"), outbox0, state0, filepath.Join(root, "data", "nested"), outbox1, state1),
			want: []string{"directory collision", "nested", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "trailing slash dotdot normalization",
			body: twoAccountDirsConfig646(shared, outbox0, state0, sharedSlash, outbox1, state1),
			want: []string{"directory collision", "same directory", "t/onebot/1", "t/onebot/2"},
		},
		{
			name: "same account spool equals outbox",
			body: twoAccountDirsConfig646(shared, shared, state0, spool1, outbox1, state1),
			want: []string{"directory collision", "spool_dir", "outbox_dir", "account[0]"},
		},
		{
			name: "windows drive path case and slash normalization",
			body: twoAccountDirsConfig646(`C:\Remilia\Data\Shared\`, outbox0, state0, `c:/remilia/data/shared`, outbox1, state1),
			want: []string{"directory collision", "t/onebot/1", "t/onebot/2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireParseConfigError646(t, tc.body, tc.want...)
		})
	}

	// 显式 unsafe opt-in 放行目录重叠，但不会放行监听冲突。
	optIn := "ha:\n  allow_unsafe_shared_dirs: true\n" + twoAccountDirsConfig646(shared, outbox0, state0, shared, outbox1, state1)
	cfg := mustParseConfig646(t, optIn)
	if !cfg.HA.AllowUnsafeSharedDirs {
		t.Fatal("AllowUnsafeSharedDirs not decoded")
	}
	listenClash := `version: 1
ha: {allow_unsafe_shared_dirs: true}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	requireParseConfigError646(t, listenClash, "listen address collision")
}

// TestConfigNodeOutboxBackendValidation646 回归 #646：ha.mode=node 默认拒绝
// file（含省略 outbox.backend 时落入默认 file），node+Redis 通过；显式
// ha.outbox.allow_unsafe_file 才允许 node+file；standalone/process 不受影响。
func TestConfigNodeOutboxBackendValidation646(t *testing.T) {
	base := func(outbox string) string {
		extra := ""
		if outbox != "" {
			extra = outbox + "\n"
		}
		return `version: 1
state: {backend: redis, addr: "redis.internal:6379"}
ha:
  mode: node
  profile: strict
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis, addr: "redis.internal:6379"}
` + extra + `accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`
	}
	err := requireParseConfigError646(t, base("  outbox: {backend: file}"),
		"ha.mode node", "ha.outbox.backend", "redis", "allow_unsafe_file")
	if !strings.Contains(err.Error(), "data loss") {
		t.Fatalf("node file error = %q, want data-loss explanation", err)
	}
	requireParseConfigError646(t, base(""), "ha.mode node", "ha.outbox.backend", "allow_unsafe_file")

	redisCfg := mustParseConfig646(t, base("  outbox: {backend: redis}"))
	if redisCfg.HA.Outbox.Backend != "redis" {
		t.Fatalf("node redis outbox backend = %q", redisCfg.HA.Outbox.Backend)
	}
	if got := redisCfg.HA.Outbox.Addr; got != "redis.internal:6379" {
		t.Fatalf("node redis outbox addr = %q, want shared spool addr", got)
	}
	optInCfg := mustParseConfig646(t, base("  outbox: {backend: file, allow_unsafe_file: true}"))
	if !optInCfg.HA.Outbox.AllowUnsafeFile || optInCfg.HA.Outbox.Backend != "file" {
		t.Fatalf("node file unsafe opt-in not decoded: %+v", optInCfg.HA.Outbox)
	}

	// 非 node 模式 file outbox 仍是正常默认。
	for _, body := range []string{
		`version: 1
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
		`version: 1
ha:
  mode: process
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
`,
	} {
		mustParseConfig646(t, body)
	}
}

// TestConfigTopologyErrorsRedactSecrets646 确认拓扑错误文本保留可操作的
// 字段/账号/路径信息，同时不泄漏配置中的敏感值。
func TestConfigTopologyErrorsRedactSecrets646(t *testing.T) {
	const secret = "TOPOLOGY-SECRET-646-NEVER-PRINT"
	root := t.TempDir()
	body := fmt.Sprintf(`version: 1
admin:
  listen: "127.0.0.1:18090"
  tokens:
    - {name: owner, token: %q, role: owner}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080", token: %q}
    spool_dir: %q
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
`, secret, secret, filepath.Join(root, "shared"), filepath.Join(root, "shared"))
	err := requireParseConfigError646(t, body, "listen address collision", "account[0]", "account[1]")
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("topology error leaked secret: %v", err)
	}
	// 目录错误同样保留双方账号与路径，不泄漏 secret。
	bodyDir := fmt.Sprintf(`version: 1
admin:
  listen: "127.0.0.1:18090"
  tokens:
    - {name: owner, token: %q, role: owner}
accounts:
  - tenant: t
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:18080"}
    spool_dir: %q
  - tenant: t
    account: "2"
    onebot: {mode: reverse, listen: "127.0.0.1:18081"}
    spool_dir: %q
`, secret, filepath.Join(root, "shared2"), filepath.Join(root, "shared2"))
	err = requireParseConfigError646(t, bodyDir, "directory collision", "t/onebot/1", "t/onebot/2", filepath.Join(root, "shared2"))
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("directory error leaked secret: %v", err)
	}
}
