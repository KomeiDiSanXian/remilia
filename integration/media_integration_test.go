package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/effect/fileoutbox"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/runtime"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/mock"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
)

// TestMediaRuntimePrepareAndTransportUploadReuse covers Runtime.Emit ->
// media.PrepareEffect -> content-addressed cache (file bytes never in outbox)
// -> real file outbox -> real Satori transport upload wrapper reusing the
// persisted upload cache even after the content object was evicted.
func TestMediaRuntimePrepareAndTransportUploadReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cache, err := media.NewCache(media.Config{Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	var uploadCalls atomic.Int32
	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/upload.create" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		uploadCalls.Add(1)
		_, _ = io.WriteString(w, `{"file":"https://cdn.example/uploaded.png"}`)
	}))
	defer uploadServer.Close()

	adapter, err := satori.New(satori.Config{
		Account:    testAccount,
		ServerURL:  uploadServer.URL,
		Token:      "tok",
		MediaCache: cache,
	})
	if err != nil {
		t.Fatalf("satori.New: %v", err)
	}

	data := []byte("\x89PNG\r\n\x1a\nMEDIA-INTEGRATION-PAYLOAD-399")
	mediaPath := filepath.Join(t.TempDir(), "payload.png")
	if err := os.WriteFile(mediaPath, data, 0o600); err != nil {
		t.Fatalf("WriteFile media: %v", err)
	}
	wantHash := media.HashBytes(data)
	quotedPath, err := jsonx.Marshal(mediaPath)
	if err != nil {
		t.Fatalf("marshal path: %v", err)
	}

	type sendResult struct {
		url            string
		hash           string
		contentMissing bool
		rawBytesInJSON bool
		err            error
	}
	results := make(chan sendResult, 2)
	uploadStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callSeq atomic.Int32
	closeStarted := func() {
		select {
		case <-uploadStarted:
		default:
			close(uploadStarted)
		}
	}

	w, err := wal.Open(t.TempDir())
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	box, err := fileoutbox.Open(ctx, fileoutbox.Config{
		Dir:         t.TempDir(),
		Workers:     1,
		MaxAttempts: 1,
		Send: func(ctx context.Context, e effect.Effect) error {
			seq := callSeq.Add(1)
			fail := func(err error) error {
				results <- sendResult{err: err}
				return err
			}
			if len(e.Message.Segments) != 1 {
				return fail(errors.New("expected single media segment"))
			}
			seg := e.Message.Segments[0]
			if seg.MediaHash != wantHash || e.Message.MediaHash != wantHash {
				return fail(errors.New("media hash not attached before outbox"))
			}
			raw, _ := jsonx.Marshal(e)
			res := sendResult{
				hash:           seg.MediaHash,
				rawBytesInJSON: string(raw) != "" && containsBytes(raw, data),
			}
			if seq == 1 {
				// Pull bytes through the real cache for the first transport upload.
				bytes, err := cache.Store.Get(ctx, media.Ref{Hash: wantHash})
				if err != nil {
					return fail(err)
				}
				closeStarted()
				<-releaseFirst
				url, err := adapter.UploadMedia(ctx, transport.Media{
					Data: bytes,
					MIME: "image/png",
					Name: "payload.png",
					Hash: wantHash,
				})
				if err != nil {
					return fail(err)
				}
				// Simulate content cache eviction/GC after first upload; the
				// transport upload cache must still satisfy the second send.
				if err := cache.Store.Delete(ctx, media.Ref{Hash: wantHash}); err != nil {
					return fail(err)
				}
				res.url = url
				results <- res
				return nil
			}
			if _, err := cache.Store.Get(ctx, media.Ref{Hash: wantHash}); errors.Is(err, media.ErrNotFound) {
				res.contentMissing = true
			}
			url, err := adapter.UploadMedia(ctx, transport.Media{
				Data: data,
				Hash: wantHash,
				MIME: "image/png",
				Name: "payload.png",
			})
			if err != nil {
				return fail(err)
			}
			res.url = url
			results <- res
			return nil
		},
	})
	if err != nil {
		t.Fatalf("fileoutbox.Open: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Account:     testAccount,
		Sources:     []transport.Source{mock.NewSource(testAccount)},
		Codec:       pipelineCodec{account: testAccount},
		Spool:       w,
		Outbox:      box,
		CloseOutbox: true,
		Media:       cache.Store,
		Handler:     runtime.HandlerFunc(func(context.Context, event.Event) error { return nil }),
	})
	if err != nil {
		_ = box.Close(ctx)
		t.Fatalf("runtime.New: %v", err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = box.Close(ctx)
		t.Fatalf("rt.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	})

	segment := event.Segment{
		Type:  event.SegmentImage,
		Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(quotedPath)},
	}
	eff := func(key string) effect.Effect {
		return effect.Effect{
			ID: key, DedupKey: key, ShardKey: "media-shard", Action: effect.ActionSend,
			Chat:    event.Chat{ID: "chat-media"},
			Message: effect.Message{Segments: []event.Segment{segment}},
		}
	}
	if err := rt.Emit(ctx, eff("media-1")); err != nil {
		t.Fatalf("Emit media-1: %v", err)
	}
	recvWithin(t, uploadStarted, "first media send start")
	if err := rt.Emit(ctx, eff("media-2")); err != nil {
		t.Fatalf("Emit media-2: %v", err)
	}
	close(releaseFirst)

	first := recvWithin(t, results, "first upload result")
	second := recvWithin(t, results, "second upload result")
	if first.err != nil || second.err != nil {
		t.Fatalf("send errors = %v / %v", first.err, second.err)
	}
	if first.rawBytesInJSON || second.rawBytesInJSON {
		t.Fatal("effect JSON contained raw media bytes")
	}
	if first.hash != wantHash || second.hash != wantHash {
		t.Fatalf("effect hashes = %q/%q, want %q", first.hash, second.hash, wantHash)
	}
	if first.url != "https://cdn.example/uploaded.png" || second.url != first.url {
		t.Fatalf("uploaded urls = %q / %q", first.url, second.url)
	}
	if !second.contentMissing {
		t.Fatal("second send did not observe evicted content; test setup invalid")
	}
	if got := uploadCalls.Load(); got != 1 {
		t.Fatalf("transport upload HTTP calls = %d, want 1 (cached upload reuse)", got)
	}
	if entry, ok := cache.Uploads.Lookup(testAccount.Platform, testAccount.Account, wantHash); !ok || entry.URL != first.url {
		t.Fatalf("upload cache entry = %+v/%v", entry, ok)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
}

func containsBytes(haystack, needle []byte) bool {
	if len(needle) == 0 || len(haystack) < len(needle) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
