package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadConfigDefaults(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Node.ID == "" || cfg.HA.Lease.Backend != "memory" || cfg.HA.Spool.Backend != "wal" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Version != 1 || cfg.HA.Mode != "process" || cfg.HA.Profile != "standard" || cfg.HA.Outbox.Backend != "file" {
		t.Fatalf("unexpected ha defaults: %+v", cfg)
	}
	a := cfg.Accounts[0]
	if a.Tenant != "default" || a.Platform != "onebot" || a.OneBot.Path != "/" {
		t.Fatalf("unexpected account defaults: %+v", a)
	}
	if a.SpoolDir == "" || a.OutboxDir == "" {
		t.Fatalf("missing data dirs: %+v", a)
	}
}

func TestLoadConfigRejectsInvalid(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
ha:
  spool: {backend: nope}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected invalid spool backend to fail")
	}
}

func TestLoadConfigRejectsDuplicateAccount(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
  - account: "10001"
    onebot: {listen: "127.0.0.1:8081"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected duplicate account to fail")
	}
}

func TestLoadConfigRejectsTokenWithoutAdmin(t *testing.T) {
	path := writeConfig(t, `
admin:
  tokens:
    - {name: owner, token: secret, role: owner}
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected admin tokens without listen to fail")
	}
}

// TestCheckRejectsPublicAdminWithoutToken 覆盖 #285：--check 使用的 LoadConfig
// 必须提前拒绝无 token 的公开 admin 监听，而不是等 control.New 在启动时失败。
func TestCheckRejectsPublicAdminWithoutToken(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	for _, listen := range []string{"0.0.0.0:8090", ":8090", "[::]:8090"} {
		body := "admin:\n  listen: \"" + listen + "\"\n" + base
		if _, err := LoadConfig(writeConfig(t, body)); err == nil {
			t.Errorf("public admin listen %q without token should fail", listen)
		}
	}
	for _, listen := range []string{"127.0.0.1:8090", "localhost:8090", "[::1]:8090"} {
		body := "admin:\n  listen: \"" + listen + "\"\n" + base
		if _, err := LoadConfig(writeConfig(t, body)); err != nil {
			t.Errorf("loopback admin listen %q without token should be allowed: %v", listen, err)
		}
	}
}

// TestConfigPluginNamesMatchManifests 覆盖 #285/#679：plugins.* 必须对应真实 manifest；
// 预发布别名 plugins.lang 已移除并给出迁移指引；未知插件名必须被拒绝。
func TestConfigPluginNamesMatchManifests(t *testing.T) {
	reg, err := newPluginRegistry()
	if err != nil {
		t.Fatalf("newPluginRegistry: %v", err)
	}
	known := reg.Names()
	if len(known) == 0 {
		t.Fatal("no builtin plugin manifests registered")
	}
	for _, name := range known {
		cfg := &Config{Plugins: map[string]map[string]any{name: {"enabled": false}}}
		if err := cfg.ValidatePluginNames(known); err != nil {
			t.Errorf("manifest %q should be accepted: %v", name, err)
		}
	}

	path := writeConfig(t, `
plugins:
  lang:
    enabled: false
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "plugins.lang was removed before v2.0") ||
		!strings.Contains(err.Error(), "plugins.i18n") {
		t.Fatalf("LoadConfig with plugins.lang = %v, want migration guidance", err)
	}
	i18nPath := writeConfig(t, `
plugins:
  i18n:
    enabled: false
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	cfg, err := LoadConfig(i18nPath)
	if err != nil {
		t.Fatalf("LoadConfig with plugins.i18n: %v", err)
	}
	if err := cfg.ValidatePluginNames(known); err != nil {
		t.Fatalf("plugins.i18n config should validate: %v", err)
	}

	for _, name := range examplePluginNames(t) {
		if _, ok := reg.Manifest(name); ok {
			continue
		}
		t.Errorf("config.example.yaml documents unknown plugin %q", name)
	}

	unknown := &Config{Plugins: map[string]map[string]any{"definitely-missing": {"enabled": false}}}
	if err := unknown.ValidatePluginNames(known); err == nil {
		t.Fatal("unknown plugin name should fail validation")
	}
}

// TestCheckRejectsInvalidPluginConfig 覆盖 #361：--check 路径必须按
// ConfigSchema 校验 plugins.<name>，错误文本与启动时 validatePluginConfig 一致；
// 未知键对声明 schema 的插件报错，对无 schema 插件透传，合法配置仍通过。
func TestCheckRejectsInvalidPluginConfig(t *testing.T) {
	reg, err := newPluginRegistry()
	if err != nil {
		t.Fatalf("newPluginRegistry: %v", err)
	}
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	check := func(t *testing.T, body string) error {
		t.Helper()
		cfg, err := LoadConfig(writeConfig(t, body))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if err := cfg.ValidatePluginNames(reg.Names()); err != nil {
			return err
		}
		return reg.ValidatePluginConfigs(cfg.Plugins)
	}

	t.Run("invalid duration", func(t *testing.T) {
		err := check(t, `plugins:
  updater:
    boot_grace: not-a-duration
`+base)
		if err == nil {
			t.Fatal("--check should reject invalid plugin duration")
		}
		for _, want := range []string{`plugin: config "updater"`, `invalid duration "not-a-duration"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want it to contain %q", err, want)
			}
		}
	})

	t.Run("unknown key", func(t *testing.T) {
		err := check(t, `plugins:
  updater:
    unknown_key: true
`+base)
		if err == nil || !strings.Contains(err.Error(), `unknown config key(s) "unknown_key"`) {
			t.Fatalf("error = %v, want unknown config key rejection", err)
		}
	})

	t.Run("wrong type", func(t *testing.T) {
		err := check(t, `plugins:
  ratelimit:
    per_minute: "many"
`+base)
		if err == nil || !strings.Contains(err.Error(), `plugin: config "ratelimit"`) {
			t.Fatalf("error = %v, want wrong type rejection", err)
		}
	})

	t.Run("out of range int float", func(t *testing.T) {
		err := check(t, `plugins:
  ratelimit:
    per_minute: 9.223372036854775808e18
`+base)
		if err == nil {
			t.Fatal("--check should reject out-of-range float64 int config")
		}
		for _, want := range []string{`plugin: config "ratelimit"`, "expected int"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want it to contain %q", err, want)
			}
		}
	})

	t.Run("valid config and schema-less passthrough", func(t *testing.T) {
		err := check(t, `plugins:
  updater:
    enabled: false
    boot_grace: 5s
  permission:
    some_future_key: true
`+base)
		if err != nil {
			t.Fatalf("valid plugin config rejected: %v", err)
		}
	})

	t.Run("same error as startup", func(t *testing.T) {
		schemaReg := plugin.NewRegistry()
		if err := schemaReg.Register(func() *plugin.Descriptor {
			return &plugin.Descriptor{
				Manifest: plugin.Manifest{
					APIVersion: "v2", Name: "conf", Version: "1.0.0",
					Scope: plugin.ScopeAccount, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
				},
				ConfigSchema: []plugin.ConfigField{
					{Key: "timeout", Type: plugin.ConfigTypeDuration},
				},
				Setup: func(*plugin.Context) (any, error) { return "conf", nil },
			}
		}); err != nil {
			t.Fatalf("Register conf: %v", err)
		}
		cfg, err := LoadConfig(writeConfig(t, `plugins:
  conf:
    timeout: nope
`+base))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		checkErr := schemaReg.ValidatePluginConfigs(cfg.Plugins)
		if checkErr == nil {
			t.Fatal("ValidatePluginConfigs should reject invalid duration")
		}
		account := identity.AccountRef{Tenant: "default", Platform: "onebot", Account: "10001"}
		h, err := plugin.NewHost(plugin.HostConfig{
			Scope:    plugin.ScopeAccount,
			Account:  &account,
			Registry: schemaReg,
			Engine:   engine.New(),
			Config:   cfg.Plugins,
		})
		if err != nil {
			t.Fatalf("NewHost: %v", err)
		}
		startErr := h.Start(t.Context())
		if startErr == nil {
			t.Fatal("Start should reject invalid plugin config")
		}
		if startErr.Error() != checkErr.Error() {
			t.Fatalf("startup error = %q, check error = %q, want identical", startErr, checkErr)
		}
	})
}

