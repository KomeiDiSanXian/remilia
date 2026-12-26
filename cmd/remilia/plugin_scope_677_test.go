package main

// 回归 #677：对应缺陷的确定性回归测试。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/redisstore"
)

func seedPluginScope(t *testing.T, cfgPath, nodeID string, nodeEntries, clusterEntries []cliSeedEntry) {
	t.Helper()
	ctx := context.Background()
	cfg := loadCLITestConfig(t, cfgPath)
	nodeStore, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, cfg, nodeID)
	if err != nil {
		t.Fatalf("OpenPluginStateStores: %v", err)
	}
	put := func(store state.Store, entries []cliSeedEntry) {
		for _, entry := range entries {
			var opts []state.Opt
			if entry.TTL > 0 {
				opts = append(opts, state.WithTTL(entry.TTL))
			}
			if err := store.Put(ctx, entry.Namespace, entry.Key, entry.Value, opts...); err != nil {
				_ = closeFn()
				t.Fatalf("seed plugin scope %s/%s: %v", entry.Namespace, entry.Key, err)
			}
		}
	}
	put(nodeStore, nodeEntries)
	put(clusterStore, clusterEntries)
	if err := closeFn(); err != nil {
		t.Fatalf("close plugin scope: %v", err)
	}
}

func seedClusterSchedulerJob(t *testing.T, cfgPath, nodeID, name string) time.Time {
	t.Helper()
	ctx := context.Background()
	cfg := loadCLITestConfig(t, cfgPath)
	_, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, cfg, nodeID)
	if err != nil {
		t.Fatalf("OpenPluginStateStores: %v", err)
	}
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	s := scheduler.New(
		scheduler.WithClock(func() time.Time { return now }),
		scheduler.WithState(clusterStore),
		scheduler.WithNamespace("scheduler"),
	)
	if err := s.Every(name, time.Hour, func(context.Context) error { return nil }); err != nil {
		_ = closeFn()
		t.Fatalf("schedule cluster job %q: %v", name, err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close plugin scope: %v", err)
	}
	return now
}

func readPluginScopeValue(t *testing.T, cfg *app.Config, nodeID string, cluster bool, namespace, key string) ([]byte, error) {
	t.Helper()
	ctx := context.Background()
	nodeStore, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, cfg, nodeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closeFn() }()
	store := nodeStore
	if cluster {
		store = clusterStore
	}
	return store.Get(ctx, namespace, key)
}

func pluginScopeTreeHashes(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		p := filepath.Join(dir, entry.Name())
		out[p] = hashFile(t, p)
	}
	return out
}

