package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type inboundDownloaderFunc func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error)

func (f inboundDownloaderFunc) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	return f(ctx, req)
}

// TestInboundDownloaderStoresMetadataCacheHitsAndRestart 覆盖入站下载 -> 内容缓存
// 主链路：元数据/hash 稳定、同来源缓存命中避免重复下载、索引不保存明文来源与密钥、
// 重启后来源键仍命中、统计计数正确。
func TestInboundDownloaderStoresMetadataCacheHitsAndRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	data := []byte("\x89PNG\r\n\x1a\ninbound-cache-payload")
	var calls atomic.Int32
	var seenReq transport.MediaDownloadRequest
	dl := inboundDownloaderFunc(func(_ context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		calls.Add(1)
		seenReq = req
		return transport.NewMediaDownloadResult(data, "image/png", "photo.png"), nil
	})
	wrapper, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	req := InboundRequest{
		Platform: "wechat",
		Account:  "acct-1",
		MediaID:  "media-secret-id",
		URL:      "https://cdn.example/photo.png?token=url-secret-token",
		AESKey:   "aes-secret-key",
		MaxBytes: 4096,
		Timeout:  3 * time.Second,
	}
	ref, err := wrapper.Download(context.Background(), req)
	if err != nil {
		t.Fatalf("first Download: %v", err)
	}
	wantHash := HashBytes(data)
	if ref.Hash != wantHash || ref.Size != int64(len(data)) || ref.MIME != "image/png" || ref.Name != "photo.png" {
		t.Fatalf("ref = %+v", ref)
	}
	if calls.Load() != 1 {
		t.Fatalf("downloader calls = %d, want 1", calls.Load())
	}
	if seenReq.MediaID != req.MediaID || seenReq.URL != req.URL || seenReq.AESKey != req.AESKey ||
		seenReq.MaxBytes != req.MaxBytes || seenReq.Timeout != req.Timeout {
		t.Fatalf("downloader request = %+v", seenReq)
	}
	got, err := store.Get(context.Background(), ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Store.Get = %q, %v", got, err)
	}
	stats := store.Stats()
	if stats.Entries != 1 || stats.Bytes != int64(len(data)) ||
		stats.InboundAttempts != 1 || stats.InboundSuccess != 1 || stats.InboundFailures != 0 ||
		stats.InboundCacheHits != 0 || stats.InboundBytes != int64(len(data)) {
		t.Fatalf("stats after first download = %+v", stats)
	}
	indexRaw, err := os.ReadFile(filepath.Join(dir, indexFileName))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	for _, secret := range []string{req.MediaID, "url-secret-token", req.AESKey, req.URL} {
		if strings.Contains(string(indexRaw), secret) {
			t.Fatalf("index.json leaked source metadata %q: %s", secret, indexRaw)
		}
	}

	second, err := wrapper.Download(context.Background(), req)
	if err != nil {
		t.Fatalf("second Download: %v", err)
	}
	if second != ref {
		t.Fatalf("cache hit ref = %+v, want %+v", second, ref)
	}
	if calls.Load() != 1 {
		t.Fatalf("cache hit called downloader again: calls=%d", calls.Load())
	}
	stats = store.Stats()
	if stats.InboundAttempts != 2 || stats.InboundSuccess != 2 || stats.InboundCacheHits != 1 ||
		stats.InboundFailures != 0 || stats.InboundBytes != int64(len(data)) {
		t.Fatalf("stats after cache hit = %+v", stats)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var restartCalls atomic.Int32
	restartDL := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		restartCalls.Add(1)
		return transport.NewMediaDownloadResult(data, "image/png", "photo.png"), nil
	})
	restartWrapper, err := NewInboundDownloader(reopened, restartDL)
	if err != nil {
		t.Fatalf("NewInboundDownloader reopen: %v", err)
	}
	third, err := restartWrapper.Download(context.Background(), req)
	if err != nil {
		t.Fatalf("restart Download: %v", err)
	}
	if third != ref || restartCalls.Load() != 0 {
		t.Fatalf("restart cache hit = %+v calls=%d, want ref %+v calls=0", third, restartCalls.Load(), ref)
	}
	stats = reopened.Stats()
	if stats.InboundAttempts != 1 || stats.InboundSuccess != 1 || stats.InboundCacheHits != 1 || stats.InboundBytes != 0 {
		t.Fatalf("stats after restart cache hit = %+v", stats)
	}
	got, err = reopened.Get(context.Background(), ref)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get after restart = %q, %v", got, err)
	}
}

