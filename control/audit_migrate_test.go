package control

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func TestMigrateFileAuditLogDryRunCountsVerifyAndTypedErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	at := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	ring1 := auditTestRing(t, "k1", map[string]byte{"k1": 0x11})
	ring2 := auditTestRing(t, "k2", map[string]byte{"k1": 0x11, "k2": 0x22})
	log1, err := OpenEncryptedFileAuditLog(path, ring1, "audit")
	if err != nil {
		t.Fatal(err)
	}
	if err := log1.Append(AuditEvent{Action: "old-key", Result: AuditResultSuccess, At: at}); err != nil {
		t.Fatal(err)
	}
	legacyRaw, _ := jsonx.Marshal(AuditEvent{Action: "legacy", Result: AuditResultSuccess, At: at})
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(legacyRaw, '\n')); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	log2, err := OpenEncryptedFileAuditLog(path, ring2, "audit")
	if err != nil {
		t.Fatal(err)
	}
	if err := log2.Append(AuditEvent{Action: "active", Result: AuditResultSuccess, At: at}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	dry, err := MigrateFileAuditLogWithOptions(path, ring2, "audit", AuditMigrationOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Scanned != 3 || dry.Migrated != 0 || dry.AlreadyActive != 1 || dry.LegacyPlaintext != 1 || dry.WouldMigrate != 2 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	afterDry, _ := os.ReadFile(path)
	if !bytes.Equal(before, afterDry) {
		t.Fatal("dry-run modified audit file")
	}
	report, err := MigrateFileAuditLogWithOptions(path, ring2, "audit", AuditMigrationOptions{})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.Scanned != 3 || report.Migrated != 2 || report.AlreadyActive != 1 || report.LegacyPlaintext != 1 || report.Verified != 3 {
		t.Fatalf("migrate report = %+v", report)
	}
	if verified, err := VerifyMigratedFileAuditLog(path, ring2, "audit"); err != nil || verified != 3 {
		t.Fatalf("verify active-only = (%d, %v), want 3 nil", verified, err)
	}
	migratedBytes, _ := os.ReadFile(path)
	report, err = MigrateFileAuditLogWithOptions(path, ring2, "audit", AuditMigrationOptions{})
	if err != nil || report.Migrated != 0 || report.AlreadyActive != 3 || report.Verified != 3 {
		t.Fatalf("idempotent rerun = (%+v, %v)", report, err)
	}
	again, _ := os.ReadFile(path)
	if !bytes.Equal(migratedBytes, again) {
		t.Fatal("idempotent rerun changed audit bytes")
	}
	if _, err := MigrateFileAuditLogWithOptions(path, auditTestRing(t, "k2", map[string]byte{"k2": 0x99}), "audit", AuditMigrationOptions{DryRun: true}); !errors.Is(err, envelope.ErrUnknownKey) && !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key error = %v, want ErrWrongKey/ErrUnknownKey", err)
	}
	corrupt := append([]byte(nil), migratedBytes...)
	sealedField := bytes.Index(corrupt, []byte(`"sealed":"`))
	if sealedField < 0 {
		t.Fatal("missing sealed field")
	}
	corrupt[sealedField+len(`"sealed":"`)+8] ^= 0x01
	corruptPath := filepath.Join(dir, "corrupt.jsonl")
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeCorrupt, _ := os.ReadFile(corruptPath)
	if _, err := MigrateFileAuditLogWithOptions(corruptPath, ring2, "audit", AuditMigrationOptions{}); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt error = %v, want ErrCorrupt", err)
	}
	afterCorrupt, _ := os.ReadFile(corruptPath)
	if !bytes.Equal(beforeCorrupt, afterCorrupt) {
		t.Fatal("failed migration modified corrupt audit file")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if len(entry.Name()) >= len(".audit-migrate-") && entry.Name()[:len(".audit-migrate-")] == ".audit-migrate-" {
			t.Fatalf("migration temp residue: %s", entry.Name())
		}
	}
}
