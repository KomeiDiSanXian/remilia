package connector

import (
	"regexp"
	"strings"
)

const redactedValue = "<redacted>"

var (
	redactBearer = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/:=\-]+`)
	redactUser   = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
)

// RedactString 从文本中移除给定 secret 值与常见凭据形态（Bearer token、URL userinfo）。
//
// 连接器只把错误文本写入状态/日志前调用它，保证配置的 secret、secret_file 内容与
// Authorization 值永远不会出现在错误、日志、audit 或 admin 状态中。
func RedactString(text string, secrets ...string) string {
	if text == "" {
		return text
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, redactedValue)
	}
	text = redactBearer.ReplaceAllString(text, "Bearer "+redactedValue)
	text = redactUser.ReplaceAllString(text, "://"+redactedValue+"@")
	return text
}