// TestInboundDownloaderCrossPlatformReuseByHash 验证内容 hash 已知时跨平台直接复用
// 缓存，不触发第二个适配器下载；缓存也可通过 Cache.DownloadInbound 便捷入口使用。
func TestInboundDownloaderCrossPlatformReuseByHash(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	data := []byte("\x89PNG\r\n\x1a\ncross-platform-media")
	var calls atomic.Int32
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		calls.Add(1)
		return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
	})
	first, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	ref, err := first.Download(context.Background(), InboundRequest{
		Platform: "wechat", Account: "1", URL: "https://wechat.example/a.png",
	})
	if err != nil {
		t.Fatalf("first Download: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	var otherCalls atomic.Int32
	otherDL := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		otherCalls.Add(1)
		return transport.MediaDownloadResult{}, errors.New("cross-platform reuse must not download")
	})
	other, err := NewInboundDownloader(store, otherDL)
	if err != nil {
		t.Fatalf("NewInboundDownloader other: %v", err)
	}
	reused, err := other.Download(context.Background(), InboundRequest{
		Platform: "telegram", Account: "2", MediaID: "file-1", Hash: ref.Hash,
	})
	if err != nil {
		t.Fatalf("cross-platform Download: %v", err)
	}
	if reused != ref {
		t.Fatalf("reused ref = %+v, want %+v", reused, ref)
	}
	if otherCalls.Load() != 0 {
		t.Fatalf("cross-platform reuse downloaded %d times", otherCalls.Load())
	}
	stats := store.Stats()
	if stats.InboundAttempts != 2 || stats.InboundSuccess != 2 || stats.InboundCacheHits != 1 || stats.InboundBytes != int64(len(data)) {
		t.Fatalf("stats = %+v", stats)
	}

	cache, err := NewCache(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	viaCache, err := cache.DownloadInbound(context.Background(), dl, InboundRequest{
		Platform: "satori", Account: "3", URL: "https://satori.example/a.png",
	})
	if err != nil || viaCache.Hash != ref.Hash {
		t.Fatalf("Cache.DownloadInbound = %+v, %v", viaCache, err)
	}
	if got := cache.Stats(); got.InboundAttempts != 1 || got.InboundSuccess != 1 || got.InboundBytes != int64(len(data)) {
		t.Fatalf("cache stats = %+v", got)
	}
}

// TestInboundDownloaderRejectsCorruptAdapterResults 验证适配器返回错误 hash、
// size、缺失字节或超限时拒绝写缓存，错误可识别且不留下损坏条目。
func TestInboundDownloaderRejectsCorruptAdapterResults(t *testing.T) {
	data := []byte("0123456789")
	cases := []struct {
		name    string
		req     InboundRequest
		result  transport.MediaDownloadResult
		wantErr error
		wantToo bool
	}{
		{
			name:    "declared-hash-mismatch",
			result:  transport.MediaDownloadResult{Hash: strings.Repeat("0", 64), Size: int64(len(data)), Data: data},
			wantErr: ErrHashMismatch,
		},
		{
			name:    "declared-hash-invalid",
			result:  transport.MediaDownloadResult{Hash: "not-a-sha256", Size: int64(len(data)), Data: data},
			wantErr: ErrHashMismatch,
		},
		{
			name:    "declared-size-mismatch",
			result:  transport.MediaDownloadResult{Hash: HashBytes(data), Size: int64(len(data)) + 1, Data: data},
			wantErr: ErrIncomplete,
		},
		{
			name:    "missing-bytes",
			result:  transport.MediaDownloadResult{Hash: HashBytes(nil), Size: 0},
			wantErr: nil,
		},
		{
			name:    "declared-oversize",
			req:     InboundRequest{Platform: "p", Account: "a", MediaID: "id", MaxBytes: 4},
			result:  transport.NewMediaDownloadResult(data, "image/png", "a.png"),
			wantToo: true,
		},
		{
			name:    "reader-oversize",
			req:     InboundRequest{Platform: "p", Account: "a", MediaID: "id", MaxBytes: 6},
			result:  transport.MediaDownloadResult{Hash: HashBytes(data), Size: 3, Open: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }},
			wantToo: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, Config{})
			dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
				return tc.result, nil
			})
			wrapper, err := NewInboundDownloader(store, dl)
			if err != nil {
				t.Fatalf("NewInboundDownloader: %v", err)
			}
			req := tc.req
			if req.MediaID == "" && req.URL == "" {
				req = InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/a.png"}
			}
			_, err = wrapper.Download(context.Background(), req)
			if err == nil {
				t.Fatal("corrupt adapter result accepted")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantToo && (!errors.Is(err, ErrTooLarge) || !errors.Is(err, transport.ErrMediaTooLarge)) {
				t.Fatalf("oversize err = %v, want ErrTooLarge + transport.ErrMediaTooLarge", err)
			}
			if stats := store.Stats(); stats.Entries != 0 || stats.Bytes != 0 || stats.InboundAttempts != 1 ||
				stats.InboundFailures != 1 || stats.InboundSuccess != 0 || stats.InboundBytes != 0 {
				t.Fatalf("corrupt result changed cache/stats: %+v", stats)
			}
		})
	}
}

