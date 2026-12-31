package media

// #897：入站媒体 owned result 快路径避免第二次复制，同时保持大小/hash/
// nil-empty 与 Open 优先语义的确定性回归测试。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type inboundCaptureStore struct {
	*FileStore
	putData  []byte
	putCalls int
}

func (s *inboundCaptureStore) Put(ctx context.Context, data []byte, meta Meta) (Ref, error) {
	s.putData = data
	s.putCalls++
	return s.FileStore.Put(ctx, data, meta)
}

// TestInboundDownloaderOwnedDataFastPathAvoidsCopy897 验证 owned 结果写入缓存
// 时 InboundDownloader 直接复用 result.Data，不经过 Reader/ReadAll 复制。
func TestInboundDownloaderOwnedDataFastPathAvoidsCopy897(t *testing.T) {
	store, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := &inboundCaptureStore{FileStore: store}

	data := []byte("\x89PNG\r\n\x1a\nowned-inbound-fastpath-897")
	original := bytes.Clone(data)
	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.NewOwnedMediaDownloadResult(data, "image/png", "owned.png"), nil
	})
	wrapper, err := NewInboundDownloader(capture, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	ref, err := wrapper.Download(context.Background(), InboundRequest{
		Platform: "p", Account: "a", URL: "https://cdn.example/owned.png",
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if capture.putCalls != 1 {
		t.Fatalf("Store.Put calls = %d, want 1", capture.putCalls)
	}
	if len(capture.putData) != len(data) || len(data) == 0 || &capture.putData[0] != &data[0] {
		t.Fatal("inbound fast path copied owned result Data before Store.Put")
	}
	if ref.Hash != HashBytes(original) || ref.Size != int64(len(original)) ||
		ref.MIME != "image/png" || ref.Name != "owned.png" {
		t.Fatalf("ref = %+v", ref)
	}
	got, err := store.Get(context.Background(), ref)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("Store.Get = %q, %v", got, err)
	}
	stats := store.Stats()
	if stats.InboundAttempts != 1 || stats.InboundSuccess != 1 || stats.InboundFailures != 0 ||
		stats.InboundBytes != int64(len(original)) {
		t.Fatalf("stats = %+v", stats)
	}
}

// TestInboundDownloaderDataFastPathPreservesValidation897 验证快路径不放宽
// size/hash/大小上限校验，不绕过 Open 优先与非 nil 空数据语义。
func TestInboundDownloaderDataFastPathPreservesValidation897(t *testing.T) {
	newFinder := func(t *testing.T, result transport.MediaDownloadResult) (*FileStore, *InboundDownloader) {
		t.Helper()
		store := newTestStore(t, Config{})
		dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
			return result, nil
		})
		wrapper, err := NewInboundDownloader(store, dl)
		if err != nil {
			t.Fatalf("NewInboundDownloader: %v", err)
		}
		return store, wrapper
	}

	t.Run("owned-data-size-mismatch", func(t *testing.T) {
		data := []byte("owned-size-mismatch-897")
		result := transport.NewOwnedMediaDownloadResult(bytes.Clone(data), "image/png", "a.png")
		result.Size++
		store, wrapper := newFinder(t, result)
		_, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/a.png",
		})
		if !errors.Is(err, ErrIncomplete) {
			t.Fatalf("err = %v, want ErrIncomplete", err)
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 {
			t.Fatalf("mismatched size wrote cache: %+v", stats)
		}
	})

	t.Run("owned-data-hash-mismatch", func(t *testing.T) {
		data := []byte("owned-hash-mismatch-897")
		result := transport.NewOwnedMediaDownloadResult(bytes.Clone(data), "image/png", "a.png")
		result.Hash = strings.Repeat("0", 64)
		store, wrapper := newFinder(t, result)
		_, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/a.png",
		})
		if !errors.Is(err, ErrHashMismatch) {
			t.Fatalf("err = %v, want ErrHashMismatch", err)
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 {
			t.Fatalf("mismatched hash wrote cache: %+v", stats)
		}
	})

	t.Run("owned-data-actual-length-oversize", func(t *testing.T) {
		// Size 声明很小但 Data 实际超限，快路径仍需检查实际 len(data) 上限。
		data := bytes.Repeat([]byte("x"), 16)
		result := transport.MediaDownloadResult{
			Hash: HashBytes(data), Size: 4, Data: data,
		}
		store, wrapper := newFinder(t, result)
		_, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/a.png", MaxBytes: 8,
		})
		if !errors.Is(err, ErrTooLarge) || !errors.Is(err, transport.ErrMediaTooLarge) {
			t.Fatalf("err = %v, want ErrTooLarge + transport.ErrMediaTooLarge", err)
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 {
			t.Fatalf("oversize data wrote cache: %+v", stats)
		}
	})

	t.Run("nil-data-without-open-still-rejected", func(t *testing.T) {
		result := transport.MediaDownloadResult{Hash: HashBytes(nil), Size: 0}
		store, wrapper := newFinder(t, result)
		if _, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/a.png",
		}); err == nil {
			t.Fatal("nil Data without Open was accepted by fast path")
		}
		if stats := store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 {
			t.Fatalf("nil-data result changed cache: %+v", stats)
		}
	})

	t.Run("open-takes-precedence-over-data", func(t *testing.T) {
		streamed := []byte("streamed-open-897")
		ignored := []byte("ignored-data-897")
		result := transport.MediaDownloadResult{
			Hash: HashBytes(streamed), Size: int64(len(streamed)), Data: ignored,
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(streamed)), nil
			},
		}
		store, wrapper := newFinder(t, result)
		ref, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/a.png",
		})
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		got, err := store.Get(context.Background(), ref)
		if err != nil || !bytes.Equal(got, streamed) {
			t.Fatalf("stored = %q, %v, want Open streamed bytes", got, err)
		}
	})

	t.Run("owned-nil-normalized-empty-stored", func(t *testing.T) {
		result := transport.NewOwnedMediaDownloadResult(nil, "application/octet-stream", "empty.bin")
		store, wrapper := newFinder(t, result)
		ref, err := wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/empty.bin",
		})
		if err != nil {
			t.Fatalf("empty Download: %v", err)
		}
		if ref.Hash != HashBytes(nil) || ref.Size != 0 || ref.Name != "empty.bin" {
			t.Fatalf("empty ref = %+v", ref)
		}
		got, err := store.Get(context.Background(), ref)
		if err != nil || len(got) != 0 {
			t.Fatalf("empty stored = %q, %v", got, err)
		}
	})
}

