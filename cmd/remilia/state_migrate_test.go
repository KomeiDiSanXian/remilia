package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
)

func TestRemiliaStateMigrateCLIFileToSQLiteDryRunIdempotentAndConflicts(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{
		{Namespace: "fsm", Key: "会话", Value: []byte("session-value"), TTL: time.Hour},
		{Namespace: "fsm", Key: "empty", Value: nil},
		{Namespace: "permission", Key: "user:1", Value: []byte(`["owner"]`)},
		{Namespace: "jobs", Key: "job:1", Value: []byte(`{"state":"pending"}`)},
		{Namespace: "acl", Key: "user:2", Value: []byte(`{"deny":true}`)},
		{Namespace: "welcome", Key: "global:message", Value: []byte("欢迎")},
	})
	sourceEntries := snapshotCLIAccountRaw(t, srcCfgPath, acct)
	sourceChecksum := state.ChecksumEntries(sourceEntries)

	dstRoot := filepath.Join(root, "dst")
	dstDBPath := filepath.Join(dstRoot, "default", "onebot", "10001", "state.db")
	// dry-run 不创建缺失目标。
	code, out, errOut := execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline", "--dry-run")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "dry-run")
	assertContainsFold(t, out, "would_write=6")
	assertFileAbsent(t, dstDBPath)

	// 实际迁移：数量/校验和验证 + post-migrate doctor。
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "migrated account=")
	assertContainsFold(t, out, "verified=true")
	assertContainsFold(t, out, "post-migrate doctor:")
	assertContainsFold(t, out, "fail=0")
	if _, err := os.Stat(dstDBPath); err != nil {
		t.Fatalf("destination sqlite not created: %v", err)
	}
	srcCfg := loadCLITestConfig(t, srcCfgPath)
	ac := cliAccountByKey(t, srcCfg, acct)
	openDest := func() state.Store {
		store, closeStore, err := app.OpenStateStore(ctx, srcCfg, ac, app.StateBackendSpec{Backend: "sqlite", Dir: dstDBPath})
		if err != nil {
			t.Fatalf("open destination sqlite: %v", err)
		}
		t.Cleanup(func() { _ = closeStore() })
		return store
	}
	dst := openDest()
	destEntries, err := state.SnapshotAll(ctx, dst)
	if err != nil {
		t.Fatalf("snapshot destination: %v", err)
	}
	if len(destEntries) != len(sourceEntries) || state.ChecksumEntries(destEntries) != sourceChecksum {
		t.Fatalf("destination entries mismatch: count=%d checksum=%s want count=%d checksum=%s",
			len(destEntries), state.ChecksumEntries(destEntries), len(sourceEntries), sourceChecksum)
	}
	expiringSeen := false
	for _, entry := range destEntries {
		if entry.Key == "会话" {
			if entry.ExpiresAt == nil || !entry.ExpiresAt.After(time.Now()) {
				t.Fatalf("migrated TTL missing: %+v", entry)
			}
			expiringSeen = true
		}
		if entry.Key == "empty" && (entry.Value == nil || len(entry.Value) != 0) {
			t.Fatalf("migrated empty value = %#v", entry.Value)
		}
	}
	if !expiringSeen {
		t.Fatal("migrated TTL key not found")
	}

	// 幂等重跑：already-migrated，不修改目标。
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "already-migrated")

	// 目标 CAS/DeleteIf 语义：在幂等重跑之后验证（会修改目标）。
	if ok, err := dst.CAS(ctx, acct+"/permission", "user:1", []byte(`["admin"]`), []byte("x")); err != nil || ok {
		t.Fatalf("destination CAS mismatch = (%v, %v), want false,nil", ok, err)
	}
	if ok, err := dst.CAS(ctx, acct+"/permission", "user:1", []byte(`["owner"]`), []byte(`["admin"]`)); err != nil || !ok {
		t.Fatalf("destination CAS = (%v, %v), want true,nil", ok, err)
	}
	if ok, err := state.DeleteIf(ctx, dst, acct+"/acl", "user:2", []byte(`{"deny":true}`)); err != nil || !ok {
		t.Fatalf("destination DeleteIf = (%v, %v), want true,nil", ok, err)
	}

	// 目标冲突：同键不同值必须失败、报告冲突且不覆盖目标/不丢弃源。
	conflictRoot := filepath.Join(root, "conflict-dst")
	conflictDB := filepath.Join(conflictRoot, "default", "onebot", "10001", "state.db")
	pre, closePre, err := app.OpenStateStore(ctx, srcCfg, ac, app.StateBackendSpec{Backend: "sqlite", Dir: conflictDB})
	if err != nil {
		t.Fatalf("open conflict target: %v", err)
	}
	if err := pre.Put(ctx, acct+"/welcome", "global:message", []byte("conflict-old")); err != nil {
		t.Fatalf("seed conflict target: %v", err)
	}
	if err := closePre(); err != nil {
		t.Fatalf("close conflict target: %v", err)
	}
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", conflictRoot, "--offline")
	if code == 0 {
		t.Fatalf("migrate into conflicted destination succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "conflict")
	pre2, closePre2, err := app.OpenStateStore(ctx, srcCfg, ac, app.StateBackendSpec{Backend: "sqlite", Dir: conflictDB})
	if err != nil {
		t.Fatalf("reopen conflict target: %v", err)
	}
	got, getErr := pre2.Get(ctx, acct+"/welcome", "global:message")
	closeErr := closePre2()
	if getErr != nil || string(got) != "conflict-old" {
		t.Fatalf("conflicted destination changed: (%q, %v)", got, getErr)
	}
	if closeErr != nil {
		t.Fatalf("close conflict target: %v", closeErr)
	}
	if after := snapshotCLIAccountRaw(t, srcCfgPath, acct); state.ChecksumEntries(after) != state.ChecksumEntries(sourceEntries) {
		t.Fatal("source data changed by failed migration")
	}
	// dry-run 也报告冲突。
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", conflictRoot, "--offline", "--dry-run")
	if code == 0 {
		t.Fatalf("dry-run conflicted migrate succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "conflict")

	// 参数校验/目标存储错误：干净失败，不破坏源。
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath, "--offline")
	assertCode(t, code, 2, out, errOut)
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath, "--to-backend", "bogus", "--offline")
	assertCode(t, code, 2, out, errOut)
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath, "--to-backend", "sqlite", "--to-dir", dstRoot, "--offline", "--lease-protected")
	assertCode(t, code, 2, out, errOut)
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", blocker, "--offline")
	if code == 0 {
		t.Fatalf("migrate into blocked target succeeded: %s", out)
	}
	if after := snapshotCLIAccountRaw(t, srcCfgPath, acct); state.ChecksumEntries(after) != state.ChecksumEntries(sourceEntries) {
		t.Fatal("source changed after destination store error")
	}
}

