package main

// 回归 #552：对应修复/增强的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	secretbackup "github.com/KomeiDiSanXian/remilia/v2/secret/backup"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
)

func testOpsRing(t *testing.T, active string, materials map[string]byte) *envelope.Keyring {
	t.Helper()
	var keys []envelope.Key
	for id, fill := range materials {
		keys = append(keys, envelope.Key{ID: id, Material: bytes.Repeat([]byte{fill}, 32)})
	}
	ring, err := envelope.NewKeyring(active, keys...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func TestStateReencryptRotatesStateAuditAndBackups(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	accountKey := "default/onebot/10001"
	auditPath := filepath.Join(root, "audit.jsonl")
	recordsPath := filepath.Join(root, "records.jsonl")
	archivePath := filepath.Join(root, "backup.rbk")
	key1, key2 := opsTestKeyMaterial(0x11), opsTestKeyMaterial(0x22)

	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
	})
	seedCLIAccountEntries(t, oldCfgPath, accountKey, []cliSeedEntry{
		{Namespace: "ns", Key: "oldkey", Value: []byte("old-key-value"), TTL: 2 * time.Hour},
	})
	// 历史明文状态记录（旧版本未加密写入）。
	fs, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatalf("filestore open: %v", err)
	}
	if err := fs.Put(ctx, accountKey+"/ns", "legacy", []byte("legacy-value"), state.WithTTL(time.Hour)); err != nil {
		t.Fatalf("seed legacy state: %v", err)
	}

	newCfgOps := opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(true),
	}
	cfgPath := writeOpsConfig(t, newCfgOps)
	seedCLIAccountEntries(t, cfgPath, accountKey, []cliSeedEntry{
		{Namespace: "ns", Key: "active", Value: []byte("active-value")},
	})

	ringOld := testOpsRing(t, "k1", map[string]byte{"k1": 0x11})
	ringNew := testOpsRing(t, "k2", map[string]byte{"k1": 0x11, "k2": 0x22})
	at := time.Date(2026, 12, 19, 3, 4, 5, 0, time.UTC)
	auditLog, err := control.OpenEncryptedFileAuditLog(auditPath, ringOld, "audit")
	if err != nil {
		t.Fatalf("open old audit: %v", err)
	}
	if err := auditLog.Append(control.AuditEvent{Action: "old.audit", Result: control.AuditResultSuccess, At: at}); err != nil {
		t.Fatal(err)
	}
	legacyAudit, _ := jsonx.Marshal(control.AuditEvent{Action: "legacy.audit", Result: control.AuditResultSuccess, At: at})
	f, err := os.OpenFile(auditPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(legacyAudit, '\n')); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	auditNew, err := control.OpenEncryptedFileAuditLog(auditPath, ringNew, "audit")
	if err != nil {
		t.Fatal(err)
	}
	if err := auditNew.Append(control.AuditEvent{Action: "active.audit", Result: control.AuditResultSuccess, At: at}); err != nil {
		t.Fatal(err)
	}

	// secret/backup 记录文件：旧 key 密文 + 历史明文 + active 密文。
	scope := "backup:" + accountKey
	var oldRecs, legacyRecs, activeRecs bytes.Buffer
	if err := secretbackup.Encode(&oldRecs, scope, ringOld, []secretbackup.Record{{Namespace: accountKey + "/ns", Key: "old", Value: []byte("old-backup-value")}}); err != nil {
		t.Fatal(err)
	}
	if err := secretbackup.Encode(&legacyRecs, scope, nil, []secretbackup.Record{{Namespace: accountKey + "/ns", Key: "legacy", Value: []byte("legacy-backup-value")}}); err != nil {
		t.Fatal(err)
	}
	if err := secretbackup.Encode(&activeRecs, scope, ringNew, []secretbackup.Record{{Namespace: accountKey + "/ns", Key: "active", Value: []byte("active-backup-value")}}); err != nil {
		t.Fatal(err)
	}
	recordsBytes := append(append(append([]byte(nil), oldRecs.Bytes()...), legacyRecs.Bytes()...), activeRecs.Bytes()...)
	if err := os.WriteFile(recordsPath, recordsBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// backup 归档：旧 key 组件。
	records := []backup.StateRecord{{Namespace: accountKey + "/fsm", Key: "old", Value: []byte(`{"schema_version":1,"value":"archive-old"}`)}}
	entries := []backup.ArchiveEntry{{
		Component: backup.Component{
			ID: accountKey + "/fsm", Name: "fsm", Kind: backup.KindState, Account: accountKey,
			Format: backup.StatePayloadFormat, Records: 1,
			Encryption: backup.EncryptionMetadata(backup.AccountScope(accountKey), ringOld),
		},
		Encode: func(w io.Writer) error {
			return backup.EncodeStateRecords(ctx, w, backup.AccountScope(accountKey), ringOld, records)
		},
	}}
	if err := backup.WriteFileAtomic(archivePath, backup.Manifest{
		Format: backup.Format, SchemaVersion: backup.SchemaVersion, CreatedAt: at,
		Source:   backup.SourceInfo{Backend: "file", StateFormat: "state/v1", Accounts: []string{accountKey}},
		Accounts: []string{accountKey},
	}, entries); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	// 收集需要保证 dry-run 不改变的文件哈希。
	dryFiles := []string{auditPath, recordsPath, archivePath}
	hashesBefore := map[string][32]byte{}
	for _, p := range dryFiles {
		hashesBefore[p] = hashFile(t, p)
	}
	// 找到实际 filestore 快照文件并记录哈希。
	stateHashesBefore := map[string][32]byte{}
	stateEntries, _ := os.ReadDir(stateDir)
	for _, e := range stateEntries {
		if !e.IsDir() {
			stateHashesBefore[filepath.Join(stateDir, e.Name())] = hashFile(t, filepath.Join(stateDir, e.Name()))
		}
	}

	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--dry-run", "--json",
		"--offline", "--audit-path", auditPath, "--backup", recordsPath, "--backup", archivePath)
	assertCode(t, code, 0, stdout, stderr)
	var dry rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &dry); err != nil {
		t.Fatalf("decode dry report %q: %v", stdout, err)
	}
	if !dry.DryRun || !dry.OK || dry.Migrated != 0 || dry.WouldMigrate == 0 || dry.Accounts[0].AlreadyActive != 1 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	if dry.Audit == nil || dry.Audit.Migrated != 0 || dry.Audit.WouldMigrate != 2 || dry.Audit.LegacyPlaintext != 1 {
		t.Fatalf("dry-run audit report = %+v", dry.Audit)
	}
	if len(dry.Backups) != 2 || dry.Backups[0].Format != "archive" || dry.Backups[1].Format != "records" {
		t.Fatalf("dry-run backups = %+v", dry.Backups)
	}
	for p, want := range hashesBefore {
		if got := hashFile(t, p); got != want {
			t.Fatalf("dry-run changed %s", p)
		}
	}
	for p, want := range stateHashesBefore {
		if got := hashFile(t, p); got != want {
			t.Fatalf("dry-run changed state file %s", p)
		}
	}

	code, stdout, stderr = execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--json",
		"--offline", "--audit-path", auditPath, "--backup", recordsPath, "--backup", archivePath)
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode report %q: %v", stdout, err)
	}
	if report.DryRun || !report.OK || !report.Verified || report.Accounts[0].Migrated != 2 || report.Accounts[0].AlreadyActive != 1 {
		t.Fatalf("rekey report = %+v", report)
	}
	if report.Audit == nil || report.Audit.Migrated != 2 || report.Audit.Verified < 3 {
		t.Fatalf("audit report = %+v", report.Audit)
	}
	if len(report.Backups) != 2 || report.Backups[0].Migrated != 1 || report.Backups[1].Migrated != 2 {
		t.Fatalf("backup reports = %+v", report.Backups)
	}
	// 密钥材料/配置秘密值不得出现在输出中。
	for _, out := range []string{stdout, stderr} {
		if strings.Contains(out, key1) || strings.Contains(out, key2) {
			t.Fatalf("output leaked key material: %s", out)
		}
	}

	// 仅保留新 key 的配置验证全部数据可读。
	newOnlyCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(false),
		AdminListen: "127.0.0.1:0", AdminAuditPath: auditPath,
	})
	newCfg := loadCLITestConfig(t, newOnlyCfgPath)
	ac := cliAccountByKey(t, newCfg, accountKey)
	store, closeStore, err := app.BuildState(ctx, newCfg, ac)
	if err != nil {
		t.Fatalf("BuildState new-only: %v", err)
	}
	snap, snapErr := state.SnapshotFiltered(ctx, store, accountKey+"/")
	closeErr := closeStore()
	if err := errors.Join(snapErr, closeErr); err != nil {
		t.Fatalf("snapshot new-only: %v", err)
	}
	values := map[string]string{}
	ttl := map[string]bool{}
	for _, entry := range snap {
		values[entry.Key] = string(entry.Value)
		ttl[entry.Key] = entry.ExpiresAt != nil
	}
	if values["oldkey"] != "old-key-value" || values["legacy"] != "legacy-value" || values["active"] != "active-value" {
		t.Fatalf("state values after rotation = %+v", values)
	}
	if !ttl["oldkey"] || !ttl["legacy"] || ttl["active"] {
		t.Fatalf("state TTL flags after rotation = %+v", ttl)
	}
	newRing, err := newCfg.EncryptionKeyring()
	if err != nil {
		t.Fatal(err)
	}
	if verified, err := control.VerifyMigratedFileAuditLog(auditPath, newRing, "audit"); err != nil || verified < 4 {
		t.Fatalf("audit active-only verify = (%d, %v)", verified, err)
	}
	newAudit, err := control.OpenEncryptedFileAuditLog(auditPath, newRing, "audit")
	if err != nil {
		t.Fatal(err)
	}
	events, err := newAudit.Query(control.AuditFilter{Limit: 100})
	if err != nil {
		t.Fatalf("query migrated audit: %v", err)
	}
	foundRekeyAudit := false
	for _, ev := range events {
		if ev.Action == "state.reencrypt" || ev.Action == "audit.reencrypt" || ev.Action == "backup.reencrypt" {
			foundRekeyAudit = true
		}
	}
	if !foundRekeyAudit {
		t.Fatalf("mutation audit entries missing from audit log: %+v", events)
	}
	verifiedRecords, err := secretbackup.VerifyMigratedFile(ctx, recordsPath, newRing)
	if err != nil || verifiedRecords != 3 {
		t.Fatalf("backup records verify = (%d, %v)", verifiedRecords, err)
	}
	if _, err := backup.DecodeFile(archivePath, backup.VerifyOptions{Keyring: newRing.ActiveOnly(), RejectPlaintext: true}); err != nil {
		t.Fatalf("backup archive verify active-only: %v", err)
	}

	// 幂等重跑：零迁移且状态/审计/备份字节保持不变。
	idempotentFiles := []string{auditPath, recordsPath, archivePath}
	for _, entry := range readDirOrFatal(t, stateDir) {
		if !entry.IsDir() {
			idempotentFiles = append(idempotentFiles, filepath.Join(stateDir, entry.Name()))
		}
	}
	idemBefore := map[string][32]byte{}
	for _, p := range idempotentFiles {
		idemBefore[p] = hashFile(t, p)
	}
	code, stdout, stderr = execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--json",
		"--offline", "--audit-path", auditPath, "--backup", recordsPath, "--backup", archivePath)
	assertCode(t, code, 0, stdout, stderr)
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatal(err)
	}
	if !report.OK || report.Migrated != 0 || report.Accounts[0].AlreadyActive != 3 {
		t.Fatalf("idempotent rerun report = %+v", report)
	}
	for p, want := range idemBefore {
		if got := hashFile(t, p); got != want {
			t.Fatalf("idempotent rerun changed %s", p)
		}
	}
}

