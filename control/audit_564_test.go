package control

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func mustAuditLine564(t *testing.T, event AuditEvent) string {
	t.Helper()
	raw, err := jsonx.Marshal(event)
	if err != nil {
		t.Fatalf("marshal audit event: %v", err)
	}
	return string(raw) + "\n"
}

// TestDecodeAuditLineStructuralMarkers564 覆盖明文 marker、合法密文与伪加密包装
// 的分类矩阵；加密识别必须基于顶层结构而非子串。
func TestDecodeAuditLineStructuralMarkers564(t *testing.T) {
	at := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	plain := AuditEvent{
		Action: "http.post",
		Target: "/remilia_encrypted",
		Error:  `sealed field mentions "sealed" and remilia_encrypted`,
		Result: AuditResultUnauthorized,
		At:     at,
	}
	raw, err := jsonx.Marshal(plain)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded AuditEvent
	if err := decodeAuditLine(raw, nil, "", &decoded); err != nil {
		t.Fatalf("plaintext marker line rejected: %v (%s)", err, raw)
	}
	if decoded.Target != plain.Target || decoded.Error != plain.Error || decoded.Action != plain.Action {
		t.Fatalf("decoded marker event = %+v", decoded)
	}

	ring := auditTestRing(t, "k1", map[string]byte{"k1": 0x31})
	plainRaw, err := jsonx.Marshal(plain)
	if err != nil {
		t.Fatalf("Marshal plain: %v", err)
	}
	encrypted, err := encodeEncryptedAuditLine(ring, "audit", plainRaw)
	if err != nil {
		t.Fatalf("encodeEncryptedAuditLine: %v", err)
	}
	var fromEncrypted AuditEvent
	if err := decodeAuditLine(encrypted, ring, "audit", &fromEncrypted); err != nil {
		t.Fatalf("valid encrypted line rejected: %v", err)
	}
	if fromEncrypted.Target != plain.Target || fromEncrypted.Error != plain.Error {
		t.Fatalf("decrypted event = %+v", fromEncrypted)
	}

	// 伪加密/畸形包装行必须被识别为 malformed（普通损坏行，Query 跳过），
	// 而不是 authentic wrapper 的 typed decrypt error。
	pseudo := []string{
		`{"remilia_encrypted":1}`,
		`{"sealed":"not-a-wrapper"}`,
		`{"remilia_encrypted":1,"sealed":123}`,
		`{"remilia_encrypted":2,"sealed":"YWJj"}`,
		`{"remilia_encrypted":1,"sealed":""}`,
		`{"remilia_encrypted":1,"sealed":"YWJj","extra":true}`,
		`{"remilia_encrypted":"1","sealed":"YWJj"}`,
	}
	for _, line := range pseudo {
		var out AuditEvent
		err := decodeAuditLine([]byte(line), ring, "audit", &out)
		if err == nil {
			t.Fatalf("pseudo wrapper accepted as event %+v: %s", out, line)
		}
		if isEncryptedAuditError(err) {
			t.Fatalf("pseudo wrapper classified as fatal encrypted error %v: %s", err, line)
		}
	}
}

