package media

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type fixedUploader struct {
	result string
	err    error
	calls  int
}

func (u *fixedUploader) UploadMedia(context.Context, transport.Media) (string, error) {
	u.calls++
	return u.result, u.err
}

type putFailStore struct {
	Store
}

func (putFailStore) Put(context.Context, []byte, Meta) (Ref, error) {
	return Ref{}, errors.New("disk full")
}

type getFailStore struct {
	Store
	err error
}

func (s getFailStore) Get(context.Context, Ref) ([]byte, error) {
	return nil, s.err
}

// TestUploaderValidationCancellationAndFailureBranches 覆盖 #394：构造校验、
// 参数缺失、取消上下文、非法 hash、空 media id、辅助缓存写失败不阻断上传、
// Store.Get 非 not-found 错误与 URL 下载失败。
func TestUploaderValidationCancellationAndFailureBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{})
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{}

	if _, err := NewUploader(UploaderConfig{Store: store}); err == nil || !strings.Contains(err.Error(), "MediaUploader is required") {
		t.Fatalf("NewUploader without uploader = %v", err)
	}
	if _, err := NewUploader(UploaderConfig{Uploader: adapter}); err == nil || !strings.Contains(err.Error(), "store or upload cache") {
		t.Fatalf("NewUploader without store/cache = %v", err)
	}
	if got := (&Cache{}).Uploader(nil); got != nil {
		t.Fatalf("Cache.Uploader(nil) = %+v, want nil", got)
	}
	if got := (&Cache{}).Uploader(adapter); got != nil {
		t.Fatalf("Cache.Uploader without store/cache = %+v, want nil", got)
	}
	var nilUploader *Uploader
	if _, err := nilUploader.Upload(ctx, "p", "a", transport.Media{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "uploader is not configured") {
		t.Fatalf("nil Uploader error = %v", err)
	}
	if _, err := Upload(ctx, store, cache, nil, "p", "a", transport.Media{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "MediaUploader is required") {
		t.Fatalf("package Upload with nil uploader = %v", err)
	}

	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	if _, err := uploader.Upload(ctx, "", "acct", transport.Media{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "platform and account are required") {
		t.Fatalf("empty platform error = %v", err)
	}
	if _, err := uploader.Upload(ctx, "platform", "", transport.Media{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "platform and account are required") {
		t.Fatalf("empty account error = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := uploader.Upload(canceled, "p", "a", transport.Media{Data: []byte("x")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Upload error = %v, want context.Canceled", err)
	}
	if _, err := uploader.Upload(ctx, "p", "a", transport.Media{Hash: "bad-hash"}); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("invalid hash with cache error = %v, want ErrInvalidHash", err)
	}
	if _, err := uploader.Upload(ctx, "p", "a", transport.Media{}); err == nil || !strings.Contains(err.Error(), "requires data, hash or url") {
		t.Fatalf("empty media error = %v", err)
	}
	if _, err := uploader.Upload(ctx, "p", "a", transport.Media{URL: "ftp://example.test/x"}); err == nil || !strings.Contains(err.Error(), "unsupported url scheme") {
		t.Fatalf("invalid URL error = %v", err)
	}
	if got := adapter.callCount(); got != 0 {
		t.Fatalf("validation failures invoked adapter %d times", got)
	}

	noCacheUploader, err := NewUploader(UploaderConfig{Store: store, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader no cache: %v", err)
	}
	if _, err := noCacheUploader.Upload(ctx, "p", "a", transport.Media{Hash: "bad-hash"}); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("invalid hash without cache error = %v, want ErrInvalidHash", err)
	}

	empty := &fixedUploader{result: ""}
	emptyUploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: empty})
	if err != nil {
		t.Fatalf("NewUploader empty: %v", err)
	}
	if _, err := emptyUploader.Upload(ctx, "p", "a", transport.Media{Data: []byte("empty result")}); err == nil || !strings.Contains(err.Error(), "empty media id") {
		t.Fatalf("empty media id error = %v", err)
	}
	if empty.calls != 1 {
		t.Fatalf("empty uploader calls = %d, want 1", empty.calls)
	}
	if cache.Len() != 0 {
		t.Fatalf("failed empty-id upload was cached: len=%d", cache.Len())
	}

	// 缓存写失败是辅助能力，不应阻断直接字节上传。
	directAdapter := &fakeUploader{}
	directUploader, err := NewUploader(UploaderConfig{Store: putFailStore{}, Uploader: directAdapter})
	if err != nil {
		t.Fatalf("NewUploader putFailStore: %v", err)
	}
	data := []byte("upload despite cache put failure")
	gotID, err := directUploader.Upload(ctx, "p", "a", transport.Media{Data: data, MIME: "image/png"})
	if err != nil {
		t.Fatalf("Upload with failing Store.Put: %v", err)
	}
	if want := "media-" + HashBytes(data); gotID != want {
		t.Fatalf("upload id = %q, want %q", gotID, want)
	}
	if directAdapter.callCount() != 1 {
		t.Fatalf("direct adapter calls = %d, want 1", directAdapter.callCount())
	}

	// Store.Get 返回非 ErrNotFound 时必须向上传播，而不是当作缓存未命中吞咽。
	getFailure := errors.New("disk io failure")
	readAdapter := &fixedUploader{result: "should-not-upload"}
	readUploader, err := NewUploader(UploaderConfig{Store: getFailStore{err: getFailure}, Uploader: readAdapter})
	if err != nil {
		t.Fatalf("NewUploader getFailStore: %v", err)
	}
	if _, err := readUploader.Upload(ctx, "p", "a", transport.Media{Hash: HashBytes([]byte("known"))}); !errors.Is(err, getFailure) {
		t.Fatalf("Store.Get failure error = %v, want propagated error", err)
	}
	if readAdapter.calls != 0 {
		t.Fatalf("Store.Get failure invoked adapter %d times", readAdapter.calls)
	}
}

