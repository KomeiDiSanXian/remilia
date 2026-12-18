package media

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// TestUploadCacheOpenValidationAndCorruptRecovery 覆盖空目录/目录被文件占用、损坏
// 文件隔离后继续使用、未来版本拒绝以及空记录跳过。
func TestUploadCacheOpenValidationAndCorruptRecovery(t *testing.T) {
	if _, err := OpenUploadCache(UploadCacheConfig{}); err == nil || !strings.Contains(err.Error(), "upload cache dir is required") {
		t.Fatalf("empty upload cache dir error = %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if _, err := OpenUploadCache(UploadCacheConfig{Dir: blocker}); err == nil || !strings.Contains(err.Error(), "create upload cache dir") {
		t.Fatalf("blocked upload cache dir error = %v", err)
	}

	base := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, uploadFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile corrupt cache: %v", err)
	}
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return base }})
	if err != nil {
		t.Fatalf("Open corrupt upload cache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	backups, err := filepath.Glob(path + ".corrupt-*")
	if err != nil {
		t.Fatalf("Glob backups: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("corrupt upload cache backups = %v, want 1", backups)
	}
	if cache.Len() != 0 {
		t.Fatalf("corrupt cache recovered entries = %d, want 0", cache.Len())
	}
	hash := HashBytes([]byte("after corruption"))
	if err := cache.Remember("telegram", "acct", hash, "media-1"); err != nil {
		t.Fatalf("Remember after corrupt recovery: %v", err)
	}
	if entry, ok := cache.Lookup("telegram", "acct", hash); !ok || entry.MediaID != "media-1" {
		t.Fatalf("Lookup after corrupt recovery = %+v, %v", entry, ok)
	}

	futureDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(futureDir, uploadFileName), []byte(`{"version":99,"entries":{}}`), 0o600); err != nil {
		t.Fatalf("WriteFile future version: %v", err)
	}
	if _, err := OpenUploadCache(UploadCacheConfig{Dir: futureDir}); err == nil || !strings.Contains(err.Error(), "unsupported upload cache version 99") {
		t.Fatalf("future upload cache version error = %v", err)
	}

	entriesDir := t.TempDir()
	rawIdx, err := jsonx.Marshal(uploadIndex{
		Version: uploadIndexVersion,
		Entries: map[string]uploadRecord{
			"p/a/" + hash: {},
			"p/b/" + hash: {UploadEntry: UploadEntry{
				MediaID: "kept-id", Created: base, Expires: base.Add(time.Hour),
			}},
		},
	})
	if err != nil {
		t.Fatalf("Marshal upload index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(entriesDir, uploadFileName), rawIdx, 0o600); err != nil {
		t.Fatalf("WriteFile entries index: %v", err)
	}
	loaded, err := OpenUploadCache(UploadCacheConfig{Dir: entriesDir, TTL: time.Hour, Now: func() time.Time { return base }})
	if err != nil {
		t.Fatalf("Open filtered upload cache: %v", err)
	}
	t.Cleanup(func() { _ = loaded.Close() })
	if loaded.Len() != 1 {
		t.Fatalf("loaded entries = %d, want 1 (empty entry skipped)", loaded.Len())
	}
	if entry, ok := loaded.Lookup("p", "b", hash); !ok || entry.MediaID != "kept-id" {
		t.Fatalf("kept upload entry = %+v, %v", entry, ok)
	}
}

// TestUploadCacheClosedWritesAndExplicitEntry 覆盖 Close 幂等、关闭后拒绝写入/GC、
// URL 与 media_id 区分、显式时间戳保留、Key 归一化以及重新打开后的持久化。
func TestUploadCacheClosedWritesAndExplicitEntry(t *testing.T) {
	base := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return base }})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	hash := HashBytes([]byte("upload cache edge"))
	if err := cache.Remember("telegram", "acct", hash, ""); err == nil || !strings.Contains(err.Error(), "value is required") {
		t.Fatalf("Remember empty value error = %v", err)
	}
	if err := cache.RememberEntry("telegram", "acct", hash, UploadEntry{}); err == nil || !strings.Contains(err.Error(), "requires media_id or url") {
		t.Fatalf("RememberEntry empty entry error = %v", err)
	}
	if err := cache.RememberEntry("telegram", "acct", "bad-hash", UploadEntry{MediaID: "x"}); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("RememberEntry invalid hash = %v, want ErrInvalidHash", err)
	}
	if _, ok := cache.Lookup("telegram", "acct", "bad-hash"); ok {
		t.Fatal("Lookup with invalid hash must miss")
	}
	if got, want := cache.Key("p/a", "acct x", "SHA256:"+strings.ToUpper(hash)),
		url.PathEscape("p/a")+"/"+url.PathEscape("acct x")+"/"+hash; got != want {
		t.Fatalf("Key = %q, want %q", got, want)
	}
	if err := cache.Invalidate("missing", "acct", hash); err != nil {
		t.Fatalf("Invalidate missing entry = %v, want nil", err)
	}

	if err := cache.Remember("discord", "acct", hash, "https://cdn.example/"+hash+".png"); err != nil {
		t.Fatalf("Remember URL: %v", err)
	}
	entry, ok := cache.Lookup("discord", "acct", hash)
	if !ok || entry.MediaID != "" || entry.URL != "https://cdn.example/"+hash+".png" || entry.Value() != entry.URL {
		t.Fatalf("URL entry = %+v, %v", entry, ok)
	}
	if err := cache.Remember("discord", "acct", hash, "media-123"); err != nil {
		t.Fatalf("Remember media id: %v", err)
	}
	if entry, ok := cache.Lookup("discord", "acct", hash); !ok || entry.MediaID != "media-123" || entry.URL != "" {
		t.Fatalf("media id entry = %+v, %v", entry, ok)
	}

	expires := base.Add(3 * time.Hour)
	if err := cache.RememberEntry("satori", "acct", hash, UploadEntry{
		MediaID: "explicit-id", URL: "https://cdn.example/explicit",
		Created: base, Expires: expires,
	}); err != nil {
		t.Fatalf("RememberEntry explicit: %v", err)
	}
	if entry, ok := cache.Lookup("satori", "acct", hash); !ok ||
		!entry.Created.Equal(base) || !entry.Expires.Equal(expires) {
		t.Fatalf("explicit entry = %+v, %v", entry, ok)
	}

	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := cache.Remember("telegram", "acct", hash, "late"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Remember after close = %v, want ErrClosed", err)
	}
	if err := cache.RememberEntry("telegram", "acct", hash, UploadEntry{MediaID: "late"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("RememberEntry after close = %v, want ErrClosed", err)
	}
	if err := cache.Invalidate("discord", "acct", hash); !errors.Is(err, ErrClosed) {
		t.Fatalf("Invalidate after close = %v, want ErrClosed", err)
	}
	if removed := cache.GC(base.Add(24 * time.Hour)); removed != 0 {
		t.Fatalf("GC after close removed %d, want 0", removed)
	}

	reopened, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Hour, Now: func() time.Time { return base }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if entry, ok := reopened.Lookup("discord", "acct", hash); !ok || entry.MediaID != "media-123" {
		t.Fatalf("reopened discord entry = %+v, %v", entry, ok)
	}
	if entry, ok := reopened.Lookup("satori", "acct", hash); !ok || entry.MediaID != "explicit-id" || !entry.Expires.Equal(expires) {
		t.Fatalf("reopened satori entry = %+v, %v", entry, ok)
	}
}

