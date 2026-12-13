package control

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestRBACMatrix(t *testing.T) {
	fake := &fakeWrites{}
	var (
		mu        sync.Mutex
		auditSeen []AuditEvent
		viewer    = "viewer-token"
		operator  = "operator-token"
		owner     = "owner-token"
	)
	cfg := writeTestConfig()
	fake.install(&cfg)
	cfg.Tokens = []TokenRule{
		{Name: "viewer-bot", Token: viewer, Role: RoleViewer},
		{Name: "operator-bot", Token: operator, Role: RoleOperator},
		{Name: "owner-bot", Token: owner, Role: RoleOwner},
	}
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg.AuditStore = store
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		auditSeen = append(auditSeen, event)
		mu.Unlock()
	}
	_, base := startServer(t, cfg)

	// 只读端点对 viewer 必须保持可用。
	for _, path := range []string{"/api/v1/accounts", "/api/v1/leases", "/api/v1/shards", "/metrics"} {
		if got := do(t, requestSpec{Method: http.MethodGet, URL: base + path, Token: viewer}); got.Status != http.StatusOK {
			t.Fatalf("viewer GET %s = %d %s", path, got.Status, got.Body)
		}
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/healthz"}); got.Status != http.StatusOK {
		t.Fatalf("healthz = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/accounts"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated accounts = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/metrics", Token: "nope"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("unknown token metrics = %d", got.Status)
	}

	writes := []struct {
		name     string
		method   string
		path     string
		viewer   int
		operator int
		owner    int
		unknown  int
		unauthed int
	}{
		{"plugin reload", http.MethodPost, "/api/v1/plugins/ping/reload?account=default/onebot/10001",
			http.StatusForbidden, http.StatusOK, http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized},
		{"fsm cancel", http.MethodPost, "/api/v1/fsm/default/onebot/10001/flip/chat/user/cancel",
			http.StatusForbidden, http.StatusOK, http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized},
		{"job run", http.MethodPost, "/api/v1/jobs/default/onebot/10001/job/run",
			http.StatusForbidden, http.StatusOK, http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized},
		{"drain", http.MethodPost, "/api/v1/accounts/default/onebot/10001/drain",
			http.StatusForbidden, http.StatusOK, http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized},
		{"config reload", http.MethodPost, "/api/v1/config/reload",
			http.StatusForbidden, http.StatusForbidden, http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized},
	}
	for _, tt := range writes {
		t.Run(tt.name, func(t *testing.T) {
			eventsBefore, fsmBefore, jobsBefore, drainBefore, configBefore := fake.snapshot()

			if got := do(t, requestSpec{Method: tt.method, URL: base + tt.path, Token: viewer}); got.Status != tt.viewer {
				t.Fatalf("viewer %s = %d, want %d: %s", tt.name, got.Status, tt.viewer, got.Body)
			}
			// viewer 的拒绝必须发生在回调之前。
			eventsAfter, fsmAfter, jobsAfter, drainAfter, configAfter := fake.snapshot()
			if eventsAfter != eventsBefore || fsmAfter != fsmBefore || jobsAfter != jobsBefore ||
				drainAfter != drainBefore || configAfter != configBefore {
				t.Fatalf("viewer %s invoked a write callback", tt.name)
			}

			if got := do(t, requestSpec{Method: tt.method, URL: base + tt.path, Token: operator}); got.Status != tt.operator {
				t.Fatalf("operator %s = %d, want %d: %s", tt.name, got.Status, tt.operator, got.Body)
			}
			if got := do(t, requestSpec{Method: tt.method, URL: base + tt.path, Token: owner}); got.Status != tt.owner {
				t.Fatalf("owner %s = %d, want %d: %s", tt.name, got.Status, tt.owner, got.Body)
			}
			if got := do(t, requestSpec{Method: tt.method, URL: base + tt.path, Token: "unknown-token"}); got.Status != tt.unknown {
				t.Fatalf("unknown token %s = %d, want %d", tt.name, got.Status, tt.unknown)
			}
			if got := do(t, requestSpec{Method: tt.method, URL: base + tt.path}); got.Status != tt.unauthed {
				t.Fatalf("missing token %s = %d, want %d", tt.name, got.Status, tt.unauthed)
			}
		})
	}

	// 审计记录必须带 actor/role/result，且 denied 记录可区分 viewer 与 operator。
	mu.Lock()
	seen := append([]AuditEvent(nil), auditSeen...)
	mu.Unlock()
	var viewerDenied, operatorDenied, unauthorized bool
	for _, event := range seen {
		if event.Result == AuditResultDenied && event.Role == RoleViewer && event.Actor == "viewer-bot" {
			viewerDenied = true
		}
		if event.Result == AuditResultDenied && event.Role == RoleOperator && event.Action == "config.reload" {
			operatorDenied = true
		}
		if event.Result == AuditResultUnauthorized && event.Actor == "unknown" {
			unauthorized = true
		}
	}
	if !viewerDenied || !operatorDenied || !unauthorized {
		t.Fatalf("audit missing denied/unauthorized records: viewer=%t operator=%t unauthorized=%t (%d events)",
			viewerDenied, operatorDenied, unauthorized, len(seen))
	}

	// 审计查询端点对 viewer 开放。
	logs := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs?limit=10", Token: viewer})
	if logs.Status != http.StatusOK {
		t.Fatalf("viewer logs = %d %s", logs.Status, logs.Body)
	}
	var response logsResponse
	if err := jsonx.Unmarshal(logs.Body, &response); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if len(response.Events) == 0 || len(response.Events) > 10 {
		t.Fatalf("logs events = %d", len(response.Events))
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/logs"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated logs = %d", got.Status)
	}

	// 审计文件必须包含 actor/role 但不包含任何 token。
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("ReadFile audit: %v", err)
	}
	for _, token := range []string{viewer, operator, owner} {
		if bytes.Contains(raw, []byte(token)) {
			t.Fatalf("audit file leaked token %q:\n%s", token, raw)
		}
	}
	if !bytes.Contains(raw, []byte(`"actor":"viewer-bot"`)) || !bytes.Contains(raw, []byte(`"role":"viewer"`)) {
		t.Fatalf("audit file missing actor/role:\n%s", raw)
	}
}

