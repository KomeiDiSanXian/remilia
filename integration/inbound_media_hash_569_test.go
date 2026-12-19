package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type httpFixtureMediaDownloader struct {
	hits atomic.Int32
}

func (d *httpFixtureMediaDownloader) DownloadInboundMedia(ctx context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
	d.hits.Add(1)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return transport.MediaDownloadResult{}, errors.New("media fixture status error")
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return transport.MediaDownloadResult{}, err
	}
	return transport.NewMediaDownloadResult(data, "image/png", "fixture.png"), nil
}

// TestInboundMediaCachedSourceExpectedHashMismatch569 覆盖 #569 集成路径：
// 事件携带的 MediaHash 与已缓存来源映射不一致时不会返回旧内容，重新下载校验失败
// 返回 ErrHashMismatch 且不污染缓存；来源更新后重试得到新内容并可被 effect 引用。
func TestInboundMediaCachedSourceExpectedHashMismatch569(t *testing.T) {
	ctx := context.Background()
	dataA := []byte("\x89PNG\r\n\x1a\nfixture-media-A-569")
	dataB := []byte("\x89PNG\r\n\x1a\nfixture-media-B-569")
	hashA, hashB := media.HashBytes(dataA), media.HashBytes(dataB)
	var current atomic.Value
	current.Store(dataA)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(current.Load().([]byte))
	}))
	t.Cleanup(server.Close)

	cache, err := media.NewCache(media.Config{Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	downloader := &httpFixtureMediaDownloader{}
	inbound, err := media.NewInboundDownloader(cache.Store, downloader)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	req := media.InboundRequest{
		Platform: "wechat",
		Account:  "1",
		URL:      server.URL + "/fixture.png",
		MIME:     "image/png",
		Filename: "fixture.png",
	}
	first, err := inbound.Download(ctx, req)
	if err != nil || first.Hash != hashA {
		t.Fatalf("first Download = %+v, %v; want %s", first, err, hashA)
	}
	if downloader.hits.Load() != 1 {
		t.Fatalf("media server hits = %d, want 1", downloader.hits.Load())
	}

	// 模拟事件携带更新后的 MediaHash，但媒体服务仍返回旧内容：必须拒绝，不能返回缓存 A。
	mismatchReq := req
	mismatchReq.Hash = hashB
	if _, err := inbound.Download(ctx, mismatchReq); !errors.Is(err, media.ErrHashMismatch) {
		t.Fatalf("mismatched expected hash err = %v, want ErrHashMismatch", err)
	}
	if downloader.hits.Load() != 2 {
		t.Fatalf("media server hits after mismatch = %d, want 2 (refetch)", downloader.hits.Load())
	}
	if stats := cache.Store.Stats(); stats.Entries != 1 || stats.InboundCacheHits != 0 || stats.InboundFailures != 1 {
		t.Fatalf("stats after mismatch = %+v", stats)
	}
	if _, err := cache.Store.Get(ctx, media.Ref{Hash: hashB}); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("mismatched content cached: %v", err)
	}
	if got, err := cache.Store.Get(ctx, media.Ref{Hash: hashA}); err != nil || string(got) != string(dataA) {
		t.Fatalf("cached A corrupted: %q, %v", got, err)
	}

	// 媒体服务内容更新为 B：同一预期 hash 重试重新下载并成功写入缓存。
	current.Store(dataB)
	retried, err := inbound.Download(ctx, mismatchReq)
	if err != nil || retried.Hash != hashB {
		t.Fatalf("retry Download = %+v, %v; want %s", retried, err, hashB)
	}
	if downloader.hits.Load() != 3 {
		t.Fatalf("media server hits after retry = %d, want 3", downloader.hits.Load())
	}
	stats := cache.Store.Stats()
	if stats.Entries != 2 || stats.InboundSuccess != 2 || stats.InboundFailures != 1 || stats.InboundCacheHits != 0 {
		t.Fatalf("stats after retry = %+v", stats)
	}
	prepared, err := media.PrepareEffect(ctx, cache.Store, effect.Effect{
		Message: effect.Message{Segments: []event.Segment{{
			Type:      event.SegmentImage,
			URL:       req.URL,
			MediaHash: hashB,
			MIME:      retried.MIME,
			Size:      retried.Size,
		}}},
	})
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	if got := prepared.Message.Segments[0].MediaHash; got != hashB {
		t.Fatalf("prepared segment hash = %q, want %q (must not keep stale A %q)", got, hashB, hashA)
	}
	if got, err := cache.Store.Get(ctx, retried); err != nil || string(got) != string(dataB) {
		t.Fatalf("cached B = %q, %v", got, err)
	}
	byHash, err := inbound.Download(ctx, mismatchReq)
	if err != nil || byHash != retried {
		t.Fatalf("cached retry = %+v, %v; want %+v", byHash, err, retried)
	}
	if downloader.hits.Load() != 3 {
		t.Fatalf("cache hit retriggered download: hits=%d", downloader.hits.Load())
	}
	if stats := cache.Store.Stats(); stats.InboundCacheHits != 1 {
		t.Fatalf("cache hits = %d, want 1", stats.InboundCacheHits)
	}
}
