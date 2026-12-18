package control

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

// failingPutStore 模拟持久化介质写入失败：Get 永远未命中。
type failingPutStore struct {
	gets atomic.Int32
	puts atomic.Int32
}

func (f *failingPutStore) Get(string) (IdempotencyRecord, bool) {
	f.gets.Add(1)
	return IdempotencyRecord{}, false
}

func (f *failingPutStore) Put(IdempotencyRecord) error {
	f.puts.Add(1)
	return errors.New("disk full")
}

// TestMutationIdempotencyPersistFailurePreservesBusinessResult 覆盖 #394：
// 幂等存储写入失败不改变已完成的业务响应，但审计必须记录持久化错误。
func TestMutationIdempotencyPersistFailurePreservesBusinessResult(t *testing.T) {
	store := &failingPutStore{}
	var (
		calls  atomic.Int32
		mu     sync.Mutex
		audits []AuditEvent
	)
	cfg := writeTestConfig()
	cfg.Idempotency = store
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
	spec := requestSpec{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: map[string]string{HeaderIdempotencyKey: "persist-fail"},
	}
	first := do(t, spec)
	if first.Status != http.StatusOK {
		t.Fatalf("persist failure changed status: %d %s", first.Status, first.Body)
	}
	resp := decodeMutation(t, first.Body)
	if resp.Plugin == nil || resp.Plugin.Name != "ping" || !resp.Plugin.Enabled {
		t.Fatalf("persist failure changed response payload: %+v", resp)
	}
	if first.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("persist failure must not mark response as replayed: %v", first.Header)
	}
	mu.Lock()
	if len(audits) != 1 {
		mu.Unlock()
		t.Fatalf("audit events = %d, want 1", len(audits))
	}
	audit := audits[0]
	mu.Unlock()
	if audit.Result != AuditResultSuccess || audit.Status != http.StatusOK ||
		audit.IdempotencyKey != "persist-fail" ||
		!strings.Contains(audit.Error, "persist idempotency record: disk full") {
		t.Fatalf("persist failure audit = %+v", audit)
	}
	if got := store.puts.Load(); got != 1 {
		t.Fatalf("Put calls = %d, want 1", got)
	}

	// 写失败即未缓存：同一个 key 重试必须重新执行业务回调。
	second := do(t, spec)
	if second.Status != http.StatusOK || second.Header.Get(HeaderIdempotent) != "" {
		t.Fatalf("retry after persist failure = %d headers=%v", second.Status, second.Header)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("callback calls = %d, want 2", got)
	}
}

// TestFileIdempotencyStoreCorruptSchemaAndKeyBackfill 覆盖非对象 JSON、非法时间字段、
// 记录缺少 key 时的回填，以及父路径被文件占用时的打开错误。
func TestFileIdempotencyStoreCorruptSchemaAndKeyBackfill(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"records-array": `{"version":1,"records":[]}`,
		"bad-time":      `{"version":1,"records":{"k":{"key":"k","created_at":"not-a-time"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if _, err := OpenFileIdempotencyStore(path, time.Hour); err == nil || !strings.Contains(err.Error(), "decode idempotency store") {
				t.Fatalf("Open corrupt schema = %v, want decode error", err)
			}
		})
	}

	backfillPath := filepath.Join(dir, "backfill.json")
	raw := `{"version":1,"records":{"stored-key":{"request_hash":"rh","status":201,"body":"{\"ok\":true}","body_hash":"bh","created_at":"2099-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(backfillPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile backfill: %v", err)
	}
	store, err := OpenFileIdempotencyStore(backfillPath, time.Hour)
	if err != nil {
		t.Fatalf("Open backfill: %v", err)
	}
	record, found := store.Get("stored-key")
	if !found || record.Key != "stored-key" || record.Status != 201 || record.Body != `{"ok":true}` {
		t.Fatalf("backfilled record = %+v found=%t", record, found)
	}

	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := OpenFileIdempotencyStore(filepath.Join(blocker, "idempotency.json"), time.Hour); err == nil ||
		!strings.Contains(err.Error(), "control:") || !strings.Contains(err.Error(), "idempotency") {
		t.Fatalf("blocked parent Open = %v, want wrapped control idempotency context error", err)
	}
}

// TestFileIdempotencyStorePutFailureAfterDirBlocked 覆盖索引落盘目录不可用时的错误包装。
func TestFileIdempotencyStorePutFailureAfterDirBlocked(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "store")
	path := filepath.Join(dir, "idempotency.json")
	store, err := OpenFileIdempotencyStore(path, time.Hour)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.WriteFile(dir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	err = store.Put(IdempotencyRecord{Key: "k", Status: http.StatusOK, Body: `{}`, CreatedAt: time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)})
	if err == nil || !strings.Contains(err.Error(), "control: idempotency dir") {
		t.Fatalf("Put with blocked dir = %v, want idempotency dir error", err)
	}
}

// TestMemoryIdempotencyStoreExactTTLBoundaryAndPrune 覆盖 TTL 恰好到期即过期以及
// Put 时清理过期记录的边界。
func TestMemoryIdempotencyStoreExactTTLBoundaryAndPrune(t *testing.T) {
	base := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	now := base
	store := newMemoryIdempotencyStore(time.Minute, func() time.Time { return now })
	first := IdempotencyRecord{Key: "edge", Status: http.StatusOK, Body: `{}`, CreatedAt: base}
	if err := store.Put(first); err != nil {
		t.Fatalf("Put first: %v", err)
	}
	now = base.Add(time.Minute - time.Nanosecond)
	if _, ok := store.Get("edge"); !ok {
		t.Fatal("record expired before TTL boundary")
	}
	now = base.Add(time.Minute)
	if _, ok := store.Get("edge"); ok {
		t.Fatal("record must expire exactly at TTL boundary")
	}

	if err := store.Put(IdempotencyRecord{Key: "old", Status: http.StatusOK, CreatedAt: base}); err != nil {
		t.Fatalf("Put old: %v", err)
	}
	if err := store.Put(IdempotencyRecord{Key: "fresh", Status: http.StatusOK, CreatedAt: base}); err != nil {
		t.Fatalf("Put fresh: %v", err)
	}
	now = base.Add(time.Minute + time.Second)
	if err := store.Put(IdempotencyRecord{Key: "newest", Status: http.StatusOK, CreatedAt: now}); err != nil {
		t.Fatalf("Put newest: %v", err)
	}
	if _, ok := store.Get("old"); ok {
		t.Fatal("expired record old survived Put prune")
	}
	if _, ok := store.Get("fresh"); ok {
		t.Fatal("expired record fresh must not be returned")
	}
	if _, ok := store.Get("newest"); !ok {
		t.Fatal("fresh record newest missing after Put prune")
	}
}
