package envelope_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func testRing(t *testing.T, active string, keys map[string]string) *envelope.Keyring {
	t.Helper()
	var list []envelope.Key
	for id, raw := range keys {
		material, err := envelope.DecodeKey(raw)
		if err != nil {
			t.Fatalf("DecodeKey(%s): %v", id, err)
		}
		list = append(list, envelope.Key{ID: id, Material: material})
	}
	ring, err := envelope.NewKeyring(active, list...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func TestSealOpenRoundTripAndFormat(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	ring := testRing(t, "k1", map[string]string{"k1": key})
	vectors := [][]byte{
		{},
		[]byte("small-secret"),
		[]byte("unicode 密钥\nline\t "),
		bytes.Repeat([]byte("large"), 1024),
	}
	for _, plain := range vectors {
		blob, err := ring.Seal("acct/a", plain)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if !envelope.IsSealed(blob) {
			t.Fatal("sealed blob missing magic")
		}
		if len(plain) > 0 && bytes.Contains(blob, plain) {
			t.Fatal("sealed blob contains plaintext")
		}
		id, err := envelope.HeaderKeyID(blob)
		if err != nil || id != "k1" {
			t.Fatalf("HeaderKeyID = (%q, %v), want k1", id, err)
		}
		got, err := ring.Open("acct/a", blob)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("roundtrip mismatch: got %q want %q", got, plain)
		}
	}
}

func TestOpenTypedErrorsWrongKeyCorruptUnknownScope(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 32))
	wrong := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, 32))
	ring := testRing(t, "k1", map[string]string{"k1": k1})
	blob, err := ring.Seal("acct/a", []byte("sensitive-payload"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := ring.Open("acct/b", blob); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("scope mismatch error = %v, want ErrScopeMismatch", err)
	}
	// 篡改头部 scope 企图跨账号读取：认证/派生密钥绑定必须拒绝。
	tampered := append([]byte(nil), blob...)
	idx := bytes.Index(tampered, []byte(`"scope":"acct/a"`))
	if idx < 0 {
		t.Fatal("scope not found in header")
	}
	copy(tampered[idx:], []byte(`"scope":"acct/b"`))
	if _, err := ring.Open("acct/b", tampered); err == nil {
		t.Fatal("tampered scope header was accepted")
	}
	// 同 key id 错误密钥材料。
	ringWrong := testRing(t, "k1", map[string]string{"k1": wrong})
	if _, err := ringWrong.Open("acct/a", blob); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key error = %v, want ErrWrongKey", err)
	}
	// 未知 key id。
	otherKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x44}, 32))
	ringUnknown := testRing(t, "k9", map[string]string{"k9": otherKey})
	if _, err := ringUnknown.Open("acct/a", blob); !errors.Is(err, envelope.ErrUnknownKey) {
		t.Fatalf("unknown key error = %v, want ErrUnknownKey", err)
	}
	// 翻转密文位。
	corrupt := append([]byte(nil), blob...)
	corrupt[len(corrupt)-1] ^= 0x01
	if _, err := ring.Open("acct/a", corrupt); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt ciphertext error = %v, want ErrCorrupt", err)
	}
	// 截断/非信封数据。
	for _, bad := range [][]byte{nil, []byte("plain"), blob[:len(blob)-8], append([]byte(nil), blob[:len("REMILIA-SEAL-V1\n")+2]...)} {
		if _, err := ring.Open("acct/a", bad); !errors.Is(err, envelope.ErrCorrupt) {
			t.Fatalf("bad blob %d bytes error = %v, want ErrCorrupt", len(bad), err)
		}
	}
}

func TestKeyRotationOverlapPreservesOldCiphertext(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x51}, 32))
	k2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x52}, 32))
	oldRing := testRing(t, "k1", map[string]string{"k1": k1})
	oldBlob, err := oldRing.Seal("acct/a", []byte("old-record"))
	if err != nil {
		t.Fatalf("Seal old: %v", err)
	}
	rotated := testRing(t, "k2", map[string]string{"k1": k1, "k2": k2})
	got, err := rotated.Open("acct/a", oldBlob)
	if err != nil || string(got) != "old-record" {
		t.Fatalf("open old under rotated ring = (%q, %v)", got, err)
	}
	newBlob, err := rotated.Seal("acct/a", []byte("new-record"))
	if err != nil {
		t.Fatalf("Seal new: %v", err)
	}
	id, err := envelope.HeaderKeyID(newBlob)
	if err != nil || id != "k2" {
		t.Fatalf("new blob key id = (%q, %v), want k2", id, err)
	}
	onlyNew := testRing(t, "k2", map[string]string{"k2": k2})
	if _, err := onlyNew.Open("acct/a", oldBlob); !errors.Is(err, envelope.ErrUnknownKey) {
		t.Fatalf("old key removed error = %v, want ErrUnknownKey", err)
	}
}

