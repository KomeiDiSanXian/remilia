package backup_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func reencryptRing(t *testing.T, active string, keys map[string]byte) *envelope.Keyring {
	t.Helper()
	var list []envelope.Key
	for id, fill := range keys {
		list = append(list, envelope.Key{ID: id, Material: bytes.Repeat([]byte{fill}, 32)})
	}
	ring, err := envelope.NewKeyring(active, list...)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestReencryptArchiveDryRunVerifyIdempotentAndErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "backup.rbk")
	oldRing := reencryptRing(t, "k1", map[string]byte{"k1": 0x71})
	newRing := reencryptRing(t, "k2", map[string]byte{"k1": 0x71, "k2": 0x72})
	account := "default/onebot/10001"
	records := []backup.StateRecord{
		{Namespace: account + "/fsm", Key: "a", Value: []byte(`{"schema_version":1,"value":"old-encrypted"}`)},
		{Namespace: account + "/cache", Key: "b", Value: []byte("plaintext"), ExpiresAt: ptrTime(time.Now().Add(time.Hour))},
	}
	entries := []backup.ArchiveEntry{
		{
			Component: backup.Component{
				ID: account + "/fsm", Name: "fsm", Kind: backup.KindState, Account: account,
				Format: backup.StatePayloadFormat, Records: 1, Encryption: backup.EncryptionMetadata(backup.AccountScope(account), oldRing),
			},
			Encode: func(w io.Writer) error {
				return backup.EncodeStateRecords(ctx, w, backup.AccountScope(account), oldRing, records[:1])
			},
		},
		{
			Component: backup.Component{
				ID: account + "/cache", Name: "cache", Kind: backup.KindRebuildable, Account: account,
				Format: backup.StatePayloadFormat, Records: 1,
			},
			Encode: func(w io.Writer) error {
				return backup.EncodeStateRecords(ctx, w, backup.AccountScope(account), nil, records[1:])
			},
		},
	}
	manifest := backup.Manifest{
		Format: backup.Format, SchemaVersion: backup.SchemaVersion, CreatedAt: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Source:   backup.SourceInfo{Backend: "file", StateFormat: "state/v1", Accounts: []string{account}},
		Accounts: []string{account},
	}
	if err := backup.WriteFileAtomic(path, manifest, entries); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	original, _ := os.ReadFile(path)
	dry, err := backup.ReencryptFile(ctx, path, newRing, backup.ReencryptOptions{DryRun: true, AllowLegacy: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Scanned != 2 || dry.Migrated != 0 || dry.LegacyPlaintext != 1 || dry.WouldMigrate != 2 || dry.AlreadyActive != 0 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	afterDry, _ := os.ReadFile(path)
	if !bytes.Equal(original, afterDry) {
		t.Fatal("dry-run modified archive")
	}
	report, err := backup.ReencryptFile(ctx, path, newRing, backup.ReencryptOptions{AllowLegacy: true})
	if err != nil {
		t.Fatalf("reencrypt: %v", err)
	}
	if report.Scanned != 2 || report.Migrated != 2 || report.Verified != 2 || report.WouldMigrate != 0 {
		t.Fatalf("reencrypt report = %+v", report)
	}
	archive, err := backup.DecodeFile(path, backup.VerifyOptions{Keyring: newRing.ActiveOnly(), RejectPlaintext: true})
	if err != nil {
		t.Fatalf("decode active-only: %v", err)
	}
	if len(archive.Components) != 2 {
		t.Fatalf("components = %d", len(archive.Components))
	}
	for _, dc := range archive.Components {
		if dc.Component.Encryption == nil || len(dc.Component.Encryption.KeyIDs) != 1 || dc.Component.Encryption.KeyIDs[0] != "k2" {
			t.Fatalf("component encryption metadata = %+v, want k2", dc.Component.Encryption)
		}
	}
	migratedBytes, _ := os.ReadFile(path)
	again, err := backup.ReencryptFile(ctx, path, newRing, backup.ReencryptOptions{AllowLegacy: true})
	if err != nil || again.Migrated != 0 || again.AlreadyActive != 2 || again.Verified != 2 {
		t.Fatalf("idempotent rerun = (%+v, %v)", again, err)
	}
	afterAgain, _ := os.ReadFile(path)
	if !bytes.Equal(migratedBytes, afterAgain) {
		t.Fatal("idempotent rerun changed archive bytes")
	}
	wrongRing := reencryptRing(t, "k2", map[string]byte{"k1": 0x71, "k2": 0x99})
	if _, err := backup.ReencryptFile(ctx, path, wrongRing, backup.ReencryptOptions{DryRun: true}); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key error = %v, want ErrWrongKey", err)
	}
	corruptPath := filepath.Join(dir, "corrupt.rbk")
	corrupt := append([]byte(nil), migratedBytes...)
	if len(corrupt) > len(backup.ArchiveMagic)+64 {
		corrupt[len(corrupt)-20] ^= 0x01
	}
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.ReencryptFile(ctx, corruptPath, newRing, backup.ReencryptOptions{AllowLegacy: true}); !errors.Is(err, backup.ErrChecksumMismatch) && !errors.Is(err, backup.ErrCorrupt) {
		t.Fatalf("corrupt archive error = %v", err)
	}
	afterCorrupt, _ := os.ReadFile(corruptPath)
	if !bytes.Equal(corrupt, afterCorrupt) {
		t.Fatal("failed reencrypt modified corrupt archive")
	}
}

func ptrTime(t time.Time) *time.Time {
	u := t.UTC()
	return &u
}
