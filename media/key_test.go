package media

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

// TestDecodeKeyFormats 覆盖 media.encrypt_key 支持的 base64/hex/原文格式。
func TestDecodeKeyFormats(t *testing.T) {
	raw := bytes.Repeat([]byte("k"), 32)
	rawKey := []byte("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
	cases := []struct {
		name  string
		value string
		want  []byte
	}{
		{"base64", base64.StdEncoding.EncodeToString(raw), raw},
		{"base64-prefix", "base64:" + base64.RawStdEncoding.EncodeToString(raw), raw},
		{"hex", hex.EncodeToString(raw), raw},
		{"hex-prefix", "hex:" + hex.EncodeToString(raw), raw},
		{"raw", string(rawKey), rawKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeKey(tc.value)
			if err != nil {
				t.Fatalf("DecodeKey: %v", err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("key = %x, want %x", got, tc.want)
			}
		})
	}
	if got, err := DecodeKey(""); err != nil || got != nil {
		t.Fatalf("empty key = %v, %v", got, err)
	}
	if _, err := DecodeKey("short"); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := DecodeKey("hex:zz"); err == nil {
		t.Fatal("bad hex key accepted")
	}
}