func measureInboundAllocBytes897(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestInboundDownloaderOwnedDataFastPathAllocation897 用 8 MiB owned 负载测量
// 端到端入站下载分配量：快路径不得额外分配一份完整缓冲（旧 Reader/ReadAll
// 路径会增加约 8 MiB TotalAlloc）。
func TestInboundDownloaderOwnedDataFastPathAllocation897(t *testing.T) {
	const payloadSize = 8 << 20
	data := bytes.Repeat([]byte{0x4d}, payloadSize)
	store, err := Open(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := &inboundCaptureStore{FileStore: store}

	dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		return transport.NewOwnedMediaDownloadResult(data, "application/octet-stream", "owned.bin"), nil
	})
	wrapper, err := NewInboundDownloader(capture, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}

	var (
		ref         Ref
		downloadErr error
	)
	allocated := measureInboundAllocBytes897(func() {
		ref, downloadErr = wrapper.Download(context.Background(), InboundRequest{
			Platform: "p", Account: "a", URL: "https://cdn.example/owned-alloc.bin",
		})
	})
	runtime.KeepAlive(ref)
	runtime.KeepAlive(capture.putData)
	if downloadErr != nil {
		t.Fatalf("Download: %v", downloadErr)
	}
	if ref.Size != payloadSize || ref.Hash != HashBytes(data) {
		t.Fatalf("ref = %+v, want size %d", ref, payloadSize)
	}
	if limit := uint64(payloadSize) / 2; allocated >= limit {
		t.Fatalf("inbound owned fast path allocated %d bytes for %d-byte payload, want < %d (duplicate copy)", allocated, payloadSize, limit)
	}
}