// TestUploaderURLDownloadFailureAndCacheOnly 覆盖 URL 下载非 2xx 错误传播以及只有
// 上传缓存（无内容 Store）时直接字节上传仍可完成。
func TestUploaderURLDownloadFailureAndCacheOnly(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	store := newTestStore(t, Config{})
	adapter := &fakeUploader{}
	uploader, err := NewUploader(UploaderConfig{Store: store, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	if _, err := uploader.Upload(ctx, "p", "a", transport.Media{URL: server.URL + "/missing.png"}); err == nil || !strings.Contains(err.Error(), "download status 404") {
		t.Fatalf("URL download failure error = %v", err)
	}
	if adapter.callCount() != 0 {
		t.Fatalf("failed download invoked adapter %d times", adapter.callCount())
	}

	cache := newTestUploadCache(t, t.TempDir(), &now)
	cacheOnlyAdapter := &fakeUploader{}
	cacheOnly, err := NewUploader(UploaderConfig{Cache: cache, Uploader: cacheOnlyAdapter})
	if err != nil {
		t.Fatalf("NewUploader cache-only: %v", err)
	}
	data := []byte("cache only upload")
	got, err := cacheOnly.Upload(ctx, "p", "a", transport.Media{Data: data})
	if err != nil {
		t.Fatalf("cache-only Upload: %v", err)
	}
	want := "media-" + HashBytes(data)
	if got != want || cacheOnlyAdapter.callCount() != 1 {
		t.Fatalf("cache-only Upload = %q calls=%d want %q calls=1", got, cacheOnlyAdapter.callCount(), want)
	}
	if entry, ok := cache.Lookup("p", "a", HashBytes(data)); !ok || entry.MediaID != want {
		t.Fatalf("cache-only upload mapping = %+v, %v", entry, ok)
	}
}

// TestUploaderInvalidateForcesReupload 覆盖清空单个上传映射后适配器必须重新被调用。
func TestUploaderInvalidateForcesReupload(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{})
	cache := newTestUploadCache(t, t.TempDir(), &now)
	adapter := &fakeUploader{}
	uploader, err := NewUploader(UploaderConfig{Store: store, Cache: cache, Uploader: adapter})
	if err != nil {
		t.Fatalf("NewUploader: %v", err)
	}
	m := transport.Media{Data: []byte("invalidate mapping")}
	if _, err := uploader.Upload(ctx, "telegram", "bot-1", m); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	if adapter.callCount() != 1 {
		t.Fatalf("adapter calls after first upload = %d, want 1", adapter.callCount())
	}
	if err := cache.Invalidate("telegram", "bot-1", HashBytes(m.Data)); err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if _, err := uploader.Upload(ctx, "telegram", "bot-1", m); err != nil {
		t.Fatalf("second Upload: %v", err)
	}
	if adapter.callCount() != 2 {
		t.Fatalf("adapter calls after invalidate = %d, want 2", adapter.callCount())
	}
}

// TestPrepareEffectMultipleSegmentsBestEffortAndIsolation 覆盖多段媒体的最佳努力
// 语义、缺失文件与超大文件错误聚合、URL 映射元数据补齐、hash 归一化以及原始
// effect 不被修改。
func TestPrepareEffectMultipleSegmentsBestEffortAndIsolation(t *testing.T) {
	root := t.TempDir()
	smallData := []byte("small text body")
	smallPath := filepath.Join(root, "small.txt")
	if err := os.WriteFile(smallPath, smallData, 0o600); err != nil {
		t.Fatalf("WriteFile small: %v", err)
	}
	largePath := filepath.Join(root, "large.bin")
	if err := os.WriteFile(largePath, bytes.Repeat([]byte{'L'}, 64), 0o600); err != nil {
		t.Fatalf("WriteFile large: %v", err)
	}
	missingPath := filepath.Join(root, "missing.txt")

	ctx := context.Background()
	store := newTestStore(t, Config{MaxBytes: 32})
	cachedData := []byte("remote")
	remoteRef, err := store.Put(ctx, cachedData, Meta{MIME: "image/jpeg", Name: "remote.jpg", SourceURL: "https://cdn.example/remote.jpg"})
	if err != nil {
		t.Fatalf("Put remote: %v", err)
	}
	existingHash := strings.ToUpper(HashBytes([]byte("pre-normalized")))
	prefixedHash := "SHA256:" + existingHash

	e := effect.Effect{
		Action: effect.ActionSend,
		Message: effect.Message{Segments: []event.Segment{
			{Type: event.SegmentText, Text: "hello"},
			{Type: event.SegmentImage, MediaHash: prefixedHash},
			{Type: event.SegmentImage, Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(missingPath))}},
			{Type: event.SegmentImage, URL: "https://cdn.example/remote.jpg"},
			{Type: event.SegmentImage, Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(smallPath))}},
			{Type: event.SegmentAudio, Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(largePath))}},
		}},
	}
	prepared, err := PrepareEffect(ctx, store, e)
	if err == nil || !strings.Contains(err.Error(), missingPath) || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("PrepareEffect error = %v, want missing path + ErrTooLarge", err)
	}
	segments := prepared.Message.Segments
	if len(segments) != 6 {
		t.Fatalf("prepared segments = %d, want 6", len(segments))
	}
	if segments[0].Text != "hello" || segments[0].MediaHash != "" {
		t.Fatalf("text segment changed: %+v", segments[0])
	}
	if want := strings.ToLower(existingHash); segments[1].MediaHash != want {
		t.Fatalf("pre-normalized hash = %q, want %q", segments[1].MediaHash, want)
	}
	if segments[2].MediaHash != "" {
		t.Fatalf("missing file segment unexpectedly hashed: %+v", segments[2])
	}
	if segments[3].MediaHash != remoteRef.Hash || segments[3].MIME != "image/jpeg" || segments[3].Size != int64(len(cachedData)) {
		t.Fatalf("URL mapped segment = %+v, want hash=%s MIME=image/jpeg size=%d", segments[3], remoteRef.Hash, len(cachedData))
	}
	if segments[4].MediaHash != HashBytes(smallData) || segments[4].Size != int64(len(smallData)) ||
		segments[4].MIME == "" || segments[4].Name != "small.txt" {
		t.Fatalf("small file segment = %+v", segments[4])
	}
	if segments[5].MediaHash != "" {
		t.Fatalf("oversize file segment unexpectedly hashed: %+v", segments[5])
	}
	if want := strings.ToLower(existingHash); prepared.Message.MediaHash != want {
		t.Fatalf("Message.MediaHash = %q, want first normalized hash %q", prepared.Message.MediaHash, want)
	}

	// 原始 effect 的 segment 切片不得被原地修改。
	if e.Message.Segments[1].MediaHash != prefixedHash ||
		e.Message.Segments[2].MediaHash != "" ||
		e.Message.Segments[3].MediaHash != "" ||
		e.Message.Segments[4].MediaHash != "" ||
		e.Message.MediaHash != "" {
		t.Fatalf("PrepareEffect mutated input effect: %+v", e.Message)
	}
}

