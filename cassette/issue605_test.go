package cassette

// 回归 #605：对应修复的确定性回归测试。

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func TestCassetteFingerprintAndRedactionHelpers605(t *testing.T) {
	req1 := mustRequest(t, http.MethodPost, "https://example.test/v1?token=one&keep=a", "body", map[string]string{
		"Authorization": "Bearer one",
		"X-Keep":        "1",
	})
	req2 := mustRequest(t, http.MethodPost, "https://example.test/v1?token=two&keep=a", "body", map[string]string{
		"Authorization": "Bearer two",
		"X-Keep":        "1",
	})
	req3 := mustRequest(t, http.MethodPost, "https://example.test/v1?token=two&keep=b", "body", map[string]string{
		"Authorization": "Bearer two",
		"X-Keep":        "1",
	})
	if fp1, fp2 := requestFingerprint(req1, []byte("body")), requestFingerprint(req2, []byte("body")); fp1 != fp2 {
		t.Fatalf("default sensitive header/query fingerprint changed: %s != %s", fp1, fp2)
	}
	if fp2, fp3 := requestFingerprint(req2, []byte("body")), requestFingerprint(req3, []byte("body")); fp2 == fp3 {
		t.Fatal("unredacted query difference did not change fingerprint")
	}
	const secret = `p@ss"word`
	body := []byte(`{"note":"` + escapedJSONInner(t, secret) + `","ok":true}`)
	redacted, changed := redactJSONSecrets(body, []string{secret})
	if !changed {
		t.Fatal("redactJSONSecrets did not detect escaped secret in JSON string")
	}
	if strings.Contains(string(redacted), secret) || strings.Contains(string(redacted), escapedJSONInner(t, secret)) {
		t.Fatalf("redactJSONSecrets leaked secret: %s", redacted)
	}
	var decoded map[string]any
	if err := jsonx.Unmarshal(redacted, &decoded); err != nil || decoded["note"] != Redacted || decoded["ok"] != true {
		t.Fatalf("redacted JSON = %+v (%v)", decoded, err)
	}
	value := map[string]any{"note": secret, "nested": []any{secret, "ok"}}
	if !redactJSONValue(value, []string{secret}) {
		t.Fatal("redactJSONValue reported no change")
	}
	if value["note"] != Redacted || value["nested"].([]any)[0] != Redacted {
		t.Fatalf("redactJSONValue left secret: %+v", value)
	}
}

