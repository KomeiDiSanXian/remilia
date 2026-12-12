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
