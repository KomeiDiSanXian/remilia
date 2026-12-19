package media

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newInboundHashStore569(t *testing.T, backend string) Store {
	t.Helper()
	switch backend {
	case "file":
		store, err := Open(Config{Dir: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	case "object":
		f := newFakeS3(t, "inbound-569")
		return newObjectTestCache(t, f, "inbound569", nil).Store
	default:
		t.Fatalf("unknown backend %q", backend)
		return nil
	}
}

// TestInboundDownloaderSourceCacheHashValidation569 覆盖 #569：
// 来源键缓存命中但调用方预期 Hash 不一致时，不能返回不匹配的 ref；
// 按未命中重新下载并校验，校验失败返回 ErrHashMismatch，统计不计为缓存命中。
func TestInboundDownloaderSourceCacheHashValidation569(t *testing.T) {
	for _, backend := range []string{"file", "object"} {
		t.Run(backend, func(t *testing.T) {
			dataA := []byte("\x89PNG\r\n\x1a\ninbound-cache-A-569")
			dataB := []byte("\x89PNG\r\n\x1a\ninbound-cache-B-569")
			hashA, hashB := HashBytes(dataA), HashBytes(dataB)
			baseReq := InboundRequest{
				Platform: "p",
				Account:  "a",
				URL:      "https://cdn.example/photo.png?token=secret-569",
			}

			t.Run("mismatch refetches verifies and recovers", func(t *testing.T) {
				store := newInboundHashStore569(t, backend)
				var calls atomic.Int32
				dl := inboundDownloaderFunc(func(_ context.Context, _ transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
					switch calls.Add(1) {
					case 1:
						return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
					case 2:
						return transport.NewMediaDownloadResult(dataB, "image/png", "b.png"), nil
					default:
						return transport.MediaDownloadResult{}, errors.New("unexpected extra download")
					}
				})
				wrapper, err := NewInboundDownloader(store, dl)
				if err != nil {
					t.Fatalf("NewInboundDownloader: %v", err)
				}
				first, err := wrapper.Download(context.Background(), baseReq)
				if err != nil || first.Hash != hashA {
					t.Fatalf("initial Download = %+v, %v; want %s", first, err, hashA)
				}
				reqB := baseReq
				reqB.Hash = "sha256:" + strings.ToUpper(hashB)
				second, err := wrapper.Download(context.Background(), reqB)
				if err != nil {
					t.Fatalf("mismatched source refetch: %v", err)
				}
				if second.Hash != hashB || second.Size != int64(len(dataB)) {
					t.Fatalf("refetched ref = %+v, want hash %s", second, hashB)
				}
				if calls.Load() != 2 {
					t.Fatalf("downloader calls = %d, want 2 (mismatch must refetch)", calls.Load())
				}
				gotB, err := store.Get(context.Background(), Ref{Hash: hashB})
				if err != nil || !bytes.Equal(gotB, dataB) {
					t.Fatalf("cached B = %q, %v", gotB, err)
				}
				gotA, err := store.Get(context.Background(), Ref{Hash: hashA})
				if err != nil || !bytes.Equal(gotA, dataA) {
					t.Fatalf("cached A = %q, %v", gotA, err)
				}
				stats := store.Stats()
				if stats.InboundAttempts != 2 || stats.InboundSuccess != 2 || stats.InboundFailures != 0 ||
					stats.InboundCacheHits != 0 || stats.InboundBytes != int64(len(dataA)+len(dataB)) {
					t.Fatalf("stats after refetch = %+v", stats)
				}
				third, err := wrapper.Download(context.Background(), reqB)
				if err != nil || third != second {
					t.Fatalf("repeat Download after cache = %+v, %v; want %+v", third, err, second)
				}
				if calls.Load() != 2 {
					t.Fatalf("repeat requested downloader: calls=%d", calls.Load())
				}
				stats = store.Stats()
				if stats.InboundAttempts != 3 || stats.InboundSuccess != 3 || stats.InboundCacheHits != 1 {
					t.Fatalf("stats after repeat = %+v", stats)
				}
			})

			t.Run("mismatch refetch still wrong rejects", func(t *testing.T) {
				store := newInboundHashStore569(t, backend)
				var calls atomic.Int32
				dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
					calls.Add(1)
					return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
				})
				wrapper, err := NewInboundDownloader(store, dl)
				if err != nil {
					t.Fatalf("NewInboundDownloader: %v", err)
				}
				first, err := wrapper.Download(context.Background(), baseReq)
				if err != nil || first.Hash != hashA {
					t.Fatalf("initial Download = %+v, %v", first, err)
				}
				reqB := baseReq
				reqB.Hash = hashB
				if _, err := wrapper.Download(context.Background(), reqB); !errors.Is(err, ErrHashMismatch) {
					t.Fatalf("mismatched source Download err = %v, want ErrHashMismatch", err)
				}
				if calls.Load() != 2 {
					t.Fatalf("downloader calls = %d, want 2", calls.Load())
				}
				if _, err := store.Get(context.Background(), Ref{Hash: hashB}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("mismatched content cached: %v", err)
				}
				stats := store.Stats()
				if stats.Entries != 1 || stats.InboundAttempts != 2 || stats.InboundSuccess != 1 ||
					stats.InboundFailures != 1 || stats.InboundCacheHits != 0 || stats.InboundBytes != int64(len(dataA)) {
					t.Fatalf("stats after mismatch = %+v", stats)
				}
				if _, err := wrapper.Download(context.Background(), reqB); !errors.Is(err, ErrHashMismatch) {
					t.Fatalf("repeated mismatch err = %v, want ErrHashMismatch", err)
				}
				if calls.Load() != 3 {
					t.Fatalf("repeated mismatch calls = %d, want 3", calls.Load())
				}
				stats = store.Stats()
				if stats.InboundAttempts != 3 || stats.InboundSuccess != 1 || stats.InboundFailures != 2 || stats.InboundCacheHits != 0 {
					t.Fatalf("stats after repeated mismatch = %+v", stats)
				}
				reqA := baseReq
				reqA.Hash = hashA
				recovered, err := wrapper.Download(context.Background(), reqA)
				if err != nil || recovered.Hash != hashA {
					t.Fatalf("recover by expected hash = %+v, %v", recovered, err)
				}
				if calls.Load() != 3 {
					t.Fatalf("recovery triggered download: calls=%d", calls.Load())
				}
				if stats := store.Stats(); stats.InboundCacheHits != 1 || stats.InboundSuccess != 2 {
					t.Fatalf("stats after recovery = %+v", stats)
				}
			})

			t.Run("matching and no-hash hits unchanged", func(t *testing.T) {
				store := newInboundHashStore569(t, backend)
				var calls atomic.Int32
				dl := inboundDownloaderFunc(func(context.Context, transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
					calls.Add(1)
					return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
				})
				wrapper, err := NewInboundDownloader(store, dl)
				if err != nil {
					t.Fatalf("NewInboundDownloader: %v", err)
				}
				first, err := wrapper.Download(context.Background(), baseReq)
				if err != nil || first.Hash != hashA {
					t.Fatalf("initial Download = %+v, %v", first, err)
				}
				reqA := baseReq
				reqA.Hash = hashA
				byHash, err := wrapper.Download(context.Background(), reqA)
				if err != nil || byHash != first {
					t.Fatalf("same-hash cache hit = %+v, %v; want %+v", byHash, err, first)
				}
				bySource, err := wrapper.Download(context.Background(), baseReq)
				if err != nil || bySource != first {
					t.Fatalf("no-hash cache hit = %+v, %v; want %+v", bySource, err, first)
				}
				if calls.Load() != 1 {
					t.Fatalf("cache hits triggered download: calls=%d", calls.Load())
				}
				stats := store.Stats()
				if stats.InboundAttempts != 3 || stats.InboundSuccess != 3 || stats.InboundFailures != 0 ||
					stats.InboundCacheHits != 2 || stats.InboundBytes != int64(len(dataA)) {
					t.Fatalf("stats = %+v", stats)
				}
			})

			t.Run("same URL different AESKey stays isolated", func(t *testing.T) {
				store := newInboundHashStore569(t, backend)
				var calls atomic.Int32
				dl := inboundDownloaderFunc(func(_ context.Context, req transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
					calls.Add(1)
					if req.AESKey == "key-1" {
						return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
					}
					return transport.NewMediaDownloadResult(dataB, "image/png", "b.png"), nil
				})
				wrapper, err := NewInboundDownloader(store, dl)
				if err != nil {
					t.Fatalf("NewInboundDownloader: %v", err)
				}
				req1 := baseReq
				req1.AESKey = "key-1"
				ref1, err := wrapper.Download(context.Background(), req1)
				if err != nil || ref1.Hash != hashA {
					t.Fatalf("key-1 Download = %+v, %v", ref1, err)
				}
				req2 := baseReq
				req2.AESKey = "key-2"
				ref2, err := wrapper.Download(context.Background(), req2)
				if err != nil || ref2.Hash != hashB {
					t.Fatalf("key-2 Download = %+v, %v", ref2, err)
				}
				if calls.Load() != 2 {
					t.Fatalf("different AESKey reused source cache: calls=%d", calls.Load())
				}
				if stats := store.Stats(); stats.InboundCacheHits != 0 || stats.InboundSuccess != 2 {
					t.Fatalf("stats = %+v", stats)
				}
			})
		})
	}
}

