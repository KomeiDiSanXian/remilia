package doctor

import "testing"

// #823：doctor 的 QQ token 探测默认地址必须与官方 access-token 文档一致。
func TestQQDefaultTokenURL823(t *testing.T) {
	if qqDefaultTokenURL != "https://api.bot.qq.com/app/getAppAccessToken" {
		t.Fatalf("qqDefaultTokenURL = %q", qqDefaultTokenURL)
	}
}
