package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/control"
)

func TestConfigFileStoreRollbackRestoresBackupPreservesCurrentAndIsIdempotent(t *testing.T) {
	dir, path, initialRaw, initialCfg, store := storeFixture(t)
	nextRaw := storeTestConfig("debug", "new-onebot-token")

	var commitCalls int
	_, err := store.Write(context.Background(), nextRaw, initialCfg, func(prev, next *Config, _ ConfigWriteMeta) error {
		return nil
	})
	if err != nil {
		t.Fatalf("Write next: %v", err)
	}
	assertFileContent(t, path, nextRaw)
	assertFileContent(t, path+".bak", initialRaw)
	beforeMode := fileMode(t, path)
	nextCfg, err := ParseConfig(nextRaw)
	if err != nil {
		t.Fatalf("ParseConfig next: %v", err)
	}

	meta, err := store.Rollback(context.Background(), nextCfg, func(prev, next *Config, raw []byte, meta ConfigWriteMeta) error {
		commitCalls++
		if prev.Accounts[0].OneBot.Token != "new-onebot-token" || next.Accounts[0].OneBot.Token != "old-onebot-token" {
			t.Fatalf("rollback commit context prev=%q next=%q", prev.Accounts[0].OneBot.Token, next.Accounts[0].OneBot.Token)
		}
		if !bytes.Equal(raw, initialRaw) {
			t.Fatalf("rollback commit raw = %q", raw)
		}
		if !containsAll(meta.ChangedSections, "logging", "accounts") ||
			len(meta.HotAppliedSections) != 1 || meta.HotAppliedSections[0] != "logging" ||
			!containsAll(meta.RestartRequired, "accounts") {
			t.Fatalf("rollback meta classification = %+v", meta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if commitCalls != 1 {
		t.Fatalf("commit calls = %d, want 1", commitCalls)
	}
	if meta.Revision != ConfigRevision(initialRaw) || meta.PreviousRevision != ConfigRevision(nextRaw) {
		t.Fatalf("rollback revisions = %q/%q", meta.Revision, meta.PreviousRevision)
	}
	assertFileContent(t, path, initialRaw)
	assertFileContent(t, path+".bak", initialRaw)
	// 回滚前的配置（含坏配置）保存在 .bad 以便人工恢复/审计。
	assertFileContent(t, path+".bad", nextRaw)
	assertNoConfigTempFiles(t, dir)
	if mode := fileMode(t, path); mode != beforeMode {
		t.Fatalf("restored mode = %o, want %o", mode, beforeMode)
	}

	// 重复回滚：目标已与 .bak 一致，不应把 .bad/坏配置换回来，也不覆盖 .bad。
	meta2, err := store.Rollback(context.Background(), initialCfg, func(prev, next *Config, raw []byte, meta ConfigWriteMeta) error {
		commitCalls++
		if !bytes.Equal(raw, initialRaw) || len(meta.ChangedSections) != 0 || len(meta.RestartRequired) != 0 {
			t.Fatalf("repeat rollback meta = %+v raw=%q", meta, raw)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("repeat Rollback: %v", err)
	}
	if commitCalls != 2 || meta2.Revision != ConfigRevision(initialRaw) {
		t.Fatalf("repeat rollback meta = %+v calls=%d", meta2, commitCalls)
	}
	assertFileContent(t, path, initialRaw)
	assertFileContent(t, path+".bad", nextRaw)
	assertNoConfigTempFiles(t, dir)
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func containsAll(values []string, wants ...string) bool {
	for _, want := range wants {
		found := slices.Contains(values, want)
		if !found {
			return false
		}
	}
	return true
}

func TestConfigFileStoreRollbackErrorsPreserveCurrentConfig(t *testing.T) {
	t.Run("missing backup returns NotFound", func(t *testing.T) {
		_, path, initialRaw, initialCfg, store := storeFixture(t)
		_, err := store.Rollback(context.Background(), initialCfg, nil)
		assertOpErrorKind(t, err, control.OpNotFound)
		if !strings.Contains(err.Error(), "backup not found") {
			t.Fatalf("error = %v", err)
		}
		assertFileContent(t, path, initialRaw)
	})

	t.Run("corrupt backup rejected without changing files", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		badBackup := []byte("logging: [unterminated\n")
		if err := os.WriteFile(path+".bak", badBackup, 0o600); err != nil {
			t.Fatalf("WriteFile bak: %v", err)
		}
		_, err := store.Rollback(context.Background(), initialCfg, nil)
		assertOpErrorKind(t, err, control.OpConflict)
		if !strings.Contains(err.Error(), "config backup rejected") ||
			strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("error = %v", err)
		}
		assertFileContent(t, path, initialRaw)
		assertFileContent(t, path+".bak", badBackup)
		if _, statErr := os.Stat(path + ".bad"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("rejected rollback created .bad: %v", statErr)
		}
		assertNoConfigTempFiles(t, dir)
	})

	t.Run("invalid backup validation error redacts secrets", func(t *testing.T) {
		_, path, initialRaw, initialCfg, store := storeFixture(t)
		invalidBackup := []byte("logging:\n  level: verbose\naccounts:\n  - account: \"10001\"\n    onebot: {listen: \"127.0.0.1:8080\", token: BACKUP-SECRET-SENTINEL}\n")
		if err := os.WriteFile(path+".bak", invalidBackup, 0o600); err != nil {
			t.Fatalf("WriteFile bak: %v", err)
		}
		_, err := store.Rollback(context.Background(), initialCfg, nil)
		assertOpErrorKind(t, err, control.OpConflict)
		if !strings.Contains(err.Error(), "config backup rejected") || strings.Contains(err.Error(), "BACKUP-SECRET-SENTINEL") {
			t.Fatalf("error leaked or wrong: %v", err)
		}
		assertFileContent(t, path, initialRaw)
		assertNoConfigTempFiles(t, fileDir(path))
	})

	t.Run("stale expected revision conflicts", func(t *testing.T) {
		_, path, initialRaw, initialCfg, store := storeFixture(t)
		if err := os.WriteFile(path+".bak", initialRaw, 0o600); err != nil {
			t.Fatalf("WriteFile bak: %v", err)
		}
		store.ExpectedRevision = strings.Repeat("0", 64)
		_, err := store.Rollback(context.Background(), initialCfg, nil)
		if !control.IsRevisionConflict(err) {
			t.Fatalf("error = %v, want revision conflict", err)
		}
		assertFileContent(t, path, initialRaw)
		if _, statErr := os.Stat(path + ".bad"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("conflict rollback created .bad: %v", statErr)
		}
	})

	t.Run("commit failure rolls back target and cleans recovery copy", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		nextRaw := storeTestConfig("debug", "new-onebot-token")
		if _, err := store.Write(context.Background(), nextRaw, initialCfg, nil); err != nil {
			t.Fatalf("Write next: %v", err)
		}
		nextCfg, err := ParseConfig(nextRaw)
		if err != nil {
			t.Fatalf("ParseConfig next: %v", err)
		}
		_, err = store.Rollback(context.Background(), nextCfg, func(*Config, *Config, []byte, ConfigWriteMeta) error {
			return errors.New("injected apply failure with new-onebot-token")
		})
		assertOpErrorKind(t, err, control.OpConflict)
		if strings.Contains(err.Error(), "new-onebot-token") || !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("commit error not redacted: %v", err)
		}
		assertFileContent(t, path, nextRaw)
		assertFileContent(t, path+".bak", initialRaw)
		if _, statErr := os.Stat(path + ".bad"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("failed rollback left .bad: %v", statErr)
		}
		assertNoConfigTempFiles(t, dir)
	})

	t.Run("io failure during restore is typed internal and cleans up", func(t *testing.T) {
		dir, path, initialRaw, initialCfg, store := storeFixture(t)
		nextRaw := storeTestConfig("debug", "new-onebot-token")
		if _, err := store.Write(context.Background(), nextRaw, initialCfg, nil); err != nil {
			t.Fatalf("Write next: %v", err)
		}
		nextCfg, err := ParseConfig(nextRaw)
		if err != nil {
			t.Fatalf("ParseConfig next: %v", err)
		}
		store.Ops = ConfigWriteOps{
			WriteTemp: func(dir, pattern string, data []byte, mode os.FileMode) (string, error) {
				return "", errors.New("disk full with new-onebot-token")
			},
		}
		_, err = store.Rollback(context.Background(), nextCfg, nil)
		assertOpErrorKind(t, err, control.OpInternal)
		if strings.Contains(err.Error(), "new-onebot-token") || !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("io error not redacted: %v", err)
		}
		assertFileContent(t, path, nextRaw)
		assertFileContent(t, path+".bak", initialRaw)
		if _, statErr := os.Stat(path + ".bad"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("io failure left .bad: %v", statErr)
		}
		assertNoConfigTempFiles(t, dir)
	})
}

func fileDir(path string) string {
	index := strings.LastIndexAny(path, `/\`)
	if index < 0 {
		return "."
	}
	return path[:index]
}
