package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// errReadBody 模拟读取请求体时底层连接中断。
type errReadBody struct{}

func (errReadBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// TestMutationRejectsOversizeBodyWithoutSideEffects 覆盖 #394：超过指纹上限的
// 幂等写请求必须在副作用之前拒绝，记录失败审计，并释放幂等键锁。
func TestMutationRejectsOversizeBodyWithoutSideEffects(t *testing.T) {
	var (
		calls  atomic.Int32
		mu     sync.Mutex
		audits []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Plugins = func(_ context.Context, _ identity.AccountRef, _ PluginAction, name string) (PluginState, error) {
		calls.Add(1)
		return PluginState{Name: name, Enabled: true, Loaded: true}, nil
	}
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		audits = append(audits, event)
		mu.Unlock()
	}
	_, base := startServer(t, cfg)
	endpoint := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"

	oversize := do(t, requestSpec{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "big-key"},
		Body:    strings.Repeat("a", maxFingerprintBody+1),
	})
	if oversize.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d, want 413: %s", oversize.Status, oversize.Body)
	}
	if oversize.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("oversize cache-control = %q, want no-store", oversize.Header.Get("Cache-Control"))
	}
	requestID := oversize.Header.Get(HeaderRequestID)
	if requestID == "" {
		t.Fatal("oversize response missing request id header")
	}
	decodeErr := decodeError(t, oversize.Body)
	if decodeErr.Code != "request_too_large" || decodeErr.Error != errRequestBodyTooLarge.Error() || decodeErr.RequestID != requestID {
		t.Fatalf("oversize body = %+v (request id %q)", decodeErr, requestID)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("exceeded body invoked callback %d times", got)
	}
	mu.Lock()
	if len(audits) != 1 {
		mu.Unlock()
		t.Fatalf("audit events = %d, want 1", len(audits))
	}
	audit := audits[0]
	mu.Unlock()
	if audit.Action != "plugin.reload" || audit.Result != AuditResultFailure || audit.Status != http.StatusRequestEntityTooLarge ||
		audit.IdempotencyKey != "big-key" || !strings.Contains(audit.Error, errRequestBodyTooLarge.Error()) {
		t.Fatalf("oversize audit = %+v", audit)
	}

	// 请求被拒绝后锁必须已释放：同一个 key 可以正常执行并写入幂等记录。
	first := do(t, requestSpec{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "big-key"},
		Body:    `{"ok":true}`,
	})
	if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("retry after rejection = %d headers=%v %s", first.Status, first.Header, first.Body)
	}
	replay := do(t, requestSpec{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "big-key"},
		Body:    `{"ok":true}`,
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay after rejection = %d headers=%v", replay.Status, replay.Header)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("callback calls = %d, want 1", got)
	}

	// 没有幂等键时指纹不读取请求体，因此超大 body 不会触发 413。
	withoutKey := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    endpoint,
		Body:   strings.Repeat("b", maxFingerprintBody+1),
	})
	if withoutKey.Status != http.StatusOK {
		t.Fatalf("oversize body without key = %d: %s", withoutKey.Status, withoutKey.Body)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("callback calls after non-idempotent request = %d, want 2", got)
	}
}

