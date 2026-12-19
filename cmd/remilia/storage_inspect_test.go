package main

// 回归 #558：对应修复/增强的确定性回归测试。

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KomeiDiSanXian/remilia/v2/control"
	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/testutil"
	"github.com/KomeiDiSanXian/remilia/v2/lease/filelease"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/filestore"
	"github.com/KomeiDiSanXian/remilia/v2/state/sqlitestore"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func execStorageCLI(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	var stdout, stderr bytes.Buffer
	code := runStorageCommandContext(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestStorageInspectRepairReadOnlyLeaseRefusalAndAudit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	leaseDir := filepath.Join(root, "leases")
	auditPath := filepath.Join(root, "audit.jsonl")
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}},
		LeaseBackend: "file", LeaseDir: leaseDir,
	})
	cfg := loadCLITestConfig(t, cfgPath)
	accountKey := "default/onebot/10001"
	ac := cliAccountByKey(t, cfg, accountKey)

	// WAL spool：1 条 pending + 撕裂尾 + 历史归档撕裂尾。
	sp, err := wal.Open(ac.SpoolDir)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	if _, err := sp.Append(ctx, transport.Delivery{Receipt: "spool-r1", Raw: transport.RawEvent{Payload: []byte(`{"payload":"not-printed"}`)}}); err != nil {
		t.Fatalf("wal.Append: %v", err)
	}
	if err := sp.Close(); err != nil {
		t.Fatal(err)
	}
	walLogPath := filepath.Join(ac.SpoolDir, "wal.log")
	f, err := os.OpenFile(walLogPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var partial [4]byte
	binary.BigEndian.PutUint32(partial[:], 0x52324C47)
	if _, err := f.Write(partial[:]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	historyDir := filepath.Join(ac.SpoolDir, "history")
	if err := os.MkdirAll(historyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(historyDir, "2026-12-19.jsonl")
	historyValid := []byte(`{"receipt":"hist-r1","raw":{"payload":""}}` + "\n")
	if err := os.WriteFile(historyPath, append(historyValid, []byte(`{"receipt":"torn`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ac.SpoolDir, "wal.log.tmp"), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 文件 outbox：1 条 pending + 撕裂尾 + 孤儿 compact 临时文件。
	writePendingOutboxLog(t, ac.OutboxDir)
	f, err = os.OpenFile(filepath.Join(ac.OutboxDir, "outbox.log"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0x01, 0x02, 0x03}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	staleCompact := filepath.Join(ac.OutboxDir, "outbox.log.compact-1700000000")
	if err := os.WriteFile(staleCompact, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	// filestore：1 条记录 + 孤儿临时文件 + 孤儿 stage 目录。
	fstore, err := filestore.Open(filestore.Config{Dir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := fstore.Put(ctx, "ns", "k", []byte("private-state-value")); err != nil {
		t.Fatal(err)
	}
	staleStateTemp := filepath.Join(stateDir, ".state-stale.tmp")
	if err := os.WriteFile(staleStateTemp, []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanStage := filepath.Join(filepath.Dir(stateDir), "."+filepath.Base(stateDir)+".stage-orphan")
	if err := os.MkdirAll(orphanStage, 0o700); err != nil {
		t.Fatal(err)
	}

	hashObserved := func() map[string][32]byte {
		out := make(map[string][32]byte)
		for _, dir := range []string{stateDir, ac.SpoolDir, ac.OutboxDir} {
			maps.Copy(out, hashTree(t, dir))
		}
		out[cfgPath] = hashFile(t, cfgPath)
		return out
	}
	beforeHashes := hashObserved()
	code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
	assertCode(t, code, 3, stdout, stderr)
	var report storageReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode inspect report %q: %v", stdout, err)
	}
	if report.Status != "warning" || report.Repair || len(report.Accounts) != 1 {
		t.Fatalf("inspect report = %+v", report)
	}
	ar := report.Accounts[0]
	if !ar.Spool.Truncated || ar.Spool.Records != 1 || ar.Spool.Pending != 1 || !ar.Spool.HistoryTornTail || ar.Spool.OrphanTempFiles == 0 {
		t.Fatalf("wal report = %+v", ar.Spool)
	}
	if !ar.Outbox.Truncated || ar.Outbox.Effects != 1 || ar.Outbox.Pending != 1 || ar.Outbox.OrphanTemps != 1 {
		t.Fatalf("outbox report = %+v", ar.Outbox)
	}
	if ar.Filestore.TempFiles != 1 || ar.Filestore.StageDirs != 1 || ar.Filestore.Entries != 1 || ar.Filestore.Namespaces != 1 {
		t.Fatalf("filestore report = %+v", ar.Filestore)
	}
	if strings.Contains(stdout, "private-state-value") || strings.Contains(stdout, "not-printed") {
		t.Fatalf("inspect leaked raw values: %s", stdout)
	}
	if got := hashObserved(); !equalHashMap(got, beforeHashes) {
		t.Fatal("inspect mode modified files on disk")
	}
	// 重复 inspect 输出字节一致（确定性 JSON）。
	code, stdout2, stderr2 := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
	assertCode(t, code, 3, stdout2, stderr2)
	if stdout != stdout2 {
		t.Fatalf("repeated inspect output differs:\n%s\n---\n%s", stdout, stdout2)
	}

	// 活跃租约持有者：repair 拒绝且不写文件。
	assigner, err := filelease.Open(filelease.Config{Dir: leaseDir, Owner: "live-owner"})
	if err != nil {
		t.Fatal(err)
	}
	held, err := assigner.Acquire(ctx, "account/"+accountKey, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = assigner.Release(context.Background(), held)
		_ = assigner.Close()
	})
	code, stdout, stderr = execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--repair", "--json", "--lease-protected", "--audit-path", auditPath)
	assertCode(t, code, 1, stdout, stderr)
	if !strings.Contains(strings.ToLower(stderr), "actively owned") && !strings.Contains(strings.ToLower(stderr), "held") {
		t.Fatalf("lease refusal stderr = %s", stderr)
	}
	if got := hashObserved(); !equalHashMap(got, beforeHashes) {
		t.Fatal("lease-refused repair modified files")
	}
	if err := assigner.Release(ctx, held); err != nil {
		t.Fatal(err)
	}
	_ = assigner.Close()

	// repair：安全恢复 WAL/outbox/filestore，保留有效数据并写审计。
	code, stdout, stderr = execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--repair", "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatalf("decode repair report %q: %v", stdout, err)
	}
	if !report.Repair || report.Status != "healthy" || report.Errors != 0 || report.Warnings != 0 {
		t.Fatalf("repair report = %+v", report)
	}
	ar = report.Accounts[0]
	if ar.Spool.Truncated || ar.Spool.OrphanTempFiles != 0 || ar.Spool.OrphanBackupFiles != 0 || ar.Spool.HistoryTornTail ||
		ar.Spool.Records != 1 || ar.Spool.Pending != 1 {
		t.Fatalf("wal after repair = %+v", ar.Spool)
	}
	if ar.Outbox.Truncated || ar.Outbox.Corrupted || ar.Outbox.OrphanTemps != 0 || ar.Outbox.Effects != 1 || ar.Outbox.Pending != 1 {
		t.Fatalf("outbox after repair = %+v", ar.Outbox)
	}
	if ar.Filestore.TempFiles != 0 || ar.Filestore.StageDirs != 0 || ar.Filestore.Entries != 1 {
		t.Fatalf("filestore after repair = %+v", ar.Filestore)
	}
	for _, gone := range []string{staleCompact, staleStateTemp, orphanStage} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan %s remains after repair: %v", gone, err)
		}
	}
	rawHistory, _ := os.ReadFile(historyPath)
	if string(rawHistory) != string(historyValid) {
		t.Fatalf("history after repair = %q, want %q", rawHistory, historyValid)
	}
	// 有效记录保留且存储可正常打开。
	reopened := openRawFilestore(t, stateDir)
	got, err := reopened.Get(ctx, "ns", "k")
	if err != nil || string(got) != "private-state-value" {
		t.Fatalf("filestore value after repair = (%q, %v)", got, err)
	}
	sp2, err := wal.Open(ac.SpoolDir)
	if err != nil {
		t.Fatalf("wal.Open after repair: %v", err)
	}
	if sp2.Stats().Pending != 1 {
		t.Fatalf("wal pending after repair = %d, want 1", sp2.Stats().Pending)
	}
	_ = sp2.Close()
	outboxInfo, err := fileoutbox.Inspect(ac.OutboxDir)
	if err != nil || outboxInfo.Pending != 1 || outboxInfo.Corrupted || outboxInfo.Truncated {
		t.Fatalf("outbox inspect after repair = (%+v, %v)", outboxInfo, err)
	}
	auditLog, err := control.OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	events, err := auditLog.Query(control.AuditFilter{Action: "storage.repair"})
	if err != nil || len(events) != 1 || events[0].Result != control.AuditResultSuccess || events[0].Account.Key() != accountKey {
		t.Fatalf("repair audit events = (%+v, %v)", events, err)
	}
	// 幂等：重复 repair 不再修改文件/追加审计。
	idemFiles := hashObserved()
	idemFiles[auditPath] = hashFile(t, auditPath)
	code, stdout, stderr = execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--repair", "--json", "--offline", "--audit-path", auditPath)
	assertCode(t, code, 0, stdout, stderr)
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Healthy || report.Accounts[0].Spool.Changed || report.Accounts[0].Outbox.Changed || report.Accounts[0].Filestore.Changed {
		t.Fatalf("idempotent repair report = %+v", report)
	}
	idemAfter := hashObserved()
	idemAfter[auditPath] = hashFile(t, auditPath)
	if !equalHashMap(idemAfter, idemFiles) {
		t.Fatal("idempotent repair modified files")
	}
}

func TestStorageInspectSQLiteIntegrityAndCorruptFilestore(t *testing.T) {
	ctx := context.Background()
	t.Run("sqlite read-only inspect", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{Root: root, StateBackend: "sqlite"})
		cfg := loadCLITestConfig(t, cfgPath)
		ac := cliAccountByKey(t, cfg, "default/onebot/10001")
		dbPath := filepath.Join(ac.StateDir, "state.db")
		store, err := sqlitestore.Open(sqlitestore.Config{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Put(ctx, "ns", "k1", []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := store.Put(ctx, "ns2", "k2", []byte("v2")); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		before := hashTree(t, root)
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 0, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatal(err)
		}
		if report.Status != "healthy" || len(report.Accounts) != 1 {
			t.Fatalf("sqlite report = %+v", report)
		}
		sq := report.Accounts[0].SQLite
		if sq.Status != "healthy" || !sq.Exists || !sq.IntegrityOK || !sq.SchemaOK || sq.Rows != 2 || sq.LiveRows != 2 || sq.Namespaces != 2 {
			t.Fatalf("sqlite bucket = %+v", sq)
		}
		if got := hashTree(t, root); !equalHashMap(got, before) {
			t.Fatal("sqlite inspect modified files")
		}
	})
	t.Run("corrupt filestore snapshot reported and repair refuses", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		corruptPath := filepath.Join(stateDir, "bad.json")
		if err := os.WriteFile(corruptPath, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := writeOpsConfig(t, opsTestConfigOptions{Root: root, Accounts: []cliTestAccount{{StateDir: stateDir}}})
		code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json")
		assertCode(t, code, 1, stdout, stderr)
		var report storageReport
		if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
			t.Fatal(err)
		}
		if report.Status != "error" || report.Accounts[0].Filestore.CorruptFiles != 1 || report.Accounts[0].Filestore.Status != "error" {
			t.Fatalf("corrupt report = %+v", report)
		}
		code, stdout, stderr = execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--repair", "--json", "--offline", "--audit-path", filepath.Join(root, "audit.jsonl"))
		assertCode(t, code, 1, stdout, stderr)
		if raw, err := os.ReadFile(corruptPath); err != nil || string(raw) != "{broken" {
			t.Fatalf("corrupt snapshot modified: %q %v", raw, err)
		}
	})
}

func writePendingOutboxLog(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	eff := effect.Effect{
		ID: "eff-1", DedupKey: "dedup-eff-1", ShardKey: "shard-1", Action: effect.ActionSend, Chat: event.Chat{ID: "chat-1"},
	}
	rawEffect, err := jsonx.Marshal(eff)
	if err != nil {
		t.Fatalf("marshal effect: %v", err)
	}
	payload := make([]byte, 8+len(rawEffect))
	binary.BigEndian.PutUint64(payload[:8], 1)
	copy(payload[8:], rawEffect)
	frame := make([]byte, 16+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], 0x45324F42) // "E2OB"
	binary.BigEndian.PutUint16(frame[4:6], 1)
	binary.BigEndian.PutUint16(frame[6:8], 1) // frameEffect
	binary.BigEndian.PutUint32(frame[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(frame[12:16], crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli)))
	copy(frame[16:], payload)
	path := filepath.Join(dir, "outbox.log")
	if err := os.WriteFile(path, frame, 0o600); err != nil {
		t.Fatalf("write outbox log: %v", err)
	}
}

func TestStorageInspectRedisStateEnvGated(t *testing.T) {
	rawURL := os.Getenv("REDIS_URL")
	if rawURL == "" {
		t.Skip("REDIS_URL not set; skipping Redis storage inspect test (explicit local skip)")
	}
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	ctx := context.Background()
	root := t.TempDir()
	tenant := testutil.UniqueName(t, "storage")
	accountKey := tenant + "/onebot/10001"
	cfgPath := writeOpsConfig(t, opsTestConfigOptions{
		Root:         root,
		Accounts:     []cliTestAccount{{Tenant: tenant, Platform: "onebot", Account: "10001"}},
		StateBackend: "redis", StateAddr: opt.Addr,
		RedisUsername: opt.Username, RedisPassword: opt.Password,
		SpoolBackend: "wal", OutboxBackend: "file", LeaseBackend: "memory",
	})
	cfg := loadCLITestConfig(t, cfgPath)
	ac := cliAccountByKey(t, cfg, accountKey)
	store, closeStore, err := app.BuildState(ctx, cfg, ac)
	if err != nil {
		t.Fatalf("BuildState redis: %v", err)
	}
	scoped := state.Scoped(store, accountKey)
	if err := scoped.Put(ctx, "ns", "k", []byte("v")); err != nil {
		t.Fatalf("seed redis state: %v", err)
	}
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() {
		keys, _ := client.Keys(context.Background(), "state:"+tenant+"/*").Result()
		if len(keys) > 0 {
			_ = client.Del(context.Background(), keys...).Err()
		}
		_ = client.Close()
	})
	code, stdout, stderr := execStorageCLI(t, ctx, "inspect", "--config", cfgPath, "--json", "--offline")
	assertCode(t, code, 0, stdout, stderr)
	var report storageReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(stdout)), &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "healthy" || len(report.Accounts) != 1 || report.Accounts[0].Redis == nil {
		t.Fatalf("redis report = %+v", report)
	}
	rs := report.Accounts[0].Redis
	if rs.Status != "healthy" || rs.Keys != 1 || rs.Namespaces != 1 || rs.InvalidKeys != 0 {
		t.Fatalf("redis bucket = %+v", rs)
	}
}
