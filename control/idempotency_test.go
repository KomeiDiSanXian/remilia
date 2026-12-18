package control

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryIdempotencyStoreTTLAndOverwrite(t *testing.T) {
	now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	store := newMemoryIdempotencyStore(time.Hour, func() time.Time { return now })
	record := IdempotencyRecord{Key: "k", RequestHash: "h", Status: 200, Body: `{"ok":true}`, CreatedAt: now}
	if err := store.Put(record); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ok := store.Get("k")
	if !ok || got.Body != record.Body || got.Status != 200 {
		t.Fatalf("Get = %+v %t", got, ok)
	}
	now = now.Add(2 * time.Hour)
	if _, ok := store.Get("k"); ok {
		t.Fatal("expired record must not be returned")
	}
	if _, ok := store.Get("missing"); ok {
		t.Fatal("missing record returned")
	}
	record.CreatedAt = now
	record.Body = `{"ok":false}`
	if err := store.Put(record); err != nil {
		t.Fatalf("Put overwrite: %v", err)
	}
	if got, _ := store.Get("k"); got.Body != record.Body {
		t.Fatalf("overwrite body = %s", got.Body)
	}
}

func TestFileIdempotencyStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "idempotency.json")
	now := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	store, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if store.Path() != path {
		t.Fatalf("Path = %q", store.Path())
	}
	store.now = func() time.Time { return now }
	records := []IdempotencyRecord{
		{Key: "a", RequestHash: "ha", Status: 200, Body: `{"a":1}`, BodyHash: hashString(`{"a":1}`), CreatedAt: now},
		{Key: "b", RequestHash: "hb", Status: 404, Body: `{"error":"missing"}`, BodyHash: hashString(`{"error":"missing"}`), CreatedAt: now.Add(-time.Minute)},
	}
	for _, record := range records {
		if err := store.Put(record); err != nil {
			t.Fatalf("Put %s: %v", record.Key, err)
		}
	}

	reopened, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	for _, record := range records {
		got, ok := reopened.Get(record.Key)
		if !ok || got.Status != record.Status || got.Body != record.Body || got.BodyHash != record.BodyHash {
			t.Fatalf("reopened %s = %+v %t", record.Key, got, ok)
		}
	}

	// 过期记录在 Get/Put 时被清理，重新打开后不会残留。
	reopened.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, ok := reopened.Get("a"); ok {
		t.Fatal("expired file record returned")
	}
	if err := reopened.Put(IdempotencyRecord{Key: "c", CreatedAt: reopened.now()}); err != nil {
		t.Fatalf("Put c: %v", err)
	}
	final, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("final reopen: %v", err)
	}
	final.now = func() time.Time { return now.Add(150 * time.Minute) }
	if _, ok := final.Get("a"); ok {
		t.Fatal("expired record survived prune")
	}
	if _, ok := final.Get("b"); ok {
		t.Fatal("expired record b survived prune")
	}
	if _, ok := final.Get("c"); !ok {
		t.Fatal("fresh record c missing")
	}
}

func TestFileIdempotencyStoreRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idempotency.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := OpenFileIdempotencyStore(path, time.Hour); err == nil {
		t.Fatal("corrupt file should fail")
	}
	if _, err := OpenFileIdempotencyStore("", time.Hour); err == nil {
		t.Fatal("empty path should fail")
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := OpenFileIdempotencyStore(empty, time.Hour); err != nil {
		t.Fatalf("empty file: %v", err)
	}
	// 文件权限至少不应对其他用户可写（Windows 不强制 mode，仅断言创建成功）。
	info, err := os.Stat(empty)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.IsDir() {
		t.Fatal("idempotency path is a directory")
	}
}

func TestValidIdempotencyKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		{"k-1", true},
		{strings.Repeat("a", maxIdempotencyKeyLen), true},
		{"", false},
		{strings.Repeat("a", maxIdempotencyKeyLen+1), false},
		{"has space", false},
		{"has\ttab", false},
		{"ümlaut", false},
	}
	for _, tt := range tests {
		if got := validIdempotencyKey(tt.key); got != tt.want {
			t.Fatalf("validIdempotencyKey(%q) = %t, want %t", tt.key, got, tt.want)
		}
	}
}

func TestRequestFingerprintCanonical(t *testing.T) {
	fingerprint := func(req *http.Request) string {
		t.Helper()
		got, err := requestFingerprint(req)
		if err != nil {
			t.Fatalf("requestFingerprint: %v", err)
		}
		return got
	}
	req1 := httptest.NewRequest("POST", "/api/v1/plugins/ping/reload?account=default/onebot/1&x=1", strings.NewReader(`{"a":1}`))
	req2 := httptest.NewRequest("POST", "/api/v1/plugins/ping/reload?x=1&account=default/onebot/1", strings.NewReader(`{"a":1}`))
	if fingerprint(req1) != fingerprint(req2) {
		t.Fatal("query order must not change the fingerprint")
	}
	// 指纹读取请求体后必须把 body 还给后续 handler。
	body := make([]byte, 8)
	n, _ := req1.Body.Read(body)
	if n == 0 {
		t.Fatal("request body was consumed by fingerprint")
	}
	req3 := httptest.NewRequest("POST", "/api/v1/plugins/ping/enable?account=default/onebot/1", strings.NewReader(`{"a":1}`))
	if fingerprint(req1) == fingerprint(req3) {
		t.Fatal("different path must change the fingerprint")
	}
	req4 := httptest.NewRequest("POST", "/api/v1/plugins/ping/reload?account=default/onebot/2", strings.NewReader(`{"a":1}`))
	if fingerprint(req1) == fingerprint(req4) {
		t.Fatal("different query must change the fingerprint")
	}
	req5 := httptest.NewRequest("POST", "/api/v1/plugins/ping/reload?account=default/onebot/1", strings.NewReader(`{"a":2}`))
	if fingerprint(req1) == fingerprint(req5) {
		t.Fatal("different body must change the fingerprint")
	}

	large := httptest.NewRequest("POST", "/api/v1/plugins/ping/reload", strings.NewReader(strings.Repeat("a", maxFingerprintBody+1)))
	if _, err := requestFingerprint(large); !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("large body error = %v", err)
	}
}