func TestStateMigratePluginScopeFileSQLiteSchedulerAndConflict677(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	srcStateDir := filepath.Join(root, "src-state")
	nodeID := "node-677"
	srcCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         filepath.Join(root, "src"),
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     srcStateDir,
	})
	// Account state also exists to verify combined migration.
	seedCLIAccountEntries(t, srcCfgPath, "default/onebot/10001", []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("account-value")}})
	seedPluginScope(t, srcCfgPath, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "node-key", Value: []byte("node-value"), TTL: time.Hour}},
		[]cliSeedEntry{{Namespace: "plugin", Key: "cluster-key", Value: []byte("cluster-value")}},
	)
	seedClusterSchedulerJob(t, srcCfgPath, nodeID, "durable-677")
	srcCfgBefore := loadCLITestConfig(t, srcCfgPath)
	beforeClusterValue, err := readPluginScopeValue(t, srcCfgBefore, nodeID, true, "plugin", "cluster-key")
	if err != nil || string(beforeClusterValue) != "cluster-value" {
		t.Fatalf("source plugin scope baseline = (%q, %v)", beforeClusterValue, err)
	}

	dstRoot := filepath.Join(root, "dst-sqlite")
	code, out, errOut := execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline", "--dry-run")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "plugin_scope")
	assertFileAbsent(t, filepath.Join(dstRoot, "plugin-scope.db"))
	assertFileAbsent(t, filepath.Join(dstRoot, "default", "onebot", "10001", "state.db"))

	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "migrated plugin_scope")
	assertContainsFold(t, out, "verified=true")
	if _, err := os.Stat(filepath.Join(dstRoot, "plugin-scope.db")); err != nil {
		t.Fatalf("destination plugin-scope.db missing: %v", err)
	}

	dstCfg := loadCLITestConfig(t, srcCfgPath)
	dstCfg.State.Backend = "sqlite"
	dstCfg.State.Dir = dstRoot
	got, err := readPluginScopeValue(t, dstCfg, nodeID, false, "plugin", "node-key")
	if err != nil || string(got) != "node-value" {
		t.Fatalf("migrated node scope = (%q, %v)", got, err)
	}
	got, err = readPluginScopeValue(t, dstCfg, nodeID, true, "plugin", "cluster-key")
	if err != nil || string(got) != "cluster-value" {
		t.Fatalf("migrated cluster scope = (%q, %v)", got, err)
	}
	// Durable scheduler job survives on the destination backend.
	_, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, dstCfg, nodeID)
	if err != nil {
		t.Fatalf("open dst plugin scope: %v", err)
	}
	reopened := scheduler.New(scheduler.WithState(clusterStore), scheduler.WithNamespace("scheduler"))
	st, ok := reopened.Status("durable-677")
	if !ok || st.Name != "durable-677" {
		_ = closeFn()
		t.Fatalf("scheduler job after migrate = (%+v, %v), want durable-677", st, ok)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close dst plugin scope: %v", err)
	}
	// Idempotent rerun.
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "sqlite", "--to-dir", dstRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "already-migrated plugin_scope")

	// Reverse sqlite -> file keeps plugin-scope records and scheduler job.
	backRoot := filepath.Join(root, "dst-file")
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--from-backend", "sqlite", "--from-dir", dstRoot,
		"--to-backend", "file", "--to-dir", backRoot, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "migrated plugin_scope")
	if _, err := os.Stat(filepath.Join(backRoot, "plugin-scope")); err != nil {
		t.Fatalf("reverse migrated plugin-scope dir missing: %v", err)
	}
	backCfg := loadCLITestConfig(t, srcCfgPath)
	backCfg.State.Backend = "file"
	backCfg.State.Dir = backRoot
	got, err = readPluginScopeValue(t, backCfg, nodeID, true, "plugin", "cluster-key")
	if err != nil || string(got) != "cluster-value" {
		t.Fatalf("reverse migrated cluster scope = (%q, %v)", got, err)
	}

	// Conflict on destination plugin-scope fails closed and preserves both sides.
	conflictRoot := filepath.Join(root, "conflict-dst")
	conflictCfg := loadCLITestConfig(t, srcCfgPath)
	conflictCfg.State.Dir = conflictRoot
	if err := os.MkdirAll(filepath.Join(conflictRoot, "plugin-scope"), 0o700); err != nil {
		t.Fatal(err)
	}
	rawDst, err := filestore.Open(filestore.Config{Dir: filepath.Join(conflictRoot, "plugin-scope")})
	if err != nil {
		t.Fatal(err)
	}
	if err := rawDst.Put(ctx, "@cluster/plugin", "cluster-key", []byte("destination-conflict")); err != nil {
		t.Fatal(err)
	}
	beforeSrcCfg := loadCLITestConfig(t, srcCfgPath)
	code, out, errOut = execStateCLI(t, ctx, "state", "migrate", "--config", srcCfgPath,
		"--to-backend", "file", "--to-dir", conflictRoot, "--offline")
	if code == 0 {
		t.Fatalf("migrate with plugin-scope destination conflict succeeded: %s", out)
	}
	assertContainsFold(t, errOut, "conflict")
	// Destination conflict value preserved.
	got, err = rawDst.Get(ctx, "@cluster/plugin", "cluster-key")
	if err != nil || string(got) != "destination-conflict" {
		t.Fatalf("conflicted destination plugin-scope changed: (%q, %v)", got, err)
	}
	// Source plugin-scope unchanged.
	got, err = readPluginScopeValue(t, beforeSrcCfg, nodeID, true, "plugin", "cluster-key")
	if err != nil || string(got) != "cluster-value" {
		t.Fatalf("source plugin-scope changed after failed migration: (%q, %v)", got, err)
	}
	// Preflight conflict prevented writing account destination too.
	assertFileAbsent(t, filepath.Join(conflictRoot, "default", "onebot", "10001", "state"))
}

