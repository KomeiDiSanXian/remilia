package control

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func configWriteSuccessResult() ConfigWriteResult {
	return ConfigWriteResult{
		Persisted:       true,
		Applied:         true,
		ChangedSections: []string{"logging", "accounts"},
		AppliedSections: []string{"logging"},
		RestartRequired: []string{"accounts"},
		Changes: []ConfigChange{
			{Path: "logging.level", Previous: "info", Current: "debug"},
		},
		Status: ReloadStatus{
			LastSuccess:     time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC),
			RestartRequired: []string{"accounts"},
		},
	}
}

// TestConfigWriteRequiresOwnerRBACAndAudits 验证 PUT /api/v1/config 的 RBAC：
// viewer/operator 403（且不触发回调），未鉴权 401，owner 200，并检查审计。
func TestConfigWriteRequiresOwnerRBACAndAudits(t *testing.T) {
	var (
		calls atomic.Int32
		mu    sync.Mutex
		seen  []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{
		{Name: "viewer-bot", Token: "viewer-token", Role: RoleViewer},
		{Name: "operator-bot", Token: "operator-token", Role: RoleOperator},
		{Name: "owner-bot", Token: "owner-token", Role: RoleOwner},
	}
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		seen = append(seen, event)
		mu.Unlock()
	}
	cfg.ConfigWrite = func(_ context.Context, raw []byte) (ConfigWriteResult, error) {
		calls.Add(1)
		if string(raw) != "version: 1\n" {
			t.Errorf("callback raw = %q", raw)
		}
		return configWriteSuccessResult(), nil
	}
	_, base := startServer(t, cfg)
	const body = "version: 1\n"

	for _, tc := range []struct {
		name   string
		token  string
		status int
	}{
		{"viewer", "viewer-token", http.StatusForbidden},
		{"operator", "operator-token", http.StatusForbidden},
		{"unknown", "bad-token", http.StatusUnauthorized},
		{"missing", "", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, requestSpec{Method: http.MethodPut, URL: base + "/api/v1/config", Token: tc.token, Body: body})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			if got.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("cache-control = %q", got.Header.Get("Cache-Control"))
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("denied/unauthorized requests invoked ConfigWrite %d times", got)
	}

	got := do(t, requestSpec{
		Method: http.MethodPut,
		URL:    base + "/api/v1/config",
		Token:  "owner-token",
		Headers: map[string]string{
			HeaderRequestID: "req-config-write-1",
		},
		Body: body,
	})
	if got.Status != http.StatusOK {
		t.Fatalf("owner config write = %d %s", got.Status, got.Body)
	}
	if got.Header.Get(HeaderRequestID) != "req-config-write-1" || got.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %v", got.Header)
	}
	var resp MutationResponse
	if err := jsonx.Unmarshal(got.Body, &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, got.Body)
	}
	if resp.Action != "config.write" || resp.Target != "config" || resp.Actor != "owner-bot" ||
		resp.Role != RoleOwner || resp.RequestID != "req-config-write-1" {
		t.Fatalf("unexpected envelope: %+v", resp)
	}
	if resp.ConfigWrite == nil || !resp.ConfigWrite.Persisted || !resp.ConfigWrite.Applied ||
		len(resp.ConfigWrite.AppliedSections) != 1 || resp.ConfigWrite.AppliedSections[0] != "logging" ||
		len(resp.ConfigWrite.RestartRequired) != 1 || resp.ConfigWrite.RestartRequired[0] != "accounts" ||
		len(resp.ConfigWrite.Changes) != 1 || resp.ConfigWrite.Changes[0].Path != "logging.level" {
		t.Fatalf("unexpected config_write payload: %+v", resp.ConfigWrite)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("owner callback calls = %d, want 1", got)
	}

	mu.Lock()
	events := append([]AuditEvent(nil), seen...)
	mu.Unlock()
	var viewerDenied, operatorDenied, success bool
	for _, event := range events {
		switch {
		case event.Result == AuditResultDenied && event.Role == RoleViewer && event.Actor == "viewer-bot" &&
			(event.Action == "http.put" || event.Action == "config.write"):
			// viewer 在 auth 中间件就被拒绝（与所有写端点一致）；仍必须留下审计。
			viewerDenied = true
		case event.Action == "config.write" && event.Result == AuditResultDenied && event.Role == RoleOperator && event.Actor == "operator-bot":
			operatorDenied = true
		case event.Action == "config.write" && event.Result == AuditResultSuccess && event.Actor == "owner-bot":
			success = true
			if event.Config == nil || !event.Config.Persisted || !event.Config.Applied ||
				len(event.Config.RestartRequired) != 1 || event.Config.RestartRequired[0] != "accounts" ||
				len(event.Config.Changes) != 1 || event.Config.Changes[0].Path != "logging.level" {
				t.Fatalf("success audit missing redacted config summary: %+v", event)
			}
		}
	}
	if !viewerDenied || !operatorDenied || !success {
		t.Fatalf("audit missing events: viewerDenied=%t operatorDenied=%t success=%t events=%+v",
			viewerDenied, operatorDenied, success, events)
	}
}

