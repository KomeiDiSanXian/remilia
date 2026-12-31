package qq

// botinfo_regression_test.go 回归 #880：真实 /users/@me 响应不含 bot 字段。

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestQQBotInfoLiveShapeMissingBot880 覆盖现场真实响应（无 bot 字段）与显式
// bot:true/false，确保 /users/@me 自身资料缺省视为机器人且保留显式值。
func TestQQBotInfoLiveShapeMissingBot880(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantIsBot bool
	}{
		{
			name: "live-without-bot-field",
			body: `{"id":"7030005770856104978","username":"ws test","avatar":"https://example.com/a.png",` +
				`"share_url":"https://qun.qq.com/qunpro/robot/qunshare?data=x","welcome_msg":""}`,
			wantIsBot: true,
		},
		{
			name: "explicit-bot-true",
			body: `{"id":"bot-1","username":"bot","avatar":"https://e/a.png","bot":true,` +
				`"union_openid":"un-1","union_user_account":"acct-1","share_url":"https://qun.qq.com/share","welcome_msg":"hi"}`,
			wantIsBot: true,
		},
		{
			name:      "explicit-bot-false",
			body:      `{"id":"u-1","username":"user","avatar":"https://e/u.png","bot":false}`,
			wantIsBot: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/users/@me" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(body))
			})
			profile, err := a.GetBotInfo(context.Background())
			if err != nil {
				t.Fatalf("GetBotInfo: %v", err)
			}
			if profile.IsBot != tc.wantIsBot {
				t.Fatalf("IsBot = %v, want %v (profile=%+v)", profile.IsBot, tc.wantIsBot, profile)
			}
			if tc.name == "live-without-bot-field" {
				if profile.ID != "7030005770856104978" || profile.DisplayName != "ws test" ||
					profile.AvatarURL != "https://example.com/a.png" || profile.ShareURL == "" {
					t.Fatalf("profile fields = %+v", profile)
				}
			}
		})
	}

	t.Run("invalid-json", func(t *testing.T) {
		a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		})
		if _, err := a.GetBotInfo(context.Background()); err == nil {
			t.Fatal("GetBotInfo invalid JSON should fail")
		}
	})
}