func TestStateMigratePluginScopeRedisEnvGated677(t *testing.T) {
	info := cliRedisFromEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	unique := testutil.UniqueName(t, "ps677")
	nodeID := "node-" + unique
	srcCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         filepath.Join(root, "src"),
		Accounts:     []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     filepath.Join(root, "src-state"),
	})
	seedCLIAccountEntries(t, srcCfgPath, unique+"/onebot/10001", []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("account")}})
	seedPluginScope(t, srcCfgPath, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "k-" + unique, Value: []byte("node-redis")}},
		[]cliSeedEntry{{Namespace: "plugin", Key: "c-" + unique, Value: []byte("cluster-redis")}},
	)
	cleanupRedisPluginScopeKeys(t, info, unique)
	args := []string{"state", "migrate", "--config", srcCfgPath,
		"--to-backend", "redis", "--to-addr", info.Addr, "--to-prefix", "state:" + unique + ":"}
	if info.Username != "" {
		args = append(args, "--to-username", info.Username)
	}
	if info.Password != "" {
		args = append(args, "--to-password", info.Password)
	}
	args = append(args, "--to-plugin-prefix", app.PluginScopeRedisPrefix, "--offline")
	code, out, errOut := execStateCLI(t, ctx, args...)
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "migrated plugin_scope")
	assertContainsFold(t, out, "verified=true")

	opt, err := redis.ParseURL(info.Raw)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opt)
	defer func() { _ = client.Close() }()
	store, err := redisstoreOpenForTest(ctx, client, app.PluginScopeRedisPrefix)
	if err != nil {
		t.Fatalf("open redis plugin-state store: %v", err)
	}
	got, err := store.Get(ctx, "@node/"+nodeID+"/plugin", "k-"+unique)
	if err != nil || string(got) != "node-redis" {
		t.Fatalf("redis migrated node scope = (%q, %v)", got, err)
	}
	got, err = store.Get(ctx, "@cluster/plugin", "c-"+unique)
	if err != nil || string(got) != "cluster-redis" {
		t.Fatalf("redis migrated cluster scope = (%q, %v)", got, err)
	}
}

func cleanupRedisPluginScopeKeys(t *testing.T, info cliRedisInfo, marker string) {
	t.Helper()
	opt, err := redis.ParseURL(info.Raw)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		iter := client.Scan(ctx, 0, "plugin-state:*"+escapeRedisGlob(marker)+"*", 128).Iterator()
		var keys []string
		for key := range iter.Vals(ctx) {
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	})
}

func redisstoreOpenForTest(ctx context.Context, client *redis.Client, prefix string) (state.Store, error) {
	return redisstore.Open(ctx, redisstore.Config{Client: client, Prefix: prefix})
}