// TestConfigWriteRequestValidationAndErrorMapping 覆盖请求体边界、读取错误与
// 回调错误状态码映射，并确认拒绝路径不产生副作用。
func TestConfigWriteRequestValidationAndErrorMapping(t *testing.T) {
	var (
		calls atomic.Int32
		mu    sync.Mutex
		seen  []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		seen = append(seen, event)
		mu.Unlock()
	}
	cfg.ConfigWrite = func(_ context.Context, raw []byte) (ConfigWriteResult, error) {
		calls.Add(1)
		switch string(raw) {
		case "conflict":
			return ConfigWriteResult{}, Conflictf("config rejected: bad schema")
		case "invalid":
			return ConfigWriteResult{}, Invalidf("bad request")
		case "notfound":
			return ConfigWriteResult{}, NotFoundf("missing")
		case "internal":
			return ConfigWriteResult{}, Internalf("disk failure")
		case "plain":
			return ConfigWriteResult{}, errors.New("plain failure")
		case "cancel":
			return ConfigWriteResult{}, context.Canceled
		case "deadline":
			return ConfigWriteResult{}, context.DeadlineExceeded
		case "success":
			return configWriteSuccessResult(), nil
		default:
			if len(raw) == maxConfigWriteBody {
				return configWriteSuccessResult(), nil
			}
			t.Errorf("unexpected body length %d", len(raw))
			return ConfigWriteResult{}, Invalidf("unexpected body")
		}
	}
	_, base := startServer(t, cfg)

	t.Run("empty and whitespace bodies are rejected before callback", func(t *testing.T) {
		before := calls.Load()
		for _, tc := range []struct {
			name string
			body string
		}{
			{"empty", ""},
			{"whitespace", " \n\t\r\n"},
		} {
			got := do(t, requestSpec{Method: http.MethodPut, URL: base + "/api/v1/config", Body: tc.body})
			if got.Status != http.StatusBadRequest {
				t.Fatalf("%s status = %d: %s", tc.name, got.Status, got.Body)
			}
			if code := decodeError(t, got.Body).Code; code != "invalid" {
				t.Fatalf("%s code = %q", tc.name, code)
			}
		}
		if got := calls.Load(); got != before {
			t.Fatalf("empty bodies invoked callback")
		}
	})

	t.Run("oversize body without idempotency key returns 413 before callback", func(t *testing.T) {
		before := calls.Load()
		got := do(t, requestSpec{
			Method: http.MethodPut,
			URL:    base + "/api/v1/config",
			Body:   strings.Repeat("a", maxConfigWriteBody+1),
		})
		if got.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413: %s", got.Status, got.Body)
		}
		if decodeErr := decodeError(t, got.Body); decodeErr.Code != "request_too_large" {
			t.Fatalf("error = %+v", decodeErr)
		}
		if got.Header.Get(HeaderRequestID) == "" {
			t.Fatal("missing request id header")
		}
		if got := calls.Load(); got != before {
			t.Fatalf("oversize body invoked callback")
		}
	})

	t.Run("oversize body with idempotency key returns 413 before callback", func(t *testing.T) {
		before := calls.Load()
		got := do(t, requestSpec{
			Method:  http.MethodPut,
			URL:     base + "/api/v1/config",
			Headers: map[string]string{HeaderIdempotencyKey: "oversize-key"},
			Body:    strings.Repeat("a", maxConfigWriteBody+1),
		})
		if got.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413: %s", got.Status, got.Body)
		}
		if got := calls.Load(); got != before {
			t.Fatalf("oversize body with key invoked callback")
		}
	})

	t.Run("exact limit body is accepted", func(t *testing.T) {
		got := do(t, requestSpec{
			Method: http.MethodPut,
			URL:    base + "/api/v1/config",
			Body:   strings.Repeat("a", maxConfigWriteBody),
		})
		if got.Status != http.StatusOK {
			t.Fatalf("exact limit status = %d: %s", got.Status, got.Body)
		}
	})

	for _, tc := range []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"conflict", "conflict", http.StatusConflict, "config_rejected"},
		{"invalid", "invalid", http.StatusBadRequest, "invalid"},
		{"notfound", "notfound", http.StatusNotFound, "not_found"},
		{"internal", "internal", http.StatusInternalServerError, "internal"},
		{"plain", "plain", http.StatusConflict, "config_rejected"},
		{"cancel", "cancel", http.StatusRequestTimeout, "timeout"},
		{"deadline", "deadline", http.StatusRequestTimeout, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, requestSpec{Method: http.MethodPut, URL: base + "/api/v1/config", Body: tc.body})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			if got.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("cache-control = %q", got.Header.Get("Cache-Control"))
			}
			decodeErr := decodeError(t, got.Body)
			if decodeErr.Code != tc.code || decodeErr.RequestID == "" {
				t.Fatalf("error body = %+v", decodeErr)
			}
		})
	}

	t.Run("body read error maps to 400", func(t *testing.T) {
		s, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := httptest.NewRequest(http.MethodPut, "/api/v1/config", errReadBody{})
		recorder := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("read error status = %d: %s", recorder.Code, recorder.Body.String())
		}
		decodeErr := decodeError(t, recorder.Body.Bytes())
		if decodeErr.Code != "invalid" || !strings.Contains(decodeErr.Error, "read config body") {
			t.Fatalf("read error body = %+v", decodeErr)
		}
	})

	t.Run("audit records failure statuses", func(t *testing.T) {
		mu.Lock()
		events := append([]AuditEvent(nil), seen...)
		mu.Unlock()
		var saw413, saw500, sawTimeout bool
		for _, event := range events {
			if event.Action != "config.write" {
				continue
			}
			switch {
			case event.Status == http.StatusRequestEntityTooLarge && event.Result == AuditResultFailure:
				saw413 = true
			case event.Status == http.StatusInternalServerError && event.Result == AuditResultFailure:
				saw500 = true
			case event.Status == http.StatusRequestTimeout && event.Result == AuditResultTimeout:
				sawTimeout = true
			}
		}
		if !saw413 || !saw500 || !sawTimeout {
			t.Fatalf("missing audit statuses: 413=%t 500=%t timeout=%t", saw413, saw500, sawTimeout)
		}
	})
}

