package pkgmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func snapshotPaths(t *testing.T, paths ...string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				out[path] = nil
				continue
			}
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		out[path] = data
	}
	return out
}

func assertSnapshotEqual(t *testing.T, before map[string][]byte, paths ...string) {
	t.Helper()
	after := snapshotPaths(t, paths...)
	for _, path := range paths {
		if !bytesEqual(before[path], after[path]) {
			t.Fatalf("file %s changed after failed operation:\nbefore=%q\nafter=%q", path, before[path], after[path])
		}
	}
}

func bytesEqual(a, b []byte) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRollbackRejectsCorruptedBackupAndPreservesCurrentState(t *testing.T) {
	t.Run("artifact backup", func(t *testing.T) {
		env := newTestEnv(t)
		reg := env.newRegistry()
		reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("corrupt-rb-1.0"))
		mgr := env.manager()
		if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("corrupt-rb-1.1"))
		if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update: %v", err)
		}
		state, err := LoadState(env.stateDir)
		if err != nil {
			t.Fatalf("LoadState: %v", err)
		}
		rec, ok := state.activeRecord("weather")
		if !ok || len(rec.History) == 0 || rec.History[0].ArtifactBackup == "" {
			t.Fatalf("state history = %+v", rec)
		}
		backupPath := backupAbsPath(env.stateDir, rec.History[0].ArtifactBackup)
		data := readTestFile(t, backupPath)
		data[len(data)-1] ^= 0xff
		writeTestFile(t, backupPath, data)
		paths := []string{
			ManagedArtifactPath(env.installDir, "weather"), ManagedManifestPath(env.installDir, "weather"),
			env.configPath, env.lockPath, statePath(env.stateDir),
		}
		before := snapshotPaths(t, paths...)
		_, err = mgr.Rollback(context.Background(), "weather")
		if !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "artifact backup checksum mismatch") {
			t.Fatalf("corrupt backup rollback err = %v", err)
		}
		assertSnapshotEqual(t, before, paths...)
		verify, err := mgr.Verify(context.Background(), VerifyRequest{})
		if err != nil || !verify.OK || verify.Plugins[0].Version != "1.1.0" {
			t.Fatalf("verify after rejected rollback = %+v err=%v", verify, err)
		}
	})

	t.Run("manifest backup", func(t *testing.T) {
		env := newTestEnv(t)
		reg := env.newRegistry()
		reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("corrupt-man-1.0"))
		mgr := env.manager()
		if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("corrupt-man-1.1"))
		if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update: %v", err)
		}
		state, err := LoadState(env.stateDir)
		if err != nil {
			t.Fatalf("LoadState: %v", err)
		}
		rec, _ := state.activeRecord("weather")
		backupPath := backupAbsPath(env.stateDir, rec.History[0].ManifestBackup)
		writeTestFile(t, backupPath, []byte(`{"api_version":"v2","name":"weather","version":"1.0.0","scope":"account","source":"wasm","isolation":"sandbox","description":"tampered"}`))
		paths := []string{
			ManagedArtifactPath(env.installDir, "weather"), ManagedManifestPath(env.installDir, "weather"),
			env.configPath, env.lockPath, statePath(env.stateDir),
		}
		before := snapshotPaths(t, paths...)
		_, err = mgr.Rollback(context.Background(), "weather")
		if !errors.Is(err, ErrIntegrity) {
			t.Fatalf("corrupt manifest backup rollback err = %v", err)
		}
		assertSnapshotEqual(t, before, paths...)
	})

	t.Run("snapshot lock mismatch", func(t *testing.T) {
		env, _ := installOneForTest(t)
		reg := env.newRegistry()
		reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("corrupt-lock-1.1"))
		if _, err := env.manager().Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update: %v", err)
		}
		state, err := LoadState(env.stateDir)
		if err != nil {
			t.Fatalf("LoadState: %v", err)
		}
		rec, _ := state.activeRecord("weather")
		rec.History[0].LockEntry.Version = "9.9.9"
		data, err := MarshalState(state)
		if err != nil {
			t.Fatalf("MarshalState: %v", err)
		}
		writeTestFile(t, statePath(env.stateDir), data)
		before := snapshotPaths(t, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
		_, err = env.manager().Rollback(context.Background(), "weather")
		if !errors.Is(err, ErrNoRollback) || !strings.Contains(err.Error(), "lock entry") {
			t.Fatalf("corrupt snapshot lock rollback err = %v", err)
		}
		assertSnapshotEqual(t, before, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
	})

	t.Run("revoked key refuses rollback activation", func(t *testing.T) {
		env := newTestEnv(t)
		reg := env.newRegistry()
		reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("revoked-rb-1.0"))
		if _, err := env.manager().Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("revoked-rb-1.1"))
		if _, err := env.manager().Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update: %v", err)
		}
		env.trust.Revoked = []string{"test-key"}
		before := snapshotPaths(t, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
		_, err := env.manager().Rollback(context.Background(), "weather")
		if !errors.Is(err, ErrIntegrity) || !strings.Contains(strings.ToLower(err.Error()), "revoked") {
			t.Fatalf("revoked rollback err = %v", err)
		}
		assertSnapshotEqual(t, before, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
	})
}

