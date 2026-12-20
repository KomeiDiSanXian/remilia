// Package webhooktime 提供平台入站 Webhook 签名时间戳的解析与新鲜度校验。
//
// Discord interactions、QQ 官方 webhook 与企业微信 URL 回调都使用 Unix 秒时间戳
// 参与签名；仅在签名校验之外再校验时间戳落在有界窗口内，才能拒绝被捕获的旧
// 请求重放。时间戳严格限制为非空十进制数字字符串，避免前导符号/空格或溢出值
// 绕过解析；窗口为前后对称的允许偏差（恰好等于边界仍接受）。
package webhooktime

import (
	"errors"
	"strconv"
	"time"
)

// DefaultWindow 是入站 webhook 签名时间戳默认允许的前后偏差（5 分钟）。
const DefaultWindow = 5 * time.Minute

var (
	// ErrMalformed 表示时间戳缺失、不是纯十进制数字或超出 int64 范围。
	ErrMalformed = errors.New("webhooktime: malformed timestamp")
	// ErrOutsideWindow 表示时间戳超出允许的防重放窗口（过早或过晚）。
	ErrOutsideWindow = errors.New("webhooktime: timestamp outside replay window")
)

// Check 解析 Unix 秒时间戳，并校验其相对 now 的偏差不超过 window。
//
// window <= 0 时使用 DefaultWindow。valid 要求时间戳为非空十进制数字字符串；
// 恰好等于窗口边界（now-window 或 now+window）视为新鲜。解析后的秒数按
// time.Unix 转换，time.Time.Sub 对极端值饱和，因此超大/极小值都会稳定返回
// ErrOutsideWindow 或 ErrMalformed，不会溢出或 panic。
func Check(raw string, now time.Time, window time.Duration) error {
	if window <= 0 {
		window = DefaultWindow
	}
	if raw == "" {
		return ErrMalformed
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return ErrMalformed
		}
	}
	secs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return ErrMalformed
	}
	at := time.Unix(secs, 0)
	if now.Sub(at) > window || at.Sub(now) > window {
		return ErrOutsideWindow
	}
	return nil
}
