package control

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

func auditTestRing(t *testing.T, active string, keys map[string]byte) *envelope.Keyring {
	t.Helper()
	var list []envelope.Key
	for id, fill := range keys {
		list = append(list, envelope.Key{ID: id, Material: bytes.Repeat([]byte{fill}, 32)})
	}
	ring, err := envelope.NewKeyring(active, list...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func TestEncryptedFileAuditLogRotationMigrationAndTypedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	ring1 := auditTestRing(t, "k1", map[string]byte{"k1": 0x11})
	log1, err := OpenEncryptedFileAuditLog(path, ring1, "audit")
	if err != nil {
		t.Fatalf("OpenEncryptedFileAuditLog: %v", err)
	}
	if !log1.Encrypted() {
		t.Fatal("encrypted audit log reported unencrypted")
	}
	const sentinel = "AUDIT-RECORD-SENTINEL-429"
	first := AuditEvent{Action: "config.write", Target: "config", Actor: "owner", Result: AuditResultSuccess, Error: sentinel, At: testAuditTime()}
	if err := log1.Append(first); err != nil {
		t.Fatalf("Append encrypted: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte(sentinel)) || bytes.Contains(raw, []byte("config.write")) {
		t.Fatalf("encrypted audit file leaked plaintext: %s", raw)
	}
	events, err := log1.Query(AuditFilter{})
	if err != nil || len(events) != 1 || events[0].Error != sentinel {
		t.Fatalf("Query encrypted = (%+v, %v)", events, err)
	}

	// 追加历史明文记录（未加密旧版本写入），加密日志仍可查询。
	legacy := AuditEvent{Action: "drain", Actor: "legacy", Result: AuditResultSuccess, Error: "legacy-row", At: testAuditTime()}
	legacyRaw, err := jsonx.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("OpenFile append: %v", err)
	}
	if _, err := f.Write(append(legacyRaw, '\n')); err != nil {
		t.Fatalf("append legacy: %v", err)
	}
	_ = f.Close()
	events, err = log1.Query(AuditFilter{})
	if err != nil || len(events) != 2 {
		t.Fatalf("Query with legacy = (%d, %v)", len(events), err)
	}

	// 轮换：保留旧 key 读取旧密文，新写入使用 active key。
	ring2 := auditTestRing(t, "k2", map[string]byte{"k1": 0x11, "k2": 0x22})
	log2, err := OpenEncryptedFileAuditLog(path, ring2, "audit")
	if err != nil {
		t.Fatalf("OpenEncryptedFileAuditLog rotated: %v", err)
	}
	second := AuditEvent{Action: "config.reload", Actor: "owner", Result: AuditResultSuccess, Error: "new-row", At: testAuditTime()}
	if err := log2.Append(second); err != nil {
		t.Fatalf("Append rotated: %v", err)
	}
	events, err = log2.Query(AuditFilter{})
	if err != nil || len(events) != 3 {
		t.Fatalf("Query rotated = (%d, %v)", len(events), err)
	}
	// 迁移历史明文与旧 key 行为 active key；重复执行幂等（字节不变）。
	migrated, err := MigrateFileAuditLog(path, ring2, "audit")
	if err != nil || migrated != 2 {
		t.Fatalf("MigrateFileAuditLog = (%d, %v), want 2", migrated, err)
	}
	afterFirst, _ := os.ReadFile(path)
	migrated, err = MigrateFileAuditLog(path, ring2, "audit")
	if err != nil || migrated != 0 {
		t.Fatalf("second MigrateFileAuditLog = (%d, %v), want 0", migrated, err)
	}
	afterSecond, _ := os.ReadFile(path)
	if !bytes.Equal(afterFirst, afterSecond) {
		t.Fatal("idempotent migration changed bytes")
	}
	// 移除旧 key 后所有记录仍可读。
	ring3 := auditTestRing(t, "k2", map[string]byte{"k2": 0x22})
	log3, err := OpenEncryptedFileAuditLog(path, ring3, "audit")
	if err != nil {
		t.Fatalf("OpenEncryptedFileAuditLog only new: %v", err)
	}
	events, err = log3.Query(AuditFilter{})
	if err != nil || len(events) != 3 {
		t.Fatalf("Query after remove old key = (%d, %v)", len(events), err)
	}
	// 同 key id 错误材料 -> ErrWrongKey；损坏行 -> ErrCorrupt。
	wrongRing := auditTestRing(t, "k2", map[string]byte{"k2": 0x99})
	wrongLog, err := OpenEncryptedFileAuditLog(path, wrongRing, "audit")
	if err != nil {
		t.Fatalf("Open wrong: %v", err)
	}
	if _, err := wrongLog.Query(AuditFilter{}); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("wrong key Query = %v, want ErrWrongKey", err)
	}
	wrongScope, err := OpenEncryptedFileAuditLog(path, ring3, "other-scope")
	if err != nil {
		t.Fatalf("Open wrong scope: %v", err)
	}
	if _, err := wrongScope.Query(AuditFilter{}); !errors.Is(err, envelope.ErrScopeMismatch) {
		t.Fatalf("wrong scope Query = %v, want ErrScopeMismatch", err)
	}
	corrupted := append([]byte(nil), afterSecond...)
	sealedField := bytes.Index(corrupted, []byte(`"sealed":"`))
	if sealedField < 0 || sealedField+len(`"sealed":"`)+10 >= len(corrupted) {
		t.Fatal("missing sealed field")
	}
	tamperAt := sealedField + len(`"sealed":"`) + 10
	corrupted[tamperAt] ^= 0x01
	if err := os.WriteFile(path, corrupted, 0o600); err != nil {
		t.Fatalf("WriteFile corrupted: %v", err)
	}
	corruptLog, err := OpenEncryptedFileAuditLog(path, ring3, "audit")
	if err != nil {
		t.Fatalf("Open corrupt: %v", err)
	}
	if _, err := corruptLog.Query(AuditFilter{}); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("corrupt Query = %v, want ErrCorrupt", err)
	}
}

