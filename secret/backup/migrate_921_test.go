package backup_test

// #921：secret/backup 历史明文迁移必须按每条记录的账号 namespace 作用域封装，
// 拒绝未知/冲突作用域且不跨账号泄漏。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func legacyBackupLine921(t *testing.T, namespace, key string, value []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := backup.Encode(&buf, "", nil, []backup.Record{{Namespace: namespace, Key: key, Value: value}}); err != nil {
		t.Fatalf("encode legacy line: %v", err)
	}
	return buf.Bytes()
}

func encryptedBackupLine921(t *testing.T, ring *envelope.Keyring, scope string, rec backup.Record) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := backup.Encode(&buf, scope, ring, []backup.Record{rec}); err != nil {
		t.Fatalf("encode encrypted line: %v", err)
	}
	return buf.Bytes()
}

func splitNonEmptyLines921(data []byte) [][]byte {
	var out [][]byte
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) != 0 {
			out = append(out, trimmed)
		}
	}
	return out
}

func TestMigrateFileSealsMixedAccountLegacyRecordsPerScope921(t *testing.T) {
	const (
		scopeA  = "backup:default/onebot/10001"
		scopeB  = "backup:default/onebot/20002"
		secretA = "MIXED-ACCOUNT-SECRET-A-921"
		secretB = "MIXED-ACCOUNT-SECRET-B-921"
	)
	dir := t.TempDir()
	path := filepath.Join(dir, "mixed-records.jsonl")
	ring := makeRing(t, "k2", map[string]byte{"k1": 0x61, "k2": 0x62})

	lineA := legacyBackupLine921(t, "default/onebot/10001/ns", "key-a", []byte(secretA))
	lineB := legacyBackupLine921(t, "default/onebot/20002/ns", "key-b", []byte(secretB))
	var original bytes.Buffer
	original.WriteString(" \t\n")
	original.Write(lineA)
	original.WriteString("   \n")
	original.WriteString("  ")
	original.Write(lineB)
	original.WriteString("\n")
	originalBytes := append([]byte(nil), original.Bytes()...)
	if err := os.WriteFile(path, originalBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ctx := context.Background()

	dry, err := backup.MigrateFile(ctx, path, ring, "", backup.MigrateOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Scanned != 2 || dry.Migrated != 0 || dry.LegacyPlaintext != 2 || dry.WouldMigrate != 2 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	afterDry, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after dry-run: %v", err)
	}
	if !bytes.Equal(originalBytes, afterDry) {
		t.Fatal("dry-run modified mixed-account backup file")
	}

	report, err := backup.MigrateFile(ctx, path, ring, "", backup.MigrateOptions{})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.Scanned != 2 || report.Migrated != 2 || report.LegacyPlaintext != 2 || report.Verified != 2 {
		t.Fatalf("migrate report = %+v", report)
	}
	if verified, err := backup.VerifyMigratedFile(ctx, path, ring); err != nil || verified != 2 {
		t.Fatalf("VerifyMigratedFile = (%d, %v), want 2", verified, err)
	}
	migrated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile migrated: %v", err)
	}
	if bytes.Contains(migrated, []byte(`"schema":0`)) {
		t.Fatalf("migrated file still contains plaintext schema=0 line: %s", migrated)
	}
	if bytes.Contains(migrated, []byte(secretA)) || bytes.Contains(migrated, []byte(secretB)) {
		t.Fatal("migrated file contains plaintext secret values")
	}

	lines := splitNonEmptyLines921(migrated)
	if len(lines) != 2 {
		t.Fatalf("migrated lines = %d, want 2", len(lines))
	}
	checkLine := func(line []byte, scope, wrongScope, namespace, key, wantValue string) {
		t.Helper()
		decoded, err := backup.Decode(bytes.NewReader(line), scope, ring.ActiveOnly(), false)
		if err != nil {
			t.Fatalf("Decode with scope %s: %v", scope, err)
		}
		if len(decoded) != 1 || decoded[0].Namespace != namespace || decoded[0].Key != key || string(decoded[0].Value) != wantValue {
			t.Fatalf("Decode with scope %s = %+v, want namespace=%s key=%s value=%s", scope, decoded, namespace, key, wantValue)
		}
		if _, err := backup.Decode(bytes.NewReader(line), wrongScope, ring.ActiveOnly(), false); !errors.Is(err, envelope.ErrScopeMismatch) {
			t.Fatalf("Decode line %s with wrong scope %s = %v, want ErrScopeMismatch", namespace, wrongScope, err)
		}
	}
	checkLine(lines[0], scopeA, scopeB, "default/onebot/10001/ns", "key-a", secretA)
	checkLine(lines[1], scopeB, scopeA, "default/onebot/20002/ns", "key-b", secretB)
	// 全文件使用单一账号作用域解码不得同时解出两个账号的记录。
	if _, err := backup.Decode(bytes.NewReader(migrated), scopeA, ring.ActiveOnly(), false); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("full mixed-file decode with scopeA = %v, want ErrScopeMismatch", err)
	}
	if _, err := backup.Decode(bytes.NewReader(migrated), scopeB, ring.ActiveOnly(), false); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("full mixed-file decode with scopeB = %v, want ErrScopeMismatch", err)
	}

	again, err := backup.MigrateFile(ctx, path, ring, "", backup.MigrateOptions{})
	if err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}
	if again.Migrated != 0 || again.AlreadyActive != 2 || again.Verified != 2 {
		t.Fatalf("idempotent report = %+v", again)
	}
	afterAgain, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after rerun: %v", err)
	}
	if !bytes.Equal(migrated, afterAgain) {
		t.Fatal("idempotent rerun changed migrated backup bytes")
	}
}