// TestUploadCacheTTLBoundaryPersistsDeletionAndGCUsesClock 覆盖 TTL 恰好到期删除
// 并持久化、以及 GC 零时间参数回落到注入时钟。
func TestUploadCacheTTLBoundaryPersistsDeletionAndGCUsesClock(t *testing.T) {
	base := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	now := base
	dir := t.TempDir()
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	hash := HashBytes([]byte("ttl boundary"))
	if err := cache.Remember("telegram", "acct", hash, "media-id"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	now = base.Add(time.Minute)
	if _, ok := cache.Lookup("telegram", "acct", hash); ok {
		t.Fatal("entry must expire exactly at TTL boundary")
	}
	reopened, err := OpenUploadCache(UploadCacheConfig{Dir: dir, TTL: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.Len() != 0 {
		t.Fatalf("expired deletion not persisted, len=%d", reopened.Len())
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened: %v", err)
	}

	gcNow := base
	gcDir := t.TempDir()
	gcCache, err := OpenUploadCache(UploadCacheConfig{Dir: gcDir, TTL: time.Hour, Now: func() time.Time { return gcNow }})
	if err != nil {
		t.Fatalf("OpenUploadCache GC: %v", err)
	}
	t.Cleanup(func() { _ = gcCache.Close() })
	if err := gcCache.Remember("telegram", "acct", hash, "gc-id"); err != nil {
		t.Fatalf("Remember GC: %v", err)
	}
	gcNow = base.Add(time.Hour)
	if removed := gcCache.GC(time.Time{}); removed != 1 {
		t.Fatalf("GC(zero) removed %d, want 1 using injected clock", removed)
	}
	if gcCache.Len() != 0 {
		t.Fatalf("GC(zero) left %d entries", gcCache.Len())
	}
}

// TestUploadCachePersistFailureWrapsTempError 覆盖持久化目录不可用时写入返回明确错误。
func TestUploadCachePersistFailureWrapsTempError(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "uploads")
	cache, err := OpenUploadCache(UploadCacheConfig{Dir: dir})
	if err != nil {
		t.Fatalf("OpenUploadCache: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.WriteFile(dir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	err = cache.Remember("telegram", "acct", HashBytes([]byte("x")), "media-id")
	if err == nil || !strings.Contains(err.Error(), "create upload cache temp") {
		t.Fatalf("Remember with blocked persist dir = %v, want temp error", err)
	}
	_ = cache.Close()
}