// examplePluginNames 提取 config.example.yaml 中 plugins 段的两空格注释项。
func examplePluginNames(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}
	re := regexp.MustCompile(`^  # ([a-z0-9_]+):`)
	inPlugins := false
	var names []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if !inPlugins {
			if line == "plugins:" {
				inPlugins = true
			}
			continue
		}
		if line != "" && !strings.HasPrefix(line, " ") {
			break
		}
		if match := re.FindStringSubmatch(line); match != nil {
			// #239/#427：trust 与 registry 是保留键，不是插件名。
			if match[1] == "trust" || match[1] == "registry" {
				continue
			}
			names = append(names, match[1])
		}
	}
	if len(names) == 0 {
		t.Fatal("no plugin names parsed from config.example.yaml")
	}
	return names
}

func TestLoadConfigNodeModeValidation(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"node-memory", `
version: 1
ha:
  mode: node
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
` + base, false},
		{"node-etcd-redis", `
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis}
` + base, true},
		{"node-local-spool", `
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["etcd.internal:2379"]}
  spool: {backend: wal}
  outbox: {backend: file}
` + base, false},
		{"node-redis-unsafe-missing", `
version: 1
ha:
  mode: node
  lease: {backend: redis, addr: "127.0.0.1:6379"}
  spool: {backend: redis, addr: "127.0.0.1:6379"}
  outbox: {backend: redis}
` + base, false},
		{"node-redis-unsafe", `
version: 1
state: {backend: redis}
ha:
  mode: node
  profile: standard
  lease: {backend: redis, addr: "redis.internal:6379", allow_unsafe_redis: true}
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis}
` + base, true},
		{"standalone-redis", `
version: 1
ha:
  mode: standalone
  lease: {backend: redis}
  spool: {backend: wal}
  outbox: {backend: file}
` + base, false},
		{"bad-version", `
version: 2
` + base, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			_, err := LoadConfig(path)
			if tc.ok && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// TestNodeModeRequiresSharedRedisAddr 覆盖 #270：etcd/k8s 租约没有 lease.addr
// 可继承时，node 模式必须显式配置共享 spool Redis 地址。
func TestNodeModeRequiresSharedRedisAddr(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	leases := []struct {
		name  string
		lease string
	}{
		{"etcd", `{backend: etcd, endpoints: ["etcd.internal:2379"]}`},
		{"k8s", `{backend: k8s}`},
	}
	for _, tc := range leases {
		body := fmt.Sprintf(`
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: %s
  spool: {backend: redis}
  outbox: {backend: redis}
%s`, tc.lease, base)
		if _, err := LoadConfig(writeConfig(t, body)); err == nil {
			t.Errorf("%s node profile without spool.addr should fail", tc.name)
		}
	}
}

// TestNodeModeRejectsLocalhostDefault 覆盖 #270：空地址不能解析成 127.0.0.1，
// 显式回环地址也不能用于 node 模式的共享 spool/state/dedup/outbox。
func TestNodeModeRejectsLocalhostDefault(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	for _, lease := range []string{
		`{backend: etcd, endpoints: ["etcd.internal:2379"]}`,
		`{backend: k8s}`,
	} {
		for _, addr := range []string{"127.0.0.1:6379", "localhost:6379", "[::1]:6379", ":6379"} {
			body := fmt.Sprintf(`
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: %s
  spool: {backend: redis, addr: "%s"}
  outbox: {backend: redis}
%s`, lease, addr, base)
			if _, err := LoadConfig(writeConfig(t, body)); err == nil {
				t.Errorf("loopback spool.addr %q should fail for %s lease", addr, lease)
			}
		}
	}

	for _, lease := range []string{
		`{backend: etcd, endpoints: ["etcd.internal:2379"]}`,
		`{backend: k8s}`,
	} {
		shared := fmt.Sprintf(`
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: %s
  spool: {backend: redis, addr: "redis.internal:6379"}
  outbox: {backend: redis}
%s`, lease, base)
		cfg, err := LoadConfig(writeConfig(t, shared))
		if err != nil {
			t.Fatalf("shared Redis config should pass for %s lease: %v", lease, err)
		}
		// 一个显式 spool.addr 复用给 state/dedup/outbox，避免 operator 配三份。
		if cfg.HA.Spool.Addr != "redis.internal:6379" ||
			cfg.State.Addr != "redis.internal:6379" ||
			cfg.HA.Outbox.Addr != "redis.internal:6379" {
			t.Fatalf("shared address not reused for %s lease: spool=%q state=%q outbox=%q",
				lease, cfg.HA.Spool.Addr, cfg.State.Addr, cfg.HA.Outbox.Addr)
		}
	}
}

func TestLoadConfigReplyPolicy(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
    reply_policy: fallback_active
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].ReplyPolicy != "fallback_active" {
		t.Fatalf("reply policy = %q", cfg.Accounts[0].ReplyPolicy)
	}
	bad := writeConfig(t, `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
    reply_policy: nope
`)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("expected invalid reply_policy to fail")
	}
}

