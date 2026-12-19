package integration

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/telegram"
	"github.com/KomeiDiSanXian/remilia/v2/transport/wechat"
)

type inboundUploadFunc func(context.Context, transport.Media) (string, error)

func (f inboundUploadFunc) UploadMedia(ctx context.Context, m transport.Media) (string, error) {
	return f(ctx, m)
}

// TestInboundMediaDownloadCacheOutboundReferenceFlow 覆盖 #433 的端到端本地
// fixture：企业微信入站事件 -> MediaDownloader 下载/解密 -> 内容寻址缓存 ->
// effect 只保存 MediaHash -> 跨平台出站上传从缓存取字节（不再访问网络） ->
// 重启后同一来源缓存命中不重复下载。
func TestInboundMediaDownloadCacheOutboundReferenceFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	plain := []byte("\x89PNG\r\n\x1a\ninbound-e2e-media-payload")
	cipherText := encryptInboundFixture(t, key, plain)
	mediaKey := base64.StdEncoding.EncodeToString(key)

	var mediaHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/media/photo.png" {
			http.NotFound(w, r)
			return
		}
		mediaHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(cipherText)
	}))
	t.Cleanup(server.Close)

	account := identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"}
	adapter, err := wechat.New(wechat.Config{
		Account: account,
		BotID:   "bot",
		Mode:    wechat.ModeWS,
		Secret:  "secret",
	})
	if err != nil {
		t.Fatalf("wechat.New: %v", err)
	}
	payload := []byte(`{"msgid":"m-e2e","create_time":1700000000,"chatid":"g1","chattype":"group",` +
		`"from":{"userid":"u1"},"msgtype":"image","image":{"url":"` + server.URL + `/media/photo.png","aeskey":"` + mediaKey + `"}}`)
	ev, err := adapter.Decode(transport.Delivery{Receipt: "wechat-e2e", Raw: transport.RawEvent{Payload: payload}})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(ev.Segments) != 1 || ev.Segments[0].Type != event.SegmentImage || ev.Segments[0].URL != server.URL+"/media/photo.png" {
		t.Fatalf("decoded segments = %+v", ev.Segments)
	}
	var aesKey string
	rawKey, ok := ev.Segments[0].Extra["aeskey"]
	if !ok || jsonx.Unmarshal(rawKey, &aesKey) != nil || aesKey != mediaKey {
		t.Fatalf("segment aeskey extra = %s / %q", rawKey, aesKey)
	}

	cacheDir := t.TempDir()
	cache, err := media.NewCache(media.Config{Dir: cacheDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	inbound, err := media.NewInboundDownloader(cache.Store, adapter)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	req := media.InboundRequest{
		Platform: ev.Platform,
		Account:  ev.Account,
		URL:      ev.Segments[0].URL,
		AESKey:   aesKey,
		MIME:     ev.Segments[0].MIME,
		Filename: ev.Segments[0].Name,
	}
	ref, err := inbound.Download(ctx, req)
	if err != nil {
		t.Fatalf("inbound Download: %v", err)
	}
	wantHash := media.HashBytes(plain)
	if ref.Hash != wantHash || ref.Size != int64(len(plain)) || ref.MIME != "image/png" || ref.Name != "photo.png" {
		t.Fatalf("ref = %+v", ref)
	}
	if mediaHits.Load() != 1 {
		t.Fatalf("media server hits = %d, want 1", mediaHits.Load())
	}
	cached, err := cache.Store.Get(ctx, ref)
	if err != nil || !bytes.Equal(cached, plain) {
		t.Fatalf("cached bytes = %q, %v", cached, err)
	}

	// 出站 effect 只引用 MediaHash；即使没有 URL/file_path，也能由缓存补齐引用。
	outbound := effect.Effect{
		ID: "out-e2e", DedupKey: "out-e2e", ShardKey: "s",
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "g1", IsGroup: true},
		Message: effect.Message{Segments: []event.Segment{{
			Type: event.SegmentImage, MediaHash: ref.Hash, MIME: ref.MIME, Size: ref.Size,
		}}},
	}
	prepared, err := media.PrepareEffect(ctx, cache.Store, outbound)
	if err != nil {
		t.Fatalf("PrepareEffect: %v", err)
	}
	if prepared.Message.MediaHash != ref.Hash || prepared.Message.Segments[0].MediaHash != ref.Hash {
		t.Fatalf("prepared effect missing MediaHash: %+v", prepared.Message)
	}
	if raw, err := jsonx.Marshal(prepared); err != nil {
		t.Fatalf("marshal effect: %v", err)
	} else if bytes.Contains(raw, plain) || bytes.Contains(raw, cipherText) {
		t.Fatal("effect serialization contains media bytes")
	}

	// 跨平台出站复用：上传器只拿到 Hash，从内容缓存读取字节，不重新下载。
	var uploadedHash string
	var uploadedBytes []byte
	uploader, err := media.NewUploader(media.UploaderConfig{
		Store: cache.Store,
		Cache: cache.Uploads,
		Uploader: inboundUploadFunc(func(_ context.Context, m transport.Media) (string, error) {
			uploadedHash = m.Hash
			uploadedBytes = bytes.Clone(m.Data)
			return "platform-b-media-id", nil
		}),
	})
	if err != nil {
		t.Fatalf("media.NewUploader: %v", err)
	}
	mediaID, err := uploader.Upload(ctx, "satori", "account-2", transport.Media{Hash: ref.Hash})
	if err != nil {
		t.Fatalf("Upload by hash: %v", err)
	}
	if mediaID != "platform-b-media-id" || uploadedHash != ref.Hash || !bytes.Equal(uploadedBytes, plain) {
		t.Fatalf("outbound reuse = id %q hash %q bytes %q", mediaID, uploadedHash, uploadedBytes)
	}
	if mediaHits.Load() != 1 {
		t.Fatalf("outbound reuse triggered extra download: hits=%d", mediaHits.Load())
	}

	// 重启缓存后，同一来源再次下载必须命中 SourceKey，不重新访问媒体服务。
	if err := cache.Close(); err != nil {
		t.Fatalf("cache.Close: %v", err)
	}
	reopened, err := media.NewCache(media.Config{Dir: cacheDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("reopen cache: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restarted, err := media.NewInboundDownloader(reopened.Store, adapter)
	if err != nil {
		t.Fatalf("NewInboundDownloader restart: %v", err)
	}
	afterRestart, err := restarted.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download after restart: %v", err)
	}
	if afterRestart != ref {
		t.Fatalf("after restart ref = %+v, want %+v", afterRestart, ref)
	}
	if mediaHits.Load() != 1 {
		t.Fatalf("restart cache hit downloaded again: hits=%d", mediaHits.Load())
	}
	if stats := reopened.Stats(); stats.InboundCacheHits != 1 || stats.InboundAttempts != 1 {
		t.Fatalf("reopened stats = %+v", stats)
	}
}

// TestInboundMediaTelegramGetFileTimeoutBoundsPipelineAndRetry 对应 #544：
// 媒体入站管线通过 Telegram 适配器下载时，短 Timeout 必须约束阻塞的 getFile
// 阶段并返回脱敏 typed deadline 错误，不写入部分缓存；服务恢复后重试成功。
func TestInboundMediaTelegramGetFileTimeoutBoundsPipelineAndRetry(t *testing.T) {
	const token = "SECRET-TOKEN-544-PIPE"
	plain := []byte("\x89PNG\r\n\x1a\ntelegram-pipeline-media")
	var getFileCalls atomic.Int32
	var fileHits atomic.Int32
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, canceledOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			_, _ = io.Copy(io.Discard, r.Body)
			if getFileCalls.Add(1) == 1 {
				startedOnce.Do(func() { close(started) })
				select {
				case <-r.Context().Done():
					canceledOnce.Do(func() { close(canceled) })
				case <-release:
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/a.jpg"}}`))
		case strings.HasSuffix(r.URL.Path, "/file/bot"+token+"/photos/a.jpg"):
			fileHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(plain)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	adapter, err := telegram.New(telegram.Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "telegram", Account: "1"},
		Token:      token,
		BaseURL:    server.URL,
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("telegram.New: %v", err)
	}
	cache, err := media.NewCache(media.Config{Dir: t.TempDir(), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	inbound, err := media.NewInboundDownloader(cache.Store, adapter)
	if err != nil {
		t.Fatalf("NewInboundDownloader: %v", err)
	}
	req := media.InboundRequest{
		Platform: "telegram",
		Account:  "1",
		MediaID:  "file-544",
		Timeout:  100 * time.Millisecond,
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := inbound.Download(context.Background(), req)
		errCh <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request did not reach fake Telegram server")
	}
	var timeoutErr error
	select {
	case timeoutErr = <-errCh:
	case <-time.After(2 * time.Second):
		t.Fatal("media pipeline ignored req.Timeout while getFile was blocked")
	}
	if !errors.Is(timeoutErr, transport.ErrMediaDownload) || !errors.Is(timeoutErr, context.DeadlineExceeded) {
		t.Fatalf("pipeline timeout err = %v, want ErrMediaDownload wrapping context.DeadlineExceeded", timeoutErr)
	}
	for _, secret := range []string{token, "bot" + token, server.URL, "/bot"} {
		if strings.Contains(timeoutErr.Error(), secret) {
			t.Fatalf("pipeline timeout error leaked %q: %v", secret, timeoutErr)
		}
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("getFile request was not canceled at req.Timeout")
	}
	if stats := cache.Store.Stats(); stats.Entries != 0 || stats.InboundFailures != 1 || stats.InboundSuccess != 0 {
		t.Fatalf("stats after timeout = %+v, want no cached entry and one failure", stats)
	}
	if fileHits.Load() != 0 {
		t.Fatalf("file download hits after getFile timeout = %d, want 0", fileHits.Load())
	}

	retryReq := req
	retryReq.Timeout = 5 * time.Second
	ref, err := inbound.Download(context.Background(), retryReq)
	if err != nil {
		t.Fatalf("retry Download: %v", err)
	}
	if ref.Hash != media.HashBytes(plain) || ref.Size != int64(len(plain)) || ref.MIME != "image/png" || ref.Name != "a.jpg" {
		t.Fatalf("retry ref = %+v", ref)
	}
	if getFileCalls.Load() != 2 || fileHits.Load() != 1 {
		t.Fatalf("retry calls getFile=%d file=%d, want 2/1", getFileCalls.Load(), fileHits.Load())
	}
	if stats := cache.Store.Stats(); stats.Entries != 1 || stats.InboundSuccess != 1 {
		t.Fatalf("stats after retry = %+v, want one cached entry", stats)
	}
}

func encryptInboundFixture(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	padded := append([]byte(nil), plain...)
	if rem := len(padded) % 32; rem != 0 {
		pad := 32 - rem
		padded = append(padded, bytes.Repeat([]byte{byte(pad)}, pad)...)
	} else {
		padded = append(padded, bytes.Repeat([]byte{32}, 32)...)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, padded)
	return out
}
