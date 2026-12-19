package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/media"
)

func mediaEncryptionTestKey(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestMediaEncryptionConfigValidationAndRedaction583(t *testing.T) {
	oldKey := mediaEncryptionTestKey(1)
	newKey := mediaEncryptionTestKey(40)

	cfg, err := parseMediaConfig(t, `media:
  dir: data/media
  encrypt_key: `+oldKey+`
  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`)
	if err != nil {
		t.Fatalf("valid keyring config: %v", err)
	}
	active, ids, configured := cfg.MediaKeySummary()
	if !configured || active != "k2" || len(ids) != 1 || ids[0] != "k2" {
		t.Fatalf("MediaKeySummary = active %q ids %v configured %v", active, ids, configured)
	}
	ring, err := cfg.MediaKeyring()
	if err != nil || ring == nil || ring.ActiveKeyID() != "k2" || !ring.HasKey("k2") || ring.HasKey(media.LegacyKeyID) {
		t.Fatalf("MediaKeyring = %+v, %v", ring, err)
	}
	legacy, err := cfg.MediaKey()
	if err != nil || len(legacy) != 32 {
		t.Fatalf("MediaKey legacy = %d bytes, %v", len(legacy), err)
	}
	// 密钥值进入脱敏集合，配置校验错误不泄漏。
	for _, secret := range []string{oldKey, newKey} {
		if !mediaSecretPresent(cfg.SecretValues(), secret) {
			t.Fatalf("SecretValues missing media key material")
		}
	}

	badCases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing key id",
			yaml: "media:\n  dir: data/media\n  encryption:\n    active_key_id: k1\n    keys:\n      - id: \"\"\n        key: " + newKey + "\n",
			want: "id is required",
		},
		{
			name: "duplicate key id",
			yaml: "media:\n  dir: data/media\n  encryption:\n    active_key_id: k1\n    keys:\n      - id: k1\n        key: " + newKey + "\n      - id: k1\n        key: " + oldKey + "\n",
			want: "duplicate key id",
		},
		{
			name: "invalid key id",
			yaml: "media:\n  dir: data/media\n  encryption:\n    active_key_id: \"bad id\"\n    keys:\n      - id: \"bad id\"\n        key: " + newKey + "\n",
			want: "whitespace or control",
		},
		{
			name: "missing active key id with multiple keys",
			yaml: "media:\n  dir: data/media\n  encryption:\n    keys:\n      - id: k1\n        key: " + newKey + "\n      - id: k2\n        key: " + oldKey + "\n",
			want: "active_key_id is required",
		},
		{
			name: "active key not in keys",
			yaml: "media:\n  dir: data/media\n  encryption:\n    active_key_id: missing\n    keys:\n      - id: k1\n        key: " + newKey + "\n",
			want: "not present",
		},
		{
			name: "invalid key material",
			yaml: "media:\n  dir: data/media\n  encryption:\n    active_key_id: k1\n    keys:\n      - id: k1\n        key: short-secret-material\n",
			want: "media.encryption.keys[0]",
		},
		{
			name: "legacy key duplicate id",
			yaml: "media:\n  dir: data/media\n  encrypt_key: " + oldKey + "\n  encryption:\n    active_key_id: legacy\n    keys:\n      - id: legacy\n        key: " + newKey + "\n",
			want: "duplicate key id",
		},
		{
			name: "encryption without media dir",
			yaml: "media:\n  encryption:\n    active_key_id: k1\n    keys:\n      - id: k1\n        key: " + newKey + "\n",
			want: "media.dir is required",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseMediaConfig(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig = %v, want substring %q", err, tc.want)
			}
			for _, secret := range []string{newKey, oldKey, "short-secret-material"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("validation error leaked key material: %v", err)
				}
			}
		})
	}

	// 离线外部 secret 引用保留 pending，不误报为解码失败。
	offline, err := ParseConfigWithOptions([]byte(`version: 1
media:
  dir: data/media
  encryption:
    active_key_id: k1
    keys:
      - id: k1
        key: secret:vault/path/key
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {listen: "127.0.0.1:0"}
`), ParseOptions{Offline: true})
	if err != nil {
		t.Fatalf("offline media key ref parse: %v", err)
	}
	if !offline.MediaEncryptionConfigured() {
		t.Fatal("offline media encryption not reported configured")
	}
	if _, err := offline.MediaKeyring(); err == nil || !strings.Contains(err.Error(), "unresolved secret reference") {
		t.Fatalf("offline MediaKeyring = %v, want unresolved ref", err)
	}
}

