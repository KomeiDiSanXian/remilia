package control

// #920 回归测试：插件 admin 非读路由必须进入统一审计/幂等 mutation 路径，
// 缓冲响应支持重放，并覆盖成功/失败/拒绝/panic/超时/超限/取消/禁用中请求。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

const pluginWriteSecret920 = `PLUGIN-920-"SECRET"\VALUE`

type auditCollector920 struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (c *auditCollector920) record(event AuditEvent) {
	c.mu.Lock()
	c.events = append(c.events, event)
	c.mu.Unlock()
}

func (c *auditCollector920) snapshot() []AuditEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]AuditEvent(nil), c.events...)
}

func (c *auditCollector920) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

type asyncResult920 struct {
	status int
	body   []byte
	header http.Header
	err    error
}

type pluginWriteFixture920 struct {
	ext  *plugin.ExtensionRegistry
	host *plugin.Host

	readCalls     atomic.Int32
	headCalls     atomic.Int32
	writeCalls    atomic.Int32
	parseCalls    atomic.Int32
	panicCalls    atomic.Int32
	timeoutCalls  atomic.Int32
	cancelCalls   atomic.Int32
	oversizeCalls atomic.Int32
	ownerCalls    atomic.Int32
	blockCalls    atomic.Int32

	timeoutBlock atomic.Bool
	cancelBlock  atomic.Bool

	cancelEntered chan struct{}
	cancelExited  chan struct{}
	cancelEnter   sync.Once
	cancelExit    sync.Once

	blockEntered chan struct{}
	blockRelease chan struct{}
	blockOnce    sync.Once
}