// TestConfigWriteCanceledRequestNotCached 验证取消/超时映射 408、审计 timeout、
// 不写幂等记录；同一 key 重试成功后可重放。
func TestConfigWriteCanceledRequestNotCached(t *testing.T) {
	store := NewMemoryIdempotencyStore(time.Hour)
	var (
		calls atomic.Int32
		mu    sync.Mutex
		seen  []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		seen = append(seen, event)
		mu.Unlock()
	}
	cfg.ConfigWrite = func(ctx context.Context, _ []byte) (ConfigWriteResult, error) {
		calls.Add(1)
		if err := ctx.Err(); err != nil {
			return ConfigWriteResult{}, err
		}
		return configWriteSuccessResult(), nil
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader("version: 1\n"))
	req = req.WithContext(canceled)
	req.Header.Set(HeaderIdempotencyKey, "cancel-key")
	recorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusRequestTimeout {
		t.Fatalf("canceled status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if decodeErr := decodeError(t, recorder.Body.Bytes()); decodeErr.Code != "timeout" {
		t.Fatalf("canceled error = %+v", decodeErr)
	}
	if _, found := store.Get("cancel-key"); found {
		t.Fatal("canceled config write must not be cached")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("canceled request invoked callback %d times", got)
	}
	mu.Lock()
	if len(seen) != 1 || seen[0].Result != AuditResultTimeout || seen[0].Action != "config.write" {
		mu.Unlock()
		t.Fatalf("canceled audit = %+v", seen)
	}
	mu.Unlock()

	retry := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader("version: 1\n"))
	retry.Header.Set(HeaderIdempotencyKey, "cancel-key")
	retryRecorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(retryRecorder, retry)
	if retryRecorder.Code != http.StatusOK || retryRecorder.Header().Get(HeaderIdempotent) != "" {
		t.Fatalf("retry = %d headers=%v %s", retryRecorder.Code, retryRecorder.Header(), retryRecorder.Body.String())
	}
	replay := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader("version: 1\n"))
	replay.Header.Set(HeaderIdempotencyKey, "cancel-key")
	replayRecorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(replayRecorder, replay)
	if replayRecorder.Code != http.StatusOK || replayRecorder.Header().Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v", replayRecorder.Code, replayRecorder.Header())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls = %d, want 1", got)
	}
}

