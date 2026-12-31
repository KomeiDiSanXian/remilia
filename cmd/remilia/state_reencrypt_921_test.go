package main

// #921：state reencrypt 迁移混合账号历史明文备份时，每条记录必须按各自账号作用域封装。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	secretbackup "github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func TestStateReencryptMigratesMixedAccountLegacyBackupPerScope921(t *testing.T) {
	const (
		scopeA  = "backup:default/onebot/10001"
		scopeB  = "backup:default/onebot/20002"
		secretA = "CLI-MIXED-ACCOUNT-SECRET-A-921"
		secretB = "CLI-MIXED-ACCOUNT-SECRET-B-921"
	)
	ctx := context.Background()
	root := t.TempDir()
	key1, key2 := opsTestKeyMaterial(0x61), opsTestKeyMaterial(0x62)
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root,
		Accounts: []cliTestAccount{
			{Tenant: "default", Platform: "onebot", Account: "10001"},
			{Tenant: "default", Platform: "onebot", Account: "20002"},
		},
		Keys:        []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}},
		ActiveKeyID: "k2",
		AllowLegacy: new(true),
	})
	recordsPath := filepath.Join(root, "mixed-records.jsonl")
	var legacy bytes.Buffer
	if err := secretbackup.Encode(&legacy, "", nil, []secretbackup.Record{
		{Namespace: "default/onebot/10001/ns", Key: "a", Value: []byte(secretA)},
		{Namespace: "default/onebot/20002/ns", Key: "b", Value: []byte(secretB)},
	}); err != nil {
		t.Fatalf("encode legacy backup: %v", err)
	}
	if err := os.WriteFile(recordsPath, legacy.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--json", "--offline",
		"--audit-path", filepath.Join(root, "audit.jsonl"), "--backup", recordsPath)
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode report %q: %v", stdout, err)
	}
	if !report.OK || len(report.Backups) != 1 || report.Backups[0].Migrated != 2 || report.Backups[0].Verified != 2 {
		t.Fatalf("rekey report = %+v", report)
	}
	if strings.Contains(stdout+stderr, secretA) || strings.Contains(stdout+stderr, secretB) {
		t.Fatalf("CLI output leaked backup plaintext: %s%s", stdout, stderr)
	}

	migrated, err := os.ReadFile(recordsPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var lines [][]byte
	for rawLine := range bytes.SplitSeq(migrated, []byte("\n")) {
		if trimmed := bytes.TrimSpace(rawLine); len(trimmed) != 0 {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("migrated lines = %d, want 2", len(lines))
	}
	ring := testOpsRing(t, "k2", map[string]byte{"k1": 0x61, "k2": 0x62})
	check := func(line []byte, scope, wrongScope, namespace, key, want string) {
		t.Helper()
		decoded, err := secretbackup.Decode(bytes.NewReader(line), scope, ring.ActiveOnly(), false)
		if err != nil || len(decoded) != 1 || decoded[0].Namespace != namespace || decoded[0].Key != key || string(decoded[0].Value) != want {
			t.Fatalf("Decode %s = (%+v, %v), want %s/%s=%s", scope, decoded, err, namespace, key, want)
		}
		if _, err := secretbackup.Decode(bytes.NewReader(line), wrongScope, ring.ActiveOnly(), false); !errors.Is(err, envelope.ErrScopeMismatch) {
			t.Fatalf("Decode %s with wrong scope %s = %v, want ErrScopeMismatch", namespace, wrongScope, err)
		}
	}
	check(lines[0], scopeA, scopeB, "default/onebot/10001/ns", "a", secretA)
	check(lines[1], scopeB, scopeA, "default/onebot/20002/ns", "b", secretB)
}