// TestInboundDownloaderFlightFollowerExpectedHash569 验证共享同一来源 flight 的
// follower 也必须校验 expected hash，不匹配时返回 ErrHashMismatch 而不是 leader 的 ref。
func TestInboundDownloaderFlightFollowerExpectedHash569(t *testing.T) {
	for _, backend := range []string{"file", "object"} {
		t.Run(backend, func(t *testing.T) {
			store := newInboundHashStore569(t, backend)
			dataA := []byte("flight-content-A-569")
			hashA, hashB := HashBytes(dataA), HashBytes([]byte("flight-content-B-569"))
			started := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			dl := inboundDownloaderFunc(func(ctx context.Context, _ transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
				calls.Add(1)
				close(started)
				select {
				case <-release:
					return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
				case <-ctx.Done():
					return transport.MediaDownloadResult{}, ctx.Err()
				}
			})
			wrapper, err := NewInboundDownloader(store, dl)
			if err != nil {
				t.Fatalf("NewInboundDownloader: %v", err)
			}
			waiters := make(chan struct{}, 2)
			wrapper.flightWaitHook = func() { waiters <- struct{}{} }
			baseReq := InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/flight.png"}
			type result struct {
				ref Ref
				err error
			}
			leaderCh := make(chan result, 1)
			go func() {
				ref, err := wrapper.Download(context.Background(), baseReq)
				leaderCh <- result{ref: ref, err: err}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("leader download did not start (deadlock guard)")
			}
			matchCh := make(chan result, 1)
			mismatchCh := make(chan result, 1)
			go func() {
				req := baseReq
				req.Hash = hashA
				ref, err := wrapper.Download(context.Background(), req)
				matchCh <- result{ref: ref, err: err}
			}()
			go func() {
				req := baseReq
				req.Hash = hashB
				ref, err := wrapper.Download(context.Background(), req)
				mismatchCh <- result{ref: ref, err: err}
			}()
			for range 2 {
				select {
				case <-waiters:
				case <-time.After(5 * time.Second):
					t.Fatal("follower did not wait on flight (deadlock guard)")
				}
			}
			close(release)
			leader := <-leaderCh
			match := <-matchCh
			mismatch := <-mismatchCh
			if leader.err != nil || leader.ref.Hash != hashA {
				t.Fatalf("leader = %+v", leader)
			}
			if match.err != nil || match.ref.Hash != hashA {
				t.Fatalf("matching follower = %+v", match)
			}
			if !errors.Is(mismatch.err, ErrHashMismatch) || mismatch.ref != (Ref{}) {
				t.Fatalf("mismatched follower = %+v, want ErrHashMismatch without ref", mismatch)
			}
			if calls.Load() != 1 {
				t.Fatalf("downloader calls = %d, want 1 shared flight", calls.Load())
			}
			stats := store.Stats()
			if stats.Entries != 1 || stats.InboundAttempts != 3 || stats.InboundSuccess != 2 ||
				stats.InboundFailures != 1 || stats.InboundCacheHits != 0 || stats.InboundBytes != int64(len(dataA)) {
				t.Fatalf("stats = %+v", stats)
			}
		})
	}
}