func TestDecodeKeyAndKeyringValidation(t *testing.T) {
	raw := bytes.Repeat([]byte{0x7a}, 32)
	for _, encoded := range []string{
		base64.StdEncoding.EncodeToString(raw),
		base64.RawStdEncoding.EncodeToString(raw),
		"base64:" + base64.StdEncoding.EncodeToString(raw),
		"hex:" + strings.Repeat("7a", 32),
		strings.Repeat("7a", 32),
	} {
		if got, err := envelope.DecodeKey(encoded); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("DecodeKey(%q...) = (%d bytes, %v)", encoded[:min(len(encoded), 12)], len(got), err)
		}
	}
	rawText := strings.Repeat("!", 32)
	if got, err := envelope.DecodeKey(rawText); err != nil || string(got) != rawText {
		t.Fatalf("DecodeKey raw 32-byte text = (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "short", "hex:zz", "base64:!!!", strings.Repeat("ab", 10)} {
		if _, err := envelope.DecodeKey(bad); !errors.Is(err, envelope.ErrInvalidKey) || strings.Contains(err.Error(), bad) && bad != "" {
			t.Fatalf("DecodeKey(%q) = %v, want ErrInvalidKey without key text", bad, err)
		}
	}
	key := envelope.Key{ID: "k1", Material: raw}
	if _, err := envelope.NewKeyring("", key); !errors.Is(err, envelope.ErrInvalidKey) {
		t.Fatalf("empty active error = %v", err)
	}
	if _, err := envelope.NewKeyring("missing", key); !errors.Is(err, envelope.ErrInvalidKey) {
		t.Fatalf("unknown active error = %v", err)
	}
	if _, err := envelope.NewKeyring("k1", key, key); !errors.Is(err, envelope.ErrInvalidKey) {
		t.Fatalf("duplicate key error = %v", err)
	}
	if _, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: []byte("short")}); !errors.Is(err, envelope.ErrInvalidKey) {
		t.Fatalf("short key error = %v", err)
	}
}