func newPluginWriteFixture920(t *testing.T, secret string) *pluginWriteFixture920 {
	t.Helper()
	f := &pluginWriteFixture920{
		ext:           plugin.NewExtensionRegistry(),
		cancelEntered: make(chan struct{}),
		cancelExited:  make(chan struct{}),
		blockEntered:  make(chan struct{}),
		blockRelease:  make(chan struct{}),
	}
	f.timeoutBlock.Store(true)
	f.cancelBlock.Store(true)

	routes := []plugin.AdminRoute{
		{
			Method: http.MethodGet, Path: "read", RequiredRole: plugin.AdminRoleViewer,
			Handler: func(w http.ResponseWriter, _ *http.Request) {
				f.readCalls.Add(1)
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("read-ok"))
			},
		},
		{
			Method: http.MethodHead, Path: "head", RequiredRole: plugin.AdminRoleViewer,
			Handler: func(w http.ResponseWriter, _ *http.Request) {
				f.headCalls.Add(1)
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("head-ok"))
			},
		},
		{
			Method: http.MethodPost, Path: "write", RequiredRole: plugin.AdminRoleOperator,
			Handler: func(w http.ResponseWriter, r *http.Request) {
				n := f.writeCalls.Add(1)
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", fmt.Sprintf(`"rev-%d-%s"`, n, secret))
				w.WriteHeader(http.StatusCreated)
				raw, _ := jsonx.Marshal(map[string]any{
					"count":  n,
					"body":   string(body),
					"secret": secret,
				})
				_, _ = w.Write(raw)
			},
		},
		{
			Method: http.MethodPost, Path: "parse", RequiredRole: plugin.AdminRoleOperator,
			Handler: func(w http.ResponseWriter, r *http.Request) {
				f.parseCalls.Add(1)
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					N int `json:"n"`
				}
				w.Header().Set("Content-Type", "application/json")
				if len(bytes.TrimSpace(body)) == 0 || jsonx.Unmarshal(body, &payload) != nil {
					w.WriteHeader(http.StatusBadRequest)
					raw, _ := jsonx.Marshal(map[string]any{
						"error": "invalid json secret=" + secret,
						"code":  "invalid",
					})
					_, _ = w.Write(raw)
					return
				}
				raw, _ := jsonx.Marshal(map[string]any{"n": payload.N})
				_, _ = w.Write(raw)
			},
		},
		{
			Method: http.MethodPost, Path: "panic", RequiredRole: plugin.AdminRoleOperator,
			Handler: func(http.ResponseWriter, *http.Request) {
				f.panicCalls.Add(1)
				panic("handler boom " + secret)
			},
		},
		{
			Method: http.MethodPost, Path: "timeout", RequiredRole: plugin.AdminRoleOperator,
			Timeout: 20 * time.Millisecond,
			Handler: func(w http.ResponseWriter, r *http.Request) {
				f.timeoutCalls.Add(1)
				if f.timeoutBlock.Load() {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("fast"))
			},
		},
		{
			Method: http.MethodPost, Path: "cancel", RequiredRole: plugin.AdminRoleOperator,
			Timeout: 5 * time.Second,
			Handler: func(w http.ResponseWriter, r *http.Request) {
				f.cancelCalls.Add(1)
				if f.cancelBlock.Load() {
					f.cancelEnter.Do(func() { close(f.cancelEntered) })
					<-r.Context().Done()
					f.cancelExit.Do(func() { close(f.cancelExited) })
					return
				}
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("cancel-ok"))
			},
		},
		{
			Method: http.MethodPost, Path: "oversize-response", RequiredRole: plugin.AdminRoleOperator,
			Handler: func(w http.ResponseWriter, _ *http.Request) {
				f.oversizeCalls.Add(1)
				_, _ = w.Write(bytes.Repeat([]byte("x"), plugin.MaxPluginAdminResponseBytes+10))
			},
		},
		{
			Method: http.MethodPost, Path: "owner", RequiredRole: plugin.AdminRoleOwner,
			Handler: func(w http.ResponseWriter, _ *http.Request) {
				f.ownerCalls.Add(1)
				_, _ = w.Write([]byte("owner-ok"))
			},
		},
		{
			Method: http.MethodPost, Path: "block", RequiredRole: plugin.AdminRoleOperator,
			Handler: func(w http.ResponseWriter, _ *http.Request) {
				f.blockCalls.Add(1)
				f.blockOnce.Do(func() { close(f.blockEntered) })
				<-f.blockRelease
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				raw, _ := jsonx.Marshal(map[string]any{"error": "blocked with " + secret})
				_, _ = w.Write(raw)
			},
		},
	}

	reg := plugin.NewRegistry()
	if err := reg.Register(func() *plugin.Descriptor {
		return &plugin.Descriptor{
			Manifest: plugin.Manifest{
				APIVersion: "v2", Name: "auditops", Version: "1.0.0",
				Scope: plugin.ScopeNode, Source: plugin.SourceBuiltin, Isolation: plugin.IsolationInProc,
			},
			ConfigSchema: []plugin.ConfigField{
				{Key: "api_token", Type: plugin.ConfigTypeSecret},
			},
			Setup: func(pctx *plugin.Context) (any, error) {
				for _, route := range routes {
					if err := pctx.AdminRoutes.Add(route); err != nil {
						return nil, err
					}
				}
				return "auditops-instance", nil
			},
		}
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	host, err := plugin.NewHost(plugin.HostConfig{
		Scope: plugin.ScopeNode, Registry: reg, Extensions: f.ext,
		Config: map[string]map[string]any{"auditops": {"api_token": secret}},
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := host.Start(context.Background()); err != nil {
		t.Fatalf("Start host: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(context.Background()) })
	f.host = host
	return f
}

func (f *pluginWriteFixture920) config(audits *auditCollector920, store IdempotencyStore, auditStore AuditStore) Config {
	cfg := controlExtensionConfig(f.ext, false)
	if audits != nil {
		cfg.Audit = audits.record
	}
	if store != nil {
		cfg.Idempotency = store
	}
	if auditStore != nil {
		cfg.AuditStore = auditStore
	}
	return cfg
}

func findAudit920(events []AuditEvent, pred func(AuditEvent) bool) (AuditEvent, bool) {
	for _, event := range events {
		if pred(event) {
			return event, true
		}
	}
	return AuditEvent{}, false
}

func requireAudit920(t *testing.T, events []AuditEvent, label string, pred func(AuditEvent) bool) AuditEvent {
	t.Helper()
	event, ok := findAudit920(events, pred)
	if !ok {
		t.Fatalf("missing audit event %s; events=%+v", label, events)
	}
	return event
}

func assertAuditNoSecret920(t *testing.T, event AuditEvent, secrets ...string) {
	t.Helper()
	raw, err := jsonx.Marshal(event)
	if err != nil {
		t.Fatalf("marshal audit event: %v", err)
	}
	assertNoSecretForms(t, "audit event "+event.Action, raw, secrets...)
}

func pluginFixtureSecrets920(extra ...string) []string {
	out := []string{pluginWriteSecret920, testViewerToken, testOperatorToken, testOwnerToken}
	return append(out, extra...)
}

// TestPluginAdminWriteRoutesAuditRedactionAndReadOnlyBehavior920 覆盖 #920 AC-1/AC-3：
// 成功、解析失败、panic、响应/请求超限、角色拒绝、未鉴权、未知路由都产生含
// actor/role/target/request-id/status/result 且无秘密的审计；GET/HEAD 行为不变。
func TestPluginAdminWriteRoutesAuditRedactionAndReadOnlyBehavior920(t *testing.T) {
	f := newPluginWriteFixture920(t, pluginWriteSecret920)
	audits := &auditCollector920{}
	_, base := startServer(t, f.config(audits, nil, nil))
	secrets := pluginFixtureSecrets920()

	// GET/HEAD 读路径保持原行为：不要求幂等键、不写成功审计。
	read := do(t, requestSpec{
		Method: http.MethodGet, URL: base + "/api/v1/plugins/auditops/read",
		Token: testViewerToken, Headers: map[string]string{HeaderRequestID: "req-get-920"},
	})
	if read.Status != http.StatusOK || string(read.Body) != "read-ok" {
		t.Fatalf("GET read = %d %s", read.Status, read.Body)
	}
	read2 := do(t, requestSpec{
		Method: http.MethodGet, URL: base + "/api/v1/plugins/auditops/read?x=1",
		Token: testViewerToken,
		Headers: map[string]string{
			HeaderRequestID:      "req-get-2-920",
			HeaderIdempotencyKey: "get-key-ignored-920",
		},
	})
	if read2.Status != http.StatusOK || string(read2.Body) != "read-ok" ||
		read2.Header.Get(HeaderIdempotent) != "" || read2.Header.Get("ETag") != "" {
		t.Fatalf("GET read with key = %d headers=%v %s", read2.Status, read2.Header, read2.Body)
	}
	if f.readCalls.Load() != 2 {
		t.Fatalf("GET read calls = %d, want 2 (GET must remain repeatable)", f.readCalls.Load())
	}
	head := do(t, requestSpec{
		Method: http.MethodHead, URL: base + "/api/v1/plugins/auditops/head",
		Token: testViewerToken, Headers: map[string]string{HeaderRequestID: "req-head-920"},
	})
	if head.Status != http.StatusOK || f.headCalls.Load() != 1 {
		t.Fatalf("HEAD head = %d calls=%d", head.Status, f.headCalls.Load())
	}
	options := do(t, requestSpec{
		Method: http.MethodOptions, URL: base + "/api/v1/plugins/auditops/read",
		Token: testViewerToken,
	})
	if options.Status != http.StatusNotFound {
		t.Fatalf("OPTIONS read = %d, want 404", options.Status)
	}
	if got := audits.count(); got != 0 {
		t.Fatalf("read-only plugin routes must not emit audit events: %d (%+v)", got, audits.snapshot())
	}

	// 成功写路由：响应/ETag 脱敏且审计一次。
	success := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Token: testOperatorToken,
		Headers: map[string]string{
			HeaderRequestID: "req-write-920",
		},
		Body: `{"x":1}`,
	})
	if success.Status != http.StatusCreated {
		t.Fatalf("write success = %d %s", success.Status, success.Body)
	}
	assertNoSecretForms(t, "write response", success.Body, secrets...)
	assertNoSecretForms(t, "write ETag", []byte(success.Header.Get("ETag")), secrets...)
	if !bytes.Contains(success.Body, []byte(pluginRedacted)) ||
		!strings.Contains(success.Header.Get("ETag"), pluginRedacted) ||
		success.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("write response missing redaction/content-type: headers=%v body=%s",
			success.Header, success.Body)
	}
	if f.writeCalls.Load() != 1 {
		t.Fatalf("write calls = %d, want 1", f.writeCalls.Load())
	}
	auditsNow := audits.snapshot()
	successEvent := requireAudit920(t, auditsNow, "success", func(e AuditEvent) bool {
		return e.RequestID == "req-write-920"
	})
	if successEvent.Action != "plugin.route.auditops" ||
		successEvent.Target != "POST /api/v1/plugins/auditops/write" ||
		successEvent.Actor != "operator" || successEvent.Role != RoleOperator ||
		successEvent.Result != AuditResultSuccess || successEvent.Status != http.StatusCreated ||
		successEvent.IdempotencyKey != "" || successEvent.Error != "" {
		t.Fatalf("success audit = %+v", successEvent)
	}
	assertAuditNoSecret920(t, successEvent, secrets...)

	// 解析失败（handler 返回 400 且正文含秘密）：审计 failure，响应脱敏。
	parse := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/parse",
		Token:   testOperatorToken,
		Headers: map[string]string{HeaderRequestID: "req-parse-920"},
		Body:    `{"n":`,
	})
	if parse.Status != http.StatusBadRequest {
		t.Fatalf("parse status = %d %s", parse.Status, parse.Body)
	}
	assertNoSecretForms(t, "parse response", parse.Body, secrets...)
	if !bytes.Contains(parse.Body, []byte(pluginRedacted)) {
		t.Fatalf("parse response not redacted: %s", parse.Body)
	}
	parseEvent := requireAudit920(t, audits.snapshot(), "parse failure", func(e AuditEvent) bool {
		return e.RequestID == "req-parse-920"
	})
	if parseEvent.Action != "plugin.route.auditops" ||
		parseEvent.Target != "POST /api/v1/plugins/auditops/parse" ||
		parseEvent.Actor != "operator" || parseEvent.Role != RoleOperator ||
		parseEvent.Result != AuditResultFailure || parseEvent.Status != http.StatusBadRequest ||
		parseEvent.Error == "" {
		t.Fatalf("parse audit = %+v", parseEvent)
	}
	assertAuditNoSecret920(t, parseEvent, secrets...)

	// handler panic：500 plugin_panic，响应与审计脱敏。
	panicResp := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/panic",
		Token:   testOperatorToken,
		Headers: map[string]string{HeaderRequestID: "req-panic-920"},
	})
	if panicResp.Status != http.StatusInternalServerError {
		t.Fatalf("panic status = %d %s", panicResp.Status, panicResp.Body)
	}
	panicErr := decodeError(t, panicResp.Body)
	assertNoSecretForms(t, "panic response", panicResp.Body, secrets...)
	if panicErr.Code != "plugin_panic" || !strings.Contains(panicErr.Error, pluginRedacted) {
		t.Fatalf("panic body = %+v", panicErr)
	}
	panicEvent := requireAudit920(t, audits.snapshot(), "panic failure", func(e AuditEvent) bool {
		return e.RequestID == "req-panic-920"
	})
	if panicEvent.Result != AuditResultFailure || panicEvent.Status != http.StatusInternalServerError ||
		!strings.Contains(panicEvent.Error, pluginRedacted) {
		t.Fatalf("panic audit = %+v", panicEvent)
	}
	assertAuditNoSecret920(t, panicEvent, secrets...)

	// handler 响应超过 256KiB：502，审计 failure。
	oversizeResp := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/oversize-response",
		Token:   testOperatorToken,
		Headers: map[string]string{HeaderRequestID: "req-oversize-resp-920"},
	})
	if oversizeResp.Status != http.StatusBadGateway {
		t.Fatalf("oversize response = %d %s", oversizeResp.Status, oversizeResp.Body)
	}
	if errResp := decodeError(t, oversizeResp.Body); errResp.Code != "plugin_response_too_large" {
		t.Fatalf("oversize response body = %+v", errResp)
	}
	oversizeRespEvent := requireAudit920(t, audits.snapshot(), "oversize response", func(e AuditEvent) bool {
		return e.RequestID == "req-oversize-resp-920"
	})
	if oversizeRespEvent.Result != AuditResultFailure ||
		oversizeRespEvent.Status != http.StatusBadGateway ||
		oversizeRespEvent.Target != "POST /api/v1/plugins/auditops/oversize-response" {
		t.Fatalf("oversize response audit = %+v", oversizeRespEvent)
	}
	assertAuditNoSecret920(t, oversizeRespEvent, secrets...)

	// 请求体超过 1MiB（无 key 与带 key）都拒绝且不执行 handler，并审计 failure。
	tooLarge := strings.Repeat("a", plugin.MaxPluginAdminRequestBodyBytes+1)
	oversizeReq := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Token: testOperatorToken, Body: tooLarge,
		Headers: map[string]string{HeaderRequestID: "req-oversize-req-920"},
	})
	if oversizeReq.Status != http.StatusRequestEntityTooLarge ||
		decodeError(t, oversizeReq.Body).Code != "request_too_large" {
		t.Fatalf("oversize request = %d %s", oversizeReq.Status, oversizeReq.Body)
	}
	if f.writeCalls.Load() != 1 {
		t.Fatalf("oversize request invoked handler: calls=%d", f.writeCalls.Load())
	}
	oversizeReqEvent := requireAudit920(t, audits.snapshot(), "oversize request", func(e AuditEvent) bool {
		return e.RequestID == "req-oversize-req-920"
	})
	if oversizeReqEvent.Result != AuditResultFailure ||
		oversizeReqEvent.Status != http.StatusRequestEntityTooLarge ||
		oversizeReqEvent.Target != "POST /api/v1/plugins/auditops/write" {
		t.Fatalf("oversize request audit = %+v", oversizeReqEvent)
	}
	assertAuditNoSecret920(t, oversizeReqEvent, secrets...)

	oversizeKeyed := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Token: testOperatorToken, Body: tooLarge,
		Headers: map[string]string{
			HeaderRequestID:      "req-oversize-key-920",
			HeaderIdempotencyKey: "oversize-key-920",
		},
	})
	if oversizeKeyed.Status != http.StatusRequestEntityTooLarge ||
		decodeError(t, oversizeKeyed.Body).Code != "request_too_large" {
		t.Fatalf("oversize keyed request = %d %s", oversizeKeyed.Status, oversizeKeyed.Body)
	}
	oversizeKeyEvent := requireAudit920(t, audits.snapshot(), "oversize keyed", func(e AuditEvent) bool {
		return e.RequestID == "req-oversize-key-920"
	})
	if oversizeKeyEvent.Result != AuditResultFailure ||
		oversizeKeyEvent.Status != http.StatusRequestEntityTooLarge ||
		oversizeKeyEvent.IdempotencyKey != "oversize-key-920" {
		t.Fatalf("oversize keyed audit = %+v", oversizeKeyEvent)
	}
	assertAuditNoSecret920(t, oversizeKeyEvent, secrets...)
	// 被 413 拒绝的请求不得写入幂等记录或占用 key：同一 key 可正常执行一次。
	retryKeyed := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Token: testOperatorToken, Body: `{"after":413}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-after-413-920",
			HeaderIdempotencyKey: "oversize-key-920",
		},
	})
	if retryKeyed.Status != http.StatusCreated {
		t.Fatalf("retry after rejected oversize = %d %s", retryKeyed.Status, retryKeyed.Body)
	}
	if f.writeCalls.Load() != 2 {
		t.Fatalf("retry after rejected oversize calls = %d, want 2", f.writeCalls.Load())
	}

	// 路由级 RBAC 拒绝（operator 访问 owner 路由）：403 plugin.route 审计。
	denied := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/owner",
		Token:   testOperatorToken,
		Headers: map[string]string{HeaderRequestID: "req-denied-920"},
	})
	if denied.Status != http.StatusForbidden ||
		decodeError(t, denied.Body).Code != "forbidden" || f.ownerCalls.Load() != 0 {
		t.Fatalf("owner route as operator = %d %s calls=%d", denied.Status, denied.Body, f.ownerCalls.Load())
	}
	deniedEvent := requireAudit920(t, audits.snapshot(), "route denied", func(e AuditEvent) bool {
		return e.RequestID == "req-denied-920"
	})
	if deniedEvent.Action != "plugin.route.auditops" ||
		deniedEvent.Target != "POST /api/v1/plugins/auditops/owner" ||
		deniedEvent.Actor != "operator" || deniedEvent.Role != RoleOperator ||
		deniedEvent.Result != AuditResultDenied || deniedEvent.Status != http.StatusForbidden {
		t.Fatalf("denied audit = %+v", deniedEvent)
	}
	assertAuditNoSecret920(t, deniedEvent, secrets...)

	// 全局 operator 下限拒绝 viewer 写入（中间件审计 http.post denied）。
	viewerWrite := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Token:   testViewerToken,
		Headers: map[string]string{HeaderRequestID: "req-viewer-920"},
		Body:    `{}`,
	})
	if viewerWrite.Status != http.StatusForbidden || f.writeCalls.Load() != 2 {
		t.Fatalf("viewer write = %d calls=%d", viewerWrite.Status, f.writeCalls.Load())
	}
	viewerEvent := requireAudit920(t, audits.snapshot(), "viewer write denied", func(e AuditEvent) bool {
		return e.RequestID == "req-viewer-920"
	})
	if viewerEvent.Action != "http.post" ||
		viewerEvent.Target != "/api/v1/plugins/auditops/write" ||
		viewerEvent.Actor != "viewer" || viewerEvent.Role != RoleViewer ||
		viewerEvent.Result != AuditResultDenied || viewerEvent.Status != http.StatusForbidden {
		t.Fatalf("viewer write audit = %+v", viewerEvent)
	}
	assertAuditNoSecret920(t, viewerEvent, secrets...)

	// 未鉴权写入：401 unauthorized 审计。
	anon := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/write",
		Headers: map[string]string{HeaderRequestID: "req-anon-920"},
		Body:    `{}`,
	})
	if anon.Status != http.StatusUnauthorized {
		t.Fatalf("anonymous write = %d %s", anon.Status, anon.Body)
	}
	anonEvent := requireAudit920(t, audits.snapshot(), "anonymous write", func(e AuditEvent) bool {
		return e.RequestID == "req-anon-920"
	})
	if anonEvent.Action != "http.post" || anonEvent.Actor != "unknown" ||
		anonEvent.Result != AuditResultUnauthorized || anonEvent.Status != http.StatusUnauthorized {
		t.Fatalf("anonymous audit = %+v", anonEvent)
	}
	assertAuditNoSecret920(t, anonEvent, secrets...)

	// 已认证但未匹配的写路由：404 也写 plugin.route 审计。
	unknown := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/auditops/nope",
		Token:   testOperatorToken,
		Headers: map[string]string{HeaderRequestID: "req-unknown-920"},
	})
	if unknown.Status != http.StatusNotFound {
		t.Fatalf("unknown route = %d %s", unknown.Status, unknown.Body)
	}
	unknownEvent := requireAudit920(t, audits.snapshot(), "unknown route", func(e AuditEvent) bool {
		return e.RequestID == "req-unknown-920"
	})
	if unknownEvent.Action != "plugin.route" ||
		unknownEvent.Target != "POST /api/v1/plugins/auditops/nope" ||
		unknownEvent.Actor != "operator" || unknownEvent.Role != RoleOperator ||
		unknownEvent.Result != AuditResultFailure || unknownEvent.Status != http.StatusNotFound {
		t.Fatalf("unknown route audit = %+v", unknownEvent)
	}
	assertAuditNoSecret920(t, unknownEvent, secrets...)

	// 审计存储失败不改变业务响应，事件仍交付回调且无秘密。
	t.Run("audit store failure preserves response", func(t *testing.T) {
		failFixture := newPluginWriteFixture920(t, pluginWriteSecret920)
		failAudits := &auditCollector920{}
		cfg := failFixture.config(failAudits, nil, failingAuditStore{})
		_, failBase := startServer(t, cfg)
		resp := do(t, requestSpec{
			Method: http.MethodPost, URL: failBase + "/api/v1/plugins/auditops/write",
			Token: testOperatorToken, Body: `{"audit":"fail"}`,
			Headers: map[string]string{HeaderRequestID: "req-audit-fail-920"},
		})
		if resp.Status != http.StatusCreated {
			t.Fatalf("write with failing audit store = %d %s", resp.Status, resp.Body)
		}
		assertNoSecretForms(t, "audit-store-failure response", resp.Body, secrets...)
		event := requireAudit920(t, failAudits.snapshot(), "audit failure callback", func(e AuditEvent) bool {
			return e.RequestID == "req-audit-fail-920"
		})
		if event.Result != AuditResultSuccess || event.Status != http.StatusCreated ||
			event.Actor != "operator" || event.Role != RoleOperator {
			t.Fatalf("audit failure callback event = %+v", event)
		}
		assertAuditNoSecret920(t, event, secrets...)
	})

	// 读取请求体失败：400 审计 failure 且不调用 handler。
	t.Run("body read error audited", func(t *testing.T) {
		errFixture := newPluginWriteFixture920(t, pluginWriteSecret920)
		errAudits := &auditCollector920{}
		server, err := New(errFixture.config(errAudits, nil, nil))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/write", errReadBody{})
		req.Header.Set("Authorization", "Bearer "+testOperatorToken)
		req.Header.Set(HeaderRequestID, "req-body-read-err-920")
		rec := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || errFixture.writeCalls.Load() != 0 {
			t.Fatalf("body read error = %d calls=%d body=%s", rec.Code, errFixture.writeCalls.Load(), rec.Body.String())
		}
		event := requireAudit920(t, errAudits.snapshot(), "body read error", func(e AuditEvent) bool {
			return e.RequestID == "req-body-read-err-920"
		})
		if event.Result != AuditResultFailure || event.Status != http.StatusBadRequest ||
			!strings.Contains(event.Error, "read request body") {
			t.Fatalf("body read error audit = %+v", event)
		}
		assertAuditNoSecret920(t, event, secrets...)
		assertNoSecretForms(t, "body read error response", rec.Body.Bytes(), secrets...)
	})

	// 缺失/空 actor 上下文 fail-closed 且各自写审计，不调用 handler。
	t.Run("missing and empty actor context", func(t *testing.T) {
		actorFixture := newPluginWriteFixture920(t, pluginWriteSecret920)
		actorAudits := &auditCollector920{}
		server, err := New(actorFixture.config(actorAudits, nil, nil))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/write", nil)
		rec := httptest.NewRecorder()
		server.handlePluginAdminWriteRoute(rec, req)
		if rec.Code != http.StatusUnauthorized || actorFixture.writeCalls.Load() != 0 {
			t.Fatalf("missing actor = %d calls=%d body=%s", rec.Code, actorFixture.writeCalls.Load(), rec.Body.String())
		}
		missing := requireAudit920(t, actorAudits.snapshot(), "missing actor", func(e AuditEvent) bool {
			return e.Action == "plugin.route.auditops" && e.Result == AuditResultUnauthorized
		})
		if missing.Status != http.StatusUnauthorized || missing.Actor != "unknown" ||
			missing.Target != "POST /api/v1/plugins/auditops/write" ||
			missing.RequestID == "" || missing.RequestID != rec.Header().Get(HeaderRequestID) {
			t.Fatalf("missing actor audit = %+v", missing)
		}
		assertAuditNoSecret920(t, missing, secrets...)

		emptyReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/write", nil)
		emptyReq = emptyReq.WithContext(WithActor(emptyReq.Context(), Actor{Source: "token"}))
		emptyRec := httptest.NewRecorder()
		server.handlePluginAdminWriteRoute(emptyRec, emptyReq)
		if emptyRec.Code != http.StatusForbidden || actorFixture.writeCalls.Load() != 0 {
			t.Fatalf("empty actor = %d calls=%d body=%s", emptyRec.Code, actorFixture.writeCalls.Load(), emptyRec.Body.String())
		}
		empty := requireAudit920(t, actorAudits.snapshot(), "empty actor", func(e AuditEvent) bool {
			return e.Action == "plugin.route.auditops" && e.Result == AuditResultDenied
		})
		if empty.Status != http.StatusForbidden || empty.Target != "POST /api/v1/plugins/auditops/write" {
			t.Fatalf("empty actor audit = %+v", empty)
		}
		assertAuditNoSecret920(t, empty, secrets...)
	})
}

// TestPluginAdminWriteRouteIdempotencyReplayConflictPersistenceAndConcurrency920
// 覆盖 #920 AC-2：Idempotency-Key 重放/冲突/重启持久化/响应头与正文一致、
// 并发串行化且副作用只执行一次、文件不泄漏秘密；非法 key 被拒绝并审计。
func TestPluginAdminWriteRouteIdempotencyReplayConflictPersistenceAndConcurrency920(t *testing.T) {
	f := newPluginWriteFixture920(t, pluginWriteSecret920)
	audits := &auditCollector920{}
	dir := t.TempDir()
	storePath := filepath.Join(dir, "idempotency.json")
	auditPath := filepath.Join(dir, "audit.jsonl")
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	auditStore, err := OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("OpenFileAuditLog: %v", err)
	}
	t.Cleanup(func() { _ = auditStore.Close() })
	server, base := startServer(t, f.config(audits, store, auditStore))
	secrets := pluginFixtureSecrets920()
	endpoint := base + "/api/v1/plugins/auditops/write"
	const key = "plugin-key-920"

	// 非法 Idempotency-Key 拒绝且不执行 handler。
	invalidKey := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"x":0}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-invalid-key-920",
			HeaderIdempotencyKey: "bad key 920",
		},
	})
	if invalidKey.Status != http.StatusBadRequest ||
		decodeError(t, invalidKey.Body).Code != "invalid" || f.writeCalls.Load() != 0 {
		t.Fatalf("invalid idempotency key = %d %s calls=%d", invalidKey.Status, invalidKey.Body, f.writeCalls.Load())
	}
	invalidEvent := requireAudit920(t, audits.snapshot(), "invalid key", func(e AuditEvent) bool {
		return e.RequestID == "req-invalid-key-920"
	})
	if invalidEvent.Result != AuditResultFailure || invalidEvent.Status != http.StatusBadRequest ||
		invalidEvent.Action != "plugin.route.auditops" ||
		invalidEvent.Target != "POST /api/v1/plugins/auditops/write" {
		t.Fatalf("invalid key audit = %+v", invalidEvent)
	}
	assertAuditNoSecret920(t, invalidEvent, secrets...)

	// 首次执行：201，响应体/ETag 脱敏；幂等记录与审计落盘无秘密。
	first := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
		Body: `{"op":"create"}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-first",
			HeaderIdempotencyKey: key,
		},
	})
	if first.Status != http.StatusCreated || first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("first = %d headers=%v %s", first.Status, first.Header, first.Body)
	}
	if f.writeCalls.Load() != 1 {
		t.Fatalf("write calls after first = %d, want 1", f.writeCalls.Load())
	}
	etag := first.Header.Get("ETag")
	assertNoSecretForms(t, "first response body", first.Body, secrets...)
	assertNoSecretForms(t, "first response ETag", []byte(etag), secrets...)
	if first.Header.Get("Content-Type") != "application/json" ||
		!strings.Contains(etag, pluginRedacted) || !bytes.Contains(first.Body, []byte(pluginRedacted)) {
		t.Fatalf("first response headers/body not redacted: headers=%v body=%s", first.Header, first.Body)
	}
	assertNoSecretForms(t, "idempotency file after first", mustReadFile(t, storePath), secrets...)
	assertNoSecretForms(t, "audit file after first", mustReadFile(t, auditPath), secrets...)
	record, ok := store.Get(key)
	if !ok {
		t.Fatalf("idempotency record %q missing", key)
	}
	if record.Status != http.StatusCreated || record.Headers["Content-Type"] != "application/json" ||
		record.Headers["ETag"] != etag || record.BodyHash != hashString(record.Body) {
		t.Fatalf("idempotency record = %+v", record)
	}
	assertNoSecretForms(t, "idempotency record body", []byte(record.Body), secrets...)
	assertNoSecretForms(t, "idempotency record headers", []byte(strings.Join([]string{
		record.Headers["ETag"], record.Headers["Content-Type"],
	}, "|")), secrets...)
	firstEvent := requireAudit920(t, audits.snapshot(), "first success", func(e AuditEvent) bool {
		return e.RequestID == "req-920-first"
	})
	if firstEvent.Action != "plugin.route.auditops" ||
		firstEvent.Target != "POST /api/v1/plugins/auditops/write" ||
		firstEvent.Actor != "operator" || firstEvent.Role != RoleOperator ||
		firstEvent.Result != AuditResultSuccess || firstEvent.Status != http.StatusCreated ||
		firstEvent.IdempotencyKey != key {
		t.Fatalf("first audit = %+v", firstEvent)
	}
	assertAuditNoSecret920(t, firstEvent, secrets...)

	// 同 key 同请求重放：状态/正文/ETag/Content-Type 一致，副作用不重复，审计 replayed。
	replay := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
		Body: `{"op":"create"}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-replay",
			HeaderIdempotencyKey: key,
		},
	})
	if replay.Status != http.StatusCreated || replay.Header.Get(HeaderIdempotent) != "true" ||
		!bytes.Equal(replay.Body, first.Body) || replay.Header.Get("ETag") != etag ||
		replay.Header.Get("Content-Type") != first.Header.Get("Content-Type") {
		t.Fatalf("replay = %d headers=%v body=%s, want status/body/ETag/CT identical to %v/%s",
			replay.Status, replay.Header, replay.Body, first.Header, first.Body)
	}
	if replay.Header.Get(HeaderRequestID) != "req-920-replay" {
		t.Fatalf("replay request id = %q", replay.Header.Get(HeaderRequestID))
	}
	if f.writeCalls.Load() != 1 {
		t.Fatalf("replay invoked handler: calls=%d", f.writeCalls.Load())
	}
	assertNoSecretForms(t, "replay body", replay.Body, secrets...)
	replayEvent := requireAudit920(t, audits.snapshot(), "replay", func(e AuditEvent) bool {
		return e.RequestID == "req-920-replay"
	})
	if replayEvent.Action != "plugin.route.auditops" ||
		replayEvent.Target != "POST /api/v1/plugins/auditops/write" ||
		replayEvent.Actor != "operator" || replayEvent.Role != RoleOperator ||
		replayEvent.Result != AuditResultReplayed || replayEvent.Status != http.StatusCreated ||
		replayEvent.IdempotencyKey != key {
		t.Fatalf("replay audit = %+v", replayEvent)
	}
	assertAuditNoSecret920(t, replayEvent, secrets...)

	// 同 key 不同 body / 不同 query：409 idempotency_conflict，不执行 handler。
	for _, tc := range []struct {
		name  string
		url   string
		body  string
		reqID string
	}{
		{"different body", endpoint, `{"op":"other"}`, "req-920-conflict-body"},
		{"different query", endpoint + "?x=1", `{"op":"create"}`, "req-920-conflict-query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conflict := do(t, requestSpec{
				Method: http.MethodPost, URL: tc.url, Token: testOperatorToken, Body: tc.body,
				Headers: map[string]string{
					HeaderRequestID:      tc.reqID,
					HeaderIdempotencyKey: key,
				},
			})
			if conflict.Status != http.StatusConflict ||
				conflict.Header.Get(HeaderIdempotent) != "" ||
				decodeError(t, conflict.Body).Code != "idempotency_conflict" {
				t.Fatalf("conflict = %d headers=%v %s", conflict.Status, conflict.Header, conflict.Body)
			}
			if f.writeCalls.Load() != 1 {
				t.Fatalf("conflict invoked handler: calls=%d", f.writeCalls.Load())
			}
			event := requireAudit920(t, audits.snapshot(), tc.name, func(e AuditEvent) bool {
				return e.RequestID == tc.reqID
			})
			if event.Result != AuditResultConflict || event.Status != http.StatusConflict ||
				event.Action != "plugin.route.auditops" ||
				event.Target != "POST /api/v1/plugins/auditops/write" ||
				event.IdempotencyKey != key {
				t.Fatalf("conflict audit = %+v", event)
			}
			assertAuditNoSecret920(t, event, secrets...)
		})
	}

	// 不同 key 同请求正常执行新副作用。
	otherKey := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
		Body: `{"op":"create"}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-other-key",
			HeaderIdempotencyKey: "other-key-920",
		},
	})
	if otherKey.Status != http.StatusCreated || f.writeCalls.Load() != 2 {
		t.Fatalf("different key = %d calls=%d", otherKey.Status, f.writeCalls.Load())
	}

	// 方法大小写归一：小写 post 与标准 POST 共享同一指纹并重放。
	caseKey := "plugin-case-key-920"
	lower := do(t, requestSpec{
		Method: "post", URL: endpoint, Token: testOperatorToken, Body: `{"case":true}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-lower",
			HeaderIdempotencyKey: caseKey,
		},
	})
	if lower.Status != http.StatusCreated || f.writeCalls.Load() != 3 {
		t.Fatalf("lowercase method = %d calls=%d body=%s", lower.Status, f.writeCalls.Load(), lower.Body)
	}
	upper := do(t, requestSpec{
		Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"case":true}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-upper",
			HeaderIdempotencyKey: caseKey,
		},
	})
	if upper.Status != http.StatusCreated || upper.Header.Get(HeaderIdempotent) != "true" ||
		!bytes.Equal(upper.Body, lower.Body) || f.writeCalls.Load() != 3 {
		t.Fatalf("uppercase replay after lowercase = %d headers=%v calls=%d body=%s",
			upper.Status, upper.Header, f.writeCalls.Load(), upper.Body)
	}
	lowerEvent := requireAudit920(t, audits.snapshot(), "lowercase method audit", func(e AuditEvent) bool {
		return e.RequestID == "req-920-lower"
	})
	if lowerEvent.Target != "POST /api/v1/plugins/auditops/write" || lowerEvent.Result != AuditResultSuccess {
		t.Fatalf("lowercase audit = %+v", lowerEvent)
	}
	upperEvent := requireAudit920(t, audits.snapshot(), "uppercase replay audit", func(e AuditEvent) bool {
		return e.RequestID == "req-920-upper"
	})
	if upperEvent.Result != AuditResultReplayed || upperEvent.Target != "POST /api/v1/plugins/auditops/write" {
		t.Fatalf("uppercase replay audit = %+v", upperEvent)
	}

	// 审计文件已包含成功/重放/冲突记录且不含任何秘密。
	fileEvents, err := auditStore.Query(AuditFilter{Action: "plugin.route.auditops", Limit: 100})
	if err != nil {
		t.Fatalf("audit Query: %v", err)
	}
	if _, ok := findAudit920(fileEvents, func(e AuditEvent) bool {
		return e.Action == "plugin.route.auditops" && e.Result == AuditResultSuccess &&
			e.Status == http.StatusCreated && e.Actor == "operator" && e.Role == RoleOperator
	}); !ok {
		t.Fatalf("audit store missing success event: %+v", fileEvents)
	}
	if _, ok := findAudit920(fileEvents, func(e AuditEvent) bool {
		return e.Action == "plugin.route.auditops" && e.Result == AuditResultReplayed &&
			e.Status == http.StatusCreated && e.Actor == "operator" && e.Role == RoleOperator
	}); !ok {
		t.Fatalf("audit store missing replayed event: %+v", fileEvents)
	}

	// 重启：重新打开幂等与审计文件，同 key 重放不重复副作用。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop server: %v", err)
	}
	store2, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen idempotency store: %v", err)
	}
	auditStore2, err := OpenFileAuditLog(auditPath)
	if err != nil {
		t.Fatalf("reopen audit log: %v", err)
	}
	t.Cleanup(func() { _ = auditStore2.Close() })
	audits2 := &auditCollector920{}
	_, base2 := startServer(t, f.config(audits2, store2, auditStore2))
	restartReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: base2 + "/api/v1/plugins/auditops/write",
		Token: testOperatorToken, Body: `{"op":"create"}`,
		Headers: map[string]string{
			HeaderRequestID:      "req-920-restart",
			HeaderIdempotencyKey: key,
		},
	})
	if restartReplay.Status != http.StatusCreated ||
		restartReplay.Header.Get(HeaderIdempotent) != "true" ||
		!bytes.Equal(restartReplay.Body, first.Body) ||
		restartReplay.Header.Get("ETag") != etag ||
		restartReplay.Header.Get("Content-Type") != first.Header.Get("Content-Type") {
		t.Fatalf("restart replay = %d headers=%v body=%s", restartReplay.Status, restartReplay.Header, restartReplay.Body)
	}
	if f.writeCalls.Load() != 3 {
		t.Fatalf("restart replay invoked handler: calls=%d", f.writeCalls.Load())
	}
	restartEvent := requireAudit920(t, audits2.snapshot(), "restart replay", func(e AuditEvent) bool {
		return e.RequestID == "req-920-restart"
	})
	if restartEvent.Result != AuditResultReplayed || restartEvent.Status != http.StatusCreated ||
		restartEvent.Actor != "operator" || restartEvent.Role != RoleOperator ||
		restartEvent.IdempotencyKey != key {
		t.Fatalf("restart replay audit = %+v", restartEvent)
	}
	assertAuditNoSecret920(t, restartEvent, secrets...)
	persistedEvents, err := auditStore2.Query(AuditFilter{Action: "plugin.route.auditops", Limit: 100})
	if err != nil {
		t.Fatalf("reopened audit Query: %v", err)
	}
	if _, ok := findAudit920(persistedEvents, func(e AuditEvent) bool {
		return e.RequestID == "req-920-restart" && e.Result == AuditResultReplayed &&
			e.Status == http.StatusCreated
	}); !ok {
		t.Fatalf("persisted audit missing restart replay event: %+v", persistedEvents)
	}

	// 并发同 key：串行化执行一次，其余重放，响应与审计一致。
	const workers = 8
	concurrentKey := "concurrent-key-920"
	baseline := f.writeCalls.Load()
	start := make(chan struct{})
	results := make(chan asyncResult920, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, err := http.NewRequest(http.MethodPost, base2+"/api/v1/plugins/auditops/write",
				strings.NewReader(`{"concurrent":true}`))
			if err != nil {
				results <- asyncResult920{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+testOperatorToken)
			req.Header.Set(HeaderIdempotencyKey, concurrentKey)
			req.Header.Set(HeaderRequestID, fmt.Sprintf("req-concurrent-%d-920", i))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- asyncResult920{err: err}
				return
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				results <- asyncResult920{err: err}
				return
			}
			results <- asyncResult920{status: resp.StatusCode, body: raw, header: resp.Header}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var baselineBody []byte
	var baselineETag string
	replayed := 0
	successSeen := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent request error: %v", result.err)
		}
		if result.status != http.StatusCreated {
			t.Fatalf("concurrent status = %d body=%s", result.status, result.body)
		}
		assertNoSecretForms(t, "concurrent response", result.body, secrets...)
		if baselineBody == nil {
			baselineBody = append([]byte(nil), result.body...)
			baselineETag = result.header.Get("ETag")
		} else if !bytes.Equal(result.body, baselineBody) || result.header.Get("ETag") != baselineETag {
			t.Fatalf("concurrent response mismatch: body=%s etag=%q vs %s/%q",
				result.body, result.header.Get("ETag"), baselineBody, baselineETag)
		}
		if result.header.Get(HeaderIdempotent) == "true" {
			replayed++
		} else {
			successSeen++
		}
	}
	if successSeen != 1 || replayed != workers-1 {
		t.Fatalf("concurrent outcomes success=%d replayed=%d, want 1/%d", successSeen, replayed, workers-1)
	}
	if got := f.writeCalls.Load() - baseline; got != 1 {
		t.Fatalf("concurrent handler calls = %d, want 1", got)
	}
	concurrentEvents := func() []AuditEvent {
		var out []AuditEvent
		for _, event := range audits2.snapshot() {
			if event.IdempotencyKey == concurrentKey {
				out = append(out, event)
			}
		}
		return out
	}()
	if len(concurrentEvents) != workers {
		t.Fatalf("concurrent audit events = %d, want %d", len(concurrentEvents), workers)
	}
	eventSuccess, eventReplayed := 0, 0
	seenIDs := make(map[string]bool, workers)
	for _, event := range concurrentEvents {
		if event.Action != "plugin.route.auditops" ||
			event.Target != "POST /api/v1/plugins/auditops/write" ||
			event.Actor != "operator" || event.Role != RoleOperator ||
			event.Status != http.StatusCreated || !strings.HasPrefix(event.RequestID, "req-concurrent-") {
			t.Fatalf("concurrent audit event = %+v", event)
		}
		if seenIDs[event.RequestID] {
			t.Fatalf("duplicate request id in concurrent audit: %s", event.RequestID)
		}
		seenIDs[event.RequestID] = true
		switch event.Result {
		case AuditResultSuccess:
			eventSuccess++
		case AuditResultReplayed:
			eventReplayed++
		default:
			t.Fatalf("unexpected concurrent audit result: %+v", event)
		}
		assertAuditNoSecret920(t, event, secrets...)
	}
	if eventSuccess != 1 || eventReplayed != workers-1 {
		t.Fatalf("concurrent audit success=%d replayed=%d, want 1/%d", eventSuccess, eventReplayed, workers-1)
	}
	assertNoSecretForms(t, "final idempotency file", mustReadFile(t, storePath), secrets...)
	assertNoSecretForms(t, "final audit file", mustReadFile(t, auditPath), secrets...)
}

// TestPluginAdminWriteRouteFailureTimeoutCancellationAndDisable920 覆盖 #920
// 行为矩阵：解析失败缓存/冲突、超时与取消只产生单条审计且不错误缓存、插件
// 请求处理期间被禁用仍返回审计错误且按路由快照脱敏旧配置秘密。
func TestPluginAdminWriteRouteFailureTimeoutCancellationAndDisable920(t *testing.T) {
	secrets := pluginFixtureSecrets920()

	t.Run("parse failure cached replay and conflict", func(t *testing.T) {
		f := newPluginWriteFixture920(t, pluginWriteSecret920)
		audits := &auditCollector920{}
		store := NewMemoryIdempotencyStore(time.Hour)
		_, base := startServer(t, f.config(audits, store, nil))
		endpoint := base + "/api/v1/plugins/auditops/parse"
		const key = "parse-key-920"

		first := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"n":`,
			Headers: map[string]string{HeaderRequestID: "req-parse-first-920", HeaderIdempotencyKey: key},
		})
		if first.Status != http.StatusBadRequest || f.parseCalls.Load() != 1 {
			t.Fatalf("parse failure = %d calls=%d body=%s", first.Status, f.parseCalls.Load(), first.Body)
		}
		assertNoSecretForms(t, "parse failure body", first.Body, secrets...)
		failureEvent := requireAudit920(t, audits.snapshot(), "parse failure", func(e AuditEvent) bool {
			return e.RequestID == "req-parse-first-920"
		})
		if failureEvent.Result != AuditResultFailure || failureEvent.Status != http.StatusBadRequest ||
			failureEvent.IdempotencyKey != key {
			t.Fatalf("parse failure audit = %+v", failureEvent)
		}
		assertAuditNoSecret920(t, failureEvent, secrets...)
		if record, ok := store.Get(key); !ok || record.Status != http.StatusBadRequest {
			t.Fatalf("parse failure record = %+v found=%t", record, ok)
		}

		replay := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"n":`,
			Headers: map[string]string{HeaderRequestID: "req-parse-replay-920", HeaderIdempotencyKey: key},
		})
		if replay.Status != http.StatusBadRequest || replay.Header.Get(HeaderIdempotent) != "true" ||
			!bytes.Equal(replay.Body, first.Body) || f.parseCalls.Load() != 1 {
			t.Fatalf("parse replay = %d headers=%v body=%s calls=%d",
				replay.Status, replay.Header, replay.Body, f.parseCalls.Load())
		}
		replayEvent := requireAudit920(t, audits.snapshot(), "parse replay", func(e AuditEvent) bool {
			return e.RequestID == "req-parse-replay-920"
		})
		if replayEvent.Result != AuditResultReplayed || replayEvent.Status != http.StatusBadRequest {
			t.Fatalf("parse replay audit = %+v", replayEvent)
		}
		assertAuditNoSecret920(t, replayEvent, secrets...)

		conflict := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"n":2}`,
			Headers: map[string]string{HeaderRequestID: "req-parse-conflict-920", HeaderIdempotencyKey: key},
		})
		if conflict.Status != http.StatusConflict ||
			decodeError(t, conflict.Body).Code != "idempotency_conflict" || f.parseCalls.Load() != 1 {
			t.Fatalf("parse conflict = %d body=%s calls=%d", conflict.Status, conflict.Body, f.parseCalls.Load())
		}
		conflictEvent := requireAudit920(t, audits.snapshot(), "parse conflict", func(e AuditEvent) bool {
			return e.RequestID == "req-parse-conflict-920"
		})
		if conflictEvent.Result != AuditResultConflict || conflictEvent.Status != http.StatusConflict {
			t.Fatalf("parse conflict audit = %+v", conflictEvent)
		}

		// 新 key 成功解析返回 200 并缓存重放。
		const successKey = "parse-success-key-920"
		okResp := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"n":7}`,
			Headers: map[string]string{HeaderRequestID: "req-parse-ok-920", HeaderIdempotencyKey: successKey},
		})
		if okResp.Status != http.StatusOK || !strings.Contains(string(okResp.Body), `"n":7`) ||
			f.parseCalls.Load() != 2 {
			t.Fatalf("parse success = %d calls=%d body=%s", okResp.Status, f.parseCalls.Load(), okResp.Body)
		}
		okReplay := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken, Body: `{"n":7}`,
			Headers: map[string]string{HeaderRequestID: "req-parse-ok-replay-920", HeaderIdempotencyKey: successKey},
		})
		if okReplay.Status != http.StatusOK || okReplay.Header.Get(HeaderIdempotent) != "true" ||
			!bytes.Equal(okReplay.Body, okResp.Body) || f.parseCalls.Load() != 2 {
			t.Fatalf("parse success replay = %d headers=%v body=%s calls=%d",
				okReplay.Status, okReplay.Header, okReplay.Body, f.parseCalls.Load())
		}
		okEvent := requireAudit920(t, audits.snapshot(), "parse success", func(e AuditEvent) bool {
			return e.RequestID == "req-parse-ok-920"
		})
		if okEvent.Result != AuditResultSuccess || okEvent.Status != http.StatusOK {
			t.Fatalf("parse success audit = %+v", okEvent)
		}
	})

	t.Run("timeout audited once and not cached", func(t *testing.T) {
		f := newPluginWriteFixture920(t, pluginWriteSecret920)
		audits := &auditCollector920{}
		store := NewMemoryIdempotencyStore(time.Hour)
		_, base := startServer(t, f.config(audits, store, nil))
		endpoint := base + "/api/v1/plugins/auditops/timeout"
		const key = "timeout-key-920"

		timeout := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
			Headers: map[string]string{HeaderRequestID: "req-timeout-1-920", HeaderIdempotencyKey: key},
		})
		if timeout.Status != http.StatusGatewayTimeout ||
			decodeError(t, timeout.Body).Code != "timeout" || f.timeoutCalls.Load() != 1 {
			t.Fatalf("timeout = %d calls=%d body=%s", timeout.Status, f.timeoutCalls.Load(), timeout.Body)
		}
		if record, ok := store.Get(key); ok {
			t.Fatalf("timeout must not be cached: %+v", record)
		}
		timeoutEvents := func() []AuditEvent {
			var out []AuditEvent
			for _, event := range audits.snapshot() {
				if event.Action == "plugin.route.auditops" &&
					event.Target == "POST /api/v1/plugins/auditops/timeout" {
					out = append(out, event)
				}
			}
			return out
		}()
		if len(timeoutEvents) != 1 {
			t.Fatalf("timeout audit events = %d, want 1 (%+v)", len(timeoutEvents), timeoutEvents)
		}
		timeoutEvent := timeoutEvents[0]
		if timeoutEvent.RequestID != "req-timeout-1-920" ||
			timeoutEvent.Actor != "operator" || timeoutEvent.Role != RoleOperator ||
			timeoutEvent.Result != AuditResultTimeout || timeoutEvent.Status != http.StatusGatewayTimeout ||
			timeoutEvent.IdempotencyKey != key {
			t.Fatalf("timeout audit = %+v", timeoutEvent)
		}
		assertAuditNoSecret920(t, timeoutEvent, secrets...)

		f.timeoutBlock.Store(false)
		retry := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
			Headers: map[string]string{HeaderRequestID: "req-timeout-2-920", HeaderIdempotencyKey: key},
		})
		if retry.Status != http.StatusOK || string(retry.Body) != "fast" ||
			retry.Header.Get(HeaderIdempotent) != "" || f.timeoutCalls.Load() != 2 {
			t.Fatalf("timeout retry = %d headers=%v body=%s calls=%d",
				retry.Status, retry.Header, retry.Body, f.timeoutCalls.Load())
		}
		record, ok := store.Get(key)
		if !ok || record.Status != http.StatusOK || record.Headers["Content-Type"] != "text/plain; charset=utf-8" {
			t.Fatalf("timeout retry record = %+v found=%t", record, ok)
		}
		replay := do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint, Token: testOperatorToken,
			Headers: map[string]string{HeaderRequestID: "req-timeout-3-920", HeaderIdempotencyKey: key},
		})
		if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" ||
			string(replay.Body) != "fast" ||
			replay.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
			f.timeoutCalls.Load() != 2 {
			t.Fatalf("timeout replay = %d headers=%v body=%s calls=%d",
				replay.Status, replay.Header, replay.Body, f.timeoutCalls.Load())
		}
		allEvents := func() []AuditEvent {
			var out []AuditEvent
			for _, event := range audits.snapshot() {
				if event.Action == "plugin.route.auditops" &&
					event.Target == "POST /api/v1/plugins/auditops/timeout" {
					out = append(out, event)
				}
			}
			return out
		}()
		if len(allEvents) != 3 {
			t.Fatalf("timeout sequence audit events = %d, want 3 (%+v)", len(allEvents), allEvents)
		}
		wantResults := map[string]string{
			"req-timeout-1-920": AuditResultTimeout,
			"req-timeout-2-920": AuditResultSuccess,
			"req-timeout-3-920": AuditResultReplayed,
		}
		for _, event := range allEvents {
			if want := wantResults[event.RequestID]; event.Result != want {
				t.Fatalf("timeout sequence event %s result = %q, want %q (%+v)",
					event.RequestID, event.Result, want, event)
			}
			assertAuditNoSecret920(t, event, secrets...)
		}
	})

	t.Run("canceled request audited once and not cached", func(t *testing.T) {
		f := newPluginWriteFixture920(t, pluginWriteSecret920)
		audits := &auditCollector920{}
		store := NewMemoryIdempotencyStore(time.Hour)
		server, err := New(f.config(audits, store, nil))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		const key = "cancel-key-920"
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/cancel", nil)
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testOperatorToken)
		req.Header.Set(HeaderRequestID, "req-cancel-920")
		req.Header.Set(HeaderIdempotencyKey, key)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			server.http.Handler.ServeHTTP(rec, req)
			close(done)
		}()
		<-f.cancelEntered
		cancel()
		<-done
		<-f.cancelExited
		if rec.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled status = %d body=%s", rec.Code, rec.Body.String())
		}
		if errResp := decodeError(t, rec.Body.Bytes()); errResp.Code != "timeout" ||
			!strings.Contains(errResp.Error, "canceled") {
			t.Fatalf("canceled body = %+v", errResp)
		}
		if rec.Header().Get(HeaderRequestID) != "req-cancel-920" ||
			rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("canceled headers = %v", rec.Header())
		}
		if f.cancelCalls.Load() != 1 {
			t.Fatalf("canceled handler calls = %d, want 1", f.cancelCalls.Load())
		}
		if _, ok := store.Get(key); ok {
			t.Fatal("canceled request must not be cached")
		}
		cancelEvents := func() []AuditEvent {
			var out []AuditEvent
			for _, event := range audits.snapshot() {
				if event.RequestID == "req-cancel-920" {
					out = append(out, event)
				}
			}
			return out
		}()
		if len(cancelEvents) != 1 {
			t.Fatalf("canceled audit events = %d, want 1 (%+v)", len(cancelEvents), cancelEvents)
		}
		cancelEvent := cancelEvents[0]
		if cancelEvent.Action != "plugin.route.auditops" ||
			cancelEvent.Target != "POST /api/v1/plugins/auditops/cancel" ||
			cancelEvent.Actor != "operator" || cancelEvent.Role != RoleOperator ||
			cancelEvent.Result != AuditResultTimeout || cancelEvent.Status != http.StatusRequestTimeout ||
			cancelEvent.IdempotencyKey != key {
			t.Fatalf("canceled audit = %+v", cancelEvent)
		}
		assertAuditNoSecret920(t, cancelEvent, secrets...)

		f.cancelBlock.Store(false)
		retryReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/cancel", nil)
		retryReq.Header.Set("Authorization", "Bearer "+testOperatorToken)
		retryReq.Header.Set(HeaderRequestID, "req-cancel-retry-920")
		retryReq.Header.Set(HeaderIdempotencyKey, key)
		retryRec := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(retryRec, retryReq)
		if retryRec.Code != http.StatusOK || retryRec.Body.String() != "cancel-ok" ||
			retryRec.Header().Get(HeaderIdempotent) != "" || f.cancelCalls.Load() != 2 {
			t.Fatalf("cancel retry = %d headers=%v body=%s calls=%d",
				retryRec.Code, retryRec.Header(), retryRec.Body.String(), f.cancelCalls.Load())
		}
		replayReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/auditops/cancel", nil)
		replayReq.Header.Set("Authorization", "Bearer "+testOperatorToken)
		replayReq.Header.Set(HeaderRequestID, "req-cancel-replay-920")
		replayReq.Header.Set(HeaderIdempotencyKey, key)
		replayRec := httptest.NewRecorder()
		server.http.Handler.ServeHTTP(replayRec, replayReq)
		if replayRec.Code != http.StatusOK || replayRec.Header().Get(HeaderIdempotent) != "true" ||
			replayRec.Body.String() != "cancel-ok" || f.cancelCalls.Load() != 2 {
			t.Fatalf("cancel replay = %d headers=%v body=%s calls=%d",
				replayRec.Code, replayRec.Header(), replayRec.Body.String(), f.cancelCalls.Load())
		}
		replayEvent := requireAudit920(t, audits.snapshot(), "cancel retry replay", func(e AuditEvent) bool {
			return e.RequestID == "req-cancel-replay-920"
		})
		if replayEvent.Result != AuditResultReplayed || replayEvent.Status != http.StatusOK {
			t.Fatalf("cancel replay audit = %+v", replayEvent)
		}
		assertAuditNoSecret920(t, replayEvent, secrets...)
	})

	t.Run("plugin disabled mid-request audited and old secrets redacted", func(t *testing.T) {
		f := newPluginWriteFixture920(t, pluginWriteSecret920)
		audits := &auditCollector920{}
		store := NewMemoryIdempotencyStore(time.Hour)
		_, base := startServer(t, f.config(audits, store, nil))
		req, err := http.NewRequest(http.MethodPost, base+"/api/v1/plugins/auditops/block", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+testOperatorToken)
		req.Header.Set(HeaderRequestID, "req-disable-920")
		// 故意使用旧插件秘密作为幂等键，验证禁用后审计仍按路由快照脱敏。
		req.Header.Set(HeaderIdempotencyKey, pluginWriteSecret920)
		resultCh := make(chan asyncResult920, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				resultCh <- asyncResult920{err: err}
				return
			}
			defer resp.Body.Close()
			raw, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				resultCh <- asyncResult920{err: readErr}
				return
			}
			resultCh <- asyncResult920{status: resp.StatusCode, body: raw, header: resp.Header}
		}()
		<-f.blockEntered
		if err := f.host.DisablePlugin(context.Background(), "auditops"); err != nil {
			t.Fatalf("DisablePlugin: %v", err)
		}
		// 证明当前注册表快照已不再包含旧秘密，脱敏必须依赖请求级快照。
		if strings.Contains(strings.Join(f.ext.Secrets(), "|"), pluginWriteSecret920) {
			t.Fatalf("disabled plugin secret still registered: %v", f.ext.Secrets())
		}
		close(f.blockRelease)
		result := <-resultCh
		if result.err != nil {
			t.Fatalf("block request error: %v", result.err)
		}
		if result.status != http.StatusInternalServerError || f.blockCalls.Load() != 1 {
			t.Fatalf("disabled mid-request status=%d calls=%d body=%s",
				result.status, f.blockCalls.Load(), result.body)
		}
		assertNoSecretForms(t, "disabled mid-request response", result.body, secrets...)
		if !bytes.Contains(result.body, []byte(pluginRedacted)) {
			t.Fatalf("disabled mid-request response not redacted: %s", result.body)
		}
		disableEvent := requireAudit920(t, audits.snapshot(), "disabled mid-request", func(e AuditEvent) bool {
			return e.RequestID == "req-disable-920"
		})
		if disableEvent.Action != "plugin.route.auditops" ||
			disableEvent.Target != "POST /api/v1/plugins/auditops/block" ||
			disableEvent.Actor != "operator" || disableEvent.Role != RoleOperator ||
			disableEvent.Result != AuditResultFailure || disableEvent.Status != http.StatusInternalServerError {
			t.Fatalf("disabled mid-request audit = %+v", disableEvent)
		}
		assertAuditNoSecret920(t, disableEvent, secrets...)
		if disableEvent.IdempotencyKey == pluginWriteSecret920 ||
			disableEvent.IdempotencyKey != redactedValue {
			t.Fatalf("disabled mid-request idempotency key not redacted by route snapshot: %+v", disableEvent)
		}
		afterDisable := do(t, requestSpec{
			Method: http.MethodGet, URL: base + "/api/v1/plugins/auditops/read",
			Token: testViewerToken,
		})
		if afterDisable.Status != http.StatusNotFound {
			t.Fatalf("route after disable = %d, want 404", afterDisable.Status)
		}
	})
}