func TestStateReencryptPluginScopeFileAndFailure677(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	auditPath := filepath.Join(root, "audit.jsonl")
	nodeID := "ops-cli-test-node"
	key1, key2 := opsTestKeyMaterial(0x61), opsTestKeyMaterial(0x62)
	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         root,
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     stateDir,
		Keys:         []opsTestKey{{ID: "k1", Key: key1}},
		ActiveKeyID:  "k1",
		AllowLegacy:  new(true),
		AdminListen:  "127.0.0.1:0",
	})
	seedPluginScope(t, oldCfgPath, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "old-node", Value: []byte("old-node-value")}},
		[]cliSeedEntry{{Namespace: "plugin", Key: "old-cluster", Value: []byte("old-cluster-value")}},
	)
	seedClusterSchedulerJob(t, oldCfgPath, nodeID, "reencrypt-job")

	newCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:           root,
		Accounts:       []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:   "file",
		StateDir:       stateDir,
		Keys:           []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}},
		ActiveKeyID:    "k2",
		AllowLegacy:    new(true),
		AdminListen:    "127.0.0.1:0",
		AdminAuditPath: auditPath,
	})
	pluginScopePath := filepath.Join(stateDir, app.PluginScopeFileDirName)
	beforeHashes := pluginScopeTreeHashes(t, pluginScopePath)
	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", newCfgPath, "--dry-run", "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	var dry rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &dry); err != nil {
		t.Fatalf("decode dry report: %v\n%s", err, stdout)
	}
	if dry.PluginScope == nil || dry.PluginScope.Skipped != "" || dry.PluginScope.Scanned == 0 ||
		dry.PluginScope.WouldMigrate != dry.PluginScope.Scanned || dry.PluginScope.Migrated != 0 {
		t.Fatalf("dry-run plugin_scope report = %+v", dry.PluginScope)
	}
	if len(dry.PluginScope.Namespaces) == 0 {
		t.Fatalf("dry-run plugin_scope namespaces empty: %+v", dry.PluginScope)
	}
	afterDry := pluginScopeTreeHashes(t, pluginScopePath)
	if !equalHashMap(beforeHashes, afterDry) {
		t.Fatal("dry-run changed plugin-scope state files")
	}

	code, stdout, stderr = execStateCLI(t, ctx, "reencrypt", "--config", newCfgPath, "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout)
	}
	if !report.OK || !report.Verified || report.PluginScope == nil || report.PluginScope.Failed != 0 ||
		report.PluginScope.Migrated == 0 || !report.PluginScope.Verified {
		t.Fatalf("apply plugin_scope report = %+v (top ok=%v verified=%v failed=%d)", report.PluginScope, report.OK, report.Verified, report.Failed)
	}
	if report.PluginScope.Scanned != report.PluginScope.Migrated+report.PluginScope.AlreadyActive {
		t.Fatalf("plugin_scope counts inconsistent: %+v", report.PluginScope)
	}
	if strings.Contains(stdout+stderr, key1) || strings.Contains(stdout+stderr, key2) {
		t.Fatalf("reencrypt output leaked key material")
	}
	// Old key removed: all migrated plugin-scope records remain readable with k2 only.
	k2OnlyCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         root,
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     stateDir,
		Keys:         []opsTestKey{{ID: "k2", Key: key2}},
		ActiveKeyID:  "k2",
		AllowLegacy:  new(false),
		AdminListen:  "127.0.0.1:0",
	})
	k2Cfg := loadCLITestConfig(t, k2OnlyCfgPath)
	got, err := readPluginScopeValue(t, k2Cfg, nodeID, false, "plugin", "old-node")
	if err != nil || string(got) != "old-node-value" {
		t.Fatalf("plugin scope node value with k2 only = (%q, %v)", got, err)
	}
	got, err = readPluginScopeValue(t, k2Cfg, nodeID, true, "plugin", "old-cluster")
	if err != nil || string(got) != "old-cluster-value" {
		t.Fatalf("plugin scope cluster value with k2 only = (%q, %v)", got, err)
	}
	_, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, k2Cfg, nodeID)
	if err != nil {
		t.Fatalf("open plugin scope with k2 only: %v", err)
	}
	s := scheduler.New(scheduler.WithState(clusterStore), scheduler.WithNamespace("scheduler"))
	if st, ok := s.Status("reencrypt-job"); !ok || st.Name != "reencrypt-job" {
		_ = closeFn()
		t.Fatalf("scheduler job after reencrypt = (%+v, %v)", st, ok)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close plugin scope: %v", err)
	}

	// Failed plugin-scope record: report fails and does not claim verified success.
	failRoot := t.TempDir()
	failStateDir := filepath.Join(failRoot, "state")
	failCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         failRoot,
		Accounts:     []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend: "file",
		StateDir:     failStateDir,
		Keys:         []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}},
		ActiveKeyID:  "k2",
		AllowLegacy:  new(true),
	})
	raw, err := filestore.Open(filestore.Config{Dir: filepath.Join(failStateDir, app.PluginScopeFileDirName)})
	if err != nil {
		t.Fatal(err)
	}
	badEnvelope := append([]byte("REMILIA-SEAL-V1\n"), []byte("corrupt-envelope")...)
	if err := raw.Put(ctx, "@cluster/plugin", "bad", badEnvelope); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = execStateCLI(t, ctx, "reencrypt", "--config", failCfgPath, "--json", "--offline", "--audit-path", filepath.Join(failRoot, "audit.jsonl"))
	if code == 0 {
		t.Fatalf("reencrypt corrupt plugin-scope record succeeded: stdout=%s stderr=%s", stdout, stderr)
	}
	var failReport rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &failReport); err != nil {
		t.Fatalf("decode fail report: %v\n%s", err, stdout)
	}
	if failReport.OK || failReport.Verified || failReport.PluginScope == nil || failReport.PluginScope.Failed == 0 || failReport.PluginScope.Verified {
		t.Fatalf("corrupt plugin-scope failure report = %+v", failReport.PluginScope)
	}
}