// TestDecodeKeyUnambiguousEncodingsAndBackwardCompatibility604 覆盖 #604：
// 32 位 hex 不再被误读为 24 字节 base64；raw: 前缀可无歧义表示字面原文；
// 既有前缀/64 位 hex/24 字节 base64 与 32 字节原文格式保持可用，错误不含密钥。
func TestDecodeKeyUnambiguousEncodingsAndBackwardCompatibility604(t *testing.T) {
	hex16 := strings.Repeat("7a", 16) // 32 chars: 16-byte hex vs 24-byte base64
	hex24 := strings.Repeat("7b", 24) // 48 chars
	hex32 := strings.Repeat("7c", 32) // 64 chars
	wantHex16 := bytes.Repeat([]byte{0x7a}, 16)
	wantHex24 := bytes.Repeat([]byte{0x7b}, 24)
	wantHex32 := bytes.Repeat([]byte{0x7c}, 32)
	b64Raw24 := bytes.Repeat([]byte{0x11}, 24)
	b64Raw16 := bytes.Repeat([]byte{0x12}, 16)
	b64URL32 := bytes.Repeat([]byte{0xfb}, 32)
	rawAlphabet32 := strings.Repeat("G", 32)

	cases := []struct {
		name    string
		encoded string
		want    []byte
	}{
		{name: "32-char hex decodes as 16-byte hex", encoded: hex16, want: wantHex16},
		{name: "32-char uppercase hex decodes as 16-byte hex", encoded: strings.ToUpper(hex16), want: wantHex16},
		{name: "base64 prefix keeps 24-byte interpretation of 32-char hex text", encoded: "base64:" + hex16, want: mustDecodeBase64(t, hex16)},
		{name: "48-char unprefixed hex decodes as 24 bytes", encoded: hex24, want: wantHex24},
		{name: "64-char unprefixed hex decodes as 32 bytes", encoded: hex32, want: wantHex32},
		{name: "uppercase hex prefix with whitespace", encoded: "  HEX:" + strings.ToUpper(hex32) + "\n", want: wantHex32},
		{name: "unprefixed 24-byte standard base64 (32 chars)", encoded: base64.StdEncoding.EncodeToString(b64Raw24), want: b64Raw24},
		{name: "prefixed 24-byte base64 (32 chars)", encoded: "base64:" + base64.StdEncoding.EncodeToString(b64Raw24), want: b64Raw24},
		{name: "unprefixed 16-byte base64 (24 chars with padding)", encoded: base64.StdEncoding.EncodeToString(b64Raw16), want: b64Raw16},
		{name: "unprefixed URL raw base64 32 bytes", encoded: base64.RawURLEncoding.EncodeToString(b64URL32), want: b64URL32},
		{name: "unprefixed 32 base64-alphabet chars follow documented base64 precedence", encoded: rawAlphabet32, want: mustDecodeBase64(t, rawAlphabet32)},
		{name: "raw prefix yields literal 32 base64-alphabet bytes", encoded: "raw:" + rawAlphabet32, want: []byte(rawAlphabet32)},
		{name: "raw prefix yields literal 24 bytes", encoded: "raw:" + strings.Repeat("G", 24), want: []byte(strings.Repeat("G", 24))},
		{name: "unprefixed 24 base64-alphabet chars fall back to raw", encoded: strings.Repeat("G", 24), want: []byte(strings.Repeat("G", 24))},
		{name: "unprefixed 32 raw non-base64 bytes", encoded: strings.Repeat("!", 32), want: []byte(strings.Repeat("!", 32))},
		{name: "unprefixed 24 raw non-base64 bytes", encoded: strings.Repeat("!", 24), want: []byte(strings.Repeat("!", 24))},
		{name: "unprefixed 16 raw non-base64 bytes", encoded: strings.Repeat("!", 16), want: []byte(strings.Repeat("!", 16))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, err := envelope.DecodeKey(tc.encoded)
			if err != nil {
				t.Fatalf("DecodeKey error = %v", err)
			}
			second, err := envelope.DecodeKey(tc.encoded)
			if err != nil {
				t.Fatalf("DecodeKey repeated error = %v", err)
			}
			if !bytes.Equal(first, tc.want) || !bytes.Equal(second, tc.want) {
				t.Fatalf("DecodeKey = %x / %x (len %d/%d), want %x (len %d)",
					first, second, len(first), len(second), tc.want, len(tc.want))
			}
			ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: first})
			if err != nil {
				t.Fatalf("NewKeyring: %v", err)
			}
			blob, err := ring.Seal("acct/604", []byte("migration-key-check"))
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			got, err := ring.Open("acct/604", blob)
			if err != nil || string(got) != "migration-key-check" {
				t.Fatalf("Open = (%q, %v), want roundtrip", got, err)
			}
		})
	}

	bad := []string{
		"",
		"   ",
		"short",
		"hex:zz",
		"hex:" + strings.Repeat("aa", 15),
		"base64:!!!",
		"base64:" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x01}, 15)),
		"raw:",
		"raw:" + strings.Repeat("x", 15),
		"raw:" + strings.Repeat("x", 33),
		"not-a-key-SENTINEL",
		strings.Repeat("!", 17),
		strings.Repeat("z", 15),
	}
	for _, input := range bad {
		got, err := envelope.DecodeKey(input)
		if got != nil || !errors.Is(err, envelope.ErrInvalidKey) {
			t.Fatalf("DecodeKey(%d chars) = (%x, %v), want (nil, ErrInvalidKey)", len(input), got, err)
		}
		if len(strings.TrimSpace(input)) >= 8 && strings.Contains(err.Error(), strings.TrimSpace(input)) {
			t.Fatalf("DecodeKey error leaked key material: %v", err)
		}
	}
}

func mustDecodeBase64(t *testing.T, s string) []byte {
	t.Helper()
	got, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 decode fixture: %v", err)
	}
	return got
}