func TestCassetteFingerprintHonorsConfiguredRedaction605(t *testing.T) {
	var serverHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "pong")
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	recordOpts := Options{
		Dir:           dir,
		Mode:          ModeRecord,
		RedactHeaders: []string{"X-Custom-Auth"},
		RedactQuery:   []string{"custom_key"},
	}
	rec, err := New(recordOpts)
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	recordURL := server.URL + "/v1/ping?custom_key=query-one&token=built-token-one&keep=one"
	resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, recordURL, "", map[string]string{
		"X-Custom-Auth": "token-one",
		"Authorization": "Bearer auth-one",
		"X-Keep":        "stable",
	}))
	if err != nil {
		t.Fatalf("record Do: %v", err)
	}
	if got := readBody(t, resp); got != "pong" {
		t.Fatalf("record body = %q", got)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "http.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, secret := range []string{"token-one", "query-one", "built-token-one", "auth-one"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("cassette leaked %q: %s", secret, raw)
		}
	}
	var file struct {
		Entries []Entry `json:"entries"`
	}
	if err := jsonx.Unmarshal(raw, &file); err != nil || len(file.Entries) != 1 {
		t.Fatalf("decode cassette = (%+v, %v)", file, err)
	}
	entry := file.Entries[0]
	if !strings.Contains(entry.Request.URL, "custom_key=REDACTED") ||
		!strings.Contains(entry.Request.URL, "token=REDACTED") ||
		!strings.Contains(entry.Request.URL, "keep=one") {
		t.Fatalf("redacted URL = %q", entry.Request.URL)
	}
	if vals := entry.Request.Headers["X-Custom-Auth"]; len(vals) != 1 || vals[0] != Redacted {
		t.Fatalf("X-Custom-Auth header = %v, want REDACTED", vals)
	}
	if vals := entry.Request.Headers["Authorization"]; len(vals) != 1 || vals[0] != Redacted {
		t.Fatalf("Authorization header = %v, want REDACTED", vals)
	}

	replayHit := func(t *testing.T, headers map[string]string, query string, wantHit bool) {
		t.Helper()
		reject := &rejectingTransport{}
		opts := recordOpts
		opts.Mode = ModeReplay
		opts.Base = reject
		mgr, err := New(opts)
		if err != nil {
			t.Fatalf("New replay: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		url := server.URL + "/v1/ping?" + query
		resp, err := mgr.Client("http").Do(mustRequest(t, http.MethodGet, url, "", headers))
		if wantHit {
			if err != nil {
				t.Fatalf("rotated redacted credentials should replay hit: %v", err)
			}
			if got := readBody(t, resp); got != "pong" {
				t.Fatalf("replay body = %q", got)
			}
			if reject.calls.Load() != 0 {
				t.Fatalf("replay contacted network: %d", reject.calls.Load())
			}
			if stats := mgr.Stats(); stats.Replayed != 1 {
				t.Fatalf("replay stats = %+v", stats)
			}
			return
		}
		if !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("unredacted difference error = %v, want ErrCacheMiss", err)
		}
		if reject.calls.Load() != 0 {
			t.Fatalf("miss contacted network: %d", reject.calls.Load())
		}
	}

	hitHeaders := map[string]string{
		"X-Custom-Auth": "token-two",
		"Authorization": "Bearer auth-two",
		"X-Keep":        "stable",
	}
	replayHit(t, hitHeaders, "custom_key=query-two&token=built-token-two&keep=one", true)
	// 未配置脱敏的非敏感 header 变化仍应失配。
	changedHeader := map[string]string{
		"X-Custom-Auth": "token-two",
		"Authorization": "Bearer auth-two",
		"X-Keep":        "changed",
	}
	replayHit(t, changedHeader, "custom_key=query-two&token=built-token-two&keep=one", false)
	// 未配置脱敏/非敏感的 query 值变化仍应失配。
	replayHit(t, hitHeaders, "custom_key=query-two&token=built-token-two&keep=two", false)
	// 非敏感请求头缺失也应失配。
	missingHeader := map[string]string{
		"X-Custom-Auth": "token-two",
		"Authorization": "Bearer auth-two",
	}
	replayHit(t, missingHeader, "custom_key=query-two&token=built-token-two&keep=one", false)
	// 已配置脱敏的敏感请求头与既有敏感头一样不参与值/存在性指纹。
	missingSensitive := map[string]string{
		"Authorization": "Bearer auth-two",
		"X-Keep":        "stable",
	}
	replayHit(t, missingSensitive, "custom_key=query-two&token=built-token-two&keep=one", true)
}

func escapedJSONInner(t *testing.T, secret string) string {
	t.Helper()
	raw, err := jsonx.Marshal(secret)
	if err != nil {
		t.Fatalf("Marshal(%q): %v", secret, err)
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		t.Fatalf("unexpected JSON string encoding: %s", raw)
	}
	return string(raw[1 : len(raw)-1])
}