func TestStateReencryptPluginScopeRedisEnvGated677(t *testing.T) {
	info := cliRedisFromEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	unique := testutil.UniqueName(t, "rekey677")
	nodeID := "node-" + unique
	key1, key2 := opsTestKeyMaterial(0x71), opsTestKeyMaterial(0x72)
	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:          root,
		Accounts:      []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend:  "redis",
		StateAddr:     info.Addr,
		RedisUsername: info.Username,
		RedisPassword: info.Password,
		Keys:          []opsTestKey{{ID: "k1", Key: key1}},
		ActiveKeyID:   "k1",
		AllowLegacy:   new(true),
	})
	cleanupRedisPluginScopeKeys(t, info, unique)
	seedPluginScope(t, oldCfgPath, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "redis-" + unique, Value: []byte("redis-old-value")}},
		nil,
	)
	newCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:          root,
		Accounts:      []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend:  "redis",
		StateAddr:     info.Addr,
		RedisUsername: info.Username,
		RedisPassword: info.Password,
		Keys:          []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}},
		ActiveKeyID:   "k2",
		AllowLegacy:   new(true),
	})
	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", newCfgPath, "--json", "--offline", "--audit-path", filepath.Join(root, "audit.jsonl"))
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode redis rekey report: %v\n%s", err, stdout)
	}
	if report.PluginScope == nil || report.PluginScope.Scanned == 0 || report.PluginScope.Migrated == 0 || !report.PluginScope.Verified {
		t.Fatalf("redis plugin_scope report = %+v", report.PluginScope)
	}
	k2OnlyCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:          root,
		Accounts:      []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend:  "redis",
		StateAddr:     info.Addr,
		RedisUsername: info.Username,
		RedisPassword: info.Password,
		Keys:          []opsTestKey{{ID: "k2", Key: key2}},
		ActiveKeyID:   "k2",
		AllowLegacy:   new(false),
	})
	k2Cfg := loadCLITestConfig(t, k2OnlyCfgPath)
	got, err := readPluginScopeValue(t, k2Cfg, nodeID, false, "plugin", "redis-"+unique)
	if err != nil || string(got) != "redis-old-value" {
		t.Fatalf("redis plugin-scope value with k2 only = (%q, %v)", got, err)
	}
}

