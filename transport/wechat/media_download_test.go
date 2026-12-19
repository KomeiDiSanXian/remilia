package wechat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func newMediaDownloadAdapter(t *testing.T, client *http.Client) *Adapter {
	t.Helper()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:      "bot",
		Mode:       ModeWS,
		Secret:     "secret",
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func newMediaKey(t *testing.T) ([]byte, string) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return key, base64.StdEncoding.EncodeToString(key)
}

// TestDownloadInboundMediaDecryptsAndReturnsMetadata 验证统一接口成功路径：
// 下载加密媒体、按 aeskey 解密、返回 hash/MIME/filename/size 并透传请求头。
func TestDownloadInboundMediaDecryptsAndReturnsMetadata(t *testing.T) {
	key, mediaKey := newMediaKey(t)
	plain := []byte("\x89PNG\r\n\x1a\ninbound-media-payload")
	encrypted := encryptMediaPayload(t, key, plain)
	var gotHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader.Store(r.Header.Get("X-Adapter"))
		if r.URL.Path != "/photo.png" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(encrypted)
	}))
	t.Cleanup(srv.Close)

	a := newMediaDownloadAdapter(t, nil)
	result, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
		URL:     srv.URL + "/photo.png",
		AESKey:  mediaKey,
		Headers: map[string]string{"X-Adapter": "remilia"},
	})
	if err != nil {
		t.Fatalf("DownloadInboundMedia: %v", err)
	}
	if !bytes.Equal(result.Data, plain) {
		t.Fatalf("data = %q, want %q", result.Data, plain)
	}
	want := transport.NewMediaDownloadResult(plain, "image/png", "photo.png")
	if result.Hash != want.Hash || result.Size != want.Size || result.MIME != "image/png" || result.Filename != "photo.png" {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if got, _ := gotHeader.Load().(string); got != "remilia" {
		t.Fatalf("X-Adapter = %q", got)
	}
	rc, err := result.Reader(context.Background())
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	defer rc.Close()
}

// TestDownloadInboundMediaRejectsInvalidAndOversize 验证空 URL、404（过期/无效
// 地址）返回 typed ErrMediaInvalid，超限返回 ErrMediaTooLarge。
func TestDownloadInboundMediaRejectsInvalidAndOversize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("secret-response-body"))
			return
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
	}))
	t.Cleanup(srv.Close)
	a := newMediaDownloadAdapter(t, nil)

	if _, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{}); !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("empty request err = %v, want ErrMediaInvalid", err)
	}
	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/missing"})
	if !errors.Is(err, transport.ErrMediaInvalid) {
		t.Fatalf("404 err = %v, want ErrMediaInvalid", err)
	}
	if strings.Contains(err.Error(), "secret-response-body") {
		t.Fatalf("404 error leaked response body: %v", err)
	}
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/big", MaxBytes: 8})
	if !errors.Is(err, transport.ErrMediaTooLarge) {
		t.Fatalf("oversize err = %v, want ErrMediaTooLarge", err)
	}
}

// TestDownloadInboundMediaDecryptFailureRedactsKey 验证坏密钥/坏密文返回 typed
// ErrMediaDecrypt，且错误文本不包含 aeskey 原文。
func TestDownloadInboundMediaDecryptFailureRedactsKey(t *testing.T) {
	// 固定确定性密钥/密文：CBC 错误密钥解出的明文有约 1/256 概率碰巧满足填充校验，
	// 随机生成错误密钥会让该测试偶发假通过（#429/#511 全量测试发现）；固定值保证稳定失败。
	key := bytes.Repeat([]byte{0x11}, 32)
	wrongKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 32))
	cipher := encryptMediaPayload(t, key, []byte("payload"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/truncated":
			_, _ = w.Write(cipher[:len(cipher)-3])
		default:
			_, _ = w.Write(cipher)
		}
	}))
	t.Cleanup(srv.Close)
	a := newMediaDownloadAdapter(t, nil)

	_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/wrong", AESKey: wrongKey})
	if !errors.Is(err, transport.ErrMediaDecrypt) {
		t.Fatalf("wrong key err = %v, want ErrMediaDecrypt", err)
	}
	if strings.Contains(err.Error(), wrongKey) {
		t.Fatalf("decrypt error leaked aeskey: %v", err)
	}
	malformed := "not-a-valid-key-%%%"
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/wrong", AESKey: malformed})
	if !errors.Is(err, transport.ErrMediaDecrypt) || strings.Contains(err.Error(), malformed) {
		t.Fatalf("malformed key err = %v", err)
	}
	_, err = a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: srv.URL + "/truncated", AESKey: wrongKey})
	if !errors.Is(err, transport.ErrMediaDecrypt) {
		t.Fatalf("truncated ciphertext err = %v, want ErrMediaDecrypt", err)
	}
}

// TestDownloadInboundMediaCancelAndRedirectPolicy 验证读取中取消及时返回，以及
// 适配器使用的 HTTPClient 仍受 HTTPS→HTTP 降级重定向策略约束。
func TestDownloadInboundMediaCancelAndRedirectPolicy(t *testing.T) {
	t.Run("cancel-mid-stream", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(started)
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		a := newMediaDownloadAdapter(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: srv.URL + "/stream"})
			errCh <- err
		}()
		<-started
		cancel()
		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	})

	t.Run("https-downgrade-rejected", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte("plain"))
		}))
		t.Cleanup(target.Close)
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/media", http.StatusFound)
		}))
		t.Cleanup(tlsSrv.Close)
		a := newMediaDownloadAdapter(t, tlsSrv.Client())
		_, err := a.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{URL: tlsSrv.URL + "/media"})
		if !errors.Is(err, transport.ErrMediaDownload) || !strings.Contains(err.Error(), "downgrades https to http") {
			t.Fatalf("downgrade err = %v", err)
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("downgrade target hit %d times", hits)
		}
	})
}
