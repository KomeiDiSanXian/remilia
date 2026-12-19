package media

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeS3Object struct {
	data     []byte
	meta     map[string]string
	etag     string
	modified time.Time
}

type fakeS3Request struct {
	Method  string
	Path    string
	Query   string
	Headers http.Header
}

// fakeS3 是内存 S3-compatible HTTP 测试服务器（#432），支持条件删除、Range、
// 分页 ListObjectsV2、元数据头、故障注入与确定性同步钩子。
type fakeS3 struct {
	server *httptest.Server
	bucket string

	mu       sync.Mutex
	objects  map[string]fakeS3Object
	requests []fakeS3Request
	now      func() time.Time

	expectedAccessKey string
	intercept         func(method, key string, r *http.Request) (status int, handled bool)
	beforeStorePut    func(key string) int
	afterStorePut     func(key string)
	beforeDelete      func(key string)
	corrupt           map[string][]byte
}

func newFakeS3(t *testing.T, bucket string) *fakeS3 {
	t.Helper()
	f := &fakeS3{
		bucket:            bucket,
		objects:           make(map[string]fakeS3Object),
		now:               time.Now,
		expectedAccessKey: "test-access-key",
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(func() {
		f.server.Close()
		f.server.Client().CloseIdleConnections()
	})
	return f
}

func (f *fakeS3) objectConfig(prefix string) *ObjectStoreConfig {
	return &ObjectStoreConfig{
		Endpoint:     f.server.URL,
		Bucket:       f.bucket,
		Region:       "us-east-1",
		Prefix:       prefix,
		AccessKey:    "test-access-key",
		SecretKey:    "test-secret-key",
		Timeout:      5 * time.Second,
		MaxRetries:   0,
		RetryBackoff: time.Millisecond,
		MaxBackoff:   2 * time.Millisecond,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	}
}

func (f *fakeS3) handle(w http.ResponseWriter, r *http.Request) {
	reqCopy := fakeS3Request{
		Method:  r.Method,
		Path:    r.URL.Path,
		Query:   r.URL.RawQuery,
		Headers: r.Header.Clone(),
	}
	f.mu.Lock()
	f.requests = append(f.requests, reqCopy)
	f.mu.Unlock()

	if !f.authorized(r) {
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
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Amz-Content-Sha256") != sha256Hex(body) {
			http.Error(w, "content sha mismatch", http.StatusBadRequest)
			return
		}
	} else if r.Header.Get("X-Amz-Content-Sha256") != sha256Hex(nil) {
		http.Error(w, "content sha mismatch", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	intercept := f.intercept
	f.mu.Unlock()
	if intercept != nil {
		if status, handled := intercept(r.Method, key, r); handled {
			w.WriteHeader(status)
			return
		}
	}

	if key == "" {
		f.handleBucket(w, r)
		return
	}
	f.handleObject(w, r, key, body)
}

func (f *fakeS3) authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=") {
		return false
	}
	if f.expectedAccessKey != "" && !strings.Contains(auth, "Credential="+f.expectedAccessKey+"/") {
		return false
	}
	if r.Header.Get("X-Amz-Date") == "" {
		return false
	}
	return strings.Contains(auth, "SignedHeaders=") && strings.Contains(auth, "Signature=")
}

func (f *fakeS3) handleBucket(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodGet || r.URL.Query().Get("list-type") != "2" {
		http.Error(w, "unsupported bucket operation", http.StatusBadRequest)
		return
	}
	prefix := r.URL.Query().Get("prefix")
	offset, _ := strconv.Atoi(r.URL.Query().Get("continuation-token"))
	maxKeys, err := strconv.Atoi(r.URL.Query().Get("max-keys"))
	if err != nil || maxKeys <= 0 {
		maxKeys = 1000
	}

	f.mu.Lock()
	keys := make([]string, 0, len(f.objects))
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if offset < 0 {
		offset = 0
	}
	if offset > len(keys) {
		offset = len(keys)
	}
	end := min(offset+maxKeys, len(keys))
	items := make([]fakeListContent, 0, end-offset)
	for _, key := range keys[offset:end] {
		obj := f.objects[key]
		items = append(items, fakeListContent{
			Key:          key,
			Size:         int64(len(obj.data)),
			LastModified: obj.modified.UTC().Format(time.RFC3339),
			ETag:         obj.etag,
		})
	}
	truncated := end < len(keys)
	f.mu.Unlock()

	result := fakeListBucketResult{
		XMLNS:                 "http://s3.amazonaws.com/doc/2006-03-01/",
		IsTruncated:           truncated,
		Contents:              items,
		NextContinuationToken: "",
	}
	if truncated {
		result.NextContinuationToken = strconv.Itoa(end)
	}
	raw, _ := xml.Marshal(result)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write(append([]byte(xml.Header), raw...))
}