// TestRequestFingerprintBodyBoundaryAndReadErrors 覆盖指纹大小边界、请求体回放、
// 损坏 JSON 字节的原始指纹语义以及读取失败错误包装。
func TestRequestFingerprintBodyBoundaryAndReadErrors(t *testing.T) {
	exactBody := bytes.Repeat([]byte{'a'}, maxFingerprintBody)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", bytes.NewReader(exactBody))
	fingerprint, err := requestFingerprint(req)
	if err != nil {
		t.Fatalf("exact limit fingerprint: %v", err)
	}
	if len(fingerprint) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(fingerprint))
	}
	gotBody, err := io.ReadAll(req.Body)
	if err != nil || !bytes.Equal(gotBody, exactBody) {
		t.Fatalf("body not restored after fingerprint: len=%d err=%v", len(gotBody), err)
	}

	malformedA := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", strings.NewReader(`{"broken":`))
	malformedB := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", strings.NewReader(`{"broken":1`))
	fpA, err := requestFingerprint(malformedA)
	if err != nil {
		t.Fatalf("malformed body fingerprint: %v", err)
	}
	fpB, err := requestFingerprint(malformedB)
	if err != nil {
		t.Fatalf("malformed body fingerprint B: %v", err)
	}
	if fpA == fpB {
		t.Fatal("different malformed bodies must produce different fingerprints")
	}

	readErrReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", errReadBody{})
	if _, err := requestFingerprint(readErrReq); err == nil || !strings.Contains(err.Error(), "read request body") {
		t.Fatalf("read error = %v, want wrapped read request body error", err)
	}
}

// TestStatusForErrorAndOpErrorEdgeCases 覆盖状态码映射的包装错误、未知 Kind、
// 取消/超时错误以及 nil 接收者语义。
func TestStatusForErrorAndOpErrorEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"wrapped invalid", fmt.Errorf("outer: %w", Invalidf("bad input")), http.StatusBadRequest, "invalid"},
		{"wrapped not found", fmt.Errorf("outer: %w", NotFoundf("gone")), http.StatusNotFound, "not_found"},
		{"wrapped conflict", fmt.Errorf("outer: %w", Conflictf("busy")), http.StatusConflict, "conflict"},
		{"wrapped internal", fmt.Errorf("outer: %w", Internalf("boom")), http.StatusInternalServerError, "internal"},
		{"unknown kind", &OpError{Kind: OpErrorKind(99), Err: errors.New("x")}, http.StatusInternalServerError, "internal"},
		{"wrapped canceled", fmt.Errorf("outer: %w", context.Canceled), http.StatusRequestTimeout, "timeout"},
		{"wrapped deadline", fmt.Errorf("outer: %w", context.DeadlineExceeded), http.StatusRequestTimeout, "timeout"},
		{"plain error", errors.New("unexpected"), http.StatusInternalServerError, "internal"},
		{"nil error", nil, http.StatusInternalServerError, "internal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := statusForError(tc.err)
			if status != tc.status || code != tc.code {
				t.Fatalf("statusForError = (%d,%q), want (%d,%q)", status, code, tc.status, tc.code)
			}
		})
	}

	var nilOp *OpError
	if got := nilOp.Error(); got != "control: operation failed" {
		t.Fatalf("nil OpError.Error = %q", got)
	}
	if err := nilOp.Unwrap(); err != nil {
		t.Fatalf("nil OpError.Unwrap = %v", err)
	}
	empty := &OpError{Kind: OpInternal}
	if got := empty.Error(); got != "control: operation failed" {
		t.Fatalf("empty OpError.Error = %q", got)
	}
	if err := empty.Unwrap(); err != nil {
		t.Fatalf("empty OpError.Unwrap = %v", err)
	}
	inner := errors.New("root cause")
	wrapped := &OpError{Kind: OpInternal, Err: inner}
	if !errors.Is(wrapped, inner) || wrapped.Unwrap() != inner {
		t.Fatalf("OpError unwrap = %v", wrapped.Unwrap())
	}
}