func TestBackupRestorePluginScopeComponentAndDefaults677(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	key := opsTestKeyMaterial(0x81)
	account := "default/onebot/10001"
	nodeID := "node-677"
	srcStateDir := filepath.Join(root, "src-state")
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		StateDir:        srcStateDir,
		EncryptionKeyID: "k1",
		EncryptionKey:   key,
	})
	seedCLIAccountEntries(t, srcCfg, account, []cliSeedEntry{{Namespace: "misc", Key: "k", Value: []byte("account-value")}})
	seedPluginScope(t, srcCfg, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "node-key", Value: []byte("node-value"), TTL: time.Hour}},
		[]cliSeedEntry{{Namespace: "plugin", Key: "cluster-key", Value: []byte("cluster-value")}},
	)
	seedClusterSchedulerJob(t, srcCfg, nodeID, "backup-job")

	defaultArchive := filepath.Join(root, "default.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", defaultArchive, "--offline")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "node-plugin-state")
	assertContainsFold(t, out, "--include-plugin-scope")
	defaultManifest, err := backup.InspectFile(defaultArchive)
	if err != nil {
		t.Fatalf("InspectFile default: %v", err)
	}
	for _, comp := range defaultManifest.Components {
		if comp.Kind == backup.KindPluginScope {
			t.Fatalf("default archive unexpectedly includes plugin-scope component: %+v", comp)
		}
	}

	archive := filepath.Join(root, "with-plugin-scope.rbk")
	code, out, errOut = execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline", "--include-plugin-scope")
	assertCode(t, code, 0, out, errOut)
	manifest, err := backup.InspectFile(archive)
	if err != nil {
		t.Fatalf("InspectFile: %v", err)
	}
	var pluginComp *backup.Component
	for i := range manifest.Components {
		if manifest.Components[i].Kind == backup.KindPluginScope {
			pluginComp = &manifest.Components[i]
		}
	}
	if pluginComp == nil || pluginComp.ID != "node/plugin-scope" || pluginComp.Account != "" ||
		pluginComp.Records < 3 || pluginComp.Encryption == nil ||
		pluginComp.Encryption.Scope != backup.PluginScopeScope() {
		t.Fatalf("plugin-scope component = %+v", pluginComp)
	}
	code, out, errOut = execBackupCLI(t, ctx, "backup", "verify", "--archive", archive, "--config", srcCfg)
	assertCode(t, code, 0, out, errOut)

	dstRoot := filepath.Join(root, "dst")
	dstStateDir := filepath.Join(root, "dst-state")
	dstCfg := writeCLIBackupConfig(t, dstRoot, cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		StateDir:        dstStateDir,
		EncryptionKeyID: "k1",
		EncryptionKey:   key,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--dry-run", "--remap-node-scope")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "plugin-scope")
	assertFileAbsent(t, filepath.Join(dstStateDir, app.PluginScopeFileDirName))
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--remap-node-scope")
	assertCode(t, code, 0, out, errOut)
	assertContainsFold(t, out, "plugin_scope=true")
	dstCfgLoaded := loadCLITestConfig(t, dstCfg)
	got, err := readPluginScopeValue(t, dstCfgLoaded, dstCfgLoaded.Node.ID, false, "plugin", "node-key")
	if err != nil || string(got) != "node-value" {
		t.Fatalf("restored plugin-scope node value = (%q, %v)", got, err)
	}
	got, err = readPluginScopeValue(t, dstCfgLoaded, dstCfgLoaded.Node.ID, true, "plugin", "cluster-key")
	if err != nil || string(got) != "cluster-value" {
		t.Fatalf("restored plugin-scope cluster value = (%q, %v)", got, err)
	}
	_, clusterStore, closeFn, err := app.OpenPluginStateStores(ctx, dstCfgLoaded, dstCfgLoaded.Node.ID)
	if err != nil {
		t.Fatalf("open restored plugin scope: %v", err)
	}
	s := scheduler.New(scheduler.WithState(clusterStore), scheduler.WithNamespace("scheduler"))
	if st, ok := s.Status("backup-job"); !ok || st.Name != "backup-job" {
		_ = closeFn()
		t.Fatalf("restored scheduler job = (%+v, %v)", st, ok)
	}
	_ = closeFn()
	if got, err := getCLIAccountValue(t, dstCfg, account, "misc", "k"); err != nil || string(got) != "account-value" {
		t.Fatalf("restored account value = (%q, %v)", got, err)
	}

	// Non-empty plugin-scope target without --overwrite fails closed and preserves target.
	emptyAccountRoot := filepath.Join(root, "dst-plugin-scope-only")
	emptyAccountStateDir := filepath.Join(root, "dst-plugin-scope-only-state")
	emptyAccountCfg := writeCLIBackupConfig(t, emptyAccountRoot, cliTestConfigOptions{
		Accounts:        []cliTestAccount{{Tenant: "default", Platform: "onebot", Account: "10001"}},
		StateBackend:    "file",
		StateDir:        emptyAccountStateDir,
		EncryptionKeyID: "k1",
		EncryptionKey:   key,
	})
	seedPluginScope(t, emptyAccountCfg, nodeID,
		nil,
		[]cliSeedEntry{{Namespace: "plugin", Key: "cluster-key", Value: []byte("existing-target")}},
	)
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", emptyAccountCfg, "--archive", archive, "--offline", "--remap-node-scope")
	if code == 0 {
		t.Fatalf("restore over non-empty plugin-scope target succeeded without --overwrite: %s", out)
	}
	assertContainsFold(t, errOut, "plugin-scope")
	assertContainsFold(t, errOut, "not empty")
	emptyAccountCfgLoaded := loadCLITestConfig(t, emptyAccountCfg)
	got, err = readPluginScopeValue(t, emptyAccountCfgLoaded, emptyAccountCfgLoaded.Node.ID, true, "plugin", "cluster-key")
	if err != nil || string(got) != "existing-target" {
		t.Fatalf("target plugin-scope changed after rejected restore: (%q, %v)", got, err)
	}
}

