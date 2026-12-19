package app

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type appFakeS3Object struct {
	data     []byte
	meta     map[string]string
	etag     string
	modified time.Time
}

// appFakeS3 是最小 S3-compatible HTTP 假服务，供 app 层配置/构造集成测试使用。
type appFakeS3 struct {
	server *httptest.Server
	bucket string

	mu       sync.Mutex
	objects  map[string]appFakeS3Object
	requests atomic.Int64
}

func newAppFakeS3(t *testing.T, bucket string) *appFakeS3 {
	t.Helper()
	f := &appFakeS3{bucket: bucket, objects: make(map[string]appFakeS3Object)}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(func() {
		f.server.Close()
		f.server.Client().CloseIdleConnections()
	})
	return f
}

func (f *appFakeS3) requestCount() int64 { return f.requests.Load() }

func (f *appFakeS3) rawObject(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), obj.data...), true
}

func (f *appFakeS3) handle(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=") ||
		r.Header.Get("X-Amz-Date") == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != f.bucket {
		http.Error(w, "no such bucket", http.StatusNotFound)
		return
	}
	var body []byte
	if r.Method == http.MethodPut {
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Amz-Content-Sha256") != hashForAppTest(body) {
			http.Error(w, "content sha mismatch", http.StatusBadRequest)
			return
		}
	} else if r.Header.Get("X-Amz-Content-Sha256") != hashForAppTest(nil) {
		http.Error(w, "content sha mismatch", http.StatusBadRequest)
		return
	}
	if key == "" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "unsupported bucket op", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		meta := make(map[string]string)
		for name, values := range r.Header {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "x-amz-meta-") && len(values) > 0 {
				meta[strings.TrimPrefix(lower, "x-amz-meta-")] = values[0]
			}
		}
		sum := md5.Sum(body)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		f.mu.Lock()
		f.objects[key] = appFakeS3Object{
			data: append([]byte(nil), body...), meta: meta, etag: etag, modified: time.Now().UTC(),
		}
		f.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		f.mu.Lock()
		obj, ok := f.objects[key]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		data := obj.data
		status := http.StatusOK
		if r.Method == http.MethodGet {
			if rangeHeader := r.Header.Get("Range"); strings.HasPrefix(rangeHeader, "bytes=") {
				spec := strings.TrimPrefix(rangeHeader, "bytes=")
				startRaw, endRaw, _ := strings.Cut(spec, "-")
				start, err1 := strconv.Atoi(startRaw)
				end, err2 := strconv.Atoi(endRaw)
				if err1 != nil || err2 != nil || start < 0 || end < start || start >= len(data) {
					http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if end >= len(data) {
					end = len(data) - 1
				}
				data = data[start : end+1]
				status = http.StatusPartialContent
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj.data)))
			}
		} else {
			data = nil
		}
		length := len(data)
		if r.Method == http.MethodHead {
			length = len(obj.data)
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Last-Modified", obj.modified.
			Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(length))
		for name, value := range obj.meta {
			w.Header().Set("X-Amz-Meta-"+name, value)
		}
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case http.MethodDelete:
		f.mu.Lock()
		obj, ok := f.objects[key]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && ifMatch != obj.etag {
			f.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func hashForAppTest(data []byte) string {
	return sha256Sum(data)
}

func objectMediaYAML(endpoint string, extraMedia string, objectStoreExtra string) string {
	return fmt.Sprintf(`version: 1
media:
  backend: object
%s  object_store:
    endpoint: %q
    bucket: media-bucket
    access_key: ACCESS_VALUE
    secret_key: SECRET_VALUE
%saccounts:
  - tenant: default
    platform: onebot
    account: "10001"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
`, extraMedia, endpoint, objectStoreExtra)
}

func parseObjectMediaConfig(t *testing.T, yamlText string) (*Config, error) {
	t.Helper()
	return ParseConfig([]byte(yamlText))
}

func TestMediaConfigObjectBackendDefaultsAndValidation(t *testing.T) {
	cfg, err := parseObjectMediaConfig(t, objectMediaYAML("https://s3.example.com", "", ""))
	if err != nil {
		t.Fatalf("ParseConfig object: %v", err)
	}
	if cfg.Media.BackendKind() != "object" || !cfg.Media.Enabled() {
		t.Fatalf("backend = %q enabled=%t", cfg.Media.BackendKind(), cfg.Media.Enabled())
	}
	if cfg.Media.MaxBytes != 256<<20 || cfg.Media.MaxEntries != 10000 ||
		cfg.Media.TTL != "168h" || cfg.Media.UploadTTL != "24h" || cfg.Media.GCInterval != "1h" {
		t.Fatalf("media defaults = %+v", cfg.Media)
	}
	obj := cfg.Media.ObjectStore
	if obj.Region != "us-east-1" || obj.Prefix != "remilia-media" || obj.Timeout != "30s" ||
		obj.RetryBackoff != "200ms" || obj.MaxBackoff != "5s" || obj.MaxRetries == nil || *obj.MaxRetries != 3 {
		t.Fatalf("object defaults = %+v", obj)
	}

	// 本地后端默认行为保持兼容。
	local, err := parseMediaConfig(t, "media:\n  dir: data/media\n")
	if err != nil {
		t.Fatalf("ParseConfig local: %v", err)
	}
	if local.Media.BackendKind() != "local" || !local.Media.Enabled() {
		t.Fatalf("local backend = %q enabled=%t", local.Media.BackendKind(), local.Media.Enabled())
	}

	// 环境变量 secret 引用展开 + 文件引用/MaxRetries 显式 0。
	t.Setenv("TEST_MEDIA_ACCESS", "ENV_ACCESS_SECRET")
	t.Setenv("TEST_MEDIA_SECRET", "ENV_SECRET_VALUE")
	envYAML := `version: 1
media:
  backend: object
  object_store:
    endpoint: "https://s3.example.com"
    bucket: media-bucket
    access_key: "${TEST_MEDIA_ACCESS}"
    secret_key: "${TEST_MEDIA_SECRET}"
    max_retries: 0
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:0"}
`
	envCfg, err := parseObjectMediaConfig(t, envYAML)
	if err != nil {
		t.Fatalf("ParseConfig env refs: %v", err)
	}
	if envCfg.Media.ObjectStore.AccessKey != "ENV_ACCESS_SECRET" || envCfg.Media.ObjectStore.SecretKey != "ENV_SECRET_VALUE" {
		t.Fatalf("env secret refs not expanded: %+v", envCfg.Media.ObjectStore)
	}
	if envCfg.Media.ObjectStore.MaxRetries == nil || *envCfg.Media.ObjectStore.MaxRetries != 0 {
		t.Fatalf("max_retries 0 not preserved: %+v", envCfg.Media.ObjectStore.MaxRetries)
	}
	settings, err := envCfg.MediaObjectStoreSettings()
	if err != nil || settings.AccessKey != "ENV_ACCESS_SECRET" || settings.SecretKey != "ENV_SECRET_VALUE" {
		t.Fatalf("settings = %+v, %v", settings, err)
	}

	// 文件引用解析（去尾部换行），缺失/空文件报错且不泄露内容。
	dir := t.TempDir()
	accessPath := filepath.Join(dir, "access")
	secretPath := filepath.Join(dir, "secret")
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(accessPath, []byte("FILE_ACCESS\n"), 0o600); err != nil {
		t.Fatalf("WriteFile access: %v", err)
	}
	if err := os.WriteFile(secretPath, []byte("FILE_SECRET\r\n"), 0o600); err != nil {
		t.Fatalf("WriteFile secret: %v", err)
	}
	if err := os.WriteFile(tokenPath, []byte("FILE_TOKEN\n"), 0o600); err != nil {
		t.Fatalf("WriteFile token: %v", err)
	}
	fileYAML := fmt.Sprintf(`version: 1
media:
  backend: object
  object_store:
    endpoint: "https://s3.example.com"
    bucket: media-bucket
    access_key_file: %q
    secret_key_file: %q
    session_token_file: %q
accounts:
  - account: "1"
    onebot: {listen: "127.0.0.1:0"}
`, filepath.ToSlash(accessPath), filepath.ToSlash(secretPath), filepath.ToSlash(tokenPath))
	fileCfg, err := parseObjectMediaConfig(t, fileYAML)
	if err != nil {
		t.Fatalf("ParseConfig file refs: %v", err)
	}
	fileSettings, err := fileCfg.MediaObjectStoreSettings()
	if err != nil {
		t.Fatalf("MediaObjectStoreSettings: %v", err)
	}
	if fileSettings.AccessKey != "FILE_ACCESS" || fileSettings.SecretKey != "FILE_SECRET" || fileSettings.SessionToken != "FILE_TOKEN" {
		t.Fatalf("file secrets = %+v", fileSettings)
	}

	// 缺失/空 secret 文件错误不泄露凭据（错误信息不含内容）。
	missingYAML := strings.ReplaceAll(fileYAML, filepath.ToSlash(accessPath), filepath.ToSlash(filepath.Join(dir, "missing")))
	missingCfg, err := parseObjectMediaConfig(t, missingYAML)
	if err != nil {
		t.Fatalf("ParseConfig missing file should be static-valid: %v", err)
	}
	if _, err := missingCfg.MediaObjectStoreSettings(); err == nil || strings.Contains(err.Error(), "FILE_ACCESS") {
		t.Fatalf("missing secret file error = %v", err)
	}
	emptyPath := filepath.Join(dir, "empty")
	if err := os.WriteFile(emptyPath, []byte("\n"), 0o600); err != nil {
		t.Fatalf("WriteFile empty: %v", err)
	}
	emptyCfg, err := parseObjectMediaConfig(t, strings.ReplaceAll(fileYAML, filepath.ToSlash(accessPath), filepath.ToSlash(emptyPath)))
	if err != nil {
		t.Fatalf("ParseConfig empty file should be static-valid: %v", err)
	}
	if _, err := emptyCfg.MediaObjectStoreSettings(); err == nil || !strings.Contains(err.Error(), "access_key_file is empty") {
		t.Fatalf("empty secret file error = %v", err)
	}

	// 各类静态校验失败均安全且不泄露 endpoint/secret。
	badCases := []struct {
		name string
		yaml string
		want string
	}{
		{"unsupported backend", strings.Replace(objectMediaYAML("https://s3.example.com", "", ""), "backend: object", "backend: cloud", 1), "unsupported media.backend"},
		{"missing endpoint", strings.Replace(objectMediaYAML("https://s3.example.com", "", ""), `endpoint: "https://s3.example.com"`, `endpoint: ""`, 1), "endpoint is required"},
		{"missing bucket", strings.Replace(objectMediaYAML("https://s3.example.com", "", ""), "bucket: media-bucket", `bucket: ""`, 1), "bucket is required"},
		{"missing access", strings.Replace(objectMediaYAML("https://s3.example.com", "", ""), "access_key: ACCESS_VALUE", `access_key: ""`, 1), "access_key"},
		{"missing secret", strings.Replace(objectMediaYAML("https://s3.example.com", "", ""), "secret_key: SECRET_VALUE", `secret_key: ""`, 1), "secret_key"},
		{"http non-loopback", objectMediaYAML("http://s3.example.com", "", ""), "requires https"},
		{"endpoint userinfo", objectMediaYAML("https://user:pass@s3.example.com", "", ""), "must not embed credentials"},
		{"local with object store", "version: 1\nmedia:\n  backend: local\n  dir: data/media\n  object_store:\n    endpoint: https://s3.example.com\naccounts:\n  - account: \"1\"\n    onebot: {listen: \"127.0.0.1:0\"}\n", "requires media.backend: object"},
		{"mutual access ref", objectMediaYAML("https://s3.example.com", "", "    access_key_file: /tmp/access\n"), "mutually exclusive"},
		{"bad timeout", objectMediaYAML("https://s3.example.com", "", "    timeout: nope\n"), "media.object_store.timeout"},
		{"zero timeout", objectMediaYAML("https://s3.example.com", "", "    timeout: 0s\n"), "timeout must be > 0"},
		{"bad backoff", objectMediaYAML("https://s3.example.com", "", "    retry_backoff: -1s\n"), "retry_backoff"},
		{"bad max backoff", objectMediaYAML("https://s3.example.com", "", "    max_backoff: nope\n"), "max_backoff"},
		{"bad retries", objectMediaYAML("https://s3.example.com", "", "    max_retries: 11\n"), "max_retries"},
		{"unknown option", objectMediaYAML("https://s3.example.com", "", "    endpoint_url: https://other\n"), "endpoint_url"},
		{"bad prefix", objectMediaYAML("https://s3.example.com", "", "    prefix: ../escape\n"), "prefix"},
		{"session mutual", objectMediaYAML("https://s3.example.com", "", "    session_token: SESSION_TOKEN_VALUE\n    session_token_file: /tmp/t\n"), "mutually exclusive"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseObjectMediaConfig(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig = %v, want %q", err, tc.want)
			}
			for _, secret := range []string{"ACCESS_VALUE", "SECRET_VALUE", "SESSION_TOKEN_VALUE", "https://s3.example.com", "http://s3.example.com", "user:pass"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("validation error leaked %q: %v", secret, err)
				}
			}
		})
	}

	// loopback http 与显式 allow_insecure_http 允许。
	if _, err := parseObjectMediaConfig(t, objectMediaYAML("http://127.0.0.1:9000", "", "")); err != nil {
		t.Fatalf("loopback http rejected: %v", err)
	}
	if _, err := parseObjectMediaConfig(t, objectMediaYAML("http://s3.internal:9000", "", "    allow_insecure_http: true\n")); err != nil {
		t.Fatalf("allow_insecure_http rejected: %v", err)
	}
}