func TestInstallIdempotentAndPreservesConfigComments(t *testing.T) {
	env := newTestEnv(t)
	comment := "# operator comment must survive config edits\n"
	raw, err := os.ReadFile(env.configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if err := os.WriteFile(env.configPath, append([]byte(comment), raw...), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("idem"))

	mgr := env.manager()
	first, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"})
	if err != nil || !first.Changed || first.Status != "installed" {
		t.Fatalf("first install = %+v err=%v", first, err)
	}
	cfgAfterFirst := readTestFile(t, env.configPath)
	if !strings.HasPrefix(string(cfgAfterFirst), comment) {
		t.Fatalf("config comment lost after install:\n%s", cfgAfterFirst)
	}
	lockAfterFirst := readTestFile(t, env.lockPath)
	artifactAfterFirst := readTestFile(t, ManagedArtifactPath(env.installDir, "weather"))
	stateAfterFirst := readTestFile(t, statePath(env.stateDir))

	second, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"})
	if err != nil {
		t.Fatalf("second install: %v", err)
	}
	if second.Changed || second.Status != "up-to-date" || second.Version != "1.0.0" {
		t.Fatalf("second install = %+v", second)
	}
	assertBytesEqual(t, "config unchanged on noop", readTestFile(t, env.configPath), cfgAfterFirst)
	assertBytesEqual(t, "lock unchanged on noop", readTestFile(t, env.lockPath), lockAfterFirst)
	assertBytesEqual(t, "artifact unchanged on noop", readTestFile(t, ManagedArtifactPath(env.installDir, "weather")), artifactAfterFirst)
	assertBytesEqual(t, "state unchanged on noop", readTestFile(t, statePath(env.stateDir)), stateAfterFirst)
	audit := string(readTestFile(t, auditPath(env.stateDir)))
	if !strings.Contains(audit, `"result":"noop"`) {
		t.Fatalf("audit missing noop record: %s", audit)
	}
}

func TestInstallChannelConstraintSelectionAndDowngradeGuard(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("1.0.0"))
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("1.1.0"))
	reg.addWasm(env.key, "weather", "1.2.0-rc.1", "", "", minimalWasm("1.2.0-rc.1"))
	reg.addWasm(env.key, "weather", "1.3.0-beta.1", "", "", minimalWasm("1.3.0-beta.1"))
	reg.addWasm(env.key, "weather", "2.0.0", "", "", minimalWasm("2.0.0"))
	mgr := env.manager()

	// 约束 ^1.0.0 + stable 选 1.1.0（跳过 rc/beta 与 2.0.0）。
	res, err := mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "^1.0.0", Channel: "stable"}})
	if err != nil || res.Version != "1.1.0" {
		t.Fatalf("stable ^1.0.0 = %+v err=%v", res, err)
	}
	// 已安装 1.1.0 时显式降级到 1.0.0 被拒绝。
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.0.0"}})
	if !errors.Is(err, ErrDowngrade) {
		t.Fatalf("downgrade err = %v, want ErrDowngrade", err)
	}
	// 显式允许降级后安装 1.0.0。
	res, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.0.0", AllowDowngrade: true}})
	if err != nil || res.Version != "1.0.0" || res.Status != "updated" {
		t.Fatalf("allowed downgrade = %+v err=%v", res, err)
	}
	// rc 通道接受 rc 预发布：<2.0.0 时 1.2.0-rc.1 高于 1.1.0 且高于 beta。
	res, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: ">=1.0.0,<2.0.0", Channel: "rc"}})
	if err != nil || res.Version != "1.2.0-rc.1" {
		t.Fatalf("rc channel = %+v err=%v", res, err)
	}
	// beta 通道接受 beta 预发布：<2.0.0 时 1.3.0-beta.1 最高。
	res, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: ">=1.0.0,<2.0.0", Channel: "beta"}})
	if err != nil || res.Version != "1.3.0-beta.1" {
		t.Fatalf("beta channel = %+v err=%v", res, err)
	}
	// stable 默认最高正式版 2.0.0。
	res, err = mgr.Install(context.Background(), InstallRequest{Name: "weather"})
	if err != nil || res.Version != "2.0.0" {
		t.Fatalf("stable latest = %+v err=%v", res, err)
	}
	// stable 拒绝精确指定预发布（除非 allow_prerelease）。
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.2.0-rc.1", Channel: "stable"}})
	if err == nil || !strings.Contains(err.Error(), "channel=stable") {
		t.Fatalf("stable prerelease err = %v", err)
	}
	res, err = mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.2.0-rc.1", Channel: "stable", AllowPrerelease: true, AllowDowngrade: true}})
	if err != nil || res.Version != "1.2.0-rc.1" {
		t.Fatalf("allow prerelease = %+v err=%v", res, err)
	}
	// 未知插件给出可操作错误。
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "missing"})
	if err == nil || !strings.Contains(err.Error(), "not present") {
		t.Fatalf("missing plugin err = %v", err)
	}
}