func TestLoadConfigRejectsUnknownFields(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
ha:
  lease:
    backend: memory
    unknown_field: true
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unknown field should be rejected")
	}
}

func TestLoadConfigExpandsEnv(t *testing.T) {
	t.Setenv("REMILIA_TEST_TOKEN", "s3cret")
	path := writeConfig(t, `
admin:
  listen: "127.0.0.1:8090"
  tokens:
    - {name: owner, token: "${REMILIA_TEST_TOKEN}", role: owner}
accounts:
  - account: "10001"
    onebot:
      listen: "127.0.0.1:8080"
      token: "$REMILIA_TEST_TOKEN"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Admin.Tokens) != 1 || cfg.Admin.Tokens[0].Token != "s3cret" || cfg.Accounts[0].OneBot.Token != "s3cret" {
		t.Fatalf("env not expanded: admin=%+v onebot=%q", cfg.Admin.Tokens, cfg.Accounts[0].OneBot.Token)
	}
}

func TestLoadConfigTelegramAccount(t *testing.T) {
	path := writeConfig(t, `
state:
  backend: file
  dir: data/state
accounts:
  - platform: telegram
    account: "123"
    telegram:
      token: "tok"
      poll_timeout: 5s
    state_dir: data/tg/state
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].Telegram.PollTimeout != "5s" {
		t.Fatalf("poll timeout = %q", cfg.Accounts[0].Telegram.PollTimeout)
	}
	if cfg.State.Backend != "file" || cfg.Accounts[0].StateDir == "" {
		t.Fatalf("state = %+v account = %+v", cfg.State, cfg.Accounts[0])
	}
}

