package app

// Regression tests for #918: ConfigFileStore must preserve the existing .bak
// and target byte-for-byte on failed/canceled writes and only publish the new
// backup after target replacement and commit succeed.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

type configStore918Fixture struct {
	dir        string
	path       string
	backupPath string
	v1         []byte
	v2         []byte
	v3         []byte
	cfgV2      *Config
	store      *ConfigFileStore
}

// newConfigStore918Fixture establishes the reproduced state after a successful
// v1 -> v2 write: target=v2, previous backup=v1.
func newConfigStore918Fixture(t *testing.T) configStore918Fixture {
	t.Helper()
	dir, path, v1, cfgV1, store := storeFixture(t)
	v2 := storeTestConfig("debug", "token-v2")
	v3 := storeTestConfig("warn", "token-v3")

	var sawBackupDuringCommit bool
	if _, err := store.Write(context.Background(), v2, cfgV1, func(_, _ *Config, _ ConfigWriteMeta) error {
		_, statErr := os.Stat(path + ".bak")
		sawBackupDuringCommit = statErr == nil
		return nil
	}); err != nil {
		t.Fatalf("initial v2 Write: %v", err)
	}
	if sawBackupDuringCommit {
		t.Fatal("new .bak was published before commit succeeded")
	}
	assertFileContent(t, path, v2)
	assertFileContent(t, path+".bak", v1)
	assertNoConfigTempFiles(t, dir)
	cfgV2, err := ParseConfig(v2)
	if err != nil {
		t.Fatalf("ParseConfig v2: %v", err)
	}
	return configStore918Fixture{
		dir:        dir,
		path:       path,
		backupPath: path + ".bak",
		v1:         v1,
		v2:         v2,
		v3:         v3,
		cfgV2:      cfgV2,
		store:      store,
	}
}

func assertSnapshot918(t *testing.T, fx configStore918Fixture, wantTarget, wantBackup []byte) {
	t.Helper()
	assertFileContent(t, fx.path, wantTarget)
	assertFileContent(t, fx.backupPath, wantBackup)
	assertNoConfigTempFiles(t, fx.dir)
	if _, statErr := os.Stat(fx.path + ".bad"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed write left .bad: %v", statErr)
	}
}

func TestConfigFileStore918CommitFailurePreservesPreviousBackupAndRollbackPoint(t *testing.T) {
	fx := newConfigStore918Fixture(t)

	var commitCalls int
	_, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, func(_, _ *Config, _ ConfigWriteMeta) error {
		commitCalls++
		// 新配置已替换目标，但旧 .bak 在 commit 成功前必须保持原样。
		assertFileContent(t, fx.path, fx.v3)
		assertFileContent(t, fx.backupPath, fx.v1)
		return errors.New("injected commit failure with token-v3")
	})
	if err == nil {
		t.Fatal("commit failure should fail")
	}
	assertOpErrorKind(t, err, control.OpConflict)
	if commitCalls != 1 {
		t.Fatalf("commit calls = %d, want 1", commitCalls)
	}
	if strings.Contains(err.Error(), "token-v3") || strings.Contains(err.Error(), "new-onebot-token") {
		t.Fatalf("commit error leaked secret: %v", err)
	}
	assertSnapshot918(t, fx, fx.v2, fx.v1)

	// 重复失败保持幂等：target 与 .bak 仍为 v2/v1。
	if _, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, func(_, _ *Config, _ ConfigWriteMeta) error {
		return context.Canceled
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("second failed Write error = %v, want context.Canceled", err)
	}
	assertSnapshot918(t, fx, fx.v2, fx.v1)

	// v1 回滚点仍有效：回滚端点不是 no-op，而是恢复 v1 并保存 v2 到 .bad。
	meta, err := fx.store.Rollback(context.Background(), fx.cfgV2, nil)
	if err != nil {
		t.Fatalf("Rollback after failed v3: %v", err)
	}
	if meta.Revision != ConfigRevision(fx.v1) {
		t.Fatalf("rollback revision = %q, want v1 revision %q", meta.Revision, ConfigRevision(fx.v1))
	}
	assertFileContent(t, fx.path, fx.v1)
	assertFileContent(t, fx.backupPath, fx.v1)
	assertFileContent(t, fx.path+".bad", fx.v2)
	assertNoConfigTempFiles(t, fx.dir)
}

