package control

// #919 回归测试：控制面写 API 的幂等记录脱敏、JSON 转义秘密脱敏、重放响应头、
// 传输分帧无关指纹与 placement rebalance dry_run body 解析。

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/doctor"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
)

// secretJSONForms 返回 secret 原文与 JSON 字符串转义形式，供泄漏断言使用。
func secretJSONForms(secret string) []string {
	forms := []string{secret}
	raw, err := jsonx.Marshal(secret)
	if err != nil {
		return forms
	}
	quoted := string(raw)
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return forms
	}
	escaped := quoted[1 : len(quoted)-1]
	if escaped != secret {
		forms = append(forms, escaped)
	}
	legacy := strings.NewReplacer(
		"<", `\u003c`,
		">", `\u003e`,
		"&", `\u0026`,
		"\u2028", `\u2028`,
		"\u2029", `\u2029`,
	).Replace(escaped)
	if legacy != secret && legacy != escaped {
		forms = append(forms, legacy)
	}
	return forms
}

func assertNoSecretForms(t *testing.T, label string, raw []byte, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		for _, form := range secretJSONForms(secret) {
			if bytes.Contains(raw, []byte(form)) {
				t.Fatalf("%s leaked secret form %q: %s", label, form, raw)
			}
		}
	}
}

// legacyRequestFingerprint 按旧版本未加域前缀、包含 ContentLength 的预映像计算指纹，
// 用于构造升级前持久化记录夹具（#919）。
func legacyRequestFingerprint(t *testing.T, r *http.Request, body []byte, contentLength int64) string {
	t.Helper()
	return hashString(r.Method + "\x00" + r.URL.EscapedPath() + "\x00" +
		r.URL.Query().Encode() + "\x00" + r.Header.Get(HeaderIfMatch) + "\x00" +
		strconv.FormatInt(contentLength, 10) + "\x00" + string(body))
}

// TestIdempotencyRecordPersistsRedactedResponseAndReplaysAfterRestart919 覆盖：
// 幂等文件记录只保存脱敏后的响应体/响应头；密钥含引号/反斜杠/换行时文件和记录
// 都不含原文或 JSON 转义形式；FileIdempotencyStore 重启后重放恢复 ETag 且不重复执行。
func TestIdempotencyRecordPersistsRedactedResponseAndReplaysAfterRestart919(t *testing.T) {
	const (
		adminSecret = "SECRET-ADMIN-TOKEN-123"
		weirdSecret = "SEC\"RET\\TOKEN\n-919"
	)
	secrets := []string{adminSecret, weirdSecret}
	storePath := filepath.Join(t.TempDir(), "idempotency.json")
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	var pluginCalls, configCalls atomic.Int32
	const revision = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	makeConfig := func(store IdempotencyStore) Config {
		cfg := writeTestConfig()
		cfg.Idempotency = store
		cfg.Secrets = append([]string(nil), secrets...)
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			pluginCalls.Add(1)
			return PluginState{}, Conflictf("plugin failed token=%s weird=%s", adminSecret, weirdSecret)
		}
		cfg.ConfigWrite = func(context.Context, []byte) (ConfigWriteResult, error) {
			configCalls.Add(1)
			result := configWriteSuccessResult()
			result.Revision = revision
			result.RestartDiagnostics = []string{"diag " + adminSecret, "diag " + weirdSecret}
			result.Status.Error = "status " + weirdSecret
			result.Changes = append(result.Changes, ConfigChange{
				Path: "admin.secret", Previous: adminSecret, Current: weirdSecret,
			})
			return result, nil
		}
		return cfg
	}

	server, base := startServer(t, makeConfig(store))
	pluginURL := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"
	pluginFirst := do(t, requestSpec{
		Method: http.MethodPost, URL: pluginURL,
		Headers: map[string]string{HeaderIdempotencyKey: "secret-plugin-919"},
	})
	if pluginFirst.Status != http.StatusConflict {
		t.Fatalf("plugin first = %d %s", pluginFirst.Status, pluginFirst.Body)
	}
	assertNoSecretForms(t, "plugin response", pluginFirst.Body, secrets...)
	if !bytes.Contains(pluginFirst.Body, []byte(redactedValue)) {
		t.Fatalf("plugin response missing redaction marker: %s", pluginFirst.Body)
	}

	configURL := base + "/api/v1/config"
	configFirst := do(t, requestSpec{
		Method:  http.MethodPut,
		URL:     configURL,
		Headers: map[string]string{HeaderIdempotencyKey: "secret-config-919", "Content-Type": "application/yaml"},
		Body:    "version: 1\n",
	})
	if configFirst.Status != http.StatusOK {
		t.Fatalf("config first = %d %s", configFirst.Status, configFirst.Body)
	}
	etag := configFirst.Header.Get("ETag")
	if etag != `"`+revision+`"` {
		t.Fatalf("config first ETag = %q, want quoted revision", etag)
	}
	assertNoSecretForms(t, "config response", configFirst.Body, secrets...)
	if !bytes.Contains(configFirst.Body, []byte(redactedValue)) {
		t.Fatalf("config response missing redaction marker: %s", configFirst.Body)
	}

	// 持久化文件与两条记录均不得含原文或 JSON 转义形式。
	assertNoSecretForms(t, "idempotency file", mustReadFile(t, storePath), secrets...)
	for _, key := range []string{"secret-plugin-919", "secret-config-919"} {
		record, ok := store.Get(key)
		if !ok {
			t.Fatalf("record %s missing", key)
		}
		assertNoSecretForms(t, "record body "+key, []byte(record.Body), secrets...)
		if record.BodyHash != hashString(record.Body) {
			t.Fatalf("record %s body hash mismatch", key)
		}
	}
	configRecord, ok := store.Get("secret-config-919")
	if !ok {
		t.Fatal("config record missing")
	}
	if configRecord.Headers["ETag"] != etag {
		t.Fatalf("persisted headers = %v, want ETag %q", configRecord.Headers, etag)
	}

	// 重启：重新打开文件存储并重放；回调不得重复执行。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	store2, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	_, base2 := startServer(t, makeConfig(store2))
	configReplay := do(t, requestSpec{
		Method: http.MethodPut,
		URL:    base2 + "/api/v1/config",
		Headers: map[string]string{
			HeaderIdempotencyKey: "secret-config-919",
			HeaderRequestID:      "after-restart-919",
			"Content-Type":       "application/yaml",
		},
		Body: "version: 1\n",
	})
	if configReplay.Status != http.StatusOK || configReplay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("config replay = %d headers=%v %s", configReplay.Status, configReplay.Header, configReplay.Body)
	}
	if configReplay.Header.Get("ETag") != etag {
		t.Fatalf("config replay ETag = %q, want %q", configReplay.Header.Get("ETag"), etag)
	}
	if configReplay.Header.Get(HeaderRequestID) != "after-restart-919" {
		t.Fatalf("config replay request id = %q", configReplay.Header.Get(HeaderRequestID))
	}
	if string(configReplay.Body) != string(configFirst.Body) {
		t.Fatalf("config replay body mismatch:\n%s\nvs\n%s", configReplay.Body, configFirst.Body)
	}
	pluginReplay := do(t, requestSpec{
		Method: http.MethodPost, URL: base2 + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
		Headers: map[string]string{HeaderIdempotencyKey: "secret-plugin-919"},
	})
	if pluginReplay.Status != http.StatusConflict || pluginReplay.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("plugin replay = %d headers=%v %s", pluginReplay.Status, pluginReplay.Header, pluginReplay.Body)
	}
	if string(pluginReplay.Body) != string(pluginFirst.Body) {
		t.Fatalf("plugin replay body mismatch:\n%s\nvs\n%s", pluginReplay.Body, pluginFirst.Body)
	}
	assertNoSecretForms(t, "post-restart responses", append(append([]byte(nil), configReplay.Body...), pluginReplay.Body...), secrets...)
	assertNoSecretForms(t, "post-restart idempotency file", mustReadFile(t, storePath), secrets...)
	if pluginCalls.Load() != 1 || configCalls.Load() != 1 {
		t.Fatalf("callback calls after restart = plugin:%d config:%d, want 1/1", pluginCalls.Load(), configCalls.Load())
	}
}

