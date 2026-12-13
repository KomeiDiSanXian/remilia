package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestBuildTransportWithMediaWiresSatoriCache 验证 app 层把媒体缓存传给
// Satori 适配器：同一账号重复 UploadMedia 只请求一次 upload.create（#238）。
func TestBuildTransportWithMediaWiresSatoriCache(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"file":"https://cdn.example.com/x"}`))
	}))
	defer srv.Close()

	cfg := &Config{Media: MediaConfig{Dir: t.TempDir()}}
	cache, err := BuildMedia(cfg)
	if err != nil {
		t.Fatalf("BuildMedia: %v", err)
	}
	defer cache.Close()
	ac := AccountConfig{
		Tenant:   "t",
		Platform: "satori",
		Account:  "a",
		Satori:   SatoriConfig{ServerURL: srv.URL, Mode: "ws"},
	}
	_, _, sink, err := BuildTransportWithMedia(ac, cache)
	if err != nil {
		t.Fatalf("BuildTransportWithMedia: %v", err)
	}
	uploader, ok := sink.(transport.MediaUploader)
	if !ok {
		t.Fatalf("sink %T does not implement transport.MediaUploader", sink)
	}
	m := transport.Media{Data: []byte("same image bytes"), MIME: "image/png", Name: "a.png"}
	for range 2 {
		if _, err := uploader.UploadMedia(context.Background(), m); err != nil {
			t.Fatalf("UploadMedia: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upload.create calls = %d, want 1", got)
	}

	// 未传缓存的构造路径必须保持旧行为。
	_, _, plainSink, err := BuildTransport(ac)
	if err != nil {
		t.Fatalf("BuildTransport: %v", err)
	}
	plainUploader := plainSink.(transport.MediaUploader)
	if _, err := plainUploader.UploadMedia(context.Background(), m); err != nil {
		t.Fatalf("plain UploadMedia: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls without media cache = %d, want 2", got)
	}
}