func TestUpdateHonorsStoredConstraintAndRefusesDowngrade(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("1.0.0"))
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("1.1.0"))
	reg.addWasm(env.key, "weather", "2.0.0", "", "", minimalWasm("2.0.0"))
	mgr := env.manager()
	res, err := mgr.Install(context.Background(), InstallRequest{Name: "weather", Options: ResolveOptions{Constraint: "^1.0.0"}})
	if err != nil || res.Version != "1.1.0" || res.Constraint != "^1.0.0" {
		t.Fatalf("install = %+v err=%v", res, err)
	}
	// 发布同 minor 的 1.1.1：update 继承已保存 ^1.0.0，仍不跨到 2.0.0。
	reg.addWasm(env.key, "weather", "1.1.1", "", "", minimalWasm("1.1.1"))
	results, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"})
	if err != nil || len(results) != 1 || results[0].Version != "1.1.1" || results[0].Status != "updated" {
		t.Fatalf("update = %+v err=%v", results, err)
	}
	// 更新到同一版本为 no-op。
	results, err = mgr.Update(context.Background(), UpdateRequest{Name: "weather"})
	if err != nil || len(results) != 1 || results[0].Changed || results[0].Status != "up-to-date" {
		t.Fatalf("update no-op = %+v err=%v", results, err)
	}
	// 显式约束降到 1.0.0 默认拒绝。
	_, err = mgr.Update(context.Background(), UpdateRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.0.0"}})
	if !errors.Is(err, ErrDowngrade) {
		t.Fatalf("update downgrade err = %v, want ErrDowngrade", err)
	}
	// 显式允许后降级成功。
	results, err = mgr.Update(context.Background(), UpdateRequest{Name: "weather", Options: ResolveOptions{Constraint: "=1.0.0", AllowDowngrade: true}})
	if err != nil || len(results) != 1 || results[0].Version != "1.0.0" || results[0].FromVersion != "1.1.1" {
		t.Fatalf("update downgrade allowed = %+v err=%v", results, err)
	}
	report, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !report.OK || report.Plugins[0].Version != "1.0.0" {
		t.Fatalf("verify after downgrade = %+v err=%v", report, err)
	}
	// update 全部插件（两个插件）逐个更新。
	reg.addWasm(env.key, "other", "1.0.0", "", "", minimalWasm("other"))
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "other"}); err != nil {
		t.Fatalf("install other: %v", err)
	}
	lockBoth, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock after two installs: %v", err)
	}
	if _, ok := lockBoth.Entry("weather"); !ok {
		t.Fatal("install of another plugin dropped weather lockfile entry")
	}
	if _, ok := lockBoth.Entry("other"); !ok {
		t.Fatal("other lockfile entry missing")
	}
	results, err = mgr.Update(context.Background(), UpdateRequest{})
	if err != nil || len(results) != 2 {
		t.Fatalf("update all = %+v err=%v", results, err)
	}
	lockAfterAll, err := trust.LoadLockfile(env.lockPath)
	if err != nil || len(lockAfterAll.Entries) != 2 {
		t.Fatalf("lockfile after update all = %+v err=%v", lockAfterAll, err)
	}
	names := make([]string, 0, len(results))
	for _, res := range results {
		names = append(names, res.Plugin)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"other", "weather"}) {
		t.Fatalf("update all names = %v", names)
	}
	if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "missing"}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("update missing err = %v, want ErrNotInstalled", err)
	}
}

