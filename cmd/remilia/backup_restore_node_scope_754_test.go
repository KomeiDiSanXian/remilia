package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
)

// 回归 #754：默认拒绝把 node-a 的 plugin-scope 状态恢复到 node-b；
// 显式 --remap-node-scope 时重写到目标 node 前缀并保留 @cluster/ 记录。
func TestBackupRestoreForeignNodeScope754(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		NodeID:       "node-a",
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     filepath.Join(root, "src-state"),
	})
	seedPluginScope(t, srcCfg, "node-a",
		[]cliSeedEntry{{Namespace: "plugin", Key: "node-key", Value: []byte("node-a-value")}},
		[]cliSeedEntry{{Namespace: "plugin", Key: "cluster-key", Value: []byte("cluster-value")}},
	)
	archive := filepath.Join(root, "node-a.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline", "--include-plugin-scope")
	assertCode(t, code, 0, out, errOut)

	dstRoot := filepath.Join(root, "dst")
	dstStateDir := filepath.Join(root, "dst-state")
	dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		NodeID:       "node-b",
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     dstStateDir,
	})
	dstLoaded := loadCLITestConfig(t, dstCfg)
	scopePath := app.PluginScopeArtifactPath(dstLoaded, app.PluginScopeStoreSpec{})

	// 默认（含 dry-run）拒绝 foreign node id，且目标 plugin-scope 文件不创建。
	for _, args := range [][]string{
		{"backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--dry-run"},
		{"backup", "restore", "--config", dstCfg, "--archive", archive, "--offline"},
	} {
		code, out, errOut = execBackupCLI(t, ctx, args...)
		if code == 0 {
			t.Fatalf("restore with foreign node scope succeeded without flag: out=%s err=%s", out, errOut)
		}
		for _, want := range []string{"node-a", "node-b", "--remap-node-scope"} {
			if !strings.Contains(errOut, want) && !strings.Contains(out, want) {
				t.Fatalf("foreign node error missing %q: out=%s err=%s", want, out, errOut)
			}
		}
		assertFileAbsent(t, scopePath)
	}

	// 显式 remap：dry-run 成功且不写文件。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--dry-run", "--remap-node-scope")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "plugin-scope")
	assertFileAbsent(t, scopePath)

	// 实际 restore 写到 @node/node-b/，@cluster/ 不变，旧 @node/node-a/ 不存在。
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--remap-node-scope")
	assertCode(t, code, 0, out, errOut)
	dstLoaded = loadCLITestConfig(t, dstCfg)
	got, err := readPluginScopeValue(t, dstLoaded, "node-b", false, "plugin", "node-key")
	if err != nil || string(got) != "node-a-value" {
		t.Fatalf("remapped node-b value = (%q, %v), want node-a-value/nil", got, err)
	}
	if _, err := readPluginScopeValue(t, dstLoaded, "node-a", false, "plugin", "node-key"); err == nil {
		t.Fatal("old node-a namespace unexpectedly readable after remap")
	}
	got, err = readPluginScopeValue(t, dstLoaded, "node-b", true, "plugin", "cluster-key")
	if err != nil || string(got) != "cluster-value" {
		t.Fatalf("cluster value = (%q, %v), want cluster-value/nil", got, err)
	}
}

func TestBuildRestorePluginScopePlan754RejectsAmbiguousNodeScopes(t *testing.T) {
	records := []backup.StateRecord{
		{Namespace: "@node/node-a/plugin", Key: "k", Value: []byte("v1")},
		{Namespace: "@node/node-b/plugin", Key: "k", Value: []byte("v2")},
	}
	var payload bytes.Buffer
	if err := backup.EncodeStateRecords(context.Background(), &payload, backup.PluginScopeScope(), nil, records); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	comp := backup.Component{
		ID: "node/plugin-scope", Name: "plugin-scope", Kind: backup.KindPluginScope,
		Format: backup.StatePayloadFormat, Records: len(records),
	}
	archive := &backup.Archive{Components: []backup.DecodedComponent{{Component: comp, StateRecords: records}}}
	if _, _, err := buildRestorePluginScopePlan(archive, true, "node-c", true); !errors.Is(err, backup.ErrScopeViolation) {
		t.Fatalf("ambiguous plan error = %v, want ErrScopeViolation", err)
	}
	// 同 node id 不需要 remap，条目与 TTL/值原样返回。
	archive.Components[0].StateRecords = records[:1]
	entries, have, err := buildRestorePluginScopePlan(archive, true, "node-a", false)
	if err != nil || !have || len(entries) != 1 || entries[0].Namespace != "@node/node-a/plugin" || string(entries[0].Value) != "v1" {
		t.Fatalf("same-node plan = %+v/%v/%v", entries, have, err)
	}
}