func TestLoadConfigSQLiteState(t *testing.T) {
	path := writeConfig(t, `
state:
  backend: sqlite
accounts:
  - platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.State.Backend != "sqlite" || cfg.Accounts[0].StateDir == "" {
		t.Fatalf("state = %+v account = %+v", cfg.State, cfg.Accounts[0])
	}

	bad := writeConfig(t, `
state:
  backend: sqlite-bad
accounts:
  - platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
`)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("unsupported state backend should fail")
	}
}

// 修复 #181：state.max_entries 只对 file 后端生效，用于给大 namespace 设置硬上限。
func TestLoadConfigStateMaxEntries(t *testing.T) {
	path := writeConfig(t, `
state:
  backend: file
  dir: data/state
  max_entries: 500
accounts:
  - platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
    state_dir: data/state/onebot
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.State.MaxEntries != 500 {
		t.Fatalf("max_entries = %d, want 500", cfg.State.MaxEntries)
	}

	bad := writeConfig(t, `
state:
  backend: file
  dir: data/state
  max_entries: -1
accounts:
  - platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
      path: "/"
    state_dir: data/state/onebot
`)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("negative state.max_entries should fail")
	}
}

func TestLoadConfigTelegramRequiresToken(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - platform: telegram
    account: "123"
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("missing telegram token should fail")
	}
}

