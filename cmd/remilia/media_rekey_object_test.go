package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
)

type cliFakeS3Object struct {
	data     []byte
	meta     map[string]string
	etag     string
	modified time.Time
}

type cliFakeS3 struct {
	server *httptest.Server
	bucket string
	mu     sync.Mutex
	objs   map[string]cliFakeS3Object
}

func newCLIFakeS3(t *testing.T, bucket string) *cliFakeS3 {
	t.Helper()
	f := &cliFakeS3{bucket: bucket, objs: make(map[string]cliFakeS3Object)}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(func() {
		f.server.Close()
		f.server.Client().CloseIdleConnections()
	})
	return f
}

func cliS3SHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (f *cliFakeS3) rawObject(key string) (cliFakeS3Object, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objs[key]
	if !ok {
		return cliFakeS3Object{}, false
	}
	obj.data = append([]byte(nil), obj.data...)
	return obj, true
}

func (f *cliFakeS3) handle(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=") || r.Header.Get("X-Amz-Date") == "" {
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
		if r.Header.Get("X-Amz-Content-Sha256") != cliS3SHA(body) {
			http.Error(w, "content sha mismatch", http.StatusBadRequest)
			return
		}
	} else if r.Header.Get("X-Amz-Content-Sha256") != cliS3SHA(nil) {
		http.Error(w, "content sha mismatch", http.StatusBadRequest)
		return
	}
	if key == "" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			f.handleList(w, r)
			return
		}
		http.Error(w, "unsupported bucket op", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		ifMatch := r.Header.Get("If-Match")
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
		if ifMatch != "" {
			existing, ok := f.objs[key]
			if !ok || existing.etag != ifMatch {
				f.mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		f.objs[key] = cliFakeS3Object{data: append([]byte(nil), body...), meta: meta, etag: etag, modified: time.Now().UTC()}
		f.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		f.mu.Lock()
		obj, ok := f.objs[key]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		data := obj.data
		status := http.StatusOK
		if r.Method == http.MethodGet {
			if rangeHeader, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
				startRaw, endRaw, ok := strings.Cut(rangeHeader, "-")
				start, err1 := strconv.Atoi(startRaw)
				end, err2 := strconv.Atoi(endRaw)
				if !ok || err1 != nil || err2 != nil || start < 0 || end < start || start >= len(data) {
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
		w.Header().Set("Last-Modified", obj.modified.UTC().Format(http.TimeFormat))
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
		obj, ok := f.objs[key]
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
		delete(f.objs, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *cliFakeS3) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	offset, _ := strconv.Atoi(r.URL.Query().Get("continuation-token"))
	maxKeys, _ := strconv.Atoi(r.URL.Query().Get("max-keys"))
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	f.mu.Lock()
	keys := make([]string, 0, len(f.objs))
	for key := range f.objs {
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
	type content struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int    `xml:"Size"`
	}
	type result struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		XMLNS                 string    `xml:"xmlns,attr,omitempty"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
		Contents              []content `xml:"Contents"`
	}
	out := result{XMLNS: "http://s3.amazonaws.com/doc/2006-03-01/", IsTruncated: end < len(keys)}
	if out.IsTruncated {
		out.NextContinuationToken = strconv.Itoa(end)
	}
	for _, key := range keys[offset:end] {
		obj := f.objs[key]
		out.Contents = append(out.Contents, content{
			Key: key, LastModified: obj.modified.UTC().Format(time.RFC3339), ETag: obj.etag, Size: len(obj.data),
		})
	}
	f.mu.Unlock()
	raw, _ := xml.Marshal(out)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write(append([]byte(xml.Header), raw...))
}

func mediaRekeyObjectConfigYAML(root, endpoint, mediaExtra string) string {
	return `version: 1
node: {id: media-rekey-object}
state: {backend: memory}
ha:
  mode: process
  profile: standard
  lease: {backend: memory}
  spool: {backend: wal}
  outbox: {backend: file}
media:
  backend: object
  max_bytes: 1048576
  max_entries: 100
  ttl: 24h
  upload_ttl: 24h
  gc_interval: 1h
` + mediaExtra + `  object_store:
    endpoint: "` + endpoint + `"
    bucket: media-bucket
    region: us-east-1
    prefix: rekey-cli
    access_key: CLI_ACCESS
    secret_key: CLI_SECRET
    max_retries: 0
accounts:
  - tenant: t
    platform: onebot
    account: "1"
    onebot: {mode: reverse, listen: "127.0.0.1:0"}
    spool_dir: ` + filepath.ToSlash(filepath.Join(root, "spool")) + `
    outbox_dir: ` + filepath.ToSlash(filepath.Join(root, "outbox")) + `
    state_dir: ` + filepath.ToSlash(filepath.Join(root, "state")) + `
`
}

// TestRemiliaMediaRekeyCLIObjectBackendFake583 验证 CLI 在 object 后端 fake S3
// 上的 dry-run/apply/幂等与服务手册 doctor --online 旧 key 计数。
func TestRemiliaMediaRekeyCLIObjectBackendFake583(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	f := newCLIFakeS3(t, "media-bucket")
	oldKey := rekeyTestKey(71)
	newKey := rekeyTestKey(72)

	legacyPath := writeConfig(t, mediaRekeyObjectConfigYAML(root, f.server.URL, "  encrypt_key: "+oldKey+"\n"))
	legacyCfg, err := app.LoadConfig(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfig object legacy: %v", err)
	}
	legacyCache, err := app.BuildMedia(legacyCfg)
	if err != nil {
		t.Fatalf("BuildMedia object legacy: %v", err)
	}
	data := []byte("object backend legacy media 583")
	ref, err := legacyCache.Store.Put(ctx, data, media.Meta{MIME: "image/png", Name: "obj.png", SourceKey: "in:obj"})
	if err != nil {
		t.Fatalf("Put object: %v", err)
	}
	if err := legacyCache.Uploads.Remember("satori", "acct", ref.Hash, "object-upload-id"); err != nil {
		t.Fatalf("Remember upload: %v", err)
	}
	if err := legacyCache.Close(); err != nil {
		t.Fatalf("Close seed: %v", err)
	}

	rotatedPath := writeConfig(t, mediaRekeyObjectConfigYAML(root, f.server.URL, "  encrypt_key: "+oldKey+`
  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`))

	// doctor --online 扫描 object 后端并报告旧 key 对象。
	var docOut, docErr bytes.Buffer
	if code := runDoctorCommand([]string{"--config", rotatedPath, "--json", "--online"}, &docOut, &docErr); code != 1 {
		t.Fatalf("object doctor before rekey exit=%d out=%s err=%s", code, docOut.String(), docErr.String())
	}
	if !strings.Contains(docOut.String(), "old-key") {
		t.Fatalf("object doctor before rekey missing old-key message: %s", docOut.String())
	}
	for _, secret := range []string{oldKey, newKey} {
		if strings.Contains(docOut.String(), secret) || strings.Contains(docErr.String(), secret) {
			t.Fatal("object doctor leaked key material")
		}
	}

	// dry-run 不改写 object。
	rawBefore, ok := f.rawObject("rekey-cli/records/" + ref.Hash[:2] + "/" + ref.Hash[2:4] + "/" + ref.Hash)
	if !ok {
		t.Fatal("object record missing in fake S3")
	}
	code, out, errOut := runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--backend", "object", "--dry-run", "--json", "--offline")
	if code != 0 {
		t.Fatalf("object dry-run exit=%d err=%s", code, errOut)
	}
	var dry media.RekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(out)), &dry); err != nil {
		t.Fatalf("decode object dry-run: %v\n%s", err, out)
	}
	if dry.Backend != "object" || !dry.DryRun || dry.Migrated != 1 || dry.LegacyMigrated != 1 || dry.OldKeyObjects != 1 {
		t.Fatalf("object dry-run report = %+v", dry)
	}
	rawAfterDry, _ := f.rawObject("rekey-cli/records/" + ref.Hash[:2] + "/" + ref.Hash[2:4] + "/" + ref.Hash)
	if !bytes.Equal(rawBefore.data, rawAfterDry.data) {
		t.Fatal("object dry-run modified record")
	}

	// apply。
	code, out, errOut = runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--backend", "object", "--offline")
	if code != 0 {
		t.Fatalf("object apply exit=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, "backend=object") || !strings.Contains(out, "legacy_migrated=1") || !strings.Contains(out, "old_key_objects=0") {
		t.Fatalf("object apply output = %s", out)
	}

	// 仅 active key 配置读取对象与上传映射。
	activePath := writeConfig(t, mediaRekeyObjectConfigYAML(root, f.server.URL, `  encryption:
    active_key_id: k2
    keys:
      - id: k2
        key: `+newKey+`
`))
	activeCfg, err := app.LoadConfig(activePath)
	if err != nil {
		t.Fatalf("LoadConfig active-only: %v", err)
	}
	activeCache, err := app.BuildMedia(activeCfg)
	if err != nil {
		t.Fatalf("BuildMedia active-only: %v", err)
	}
	defer activeCache.Close()
	if got, err := activeCache.Store.Get(ctx, ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("object active-only Get = %q, %v", got, err)
	}
	if entry, ok := activeCache.Uploads.Lookup("satori", "acct", ref.Hash); !ok || entry.MediaID != "object-upload-id" {
		t.Fatalf("object upload mapping lost: %+v, %v", entry, ok)
	}

	// 幂等重跑。
	code, out, errOut = runMediaRekeyCLI(t, ctx, "rekey", "--config", rotatedPath, "--backend", "object", "--json", "--offline")
	if code != 0 {
		t.Fatalf("object rerun exit=%d err=%s", code, errOut)
	}
	var rerun media.RekeyReport
	if err := jsonx.Unmarshal([]byte(strings.TrimSpace(out)), &rerun); err != nil {
		t.Fatalf("decode rerun: %v", err)
	}
	if rerun.Migrated != 0 || rerun.AlreadyActive != 1 {
		t.Fatalf("object rerun report = %+v", rerun)
	}

	// rekey 后 doctor --online 应通过并报告 old_key_objects=0。
	docOut.Reset()
	docErr.Reset()
	if code := runDoctorCommand([]string{"--config", rotatedPath, "--json", "--online"}, &docOut, &docErr); code != 0 {
		t.Fatalf("object doctor after rekey exit=%d out=%s err=%s", code, docOut.String(), docErr.String())
	}
	if !strings.Contains(docOut.String(), `"old_key_objects":0`) {
		t.Fatalf("object doctor after rekey missing zero old-key count: %s", docOut.String())
	}
}