type fakeListBucketResult struct {
	XMLName               xml.Name          `xml:"ListBucketResult"`
	XMLNS                 string            `xml:"xmlns,attr,omitempty"`
	IsTruncated           bool              `xml:"IsTruncated"`
	NextContinuationToken string            `xml:"NextContinuationToken,omitempty"`
	Contents              []fakeListContent `xml:"Contents"`
}

type fakeListContent struct {
	Key          string `xml:"Key"`
	Size         int64  `xml:"Size"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
}

func (f *fakeS3) handleObject(w http.ResponseWriter, r *http.Request, key string, body []byte) {
	switch r.Method {
	case http.MethodPut:
		f.mu.Lock()
		beforeStore := f.beforeStorePut
		ifMatch := r.Header.Get("If-Match")
		if ifMatch != "" {
			existing, ok := f.objects[key]
			if !ok || existing.etag != ifMatch {
				f.mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		f.mu.Unlock()
		if beforeStore != nil {
			if status := beforeStore(key); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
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
		f.objects[key] = fakeS3Object{
			data:     append([]byte(nil), body...),
			meta:     meta,
			etag:     etag,
			modified: f.now().UTC(),
		}
		afterStore := f.afterStorePut
		f.mu.Unlock()
		if afterStore != nil {
			afterStore(key)
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)

	case http.MethodGet, http.MethodHead:
		f.mu.Lock()
		obj, ok := f.objects[key]
		corrupt, hasCorrupt := f.corrupt[key]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		data := obj.data
		if hasCorrupt {
			data = corrupt
		}
		status := http.StatusOK
		start, end := int64(0), int64(len(data)-1)
		if r.Method == http.MethodGet {
			if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
				parsedStart, parsedEnd, ok := parseFakeRange(rangeHeader, int64(len(data)))
				if !ok {
					http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
					return
				}
				start, end = parsedStart, parsedEnd
				status = http.StatusPartialContent
				data = data[start : end+1]
				w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.Itoa(len(obj.data)))
			}
		} else {
			start, end = 0, -1
			data = nil
		}
		_ = start
		_ = end
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Last-Modified", obj.modified.UTC().Format(http.TimeFormat))
		contentLength := len(data)
		if r.Method == http.MethodHead {
			contentLength = len(obj.data)
		}
		w.Header().Set("Content-Length", strconv.Itoa(contentLength))
		for name, value := range obj.meta {
			w.Header().Set("X-Amz-Meta-"+name, value)
		}
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}

	case http.MethodDelete:
		f.mu.Lock()
		beforeDelete := f.beforeDelete
		f.mu.Unlock()
		if beforeDelete != nil {
			beforeDelete(key)
		}
		ifMatch := r.Header.Get("If-Match")
		f.mu.Lock()
		obj, ok := f.objects[key]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if ifMatch != "" && obj.etag != ifMatch {
			f.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func parseFakeRange(header string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(header, "bytes=") || size <= 0 {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(header, "bytes=")
	startRaw, endRaw, ok := strings.Cut(spec, "-")
	if !ok || startRaw == "" {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(startRaw, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if endRaw != "" {
		parsed, err := strconv.ParseInt(endRaw, 10, 64)
		if err != nil || parsed < start {
			return 0, 0, false
		}
		if parsed < end {
			end = parsed
		}
	}
	return start, end, true
}

func (f *fakeS3) requestSnapshot() []fakeS3Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeS3Request, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *fakeS3) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeS3) rawPut(key string, data []byte, meta map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if meta == nil {
		meta = map[string]string{}
	}
	sum := md5.Sum(data)
	f.objects[key] = fakeS3Object{
		data:     append([]byte(nil), data...),
		meta:     meta,
		etag:     `"` + hex.EncodeToString(sum[:]) + `"`,
		modified: f.now().UTC(),
	}
}

func (f *fakeS3) rawObject(key string) (fakeS3Object, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return fakeS3Object{}, false
	}
	obj.data = append([]byte(nil), obj.data...)
	obj.meta = cloneStringMap(obj.meta)
	return obj, true
}

func (f *fakeS3) rawDelete(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
}

func (f *fakeS3) setCorrupt(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corrupt == nil {
		f.corrupt = make(map[string][]byte)
	}
	f.corrupt[key] = append([]byte(nil), data...)
}

func (f *fakeS3) clearCorrupt(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.corrupt, key)
}

func (f *fakeS3) setIntercept(fn func(method, key string, r *http.Request) (int, bool)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intercept = fn
}

func (f *fakeS3) setBeforeStorePut(fn func(key string) int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beforeStorePut = fn
}

func (f *fakeS3) setBeforeDelete(fn func(key string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beforeDelete = fn
}

func (f *fakeS3) setNow(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

func (f *fakeS3) rawKeys(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func (f *fakeS3) rawCount(prefix string) int {
	return len(f.rawKeys(prefix))
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}