func TestBuildMediaObjectBackendNoNetworkAndSharedState(t *testing.T) {
	ctx := context.Background()
	f := newAppFakeS3(t, "media-bucket")
	yamlText := objectMediaYAML(f.server.URL, "  max_bytes: 1048576\n  max_entries: 100\n  ttl: 1h\n  upload_ttl: 1h\n  gc_interval: 1h\n", "")
	cfg, err := parseObjectMediaConfig(t, yamlText)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if f.requestCount() != 0 {
		t.Fatalf("ParseConfig performed network request")
	}
	cacheA, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia A: %v", err)
	}
	if f.requestCount() != 0 {
		t.Fatalf("BuildMedia performed %d network requests at startup", f.requestCount())
	}
	cacheB, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia B: %v", err)
	}
	if f.requestCount() != 0 {
		t.Fatalf("second BuildMedia performed network requests")
	}

	data := []byte("shared object media bytes")
	ref, err := cacheA.Store.Put(ctx, data, media.Meta{MIME: "image/png", Name: "a.png"})
	if err != nil {
		t.Fatalf("Put A: %v", err)
	}
	got, err := cacheB.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get B = %q, %v", got, err)
	}
	if err := cacheA.Uploads.Remember("satori", "acct", ref.Hash, "media-123"); err != nil {
		t.Fatalf("Remember A: %v", err)
	}
	if entry, ok := cacheB.Uploads.Lookup("satori", "acct", ref.Hash); !ok || entry.MediaID != "media-123" {
		t.Fatalf("Lookup B = %+v, %v", entry, ok)
	}
	adapter := &fakeAppUploader{}
	uploader := cacheB.Uploader(adapter)
	id, err := uploader.Upload(ctx, "satori", "acct", transport.Media{Hash: ref.Hash})
	if err != nil || id != "media-123" || adapter.calls.Load() != 0 {
		t.Fatalf("uploader reuse = %q, %v, calls=%d", id, err, adapter.calls.Load())
	}
	if stats := cacheB.Stats(); stats.Backend != "object" {
		t.Fatalf("stats backend = %q", stats.Backend)
	}
	// 幂等 Close。
	if err := cacheA.Close(); err != nil {
		t.Fatalf("Close A: %v", err)
	}
	if err := cacheA.Close(); err != nil {
		t.Fatalf("second Close A: %v", err)
	}
	// 重启/新实例仍可读取内容与上传映射。
	cacheC, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia C: %v", err)
	}
	got, err = cacheC.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get C = %q, %v", got, err)
	}
	if entry, ok := cacheC.Uploads.Lookup("satori", "acct", ref.Hash); !ok || entry.MediaID != "media-123" {
		t.Fatalf("Lookup C = %+v, %v", entry, ok)
	}
	_ = cacheB.Close()
	_ = cacheC.Close()
}

