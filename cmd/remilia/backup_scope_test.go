package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func writeForeignNamespaceArchive(t *testing.T, path, account, foreignNS string) {
	t.Helper()
	ctx := context.Background()
	var payload bytes.Buffer
	if err := backup.EncodeStateRecords(ctx, &payload, backup.AccountScope(account), nil, []backup.StateRecord{
		{Namespace: foreignNS, Key: "k", Value: []byte("foreign-value")},
	}); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	data := payload.Bytes()
	comp := backup.Component{
		ID:      account + "/fsm",
		Name:    "fsm",
		Kind:    backup.KindState,
		Account: account,
		Format:  backup.StatePayloadFormat,
		Records: 1,
	}
	manifest := backup.Manifest{
		Format:        backup.Format,
		SchemaVersion: backup.SchemaVersion,
		Source:        backup.SourceInfo{Backend: "file", StateFormat: "state/v1"},
		Accounts:      []string{account},
		Components:    []backup.Component{comp},
	}
	if err := backup.WriteFileAtomic(path, manifest, []backup.ArchiveEntry{{Component: comp, Data: data}}); err != nil {
		t.Fatalf("WriteFileAtomic foreign archive: %v", err)
	}
}

// TestRemiliaBackupVerifyAndRestoreRejectForeignNamespace 是 #535 回归：
// verify 与 restore 在 memory/file/sqlite（Redis 环境变量存在时额外覆盖）
// 目标上都必须拒绝 manifest 未列出的第三方 namespace，返回 scope violation，
// 且在写目标前失败（文件/目录不创建）。
func TestRemiliaBackupVerifyAndRestoreRejectForeignNamespace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	archive := filepath.Join(root, "foreign.rbk")
	writeForeignNamespaceArchive(t, archive, acct, "other/platform/other/fsm")

	t.Run("verify_cli", func(t *testing.T) {
		cfgPath := writeCLIBackupConfig(t, filepath.Join(root, "verify-cfg"), cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
			StateBackend: "file",
		})
		code, out, errOut := execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", cfgPath)
		if code == 0 {
			t.Fatalf("verify archive with unlisted foreign namespace succeeded: %s", out)
		}
		assertContainsFold(t, errOut, "scope violation")
	})

	targets := []string{"memory", "file", "sqlite"}
	for _, backend := range targets {
		t.Run("restore_"+backend, func(t *testing.T) {
			targetRoot := filepath.Join(root, "restore-"+backend)
			opts := cliTestConfigOptions{
				Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
				StateBackend: backend,
			}
			if cleanup := configureRedisTestBackend(t, backend, &opts); cleanup != nil {
				t.Cleanup(cleanup)
			}
			cfgPath := writeCLIBackupConfig(t, targetRoot, opts)
			code, out, errOut := execBackupCLI(t, ctx, "backup", "restore", "--config", cfgPath, "--archive", archive, "--offline")
			if code == 0 {
				t.Fatalf("restore foreign namespace archive into %s succeeded: %s", backend, out)
			}
			assertContainsFold(t, errOut, "scope violation")
			switch backend {
			case "file":
				assertFileAbsent(t, filepath.Join(targetRoot, "account-0-state"))
			case "sqlite":
				assertFileAbsent(t, filepath.Join(targetRoot, "default", "onebot", "10001", "state.db"))
			}
		})
	}

	// Redis 目标：配置 REDIS_URL 时真实执行，未配置时显式跳过（不把跳过记为通过）。
	t.Run("restore_redis", func(t *testing.T) {
		tenant := testutil.UniqueName(t, "scope-")
		acct := tenant + "/onebot/10001"
		redisArchive := filepath.Join(root, "foreign-redis.rbk")
		writeForeignNamespaceArchive(t, redisArchive, acct, "other/platform/other/fsm")
		targetRoot := filepath.Join(root, "restore-redis")
		opts := cliTestConfigOptions{
			Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
			StateBackend: "redis",
		}
		cleanup := configureRedisTestBackend(t, "redis", &opts)
		t.Cleanup(cleanup)
		cfgPath := writeCLIBackupConfig(t, targetRoot, opts)
		code, out, errOut := execBackupCLI(t, ctx, "backup", "restore", "--config", cfgPath, "--archive", redisArchive, "--offline")
		if code == 0 {
			t.Fatalf("restore foreign namespace archive into redis succeeded: %s", out)
		}
		assertContainsFold(t, errOut, "scope violation")
	})
}

// TestRemiliaBackupRestorePlanRejectsForeignNamespaceAllBackends 直接覆盖
// buildRestorePlan 对 memory/file/sqlite/redis 全部后端一致拒绝 scope 外记录，
// 不依赖归档解码阶段的提前校验。
func TestRemiliaBackupRestorePlanRejectsForeignNamespaceAllBackends(t *testing.T) {
	account := "default/onebot/10001"
	cfg := &Config{
		Accounts: []AccountConfig{{Tenant: "default", Platform: "onebot", Account: "10001"}},
	}
	accountKey := cfg.Accounts[0].AccountRef().Key()
	archive := &backup.Archive{
		Components: []backup.DecodedComponent{{
			Component: backup.Component{
				ID: account + "/fsm", Name: "fsm", Kind: backup.KindState, Account: account,
				Format: backup.StatePayloadFormat, Records: 1,
			},
			StateRecords: []backup.StateRecord{{Namespace: "other/platform/other/fsm", Key: "k", Value: []byte("v")}},
		}},
	}
	for _, backend := range []string{"memory", "file", "sqlite", "redis"} {
		t.Run(backend, func(t *testing.T) {
			_, _, _, err := buildRestorePlan(archive, cfg, []string{accountKey}, backend, true)
			if !errors.Is(err, backup.ErrScopeViolation) {
				t.Fatalf("buildRestorePlan(%s) error = %v, want ErrScopeViolation", backend, err)
			}
		})
	}
}

// TestRemiliaBackupCreateRejectsUnscopedNamespace 证明 backup create 不会把
// 不属于当前账号前缀的 state namespace 悄悄写入归档组件（否则归档自身无法通过
// verify/restore 的作用域校验）。
func TestRemiliaBackupCreateRejectsUnscopedNamespace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	stateDir := filepath.Join(root, "src", "account-0-state")
	store, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	if err := store.Put(ctx, "other/platform/other/fsm", "k", []byte("v")); err != nil {
		t.Fatalf("Put unscoped namespace: %v", err)
	}
	archive := filepath.Join(root, "unscoped.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", cfgPath, "--out", archive, "--offline")
	if code == 0 {
		t.Fatalf("backup create with unscoped namespace succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "scope violation")
	assertFileAbsent(t, archive)
}