// TestHandleMutationWithoutActorFailsClosed 确认没有鉴权主体时写处理器不执行回调。
func TestHandleMutationWithoutActorFailsClosed(t *testing.T) {
	s, err := New(writeTestConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var called atomic.Bool
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", nil)
	recorder := httptest.NewRecorder()
	s.handleMutation(recorder, req, mutation{
		Action:   "plugin.reload",
		Required: RoleOperator,
		Run: func(context.Context, *http.Request, Actor, string) (int, any, error) {
			called.Store(true)
			return http.StatusOK, MutationResponse{}, nil
		},
	})
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	decodeErr := decodeError(t, recorder.Body.Bytes())
	if decodeErr.Code != "unauthorized" || decodeErr.Error != "unauthorized" {
		t.Fatalf("body = %+v", decodeErr)
	}
	if called.Load() {
		t.Fatal("mutation callback ran without actor")
	}
}

// TestMissingWriteRoutesAndMethodMismatch 覆盖未注册写端点的 404 与已注册端点的 405。
func TestMissingWriteRoutesAndMethodMismatch(t *testing.T) {
	_, base := setupWriteServer(t, nil)
	for _, path := range []string{
		"/api/v1/fsm/default/onebot/10001/flip/chat/user/cancel",
		"/api/v1/fsm/default%2Fonebot%2F10001/flip/chat/user/cancel",
		"/api/v1/jobs/default/onebot/10001/job/run",
		"/api/v1/accounts/default/onebot/10001/drain",
	} {
		got := do(t, requestSpec{Method: http.MethodPost, URL: base + path})
		if got.Status != http.StatusNotFound {
			t.Fatalf("POST %s without handler = %d, want 404: %s", path, got.Status, got.Body)
		}
	}

	var called atomic.Int32
	_, methodBase := setupWriteServer(t, func(cfg *Config) {
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			called.Add(1)
			return PluginState{}, nil
		}
	})
	got := do(t, requestSpec{Method: http.MethodGet, URL: methodBase + "/api/v1/plugins/ping/reload?account=default/onebot/10001"})
	if got.Status != http.StatusMethodNotAllowed {
		t.Fatalf("GET write endpoint = %d, want 405: %s", got.Status, got.Body)
	}
	if got := called.Load(); got != 0 {
		t.Fatalf("method mismatch invoked callback %d times", got)
	}
}

// TestPluginHandlerEdgeErrorsAndConfigReloadErrorMapping 覆盖插件空名称、内部错误/
// 普通错误映射以及配置重载超时与未知错误的状态码映射。
func TestPluginHandlerEdgeErrorsAndConfigReloadErrorMapping(t *testing.T) {
	var calls atomic.Int32
	_, base := setupWriteServer(t, func(cfg *Config) {
		cfg.Plugins = func(_ context.Context, _ identity.AccountRef, _ PluginAction, name string) (PluginState, error) {
			calls.Add(1)
			switch name {
			case "internal":
				return PluginState{}, Internalf("internal failure")
			case "plain":
				return PluginState{}, errors.New("plain failure")
			default:
				return PluginState{Name: name, Enabled: true, Loaded: true}, nil
			}
		}
	})
	emptyName := do(t, requestSpec{
		Method: http.MethodPost,
		URL:    base + "/api/v1/plugins/%20/reload?account=default/onebot/10001",
	})
	if emptyName.Status != http.StatusBadRequest {
		t.Fatalf("empty plugin name = %d, want 400: %s", emptyName.Status, emptyName.Body)
	}
	if decodeErr := decodeError(t, emptyName.Body); decodeErr.Code != "invalid" || !strings.Contains(decodeErr.Error, "plugin name is required") {
		t.Fatalf("empty plugin name body = %+v", decodeErr)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("empty plugin name invoked callback %d times", got)
	}

	for _, tc := range []struct {
		name    string
		path    string
		errText string
	}{
		{"internal", "/api/v1/plugins/internal/reload?account=default/onebot/10001", "internal failure"},
		{"plain", "/api/v1/plugins/plain/reload?account=default/onebot/10001", "plain failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, requestSpec{Method: http.MethodPost, URL: base + tc.path})
			if got.Status != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", got.Status, got.Body)
			}
			decodeErr := decodeError(t, got.Body)
			if decodeErr.Code != "internal" || !strings.Contains(decodeErr.Error, tc.errText) {
				t.Fatalf("body = %+v", decodeErr)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"timeout", fmt.Errorf("reload: %w", context.DeadlineExceeded), http.StatusRequestTimeout, "timeout"},
		{"unknown", errors.New("read config failed"), http.StatusConflict, "config_rejected"},
	} {
		t.Run("config-reload-"+tc.name, func(t *testing.T) {
			cfg := writeTestConfig()
			cfg.ConfigReload = func(context.Context) (ConfigReloadResult, error) {
				return ConfigReloadResult{}, tc.err
			}
			_, configBase := startServer(t, cfg)
			got := do(t, requestSpec{Method: http.MethodPost, URL: configBase + "/api/v1/config/reload"})
			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Body)
			}
			decodeErr := decodeError(t, got.Body)
			if decodeErr.Code != tc.code || !strings.Contains(decodeErr.Error, tc.err.Error()) {
				t.Fatalf("body = %+v", decodeErr)
			}
		})
	}
}