// TestIdempotencyLegacyRecordReplayScrubsSecret919 验证旧记录（未脱敏正文、无 headers
// 字段）仍可读取，重放时仍会清洗在线响应而不泄漏原文或转义形式。
func TestIdempotencyLegacyRecordReplayScrubsSecret919(t *testing.T) {
	const secret = "LEGACY\"SECRET\\919"
	storePath := filepath.Join(t.TempDir(), "idempotency.json")
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// 旧版本指纹包含 ContentLength；兼容旧记录时也应能匹配重放。
	reqForFP := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/ping/reload?account=default/onebot/10001", nil)
	legacyFingerprint := hashString("POST\x00/api/v1/plugins/ping/reload\x00" +
		reqForFP.URL.Query().Encode() + "\x00\x00" +
		strconv.FormatInt(reqForFP.ContentLength, 10) + "\x00")
	escaped := secretJSONForms(secret)[1]
	legacyBody := `{"error":"legacy ` + escaped + `","code":"conflict"}`
	if err := store.Put(IdempotencyRecord{
		Key: "legacy-919", RequestHash: legacyFingerprint, Status: http.StatusConflict,
		Body: legacyBody, BodyHash: hashString(legacyBody), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("Put legacy: %v", err)
	}
	var calls atomic.Int32
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Secrets = []string{secret}
	cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		calls.Add(1)
		return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
	}
	_, base := startServer(t, cfg)
	got := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
		Headers: map[string]string{HeaderIdempotencyKey: "legacy-919"},
	})
	if got.Status != http.StatusConflict || got.Header.Get(HeaderIdempotent) != "true" {
		t.Fatalf("legacy replay = %d headers=%v %s", got.Status, got.Header, got.Body)
	}
	assertNoSecretForms(t, "legacy replay response", got.Body, secret)
	if !bytes.Contains(got.Body, []byte(redactedValue)) {
		t.Fatalf("legacy replay missing redaction: %s", got.Body)
	}
	if calls.Load() != 0 {
		t.Fatalf("legacy replay invoked callback %d times", calls.Load())
	}
}

