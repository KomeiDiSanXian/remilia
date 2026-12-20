package cassette

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// legacyFingerprintForTest679 复现 v2.0 前已移除的旧指纹算法（不脱敏敏感
// query / 自定义 redaction），用于证明预发布磁带不再被静默匹配。
func legacyFingerprintForTest679(req *http.Request, body []byte) string {
	var b strings.Builder
	b.WriteString(strings.ToUpper(req.Method))
	b.WriteByte('\n')
	b.WriteString(strings.ToLower(req.URL.Scheme))
	b.WriteByte('\n')
	b.WriteString(strings.ToLower(req.URL.Host))
	b.WriteByte('\n')
	b.WriteString(req.URL.EscapedPath())
	b.WriteByte('\n')
	if q := req.URL.Query(); len(q) > 0 {
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			vals := append([]string(nil), q[k]...)
			sort.Strings(vals)
			for _, v := range vals {
				b.WriteString(k)
				b.WriteByte('=')
				b.WriteString(v)
				b.WriteByte('&')
			}
		}
	}
	b.WriteByte('\n')
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		lower := strings.ToLower(name)
		if isSkippedHeader(lower) || isSensitiveHeader(lower, nil) {
			continue
		}
		names = append(names, lower)
	}
	sort.Strings(names)
	for _, lower := range names {
		var vals []string
		for name, v := range req.Header {
			if strings.ToLower(name) == lower {
				vals = append(vals, v...)
			}
		}
		sort.Strings(vals)
		b.WriteString(lower)
		b.WriteByte(':')
		b.WriteString(strings.Join(vals, "\x00"))
		b.WriteByte('\n')
	}
	b.WriteString(bodyHash(body))
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestCassetteRejectsLegacyRequestFingerprint679(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("pong"))
	}))
	defer server.Close()

	dir := t.TempDir()
	rec, err := New(Options{Dir: dir, Mode: ModeRecord})
	if err != nil {
		t.Fatalf("New record: %v", err)
	}
	url := server.URL + "/v1/ping?token=one&keep=a"
	req := mustRequest(t, http.MethodGet, url, "", map[string]string{"X-Keep": "stable"})
	resp, err := rec.Client("http").Do(req)
	if err != nil {
		t.Fatalf("record Do: %v", err)
	}
	_ = readBody(t, resp)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cassettePath := filepath.Join(dir, "http.json")
	raw, err := os.ReadFile(cassettePath)
	if err != nil {
		t.Fatalf("ReadFile cassette: %v", err)
	}
	var file cassetteFile
	if err := jsonx.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decode cassette: %v", err)
	}
	if len(file.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(file.Entries))
	}
	// 模拟旧磁带：用已移除的旧指纹算法（未脱敏 token=one）替换当前指纹。
	file.Entries[0].Request.Fingerprint = legacyFingerprintForTest679(req, nil)
	updated, err := jsonx.Marshal(file)
	if err != nil {
		t.Fatalf("marshal cassette: %v", err)
	}
	if err := os.WriteFile(cassettePath, updated, 0o600); err != nil {
		t.Fatalf("WriteFile cassette: %v", err)
	}

	reject := &rejectingTransport{}
	replay, err := New(Options{Dir: dir, Mode: ModeReplay, MissPolicy: MissFail, Base: reject})
	if err != nil {
		t.Fatalf("New replay: %v", err)
	}
	defer func() { _ = replay.Close() }()
	_, err = replay.Client("http").Do(mustRequest(t, http.MethodGet, url, "", map[string]string{"X-Keep": "stable"}))
	if !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("legacy fingerprint replay err = %v, want ErrCacheMiss", err)
	}
	if reject.calls.Load() != 0 {
		t.Fatalf("legacy fingerprint miss contacted network: %d", reject.calls.Load())
	}
	if stats := replay.Stats(); stats.Misses != 1 || stats.Replayed != 0 {
		t.Fatalf("stats = %+v, want misses=1 replayed=0", stats)
	}
}