func TestBuildMediaObjectBackendEncryptionAndErrors(t *testing.T) {
	ctx := context.Background()
	f := newAppFakeS3(t, "media-bucket")
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	yamlText := objectMediaYAML(f.server.URL, "  max_bytes: 1048576\n  ttl: 1h\n  encrypt_key: "+key+"\n", "")
	cfg, err := parseObjectMediaConfig(t, yamlText)
	if err != nil {
		t.Fatalf("ParseConfig encrypted: %v", err)
	}
	enc, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia encrypted: %v", err)
	}
	plain := []byte("secret enqueue bytes")
	ref, err := enc.Store.Put(ctx, plain, media.Meta{MIME: "image/png"})
	if err != nil {
		t.Fatalf("Put encrypted: %v", err)
	}
	raw, ok := f.rawObject("remilia-media/records/" + ref.Hash[:2] + "/" + ref.Hash[2:4] + "/" + ref.Hash)
	if !ok {
		t.Fatal("encrypted record missing in fake S3")
	}
	if bytes.Contains(raw, plain) {
		t.Fatal("plaintext leaked into object store record")
	}
	got, err := enc.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Get encrypted = %q, %v", got, err)
	}
	_ = enc.Close()
	plainCfg, err := parseObjectMediaConfig(t, objectMediaYAML(f.server.URL, "  max_bytes: 1048576\n  ttl: 1h\n", ""))
	if err != nil {
		t.Fatalf("ParseConfig plain: %v", err)
	}
	noKey, err := BuildMedia(plainCfg)
	if err != nil {
		t.Fatalf("BuildMedia plain: %v", err)
	}
	if _, err := noKey.Store.Get(ctx, ref); !errors.Is(err, media.ErrNoKey) {
		t.Fatalf("Get without key = %v, want ErrNoKey", err)
	}
	_ = noKey.Close()

	// 启动失败信息不泄露凭据。
	badCfg, err := parseObjectMediaConfig(t, strings.ReplaceAll(objectMediaYAML("https://s3.example.com", "", ""), "access_key: ACCESS_VALUE", "access_key_file: /definitely/missing/secret\n"))
	if err != nil {
		t.Fatalf("ParseConfig file ref: %v", err)
	}
	_, err = BuildMedia(badCfg)
	if err == nil || strings.Contains(err.Error(), "SECRET_VALUE") || strings.Contains(err.Error(), "s3.example.com") {
		t.Fatalf("BuildMedia missing secret error = %v", err)
	}
}