func TestLoadConfigWeChatModes(t *testing.T) {
	ws := writeConfig(t, `
accounts:
  - platform: wechat
    account: "bot"
    wechat:
      bot_id: bot
      secret: s
    state_dir: data/wechat/state
`)
	cfg, err := LoadConfig(ws)
	if err != nil {
		t.Fatalf("ws config: %v", err)
	}
	if cfg.Accounts[0].WeChat.Secret != "s" {
		t.Fatalf("wechat = %+v", cfg.Accounts[0].WeChat)
	}
	missingSecret := writeConfig(t, `
accounts:
  - platform: wechat
    account: "bot"
    wechat:
      bot_id: bot
      mode: ws
`)
	if _, err := LoadConfig(missingSecret); err == nil {
		t.Fatal("ws mode without secret should fail")
	}
	webhook := writeConfig(t, `
accounts:
  - platform: wechat
    account: "bot"
    wechat:
      bot_id: bot
      mode: webhook
      token: t
      encoding_aes_key: 0123456789012345678901234567890123456789012
      listen: 127.0.0.1:0
`)
	if _, err := LoadConfig(webhook); err != nil {
		t.Fatalf("webhook config: %v", err)
	}
}

func TestLoadConfigTelegramWebhookMode(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - platform: telegram
    account: "123"
    telegram:
      token: tok
      mode: webhook
      listen: 127.0.0.1:8443
      webhook_secret: s3cret
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].Telegram.Mode != "webhook" || cfg.Accounts[0].Telegram.Listen == "" {
		t.Fatalf("telegram = %+v", cfg.Accounts[0].Telegram)
	}
	missing := writeConfig(t, `
accounts:
  - platform: telegram
    account: "123"
    telegram:
      token: tok
      mode: webhook
`)
	if _, err := LoadConfig(missing); err == nil {
		t.Fatal("telegram webhook without listen should fail")
	}
}

func TestLoadConfigSatoriWebhookMode(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - platform: satori
    account: "123"
    satori:
      server_url: http://127.0.0.1:5140
      mode: webhook
      listen: 127.0.0.1:5141
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].Satori.Mode != "webhook" || cfg.Accounts[0].Satori.Path != "/satori/webhook" {
		t.Fatalf("satori = %+v", cfg.Accounts[0].Satori)
	}
	missing := writeConfig(t, `
accounts:
  - platform: satori
    account: "123"
    satori:
      server_url: http://127.0.0.1:5140
      mode: webhook
`)
	if _, err := LoadConfig(missing); err == nil {
		t.Fatal("satori webhook without listen should fail")
	}
}

func TestLoadConfigDiscordInteractionsMode(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - platform: discord
    account: "123"
    discord:
      token: tok
      mode: interactions
      listen: 127.0.0.1:8095
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("discord interactions without public_key should fail")
	}
	path = writeConfig(t, `
accounts:
  - platform: discord
    account: "123"
    discord:
      token: tok
      mode: interactions
      listen: 127.0.0.1:8095
      public_key: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].Discord.Path != "/discord/interactions" {
		t.Fatalf("discord = %+v", cfg.Accounts[0].Discord)
	}
}

func TestLoadConfigQQWebSocketMode(t *testing.T) {
	path := writeConfig(t, `
accounts:
  - platform: qq
    account: "123"
    qq:
      app_id: app
      app_secret: secret
      mode: ws
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Accounts[0].QQ.Mode != "ws" || cfg.Accounts[0].QQ.Path != "/qq/webhook" {
		t.Fatalf("qq = %+v", cfg.Accounts[0].QQ)
	}
	// #219：未配置 intents 时为 0，由适配器回退到不含特权位的安全默认值。
	if cfg.Accounts[0].QQ.Intents != 0 {
		t.Fatalf("qq.intents default = %d, want 0", cfg.Accounts[0].QQ.Intents)
	}

	path = writeConfig(t, `
accounts:
  - platform: qq
    account: "123"
    qq:
      app_id: app
      app_secret: secret
      mode: ws
      intents: 1073741824
`)
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig with intents: %v", err)
	}
	if cfg.Accounts[0].QQ.Intents != 1<<30 {
		t.Fatalf("qq.intents = %d, want %d", cfg.Accounts[0].QQ.Intents, 1<<30)
	}
}