// TestPrepareEffectURLMappingFillsMetadataAndClearsAfterDelete 覆盖 URL 映射补齐
// MIME/Size，以及内容删除后映射不再命中。
func TestPrepareEffectURLMappingFillsMetadataAndClearsAfterDelete(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{})
	data := []byte("mapped media bytes")
	ref, err := store.Put(ctx, data, Meta{MIME: "image/png", Name: "mapped.png", SourceURL: "https://cdn.example/mapped.png"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	e := effect.Effect{
		Action: effect.ActionSend,
		Message: effect.Message{Segments: []event.Segment{{
			Type: event.SegmentImage, URL: "https://cdn.example/mapped.png",
		}}},
	}
	prepared, err := PrepareEffect(ctx, store, e)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	segment := prepared.Message.Segments[0]
	if segment.MediaHash != ref.Hash || segment.MIME != "image/png" || segment.Size != int64(len(data)) || prepared.Message.MediaHash != ref.Hash {
		t.Fatalf("mapped segment = %+v message hash = %q", segment, prepared.Message.MediaHash)
	}

	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	prepared, err = PrepareEffect(ctx, store, e)
	if err != nil {
		t.Fatalf("PrepareEffect after delete: %v", err)
	}
	segment = prepared.Message.Segments[0]
	if segment.MediaHash != "" || segment.MIME != "" || segment.Size != 0 || prepared.Message.MediaHash != "" {
		t.Fatalf("deleted URL mapping still applied: segment=%+v message=%+v", segment, prepared.Message)
	}
}

// 确认编译期接口实现。
var _ transport.MediaUploader = (*fixedUploader)(nil)