func TestCassetteRedactValuesEscapedSecretsJSONAndRawBodies605(t *testing.T) {
	secrets := []string{
		`p@ss"word`,
		`back\slash`,
		"line\nbreak",
		"tab\tchar",
		"ctrl\x01char",
		`both"\mix`,
		`unicode-秘密-值`,
	}
	for i, secret := range secrets {
		label := string(rune('A' + i))
		t.Run("json/"+label, func(t *testing.T) {
			payload, err := jsonx.Marshal(map[string]any{
				"note":   "value " + secret + " end",
				"nested": map[string]any{"items": []any{secret, "ok"}, "count": 2},
				"ok":     true,
			})
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			dir := t.TempDir()
			rec, err := New(Options{Dir: dir, Mode: ModeRecord, RedactValues: []string{secret}})
			if err != nil {
				t.Fatalf("New record: %v", err)
			}
			resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/escaped", "", nil))
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			if got := readBody(t, resp); got != string(payload) {
				t.Fatalf("live response mutated: %q", got)
			}
			if err := rec.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			rawFile, err := os.ReadFile(filepath.Join(dir, "http.json"))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			var file struct {
				Entries []Entry `json:"entries"`
			}
			if err := jsonx.Unmarshal(rawFile, &file); err != nil || len(file.Entries) != 1 {
				t.Fatalf("decode cassette = (%+v, %v)", file, err)
			}
			storedBody := file.Entries[0].Response.Body
			escaped := escapedJSONInner(t, secret)
			for _, forbidden := range []string{secret, escaped} {
				if strings.Contains(storedBody, forbidden) {
					t.Fatalf("stored body leaked %q: %q", forbidden, storedBody)
				}
				if bytes.Contains(rawFile, []byte(forbidden)) {
					t.Fatalf("cassette file leaked %q: %s", forbidden, rawFile)
				}
			}
			if !strings.Contains(storedBody, Redacted) {
				t.Fatalf("stored body missing redaction marker: %q", storedBody)
			}
			var decoded map[string]any
			if err := jsonx.Unmarshal([]byte(storedBody), &decoded); err != nil {
				t.Fatalf("stored body is not valid JSON: %v (%q)", err, storedBody)
			}
			note, _ := decoded["note"].(string)
			if !strings.Contains(note, Redacted) || decoded["ok"] != true {
				t.Fatalf("decoded redacted body = %+v", decoded)
			}
			nested, _ := decoded["nested"].(map[string]any)
			items, _ := nested["items"].([]any)
			if len(items) != 2 || items[0] != Redacted || items[1] != "ok" {
				t.Fatalf("nested redacted items = %+v", nested)
			}
		})

		t.Run("raw/"+label, func(t *testing.T) {
			escaped := escapedJSONInner(t, secret)
			body := "raw:" + secret + ":escaped:" + escaped + ":end"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			dir := t.TempDir()
			rec, err := New(Options{Dir: dir, Mode: ModeRecord, RedactValues: []string{secret}})
			if err != nil {
				t.Fatalf("New record: %v", err)
			}
			resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/raw", "", nil))
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			_ = readBody(t, resp)
			if err := rec.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			rawFile, err := os.ReadFile(filepath.Join(dir, "http.json"))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			var file struct {
				Entries []Entry `json:"entries"`
			}
			if err := jsonx.Unmarshal(rawFile, &file); err != nil || len(file.Entries) != 1 {
				t.Fatalf("decode cassette = (%+v, %v)", file, err)
			}
			storedBody := file.Entries[0].Response.Body
			for _, forbidden := range []string{secret, escaped} {
				if strings.Contains(storedBody, forbidden) {
					t.Fatalf("raw stored body leaked %q: %q", forbidden, storedBody)
				}
			}
			if !strings.Contains(storedBody, Redacted) {
				t.Fatalf("raw stored body missing redaction marker: %q", storedBody)
			}
		})
	}

	t.Run("malformed JSON falls back without leaking escaped secret", func(t *testing.T) {
		const secret = `p@ss"word`
		escaped := escapedJSONInner(t, secret)
		body := `{"note":"` + escaped + `"` // 缺少结束大括号的畸形 JSON。
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		defer server.Close()
		dir := t.TempDir()
		rec, err := New(Options{Dir: dir, Mode: ModeRecord, RedactValues: []string{secret}})
		if err != nil {
			t.Fatalf("New record: %v", err)
		}
		resp, err := rec.Client("http").Do(mustRequest(t, http.MethodGet, server.URL+"/broken", "", nil))
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = readBody(t, resp)
		if err := rec.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		rawFile, err := os.ReadFile(filepath.Join(dir, "http.json"))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		var file struct {
			Entries []Entry `json:"entries"`
		}
		if err := jsonx.Unmarshal(rawFile, &file); err != nil || len(file.Entries) != 1 {
			t.Fatalf("decode cassette = (%+v, %v)", file, err)
		}
		storedBody := file.Entries[0].Response.Body
		for _, forbidden := range []string{secret, escaped} {
			if strings.Contains(storedBody, forbidden) {
				t.Fatalf("malformed JSON stored body leaked %q: %q", forbidden, storedBody)
			}
		}
		if !strings.Contains(storedBody, Redacted) {
			t.Fatalf("malformed JSON stored body missing redaction marker: %q", storedBody)
		}
	})
}
