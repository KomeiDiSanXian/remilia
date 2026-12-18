package cassette

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

type rejectingTransport struct {
	calls atomic.Int32
}

func (r *rejectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("unexpected live network call")
}

func mustRequest(t *testing.T, method, rawURL string, body string, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return string(raw)
}

func TestRecordThenReplayRoundTripWithoutNetwork(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || string(body) != `{"hello":"world"}` {
			t.Errorf("unexpected live request: %s %s body=%q", r.Method, r.URL.String(), body)
		}
		if r.Header.Get("Authorization") != "Bearer record-secret-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Trace", "trace-123")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"ok":true,"value":42}`)
	}))
	defer server.Close()

	dir := t.TempDir()
	const secret = "record-secret-token"
	reqURL := server.URL + "/v1/items?token=" + secret + "&page=2"
	recordMgr, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	client := recordMgr.Client("http")
	req := mustRequest(t, http.MethodPost, reqURL, `{"hello":"world"}`, map[string]string{
		"Authorization": "Bearer " + secret,
		"Content-Type":  "application/json",
	})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("record Do: %v", err)
	}
	gotBody := readBody(t, resp)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Trace") != "trace-123" || gotBody != `{"ok":true,"value":42}` {
		t.Fatalf("record response = %d %q %q", resp.StatusCode, resp.Header.Get("X-Trace"), gotBody)
	}
	if hits.Load() != 1 {
		t.Fatalf("record hits = %d, want 1", hits.Load())
	}
	if err := recordMgr.Close(); err != nil {
		t.Fatalf("Close record: %v", err)
	}
	if err := recordMgr.Close(); err != nil {
		t.Fatalf("Close record idempotent: %v", err)
	}
	path := filepath.Join(dir, "http.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile cassette: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("cassette leaked secret: %s", raw)
	}
	var file struct {
		Schema  string  `json:"schema"`
		Service string  `json:"service"`
		Entries []Entry `json:"entries"`
	}
	if err := jsonx.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decode cassette: %v", err)
	}
	if file.Schema != Schema || file.Service != "http" || len(file.Entries) != 1 {
		t.Fatalf("cassette file = %+v", file)
	}
	if file.Entries[0].Request.BodySHA256 == "" || strings.Contains(string(raw), `"hello":"world"`) {
		t.Fatalf("request body was stored instead of hash: %s", raw)
	}
	if !strings.Contains(file.Entries[0].Request.URL, "token=REDACTED") {
		t.Fatalf("request URL not redacted: %q", file.Entries[0].Request.URL)
	}
	if got := file.Entries[0].Request.Headers["Authorization"]; len(got) != 1 || got[0] != Redacted {
		t.Fatalf("Authorization not redacted: %v", file.Entries[0].Request.Headers)
	}

	// 关闭真实 server 并安装拒绝传输层：回放不得访问网络。
	server.Close()
	reject := &rejectingTransport{}
	replayMgr, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	replayClient := replayMgr.Client("http")
	replayReq := mustRequest(t, http.MethodPost, reqURL, `{"hello":"world"}`, map[string]string{
		"Authorization": "Bearer " + secret,
		"Content-Type":  "application/json",
	})
	replayResp, err := replayClient.Do(replayReq)
	if err != nil {
		t.Fatalf("replay Do: %v", err)
	}
	replayBody := readBody(t, replayResp)
	if replayResp.StatusCode != http.StatusCreated || replayResp.Header.Get("X-Trace") != "trace-123" || replayBody != `{"ok":true,"value":42}` {
		t.Fatalf("replay response = %d %q %q", replayResp.StatusCode, replayResp.Header.Get("X-Trace"), replayBody)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("replay called live transport %d times", reject.calls.Load())
	}
	stats := replayMgr.Stats()
	if stats.Replayed != 1 || stats.Recorded != 0 || stats.Misses != 0 {
		t.Fatalf("replay stats = %+v", stats)
	}
	if err := replayMgr.Close(); err != nil {
		t.Fatalf("Close replay: %v", err)
	}
	// 回放不修改文件也不追加重复条目。
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after replay: %v", err)
	}
	if string(after) != string(raw) {
		t.Fatalf("replay modified cassette file")
	}
	// 新 Manager 再回放一次仍得到同一条目。
	replayMgr2, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
	if err != nil {
		t.Fatalf("New replay2: %v", err)
	}
	defer func() { _ = replayMgr2.Close() }()
	resp2, err := replayMgr2.Client("http").Do(mustRequest(t, http.MethodPost, reqURL, `{"hello":"world"}`, map[string]string{
		"Content-Type": "application/json",
	}))
	if err != nil {
		t.Fatalf("replay2 Do: %v", err)
	}
	if body := readBody(t, resp2); body != `{"ok":true,"value":42}` {
		t.Fatalf("replay2 body = %q", body)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("replay2 called live transport")
	}
}

func TestRedactionOfSecretsHeadersQueryAndBody(t *testing.T) {
	const (
		authSecret = "auth-secret-sentinel"
		queryToken = "query-secret-sentinel"
		bodySecret = "body-secret-sentinel"
		explicit   = "explicit-secret-sentinel"
		requestTok = "request-body-secret-sentinel"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session="+authSecret)
		w.Header().Set("X-Api-Key", authSecret)
		_, _ = io.WriteString(w, `{"token":"`+bodySecret+`","note":"`+explicit+`","ok":true}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	mgr, err := New(Options{
		Dir:          dir,
		Mode:         ModeRecord,
		RedactValues: []string{explicit},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	url := server.URL + "/hook?access_token=" + queryToken + "&keep=visible"
	req := mustRequest(t, http.MethodPost, url,
		`{"prompt":"`+requestTok+`","api_key":"`+authSecret+`"}`,
		map[string]string{
			"Authorization": "Bearer " + authSecret,
			"Cookie":        "sid=" + authSecret,
			"X-Custom":      explicit,
			"Content-Type":  "application/json",
		})
	resp, err := mgr.Client("http").Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body := readBody(t, resp)
	// 调用方拿到真实响应（包括未脱敏的密钥）。
	if !strings.Contains(body, bodySecret) || resp.Header.Get("X-Api-Key") != authSecret {
		t.Fatalf("live response was unexpectedly mutated: %q header=%q", body, resp.Header.Get("X-Api-Key"))
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "http.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	text := string(raw)
	for _, secret := range []string{authSecret, queryToken, bodySecret, explicit, requestTok} {
		if strings.Contains(text, secret) {
			t.Fatalf("cassette contains secret %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, Redacted) {
		t.Fatalf("cassette missing %s marker: %s", Redacted, text)
	}
	var file struct {
		Entries []Entry `json:"entries"`
	}
	if err := jsonx.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decode cassette: %v", err)
	}
	entry := file.Entries[0]
	if !strings.Contains(entry.Request.URL, "access_token=REDACTED") || !strings.Contains(entry.Request.URL, "keep=visible") {
		t.Fatalf("redacted URL = %q", entry.Request.URL)
	}
	for _, h := range []string{"Authorization", "Cookie"} {
		if vals := entry.Request.Headers[h]; len(vals) == 0 || vals[0] != Redacted {
			t.Fatalf("request header %s = %v", h, vals)
		}
	}
	for _, h := range []string{"Set-Cookie", "X-Api-Key"} {
		if vals := entry.Response.Headers[h]; len(vals) == 0 || vals[0] != Redacted {
			t.Fatalf("response header %s = %v", h, vals)
		}
	}
}

func TestMissPolicies(t *testing.T) {
	const token = "miss-secret-token"
	live := &atomic.Int32{}
	liveServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		live.Add(1)
		w.Header().Set("X-Live", "yes")
		_, _ = io.WriteString(w, "live-body")
	}))
	defer liveServer.Close()
	url := liveServer.URL + "/missing?token=" + token

	t.Run("fail blocks network with redacted actionable error", func(t *testing.T) {
		dir := t.TempDir()
		reject := &rejectingTransport{}
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, MissPolicy: MissFail, Base: reject})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		_, err = mgr.Client("http").Do(mustRequest(t, http.MethodGet, url, "", nil))
		if err == nil || !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("err = %v, want ErrCacheMiss", err)
		}
		miss := new(MissError)
		if !errors.As(err, &miss) {
			t.Fatalf("err = %T, want *MissError", err)
		}
		if strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "http") || !strings.Contains(err.Error(), filepath.Join(dir, "http.json")) {
			t.Fatalf("unexpected error text: %v", err)
		}
		if reject.calls.Load() != 0 || live.Load() != 0 {
			t.Fatalf("fail miss touched network: reject=%d live=%d", reject.calls.Load(), live.Load())
		}
		if got := mgr.Stats(); got.Misses != 1 || got.Unrecorded != 0 {
			t.Fatalf("stats = %+v", got)
		}
	})

	t.Run("record writes missing entry", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, MissPolicy: MissRecord})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodGet, url, "", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if got := readBody(t, resp); got != "live-body" || resp.Header.Get("X-Live") != "yes" {
			t.Fatalf("response = %q %q", got, resp.Header.Get("X-Live"))
		}
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "http.json")); err != nil {
			t.Fatalf("cassette not written: %v", err)
		}
		reject := &rejectingTransport{}
		replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: reject})
		if err != nil {
			t.Fatalf("New replay: %v", err)
		}
		defer func() { _ = replay.Close() }()
		resp2, err := replay.Client("http").Do(mustRequest(t, http.MethodGet, url, "", nil))
		if err != nil {
			t.Fatalf("replay Do: %v", err)
		}
		if got := readBody(t, resp2); got != "live-body" {
			t.Fatalf("replay body = %q", got)
		}
		if got := replay.Stats(); got.Replayed != 1 {
			t.Fatalf("replay stats = %+v", got)
		}
		if reject.calls.Load() != 0 {
			t.Fatal("replay touched network")
		}
	})

	t.Run("passthrough does not write cassette and is reported", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, MissPolicy: MissPassthrough})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodGet, url, "", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = readBody(t, resp)
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "http.json")); !os.IsNotExist(err) {
			t.Fatalf("passthrough wrote cassette: %v", err)
		}
		stats := mgr.Stats()
		if stats.Passthrough != 1 || len(stats.PassthroughCalls) != 1 || strings.Contains(stats.PassthroughCalls[0], token) {
			t.Fatalf("passthrough stats = %+v", stats)
		}
	})

	t.Run("fallback uses fallback transport", func(t *testing.T) {
		dir := t.TempDir()
		base := &rejectingTransport{}
		fallbackCalled := &atomic.Int32{}
		fallback := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fallbackCalled.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("fallback-body")),
				Request:    req,
			}, nil
		})
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, MissPolicy: MissFallback, Base: base, Fallback: fallback})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodGet, url, "", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if got := readBody(t, resp); got != "fallback-body" {
			t.Fatalf("fallback body = %q", got)
		}
		if base.calls.Load() != 0 || fallbackCalled.Load() != 1 {
			t.Fatalf("base=%d fallback=%d", base.calls.Load(), fallbackCalled.Load())
		}
		stats := mgr.Stats()
		if stats.Fallback != 1 || len(stats.FallbackCalls) != 1 {
			t.Fatalf("fallback stats = %+v", stats)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestMismatchDetectsChangedRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	req := mustRequest(t, http.MethodPost, server.URL+"/v1/run?token=secret-token", `{"a":1}`, nil)
	resp, err := rec.Client("openai").Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = readBody(t, resp)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cases := []struct {
		name   string
		method string
		body   string
		path   string
	}{
		{name: "changed body", method: http.MethodPost, body: `{"a":2}`, path: "/v1/run?token=secret-token"},
		{name: "changed method", method: http.MethodPut, body: `{"a":1}`, path: "/v1/run?token=secret-token"},
		{name: "changed path", method: http.MethodPost, body: `{"a":1}`, path: "/v1/other?token=secret-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replay, err := New(Options{Dir: dir, Mode: ModeReplay})
			if err != nil {
				t.Fatalf("New replay: %v", err)
			}
			defer func() { _ = replay.Close() }()
			_, err = replay.Client("openai").Do(mustRequest(t, tc.method, server.URL+tc.path, tc.body, nil))
			if !errors.Is(err, ErrCacheMiss) {
				t.Fatalf("err = %v, want ErrCacheMiss", err)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("mismatch error leaked token: %v", err)
			}
			if !strings.Contains(err.Error(), "openai") || !strings.Contains(err.Error(), "openai.json") {
				t.Fatalf("mismatch error not actionable: %v", err)
			}
		})
	}
}