func TestMigrateFileRejectsUnknownAndConflictingLegacyScopes921(t *testing.T) {
	ringOld := makeRing(t, "k1", map[string]byte{"k1": 0x61})
	ringNew := makeRing(t, "k2", map[string]byte{"k1": 0x61, "k2": 0x62})
	validA := legacyBackupLine921(t, "default/onebot/10001/ns", "a", []byte("value-a"))
	unknown := legacyBackupLine921(t, "ns", "u", []byte("value-u"))
	encryptedA := encryptedBackupLine921(t, ringOld, "backup:default/onebot/10001", backup.Record{Namespace: "default/onebot/10001/ns", Key: "a", Value: []byte("value-a")})
	encryptedB := encryptedBackupLine921(t, ringOld, "backup:default/onebot/20002", backup.Record{Namespace: "default/onebot/20002/ns", Key: "b", Value: []byte("value-b")})

	cases := []struct {
		name         string
		content      []byte
		fallback     string
		wantContains string
	}{
		{
			name:         "unknown namespace without account prefix",
			content:      unknown,
			wantContains: "no account scope prefix",
		},
		{
			name:         "incomplete account namespace",
			content:      legacyBackupLine921(t, "default/onebot/20002", "k", []byte("v")),
			wantContains: "no account scope prefix",
		},
		{
			name:         "empty namespace suffix",
			content:      legacyBackupLine921(t, "default/onebot/20002/", "k", []byte("v")),
			wantContains: "no account scope prefix",
		},
		{
			name:         "fallback conflicts with namespace account",
			content:      legacyBackupLine921(t, "default/onebot/20002/ns", "k", []byte("v")),
			fallback:     "backup:default/onebot/10001",
			wantContains: "conflicts with fallback scope",
		},
		{
			name:         "mixed valid file fails at unknown line without partial output",
			content:      append(append([]byte(nil), validA...), unknown...),
			wantContains: "line 2",
		},
		{
			name:         "ambiguous multiple encrypted scopes with unknown namespace",
			content:      append(append(append([]byte(nil), encryptedA...), encryptedB...), unknown...),
			wantContains: "file has 2 encrypted scopes",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "records.jsonl")
			original := append([]byte(nil), tc.content...)
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			_, err := backup.MigrateFile(context.Background(), path, ringNew, tc.fallback, backup.MigrateOptions{})
			if err == nil {
				t.Fatal("MigrateFile succeeded, want ErrScopeMismatch")
			}
			if !errors.Is(err, envelope.ErrScopeMismatch) {
				t.Fatalf("MigrateFile error = %v, want ErrScopeMismatch", err)
			}
			if !strings.Contains(err.Error(), tc.wantContains) {
				t.Fatalf("MigrateFile error = %q, want substring %q", err, tc.wantContains)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile: %v", readErr)
			}
			if !bytes.Equal(original, after) {
				t.Fatal("rejected migration modified source file")
			}
			entries, readDirErr := os.ReadDir(dir)
			if readDirErr != nil {
				t.Fatalf("ReadDir: %v", readDirErr)
			}
			if len(entries) != 1 || entries[0].Name() != "records.jsonl" {
				t.Fatalf("rejected migration left temp files: %v", entries)
			}
		})
	}
}