func TestLoadConfigObservabilityDefaults(t *testing.T) {
	path := writeConfig(t, `
admin:
  listen: "127.0.0.1:8090"
observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
  pprof:
    enabled: true
  coredump:
    enabled: true
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	tr := cfg.Observability.Tracing
	if tr.ServiceName != "remilia" {
		t.Fatalf("service_name default = %q, want remilia", tr.ServiceName)
	}
	if tr.SampleRatio == nil || *tr.SampleRatio != 1.0 {
		t.Fatalf("sample_ratio default = %v, want 1.0", tr.SampleRatio)
	}
	if cfg.Observability.PProf.Listen != "127.0.0.1:8090" {
		t.Fatalf("pprof.listen default = %q, want admin.listen", cfg.Observability.PProf.Listen)
	}
	if cfg.Observability.CoreDump.Dir == "" {
		t.Fatal("coredump.dir default is empty")
	}
}

func TestLoadConfigObservabilityValidation(t *testing.T) {
	base := `
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{
			name: "tracing-without-endpoint",
			body: base + `
observability:
  tracing: {enabled: true}
`,
		},
		{
			name: "tracing-invalid-ratio",
			body: base + `
observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 1.5
`,
		},
		{
			name: "tracing-zero-ratio",
			body: base + `
observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    sample_ratio: 0
`,
			ok: true,
		},
		{
			name: "pprof-without-any-listen",
			body: base + `
observability:
  pprof: {enabled: true}
`,
		},
		{
			name: "pprof-loopback-admin-without-token",
			body: base + `
admin:
  listen: "127.0.0.1:8090"
observability:
  pprof: {enabled: true}
`,
			ok: true,
		},
		{
			name: "pprof-public-admin-without-token",
			body: base + `
admin:
  listen: "0.0.0.0:8090"
observability:
  pprof: {enabled: true}
`,
		},
		{
			name: "pprof-public-admin-with-token",
			body: base + `
admin:
  listen: "0.0.0.0:8090"
  tokens:
    - {name: owner, token: secret, role: owner}
observability:
  pprof: {enabled: true}
`,
			ok: true,
		},
		{
			name: "pprof-dedicated-public-without-token",
			body: base + `
observability:
  pprof:
    enabled: true
    listen: "0.0.0.0:8091"
`,
		},
		{
			name: "pprof-dedicated-public-with-token",
			body: base + `
observability:
  pprof:
    enabled: true
    listen: "0.0.0.0:8091"
    token: secret
`,
			ok: true,
		},
		{
			name: "pprof-dedicated-loopback-without-token",
			body: base + `
observability:
  pprof:
    enabled: true
    listen: "127.0.0.1:8091"
`,
			ok: true,
		},
		{
			name: "coredump-without-dir-is-defaulted",
			body: base + `
observability:
  coredump: {enabled: true}
`,
			ok: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(writeConfig(t, tc.body))
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestLoadConfigObservabilityRejectsUnknownField(t *testing.T) {
	path := writeConfig(t, `
observability:
  tracing:
    enabled: true
    endpoint: "http://127.0.0.1:4318"
    exporter: zipkin
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected unknown observability field to fail")
	}
}