// TestInboundDownloaderFlightFollowerCancellation569 验证等待中的 follower 取消后
// 返回 context 错误，leader 完成时 inflight 映射清理干净，后续请求可正常命中。
func TestInboundDownloaderFlightFollowerCancellation569(t *testing.T) {
	store := newInboundHashStore569(t, "file")
	dataA := []byte("cancel-flight-A-569")
	hashA, hashB := HashBytes(dataA), HashBytes([]byte("cancel-flight-B-569"))
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	dl := inboundDownloaderFunc(func(ctx context.Context, _ transport.MediaDownloadRequest) (transport.MediaDownloadResult, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return transport.NewMediaDownloadResult(dataA, "image/png", "a.png"), nil
		case <-ctx.Done():
			return transport.MediaDownloadResult{}, ctx.Err()
		}
	})
	wrapper, err := NewInboundDownloader(store, dl)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	waiting := make(chan struct{}, 1)
	wrapper.flightWaitHook = func() { waiting <- struct{}{} }
	baseReq := InboundRequest{Platform: "p", Account: "a", URL: "https://cdn.example/cancel-flight.png"}
	leaderCh := make(chan error, 1)
	go func() {
		_, err := wrapper.Download(context.Background(), baseReq)
		leaderCh <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("leader download did not start (deadlock guard)")
	}
	followerCtx, cancelFollower := context.WithCancel(context.Background())
	followerErr := make(chan error, 1)
	go func() {
		req := baseReq
		req.Hash = hashB
		_, err := wrapper.Download(followerCtx, req)
		followerErr <- err
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("follower did not enter flight wait (deadlock guard)")
	}
	cancelFollower()
	select {
	case err := <-followerErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled follower err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled follower did not return (deadlock guard)")
	}
	close(release)
	select {
	case err := <-leaderCh:
		if err != nil {
			t.Fatalf("leader Download: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not finish (deadlock guard)")
	}
	wrapper.mu.Lock()
	inflight := len(wrapper.inflight)
	wrapper.mu.Unlock()
	if inflight != 0 {
		t.Fatalf("inflight map leak after flight release: %d", inflight)
	}
	reqA := baseReq
	reqA.Hash = hashA
	got, err := wrapper.Download(context.Background(), reqA)
	if err != nil || got.Hash != hashA {
		t.Fatalf("post-cancel cache hit = %+v, %v", got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("post-cancel cache hit triggered download: calls=%d", calls.Load())
	}
	stats := store.Stats()
	if stats.InboundAttempts != 3 || stats.InboundSuccess != 2 || stats.InboundFailures != 1 || stats.InboundCacheHits != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}