func TestSameVersionDifferentContentRejected(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("original"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	// 用同一版本号发布不同内容（重新签名），必须拒绝替换。
	manifest := testManifest("weather", "1.0.0", "")
	newWasm := minimalWasm("different")
	entry, err := signEntryForTest(t, env.key, manifest, newWasm)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	writeTestFile(t, filepath.Join(reg.dir, filepath.FromSlash(manifestRef("weather", "1.0.0"))), mustJSONIndent(t, manifest))
	writeTestFile(t, filepath.Join(reg.dir, filepath.FromSlash(artifactRef("weather", "1.0.0", "plugin.wasm"))), newWasm)
	reg.replaceVersion("weather", "1.0.0", func(v *Version) {
		v.ManifestSHA256 = entry.ManifestSHA256
		v.ArtifactSHA256 = entry.ArtifactSHA256
		v.KeyID = entry.KeyID
		v.Signature = entry.Signature
	})
	before := snapshotPaths(t, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
	_, err = mgr.Update(context.Background(), UpdateRequest{Name: "weather"})
	if !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "different") {
		t.Fatalf("same version content replacement err = %v", err)
	}
	assertSnapshotEqual(t, before, ManagedArtifactPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir))
}

func TestListOutdatedDriftAndManualPlugins(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("list-1.0.0"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	reg.addWasm(env.key, "weather", "1.2.0", "", "", minimalWasm("list-1.2.0"))
	list, err := mgr.List(context.Background())
	if err != nil || len(list.Plugins) != 1 {
		t.Fatalf("List = %+v err=%v", list, err)
	}
	entry := list.Plugins[0]
	if entry.Status != "ok" || !entry.Managed || entry.Version != "1.0.0" || entry.ConfigVersion != "1.0.0" || entry.LockfileVersion != "1.0.0" {
		t.Fatalf("list entry = %+v", entry)
	}
	outdated, err := mgr.Outdated(context.Background(), OutdatedRequest{Channel: "stable"})
	if err != nil || len(outdated.Plugins) != 1 {
		t.Fatalf("Outdated = %+v err=%v", outdated, err)
	}
	if outdated.Plugins[0].Status != "outdated" || outdated.Plugins[0].LatestVersion != "1.2.0" || outdated.Plugins[0].LatestSource != "local" {
		t.Fatalf("outdated entry = %+v", outdated.Plugins[0])
	}

	// 配置版本漂移（手工改配置不改 lockfile）。
	raw := readTestFile(t, env.configPath)
	entries := configExternalPlugins(t, env.configPath)
	drifted := entries[0]
	drifted.Version = "9.9.9"
	newCfg, err := editExternalPlugins(raw, "weather", &drifted)
	if err != nil {
		t.Fatalf("edit config: %v", err)
	}
	writeTestFile(t, env.configPath, newCfg)
	list, err = mgr.List(context.Background())
	if err != nil || list.Plugins[0].Status != "drift" || len(list.Plugins[0].Issues) == 0 {
		t.Fatalf("drifted list = %+v err=%v", list, err)
	}
	outdatedDrift, err := mgr.Outdated(context.Background(), OutdatedRequest{Channel: "stable"})
	if err != nil || len(outdatedDrift.Plugins) != 1 || !outdatedDrift.Plugins[0].Drift || len(outdatedDrift.Plugins[0].Issues) == 0 ||
		outdatedDrift.Plugins[0].LockfileVersion != "1.0.0" {
		t.Fatalf("drifted outdated = %+v err=%v", outdatedDrift, err)
	}
	verify, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err == nil || verify.OK || verify.Plugins[0].Status != "fail" {
		t.Fatalf("drifted verify = %+v err=%v", verify, err)
	}
	if strings.Contains(verify.Plugins[0].Error, env.key.privateString()) {
		t.Fatal("verify leaked private key")
	}
	inspection := mgr.Inspect(context.Background())
	if inspection.OK() {
		t.Fatal("Inspect reported drifted plugin healthy")
	}
	outdatedDrift, outdatedErr := mgr.Outdated(context.Background(), OutdatedRequest{Channel: "stable"})
	if outdatedErr != nil || len(outdatedDrift.Plugins) != 1 || !outdatedDrift.Plugins[0].Drift || len(outdatedDrift.Plugins[0].Issues) == 0 {
		t.Fatalf("outdated drift report = %+v err=%v", outdatedDrift, outdatedErr)
	}
	// 恢复配置版本后恢复健康。
	if _, err := editExternalPluginsInto(env.configPath, "weather", &entries[0]); err != nil {
		t.Fatalf("restore config: %v", err)
	}

	// 手工 external_plugins 条目（无包管理器 state）仍可 verify/list。
	manualDir := t.TempDir()
	manualWasm := minimalWasm("manual")
	manualPath := filepath.Join(manualDir, "manual.wasm")
	writeTestFile(t, manualPath, manualWasm)
	manualManifest := testManifest("manual", "0.0.0", "account")
	manualEntry, err := signEntryForTest(t, env.key, manualManifest, manualWasm)
	if err != nil {
		t.Fatalf("sign manual: %v", err)
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	if err := lock.Set(manualEntry); err != nil {
		t.Fatalf("set manual lock: %v", err)
	}
	if err := trust.SaveLockfile(env.lockPath, lock); err != nil {
		t.Fatalf("save lock: %v", err)
	}
	manualCfgEntry := ExternalPlugin{Name: "manual", Path: normalizePathForConfig(manualPath), Version: "0.0.0", Scope: "account"}
	if _, err := editExternalPluginsInto(env.configPath, "manual", &manualCfgEntry); err != nil {
		t.Fatalf("add manual config: %v", err)
	}
	list, err = mgr.List(context.Background())
	if err != nil || len(list.Plugins) != 2 {
		t.Fatalf("list with manual = %+v err=%v", list, err)
	}
	var manualList *ListEntry
	for i := range list.Plugins {
		if list.Plugins[i].Name == "manual" {
			manualList = &list.Plugins[i]
		}
	}
	if manualList == nil || manualList.Managed || manualList.Status != "unmanaged" || manualList.Version != "0.0.0" {
		t.Fatalf("manual list entry = %+v", manualList)
	}
	verify, err = mgr.Verify(context.Background(), VerifyRequest{Name: "manual"})
	if err != nil || !verify.OK || verify.Plugins[0].Managed || verify.Plugins[0].Status != "ok" {
		t.Fatalf("manual verify = %+v err=%v", verify, err)
	}
	// 手工条目的运行期 manifest（scope）与 lockfile 不一致时 list 报告漂移。
	manualDrift := manualCfgEntry
	manualDrift.Scope = "node"
	if _, err := editExternalPluginsInto(env.configPath, "manual", &manualDrift); err != nil {
		t.Fatalf("edit manual scope: %v", err)
	}
	list, err = mgr.List(context.Background())
	if err != nil {
		t.Fatalf("List manual scope drift: %v", err)
	}
	for i := range list.Plugins {
		if list.Plugins[i].Name == "manual" {
			if list.Plugins[i].Status != "drift" || !strings.Contains(strings.Join(list.Plugins[i].Issues, ";"), "manifest hash") {
				t.Fatalf("manual scope drift entry = %+v", list.Plugins[i])
			}
		}
	}
	if _, err := editExternalPluginsInto(env.configPath, "manual", &manualCfgEntry); err != nil {
		t.Fatalf("restore manual scope: %v", err)
	}
	// lockfile 缺失手工条目时 list 也报告漂移。
	lock, err = trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	removeLockEntry(lock, "manual")
	if err := trust.SaveLockfile(env.lockPath, lock); err != nil {
		t.Fatalf("save lock without manual: %v", err)
	}
	list, err = mgr.List(context.Background())
	if err != nil {
		t.Fatalf("List manual missing lock: %v", err)
	}
	for i := range list.Plugins {
		if list.Plugins[i].Name == "manual" {
			if list.Plugins[i].Status != "drift" || !strings.Contains(strings.Join(list.Plugins[i].Issues, ";"), "missing from lockfile") {
				t.Fatalf("manual missing lock entry = %+v", list.Plugins[i])
			}
		}
	}
	// 手工条目不能被包管理器直接覆盖。
	_, err = mgr.Install(context.Background(), InstallRequest{Name: "manual"})
	if !errors.Is(err, ErrManualPlugin) {
		t.Fatalf("install over manual err = %v, want ErrManualPlugin", err)
	}
}

func TestRollbackRestoresArtifactManifestLockfileConfigAndVerify(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("rollback-1.0"))
	mgr := env.manager()
	res, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"})
	if err != nil || res.Version != "1.0.0" {
		t.Fatalf("install = %+v err=%v", res, err)
	}
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("rollback-1.1"))
	artifactPath := ManagedArtifactPath(env.installDir, "weather")
	manifestPath := ManagedManifestPath(env.installDir, "weather")
	v1Artifact := readTestFile(t, artifactPath)
	v1Manifest := readTestFile(t, manifestPath)
	v1ConfigEntry := configExternalPlugins(t, env.configPath)[0]
	lockV1, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	v1LockEntry, _ := lockV1.Entry("weather")

	upd, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"})
	if err != nil || len(upd) != 1 || upd[0].Version != "1.1.0" {
		t.Fatalf("update = %+v err=%v", upd, err)
	}
	if string(readTestFile(t, artifactPath)) == string(v1Artifact) {
		t.Fatal("artifact did not update")
	}

	rb, err := mgr.Rollback(context.Background(), "weather")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rb.Status != "rolled-back" || rb.Version != "1.0.0" || rb.FromVersion != "1.1.0" {
		t.Fatalf("rollback result = %+v", rb)
	}
	assertBytesEqual(t, "rolled back artifact", readTestFile(t, artifactPath), v1Artifact)
	assertBytesEqual(t, "rolled back manifest", readTestFile(t, manifestPath), v1Manifest)
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || entries[0].Version != v1ConfigEntry.Version || entries[0].Path != v1ConfigEntry.Path || entries[0].Scope != v1ConfigEntry.Scope {
		t.Fatalf("rolled back config entry = %+v", entries)
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock after rollback: %v", err)
	}
	lockEntry, ok := lock.Entry("weather")
	if !ok || !lockEntriesEqual(lockEntry, v1LockEntry) {
		t.Fatalf("rolled back lock entry = %+v (want %+v)", lockEntry, v1LockEntry)
	}
	verify, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !verify.OK || verify.Plugins[0].Version != "1.0.0" {
		t.Fatalf("verify after rollback = %+v err=%v", verify, err)
	}

	// 第二次 rollback 回到首次安装前：插件、配置条目与 lockfile 条目移除。
	rb2, err := mgr.Rollback(context.Background(), "weather")
	if err != nil {
		t.Fatalf("second rollback: %v", err)
	}
	if rb2.Status != "rolled-back" || rb2.Version != "" || rb2.FromVersion != "1.0.0" {
		t.Fatalf("second rollback result = %+v", rb2)
	}
	if _, err := os.Stat(artifactPath); !os.IsNotExist(err) {
		t.Fatalf("artifact remains after full rollback: %v", err)
	}
	if len(configExternalPlugins(t, env.configPath)) != 0 {
		t.Fatal("config entry remains after full rollback")
	}
	lock, err = trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	if _, ok := lock.Entry("weather"); ok {
		t.Fatal("lockfile entry remains after full rollback")
	}
	verify, err = mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !verify.OK || len(verify.Plugins) != 0 {
		t.Fatalf("verify after full rollback = %+v err=%v", verify, err)
	}
	if _, err := mgr.Rollback(context.Background(), "weather"); !errors.Is(err, ErrNotInstalled) && !errors.Is(err, ErrNoRollback) {
		t.Fatalf("rollback with no history err = %v", err)
	}
}