// TestIdempotencyFingerprintDomainSeparationAndLegacyFixtures919 覆盖审查 #946：
// 当前指纹必须有版本域前缀，避免 current(len(B)+"\x00"+B)==legacy(B) 的不同请求体
// 碰撞重放；旧版非空 Content-Length 与 chunked(-1) 记录仍须匹配重放。
func TestIdempotencyFingerprintDomainSeparationAndLegacyFixtures919(t *testing.T) {
	const target = "/api/v1/plugins/ping/reload?account=default/onebot/10001"
	const bodyB = `{"action":"reload","n":1}`
	bodyC := strconv.Itoa(len(bodyB)) + "\x00" + bodyB

	reqB := httptest.NewRequest(http.MethodPost, target, strings.NewReader(bodyB))
	reqC := httptest.NewRequest(http.MethodPost, target, strings.NewReader(bodyC))
	fpB, err := requestFingerprintsFor(reqB)
	if err != nil {
		t.Fatalf("fingerprints B: %v", err)
	}
	fpC, err := requestFingerprintsFor(reqC)
	if err != nil {
		t.Fatalf("fingerprints C: %v", err)
	}
	legacyB := legacyRequestFingerprint(t, reqB, []byte(bodyB), int64(len(bodyB)))
	legacyChunkedB := legacyRequestFingerprint(t, reqB, []byte(bodyB), -1)
	if fpB.current == legacyB || fpC.current == legacyB {
		t.Fatal("current fingerprint must be domain-separated from legacy ContentLength preimage")
	}
	if fpB.matches(fpC.current) {
		t.Fatal("request body B must not match new-format record for crafted body len(B)+NUL+B")
	}
	if fpC.matches(fpB.current) {
		t.Fatal("crafted body len(B)+NUL+B must not match new-format record for body B")
	}
	if !fpB.matches(legacyB) {
		t.Fatal("legacy ContentLength fingerprint for body B must still match body B")
	}
	if !fpB.matches(legacyChunkedB) {
		t.Fatal("legacy chunked(-1) fingerprint for body B must still match body B")
	}
	if fpC.matches(legacyB) {
		t.Fatal("crafted length-prefixed body must not match legacy record for body B")
	}
	prefixedReq := httptest.NewRequest(http.MethodPost, target, strings.NewReader(fingerprintDomainV2+bodyB))
	fpPrefixed, err := requestFingerprintsFor(prefixedReq)
	if err != nil {
		t.Fatalf("fingerprints prefixed: %v", err)
	}
	if fpPrefixed.matches(legacyB) || fpB.matches(fpPrefixed.current) {
		t.Fatal("crafted domain-prefixed body must not match legacy/new records")
	}

	// HTTP 集成：先存入新格式的 crafted body C 记录，同 key 换 body B 必须 409。
	t.Run("new record does not replay for colliding body", func(t *testing.T) {
		var calls atomic.Int32
		cfg := writeTestConfig()
		cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
			calls.Add(1)
			return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
		}
		_, base := startServer(t, cfg)
		endpoint := base + target
		headers := map[string]string{HeaderIdempotencyKey: "collision-key-919"}
		first := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Body: bodyC, Headers: headers})
		if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
			t.Fatalf("crafted body first = %d headers=%v %s", first.Status, first.Header, first.Body)
		}
		conflict := do(t, requestSpec{Method: http.MethodPost, URL: endpoint, Body: bodyB, Headers: headers})
		if conflict.Status != http.StatusConflict || conflict.Header.Get(HeaderIdempotent) != "" ||
			decodeError(t, conflict.Body).Code != "idempotency_conflict" {
			t.Fatalf("colliding body = %d headers=%v %s, want 409 conflict", conflict.Status, conflict.Header, conflict.Body)
		}
		if calls.Load() != 1 {
			t.Fatalf("callback calls = %d, want 1", calls.Load())
		}
	})

	// 旧记录夹具：非空 Content-Length 与 chunked(-1) 以及跨分帧重试均仍可重放。
	const storedBody = `{"ok":true}`
	for _, tc := range []struct {
		name           string
		recordCL       int64
		requestChunked bool
	}{
		{"legacy non-empty content-length record", int64(len(bodyB)), false},
		{"legacy chunked -1 record", -1, true},
		{"legacy content-length record with chunked retry", int64(len(bodyB)), true},
		{"legacy chunked record with content-length retry", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
			store := newMemoryIdempotencyStore(time.Hour, func() time.Time { return now })
			reqTemplate := httptest.NewRequest(http.MethodPost, target, strings.NewReader(bodyB))
			legacyFP := legacyRequestFingerprint(t, reqTemplate, []byte(bodyB), tc.recordCL)
			const key = "legacy-fixture-919"
			if err := store.Put(IdempotencyRecord{
				Key: key, RequestHash: legacyFP, Status: http.StatusOK,
				Body: storedBody, BodyHash: hashString(storedBody), CreatedAt: now,
			}); err != nil {
				t.Fatalf("Put legacy fixture: %v", err)
			}
			var calls atomic.Int32
			cfg := writeTestConfig()
			cfg.Idempotency = store
			cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
				calls.Add(1)
				return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
			}
			_, base := startServer(t, cfg)
			got := doFramedRequestWithKey(t, http.MethodPost, base+target, bodyB, key, tc.requestChunked)
			if got.err != nil {
				t.Fatalf("legacy fixture request: %v", got.err)
			}
			if got.status != http.StatusOK || got.header.Get(HeaderIdempotent) != "true" ||
				string(got.body) != storedBody {
				t.Fatalf("legacy fixture replay = %d headers=%v body=%s", got.status, got.header, got.body)
			}
			if calls.Load() != 0 {
				t.Fatalf("legacy fixture invoked callback %d times", calls.Load())
			}
		})
	}
}