func TestBackupRestorePluginScopeRedisEnvGated677(t *testing.T) {
	info := cliRedisFromEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	unique := testutil.UniqueName(t, "bk677")
	nodeID := "node-" + unique
	srcCfg := writeCLIBackupConfig(t, filepath.Join(root, "src"), cliTestConfigOptions{
		Accounts:      []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend:  "redis",
		StateAddr:     info.Addr,
		LeaseUsername: info.Username,
		LeasePassword: info.Password,
	})
	cleanupRedisPluginScopeKeys(t, info, unique)
	seedPluginScope(t, srcCfg, nodeID,
		[]cliSeedEntry{{Namespace: "plugin", Key: "k-" + unique, Value: []byte("node-redis-backup")}},
		nil,
	)
	archive := filepath.Join(root, "redis-plugin-scope.rbk")
	code, out, errOut := execBackupCLI(t, ctx, "backup", "create", "--config", srcCfg, "--out", archive, "--offline", "--include-plugin-scope")
	assertCode(t, code, 0, out, errOut)
	dstStateDir := filepath.Join(root, "dst-state")
	dstCfg := writeCLIBackupConfig(t, filepath.Join(root, "dst"), cliTestConfigOptions{
		Accounts:     []cliTestAccount{{Tenant: unique, Platform: "onebot", Account: "10001"}},
		StateBackend: "sqlite",
		StateDir:     dstStateDir,
	})
	code, out, errOut = execBackupCLI(t, ctx, "backup", "restore", "--config", dstCfg, "--archive", archive, "--offline", "--remap-node-scope")
	assertCode(t, code, 0, out, errOut)
	dstCfgLoaded := loadCLITestConfig(t, dstCfg)
	got, err := readPluginScopeValue(t, dstCfgLoaded, dstCfgLoaded.Node.ID, false, "plugin", "k-"+unique)
	if err != nil || string(got) != "node-redis-backup" {
		t.Fatalf("restored redis plugin-scope value = (%q, %v)", got, err)
	}
}