func TestRemiliaStateMigrateCLIRedisRoundTripEnvGated(t *testing.T) {
	info := cliRedisFromEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{
		{Namespace: "fsm", Key: "k-键", Value: []byte("v"), TTL: time.Hour},
		{Namespace: "misc", Key: "empty", Value: nil},
		{Namespace: "permission", Key: "user:1", Value: []byte("owner")},
	})
	sourceEntries := snapshotCLIAccountRaw(t, srcCfgPath, acct)
	sourceChecksum := state.ChecksumEntries(sourceEntries)

	opt, err := redis.ParseURL(info.Raw)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	prefix := "cli-migrate-" + testutil.UniqueName(t, "") + ":"
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		iter := client.Scan(cleanupCtx, 0, escapeRedisGlob(prefix)+"*", 128).Iterator()
		var keys []string
		for key := range iter.Vals(cleanupCtx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(cleanupCtx, keys...).Err()
		}
	})
	argsToRedis := []string{"state", "migrate", "--config", srcCfgPath,
		"--to-backend", "redis", "--to-addr", info.Addr, "--to-prefix", prefix}
	if info.Username != "" {
		argsToRedis = append(argsToRedis, "--to-username", info.Username)
	}
	if info.Password != "" {
		argsToRedis = append(argsToRedis, "--to-password", info.Password)
	}
	argsToRedis = append(argsToRedis, "--offline")
	code, out, errOut := execStateCLI(t, ctx, argsToRedis...)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "verified=true")
	redisStore, err := redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
	if err != nil {
		t.Fatalf("open redis dest: %v", err)
	}
	destEntries, err := state.SnapshotAll(ctx, redisStore)
	if err != nil {
		t.Fatalf("snapshot redis dest: %v", err)
	}
	if len(destEntries) != len(sourceEntries) || state.ChecksumEntries(destEntries) != sourceChecksum {
		t.Fatalf("redis dest mismatch: count=%d checksum=%s want %d/%s",
			len(destEntries), state.ChecksumEntries(destEntries), len(sourceEntries), sourceChecksum)
	}
	// 幂等重跑。
	code, out, errOut = execStateCLI(t, ctx, argsToRedis...)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "already-migrated")

	// Redis -> file 反向迁移（同一批数据到新的目录）验证跨后端对等。
	fileRoot := filepath.Join(root, "redis-to-file")
	argsToFile := []string{"state", "migrate", "--config", srcCfgPath,
		"--from-backend", "redis", "--from-addr", info.Addr, "--from-prefix", prefix}
	if info.Username != "" {
		argsToFile = append(argsToFile, "--from-username", info.Username)
	}
	if info.Password != "" {
		argsToFile = append(argsToFile, "--from-password", info.Password)
	}
	argsToFile = append(argsToFile,
		"--to-backend", "file", "--to-dir", fileRoot, "--offline")
	code, out, errOut = execStateCLI(t, ctx, argsToFile...)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "verified=true")
	targetStateDir := filepath.Join(fileRoot, "default", "onebot", "10001", "state")
	fileStore, closeFile, err := app.OpenStateStore(ctx, loadCLITestConfig(t, srcCfgPath), cliAccountByKey(t, loadCLITestConfig(t, srcCfgPath), acct),
		app.StateBackendSpec{Backend: "file", Dir: targetStateDir})
	if err != nil {
		t.Fatalf("open file dest: %v", err)
	}
	fileEntries, snapErr := state.SnapshotAll(ctx, fileStore)
	closeErr := closeFile()
	if snapErr != nil || closeErr != nil {
		t.Fatalf("snapshot file dest: snap=%v close=%v", snapErr, closeErr)
	}
	if state.ChecksumEntries(fileEntries) != sourceChecksum {
		t.Fatalf("file reverse migration checksum = %s, want %s", state.ChecksumEntries(fileEntries), sourceChecksum)
	}
	// 源数据未被改变。
	if after := snapshotCLIAccountRaw(t, srcCfgPath, acct); state.ChecksumEntries(after) != sourceChecksum {
		t.Fatal("source changed by redis round trip")
	}
}

func TestRemiliaStateMigrateCLICorruptSourcePreservesDestination(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	acct := "default/onebot/10001"
	srcCfgPath := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
	})
	seedCLIAccountEntries(t, srcCfgPath, acct, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("v")}})
	// 在源 state 目录写入无法解析的快照文件，模拟源存储损坏。
	srcStateDir := filepath.Join(root, "src", "account-0-state")
	if err := os.WriteFile(filepath.Join(srcStateDir, "broken.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstRoot := filepath.Join(root, "dst")
	code, out, _ := execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	if code == 0 {
		t.Fatalf("migrate corrupt source succeeded: %s", out)
	}
	assertFileAbsent(t, filepath.Join(dstRoot, "default", "onebot", "10001", "state.db"))
}

func escapeRedisGlob(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', ']', '\\':
			b = append(b, '\\')
		}
		b = append(b, s[i])
	}
	return string(b)
}