func TestRollbackRejectsTamperedSnapshotBackupAndPreservesCurrentState(t *testing.T) {
	for _, kind := range []string{"artifact", "manifest"} {
		t.Run(kind, func(t *testing.T) {
			env := newTestEnv(t)
			reg := env.newRegistry()
			reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("snapshot-1.0"))
			mgr := env.manager()
			if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
				t.Fatalf("install: %v", err)
			}
			reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("snapshot-1.1"))
			if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
				t.Fatalf("update: %v", err)
			}
			state, err := LoadState(env.stateDir)
			if err != nil {
				t.Fatalf("LoadState: %v", err)
			}
			rec, ok := state.activeRecord("weather")
			if !ok || len(rec.History) == 0 {
				t.Fatalf("history missing: %+v", rec)
			}
			snap := rec.History[0]
			backupRel := snap.ArtifactBackup
			if kind == "manifest" {
				backupRel = snap.ManifestBackup
			}
			backupPath := backupAbsPath(env.stateDir, backupRel)
			data := readTestFile(t, backupPath)
			data[len(data)-1] ^= 0x42
			writeTestFile(t, backupPath, data)

			artifactPath := ManagedArtifactPath(env.installDir, "weather")
			paths := []string{artifactPath, ManagedManifestPath(env.installDir, "weather"), env.configPath, env.lockPath, statePath(env.stateDir)}
			before := snapshotPaths(t, paths...)
			_, err = mgr.Rollback(context.Background(), "weather")
			if !errors.Is(err, ErrIntegrity) {
				t.Fatalf("rollback tampered %s backup err = %v, want ErrIntegrity", kind, err)
			}
			if !strings.Contains(err.Error(), "rollback") {
				t.Fatalf("rollback error not actionable: %v", err)
			}
			assertSnapshotEqual(t, before, paths...)
			if _, statErr := os.Stat(journalPath(env.stateDir)); !os.IsNotExist(statErr) {
				t.Fatalf("failed rollback wrote journal: %v", statErr)
			}
			verify, err := mgr.Verify(context.Background(), VerifyRequest{})
			if err != nil || !verify.OK || verify.Plugins[0].Version != "1.1.0" {
				t.Fatalf("verify after rejected rollback = %+v err=%v", verify, err)
			}
		})
	}
}