// TestIdempotencyReplayHeadersAreScrubbed919 覆盖 ETag/Location/Retry-After 含
// 原文和 JSON 转义形式秘密时，在线响应、持久化记录/文件、重启重放与旧记录重放
// 响应头均必须脱敏（移除任一环节的头脱敏都会失败）。
func TestIdempotencyReplayHeadersAreScrubbed919(t *testing.T) {
	const (
		etagSecret     = "ETAG\"SECRET\\919"
		locationSecret = "LOC\"SECRET\\919"
		retrySecret    = "RETRY\"SECRET\\919"
	)
	secrets := []string{etagSecret, locationSecret, retrySecret}
	headerValues := map[string]string{
		"ETag":        `"` + etagSecret + `|` + secretJSONForms(etagSecret)[1] + `"`,
		"Location":    "/next?token=" + locationSecret + "&json=" + secretJSONForms(locationSecret)[1],
		"Retry-After": "5;secret=" + retrySecret + ";json=" + secretJSONForms(retrySecret)[1],
	}
	storePath := filepath.Join(t.TempDir(), "idempotency.json")
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	var calls atomic.Int32
	makeConfig := func(store IdempotencyStore) Config {
		cfg := writeTestConfig()
		cfg.Idempotency = store
		cfg.Secrets = append([]string(nil), secrets...)
		return cfg
	}
	actor := Actor{Name: "owner", Role: RoleOwner, Source: "token"}
	const key = "header-secret-key-919"
	newRequest := func(key string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tests/headers", strings.NewReader("payload"))
		req = req.WithContext(WithActor(req.Context(), actor))
		req.Header.Set(HeaderIdempotencyKey, key)
		return req
	}
	makeMutation := func(w http.ResponseWriter) mutation {
		return mutation{
			Action: "test.headers", Target: "headers", Required: RoleOperator,
			Run: func(context.Context, *http.Request, Actor, string) (int, any, error) {
				calls.Add(1)
				for name, value := range headerValues {
					w.Header().Set(name, value)
				}
				return http.StatusOK, map[string]string{"ok": "true"}, nil
			},
		}
	}
	checkHeaders := func(t *testing.T, label string, header http.Header) {
		t.Helper()
		for _, name := range []string{"ETag", "Location", "Retry-After"} {
			values := header.Values(name)
			if len(values) == 0 {
				t.Fatalf("%s missing header %s: %v", label, name, header)
			}
			joined := strings.Join(values, ", ")
			assertNoSecretForms(t, label+" "+name, []byte(joined), secrets...)
			if !strings.Contains(joined, redactedValue) {
				t.Fatalf("%s header %s missing redaction marker: %q", label, name, joined)
			}
		}
	}

	server, err := New(makeConfig(store))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	firstRec := httptest.NewRecorder()
	server.handleMutation(firstRec, newRequest(key), makeMutation(firstRec))
	if firstRec.Code != http.StatusOK || firstRec.Header().Get(HeaderIdempotent) != "" {
		t.Fatalf("first = %d headers=%v %s", firstRec.Code, firstRec.Header(), firstRec.Body.String())
	}
	checkHeaders(t, "online headers", firstRec.Header())

	record, ok := store.Get(key)
	if !ok {
		t.Fatal("header record missing")
	}
	for _, name := range []string{"ETag", "Location", "Retry-After"} {
		if _, ok := record.Headers[name]; !ok {
			t.Fatalf("persisted headers missing %s: %v", name, record.Headers)
		}
	}
	for name, value := range record.Headers {
		assertNoSecretForms(t, "persisted header "+name, []byte(value), secrets...)
		if !strings.Contains(value, redactedValue) {
			t.Fatalf("persisted header %s missing redaction marker: %q", name, value)
		}
	}
	assertNoSecretForms(t, "idempotency file headers", mustReadFile(t, storePath), secrets...)

	// 重启后从文件记录恢复响应头，仍须无秘密且与首次响应一致。
	store2, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	server2, err := New(makeConfig(store2))
	if err != nil {
		t.Fatalf("New restarted: %v", err)
	}
	replayRec := httptest.NewRecorder()
	server2.handleMutation(replayRec, newRequest(key), makeMutation(replayRec))
	if replayRec.Code != http.StatusOK || replayRec.Header().Get(HeaderIdempotent) != "true" {
		t.Fatalf("replay = %d headers=%v %s", replayRec.Code, replayRec.Header(), replayRec.Body.String())
	}
	checkHeaders(t, "replayed headers", replayRec.Header())
	for _, name := range []string{"ETag", "Location", "Retry-After"} {
		if replayRec.Header().Get(name) != firstRec.Header().Get(name) {
			t.Fatalf("replayed header %s = %q, want %q", name, replayRec.Header().Get(name), firstRec.Header().Get(name))
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("callback calls = %d, want 1", calls.Load())
	}

	// 旧记录（持久化时未脱敏 headers）重放时也必须清洗响应头。
	t.Run("legacy unredacted headers scrubbed on replay", func(t *testing.T) {
		now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
		legacyStore := newMemoryIdempotencyStore(time.Hour, func() time.Time { return now })
		const legacyKey = "legacy-header-key-919"
		reqForFP := newRequest(legacyKey)
		fingerprint, err := requestFingerprint(reqForFP)
		if err != nil {
			t.Fatalf("requestFingerprint: %v", err)
		}
		rawHeaders := map[string]string{}
		maps.Copy(rawHeaders, headerValues)
		if err := legacyStore.Put(IdempotencyRecord{
			Key: legacyKey, RequestHash: fingerprint, Status: http.StatusOK,
			Body: `{"ok":"true"}`, BodyHash: hashString(`{"ok":"true"}`),
			Headers: rawHeaders, CreatedAt: now,
		}); err != nil {
			t.Fatalf("Put legacy header record: %v", err)
		}
		legacyServer, err := New(makeConfig(legacyStore))
		if err != nil {
			t.Fatalf("New legacy: %v", err)
		}
		legacyRec := httptest.NewRecorder()
		legacyServer.handleMutation(legacyRec, newRequest(legacyKey), makeMutation(legacyRec))
		if legacyRec.Code != http.StatusOK || legacyRec.Header().Get(HeaderIdempotent) != "true" {
			t.Fatalf("legacy header replay = %d headers=%v %s", legacyRec.Code, legacyRec.Header(), legacyRec.Body.String())
		}
		checkHeaders(t, "legacy replayed headers", legacyRec.Header())
		if calls.Load() != 1 {
			t.Fatalf("legacy header replay invoked callback: calls=%d", calls.Load())
		}
	})
}

// TestControlResponsesRedactJSONEscapedSecrets919 覆盖引号/反斜杠/换行/Unicode
// 秘密在 JSON 响应中的脱敏：doctor（仅中间件路径）与带幂等键的写错误响应都不泄漏。
func TestControlResponsesRedactJSONEscapedSecrets919(t *testing.T) {
	secrets := []string{
		"SECRET-PLAIN-919",
		"SEC\"RET-QUOTE-919",
		"SEC\\RET-BACKSLASH-919",
		"SEC\nRET-NEWLINE-919",
		"SEC\"R\\E\nT-COMBINED-919",
		"sécrét-秘密-919",
	}
	cfg := writeTestConfig()
	cfg.Secrets = append([]string(nil), secrets...)
	cfg.Doctor = func(context.Context) doctor.Report {
		return doctor.Report{
			Node: "node-a",
			Checks: []doctor.Check{{
				Name:    "secret-check",
				Status:  doctor.StatusFail,
				Message: "values: " + strings.Join(secrets, " | "),
				Details: map[string]any{"combined": strings.Join(secrets, "\x00")},
			}},
			Summary: doctor.Summary{Fail: 1},
		}
	}
	cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		return PluginState{}, Conflictf("plugin failure: %s", strings.Join(secrets, " | "))
	}
	_, base := startServer(t, cfg)

	doctorResp := do(t, requestSpec{Method: http.MethodGet, URL: base + "/api/v1/doctor"})
	if doctorResp.Status != http.StatusServiceUnavailable {
		t.Fatalf("doctor status = %d %s", doctorResp.Status, doctorResp.Body)
	}
	assertNoSecretForms(t, "doctor response", doctorResp.Body, secrets...)
	if !bytes.Contains(doctorResp.Body, []byte(redactedValue)) {
		t.Fatalf("doctor response missing redaction marker: %s", doctorResp.Body)
	}

	pluginResp := do(t, requestSpec{
		Method: http.MethodPost, URL: base + "/api/v1/plugins/ping/reload?account=default/onebot/10001",
		Headers: map[string]string{HeaderIdempotencyKey: "escaped-key-919"},
	})
	if pluginResp.Status != http.StatusConflict {
		t.Fatalf("plugin response = %d %s", pluginResp.Status, pluginResp.Body)
	}
	assertNoSecretForms(t, "plugin response", pluginResp.Body, secrets...)
	if !bytes.Contains(pluginResp.Body, []byte(redactedValue)) {
		t.Fatalf("plugin response missing redaction marker: %s", pluginResp.Body)
	}
}

