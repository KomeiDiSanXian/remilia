package egress

import (
	"errors"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	body := []byte(`{"schema":1,"id":"e1"}`)
	now := time.Unix(1_700_000_000, 0).UTC()
	timestamp := "1700000000"
	signature := Sign("secret", timestamp, body)
	if err := VerifySignature(signature, timestamp, body, now, time.Minute, "secret"); err != nil {
		t.Fatalf("VerifySignature: %v", err)
	}
	if err := VerifySignature(signature, timestamp, body, now, time.Minute, "wrong"); !errors.Is(err, ErrSignature) {
		t.Fatalf("wrong secret error = %v, want ErrSignature", err)
	}
	tampered := []byte(`{"schema":1,"id":"e2"}`)
	if err := VerifySignature(signature, timestamp, tampered, now, time.Minute, "secret"); !errors.Is(err, ErrSignature) {
		t.Fatalf("tampered body error = %v, want ErrSignature", err)
	}
	if err := VerifySignature("deadbeef", timestamp, body, now, time.Minute, "secret"); !errors.Is(err, ErrSignature) {
		t.Fatalf("malformed signature error = %v, want ErrSignature", err)
	}
}

func TestVerifySignatureReplayWindow(t *testing.T) {
	body := []byte(`{"schema":1,"id":"e1"}`)
	now := time.Unix(1_700_000_000, 0).UTC()
	cases := []struct {
		name      string
		timestamp string
		window    time.Duration
		wantErr   bool
	}{
		{"now", "1700000000", time.Minute, false},
		{"within-past", "1699999950", time.Minute, false},
		{"within-future", "1700000050", time.Minute, false},
		{"too-old", "1699999800", time.Minute, true},
		{"too-future", "1700000200", time.Minute, true},
		{"malformed", "not-a-number", time.Minute, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signature := Sign("secret", tc.timestamp, body)
			err := VerifySignature(signature, tc.timestamp, body, now, tc.window, "secret")
			if tc.wantErr {
				if !errors.Is(err, ErrTimestamp) {
					t.Fatalf("error = %v, want ErrTimestamp", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifySignature: %v", err)
			}
		})
	}
}

// TestVerifySignatureSecretRotation 覆盖轮换窗口：旧 secret 签名在接收方
// 同时配置新+旧密钥时仍然通过，新 secret 签名也通过。
func TestVerifySignatureSecretRotation(t *testing.T) {
	body := []byte(`{"schema":1,"id":"e1"}`)
	now := time.Unix(1_700_000_000, 0).UTC()
	timestamp := "1700000000"
	current, previous := "new-secret", "old-secret"

	for _, secret := range []string{current, previous} {
		signature := Sign(secret, timestamp, body)
		if err := VerifySignature(signature, timestamp, body, now, time.Minute, current, previous); err != nil {
			t.Fatalf("rotation must accept %q: %v", secret, err)
		}
	}
	signature := Sign("retired-secret", timestamp, body)
	if err := VerifySignature(signature, timestamp, body, now, time.Minute, current, previous); !errors.Is(err, ErrSignature) {
		t.Fatalf("retired secret error = %v, want ErrSignature", err)
	}
}