func TestRemoveAndRollbackRemove(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.0.0", "", "", minimalWasm("remove"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	artifactPath := ManagedArtifactPath(env.installDir, "weather")
	manifestPath := ManagedManifestPath(env.installDir, "weather")
	artifact := readTestFile(t, artifactPath)
	manifest := readTestFile(t, manifestPath)

	removed, err := mgr.Remove(context.Background(), "weather")
	if err != nil || removed.Status != "removed" || removed.FromVersion != "1.0.0" {
		t.Fatalf("remove = %+v err=%v", removed, err)
	}
	if _, err := os.Stat(artifactPath); !os.IsNotExist(err) {
		t.Fatalf("artifact remains after remove: %v", err)
	}
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("manifest remains after remove: %v", err)
	}
	if len(configExternalPlugins(t, env.configPath)) != 0 {
		t.Fatal("config entry remains after remove")
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	if _, ok := lock.Entry("weather"); ok {
		t.Fatal("lock entry remains after remove")
	}
	list, err := mgr.List(context.Background())
	if err != nil || len(list.Plugins) != 0 {
		t.Fatalf("list after remove = %+v err=%v", list, err)
	}
	if _, err := mgr.Remove(context.Background(), "weather"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("second remove err = %v", err)
	}

	rb, err := mgr.Rollback(context.Background(), "weather")
	if err != nil {
		t.Fatalf("rollback remove: %v", err)
	}
	if rb.Version != "1.0.0" || rb.Status != "rolled-back" {
		t.Fatalf("rollback remove result = %+v", rb)
	}
	assertBytesEqual(t, "restored artifact", readTestFile(t, artifactPath), artifact)
	assertBytesEqual(t, "restored manifest", readTestFile(t, manifestPath), manifest)
	entries := configExternalPlugins(t, env.configPath)
	if len(entries) != 1 || entries[0].Name != "weather" {
		t.Fatalf("restored config = %+v", entries)
	}
	verify, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !verify.OK || verify.Plugins[0].Version != "1.0.0" {
		t.Fatalf("verify after rollback remove = %+v err=%v", verify, err)
	}
}

