package backup_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func makeRing(t *testing.T, active string, keys map[string]byte) *envelope.Keyring {
	t.Helper()
	var in []envelope.Key
	for id, fill := range keys {
		in = append(in, envelope.Key{ID: id, Material: bytes.Repeat([]byte{fill}, 32)})
	}
	out, err := envelope.NewKeyring(active, in...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return out
}

func TestBackupEncryptedRoundTripAndScopeErrors(t *testing.T) {
	const sentinel = "BACKUP-SENTINEL-429"
	records := []backup.Record{
		{Namespace: "ns", Key: "k1", Value: []byte(sentinel)},
		{Namespace: "ns", Key: "k2", Value: []byte("unicode-值")},
		{Namespace: "ns", Key: "empty", Value: []byte{}},
	}
	ring1 := makeRing(t, "k1", map[string]byte{"k1": 0x61})
	var buf bytes.Buffer
	if err := backup.Encode(&buf, "backup:t/p/a", ring1, records); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if bytes.Contains(buf.Bytes(), []byte(sentinel)) {
		t.Fatal("encrypted backup contains plaintext sentinel")
	}
	decoded, err := backup.Decode(bytes.NewReader(buf.Bytes()), "backup:t/p/a", ring1, false)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded) != len(records) {
		t.Fatalf("decoded %d records, want %d", len(decoded), len(records))
	}
	for i := range records {
		if decoded[i].Namespace != records[i].Namespace || decoded[i].Key != records[i].Key || !bytes.Equal(decoded[i].Value, records[i].Value) {
			t.Fatalf("record %d = %+v, want %+v", i, decoded[i], records[i])
		}
	}
	// 跨账号作用域恢复失败。
	if _, err := backup.Decode(bytes.NewReader(buf.Bytes()), "backup:t/p/b", ring1, true); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("wrong scope decode = %v, want ErrScopeMismatch", err)
	}
	// 同 key id 错误材料。
	wrong := makeRing(t, "k1", map[string]byte{"k1": 0x99})
	if _, err := backup.Decode(bytes.NewReader(buf.Bytes()), "backup:t/p/a", wrong, true); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key decode = %v, want ErrWrongKey", err)
	}
	// 截断/损坏密文。
	corrupt := append([]byte(nil), buf.Bytes()...)
	idx := bytes.IndexByte(corrupt, '\n')
	if idx <= 0 {
		t.Fatal("missing newline")
	}
	corrupt[idx-1] ^= 0x01
	if _, err := backup.Decode(bytes.NewReader(corrupt), "backup:t/p/a", ring1, true); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt decode = %v, want ErrCorrupt", err)
	}
	// 无 keyring 读取加密备份 -> ErrNoKey。
	if _, err := backup.Decode(bytes.NewReader(buf.Bytes()), "backup:t/p/a", nil, true); !errors.Is(err, envelope.ErrNoKey) {
		t.Fatalf("nil keyring decode = %v, want ErrNoKey", err)
	}
}

func TestBackupLegacyPlaintextAndKeyRotation(t *testing.T) {
	records := []backup.Record{{Namespace: "ns", Key: "legacy", Value: []byte("legacy-value")}}
	var legacy bytes.Buffer
	if err := backup.Encode(&legacy, "backup:t/p/a", nil, records); err != nil {
		t.Fatalf("Encode legacy: %v", err)
	}
	if !strings.Contains(legacy.String(), `"schema":0`) {
		t.Fatalf("legacy backup missing schema=0: %s", legacy.String())
	}
	ring := makeRing(t, "k2", map[string]byte{"k1": 0x71, "k2": 0x72})
	if _, err := backup.Decode(bytes.NewReader(legacy.Bytes()), "backup:t/p/a", ring, false); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("legacy decode with allowLegacy=false = %v, want ErrPlaintext", err)
	}
	got, err := backup.Decode(bytes.NewReader(legacy.Bytes()), "backup:t/p/a", ring, true)
	if err != nil || len(got) != 1 || string(got[0].Value) != "legacy-value" {
		t.Fatalf("legacy decode = (%+v, %v)", got, err)
	}
	// 旧 key 加密的记录在轮换后仍可读；新写入使用 active key。
	oldRing := makeRing(t, "k1", map[string]byte{"k1": 0x71})
	var oldBuf bytes.Buffer
	if err := backup.Encode(&oldBuf, "backup:t/p/a", oldRing, records); err != nil {
		t.Fatalf("Encode old: %v", err)
	}
	if got, err := backup.Decode(bytes.NewReader(oldBuf.Bytes()), "backup:t/p/a", ring, false); err != nil || len(got) != 1 {
		t.Fatalf("old-key decode under rotation = (%+v, %v)", got, err)
	}
}

func TestBackupSnapshotRestoreWithStateStore(t *testing.T) {
	ctx := context.Background()
	src := state.NewMemory()
	if err := src.Put(ctx, "ns", "k1", []byte("value-1")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := src.Put(ctx, "ns", "k2", []byte("value-2")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	records, err := backup.Snapshot(ctx, src, []string{"ns"})
	if err != nil || len(records) != 2 {
		t.Fatalf("Snapshot = (%d, %v)", len(records), err)
	}
	dst := state.NewMemory()
	if err := backup.Restore(ctx, dst, records); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for key, want := range map[string]string{"k1": "value-1", "k2": "value-2"} {
		got, err := dst.Get(ctx, "ns", key)
		if err != nil || string(got) != want {
			t.Fatalf("restored Get(%s) = (%q, %v)", key, got, err)
		}
	}
}