func TestBuildMediaKeyringRotationLegacyAndAtRest583(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldKey := mediaEncryptionTestKey(3)
	newKey := mediaEncryptionTestKey(80)

	legacyCfg, err := parseMediaConfig(t, "media:\n  dir: "+dir+"\n  encrypt_key: "+oldKey+"\n")
	if err != nil {
		t.Fatalf("Parse legacy: %v", err)
	}
	legacyCache, err := BuildMedia(legacyCfg)
	if err != nil {
		t.Fatalf("BuildMedia legacy: %v", err)
	}
	oldData := []byte("legacy cached media 583")
	oldRef, err := legacyCache.Store.Put(ctx, oldData, media.Meta{MIME: "image/png", Name: "old.png"})
	if err != nil {
		t.Fatalf("legacy Put: %v", err)
	}
	_ = legacyCache.Close()

	rotatedCfg, err := parseMediaConfig(t, `media:
  dir: `+dir+`
  encrypt_key: `+oldKey+`
  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`)
	if err != nil {
		t.Fatalf("Parse rotated: %v", err)
	}
	rotated, err := BuildMedia(rotatedCfg)
	if err != nil {
		t.Fatalf("BuildMedia rotated: %v", err)
	}
	if got, err := rotated.Store.Get(ctx, oldRef); err != nil || !bytes.Equal(got, oldData) {
		t.Fatalf("rotated Get legacy = %q, %v", got, err)
	}
	newData := []byte("new active-key cached media 583")
	newRef, err := rotated.Store.Put(ctx, newData, media.Meta{MIME: "text/plain", Name: "new.txt"})
	if err != nil {
		t.Fatalf("rotated Put: %v", err)
	}
	rawNew, err := readMediaRawForTest(dir, newRef.Hash)
	if err != nil {
		t.Fatalf("read raw new: %v", err)
	}
	if !bytes.Contains(rawNew[:min(64, len(rawNew))], []byte("k2")) || bytes.Contains(rawNew, newData) {
		t.Fatalf("new object not encrypted with k2 header")
	}
	report, err := rotated.KeyReport(ctx)
	if err != nil || report.ActiveKeyID != "k2" || report.OldKeyObjects != 1 || report.LegacyFormat != 1 {
		t.Fatalf("KeyReport = %+v, %v", report, err)
	}
	if err := rotated.Close(); err != nil {
		t.Fatalf("Close rotated: %v", err)
	}

	// 移除旧 key 后旧对象不可读，active-only 下 rekey 失败且不破坏数据。
	activeOnlyCfg, err := parseMediaConfig(t, `media:
  dir: `+dir+`
  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`)
	if err != nil {
		t.Fatalf("Parse active-only: %v", err)
	}
	activeOnly, err := BuildMedia(activeOnlyCfg)
	if err != nil {
		t.Fatalf("BuildMedia active-only: %v", err)
	}
	if _, err := activeOnly.Store.Get(ctx, oldRef); !errors.Is(err, media.ErrUnknownKey) {
		t.Fatalf("active-only legacy Get = %v, want ErrUnknownKey", err)
	}
	if _, err := activeOnly.Rekey(ctx, media.RekeyOptions{}); !errors.Is(err, media.ErrUnknownKey) {
		t.Fatalf("active-only Rekey = %v, want ErrUnknownKey", err)
	}
	if got, err := activeOnly.Store.Get(ctx, newRef); err != nil || !bytes.Equal(got, newData) {
		t.Fatalf("active-only new Get = %q, %v", got, err)
	}
	_ = activeOnly.Close()
}

func readMediaRawForTest(dir, hash string) ([]byte, error) {
	return os.ReadFile(dir + "/" + hash[:2] + "/" + hash[2:4] + "/" + hash)
}

func mediaSecretPresent(values []string, want string) bool {
	return slices.Contains(values, want)
}
