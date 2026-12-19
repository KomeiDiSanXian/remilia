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