func TestStateReencryptCorruptRecordFailsTypedAndCanResume(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	accountKey := "default/onebot/10001"
	key1, key2 := opsTestKeyMaterial(0x31), opsTestKeyMaterial(0x32)
	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
	})
	seedCLIAccountEntries(t, oldCfgPath, accountKey, []cliSeedEntry{
		{Namespace: "ns", Key: "a-good", Value: []byte("good-value")},
		{Namespace: "ns", Key: "z-bad", Value: []byte("bad-value")},
	})
	innerStore := openRawFilestore(t, stateDir)
	goodRaw, err := innerStore.Get(ctx, accountKey+"/ns", "a-good")
	if err != nil {
		t.Fatal(err)
	}
	badRaw, err := innerStore.Get(ctx, accountKey+"/ns", "z-bad")
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), badRaw...)
	tampered[len(tampered)-1] ^= 0x01
	if err := innerStore.Put(ctx, accountKey+"/ns", "z-bad", tampered); err != nil {
		t.Fatal(err)
	}
	_ = goodRaw
	newCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(true),
	})
	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", newCfgPath, "--json", "--offline", "--audit-path", filepath.Join(root, "audit.jsonl"))
	assertCode(t, code, 1, stdout, stderr)
	if !strings.Contains(strings.ToLower(stderr), "corrupt") {
		t.Fatalf("stderr missing corrupt error: %s", stderr)
	}
	if strings.Contains(stdout+stderr, key1) || strings.Contains(stdout+stderr, key2) {
		t.Fatalf("corrupt failure leaked key material")
	}
	// 损坏记录本身保持原字节；之前/之后的其它记录未被写成损坏内容。
	innerAfter := openRawFilestore(t, stateDir)
	badAfter, err := innerAfter.Get(ctx, accountKey+"/ns", "z-bad")
	if err != nil || !bytes.Equal(badAfter, tampered) {
		t.Fatalf("corrupt record changed: err=%v equal=%t", err, bytes.Equal(badAfter, tampered))
	}
	goodAfter, _ := innerAfter.Get(ctx, accountKey+"/ns", "a-good")
	if id, err := envelope.HeaderKeyID(goodAfter); err != nil || id != "k2" {
		t.Fatalf("a-good key id after failed run = (%q, %v), want k2", id, err)
	}
	// 恢复损坏前的原始密文后可幂等重跑完成剩余迁移。
	if err := innerAfter.Put(ctx, accountKey+"/ns", "z-bad", badRaw); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = execStateCLI(t, ctx, "reencrypt", "--config", newCfgPath, "--json", "--offline", "--audit-path", filepath.Join(root, "audit.jsonl"))
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatal(err)
	}
	if !report.OK || report.Accounts[0].Migrated != 1 || report.Accounts[0].AlreadyActive != 1 {
		t.Fatalf("resume report = %+v", report)
	}
}