// TestConfigWriteIdempotentReplayPreservesETag919 覆盖在线响应与重启后重放的
// ETag 保留，以及无 revision 时的空 ETag 边界（不伪造响应头）。
func TestConfigWriteIdempotentReplayPreservesETag919(t *testing.T) {
	const revision = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	storePath := filepath.Join(t.TempDir(), "idempotency.json")
	var calls atomic.Int32
	makeConfig := func(store IdempotencyStore) Config {
		cfg := writeTestConfig()
		cfg.Idempotency = store
		cfg.ConfigWrite = func(_ context.Context, raw []byte) (ConfigWriteResult, error) {
			calls.Add(1)
			result := configWriteSuccessResult()
			if strings.Contains(string(raw), "revision") {
				result.Revision = revision
			}
			return result, nil
		}
		return cfg
	}
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenFileIdempotencyStore: %v", err)
	}
	server, base := startServer(t, makeConfig(store))
	endpoint := base + "/api/v1/config"
	body := "version: 1 # revision\n"

	first := do(t, requestSpec{
		Method: http.MethodPut, URL: endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "etag-key-919"},
		Body:    body,
	})
	if first.Status != http.StatusOK || first.Header.Get("ETag") != `"`+revision+`"` {
		t.Fatalf("first ETag response = %d headers=%v %s", first.Status, first.Header, first.Body)
	}
	replay := do(t, requestSpec{
		Method: http.MethodPut, URL: endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "etag-key-919"},
		Body:    body,
	})
	if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" ||
		replay.Header.Get("ETag") != first.Header.Get("ETag") ||
		string(replay.Body) != string(first.Body) {
		t.Fatalf("replay ETag mismatch: status=%d headers=%v body=%s", replay.Status, replay.Header, replay.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("callback calls after replay = %d, want 1", calls.Load())
	}

	// 空 ETag 边界：无 revision 的成功响应重放也不应带 ETag 头。
	noETagFirst := do(t, requestSpec{
		Method: http.MethodPut, URL: endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "no-etag-key-919"},
		Body:    "version: 1\n",
	})
	if noETagFirst.Status != http.StatusOK || noETagFirst.Header.Get("ETag") != "" {
		t.Fatalf("no-etag first = %d headers=%v", noETagFirst.Status, noETagFirst.Header)
	}
	noETagReplay := do(t, requestSpec{
		Method: http.MethodPut, URL: endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "no-etag-key-919"},
		Body:    "version: 1\n",
	})
	if noETagReplay.Status != http.StatusOK || noETagReplay.Header.Get(HeaderIdempotent) != "true" ||
		noETagReplay.Header.Get("ETag") != "" || string(noETagReplay.Body) != string(noETagFirst.Body) {
		t.Fatalf("no-etag replay = %d headers=%v %s", noETagReplay.Status, noETagReplay.Header, noETagReplay.Body)
	}
	if calls.Load() != 2 {
		t.Fatalf("callback calls after no-etag replay = %d, want 2", calls.Load())
	}

	// 重启后从文件记录恢复 ETag。
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	store2, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	_, base2 := startServer(t, makeConfig(store2))
	afterRestart := do(t, requestSpec{
		Method: http.MethodPut, URL: base2 + "/api/v1/config",
		Headers: map[string]string{HeaderIdempotencyKey: "etag-key-919"},
		Body:    body,
	})
	if afterRestart.Status != http.StatusOK || afterRestart.Header.Get(HeaderIdempotent) != "true" ||
		afterRestart.Header.Get("ETag") != `"`+revision+`"` ||
		string(afterRestart.Body) != string(first.Body) {
		t.Fatalf("after restart ETag response = %d headers=%v body=%s", afterRestart.Status, afterRestart.Header, afterRestart.Body)
	}
	if calls.Load() != 2 {
		t.Fatalf("callback calls after restart = %d, want 2", calls.Load())
	}
}