func TestConfigWriteControl918EnvValueAndFailedWritePreservesBackup(t *testing.T) {
	const (
		envName    = "REMILIA918_CONTROL_TOKEN"
		envValue   = "group #ops\ninjected: true"
		ownerToken = "owner-token-918"
	)
	t.Setenv(envName, envValue)
	dir, path, v1, cfg1, store := storeFixture(t)
	v2 := []byte("logging:\n  level: debug\n  format: text\naccounts:\n  - tenant: default\n    platform: onebot\n    account: \"10001\"\n    onebot:\n      listen: \"127.0.0.1:8080\"\n      token: ${" + envName + "}\n")
	v3 := storeTestConfig("warn", "token-v3")

	var failCommit atomic.Bool
	var current = cfg1
	writeCallback := func(ctx context.Context, raw []byte) (control.ConfigWriteResult, error) {
		meta, err := store.Write(ctx, raw, current, func(_, next *Config, _ ConfigWriteMeta) error {
			if failCommit.Load() {
				return errors.New("injected apply failure")
			}
			current = next
			return nil
		})
		result := control.ConfigWriteResult{
			ChangedSections: meta.ChangedSections,
			AppliedSections: meta.HotAppliedSections,
			RestartRequired: meta.RestartRequired,
			Changes:         meta.Changes,
			Status:          control.ReloadStatus{RestartRequired: meta.RestartRequired},
		}
		if err != nil {
			return result, err
		}
		result.Persisted = true
		result.Applied = true
		return result, nil
	}
	server, err := control.New(control.Config{
		Node:        "node-config-918",
		Addr:        "127.0.0.1:0",
		Tokens:      []control.TokenRule{{Name: "owner", Token: ownerToken, Role: control.RoleOwner}},
		Audit:       func(control.AuditEvent) {},
		ConfigWrite: writeCallback,
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
	})
	base := "http://" + server.Addr()

	status, raw, _ := e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "", string(v2))
	if status != http.StatusOK {
		t.Fatalf("control write with env metacharacters = %d %s", status, raw)
	}
	if bytes.Contains(raw, []byte("injected: true")) || bytes.Contains(raw, []byte("group #ops")) {
		t.Fatalf("control response leaked expanded env value: %s", raw)
	}
	assertFileContent(t, path, v2)
	assertFileContent(t, path+".bak", v1)
	parsed, err := ParseConfig(v2)
	if err != nil {
		t.Fatalf("ParseConfig persisted v2: %v", err)
	}
	if got := parsed.Accounts[0].OneBot.Token; got != envValue {
		t.Fatalf("persisted token = %q, want %q", got, envValue)
	}

	failCommit.Store(true)
	status, raw, _ = e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "", string(v3))
	if status != http.StatusConflict {
		t.Fatalf("failed control write = %d %s", status, raw)
	}
	assertFileContent(t, path, v2)
	assertFileContent(t, path+".bak", v1)
	assertNoConfigTempFiles(t, dir)

	failCommit.Store(false)
	status, raw, _ = e2eBodyRequest(t, http.MethodPut, base+"/api/v1/config", ownerToken, "", string(v3))
	if status != http.StatusOK {
		t.Fatalf("retry control write = %d %s", status, raw)
	}
	assertFileContent(t, path, v3)
	assertFileContent(t, path+".bak", v2)
	assertNoConfigTempFiles(t, dir)
}

func TestConfigFileStore918SuccessfulWritePublishesBackupAfterCommit(t *testing.T) {
	fx := newConfigStore918Fixture(t)

	var commitCalls int
	if _, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, func(_, _ *Config, _ ConfigWriteMeta) error {
		commitCalls++
		assertFileContent(t, fx.path, fx.v3)
		assertFileContent(t, fx.backupPath, fx.v1)
		return nil
	}); err != nil {
		t.Fatalf("v3 Write: %v", err)
	}
	if commitCalls != 1 {
		t.Fatalf("commit calls = %d, want 1", commitCalls)
	}
	assertFileContent(t, fx.path, fx.v3)
	assertFileContent(t, fx.backupPath, fx.v2)
	assertNoConfigTempFiles(t, fx.dir)
}

