package app

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func replayWindowTestConfig(t *testing.T, onebotTimeout, discordWindow, qqWindow, wechatWindow string) string {
	t.Helper()
	aesKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	publicKey := strings.Repeat("01", 32)
	return fmt.Sprintf(`
accounts:
  - tenant: t1
    platform: onebot
    account: "10001"
    onebot:
      mode: http_post
      listen: "127.0.0.1:0"
      api_url: "http://127.0.0.1:1"
      api_timeout: %q
  - tenant: t1
    platform: discord
    account: "discord1"
    discord:
      token: tok
      mode: interactions
      listen: "127.0.0.1:0"
      public_key: %q
      replay_window: %q
  - tenant: t1
    platform: qq
    account: "qq1"
    qq:
      app_id: app
      app_secret: secret
      mode: webhook
      listen: "127.0.0.1:0"
      replay_window: %q
  - tenant: t1
    platform: wechat
    account: "wechat1"
    wechat:
      bot_id: bot
      mode: webhook
      token: token
      encoding_aes_key: %q
      listen: "127.0.0.1:0"
      replay_window: %q
`, onebotTimeout, publicKey, discordWindow, qqWindow, aesKey, wechatWindow)
}

// TestTransportReplayWindowAndAPITimeoutConfig678682 验证 #678/#682 配置字段：
// 默认值（api_timeout 10s、replay_window 5m）、显式解析、非法/非正时长拒绝以及
// BuildTransport 接线路径可构造四类适配器。
func TestTransportReplayWindowAndAPITimeoutConfig678682(t *testing.T) {
	t.Run("Defaults", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(`
accounts:
  - platform: onebot
    account: "10001"
    onebot: {listen: "127.0.0.1:0"}
  - platform: discord
    account: "discord1"
    discord: {token: tok}
  - platform: qq
    account: "qq1"
    qq: {app_id: app, app_secret: secret, listen: "127.0.0.1:0"}
  - platform: wechat
    account: "wechat1"
    wechat: {bot_id: bot, mode: ws, secret: secret}
`))
		if err != nil {
			t.Fatalf("ParseConfig defaults: %v", err)
		}
		if got := cfg.Accounts[0].OneBot.APITimeout; got != "10s" {
			t.Fatalf("onebot.api_timeout default = %q, want 10s", got)
		}
		if got := cfg.Accounts[1].Discord.ReplayWindow; got != "5m" {
			t.Fatalf("discord.replay_window default = %q, want 5m", got)
		}
		if got := cfg.Accounts[2].QQ.ReplayWindow; got != "5m" {
			t.Fatalf("qq.replay_window default = %q, want 5m", got)
		}
		if got := cfg.Accounts[3].WeChat.ReplayWindow; got != "5m" {
			t.Fatalf("wechat.replay_window default = %q, want 5m", got)
		}
	})

	t.Run("ExplicitValuesParseAndBuild", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(replayWindowTestConfig(t, "3s", "45s", "90s", "2m")))
		if err != nil {
			t.Fatalf("ParseConfig explicit: %v", err)
		}
		if cfg.Accounts[0].OneBot.APITimeout != "3s" {
			t.Fatalf("onebot.api_timeout = %q, want 3s", cfg.Accounts[0].OneBot.APITimeout)
		}
		if cfg.Accounts[1].Discord.ReplayWindow != "45s" ||
			cfg.Accounts[2].QQ.ReplayWindow != "90s" ||
			cfg.Accounts[3].WeChat.ReplayWindow != "2m" {
			t.Fatalf("replay windows = discord:%q qq:%q wechat:%q",
				cfg.Accounts[1].Discord.ReplayWindow, cfg.Accounts[2].QQ.ReplayWindow, cfg.Accounts[3].WeChat.ReplayWindow)
		}
		if Duration(cfg.Accounts[0].OneBot.APITimeout) != 3*time.Second ||
			Duration(cfg.Accounts[1].Discord.ReplayWindow) != 45*time.Second {
			t.Fatal("duration conversion mismatch")
		}
		for i, ac := range cfg.Accounts {
			if _, _, _, err := BuildTransport(ac); err != nil {
				t.Fatalf("BuildTransport account[%d] (%s): %v", i, ac.Platform, err)
			}
		}
	})

	t.Run("InvalidValuesRejected", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{"onebot invalid duration", replayWindowTestConfig(t, "not-a-duration", "5m", "5m", "5m"), "onebot.api_timeout"},
			{"onebot zero", replayWindowTestConfig(t, "0s", "5m", "5m", "5m"), "onebot.api_timeout must be > 0"},
			{"onebot negative", replayWindowTestConfig(t, "-1s", "5m", "5m", "5m"), "onebot.api_timeout must be > 0"},
			{"discord invalid duration", replayWindowTestConfig(t, "10s", "bogus", "5m", "5m"), "discord.replay_window"},
			{"discord zero", replayWindowTestConfig(t, "10s", "0s", "5m", "5m"), "discord.replay_window must be > 0"},
			{"qq negative", replayWindowTestConfig(t, "10s", "5m", "-5s", "5m"), "qq.replay_window must be > 0"},
			{"wechat invalid duration", replayWindowTestConfig(t, "10s", "5m", "5m", "??"), "wechat.replay_window"},
			{"wechat zero", replayWindowTestConfig(t, "10s", "5m", "5m", "0s"), "wechat.replay_window must be > 0"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseConfig([]byte(tc.body))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("ParseConfig error = %v, want substring %q", err, tc.want)
				}
			})
		}
	})
}
