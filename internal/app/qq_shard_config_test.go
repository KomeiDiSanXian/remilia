package app

import (
	"strings"
	"testing"
)

// #853：QQ ws 分片配置解析、校验与 BuildTransport 接线。
func TestQQShardConfig853(t *testing.T) {
	t.Run("ParseAndBuild", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(`
accounts:
  - platform: qq
    account: "qq1"
    qq:
      app_id: app
      app_secret: secret
      mode: ws
      shard_id: 2
      shard_count: 4
`))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		ac := cfg.Accounts[0]
		if ac.QQ.ShardID != 2 || ac.QQ.ShardCount != 4 {
			t.Fatalf("qq shard = %d/%d, want 2/4", ac.QQ.ShardID, ac.QQ.ShardCount)
		}
		if _, _, _, err := BuildTransport(ac); err != nil {
			t.Fatalf("BuildTransport: %v", err)
		}
	})

	t.Run("DefaultSingleShard", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(`
accounts:
  - platform: qq
    account: "qq1"
    qq: {app_id: app, app_secret: secret, mode: ws}
`))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		ac := cfg.Accounts[0]
		if ac.QQ.ShardID != 0 || ac.QQ.ShardCount != 0 {
			t.Fatalf("default qq shard = %d/%d, want 0/0", ac.QQ.ShardID, ac.QQ.ShardCount)
		}
		if _, _, _, err := BuildTransport(ac); err != nil {
			t.Fatalf("BuildTransport default: %v", err)
		}
	})

	invalid := []struct {
		name string
		body string
		want string
	}{
		{
			name: "NegativeCount",
			body: `
accounts:
  - platform: qq
    account: "qq1"
    qq: {app_id: app, app_secret: secret, mode: ws, shard_id: 0, shard_count: -1}
`,
			want: "qq.shard_count must be >= 0",
		},
		{
			name: "NegativeID",
			body: `
accounts:
  - platform: qq
    account: "qq1"
    qq: {app_id: app, app_secret: secret, mode: ws, shard_id: -1, shard_count: 2}
`,
			want: "qq.shard_id",
		},
		{
			name: "IDOutOfRange",
			body: `
accounts:
  - platform: qq
    account: "qq1"
    qq: {app_id: app, app_secret: secret, mode: ws, shard_id: 2, shard_count: 2}
`,
			want: "qq.shard_id",
		},
		{
			name: "WebhookSharded",
			body: `
accounts:
  - platform: qq
    account: "qq1"
    qq:
      app_id: app
      app_secret: secret
      mode: webhook
      listen: "127.0.0.1:0"
      shard_id: 0
      shard_count: 2
`,
			want: "qq sharding is only supported in ws mode",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