// TestConfigWriteIdempotencyReplayConflictAndRestart 验证 config.write 的
// Idempotency-Key 重放、冲突、失败结果缓存以及记录跨重启持久化。
func TestConfigWriteIdempotencyReplayConflictAndRestart(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "idempotency.json")
	var calls atomic.Int32
	cfgForStore := func(store IdempotencyStore) Config {
		cfg := writeTestConfig()
		cfg.Idempotency = store
		cfg.Tokens = []TokenRule{{Name: "owner-bot", Token: "owner-token", Role: RoleOwner}}
		cfg.ConfigWrite = func(_ context.Context, raw []byte) (ConfigWriteResult, error) {
			calls.Add(1)
			if string(raw) == "reject" {
				return ConfigWriteResult{}, Conflictf("config rejected: bad yaml")
			}
			return configWriteSuccessResult(), nil
		}
		return cfg
	}
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	server, base := startServer(t, cfgForStore(store))
	endpoint := base + "/api/v1/config"

	first := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     endpoint,
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "write-1", "Content-Type": "application/yaml"},
		Body:    "logging: {level: debug}\n",
	})
	if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("first write = %d headers=%v %s", first.Status, first.Header, first.Body)
	}
	replay := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     endpoint,
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "write-1", HeaderRequestID: "retry-1", "Content-Type": "application/yaml"},
		Body:    "logging: {level: debug}\n",
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v %s", replay.Status, replay.Header, replay.Body)
	}
	if string(replay.Body) != string(first.Body) {
		t.Fatalf("replay body mismatch:\n%s\nvs\n%s", replay.Body, first.Body)
	}
	if got := replay.Header.Get(HeaderRequestID); got != "retry-1" {
		t.Fatalf("replay request id = %q", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls after replay = %d, want 1", got)
	}

	conflict := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     endpoint,
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "write-1"},
		Body:    "logging: {level: warn}\n",
	})
	if conflict.Status != http.StatusConflict || decodeError(t, conflict.Body).Code != "idempotency_conflict" {
		t.Fatalf("conflict = %d %s", conflict.Status, conflict.Body)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls after conflict = %d, want 1", got)
	}

	rejected := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     endpoint,
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "reject-1"},
		Body:    "reject",
	})
	if rejected.Status != http.StatusConflict || decodeError(t, rejected.Body).Code != "config_rejected" {
		t.Fatalf("rejected = %d %s", rejected.Status, rejected.Body)
	}
	rejectedReplay := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     endpoint,
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "reject-1"},
		Body:    "reject",
	})
	if rejectedReplay.Status != http.StatusConflict || rejectedReplay.Header.Get(HeaderIdempotent) != "true" ||
		string(rejectedReplay.Body) != string(rejected.Body) {
		t.Fatalf("rejected replay = %d headers=%v %s", rejectedReplay.Status, rejectedReplay.Header, rejectedReplay.Body)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("callback calls after rejected replay = %d, want 2", got)
	}

	// 模拟重启：停止 server，重新打开文件幂等存储。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	store2, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	_, base2 := startServer(t, cfgForStore(store2))
	afterRestart := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     base2 + "/api/v1/config",
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "write-1"},
		Body:    "logging: {level: debug}\n",
	})
	if afterRestart.Status != http.StatusOK || afterRestart.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("after restart = %d headers=%v %s", afterRestart.Status, afterRestart.Header, afterRestart.Body)
	}
	if string(afterRestart.Body) != string(first.Body) {
		t.Fatalf("after restart body mismatch")
	}
	afterRestartConflict := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     base2 + "/api/v1/config",
		Token:   "owner-token",
		Headers: map[string]string{HeaderIdempotencyKey: "write-1"},
		Body:    "logging: {level: warn}\n",
	})
	if afterRestartConflict.Status != http.StatusConflict || decodeError(t, afterRestartConflict.Body).Code != "idempotency_conflict" {
		t.Fatalf("after restart conflict = %d %s", afterRestartConflict.Status, afterRestartConflict.Body)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("callback calls after restart replay/conflict = %d, want 2", got)
	}
}