// TestInboundDownloaderExpectedHashMismatch 验证调用方提供预期 hash 且缓存未命中时，
// 实际下载内容不一致会失败且不写入缓存。
func TestInboundDownloaderExpectedHashMismatch(t *testing.T) {
	store := newTestStore(t, Config{})
	data := []byte("actual-content")
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
	})
	wrapper, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	_, err = wrapper.Download(context.Background(), InboundRequest{
		Platform: "p", Account: "a", MediaID: "id", Hash: HashBytes([]byte("expected-content")),
	})
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected hash mismatch err = %v, want ErrHashMismatch", err)
	}
	if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 {
		t.Fatalf("mismatch wrote cache entry: %+v", stats)
	}
}

type failingAfterReader struct {
	data []byte
	err  error
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}
func (r *failingAfterReader) Close() error { return nil }

// TestInboundDownloaderCacheWriteFailureAndPartialReadRecover 覆盖缓存写入失败、
// 读取中途错误/取消都不留下半成品条目，恢复后重试成功。
func TestInboundDownloaderCacheWriteFailureAndPartialReadRecover(t *testing.T) {
	data := []byte("recoverable inbound media")
	t.Run("cache-write-failure", func(t *testing.T) {
		dir := t.TempDir()
		store, err := Open(Config{Dir: dir})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		hash := HashBytes(data)
		shardDir := filepath.Join(dir, hash[:2], hash[2:4])
		if err := os.MkdirAll(filepath.Dir(shardDir), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(shardDir, []byte("blocker"), 0o600); err != nil {
			t.Fatalf("WriteFile blocker: %v", err)
		}
		dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
			return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
		})
		wrapper, err := NewInboundDownloader(store, dl)
		if err != nil {
			t.Fatalf("NewInboundDownloader: %v", err)
		}
		req := InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/a.png"}
		if _, err := wrapper.Download(context.Background(), req); err == nil {
			t.Fatal("Download with blocked cache shard succeeded")
		}
		stats := store.Stats()
		if stats.Entries != 0 || stats.Bytes != 0 || stats.InboundAttempts != 1 ||
			stats.InboundFailures != 1 || stats.InboundSuccess != 0 || stats.InboundBytes != 0 {
			t.Fatalf("failed cache write stats = %+v", stats)
		}
		if _, err := store.Get(context.Background(), Ref{Hash: hash}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get after failed write = %v, want ErrNotFound", err)
		}
		if err := os.Remove(shardDir); err != nil {
			t.Fatalf("Remove blocker: %v", err)
		}
		ref, err := wrapper.Download(context.Background(), req)
		if err != nil || ref.Hash != hash {
			t.Fatalf("retry Download = %+v, %v", ref, err)
		}
		stats = store.Stats()
		if stats.Entries != 1 || stats.InboundAttempts != 2 || stats.InboundSuccess != 1 ||
			stats.InboundFailures != 1 || stats.InboundBytes != int64(len(data)) {
			t.Fatalf("recovered stats = %+v", stats)
		}
		got, err := store.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get after recovery = %q, %v", got, err)
		}
	})

	t.Run("partial-reader", func(t *testing.T) {
		store := newTestStore(t, Config{})
		var calls atomic.Int32
		dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
			if calls.Add(1) == 1 {
				return transport.MediaDownloadResult{
					Hash: HashBytes(data), Size: int64(len(data)),
					Open: func(context.Context) (io.ReadCloser, error) {
						return &failingAfterReader{data: data[:5], err: errors.New("connection reset")}, nil
					},
				}, nil
			}
			return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
		})
		wrapper, err := NewInboundDownloader(store, dl)
		if err != nil {
			t.Fatalf("NewInboundDownloader: %v", err)
		}
		req := InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/a.png"}
		_, err = wrapper.Download(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("partial read err = %v", err)
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 || stats.InboundSuccess != 0 {
			t.Fatalf("partial read stats = %+v", stats)
		}
		ref, err := wrapper.Download(context.Background(), req)
		if err != nil || ref.Hash != HashBytes(data) {
			t.Fatalf("retry after partial read = %+v, %v", ref, err)
		}
		got, err := store.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get after partial recovery = %q, %v", got, err)
		}
	})
}

