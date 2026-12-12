package main

import (
	"os"
	"path/filepath"
	"testing"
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
  token: secret
accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected admin token without listen to fail")
	}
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
  lease: {backend: etcd, endpoints: ["127.0.0.1:2379"]}
  spool: {backend: redis, addr: "127.0.0.1:6379"}
  outbox: {backend: redis}
` + base, true},
		{"node-local-spool", `
version: 1
state: {backend: redis}
ha:
  mode: node
  lease: {backend: etcd, endpoints: ["127.0.0.1:2379"]}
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
  lease: {backend: redis, addr: "127.0.0.1:6379", allow_unsafe_redis: true}
  spool: {backend: redis, addr: "127.0.0.1:6379"}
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
  token: "${REMILIA_TEST_TOKEN}"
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
	if cfg.Admin.Token != "s3cret" || cfg.Accounts[0].OneBot.Token != "s3cret" {
		t.Fatalf("env not expanded: admin=%q onebot=%q", cfg.Admin.Token, cfg.Accounts[0].OneBot.Token)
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
  token: secret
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
