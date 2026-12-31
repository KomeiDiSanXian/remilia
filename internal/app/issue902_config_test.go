package app

// #902 配置回归：OneBot Origin 白名单/QQ 可信媒体主机/入站 HTTP 超时字段
// 可解析并接线；非法白名单、非法媒体主机与非法超时在 ParseConfig 阶段拒绝。

import (
	"strings"
	"testing"
	"time"
)

func TestInboundHardeningConfigParseAndValidation902(t *testing.T) {
	oneBotYAML := `
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot:
      mode: reverse
      listen: "127.0.0.1:0"
      allowed_origins: ["https://ops.example.com"]
      read_header_timeout: 5s
      read_timeout: 7s
      idle_timeout: 9s
    connectors:
      - name: ci
        type: webhook
        webhook:
          listen: "127.0.0.1:0"
          secret: "connector-secret-902"
          read_timeout: 6s
          idle_timeout: 8s
        mapping:
          kind: notice
          text: "hi"
`
	cfg, err := ParseConfig([]byte(oneBotYAML))
	if err != nil {
		t.Fatalf("ParseConfig onebot: %v", err)
	}
	ac := cfg.Accounts[0]
	if len(ac.OneBot.AllowedOrigins) != 1 || ac.OneBot.AllowedOrigins[0] != "https://ops.example.com" {
		t.Fatalf("allowed_origins = %v", ac.OneBot.AllowedOrigins)
	}
	if ac.OneBot.ReadHeaderTimeout != "5s" || ac.OneBot.ReadTimeout != "7s" || ac.OneBot.IdleTimeout != "9s" {
		t.Fatalf("onebot timeouts = %+v", ac.OneBot)
	}
	webhookCfg, err := ac.Connectors[0].toWebhookConfig(ac.AccountRef())
	if err != nil {
		t.Fatalf("toWebhookConfig: %v", err)
	}
	if webhookCfg.ReadTimeout != 6*time.Second || webhookCfg.IdleTimeout != 8*time.Second {
		t.Fatalf("connector webhook timeouts = read=%v idle=%v", webhookCfg.ReadTimeout, webhookCfg.IdleTimeout)
	}

	qqYAML := `
accounts:
  - tenant: t
    platform: qq
    account: "appid"
    qq:
      app_id: "app"
      app_secret: "secret"
      mode: webhook
      listen: "127.0.0.1:0"
      trusted_media_hosts: ["media.example.com", "*.cdn.example.com"]
      read_timeout: 7s
`
	cfg, err = ParseConfig([]byte(qqYAML))
	if err != nil {
		t.Fatalf("ParseConfig qq: %v", err)
	}
	qqCfg := cfg.Accounts[0].QQ
	if len(qqCfg.TrustedMediaHosts) != 2 || qqCfg.TrustedMediaHosts[0] != "media.example.com" ||
		qqCfg.TrustedMediaHosts[1] != "*.cdn.example.com" || qqCfg.ReadTimeout != "7s" {
		t.Fatalf("qq config = %+v", qqCfg)
	}

	invalid := []struct {
		name string
		body string
		want string
	}{
		{
			"onebot-invalid-origin",
			strings.Replace(oneBotYAML, `["https://ops.example.com"]`, `["ftp://bad.example"]`, 1),
			"allowed_origins",
		},
		{
			"onebot-negative-timeout",
			strings.Replace(oneBotYAML, "read_timeout: 7s", "read_timeout: -1s", 1),
			"read_timeout",
		},
		{
			"connector-negative-timeout",
			strings.Replace(oneBotYAML, "read_timeout: 6s", "read_timeout: -1s", 1),
			"read_timeout",
		},
		{
			"qq-invalid-media-host",
			strings.Replace(qqYAML, `["media.example.com", "*.cdn.example.com"]`, `["*"]`, 1),
			"trusted_media_hosts",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(tc.body)); err == nil {
				t.Fatal("ParseConfig accepted invalid config")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig error = %v, want %q", err, tc.want)
			}
		})
	}
}
