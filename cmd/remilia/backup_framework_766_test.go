package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
)

func setFrameworkVersion766(t *testing.T, value string) {
	t.Helper()
	old := frameworkVersion
	frameworkVersion = value
	t.Cleanup(func() { frameworkVersion = old })
}

// 回归 #766：较新 framework 创建的归档不能被旧 framework verify/restore，
// 含 --dry-run；目标保持为空；新版本可读取旧归档。
func TestBackupCLIFrameworkVersionGate766(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfg, acct, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("v")}})
	archive := filepath.Join(root, "future.rbk")

	setFrameworkVersion766(t, "v2.1.0")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	if manifest.Tool.FrameworkVersion != "v2.1.0" {
		t.Fatalf("manifest tool.framework_version = %q, want v2.1.0", manifest.Tool.FrameworkVersion)
	}

	setFrameworkVersion766(t, "v2.0.0")
	// verify 拒绝。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
	if code == 0 {
		t.Fatalf("verify future framework succeeded: %s %s", out, errOut)
	}
	assertContainsFold(t, errOut, "incompatible framework version")
	assertContainsFold(t, errOut, "v2.1.0")
	assertContainsFold(t, errOut, "v2.0.0")
	assertContainsFold(t, errOut, "upgrade remilia")

	// restore --dry-run 与 restore 均拒绝且不写目标。
	dstCfg := writeCLIBackupConfig(t, filepath.Join(root, "dst-old"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	for _, args := range [][]string{
		{"backup", "restore", "--config", dstCfg, "--archive", archive, "--dry-run", "--offline"},
		{"backup", "restore", "--config", dstCfg, "--archive", archive, "--offline"},
	} {
		code, out, errOut = execBackupCLI(t, ctx, args...)
		if code == 0 {
			t.Fatalf("restore future framework succeeded (%v): %s %s", args, out, errOut)
		}
		assertContainsFold(t, errOut, "incompatible framework version")
		if entries := snapshotCLIAccountRaw(t, dstCfg, acct); len(entries) != 0 {
			t.Fatalf("rejected restore wrote target entries: %+v", entries)
		}
	}

	// 升级到更新的 framework 后同一归档可 verify + restore。
	setFrameworkVersion766(t, "v2.2.0")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "verified archive=")
	dstNewCfg := writeCLIBackupConfig(t, filepath.Join(root, "dst-new"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstNewCfg, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "restored archive=")
	got, err := getCLIAccountValue(t, dstNewCfg, acct, "misc", "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("restored value = %q/%v, want v/nil", got, err)
	}
}

// 回归 #766：restore/dry-run 到 memory 后端必须输出非持久化警告。
func TestBackupRestoreMemoryWarning766(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfg, acct, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("v")}})
	archive := filepath.Join(root, "backup.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline")
	assertCode(t, code, 0, out, errOut)

	for _, dryRun := range []bool{true, false} {
		dstCfg := writeCLIBackupConfig(t, filepath.Join(root, map[bool]string{true: "mem-dry", false: "mem-restore"}[dryRun]), cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "memory",
		})
		args := []string{"backup", "restore", "--config", dstCfg, "--archive", archive, "--offline"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		code, out, errOut = execBackupCLI(t, ctx, args...)
		assertCode(t, code, 0, out, errOut)
		if !strings.Contains(out, "warning: state.backend=memory is ephemeral") {
			t.Fatalf("restore output (dryRun=%v) missing memory ephemeral warning:\n%s", dryRun, out)
		}
		if !dryRun {
			assertContainsFold(t, out, "restored archive=")
		}
	}
}
