package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

func TestBackupAndStateMigrateCurrentKBDocAndPluginSubnamespace672(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	account := "default/onebot/10001"
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	docV2 := []byte(`{"schema_version":2,"id":"d1","title":"t","text":"hello world","updated_at":"2026-12-19T00:00:00Z"}`)
	indexV1 := []byte(`{"schema_version":1,"generation":"g1","chunker_version":1}`)
	pluginFuture := []byte(`{"schema_version":99,"plugin":"owned"}`)
	seedCLIAccountEntries(t, srcCfg, account, []cliSeedEntry{
		{Namespace: "ai.kb", Key: "doc:d1", Value: docV2},
		{Namespace: "ai.kb", Key: "idx:meta", Value: indexV1},
		{Namespace: "ai.quota", Key: "account:state", Value: []byte(`{"schema_version":1,"scope":"account","revision":1}`)},
		{Namespace: "interaction", Key: "approval:req1", Value: []byte(`{"schema_version":1,"request_key":"req1"}`)},
		{Namespace: "connector:feed", Key: "cursor", Value: []byte(`{"schema_version":1,"etag":"v1"}`)},
		{Namespace: "my.ns/ai.kb", Key: "doc:plugin", Value: pluginFuture},
		{Namespace: "my.ns/fsm", Key: "state", Value: []byte(`{"schema_version":99}`)},
	})

	archive := filepath.Join(root, "current.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	if strings.Contains(strings.ToLower(out), "state schema mismatch") {
		t.Fatalf("current KB/plugin subnamespace produced false schema warning: %s", out)
	}
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if len(manifest.StateSchemaIssues) != 0 {
		t.Fatalf("manifest schema issues = %+v, want none", manifest.StateSchemaIssues)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
	assertCode(t, code, 0, out, errOut)

	dstRoot := filepath.Join(root, "restore")
	dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	for _, check := range []struct {
		namespace, key, want string
	}{
		{"ai.kb", "doc:d1", string(docV2)},
		{"ai.kb", "idx:meta", string(indexV1)},
		{"ai.quota", "account:state", `{"schema_version":1,"scope":"account","revision":1}`},
		{"interaction", "approval:req1", `{"schema_version":1,"request_key":"req1"}`},
		{"connector:feed", "cursor", `{"schema_version":1,"etag":"v1"}`},
		{"my.ns/ai.kb", "doc:plugin", string(pluginFuture)},
		{"my.ns/fsm", "state", `{"schema_version":99}`},
	} {
		got, getErr := getCLIAccountValue(t, dstCfg, account, check.namespace, check.key)
		if getErr != nil || string(got) != check.want {
			t.Fatalf("restored %s/%s = (%q, %v), want %q", check.namespace, check.key, got, getErr, check.want)
		}
	}

	// state migrate (file -> sqlite) must accept current KB docs and preserve the
	// plugin-owned future version record unchanged (not misclassified as ai.kb).
	migrateRoot := filepath.Join(root, "migrate-sqlite")
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfg,
		"--to-backend", "sqlite", "--to-dir", migrateRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "verified=true")
	migrateCfg := loadCLITestConfig(t, srcCfg)
	ac := cliAccountByKey(t, migrateCfg, account)
	dbPath := filepath.Join(migrateRoot, "default", "onebot", "10001", "state.db")
	store, closeStore, err := app.OpenStateStore(ctx, migrateCfg, ac, app.StateBackendSpec{Backend: "sqlite", Dir: dbPath})
	if err != nil {
		t.Fatalf("open migrated sqlite: %v", err)
	}
	defer func() { _ = closeStore() }()
	got, err := store.Get(ctx, account+"/ai.kb", "doc:d1")
	if err != nil || string(got) != string(docV2) {
		t.Fatalf("migrated KB doc = (%q, %v)", got, err)
	}
	got, err = store.Get(ctx, account+"/my.ns/ai.kb", "doc:plugin")
	if err != nil || string(got) != string(pluginFuture) {
		t.Fatalf("migrated plugin subnamespace future record = (%q, %v)", got, err)
	}
}

func TestBackupAndStateMigrateFutureKBDocFailClosedPreserveBytes672(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	account := "default/onebot/10001"
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	future := []byte(`{"schema_version":99,"id":"future","title":"newer","text":"newer body"}`)
	seedCLIAccountEntries(t, srcCfg, account, []cliSeedEntry{
		{Namespace: "ai.kb", Key: "doc:future", Value: future},
	})
	archive := filepath.Join(root, "future.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "warning: state schema mismatch")
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if len(manifest.StateSchemaIssues) != 1 || manifest.StateSchemaIssues[0].Supported != 2 ||
		manifest.StateSchemaIssues[0].SchemaVersion != 99 {
		t.Fatalf("future KB schema issues = %+v, want supported 2 version 99", manifest.StateSchemaIssues)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
	if code == 0 {
		t.Fatalf("verify future KB archive succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "unsupported future schema version")
	if got, err := getCLIAccountValue(t, srcCfg, account, "ai.kb", "doc:future"); err != nil || string(got) != string(future) {
		t.Fatalf("source future KB bytes changed: (%q, %v)", got, err)
	}

	dstRoot := filepath.Join(root, "migrate-fail")
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfg,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	if code == 0 {
		t.Fatalf("migrate future KB state succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "unsupported future schema version")
	if _, err := os.Stat(filepath.Join(dstRoot, "default", "onebot", "10001", "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed migrate created destination db: %v", err)
	}
	if got, err := getCLIAccountValue(t, srcCfg, account, "ai.kb", "doc:future"); err != nil || string(got) != string(future) {
		t.Fatalf("source future KB bytes changed after failed migrate: (%q, %v)", got, err)
	}
}
