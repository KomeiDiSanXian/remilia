package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

func TestBackupCreateReportsEmptyAndNonObjectKnownRecords701(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	account := "default/onebot/10001"
	cfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	type invalidRecord struct {
		logical string
		key     string
		value   []byte
		max     int
	}
	records := []invalidRecord{
		{"fsm", "form/empty", []byte{}, 1},
		{"scheduler", "job/space", []byte(" \t\n"), 1},
		{"jobs", "job/null", []byte("null"), 1},
		{"job", "job/array", []byte("[]"), 1},
		{"ai.session", "chat:number", []byte("123"), 1},
		{"ai.policy", "chat:string", []byte(`"str"`), 1},
		{"ai.budget", "chat/text", []byte("not json"), 1},
		{"ai.quota", "account:broken", []byte("{broken"), 1},
		{"ai.kb", "doc:space", []byte("  "), 2},
		{"ai.kb", "idx:null", []byte("null"), 1},
		{"interaction", "approval:array", []byte("[]"), 1},
		{"connector:feed", "cursor", []byte("123"), 1},
		{"my.ns/fsm", "unknown-empty", []byte{}, 0},
		{"plugin/foo/fsm", "unknown-text", []byte("not json"), 0},
	}
	seeds := make([]cliSeedEntry, 0, len(records))
	for _, rec := range records {
		seeds = append(seeds, cliSeedEntry{Namespace: rec.logical, Key: rec.key, Value: rec.value})
	}
	seedCLIAccountEntries(t, cfg, account, seeds)
	srcBefore := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, cfg, account))

	archive := filepath.Join(root, "schema701.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", cfg, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if len(manifest.StateSchemaIssues) != 12 {
		t.Fatalf("manifest schema issues = %d (%+v), want 12 (unknown/plugin records must stay permissive)", len(manifest.StateSchemaIssues), manifest.StateSchemaIssues)
	}
	issues := make(map[string]schema.Issue, len(manifest.StateSchemaIssues))
	for _, issue := range manifest.StateSchemaIssues {
		if issue.Reason != "corrupt" || issue.SchemaVersion != schema.LegacyVersion {
			t.Fatalf("manifest issue = %+v, want corrupt legacy record", issue)
		}
		issues[issue.Namespace+"\x00"+issue.Key] = issue
	}
	for _, rec := range records {
		if rec.max == 0 {
			continue
		}
		ns := account + "/" + rec.logical
		issue, ok := issues[ns+"\x00"+rec.key]
		if !ok {
			t.Fatalf("missing schema issue for %s/%s; got %+v", ns, rec.key, manifest.StateSchemaIssues)
		}
		if issue.Supported != rec.max {
			t.Fatalf("issue %s/%s supported = %d, want %d", ns, rec.key, issue.Supported, rec.max)
		}
		if !strings.Contains(out, "namespace="+ns) || !strings.Contains(out, "key="+rec.key) {
			t.Fatalf("create output missing issue warning for %s/%s:\n%s", ns, rec.key, out)
		}
	}
	assertContainsFold(t, out, "warning: state schema mismatch")
	assertAccountSnapshotEqual649(t, srcBefore, snapshotAccountValues649(t, snapshotCLIAccountRaw(t, cfg, account)))

	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", cfg)
	if code == 0 {
		t.Fatalf("verify corrupt schema archive succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "corrupt record")

	// Restore must fail closed before modifying a non-empty target.
	dstRoot := filepath.Join(root, "restore")
	dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, dstCfg, account, []cliSeedEntry{
		{Namespace: "fsm", Key: "form/g/u", Value: []byte(`{"schema_version":1,"machine":"signup","state":"name"}`)},
		{Namespace: "state", Key: "marker", Value: []byte("target-keep")},
	})
	dstBefore := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, account))
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--overwrite")
	if code == 0 {
		t.Fatalf("restore corrupt schema archive succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "corrupt record")
	assertAccountSnapshotEqual649(t, dstBefore, snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, account)))
}

func TestStateMigrateRejectsEmptyAndNonObjectKnownRecords701(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	account := "default/onebot/10001"
	cfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, cfg, account, []cliSeedEntry{
		{Namespace: "fsm", Key: "form/empty", Value: []byte{}},
		{Namespace: "scheduler", Key: "job/null", Value: []byte("null")},
		{Namespace: "ai.session", Key: "chat:array", Value: []byte("[]")},
		{Namespace: "ai.kb", Key: "doc:text", Value: []byte("not json")},
		{Namespace: "interaction", Key: "approval:number", Value: []byte("123")},
		{Namespace: "connector:feed", Key: "cursor", Value: []byte(`"str"`)},
		{Namespace: "my.ns/fsm", Key: "unknown-empty", Value: []byte{}},
	})
	srcBefore := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, cfg, account))
	migrateRoot := filepath.Join(root, "migrate-sqlite")
	code, out, errOut := execStateCLI(t, ctx, "state", "migrate", "--config", cfg,
		"--to-backend", "sqlite", "--to-dir", migrateRoot, "--offline")
	if code == 0 {
		t.Fatalf("state migrate with invalid known schema records succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "corrupt record")
	if _, err := os.Stat(filepath.Join(migrateRoot, "default", "onebot", "10001", "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed migrate created destination db: %v", err)
	}
	assertAccountSnapshotEqual649(t, srcBefore, snapshotAccountValues649(t, snapshotCLIAccountRaw(t, cfg, account)))
}