// TestMutationCanceledContextMapsTimeoutWithoutCaching 验证请求上下文取消会传递
// 到回调、映射为 408 timeout、审计 timeout 且不写入幂等缓存。
func TestMutationCanceledContextMapsTimeoutWithoutCaching(t *testing.T) {
	store := NewMemoryIdempotencyStore(time.Hour)
	var (
		calls    atomic.Int32
		observed atomic.Value
		mu       sync.Mutex
		audits   []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Plugins = func(ctx context.Context, _ identity.AccountRef, _ PluginAction, name string) (PluginState, error) {
		calls.Add(1)
		if err := ctx.Err(); err != nil {
			observed.Store(err.Error())
			return PluginState{}, err
		}
		return PluginState{Name: name, Enabled: true, Loaded: true}, nil
	}
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		audits = append(audits, event)
		mu.Unlock()
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload?account=default/onebot/10001", nil)
	req = req.WithContext(canceled)
	req.Header.Set(HeaderIdempotencyKey, "cancel-key")
	recorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusRequestTimeout {
		t.Fatalf("canceled status = %d, want 408: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get(HeaderRequestID) == "" || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("canceled headers = %v", recorder.Header())
	}
	decodeErr := decodeError(t, recorder.Body.Bytes())
	if decodeErr.Code != "timeout" || decodeErr.RequestID != recorder.Header().Get(HeaderRequestID) {
		t.Fatalf("canceled body = %+v", decodeErr)
	}
	if got, _ := observed.Load().(string); !strings.Contains(got, context.Canceled.Error()) {
		t.Fatalf("callback context error = %q, want canceled", got)
	}
	if _, found := store.Get("cancel-key"); found {
		t.Fatal("canceled request must not persist an idempotency record")
	}
	mu.Lock()
	if len(audits) != 1 {
		mu.Unlock()
		t.Fatalf("audits = %d, want 1", len(audits))
	}
	audit := audits[0]
	mu.Unlock()
	if audit.Result != AuditResultTimeout || audit.Status != http.StatusRequestTimeout ||
		audit.IdempotencyKey != "cancel-key" || !strings.Contains(audit.Error, context.Canceled.Error()) {
		t.Fatalf("canceled audit = %+v", audit)
	}

	// 同一个 key 后续正常请求必须重新执行并写入缓存，重放命中缓存。
	retry := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload?account=default/onebot/10001", nil)
	retry.Header.Set(HeaderIdempotencyKey, "cancel-key")
	retryRecorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(retryRecorder, retry)
	if retryRecorder.Code != http.StatusOK || retryRecorder.Header().Get(HeaderIdempotent) != "" {
		t.Fatalf("retry status = %d headers=%v %s", retryRecorder.Code, retryRecorder.Header(), retryRecorder.Body.String())
	}
	if _, found := store.Get("cancel-key"); !found {
		t.Fatal("successful retry was not cached")
	}
	replay := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload?account=default/onebot/10001", nil)
	replay.Header.Set(HeaderIdempotencyKey, "cancel-key")
	replayRecorder := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(replayRecorder, replay)
	if replayRecorder.Code != http.StatusOK || replayRecorder.Header().Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay status = %d headers=%v", replayRecorder.Code, replayRecorder.Header())
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("callback calls = %d, want 2", got)
	}
}

// TestMutationResponseEncodeFailureIsInternalError 覆盖响应序列化失败时的 500
// 响应、审计错误与不缓存 5xx 的约束。
func TestMutationResponseEncodeFailureIsInternalError(t *testing.T) {
	store := NewMemoryIdempotencyStore(time.Hour)
	var (
		mu     sync.Mutex
		audits []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Audit = func(event AuditEvent) {
		mu.Lock()
		audits = append(audits, event)
		mu.Unlock()
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload", nil)
	recorder := httptest.NewRecorder()
	s.executeMutation(recorder, req, mutation{
		Action:   "plugin.reload",
		Required: RoleOperator,
		Run: func(context.Context, *http.Request, Actor, string) (int, any, error) {
			return http.StatusOK, make(chan int), nil
		},
	}, Actor{Name: "tester", Role: RoleOwner, Source: "loopback"}, "req-encode", "encode-key", "fingerprint")
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("encode failure status = %d, want 500: %s", recorder.Code, recorder.Body.String())
	}
	decodeErr := decodeError(t, recorder.Body.Bytes())
	if decodeErr.Code != "internal" || decodeErr.Error != "encode response" || decodeErr.RequestID != "req-encode" {
		t.Fatalf("encode failure body = %+v", decodeErr)
	}
	if _, found := store.Get("encode-key"); found {
		t.Fatal("5xx response must not be cached in idempotency store")
	}
	mu.Lock()
	if len(audits) != 1 {
		mu.Unlock()
		t.Fatalf("audits = %d, want 1", len(audits))
	}
	audit := audits[0]
	mu.Unlock()
	if audit.Result != AuditResultFailure || audit.Status != http.StatusInternalServerError ||
		audit.RequestID != "req-encode" || audit.Error == "" {
		t.Fatalf("encode failure audit = %+v", audit)
	}
}

// TestBearerTokenAndRequestIDEdgeCases 覆盖 Bearer 解析大小写/空白、非 Bearer
// 拒绝以及请求 ID 非法时的生成回落。
func TestBearerTokenAndRequestIDEdgeCases(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"Bearer tok", "tok"},
		{"bearer   tok  ", "tok"},
		{"BEARER\tDoS", ""},
		{"Basic dXNlcjpwYXNz", ""},
		{"Bearer", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := bearerToken(tc.header); got != tc.want {
			t.Fatalf("bearerToken(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}

	s, err := New(writeTestConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, invalid := range []string{"has space", strings.Repeat("a", 129), "tab\tid"} {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		req.Header.Set(HeaderRequestID, invalid)
		got := s.requestID(req)
		if got == invalid || !strings.HasPrefix(got, "req-") {
			t.Fatalf("requestID(%q) = %q, want generated req-*", invalid, got)
		}
	}
	validReq := httptest.NewRequest(http.MethodPost, "/x", nil)
	validReq.Header.Set(HeaderRequestID, "client-req_1")
	if got := s.requestID(validReq); got != "client-req_1" {
		t.Fatalf("valid requestID = %q", got)
	}

	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{{Name: "operator-bot", Token: "tok-123", Role: RoleOperator}}
	authServer, err := New(cfg)
	if err != nil {
		t.Fatalf("New auth: %v", err)
	}
	for _, header := range []string{"Bearer tok-123", "bearer   tok-123  ", "BEARER tok-123"} {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		req.Header.Set("Authorization", header)
		actor, ok := authServer.identify(req)
		if !ok || actor.Name != "operator-bot" || actor.Role != RoleOperator || actor.Source != "token" {
			t.Fatalf("identify(%q) = %+v, %t; want operator-bot", header, actor, ok)
		}
	}
	for _, header := range []string{"", "Bearer", "Basic tok-123", "Bearer wrong-token"} {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		if actor, ok := authServer.identify(req); ok {
			t.Fatalf("identify(%q) accepted invalid auth: %+v", header, actor)
		}
	}
}
