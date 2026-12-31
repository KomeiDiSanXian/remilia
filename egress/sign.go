package egress

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// HTTP 签名与投递头。接收方必须校验 timestamp 在重放窗口内再校验签名。
const (
	// HeaderTimestamp 是发送时刻的 Unix 秒。
	HeaderTimestamp = "X-Remilia-Timestamp"
	// HeaderSignature 是 `sha256=HMAC-SHA256(secret, timestamp+"."+body)` 的十六进制值。
	HeaderSignature = "X-Remilia-Signature"
	// HeaderEvent 是 `<type>.<kind>`，例如 event.group_message、effect.send。
	HeaderEvent = "X-Remilia-Event"
	// HeaderDelivery 是 Envelope.ID，便于接收方幂等/排障。
	HeaderDelivery = "X-Remilia-Delivery"
	// HeaderSchema 是 Envelope.Schema，便于接收方快速拒绝未知版本。
	HeaderSchema = "X-Remilia-Schema"
)

// DefaultReplayWindow 是接收方默认的 timestamp 允许偏差（前后各 5 分钟）。
const DefaultReplayWindow = 5 * time.Minute

var (
	// ErrSignature 表示签名缺失、格式错误或不匹配。
	ErrSignature = errors.New("egress: invalid signature")
	// ErrTimestamp 表示 timestamp 缺失、非法或超出重放窗口。
	ErrTimestamp = errors.New("egress: timestamp outside replay window")
)

// Sign 计算 wire 签名：sha256=HMAC-SHA256(secret, timestamp+"."+body)。
func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// CheckTimestamp 校验 timestamp 为 Unix 秒且落在重放窗口内。
//
// 供入站处理器在读取请求体之前先行拒绝缺失/畸形/过期时间戳；window<=0 时
// 使用 DefaultReplayWindow。
func CheckTimestamp(timestamp string, now time.Time, window time.Duration) error {
	if window <= 0 {
		window = DefaultReplayWindow
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTimestamp, err)
	}
	at := time.Unix(seconds, 0)
	if now.Sub(at) > window || at.Sub(now) > window {
		return fmt.Errorf("%w: skew exceeds %s", ErrTimestamp, window)
	}
	return nil
}

// ValidateSignatureHeader 校验签名头语法：sha256=<64 位十六进制>。
//
// 仅做格式预检，必须在读取请求体之前调用；真正签名比较仍由 VerifySignature
// 在读取 body 后执行。
func ValidateSignatureHeader(signature string) error {
	got := strings.TrimSpace(signature)
	const prefix = "sha256="
	if !strings.HasPrefix(got, prefix) {
		return ErrSignature
	}
	decoded, err := hex.DecodeString(got[len(prefix):])
	if err != nil || len(decoded) != sha256.Size {
		return ErrSignature
	}
	return nil
}

// VerifySignature 校验接收到的 timestamp 与签名。
//
// secrets 按顺序尝试，全部非空 secret 都接受：secret 轮换期间接收方应同时
// 传入新 secret 与 secret_previous。window<=0 时使用 DefaultReplayWindow；
// timestamp 只接受 Unix 秒。
func VerifySignature(signature, timestamp string, body []byte, now time.Time, window time.Duration, secrets ...string) error {
	if err := CheckTimestamp(timestamp, now, window); err != nil {
		return err
	}
	if err := ValidateSignatureHeader(signature); err != nil {
		return err
	}
	got := strings.TrimSpace(signature)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if hmac.Equal([]byte(got), []byte(Sign(secret, timestamp, body))) {
			return nil
		}
	}
	return ErrSignature
}
