package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func snapshotAccountValues649(t *testing.T, entries []state.Entry) map[string]string {
	t.Helper()
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		out[entry.Namespace+"\x00"+entry.Key] = string(entry.Value)
	}
	return out
}

func assertAccountSnapshotEqual649(t *testing.T, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("target record count changed after rejected restore: before=%d after=%d", len(before), len(after))
	}
	for key, want := range before {
		if got := after[key]; got != want {
			t.Fatalf("target record %q changed after rejected restore: got %q want %q", key, got, want)
		}
	}
}

func TestBackupSchemaIssuesReportedAndVerifyRestoreFailClosed649(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	account := "default/onebot/10001"

	futureCfg := writeCLIBackupConfig(t, filepath.Join(root, "future-src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	future := []byte(`{"schema_version":99,"chat_id":"future"}`)
	seedCLIAccountEntries(t, futureCfg, account, []cliSeedEntry{
		{Namespace: "ai.session", Key: "chat:future", Value: future},
	})
	futureArchive := filepath.Join(root, "future.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", futureCfg, "--out", futureArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "warning: state schema mismatch")
	assertContainsFold(t, out, "namespace="+account+"/ai.session")
	assertContainsFold(t, out, "schema_version=99")
	manifest, err := backup.InspectFile(futureArchive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if len(manifest.StateSchemaIssues) != 1 {
		t.Fatalf("manifest state schema issues = %+v, want 1", manifest.StateSchemaIssues)
	}
	issue := manifest.StateSchemaIssues[0]
	if issue.Namespace != account+"/ai.session" || issue.Key != "chat:future" || issue.SchemaVersion != 99 || issue.Supported != 1 || issue.Reason != "incompatible" {
		t.Fatalf("future schema issue = %+v", issue)
	}
	// 未来版本记录在 create 时保留原始字节（不被重写/删除），但 verify/restore 必须 fail closed。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", futureArchive, "--config", futureCfg)
	if code == 0 {
		t.Fatalf("verify archive with future state succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "unsupported future schema version")

	corruptCfg := writeCLIBackupConfig(t, filepath.Join(root, "corrupt-src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	corrupt := []byte(`{broken`)
	seedCLIAccountEntries(t, corruptCfg, account, []cliSeedEntry{
		{Namespace: "fsm", Key: "machine/corrupt", Value: corrupt},
	})
	corruptArchive := filepath.Join(root, "corrupt.rbk")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", corruptCfg, "--out", corruptArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	corruptManifest, err := backup.InspectFile(corruptArchive)
	if err != nil {
		t.Fatalf("InspectFile corrupt: %v", err)
	}
	if len(corruptManifest.StateSchemaIssues) != 1 || corruptManifest.StateSchemaIssues[0].Reason != "corrupt" {
		t.Fatalf("corrupt schema issues = %+v", corruptManifest.StateSchemaIssues)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", corruptArchive, "--config", corruptCfg)
	if code == 0 {
		t.Fatalf("verify archive with corrupt state succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "corrupt record")

	// 恢复到已有目标：必须拒绝且不覆盖/不写入任何目标记录。
	dstRoot := filepath.Join(root, "restore")
	dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, dstCfg, account, []cliSeedEntry{
		{Namespace: "ai.session", Key: "chat:future", Value: []byte("target-keep")},
	})
	before := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, account))
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", futureArchive, "--offline", "--overwrite")
	if code == 0 {
		t.Fatalf("restore archive with future state succeeded: %s", out)
	}
	assertContainsFold(t, errOut+out, "unsupported future schema version")
	if got, err := getCLIAccountValue(t, dstCfg, account, "ai.session", "chat:future"); err != nil || string(got) != "target-keep" {
		t.Fatalf("target state after rejected restore = (%q, %v), want preserved target-keep", got, err)
	}
	after := snapshotAccountValues649(t, snapshotCLIAccountRaw(t, dstCfg, account))
	assertAccountSnapshotEqual649(t, before, after)
	if _, err := getCLIAccountValue(t, dstCfg, account, "fsm", "machine/corrupt"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("rejected restore wrote corrupt record: %v", err)
	}
}