func TestStateReencryptLeaseHeldRefusesWithoutWrites(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	leaseDir := filepath.Join(root, "leases")
	accountKey := "default/onebot/10001"
	key1, key2 := opsTestKeyMaterial(0x41), opsTestKeyMaterial(0x42)
	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
		LeaseBackend: "file", LeaseDir: leaseDir,
	})
	seedCLIAccountEntries(t, oldCfgPath, accountKey, []cliSeedEntry{{Namespace: "ns", Key: "k", Value: []byte("v")}})
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		Keys: []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(true),
		LeaseBackend: "file", LeaseDir: leaseDir,
	})
	assigner, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "other-node"})
	if err != nil {
		t.Fatal(err)
	}
	held, err := assigner.Acquire(ctx, "account/"+accountKey, time.Minute)
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	t.Cleanup(func() { _ = assigner.Release(context.Background(), held); _ = assigner.Close() })
	before := map[string][32]byte{}
	var paths []string
	for _, e := range readDirOrFatal(t, stateDir) {
		if !e.IsDir() {
			p := filepath.Join(stateDir, e.Name())
			paths = append(paths, p)
			before[p] = hashFile(t, p)
		}
	}
	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--json", "--lease-protected", "--audit-path", filepath.Join(root, "audit.jsonl"))
	assertCode(t, code, 1, stdout, stderr)
	if !strings.Contains(stderr, "actively owned") && !strings.Contains(stderr, "held") {
		t.Fatalf("lease refusal stderr = %s", stderr)
	}
	for _, p := range paths {
		if got := hashFile(t, p); got != before[p] {
			t.Fatalf("lease refusal modified %s", p)
		}
	}
}

