package media

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// TestNormalizeHashEdgeCases 覆盖大小写/前缀/空白归一化与非法 hash 拒绝。
func TestNormalizeHashEdgeCases(t *testing.T) {
	lower := strings.Repeat("ab", 32)
	upper := strings.ToUpper(lower)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain lower", lower, lower},
		{"plain upper", upper, lower},
		{"prefixed upper", "SHA256:" + upper, lower},
		{"whitespace trimmed", "  sha256:" + lower + "  ", lower},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeHash(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeHash(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
		})
	}

	invalid := []string{
		"",
		"abc",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("g", 64),
		"sha256:" + strings.Repeat("a", 63),
		"sha1:" + strings.Repeat("a", 64),
		"sha256:",
	}
	for _, in := range invalid {
		if got, err := NormalizeHash(in); !errors.Is(err, ErrInvalidHash) || got != "" {
			t.Fatalf("NormalizeHash(%q) = %q, %v; want ErrInvalidHash", in, got, err)
		}
	}

	original := Ref{Hash: "SHA256:" + upper}
	normalized, err := normalizeRef(original)
	if err != nil || normalized.Hash != lower {
		t.Fatalf("normalizeRef = %+v, %v", normalized, err)
	}
	if original.Hash != "SHA256:"+upper {
		t.Fatalf("normalizeRef mutated input ref: %+v", original)
	}
}

// TestDecodeKeyMalformedInputsDoNotLeakKey 覆盖非法 base64/hex、错误长度与边界
// 长度密钥；错误文本不得回显配置中的密钥内容。
func TestDecodeKeyMalformedInputsDoNotLeakKey(t *testing.T) {
	if got, err := DecodeKey("   "); err != nil || got != nil {
		t.Fatalf("whitespace key = %v, %v; want nil, nil", got, err)
	}
	for _, n := range []int{16, 24, 32} {
		// 使用 '!' 避免被误认为 base64/hex 文本，从而覆盖“原始字符串密钥”分支。
		raw := []byte(strings.Repeat("!", n))
		got, err := DecodeKey(string(raw))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("raw key len %d = %x, %v", n, got, err)
		}
		encoded := bytes.Repeat([]byte{'k'}, n)
		gotHex, err := DecodeKey("hex:" + strings.ToUpper(hex.EncodeToString(encoded)))
		if err != nil || !bytes.Equal(gotHex, encoded) {
			t.Fatalf("uppercase hex key len %d = %x, %v", n, gotHex, err)
		}
		gotB64, err := DecodeKey("base64:" + base64.StdEncoding.EncodeToString(encoded))
		if err != nil || !bytes.Equal(gotB64, encoded) {
			t.Fatalf("base64 key len %d = %x, %v", n, gotB64, err)
		}
	}

	badInputs := []string{
		"short",
		strings.Repeat("s", 15),
		strings.Repeat("s", 33),
		"hex:zz",
		"hex:" + hex.EncodeToString(bytes.Repeat([]byte{'h'}, 15)),
		"base64:%%%not-base64",
		"base64:" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'b'}, 15)),
		strings.Repeat("!", 40),
	}
	for _, in := range badInputs {
		got, err := DecodeKey(in)
		if err == nil || got != nil {
			t.Fatalf("DecodeKey(%q) = %x, %v; want error", in, got, err)
		}
		if strings.Contains(err.Error(), in) {
			t.Fatalf("DecodeKey error leaked key material: %v", err)
		}
	}
}
