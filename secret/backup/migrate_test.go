package backup_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func TestMigrateFileRecordsDryRunVerifyAndTypedErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "records.jsonl")
	oldRing := makeRing(t, "k1", map[string]byte{"k1": 0x61})
	newRing := makeRing(t, "k2", map[string]byte{"k1": 0x61, "k2": 0x62})
	records := []backup.Record{{Namespace: "default/onebot/10001/ns", Key: "k1", Value: []byte("value-1")}}
	var oldBuf bytes.Buffer
	if err := backup.Encode(&oldBuf, "backup:default/onebot/10001", oldRing, records); err != nil {
		t.Fatal(err)
	}
	var legacyBuf bytes.Buffer
	if err := backup.Encode(&legacyBuf, "backup:default/onebot/10001", nil, []backup.Record{{Namespace: "default/onebot/10001/ns", Key: "legacy", Value: []byte("legacy")}}); err != nil {
		t.Fatal(err)
	}
	var activeBuf bytes.Buffer
	if err := backup.Encode(&activeBuf, "backup:default/onebot/10001", newRing, []backup.Record{{Namespace: "default/onebot/10001/ns", Key: "active", Value: []byte("active")}}); err != nil {
		t.Fatal(err)
	}
	mixed := append(append(append([]byte(nil), oldBuf.Bytes()...), legacyBuf.Bytes()...), activeBuf.Bytes()...)
	if err := os.WriteFile(path, mixed, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	dry, err := backup.MigrateFile(ctx, path, newRing, "", backup.MigrateOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Scanned != 3 || dry.Migrated != 0 || dry.AlreadyActive != 1 || dry.LegacyPlaintext != 1 || dry.WouldMigrate != 2 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	afterDry, _ := os.ReadFile(path)
	if !bytes.Equal(mixed, afterDry) {
		t.Fatal("dry-run modified backup file")
	}
	report, err := backup.MigrateFile(ctx, path, newRing, "", backup.MigrateOptions{})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.Scanned != 3 || report.Migrated != 2 || report.AlreadyActive != 1 || report.Verified != 3 {
		t.Fatalf("migrate report = %+v", report)
	}
	if verified, err := backup.VerifyMigratedFile(ctx, path, newRing); err != nil || verified != 3 {
		t.Fatalf("verify active-only = (%d, %v)", verified, err)
	}
	migratedBytes, _ := os.ReadFile(path)
	decoded, err := backup.Decode(bytes.NewReader(migratedBytes), "backup:default/onebot/10001", newRing.ActiveOnly(), false)
	if err != nil || len(decoded) != 3 {
		t.Fatalf("decode active-only = (%d, %v)", len(decoded), err)
	}
	again, err := backup.MigrateFile(ctx, path, newRing, "", backup.MigrateOptions{})
	if err != nil || again.Migrated != 0 || again.AlreadyActive != 3 || again.Verified != 3 {
		t.Fatalf("idempotent rerun = (%+v, %v)", again, err)
	}
	afterAgain, _ := os.ReadFile(path)
	if !bytes.Equal(migratedBytes, afterAgain) {
		t.Fatal("idempotent rerun changed backup bytes")
	}
	wrong := makeRing(t, "k2", map[string]byte{"k2": 0x99})
	if _, err := backup.MigrateFile(ctx, path, wrong, "", backup.MigrateOptions{DryRun: true}); !errors.Is(err, envelope.ErrUnknownKey) && !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key error = %v", err)
	}
	corrupt := append([]byte(nil), migratedBytes...)
	idx := bytes.IndexByte(corrupt, '\n')
	if idx <= 0 {
		t.Fatal("missing newline")
	}
	corrupt[idx-1] ^= 0x01
	corruptPath := filepath.Join(dir, "corrupt.jsonl")
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.MigrateFile(ctx, corruptPath, newRing, "", backup.MigrateOptions{}); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt error = %v, want ErrCorrupt", err)
	}
	afterCorrupt, _ := os.ReadFile(corruptPath)
	if !bytes.Equal(corrupt, afterCorrupt) {
		t.Fatal("failed migration modified corrupt backup file")
	}
}
