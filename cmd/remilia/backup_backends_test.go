package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
)

// TestRemiliaBackupCreateRestoreAcrossBackends 覆盖 file/sqlite/Redis 之间的
// 备份创建与恢复（Redis 需要 REDIS_URL，未配置时显式跳过）。
func TestRemiliaBackupCreateRestoreAcrossBackends(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	// 使用唯一账号 key 避免共享 Redis 上的跨测试冲突。
	uniqueTenant := testutil.UniqueName(t, "acct-")
	acctKey := uniqueTenant + "/onebot/10001"
	targets := []string{"file", "sqlite"}
	if os.Getenv("REDIS_URL") != "" {
		targets = append(targets, "redis")
	} else {
		t.Log("REDIS_URL not set; Redis backup/restore backend pair skipped (explicit local skip)")
	}
	for _, srcBackend := range targets {
		for _, dstBackend := range targets {
			t.Run(srcBackend+"-to-"+dstBackend, func(t *testing.T) {
				subRoot := filepath.Join(root, srcBackend+"-"+dstBackend)
				srcOpts := cliTestConfigOptions{
					Accounts:     []cliTestAccount{{Tenant: uniqueTenant, Platform: "onebot", Account: "10001"}},
					StateBackend: srcBackend,
				}
				if srcCleanup := configureRedisTestBackend(t, srcBackend, &srcOpts); srcCleanup != nil {
					t.Cleanup(srcCleanup)
				}
				srcCfgPath := writeCLIBackupConfig(t, filepath.Join(subRoot, "src"), srcOpts)
				seedCLIAccountEntries(t, srcCfgPath, acctKey, []cliSeedEntry{
					{Namespace: "fsm", Key: "会话", Value: []byte("值"), TTL: time.Hour},
					{Namespace: "permission", Key: "user:1", Value: []byte("owner")},
					{Namespace: "misc", Key: "empty", Value: nil},
				})
				archive := filepath.Join(subRoot, "backup.rbk")
				code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfgPath, "--out", archive, "--offline")
				assertCode(t, code, 0, out, errOut)
				manifest, err := backup.InspectFile(archive)
				if err != nil {
					t.Fatalf("InspectFile: %v", err)
				}
				if manifest.Source.Backend != srcBackend {
					t.Fatalf("manifest source backend = %q, want %q", manifest.Source.Backend, srcBackend)
				}

				dstOpts := cliTestConfigOptions{
					Accounts:     []cliTestAccount{{Tenant: uniqueTenant, Platform: "onebot", Account: "10001"}},
					StateBackend: dstBackend,
				}
				if dstCleanup := configureRedisTestBackend(t, dstBackend, &dstOpts); dstCleanup != nil {
					t.Cleanup(dstCleanup)
				}
				dstCfgPath := writeCLIBackupConfig(t, filepath.Join(subRoot, "dst"), dstOpts)
				if srcBackend == "redis" && dstBackend == "redis" {
					// 源与目标共用同一 Redis 实例及默认 state: 前缀时，先清空该账号源键，
					// 模拟恢复到独立空目标（否则目标已有源数据会按语义拒绝非空恢复）。
					clearRedisTestAccountKeys(t, dstOpts)
				}
				code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfgPath, "--archive", archive, "--offline")
				assertCode(t, code, 0, out, errOut)
				assertContainsFold(t, out, "doctor=pass")
				for _, check := range []struct {
					namespace, key, want string
				}{
					{"fsm", "会话", "值"},
					{"permission", "user:1", "owner"},
				} {
					got, err := getCLIAccountValue(t, dstCfgPath, acctKey, check.namespace, check.key)
					if err != nil || string(got) != check.want {
						t.Fatalf("restored %s/%s = (%q, %v), want %q", check.namespace, check.key, got, err, check.want)
					}
				}
				got, err := getCLIAccountValue(t, dstCfgPath, acctKey, "misc", "empty")
				if err != nil || got == nil || len(got) != 0 {
					t.Fatalf("restored empty = (%#v, %v), want non-nil empty", got, err)
				}
				entries := snapshotCLIAccountRaw(t, dstCfgPath, acctKey)
				foundTTL := false
				for _, entry := range entries {
					if entry.Key == "会话" && entry.ExpiresAt != nil && entry.ExpiresAt.After(time.Now()) {
						foundTTL = true
					}
				}
				if !foundTTL {
					t.Fatalf("restored TTL missing after %s->%s: %+v", srcBackend, dstBackend, entries)
				}
			})
		}
	}
}

func clearRedisTestAccountKeys(t *testing.T, opts cliTestConfigOptions) {
	t.Helper()
	info := cliRedisFromEnv(t)
	opt, err := redis.ParseURL(info.Raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pattern := "state:*" + opts.Accounts[0].Tenant + "*"
	iter := client.Scan(ctx, 0, pattern, 128).Iterator()
	var keys []string
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("scan Redis test keys: %v", err)
	}
	if len(keys) > 0 {
		if err := client.Del(ctx, keys...).Err(); err != nil {
			t.Fatalf("clear Redis test keys: %v", err)
		}
	}
}
func TestRemiliaBackupRestoreIntoMemoryBackendTransient(t *testing.T) {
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
	dstCfg := writeCLIBackupConfig(t, filepath.Join(root, "dst-memory"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "memory",
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "restored archive=")
	assertContainsFold(t, out, "doctor=pass")
}

func configureRedisTestBackend(t *testing.T, backend string, opts *cliTestConfigOptions) func() {
	t.Helper()
	if backend != "redis" {
		return nil
	}
	info := cliRedisFromEnv(t)
	opts.StateAddr = info.Addr
	opts.LeaseUsername = info.Username
	opts.LeasePassword = info.Password
	opt, err := redis.ParseURL(info.Raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// 清理本测试唯一账号命名空间下的所有 state: 键。
		iter := client.Scan(ctx, 0, "state:*"+opts.Accounts[0].Tenant+"*", 128).Iterator()
		var keys []string
		for key := range iter.Vals(ctx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	}
	return cleanup
}