func TestConfigFileStore918FaultInjectionPreservesPreviousBackup(t *testing.T) {
	t.Run("target rename failure", func(t *testing.T) {
		fx := newConfigStore918Fixture(t)
		var renameCalls int
		fx.store.Ops = ConfigWriteOps{
			Rename: func(oldPath, newPath string) error {
				if newPath == fx.path {
					renameCalls++
					if renameCalls == 1 {
						return errors.New("injected target rename failure")
					}
				}
				return os.Rename(oldPath, newPath)
			},
		}
		_, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, func(_, _ *Config, _ ConfigWriteMeta) error {
			t.Fatal("commit must not run after target rename failure")
			return nil
		})
		if err == nil {
			t.Fatal("target rename failure should fail")
		}
		assertOpErrorKind(t, err, control.OpInternal)
		if !strings.Contains(err.Error(), "injected target rename failure") {
			t.Fatalf("error = %v", err)
		}
		assertSnapshot918(t, fx, fx.v2, fx.v1)

		// 清除故障后重试成功：target=v3，.bak 更新为 v2。
		fx.store.Ops = ConfigWriteOps{}
		if _, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, nil); err != nil {
			t.Fatalf("retry Write: %v", err)
		}
		assertFileContent(t, fx.path, fx.v3)
		assertFileContent(t, fx.backupPath, fx.v2)
		assertNoConfigTempFiles(t, fx.dir)
	})

	t.Run("disk full replacing target leaves staged backup discarded", func(t *testing.T) {
		fx := newConfigStore918Fixture(t)
		fx.store.Ops = ConfigWriteOps{
			WriteTemp: func(dir, pattern string, data []byte, mode os.FileMode) (string, error) {
				if strings.Contains(pattern, ".bak.tmp-") {
					return defaultConfigWriteTemp(dir, pattern, data, mode)
				}
				return "", errors.New("injected disk full replacing target")
			},
		}
		_, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, nil)
		if err == nil {
			t.Fatal("disk full should fail")
		}
		assertOpErrorKind(t, err, control.OpInternal)
		if !strings.Contains(err.Error(), "injected disk full") {
			t.Fatalf("error = %v", err)
		}
		assertSnapshot918(t, fx, fx.v2, fx.v1)
	})

	t.Run("cancellation before target replace", func(t *testing.T) {
		fx := newConfigStore918Fixture(t)
		fx.store.Ops = ConfigWriteOps{
			BeforeRename: func(_ string, target string) error {
				if target == fx.path {
					return context.Canceled
				}
				return nil
			},
		}
		_, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		assertSnapshot918(t, fx, fx.v2, fx.v1)
	})

	t.Run("cancellation after target replace rolls back both files", func(t *testing.T) {
		fx := newConfigStore918Fixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fx.store.Ops = ConfigWriteOps{
			Rename: func(oldPath, newPath string) error {
				if err := os.Rename(oldPath, newPath); err != nil {
					return err
				}
				if newPath == fx.path {
					cancel()
				}
				return nil
			},
		}
		var commitCalled bool
		_, err := fx.store.Write(ctx, fx.v3, fx.cfgV2, func(_, _ *Config, _ ConfigWriteMeta) error {
			commitCalled = true
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if commitCalled {
			t.Fatal("commit called after cancellation")
		}
		assertSnapshot918(t, fx, fx.v2, fx.v1)
	})

	t.Run("cancellation during backup staging leaves backup untouched", func(t *testing.T) {
		fx := newConfigStore918Fixture(t)
		fx.store.Ops = ConfigWriteOps{
			BeforeRename: func(_ string, target string) error {
				if target == fx.backupPath {
					return context.Canceled
				}
				return nil
			},
		}
		_, err := fx.store.Write(context.Background(), fx.v3, fx.cfgV2, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		assertSnapshot918(t, fx, fx.v2, fx.v1)
	})
}