// TestInboundDownloaderCancellationMidRead 验证读取媒体流期间取消及时返回，不写缓存。
func TestInboundDownloaderCancellationMidRead(t *testing.T) {
	store := newTestStore(t, Config{})
	started := make(chan struct{})
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.MediaDownloadResult{
			Hash: HashBytes([]byte("stream")), Size: 6,
			Open: func(ctx context.Context) (io.ReadCloser, error) {
				return &ctxWaitReader{ctx: ctx, started: started}, nil
			},
		}, nil
	})
	wrapper, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := wrapper.Download(ctx, InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/a.png"})
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}
	stats := store.Stats()
	if stats.Entries != 0 || stats.Bytes != 0 || stats.InboundAttempts != 1 || stats.InboundFailures != 1 || stats.InboundSuccess != 0 {
		t.Fatalf("cancel stats = %+v", stats)
	}
}

type ctxWaitReader struct {
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (r *ctxWaitReader) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}
func (r *ctxWaitReader) Close() error { return nil }

// TestInboundDownloaderConcurrentDuplicateAndParallelDifferentMedia 验证同来源并发
// 下载只触发一次适配器调用、结果一致；不同来源可以并行下载且不丢失条目。
func TestInboundDownloaderConcurrentDuplicateAndParallelDifferentMedia(t *testing.T) {
	store := newTestStore(t, Config{})
	data := []byte("\x89PNG\r\n\x1a\nconcurrent-media")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return transport.NewMediaDownloadResult(data, "image/png", "a.png"), nil
	})
	wrapper, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	req := InboundRequest{Platform: "p", Account: "a", MediaID: "same-id"}
	type result struct {
		ref Ref
		err error
	}
	results := make(chan result, 5)
	go func() {
		ref, err := wrapper.Download(context.Background(), req)
		results <- result{ref: ref, err: err}
	}()
	<-started
	var ready sync.WaitGroup
	ready.Add(4)
	for range 4 {
		go func() {
			ready.Done()
			ref, err := wrapper.Download(context.Background(), req)
			results <- result{ref: ref, err: err}
		}()
	}
	ready.Wait()
	// 其他 goroutine 可能在 leader 完成后直接命中缓存；不变量是下载器只被调用一次。
	close(release)
	var first Ref
	for range 5 {
		res := <-results
		if res.err != nil {
			t.Fatalf("concurrent Download: %v", res.err)
		}
		if first.Hash == "" {
			first = res.ref
		} else if res.ref != first {
			t.Fatalf("concurrent refs differ: %+v vs %+v", res.ref, first)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("same-media download calls = %d, want 1", calls.Load())
	}
	stats := store.Stats()
	if stats.Entries != 1 || stats.InboundAttempts != 5 || stats.InboundSuccess != 5 ||
		stats.InboundFailures != 0 || stats.InboundBytes != int64(len(data)) {
		t.Fatalf("concurrent stats = %+v", stats)
	}

	t.Run("parallel-different-media", func(t *testing.T) {
		store := newTestStore(t, Config{})
		entered := make(chan string, 2)
		release := make(chan struct{})
		dl := inboundDownloaderFunc(func(_ context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
			entered <- req.MediaID
			<-release
			return transport.NewMediaDownloadResult([]byte("bytes-"+req.MediaID), "text/plain", req.MediaID+".txt"), nil
		})
		wrapper, err := NewInboundDownloader(store, dl)
		if err != nil {
			t.Fatalf("NewInboundDownloader: %v", err)
		}
		results := make(chan error, 2)
		for _, id := range []string{"a", "b"} {
			go func(id string) {
				_, err := wrapper.Download(context.Background(), InboundRequest{Platform: "p", Account: "a", MediaID: id})
				results <- err
			}(id)
		}
		got := map[string]bool{}
		for range 2 {
			got[<-entered] = true
		}
		if !got["a"] || !got["b"] {
			t.Fatalf("different media downloads did not run in parallel: %v", got)
		}
		close(release)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatalf("parallel download: %v", err)
			}
		}
		if stats := store.Stats(); stats.Entries != 2 || stats.InboundSuccess != 2 {
			t.Fatalf("parallel different stats = %+v", stats)
		}
	})
}