// TestConfigWriteRedactsTokensInResponseAuditAndFallbackLog 用纵深脱敏测试
// 响应、审计事件与无 AuditStore 的标准日志 fallback 都不泄露 token。
func TestConfigWriteRedactsTokensInResponseAuditAndFallbackLog(t *testing.T) {
	const secret = "owner-secret-token-9x"
	var (
		mu   sync.Mutex
		seen []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{{Name: "owner-bot", Token: secret, Role: RoleOwner}}
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	store, err := OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg.AuditStore = store
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		seen = append(seen, event)
		mu.Unlock()
	}
	cfg.ConfigWrite = func(_ context.Context, raw []byte) (ConfigWriteResult, error) {
		if string(raw) == "leak-error" {
			return ConfigWriteResult{}, Conflictf("config rejected: %s", secret)
		}
		result := configWriteSuccessResult()
		result.ChangedSections = []string{secret}
		result.AppliedSections = []string{secret}
		result.RestartRequired = []string{secret}
		result.Status.RestartRequired = []string{secret}
		result.Status.Error = "previous error: " + secret
		result.Changes = []ConfigChange{{
			Path: "admin.tokens[0].token", Previous: secret, Current: secret, Redacted: true,
		}}
		return result, nil
	}
	_, base := startServer(t, cfg)

	ok := do(t, requestSpec{
		Method: http.MethodPut,
		URL:    base + "/api/v1/config",
		Token:  secret,
		Body:   "version: 1\n",
	})
	if ok.Status != http.StatusOK {
		t.Fatalf("write = %d %s", ok.Status, ok.Body)
	}
	leak := do(t, requestSpec{
		Method: http.MethodPut,
		URL:    base + "/api/v1/config",
		Token:  secret,
		Body:   "leak-error",
	})
	if leak.Status != http.StatusConflict {
		t.Fatalf("leak-error = %d %s", leak.Status, leak.Body)
	}
	for label, raw := range map[string][]byte{
		"ok response":    ok.Body,
		"error response": leak.Body,
		"audit file":     mustReadFile(t, auditPath),
	} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s leaked token: %s", label, raw)
		}
	}
	for label, raw := range map[string][]byte{
		"ok response": ok.Body,
		"audit file":  mustReadFile(t, auditPath),
	} {
		if !bytes.Contains(raw, []byte("owner-bot")) {
			t.Fatalf("%s missing actor name (token name should remain): %s", label, raw)
		}
	}
	for key, values := range ok.Header {
		for _, value := range values {
			if strings.Contains(value, secret) {
				t.Fatalf("response header %s leaked token", key)
			}
		}
	}
	if !bytes.Contains(ok.Body, []byte(redactedValue)) || !bytes.Contains(leak.Body, []byte(redactedValue)) {
		t.Fatalf("responses missing redaction marker: ok=%s leak=%s", ok.Body, leak.Body)
	}

	mu.Lock()
	for _, event := range seen {
		if event.Config != nil {
			raw, err := jsonx.Marshal(event.Config)
			if err != nil {
				t.Fatalf("marshal audit config: %v", err)
			}
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("audit event config leaked token: %s", raw)
			}
		}
		if strings.Contains(event.Error, secret) || strings.Contains(event.Actor, secret) {
			t.Fatalf("audit event leaked token: %+v", event)
		}
	}
	mu.Unlock()

	// 无 AuditStore 时的标准日志 fallback 同样不得泄露 token。
	var buf bytes.Buffer
	oldOutput, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	})
	fallbackCfg := writeTestConfig()
	fallbackCfg.Tokens = cfg.Tokens
	fallbackCfg.Audit = nil
	fallbackCfg.ConfigWrite = cfg.ConfigWrite
	_, fallbackBase := startServer(t, fallbackCfg)
	result := do(t, requestSpec{
		Method: http.MethodPut,
		URL:    fallbackBase + "/api/v1/config",
		Token:  secret,
		Body:   "version: 1\n",
	})
	if result.Status != http.StatusOK {
		t.Fatalf("fallback write = %d %s", result.Status, result.Body)
	}
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("fallback log leaked token: %q", buf.String())
	}
	if !strings.Contains(buf.String(), `"action":"config.write"`) || !strings.Contains(buf.String(), `"config":{`) {
		t.Fatalf("fallback log missing config audit: %q", buf.String())
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	return raw
}

// TestConfigWriteRouteOnlyWhenConfigured 验证未配置回调时 404，配置后非 PUT 方法 405。
func TestConfigWriteRouteOnlyWhenConfigured(t *testing.T) {
	_, base := setupWriteServer(t, nil)
	if got := do(t, requestSpec{Method: http.MethodPut, URL: base + "/api/v1/config", Body: "version: 1\n"}); got.Status != http.StatusNotFound {
		t.Fatalf("PUT without ConfigWrite = %d, want 404", got.Status)
	}
	_, configured := setupWriteServer(t, func(cfg *Config) {
		cfg.ConfigWrite = func(context.Context, []byte) (ConfigWriteResult, error) {
			return configWriteSuccessResult(), nil
		}
	})
	if got := do(t, requestSpec{Method: http.MethodGet, URL: configured + "/api/v1/config"}); got.Status != http.StatusMethodNotAllowed {
		t.Fatalf("GET config = %d, want 405: %s", got.Status, got.Body)
	}
	if got := do(t, requestSpec{Method: http.MethodPost, URL: configured + "/api/v1/config", Body: "version: 1\n"}); got.Status != http.StatusMethodNotAllowed {
		t.Fatalf("POST config = %d, want 405: %s", got.Status, got.Body)
	}
}
