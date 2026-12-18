package control

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func auditEvent(at time.Time, actor, action, result string) AuditEvent {
	return AuditEvent{
		Action: action, Actor: actor, Role: RoleOperator, Result: result,
		RemoteAddr: "127.0.0.1:1234", RequestID: "req-" + action, At: at,
	}
}

func TestFileAuditLogAppendAndQuery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	events := []AuditEvent{
		auditEvent(now.Add(-2*time.Minute), "alice", "plugin.reload", AuditResultSuccess),
		auditEvent(now.Add(-time.Minute), "bob", "plugin.disable", AuditResultConflict),
		auditEvent(now, "alice", "job.run", AuditResultFailure),
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if store.Path() != path {
		t.Fatalf("Path = %q", store.Path())
	}

	all, err := store.Query(AuditFilter{})
	if err != nil {
		t.Fatalf("Query all: %v", err)
	}
	if len(all) != 3 || all[0].Action != "job.run" || all[2].Action != "plugin.reload" {
		t.Fatalf("query order = %+v", all)
	}

	alice, _ := store.Query(AuditFilter{Actor: "ALICE"})
	if len(alice) != 2 {
		t.Fatalf("alice events = %d", len(alice))
	}
	byAction, _ := store.Query(AuditFilter{Action: "plugin.disable"})
	if len(byAction) != 1 || byAction[0].Actor != "bob" {
		t.Fatalf("action filter = %+v", byAction)
	}
	failed, _ := store.Query(AuditFilter{Result: AuditResultFailure})
	if len(failed) != 1 || failed[0].Action != "job.run" {
		t.Fatalf("result filter = %+v", failed)
	}
	since, _ := store.Query(AuditFilter{Since: now.Add(-90 * time.Second)})
	if len(since) != 2 {
		t.Fatalf("since filter = %d", len(since))
	}
	until, _ := store.Query(AuditFilter{Until: now.Add(-90 * time.Second)})
	if len(until) != 1 || until[0].Action != "plugin.reload" {
		t.Fatalf("until filter = %+v", until)
	}
	limited, _ := store.Query(AuditFilter{Limit: 2})
	if len(limited) != 2 || limited[0].Action != "job.run" || limited[1].Action != "plugin.disable" {
		t.Fatalf("limit = %+v", limited)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Append(events[0]); err == nil {
		t.Fatal("Append after Close should fail")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestFileAuditLogSkipsMalformedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Append(auditEvent(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), "alice", "plugin.reload", AuditResultSuccess)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := file.WriteString("{not json}\n"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	_ = file.Close()
	store, err = OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Append(auditEvent(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), "bob", "job.run", AuditResultFailure)); err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	events, err := store.Query(AuditFilter{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2 (malformed line skipped)", len(events))
	}
}

func TestAuditQueryEndpointFilters(t *testing.T) {
	var (
		mu       sync.Mutex
		seen     []AuditEvent
		operator = "operator-token"
	)
	store, err := OpenFileAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Tokens = []TokenRule{
			{Name: "operator-bot", Token: operator, Role: RoleOperator},
			{Name: "viewer-bot", Token: "viewer-token", Role: RoleViewer},
		}
		cfg.AuditStore = store
		cfg.Audit = func(event AuditEvent) {
			mu.Lock()
			seen = append(seen, event)
			mu.Unlock()
		}
	})
	do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=default/onebot/10001", Token: operator})
	do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/plugins/missing/reload?account=default/onebot/10001", Token: operator})
	// operator 不能重载配置：产生一条 action=config.reload 的 denied 审计。
	do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/reload", Token: operator})

	query := func(raw string) logsResponse {
		t.Helper()
		result := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs?" + raw, Token: "viewer-token"})
		if result.Status != http.StatusOK {
			t.Fatalf("logs %s = %d %s", raw, result.Status, result.Body)
		}
		var resp logsResponse
		if err := jsonx.Unmarshal(result.Body, &resp); err != nil {
			t.Fatalf("decode logs: %v", err)
		}
		return resp
	}

	if got := query("action=plugin.reload"); len(got.Events) != 2 {
		t.Fatalf("plugin.reload events = %d", len(got.Events))
	}
	if got := query("action=plugin.reload&result=success"); len(got.Events) != 1 || got.Events[0].Status != http.StatusOK {
		t.Fatalf("success events = %+v", got.Events)
	}
	if got := query("action=config.reload&result=denied"); len(got.Events) != 1 || got.Events[0].Role != RoleOperator {
		t.Fatalf("denied events = %+v", got.Events)
	}
	if got := query("actor=operator-bot&limit=1"); len(got.Events) != 1 {
		t.Fatalf("limit events = %d", len(got.Events))
	}
	future := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if got := query("since=" + url.QueryEscape(future)); len(got.Events) != 0 {
		t.Fatalf("future since events = %d", len(got.Events))
	}
	if got := query("since=0&until=" + url.QueryEscape(future)); len(got.Events) != 3 {
		t.Fatalf("range events = %d", len(got.Events))
	}
	for _, raw := range []string{"since=yesterday", "until=bad", "limit=0", "limit=abc", "since=" + url.QueryEscape(future) + "&until=0"} {
		if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs?" + raw, Token: "viewer-token"}); got.Status != http.StatusBadRequest {
			t.Fatalf("bad filter %q = %d, want 400", raw, got.Status)
		}
	}

	mu.Lock()
	count := len(seen)
	mu.Unlock()
	if count < 3 {
		t.Fatalf("audit callback events = %d", count)
	}
}

func TestFileAuditLogSurvivesRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Append(auditEvent(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), "alice", "plugin.reload", AuditResultSuccess)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// 模拟 logrotate：重命名旧文件后，下一条记录应写入新文件而不是旧 inode。
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := store.Append(auditEvent(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), "bob", "job.run", AuditResultFailure)); err != nil {
		t.Fatalf("Append after rotation: %v", err)
	}
	events, err := store.Query(AuditFilter{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(events) != 1 || events[0].Actor != "bob" {
		t.Fatalf("post-rotation events = %+v", events)
	}
}

// failingAuditStore 用于确认审计失败不影响业务响应。
type failingAuditStore struct{}

func (failingAuditStore) Append(AuditEvent) error { return errors.New("disk full") }
func (failingAuditStore) Query(AuditFilter) ([]AuditEvent, error) {
	return nil, errors.New("disk full")
}

func TestAuditStoreFailureDoesNotFailMutation(t *testing.T) {
	var buf bytes.Buffer
	oldOutput, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	})

	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.AuditStore = failingAuditStore{}
	})
	result := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
	})
	if result.Status != http.StatusOK {
		t.Fatalf("mutation with failing audit = %d %s", result.Status, result.Body)
	}
	if !strings.Contains(buf.String(), "disk full") {
		t.Fatalf("audit failure not logged: %q", buf.String())
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs"}); got.Status != http.StatusInternalServerError {
		t.Fatalf("logs with failing store = %d", got.Status)
	}
}

// TestAuditFileRedaction 检查审计文件不含 token，且 target 中的 token 被替换。
func TestAuditFileRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(path)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const secret = "plugin-secret-9x"
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Tokens = []TokenRule{{Name: "operator-bot", Token: secret, Role: RoleOperator}}
		cfg.AuditStore = store
	})
	// 插件名恰好等于 token，确保 target 也会被脱敏。
	got := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/" + secret + "/reload?account=default/onebot/10001",
		Token:  secret,
	})
	if got.Status != http.StatusOK {
		t.Fatalf("reload = %d %s", got.Status, got.Body)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("audit file leaked token:\n%s", raw)
	}
	if !bytes.Contains(raw, []byte(redactedValue)) {
		t.Fatalf("audit file missing redaction marker:\n%s", raw)
	}
}

// TestNoSecretsInFallbackLog 确认没有 AuditStore 时标准日志也不泄露 token。
func TestNoSecretsInFallbackLog(t *testing.T) {
	var buf bytes.Buffer
	oldOutput, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	})

	const secret = "fallback-secret-1"
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Tokens = []TokenRule{{Name: "operator-bot", Token: secret, Role: RoleOperator}}
		// 显式关闭回调，验证没有 AuditStore 时的标准日志 fallback。
		cfg.Audit = nil
	})
	result := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
		Token:  secret,
	})
	if result.Status != http.StatusOK {
		t.Fatalf("reload = %d %s", result.Status, result.Body)
	}
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("fallback log leaked token: %q", buf.String())
	}
	if !strings.Contains(buf.String(), `"actor":"operator-bot"`) {
		t.Fatalf("fallback log missing actor: %q", buf.String())
	}
}

func TestAuditEventAccountOmittedForNonAccountActions(t *testing.T) {
	raw, err := jsonx.Marshal(AuditEvent{Action: "config.reload", Result: AuditResultSuccess})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if bytes.Contains(raw, []byte(`"account"`)) {
		t.Fatalf("zero account should be omitted: %s", raw)
	}
	raw, err = jsonx.Marshal(AuditEvent{
		Action: "drain", Account: identity.AccountRef{Tenant: "t", Platform: "p", Account: "a"},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"account":{"tenant":"t","platform":"p","account":"a"}`)) {
		t.Fatalf("account missing: %s", raw)
	}
}

func TestLogsEndpointWithoutStoreIs404(t *testing.T) {
	_, base := setupWriteServer(t, nil)
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs"}); got.Status != http.StatusNotFound {
		t.Fatalf("logs without store = %d", got.Status)
	}
}