func TestMediaObjectEndpointConfigDiffRedacted(t *testing.T) {
	prev := []byte("version: 1\nmedia:\n  backend: object\n  object_store:\n    endpoint: https://old-secret.example.com\n    bucket: media\n")
	next := []byte("version: 1\nmedia:\n  backend: object\n  object_store:\n    endpoint: https://new-secret.example.com\n    bucket: media\n")
	changes := ConfigYAMLDiff(prev, next)
	found := false
	for _, change := range changes {
		if change.Path != "media.object_store.endpoint" {
			continue
		}
		found = true
		if !change.Redacted || change.Previous == "https://old-secret.example.com" || change.Current == "https://new-secret.example.com" {
			t.Fatalf("endpoint diff not redacted: %+v", change)
		}
		if strings.Contains(change.Previous+change.Current, "secret.example.com") {
			t.Fatalf("endpoint leaked in diff: %+v", change)
		}
	}
	if !found {
		t.Fatalf("media.object_store.endpoint change missing: %+v", changes)
	}
}

func TestMediaObjectConfigSecretRedaction(t *testing.T) {
	cfg, err := parseObjectMediaConfig(t, objectMediaYAML("https://s3.example.com", "", ""))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	secrets := CollectConfigSecrets(cfg)
	for _, want := range []string{"ACCESS_VALUE", "SECRET_VALUE"} {
		found := slices.Contains(secrets, want)
		if !found {
			t.Fatalf("CollectConfigSecrets missing %q: %v", want, secrets)
		}
	}
	if redacted := RedactSecrets("access=ACCESS_VALUE secret=SECRET_VALUE", secrets); strings.Contains(redacted, "ACCESS_VALUE") || strings.Contains(redacted, "SECRET_VALUE") {
		t.Fatalf("RedactSecrets leaked: %s", redacted)
	}
}

type fakeAppUploader struct {
	calls atomic.Int64
}

func (f *fakeAppUploader) UploadMedia(context.Context, transport.Media) (string, error) {
	f.calls.Add(1)
	return "uploaded", nil
}

// sha256Sum 保留在文件末尾，避免在测试中引入与生产包同名的内部工具。
func sha256Sum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