// TestRequestFingerprintIgnoresContentLengthAndChunkedReplay919 覆盖指纹排除
// ContentLength，以及真实 HTTP content-length 与 chunked 请求互换时重放而非 409。
func TestRequestFingerprintIgnoresContentLengthAndChunkedReplay919(t *testing.T) {
	const body = `{"dry_run":false}`
	const path = "/api/v1/plugins/ping/reload?account=default/onebot/10001"
	sized := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	chunked := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	chunked.ContentLength = -1
	chunked.TransferEncoding = []string{"chunked"}
	fpSized, err := requestFingerprint(sized)
	if err != nil {
		t.Fatalf("sized fingerprint: %v", err)
	}
	fpChunked, err := requestFingerprint(chunked)
	if err != nil {
		t.Fatalf("chunked fingerprint: %v", err)
	}
	if fpSized != fpChunked {
		t.Fatalf("fingerprint differs by framing: sized=%s chunked=%s", fpSized, fpChunked)
	}
	other := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"dry_run":true}`))
	fpOther, err := requestFingerprint(other)
	if err != nil {
		t.Fatalf("other fingerprint: %v", err)
	}
	if fpOther == fpSized {
		t.Fatal("different body must still change fingerprint")
	}

	for _, tc := range []struct {
		name         string
		firstChunked bool
	}{
		{"content-length then chunked", false},
		{"chunked then content-length", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			_, base := setupWriteServer(t, func(cfg *Config) {
				cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
					calls.Add(1)
					return PluginState{Name: "ping", Enabled: true, Loaded: true}, nil
				}
			})
			url := base + path
			first := doFramedRequest(t, http.MethodPost, url, body, tc.firstChunked)
			if first.err != nil {
				t.Fatalf("first request: %v", first.err)
			}
			if first.status != http.StatusOK || first.header.Get(HeaderIdempotent) != "" {
				t.Fatalf("first = %d headers=%v body=%s", first.status, first.header, first.body)
			}
			second := doFramedRequest(t, http.MethodPost, url, body, !tc.firstChunked)
			if second.err != nil {
				t.Fatalf("second request: %v", second.err)
			}
			if second.status != http.StatusOK || second.header.Get(HeaderIdempotent) != "true" {
				t.Fatalf("retry = %d headers=%v body=%s, want replay", second.status, second.header, second.body)
			}
			if !bytes.Equal(second.body, first.body) {
				t.Fatalf("retry body mismatch: %s vs %s", second.body, first.body)
			}
			if calls.Load() != 1 {
				t.Fatalf("callback calls = %d, want 1", calls.Load())
			}
		})
	}
}

type framedHTTPResult struct {
	status int
	body   []byte
	header http.Header
	err    error
}

func doFramedRequest(t *testing.T, method, url, body string, chunked bool) framedHTTPResult {
	t.Helper()
	return doFramedRequestWithKey(t, method, url, body, "chunk-key-919", chunked)
}

func doFramedRequestWithKey(t *testing.T, method, url, body, key string, chunked bool) framedHTTPResult {
	t.Helper()
	req, err := http.NewRequest(method, url, io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if chunked {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	} else {
		req.ContentLength = int64(len(body))
		req.TransferEncoding = nil
	}
	req.Header.Set(HeaderIdempotencyKey, key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return framedHTTPResult{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return framedHTTPResult{err: err}
	}
	return framedHTTPResult{status: resp.StatusCode, body: raw, header: resp.Header}
}

// TestPlacementRebalanceDryRunBodyPrecedenceAndValidation919 覆盖 body dry_run、
// query/body 冲突拒绝、未知字段/类型/畸形 JSON 严格拒绝、超限 413 与幂等重放。
func TestPlacementRebalanceDryRunBodyPrecedenceAndValidation919(t *testing.T) {
	const operatorToken = "operator-rebalance-919"
	var (
		mu    sync.Mutex
		calls []bool
	)
	cfg := writeTestConfig()
	cfg.Tokens = []TokenRule{{Name: "operator", Token: operatorToken, Role: RoleOperator}}
	cfg.PlacementRebalance = func(_ context.Context, dryRun bool) (runtime.PlacementRebalanceResult, error) {
		mu.Lock()
		calls = append(calls, dryRun)
		mu.Unlock()
		return runtime.PlacementRebalanceResult{
			SchemaVersion: 1, DryRun: dryRun, Evaluated: 1,
			Actions: []runtime.PlacementAction{},
		}, nil
	}
	_, base := startServer(t, cfg)
	endpoint := base + "/api/v1/placement/rebalance"
	snapshot := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return append([]bool(nil), calls...)
	}
	post := func(t *testing.T, query, body string, headers map[string]string) httpResult {
		t.Helper()
		return do(t, requestSpec{
			Method: http.MethodPost, URL: endpoint + query, Token: operatorToken,
			Body: body, Headers: headers,
		})
	}

	for _, tc := range []struct {
		name    string
		query   string
		body    string
		wantDry bool
	}{
		{"default dry-run", "", "", true},
		{"query false", "?dry_run=false", "", false},
		{"body false", "", `{"dry_run":false}`, false},
		{"body true", "", `{"dry_run":true}`, true},
		{"query and body agree true", "?dry_run=true", `{"dry_run":true}`, true},
		{"query and body agree false", "?dry_run=false", `{"dry_run":false}`, false},
		{"empty object defaults", "", `{}`, true},
		{"empty query value", "?dry_run", "", true},
		{"query zero", "?dry_run=0", "", false},
		{"query yes", "?dry_run=yes", "", true},
		{"query no", "?dry_run=no", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(snapshot())
			got := post(t, tc.query, tc.body, nil)
			if got.Status != http.StatusOK {
				t.Fatalf("status = %d %s", got.Status, got.Body)
			}
			var resp PlacementRebalanceResponse
			if err := jsonx.Unmarshal(got.Body, &resp); err != nil {
				t.Fatalf("decode response: %v (%s)", err, got.Body)
			}
			if resp.DryRun != tc.wantDry || resp.Result.DryRun != tc.wantDry {
				t.Fatalf("dry_run = %t/%t, want %t", resp.DryRun, resp.Result.DryRun, tc.wantDry)
			}
			gotCalls := snapshot()
			if len(gotCalls) != before+1 || gotCalls[len(gotCalls)-1] != tc.wantDry {
				t.Fatalf("callback calls = %v, want appended %t", gotCalls, tc.wantDry)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		query    string
		body     string
		contains string
	}{
		{"conflict query false body true", "?dry_run=false", `{"dry_run":true}`, "disagree"},
		{"conflict query true body false", "?dry_run=true", `{"dry_run":false}`, "disagree"},
		{"invalid query", "?dry_run=maybe", "", "dry_run must be true or false"},
		{"duplicate query", "?dry_run=true&dry_run=false", "", "specified once"},
		{"unknown field", "", `{"dry_run":false,"extra":true}`, `unknown field "extra"`},
		{"malformed json", "", `{"dry_run":`, "JSON object"},
		{"array body", "", `[]`, "JSON object"},
		{"null body", "", `null`, "JSON object"},
		{"string dry_run", "", `{"dry_run":"false"}`, "JSON boolean"},
		{"null dry_run", "", `{"dry_run":null}`, "JSON boolean"},
		{"duplicate dry_run", "", `{"dry_run":false,"dry_run":true}`, "JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(snapshot())
			got := post(t, tc.query, tc.body, nil)
			if got.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", got.Status, got.Body)
			}
			errResp := decodeError(t, got.Body)
			if errResp.Code != "invalid" || !strings.Contains(errResp.Error, tc.contains) {
				t.Fatalf("error = %+v, want contains %q", errResp, tc.contains)
			}
			if got := len(snapshot()); got != before {
				t.Fatalf("invalid body invoked callback: calls=%d, want %d", got, before)
			}
		})
	}

	t.Run("oversize body", func(t *testing.T) {
		before := len(snapshot())
		body := `{"dry_run":false,"pad":"` + strings.Repeat("x", maxPlacementRebalanceBody) + `"}`
		got := post(t, "", body, nil)
		if got.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413: %s", got.Status, got.Body)
		}
		if errResp := decodeError(t, got.Body); errResp.Code != "request_too_large" {
			t.Fatalf("error = %+v, want request_too_large", errResp)
		}
		if got := len(snapshot()); got != before {
			t.Fatalf("oversize body invoked callback: calls=%d, want %d", got, before)
		}
	})

	t.Run("idempotent body dry_run false", func(t *testing.T) {
		before := len(snapshot())
		headers := map[string]string{HeaderIdempotencyKey: "rebalance-body-key-919"}
		first := post(t, "", `{"dry_run":false}`, headers)
		if first.Status != http.StatusOK || first.Header.Get(HeaderIdempotent) != "" {
			t.Fatalf("first = %d headers=%v %s", first.Status, first.Header, first.Body)
		}
		replay := post(t, "", `{"dry_run":false}`, headers)
		if replay.Status != http.StatusOK || replay.Header.Get(HeaderIdempotent) != "true" ||
			string(replay.Body) != string(first.Body) {
			t.Fatalf("replay = %d headers=%v %s", replay.Status, replay.Header, replay.Body)
		}
		gotCalls := snapshot()
		if len(gotCalls) != before+1 || gotCalls[len(gotCalls)-1] {
			t.Fatalf("idempotent body calls = %v, want appended false", gotCalls)
		}
	})
}

// TestIdempotencyFileStoreConcurrentRedactedReplay919 覆盖文件幂等存储下并发同 key
// 请求只执行一次回调，所有响应与落盘记录一致脱敏且无数据竞态。
func TestIdempotencyFileStoreConcurrentRedactedReplay919(t *testing.T) {
	const secret = "CONCURRENT-\"SECRET\"\\919"
	storePath := filepath.Join(t.TempDir(), "idempotency.json")
	store, err := OpenFileIdempotencyStore(storePath, time.Hour)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var calls atomic.Int32
	cfg := writeTestConfig()
	cfg.Idempotency = store
	cfg.Secrets = []string{secret}
	cfg.Plugins = func(context.Context, identity.AccountRef, PluginAction, string) (PluginState, error) {
		calls.Add(1)
		return PluginState{Name: "ping", Version: "v-" + secret, Enabled: true, Loaded: true}, nil
	}
	_, base := startServer(t, cfg)
	endpoint := base + "/api/v1/plugins/ping/reload?account=default/onebot/10001"
	const workers = 8
	type outcome struct {
		status   int
		body     string
		replayed bool
		err      error
	}
	start := make(chan struct{})
	results := make(chan outcome, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			req, err := http.NewRequest(http.MethodPost, endpoint, nil)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			req.Header.Set(HeaderIdempotencyKey, "concurrent-file-key-919")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			results <- outcome{
				status: resp.StatusCode, body: string(raw),
				replayed: resp.Header.Get(HeaderIdempotent) == "true",
			}
		})
	}
	close(start)
	wg.Wait()
	close(results)

	var baseline string
	replayedCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent request error: %v", result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("concurrent response status = %d body=%s", result.status, result.body)
		}
		assertNoSecretForms(t, "concurrent response", []byte(result.body), secret)
		if baseline == "" {
			baseline = result.body
		} else if result.body != baseline {
			t.Fatalf("concurrent response body differs: %s vs %s", result.body, baseline)
		}
		if result.replayed {
			replayedCount++
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("callback calls = %d, want 1", calls.Load())
	}
	if replayedCount != workers-1 {
		t.Fatalf("replayed count = %d, want %d", replayedCount, workers-1)
	}
	assertNoSecretForms(t, "concurrent idempotency file", mustReadFile(t, storePath), secret)
}

// TestFileIdempotencyStoreRejectsCorruptHeaders919 覆盖新增 headers 字段类型损坏
// 时打开失败（fail-closed），避免恢复语义被损坏记录破坏。
func TestFileIdempotencyStoreRejectsCorruptHeaders919(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idempotency.json")
	raw := `{"version":1,"records":{"k":{"key":"k","headers":["bad"],"created_at":"2099-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := OpenFileIdempotencyStore(path, time.Hour); err == nil || !strings.Contains(err.Error(), "decode idempotency store") {
		t.Fatalf("Open corrupt headers = %v, want decode error", err)
	}
}