func testAuditTime() time.Time {
	return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
}

type memoryAuditStore struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (m *memoryAuditStore) Append(event AuditEvent) error {
	m.mu.Lock()
	m.events = append(m.events, event)
	m.mu.Unlock()
	return nil
}

func (m *memoryAuditStore) Query(AuditFilter) ([]AuditEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AuditEvent, len(m.events))
	copy(out, m.events)
	return out, nil
}

func (m *memoryAuditStore) addRaw(event AuditEvent) {
	m.mu.Lock()
	m.events = append(m.events, event)
	m.mu.Unlock()
}

func TestAdminResponsesAuditAndDoctorRedactConfiguredSecrets(t *testing.T) {
	const sentinel = "ADMIN-SURFACE-SENTINEL-429"
	const rotated = "ROTATED-SENTINEL-429"
	store := &memoryAuditStore{}
	server, err := New(Config{
		Node:       "redact-node",
		Addr:       "127.0.0.1:0",
		AuditStore: store,
		Secrets:    []string{sentinel},
		SecretValues: func() []string {
			return []string{rotated}
		},
		Doctor: func(context.Context) doctor.Report {
			return doctor.Report{
				Node: "redact-node",
				Checks: []doctor.Check{{
					Name: "leak", Status: doctor.StatusFail,
					Message: "doctor leak " + sentinel + " / " + rotated,
					Details: map[string]any{"value": sentinel},
				}},
				Summary: doctor.Summary{Fail: 1},
			}
		},
	})
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop(context.Background()) })
	base := "http://" + server.Addr()

	// 写操作审计：落盘/回调前已脱敏。
	server.audit(AuditEvent{
		Action: "config.write", Target: sentinel, Actor: "owner",
		Result: AuditResultFailure, Error: "failed for " + sentinel + " and " + rotated,
	})
	store.mu.Lock()
	stored := append([]AuditEvent(nil), store.events...)
	store.mu.Unlock()
	if len(stored) != 1 {
		t.Fatalf("stored audit events = %d", len(stored))
	}
	rawStored, _ := jsonx.Marshal(stored[0])
	if bytes.Contains(rawStored, []byte(sentinel)) || bytes.Contains(rawStored, []byte(rotated)) {
		t.Fatalf("stored audit record leaked secret: %s", rawStored)
	}
	// 模拟历史未脱敏记录通过 /api/v1/logs 返回，响应仍应被脱敏中间件清洗。
	store.addRaw(AuditEvent{Action: "legacy." + sentinel, Result: AuditResultSuccess, Error: rotated})

	for _, path := range []string{"/api/v1/logs", "/api/v1/doctor"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if bytes.Contains(body, []byte(sentinel)) || bytes.Contains(body, []byte(rotated)) {
			t.Fatalf("GET %s leaked secret: %s", path, body)
		}
		if !bytes.Contains(body, []byte("[redacted]")) && !bytes.Contains(body, []byte("<redacted>")) && path == "/api/v1/logs" {
			t.Fatalf("GET %s expected redaction marker: %s", path, body)
		}
	}
}