// TestFileAuditLogQuerySkipsPseudoEncryptedLines564 验证伪加密/畸形行被跳过且
// 其他明文 marker 记录正常返回；重复查询与重启后结果一致。
func TestFileAuditLogQuerySkipsPseudoEncryptedLines564(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	at := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	oldOutput, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	})
	content := strings.Join([]string{
		mustAuditLine564(t, AuditEvent{Action: "first.sealed", Target: "/remilia_encrypted", Error: `{"sealed":"x"}`, Result: AuditResultSuccess, At: at}),
		`{"remilia_encrypted":1}`,
		`{"sealed":"pseudo"}`,
		"{not json}",
		`{"remilia_encrypted":1,"sealed":"!!!not-base64!!!"}`,
		mustAuditLine564(t, AuditEvent{Action: "second.marker", Target: "/normal", Error: "remilia_encrypted and \"sealed\"", Result: AuditResultFailure, At: at.Add(time.Second)}),
		`{"remilia_encrypted":1,"sealed":123}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for attempt := range 2 {
		events, err := store.Query(AuditFilter{})
		if err != nil {
			t.Fatalf("Query attempt %d: %v", attempt, err)
		}
		if len(events) != 2 || events[0].Action != "second.marker" || events[1].Action != "first.sealed" {
			t.Fatalf("Query attempt %d events = %+v", attempt, events)
		}
	}
	if !strings.Contains(buf.String(), "skip malformed record") {
		t.Fatalf("skipped malformed/pseudo lines were not logged: %q", buf.String())
	}
	// 重启后（重新打开文件）仍可读。
	reopened, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	events, err := reopened.Query(AuditFilter{})
	if err != nil || len(events) != 2 {
		t.Fatalf("Query after reopen = (%+v, %v)", events, err)
	}
}

// TestUnauthenticatedPostCannotPoisonLogsEndpoint564 复现 #564 端到端攻击链：
// 未鉴权 POST /remilia_encrypted 写入审计后，认证 GET /api/v1/logs 必须仍为 200。
func TestUnauthenticatedPostCannotPoisonLogsEndpoint564(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Tokens = []TokenRule{{Name: "viewer-bot", Token: "viewer-token", Role: RoleViewer}}
		cfg.AuditStore = store
		cfg.Audit = nil
	})
	poison := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/remilia_encrypted",
	})
	if poison.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated poison POST = %d %s", poison.Status, poison.Body)
	}
	// 另一条带 "sealed" 路径的未鉴权写操作也不应破坏后续查询。
	sealed := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + `/sealed`,
	})
	if sealed.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated sealed POST = %d %s", sealed.Status, sealed.Body)
	}
	got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs?limit=20", Token: "viewer-token"})
	if got.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/logs after poison = %d %s", got.Status, got.Body)
	}
	var response logsResponse
	if err := jsonx.Unmarshal(got.Body, &response); err != nil {
		t.Fatalf("decode logs response: %v", err)
	}
	var sawEncryptedPath bool
	for _, event := range response.Events {
		if event.Result == AuditResultUnauthorized && event.Target == "/remilia_encrypted" {
			sawEncryptedPath = true
		}
	}
	if !sawEncryptedPath {
		t.Fatalf("GET /api/v1/logs missing unauthorized audit event: %s", got.Body)
	}
	// 查询结果稳定且审计文件仍可逐行解析。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var event AuditEvent
		if err := jsonx.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("audit file contains unparsable line %q: %v", line, err)
		}
	}
}

// TestFileAuditLogConcurrentMarkerAppendAndQuery564 验证含 marker 的并发追加与
// 查询在 -race 下无数据竞争、无错误且记录不丢失。
func TestFileAuditLogConcurrentMarkerAppendAndQuery564(t *testing.T) {
	store, err := OpenFileAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	const writers, perWriter = 3, 10
	start := make(chan struct{})
	errCh := make(chan error, writers+2)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := range perWriter {
				event := AuditEvent{
					Action: "http.post", Target: "/remilia_encrypted",
					Error: `quote "sealed" sentinel`, Result: AuditResultUnauthorized,
					RequestID: "req", At: at.Add(time.Duration(w*perWriter+i) * time.Millisecond),
				}
				if err := store.Append(event); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	for range 2 {
		wg.Go(func() {
			<-start
			for range 10 {
				if _, err := store.Query(AuditFilter{Limit: maxAuditLimit}); err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent append/query: %v", err)
	}
	events, err := store.Query(AuditFilter{Limit: maxAuditLimit})
	if err != nil {
		t.Fatalf("final Query: %v", err)
	}
	if len(events) != writers*perWriter {
		t.Fatalf("final events = %d, want %d", len(events), writers*perWriter)
	}
}
