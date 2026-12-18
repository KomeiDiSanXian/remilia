package app

import (
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/egress"
)

const fuzzValidConfigYAML = `
version: 1
accounts:
  - tenant: t
    platform: onebot
    account: "10001"
    onebot:
      mode: reverse
      listen: "127.0.0.1:8080"
`

func FuzzParseConfigYAML(f *testing.F) {
	for _, seed := range []string{
		fuzzValidConfigYAML,
		`accounts:
  - account: "10001"
    onebot: {listen: "127.0.0.1:8080"}
`,
		`accounts:
  - platform: telegram
    account: "bot"
    telegram: {token: "x", mode: polling}
`,
		`accounts:
  - platform: satori
    account: "1"
    satori: {server_url: "http://127.0.0.1:5140"}
`,
		`accounts:
  - platform: discord
    account: "1"
    discord: {token: "x"}
`,
		`accounts:
  - platform: qq
    account: "1"
    qq: {app_id: "a", app_secret: "s"}
`,
		`accounts:
  - platform: wechat
    account: "1"
    wechat: {bot_id: "b", secret: "s"}
`,
		`accounts:
  - platform: terminal
    account: local
`,
		"accounts:\n  - account: \"$HOME\"\n    onebot: {listen: \"$LISTEN\"}\n",
		`version: 1
ha: {mode: standalone, profile: standard}
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:8080"}
plugins:
  lang: {enabled: false}
  trust:
    keys:
      - id: k1
        public_key: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
    lockfile: plugin.lock
`,
		`version: 2
accounts: []
`,
		`accounts:
  - account: "1"
    onebot: {mode: bogus}
unknown_top_level: true
`,
		`accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:8080"}
    platform: bogus
`,
		`accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:8080"}
    reply_policy: bogus
`,
		`accounts:
  - tenant: t
    platform: terminal
    account: a
    connectors:
      - name: ci
        type: webhook
        enabled: false
        webhook: {listen: "127.0.0.1:0", secret: "s"}
        mapping: {kind: notice, chat_id: "c", native_id: "n"}
      - name: feed
        type: poll
        enabled: false
        poll: {url: "https://example.com/feed.xml"}
`,
		`accounts:
  - tenant: t
    platform: terminal
    account: a
    connectors:
      - name: bad
        type: poll
        poll: {url: "http://example.com/feed.xml"}
`,
		"accounts:\n  - account: [unterminated\n",
		`::not yaml: [`,
		`null`,
		`{}`,
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		cfg, err := ParseConfig(data)
		if err != nil {
			if cfg != nil {
				t.Fatalf("ParseConfig returned non-nil config on error %v: %+v", err, cfg)
			}
			return
		}
		if cfg == nil {
			t.Fatal("ParseConfig returned nil config without error")
		}
		if cfg.Version != 1 {
			t.Fatalf("version = %d, want 1", cfg.Version)
		}
		if len(cfg.Accounts) == 0 {
			t.Fatal("validated config has no accounts")
		}
		switch cfg.HA.Mode {
		case "standalone", "process", "node":
		default:
			t.Fatalf("invalid ha.mode after validation: %q", cfg.HA.Mode)
		}
		if cfg.Logging.Level == "" || cfg.Logging.Format == "" {
			t.Fatalf("logging defaults missing: %+v", cfg.Logging)
		}
		for i, acct := range cfg.Accounts {
			if acct.Tenant == "" || acct.Platform == "" || acct.Account == "" {
				t.Fatalf("account[%d] missing identity fields after validation: %+v", i, acct)
			}
			if acct.ReplyPolicy == "" {
				t.Fatalf("account[%d] missing reply policy default", i)
			}
		}
		if _, err := cfg.EgressSettings(); err != nil {
			t.Fatalf("validated config EgressSettings: %v", err)
		}
		if _, err := cfg.AdminTokenRules(); err != nil {
			t.Fatalf("validated config AdminTokenRules: %v", err)
		}
		u1, p1 := cfg.SpoolRedisCredentials()
		u2, p2 := cfg.SpoolRedisCredentials()
		if u1 != u2 || p1 != p2 {
			t.Fatalf("SpoolRedisCredentials not deterministic: %q/%q vs %q/%q", u1, p1, u2, p2)
		}
		if got := cfg.PlacementPolicy(); !reflect.DeepEqual(got, cfg.PlacementPolicy()) {
			t.Fatalf("PlacementPolicy not deterministic: %+v vs %+v", got, cfg.PlacementPolicy())
		}
		var settings egress.Config
		settings, err = cfg.EgressSettings()
		if err != nil {
			t.Fatalf("EgressSettings: %v", err)
		}
		if settings.Enabled != cfg.Egress.Enabled {
			t.Fatalf("egress enabled mismatch: %v vs %v", settings.Enabled, cfg.Egress.Enabled)
		}
	})
}