// TestInboundDownloaderLookupKeyTTLAndURLExpiry 验证来源键/URL 查询遵守 TTL，
// 过期条目不命中。
func TestInboundDownloaderLookupKeyTTLAndURLExpiry(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newTestStore(t, Config{
		TTL: time.Hour,
		Now: func() time.Time { return clock },
	})
	ctx := context.Background()
	ref, err := store.Put(ctx, []byte("ttl media"), Meta{
		MIME: "image/png", Name: "a.png",
		SourceURL: "https://cdn.example/a.png", SourceKey: "in-key-1",
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, ok := store.LookupKey(ctx, "in-key-1"); !ok || got.Hash != ref.Hash || got.MIME != "image/png" || got.Name != "a.png" {
		t.Fatalf("LookupKey before expiry = %+v/%v", got, ok)
	}
	if got, ok := store.LookupURL(ctx, "https://cdn.example/a.png"); !ok || got.Hash != ref.Hash {
		t.Fatalf("LookupURL before expiry = %+v/%v", got, ok)
	}
	clock = clock.Add(time.Hour)
	if _, ok := store.LookupKey(ctx, "in-key-1"); ok {
		t.Fatal("LookupKey must miss expired entry")
	}
	if _, ok := store.LookupURL(ctx, "https://cdn.example/a.png"); ok {
		t.Fatal("LookupURL must miss expired entry")
	}
}

// TestInboundDownloaderValidationAndTypedErrors 验证构造校验、输入校验与
// ErrNotSupported/ErrMediaTooLarge 的错误透传，不留下缓存条目。
func TestInboundDownloaderValidationAndTypedErrors(t *testing.T) {
	store := newTestStore(t, Config{})
	if _, err := NewInboundDownloader(nil, inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.MediaDownloadResult{}, nil
	})); err == nil || !strings.Contains(err.Error(), "requires a store") {
		t.Fatalf("nil store error = %v", err)
	}
	if _, err := NewInboundDownloader(store, nil); err == nil || !strings.Contains(err.Error(), "MediaDownloader") {
		t.Fatalf("nil downloader error = %v", err)
	}
	var nilWrapper *InboundDownloader
	if _, err := nilWrapper.Download(context.Background(), InboundRequest{}); err == nil {
		t.Fatal("nil wrapper Download must fail")
	}
	if _, err := (&InboundDownloader{Store: store}).Download(context.Background(), InboundRequest{}); err == nil {
		t.Fatal("wrapper without downloader must fail")
	}
	if _, err := (&Cache{}).DownloadInbound(context.Background(), inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.MediaDownloadResult{}, nil
	}), InboundRequest{}); err == nil {
		t.Fatal("zero Cache.DownloadInbound must fail")
	}

	for _, tc := range []struct {
		name       string
		adapterErr error
		want       error
	}{
		{"unsupported", fmt.Errorf("%w: nope", transport.ErrNotSupported), transport.ErrNotSupported},
		{"too-large", fmt.Errorf("%w: big", transport.ErrMediaTooLarge), transport.ErrMediaTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, Config{})
			dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
				return transport.MediaDownloadResult{}, tc.adapterErr
			})
			wrapper, err := NewInboundDownloader(store, dl)
			if err != nil {
				t.Fatalf("NewInboundDownloader: %v", err)
			}
			_, err = wrapper.Download(context.Background(), InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/a.png"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == transport.ErrMediaTooLarge && !errors.Is(err, ErrTooLarge) {
				t.Fatalf("too-large err = %v, want media.ErrTooLarge too", err)
			}
			if stats := store.Stats(); stats.Entries != 0 || stats.InboundAttempts != 1 || stats.InboundFailures != 1 {
				t.Fatalf("error path stats = %+v", stats)
			}
		})
	}

	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		t.Fatal("empty request must not download")
		return transport.MediaDownloadResult{}, nil
	})
	wrapper, err := NewInboundDownloader(newTestStore(t, Config{}), dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	if _, err := wrapper.Download(context.Background(), InboundRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty request err = %v, want ErrMediaInvalid", err)
	}
}