func TestLegacyTokenIsOwner(t *testing.T) {
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Token = "legacy-owner"
	})
	result := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/config/reload", Token: "legacy-owner"})
	if result.Status != http.StatusOK {
		t.Fatalf("legacy owner config reload = %d %s", result.Status, result.Body)
	}
	if resp := decodeMutation(t, result.Body); resp.Config == nil || !resp.Config.Applied ||
		len(resp.Config.RestartRequired) != 1 || resp.Role != RoleOwner {
		t.Fatalf("config reload response = %+v", resp)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/accounts", Token: "legacy-owner"}); got.Status != http.StatusOK {
		t.Fatalf("legacy owner read = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/accounts", Token: "other"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", got.Status)
	}
}

func TestTokenRotation(t *testing.T) {
	// 轮换第一步：旧 token 与新 token 同时有效。
	fake := &fakeWrites{}
	_, base := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Tokens = []TokenRule{
			{Name: "old", Token: "old-token", Role: RoleOperator},
			{Name: "new", Token: "new-token", Role: RoleOperator},
		}
	})
	for _, token := range []string{"old-token", "new-token"} {
		if got := do(t, requestSpec{Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=default/onebot/10001", Token: token}); got.Status != http.StatusOK {
			t.Fatalf("token %s = %d %s", token, got.Status, got.Body)
		}
	}

	// 轮换第二步：只保留新 token，旧 token 立即失效。
	_, rotated := setupWriteServer(t, func(cfg *Config) {
		fake.install(cfg)
		cfg.Tokens = []TokenRule{{Name: "new", Token: "new-token", Role: RoleOperator}}
	})
	if got := do(t, requestSpec{Method: http.MethodPost, URL: rotated + "/api/v1/plugins/ping/reload?account=default/onebot/10001", Token: "old-token"}); got.Status != http.StatusUnauthorized {
		t.Fatalf("rotated old token = %d", got.Status)
	}
	if got := do(t, requestSpec{Method: http.MethodPost, URL: rotated + "/api/v1/plugins/ping/reload?account=default/onebot/10001", Token: "new-token"}); got.Status != http.StatusOK {
		t.Fatalf("rotated new token = %d %s", got.Status, got.Body)
	}
}

func TestTokenRuleValidation(t *testing.T) {
	tests := []struct {
		name   string
		legacy string
		rules  []TokenRule
	}{
		{"empty token", "", []TokenRule{{Name: "x", Token: "", Role: RoleViewer}}},
		{"empty name", "", []TokenRule{{Name: " ", Token: "x", Role: RoleViewer}}},
		{"invalid role", "", []TokenRule{{Name: "x", Token: "x", Role: Role("admin")}}},
		{"duplicate name", "", []TokenRule{
			{Name: "x", Token: "a", Role: RoleViewer},
			{Name: "X", Token: "b", Role: RoleViewer},
		}},
		{"duplicate secret", "", []TokenRule{
			{Name: "a", Token: "same", Role: RoleViewer},
			{Name: "b", Token: "same", Role: RoleOperator},
		}},
		{"legacy duplicate", "legacy", []TokenRule{{Name: "admin", Token: "legacy", Role: RoleOwner}}},
		{"whitespace secret", "", []TokenRule{{Name: "x", Token: "a b", Role: RoleViewer}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NormalizeTokenRules(tt.legacy, tt.rules); err == nil {
				t.Fatal("expected validation error")
			}
			if _, err := New(Config{Node: "n", Addr: "127.0.0.1:0", Token: tt.legacy, Tokens: tt.rules}); err == nil {
				t.Fatal("New should reject invalid token rules")
			}
		})
	}

	if _, err := New(Config{Node: "n", Addr: "0.0.0.0:0", Tokens: []TokenRule{{Name: "v", Token: "x", Role: RoleViewer}}}); err != nil {
		t.Fatalf("named token should allow public listen: %v", err)
	}
	if _, err := New(Config{Node: "n", Addr: "0.0.0.0:0"}); err == nil {
		t.Fatal("public listen without token should fail")
	}
}

func TestAuthAgainstRealContext(t *testing.T) {
	// 直接覆盖 actor 注入，确保处理链不依赖全局状态。
	ctx := context.Background()
	actor := Actor{Name: "alice", Role: RoleOperator, Source: "token"}
	got, ok := ActorFromContext(WithActor(ctx, actor))
	if !ok || got != actor {
		t.Fatalf("actor round trip = %+v %t", got, ok)
	}
	if _, ok := ActorFromContext(ctx); ok {
		t.Fatal("empty context must not contain an actor")
	}
}