func TestMigrateFileLegacyFallbackAndSoleEncryptedScopeCompatibility921(t *testing.T) {
	ringOld := makeRing(t, "k1", map[string]byte{"k1": 0x61})
	ringNew := makeRing(t, "k2", map[string]byte{"k1": 0x61, "k2": 0x62})

	t.Run("explicit fallback for namespace without account prefix", func(t *testing.T) {
		const scope = "backup:default/onebot/10001"
		path := filepath.Join(t.TempDir(), "fallback.jsonl")
		original := legacyBackupLine921(t, "legacy-ns", "k", []byte("fallback-value"))
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		report, err := backup.MigrateFile(context.Background(), path, ringNew, scope, backup.MigrateOptions{})
		if err != nil {
			t.Fatalf("MigrateFile with fallback: %v", err)
		}
		if report.Migrated != 1 || report.Verified != 1 {
			t.Fatalf("report = %+v", report)
		}
		migrated, _ := os.ReadFile(path)
		decoded, err := backup.Decode(bytes.NewReader(migrated), scope, ringNew.ActiveOnly(), false)
		if err != nil || len(decoded) != 1 || string(decoded[0].Value) != "fallback-value" {
			t.Fatalf("Decode fallback migrated = (%+v, %v)", decoded, err)
		}
	})

	t.Run("sole encrypted scope reused for namespace without account prefix", func(t *testing.T) {
		const scope = "backup:default/onebot/10001"
		path := filepath.Join(t.TempDir(), "sole-scope.jsonl")
		encrypted := encryptedBackupLine921(t, ringOld, scope, backup.Record{Namespace: "default/onebot/10001/ns", Key: "old", Value: []byte("old-value")})
		legacy := legacyBackupLine921(t, "ns", "legacy", []byte("legacy-value"))
		original := append(append([]byte(nil), encrypted...), legacy...)
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		report, err := backup.MigrateFile(context.Background(), path, ringNew, "", backup.MigrateOptions{})
		if err != nil {
			t.Fatalf("MigrateFile with sole encrypted scope: %v", err)
		}
		if report.Migrated != 2 || report.AlreadyActive != 0 || report.Verified != 2 {
			t.Fatalf("report = %+v", report)
		}
		migrated, _ := os.ReadFile(path)
		decoded, err := backup.Decode(bytes.NewReader(migrated), scope, ringNew.ActiveOnly(), false)
		if err != nil || len(decoded) != 2 {
			t.Fatalf("Decode sole-scope migrated = (%+v, %v)", decoded, err)
		}
	})
}

func TestMigrateFileCanceledLeavesSourceUnchanged921(t *testing.T) {
	ring := makeRing(t, "k2", map[string]byte{"k2": 0x62})
	dir := t.TempDir()
	path := filepath.Join(dir, "records.jsonl")
	original := legacyBackupLine921(t, "default/onebot/10001/ns", "k", []byte("v"))
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := backup.MigrateFile(ctx, path, ring, "", backup.MigrateOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("MigrateFile canceled error = %v, want context.Canceled", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("canceled migration modified source file")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "records.jsonl" {
		t.Fatalf("canceled migration left temp files: %v", entries)
	}
}