func TestStateReencryptRedisEnvGated(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; skipping Redis state reencrypt test (explicit local skip)")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	ctx := context.Background()
	root := t.TempDir()
	tenant := testutil.UniqueName(t, "rekey")
	accountKey := tenant + "/onebot/10001"
	key1, key2 := opsTestKeyMaterial(0x51), opsTestKeyMaterial(0x52)
	oldCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
		StateBackend: "redis", StateAddr: opt.Addr, RedisUsername: opt.Username, RedisPassword: opt.Password,
		Keys: []opsTestKey{{ID: "k1", Key: key1}}, ActiveKeyID: "k1", AllowLegacy: new(true),
	})
	seedCLIAccountEntries(t, oldCfgPath, accountKey, []cliSeedEntry{{Namespace: "ns", Key: "oldkey", Value: []byte("redis-old-value")}})
	client := redis.NewClient(opt)
	t.Cleanup(func() {
		keys, _ := client.Keys(context.Background(), "state:"+tenant+"/*").Result()
		if len(keys) > 0 {
			_ = client.Del(context.Background(), keys...).Err()
		}
		_ = client.Close()
	})
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
		StateBackend: "redis", StateAddr: opt.Addr, RedisUsername: opt.Username, RedisPassword: opt.Password,
		Keys: []opsTestKey{{ID: "k1", Key: key1}, {ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(true),
	})
	code, stdout, stderr := execStateCLI(t, ctx, "reencrypt", "--config", cfgPath, "--json", "--offline", "--audit-path", filepath.Join(root, "audit.jsonl"))
	assertCode(t, code, 0, stdout, stderr)
	var report rekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatal(err)
	}
	if !report.OK || len(report.Accounts) != 1 || report.Accounts[0].Migrated != 1 || !report.Accounts[0].Verified {
		t.Fatalf("redis rekey report = %+v", report)
	}
	newOnlyCfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
		StateBackend: "redis", StateAddr: opt.Addr, RedisUsername: opt.Username, RedisPassword: opt.Password,
		Keys: []opsTestKey{{ID: "k2", Key: key2}}, ActiveKeyID: "k2", AllowLegacy: new(false),
	})
	newCfg := loadCLITestConfig(t, newOnlyCfgPath)
	ac := cliAccountByKey(t, newCfg, accountKey)
	store, closeStore, err := app.BuildState(ctx, newCfg, ac)
	if err != nil {
		t.Fatalf("BuildState new-only: %v", err)
	}
	got, getErr := state.Scoped(store, accountKey).Get(ctx, "ns", "oldkey")
	closeErr := closeStore()
	if err := errors.Join(getErr, closeErr); err != nil || string(got) != "redis-old-value" {
		t.Fatalf("redis state after rekey = (%q, %v)", got, err)
	}
}

func readDirOrFatal(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	return entries
}

func openRawFilestore(t *testing.T, dir string) *filestore.Store {
	t.Helper()
	store, err := filestore.Open(filestore.Config{Dir: dir})
	if err != nil {
		t.Fatalf("filestore.Open(%s): %v", dir, err)
	}
	return store
}