func TestRepeatedCyclesBoundedHistoryBackupsAndLockfile(t *testing.T) {
	env := newTestEnv(t)
	reg := env.newRegistry()
	reg.addWasm(env.key, "weather", "1.1.0", "", "", minimalWasm("cycle-1.1.0"))
	mgr := env.manager()
	if _, err := mgr.Install(context.Background(), InstallRequest{Name: "weather"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	for i := 2; i <= 8; i++ {
		ver := "1." + string(rune('0'+i)) + ".0"
		reg.addWasm(env.key, "weather", ver, "", "", minimalWasm("cycle-"+ver))
		if _, err := mgr.Update(context.Background(), UpdateRequest{Name: "weather"}); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}
	state, err := LoadState(env.stateDir)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	rec, ok := state.activeRecord("weather")
	if !ok {
		t.Fatal("active record missing")
	}
	if len(rec.History) > maxHistorySnapshots {
		t.Fatalf("history grew to %d (limit %d)", len(rec.History), maxHistorySnapshots)
	}
	backups, err := filepath.Glob(filepath.Join(env.stateDir, "backups", "weather", "*"))
	if err != nil {
		t.Fatalf("Glob backups: %v", err)
	}
	if len(backups) > maxHistorySnapshots*2 {
		t.Fatalf("backup files grew to %d: %v", len(backups), backups)
	}
	tmpEntries, _ := os.ReadDir(filepath.Join(env.stateDir, "tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("tmp leftovers: %d", len(tmpEntries))
	}
	entryCount := 0
	for i := range 3 {
		if _, err := mgr.Rollback(context.Background(), "weather"); err != nil {
			t.Fatalf("rollback %d: %v", i, err)
		}
	}
	if _, err := mgr.Rollback(context.Background(), "weather"); !errors.Is(err, ErrNoRollback) {
		t.Fatalf("rollback beyond bounded history err = %v, want ErrNoRollback", err)
	}
	state, err = LoadState(env.stateDir)
	if err != nil {
		t.Fatalf("LoadState after rollbacks: %v", err)
	}
	rec, ok = state.activeRecord("weather")
	if !ok || rec.Data.Version != "1.5.0" || len(rec.History) != 0 {
		t.Fatalf("state after bounded rollbacks = %+v ok=%v", rec, ok)
	}
	verify, err := mgr.Verify(context.Background(), VerifyRequest{})
	if err != nil || !verify.OK || verify.Plugins[0].Version != "1.5.0" {
		t.Fatalf("verify after rollbacks = %+v err=%v", verify, err)
	}
	backups, _ = filepath.Glob(filepath.Join(env.stateDir, "backups", "weather", "*"))
	if len(backups) != 0 {
		t.Fatalf("popped snapshot backups remain: %v", backups)
	}
	lock, err := trust.LoadLockfile(env.lockPath)
	if err != nil {
		t.Fatalf("load lock: %v", err)
	}
	if len(lock.Entries) != 1 {
		t.Fatalf("lock entries = %d, want 1 active plugin entry", len(lock.Entries))
	}
	_ = entryCount
}