func TestCorruptAndIncompleteCassettesFailClearly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"result":"ok"}`)
	}))
	defer server.Close()
	baseDir := t.TempDir()
	rec, err := New(Options{Dir: baseDir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	resp, err := rec.Client("svc").Do(mustRequest(t, http.MethodGet, server.URL+"/x", "", nil))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = readBody(t, resp)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	original, err := os.ReadFile(filepath.Join(baseDir, "svc.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	cases := []struct {
		name     string
		data     []byte
		wantErr  error
		wantText string
	}{
		{
			name:     "truncated JSON",
			data:     []byte(`{"schema":"remilia.cassette/v1","entries":[`),
			wantErr:  ErrCorrupt,
			wantText: "invalid JSON",
		},
		{
			name:     "unsupported schema",
			data:     []byte(`{"schema":"other/v9","entries":[]}`),
			wantErr:  ErrCorrupt,
			wantText: "unsupported schema",
		},
		{
			name:     "missing fingerprint",
			data:     []byte(`{"schema":"remilia.cassette/v1","entries":[{"request":{"method":"GET"},"response":{"status":200}}]}`),
			wantErr:  ErrCorrupt,
			wantText: "fingerprint",
		},
		{
			name: "body hash mismatch",
			data: jsonxMustMarshal(t, mutateJSON(t, original, func(root map[string]any) {
				entries := root["entries"].([]any)
				resp := entries[0].(map[string]any)["response"].(map[string]any)
				resp["body"] = "tampered"
			})),
			wantErr:  ErrCorrupt,
			wantText: "body_sha256 mismatch",
		},
		{
			name: "invalid base64",
			data: jsonxMustMarshal(t, mutateJSON(t, original, func(root map[string]any) {
				entries := root["entries"].([]any)
				resp := entries[0].(map[string]any)["response"].(map[string]any)
				resp["body_encoding"] = "base64"
				resp["body"] = "@@@"
			})),
			wantErr:  ErrCorrupt,
			wantText: "invalid base64",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "svc.json")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			mgr, err := New(Options{Dir: dir, Mode: ModeReplay})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = mgr.Close() }()
			_, err = mgr.Client("svc").Do(mustRequest(t, http.MethodGet, server.URL+"/x", "", nil))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantText) || !strings.Contains(err.Error(), path) {
				t.Fatalf("error = %v, want text %q and path %s", err, tc.wantText, path)
			}
		})
	}

	t.Run("response above configured limit", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "svc.json"), original, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, MaxResponseBytes: 8})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		_, err = mgr.Client("svc").Do(mustRequest(t, http.MethodGet, server.URL+"/x", "", nil))
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("missing cassette file", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = mgr.Client("missing").Do(mustRequest(t, http.MethodGet, server.URL+"/x", "", nil))
		if !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("err = %v, want ErrCacheMiss", err)
		}
		if !strings.Contains(err.Error(), filepath.Join(dir, "missing.json")) {
			t.Fatalf("missing error lacks path: %v", err)
		}
	})
}

func jsonxMustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatalf("jsonx.Marshal: %v", err)
	}
	return raw
}

func mutateJSON(t *testing.T, data []byte, mutate func(map[string]any)) map[string]any {
	t.Helper()
	var root map[string]any
	if err := jsonx.Unmarshal(data, &root); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	mutate(root)
	return root
}

func TestSizeLimitsAndEntryCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", 128))
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	defer server.Close()

	t.Run("request too large fails before network", func(t *testing.T) {
		base := &rejectingTransport{}
		mgr, err := New(Options{Dir: t.TempDir(), Mode: ModeRecord, MaxRequestBytes: 4, Base: base})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		_, err = mgr.Client("http").Do(mustRequest(t, http.MethodPost, server.URL+"/small", "12345", nil))
		if !errors.Is(err, ErrRequestTooLarge) {
			t.Fatalf("err = %v, want ErrRequestTooLarge", err)
		}
		if base.calls.Load() != 0 {
			t.Fatal("oversized request called network")
		}
	})

	t.Run("response too large is typed error and not recorded", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := New(Options{Dir: dir, Mode: ModeRecord, MaxResponseBytes: 16})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = mgr.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/large", "", nil))
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("err = %v, want ErrResponseTooLarge", err)
		}
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "http.json")); !os.IsNotExist(err) {
			t.Fatalf("oversized response wrote cassette: %v", err)
		}
	})

	t.Run("entry limit", func(t *testing.T) {
		mgr, err := New(Options{Dir: t.TempDir(), Mode: ModeRecord, MaxEntries: 1})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/one", "", nil))
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		_ = readBody(t, resp)
		_, err = mgr.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/two", "", nil))
		if !errors.Is(err, ErrTooManyEntries) {
			t.Fatalf("err = %v, want ErrTooManyEntries", err)
		}
	})
}

func TestDuplicateRequestsConsumedInOrderAndReplayIsRepeatable(t *testing.T) {
	var counter atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := counter.Add(1)
		_, _ = io.WriteString(w, "response-"+string(rune('0'+n)))
	}))
	defer server.Close()
	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	for range 2 {
		resp, err := rec.Client("http").Do(mustRequest(t, http.MethodPost, server.URL+"/same", "body", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = readBody(t, resp)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	replayOnce := func() []string {
		mgr, err := New(Options{Dir: dir, Mode: ModeReplay, Base: &rejectingTransport{}})
		if err != nil {
			t.Fatalf("New replay: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		var got []string
		for range 2 {
			resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodPost, server.URL+"/same", "body", nil))
			if err != nil {
				t.Fatalf("replay Do: %v", err)
			}
			got = append(got, readBody(t, resp))
		}
		_, err = mgr.Client("http").Do(mustRequest(t, http.MethodPost, server.URL+"/same", "body", nil))
		if !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("third call err = %v, want ErrCacheMiss", err)
		}
		return got
	}
	first := replayOnce()
	second := replayOnce()
	want := []string{"response-1", "response-2"}
	for i := range want {
		if first[i] != want[i] || second[i] != want[i] {
			t.Fatalf("replay order = %v / %v, want %v", first, second, want)
		}
	}
}

func TestRecordIsIdempotentAndCleansTempFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Stable", "1")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	recordInto := func(dir string) []byte {
		mgr, err := New(Options{Dir: dir, Mode: ModeRecord})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodPost, server.URL+"/x", "abc", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = readBody(t, resp)
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "http.json"))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Fatalf("temp file left behind: %s", entry.Name())
			}
		}
		return raw
	}
	dir := t.TempDir()
	first := recordInto(dir)
	second := recordInto(dir)
	if string(first) != string(second) {
		t.Fatalf("record output not idempotent:\n%s\n%s", first, second)
	}
	if strings.Count(string(first), `"fingerprint"`) != 1 {
		t.Fatalf("record duplicated entries: %s", first)
	}
}

func TestBinaryResponseRoundTrip(t *testing.T) {
	payload := []byte{0x00, 0x01, 0xff, 0xfe, 'a', 'b'}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/bin", "", nil))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(got, payload) {
		t.Fatalf("record binary = %x", got)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: &rejectingTransport{}})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	defer func() { _ = replay.Close() }()
	resp2, err := replay.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/bin", "", nil))
	if err != nil {
		t.Fatalf("replay Do: %v", err)
	}
	defer resp2.Body.Close()
	got2, _ := io.ReadAll(resp2.Body)
	if !bytes.Equal(got2, payload) {
		t.Fatalf("replay binary = %x", got2)
	}
}

func TestConcurrentReplayAndRecordAreRaceSafe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer server.Close()
	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	const n = 12
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			path := "/p" + string(rune('A'+i))
			resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+path, "", nil))
			if err != nil {
				t.Errorf("record Do: %v", err)
				return
			}
			if got := readBody(t, resp); got != path {
				t.Errorf("record body = %q, want %q", got, path)
			}
		})
	}
	wg.Wait()
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, Base: &rejectingTransport{}})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	defer func() { _ = replay.Close() }()
	for i := range n {
		wg.Go(func() {
			path := "/p" + string(rune('A'+i))
			resp, err := replay.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+path, "", nil))
			if err != nil {
				t.Errorf("replay Do: %v", err)
				return
			}
			if got := readBody(t, resp); got != path {
				t.Errorf("replay body = %q, want %q", got, path)
			}
		})
	}
	wg.Wait()
	if stats := replay.Stats(); stats.Replayed != n {
		t.Fatalf("replayed = %d, want %d", stats.Replayed, n)
	}
}

func TestManagerRejectsInvalidOptionsAndClosedOperation(t *testing.T) {
	if _, err := New(Options{Mode: "bogus"}); err == nil {
		t.Fatal("unsupported mode accepted")
	}
	if _, err := New(Options{Mode: ModeReplay, Dir: ""}); err == nil {
		t.Fatal("replay without dir accepted")
	}
	if _, err := New(Options{Mode: ModeReplay, Dir: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("replay with missing dir accepted")
	}
	if _, err := New(Options{Mode: ModeRecord, Dir: t.TempDir(), MissPolicy: "bogus"}); err == nil {
		t.Fatal("unsupported miss policy accepted")
	}
	mgr, err := New(Options{Mode: ModeReject})
	if err != nil {
		t.Fatalf("New reject: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err = mgr.Client("http").Do(mustRequest(t, http.MethodGet, "https://example.invalid/x?token=secret", "", nil))
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("after close err = %v, want ErrClosed", err)
	}
	guard, err := New(Options{Mode: ModeReject})
	if err != nil {
		t.Fatalf("New guard: %v", err)
	}
	defer func() { _ = guard.Close() }()
	_, err = guard.Client("http").Do(mustRequest(t, http.MethodGet, "https://example.invalid/x?token=secret", "", nil))
	if !errors.Is(err, ErrUnrecorded) {
		t.Fatalf("guard err = %v, want ErrUnrecorded", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("guard error leaked token: %v", err)
	}
	stats := guard.Stats()
	if stats.Unrecorded != 1 || len(stats.UnrecordedCalls) != 1 || strings.Contains(stats.UnrecordedCalls[0], "secret") {
		t.Fatalf("guard stats = %+v", stats)
	}
}

func TestServiceNameSanitizationSeparatesBoundaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, svc := range []string{"openai", "mcp:docs", "../escape"} {
		resp, err := rec.Client(svc).Do(mustRequest(t, http.MethodGet, server.URL+"/x", "", nil))
		if err != nil {
			t.Fatalf("Do(%s): %v", svc, err)
		}
		_ = readBody(t, resp)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 3 {
		t.Fatalf("cassette files = %v, want 3 separated services", names)
	}
	for _, name := range names {
		if strings.Contains(name, string(filepath.Separator)) || strings.HasPrefix(name, ".") {
			t.Fatalf("unsafe cassette filename %q", name)
		}
	}
}
