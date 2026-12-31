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
	"net/url"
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
	"github.com/KomeiDiSanXian/remilia/v2/transport/discord"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/onebot"
	"github.com/KomeiDiSanXian/remilia/v2/transport/qq"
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

// TestInboundMediaFourPlatformsDownloadCacheAndOutboundReference557 覆盖 #557 新增的
// Discord / OneBot / Milky / QQ 官方入站事件 -> 适配器下载/解析 -> 内容寻址缓存 ->
// effect 仅引用 MediaHash 与跨平台上传复用（无需再次下载）。
func TestInboundMediaFourPlatformsDownloadCacheAndOutboundReference557(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type platformCase struct {
		name    string
		payload []byte
		build   func(t *testing.T) (transport.MediaDownloader, transport.Codec, string, string)
		hits    *atomic.Int32
	}
	var discordHits, onebotHits, milkyHits, qqHits atomic.Int32
	const (
		qqToken       = "qq-integration-token-557"
		milkyToken    = "milky-integration-token-557"
		qqSecret      = "qq-integration-secret-557"
		milkyResource = "res-integration-557"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/discord.png":
			discordHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\ndiscord-integration-557"))
		case "/onebot.png":
			onebotHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nonebot-integration-557"))
		case "/api/get_resource_temp_url":
			if r.Header.Get("Authorization") != "Bearer "+milkyToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"url":"http://` + r.Host + `/milky.png"}}`))
		case "/milky.png":
			milkyHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nmilky-integration-557"))
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"` + qqToken + `","expires_in":3600}`))
		case "/qq.png":
			if r.Header.Get("Authorization") != "QQBot "+qqToken {
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			qqHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nqq-integration-557"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	accountFor := func(platform string) identity.AccountRef {
		return identity.AccountRef{Tenant: "t", Platform: platform, Account: "1"}
	}
	cases := []platformCase{
		{
			name: "discord", hits: &discordHits,
			payload: []byte(`{"type":"message_create","channel_id":"c1","guild_id":"g1","occurred_at":"2026-12-19T00:00:00Z","message":{"id":"m1","channel_id":"c1","guild_id":"g1","content":"","author":{"id":"u1","username":"alice"},"attachments":[{"id":"a1","url":"` + server.URL + `/discord.png","filename":"discord.png","content_type":"image/png","size":31}]}}`),
			build: func(t *testing.T) (transport.MediaDownloader, transport.Codec, string, string) {
				a, err := discord.New(discord.Config{Account: accountFor("discord"), Token: "discord-secret-557", Mode: "interactions", ListenAddr: "127.0.0.1:0", PublicKey: strings.Repeat("0", 64)})
				if err != nil {
					t.Fatalf("discord.New: %v", err)
				}
				return a, a, "discord", "1"
			},
		},
		{
			name: "onebot", hits: &onebotHits,
			payload: []byte(`{"post_type":"message","message_type":"group","sub_type":"normal","time":1700000000,"self_id":10001,"message_id":42,"group_id":20002,"user_id":30003,"raw_message":"","message":[{"type":"image","data":{"url":"` + server.URL + `/onebot.png"}}],"sender":{"user_id":30003,"nickname":"alice","role":"member"}}`),
			build: func(t *testing.T) (transport.MediaDownloader, transport.Codec, string, string) {
				a, err := onebot.New(onebot.Config{Account: accountFor("onebot"), Mode: "http_post", ListenAddr: "127.0.0.1:0", APIURL: server.URL})
				if err != nil {
					t.Fatalf("onebot.New: %v", err)
				}
				return a, a, "onebot", "1"
			},
		},
		{
			name: "milky", hits: &milkyHits,
			payload: []byte(`{"event_type":"message_receive","time":1700000000,"data":{"message_scene":"group","peer_id":20002,"message_seq":42,"sender_id":30003,"segments":[{"type":"image","data":{"resource_id":"` + milkyResource + `"}}],"group":{"group_name":"g"},"group_member":{"nickname":"alice","role":"member"}}}`),
			build: func(t *testing.T) (transport.MediaDownloader, transport.Codec, string, string) {
				a, err := milky.New(milky.Config{Account: accountFor("milky"), BaseURL: server.URL, AccessToken: milkyToken})
				if err != nil {
					t.Fatalf("milky.New: %v", err)
				}
				return a, a, "milky", "1"
			},
		},
		{
			name: "qq", hits: &qqHits,
			payload: []byte(`{"id":"evt-qq","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-qq","content":"","timestamp":"2026-12-19T00:00:00Z","group_openid":"g1","author":{"member_openid":"u1","member_nickname":"alice"},"msg_elements":[{"msg_idx":"CUR","content":"","attachments":[{"content_type":"image/png","url":"` + server.URL + `/qq.png","filename":"qq.png"}]}],"message_scene":{"ext":["msg_idx=CUR"]}}}`),
			build: func(t *testing.T) (transport.MediaDownloader, transport.Codec, string, string) {
				mediaURL, err := url.Parse(server.URL)
				if err != nil {
					t.Fatalf("parse server URL: %v", err)
				}
				// #902：测试夹具显式信任本地 httptest 主机；生产默认只信任 QQ 官方媒体域名。
				a, err := qq.New(qq.Config{
					Account: accountFor("qq"), AppID: "app-557", AppSecret: qqSecret, Mode: "ws",
					BaseURL: server.URL, TokenURL: server.URL + "/token",
					TrustedMediaHosts: []string{mediaURL.Hostname()},
				})
				if err != nil {
					t.Fatalf("qq.New: %v", err)
				}
				return a, a, "qq", "1"
			},
		},
	}

	cacheDir := t.TempDir()
	cache, err := media.NewCache(media.Config{Dir: cacheDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	var uploaded string
	uploader, err := media.NewUploader(media.UploaderConfig{
		Store: cache.Store,
		Cache: cache.Uploads,
		Uploader: inboundUploadFunc(func(_ context.Context, m transport.Media) (string, error) {
			uploaded = m.Hash + ":" + string(m.Data)
			return "out-557", nil
		}),
	})
	if err != nil {
		t.Fatalf("media.NewUploader: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			downloader, codec, platform, account := tc.build(t)
			ev, err := codec.Decode(transport.Delivery{Receipt: transport.Receipt("evt-" + tc.name), Raw: transport.RawEvent{Payload: tc.payload}})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			var seg event.Segment
			found := false
			for _, candidate := range ev.Segments {
				if candidate.URL != "" {
					seg = candidate
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("decoded event missing media URL: %+v", ev.Segments)
			}
			inbound, err := media.NewInboundDownloader(cache.Store, downloader)
			if err != nil {
				t.Fatalf("NewInboundDownloader: %v", err)
			}
			req := media.InboundRequest{Platform: platform, Account: account, URL: seg.URL, Filename: seg.Name, MIME: seg.MIME}
			ref, err := inbound.Download(ctx, req)
			if err != nil {
				t.Fatalf("inbound Download: %v", err)
			}
			wantBytes, err := cache.Store.Get(ctx, ref)
			if err != nil || len(wantBytes) == 0 {
				t.Fatalf("cache Get = %q, %v", wantBytes, err)
			}
			if ref.Hash != media.HashBytes(wantBytes) || ref.Size != int64(len(wantBytes)) {
				t.Fatalf("ref = %+v, bytes len %d", ref, len(wantBytes))
			}
			if tc.hits.Load() != 1 {
				t.Fatalf("server hits = %d, want 1", tc.hits.Load())
			}
			// 同一来源再次下载命中缓存，不重复访问平台 mock。
			again, err := inbound.Download(ctx, req)
			if err != nil || again != ref {
				t.Fatalf("cache hit = %+v, %v want %+v", again, err, ref)
			}
			if tc.hits.Load() != 1 {
				t.Fatalf("cache hit re-downloaded: hits=%d", tc.hits.Load())
			}
			// 出站引用只保存 hash；上传器从缓存取字节并复用缓存结果。
			eff := effect.Effect{
				ID: "out-" + tc.name, DedupKey: "out-" + tc.name, ShardKey: "s", Action: effect.ActionSend,
				Chat: event.Chat{ID: "c1", IsGroup: true},
				Message: effect.Message{Segments: []event.Segment{{
					Type: seg.Type, MediaHash: ref.Hash, MIME: ref.MIME, Size: ref.Size,
				}}},
			}
			prepared, err := media.PrepareEffect(ctx, cache.Store, eff)
			if err != nil {
				t.Fatalf("PrepareEffect: %v", err)
			}
			if raw, err := jsonx.Marshal(prepared); err != nil || bytes.Contains(raw, wantBytes) {
				t.Fatalf("effect serialization leaked media bytes or failed: %v", err)
			}
			uploaded = ""
			id, err := uploader.Upload(ctx, tc.name+"-out", "account-2", transport.Media{Hash: ref.Hash})
			if err != nil || id != "out-557" || uploaded == "" || !strings.HasPrefix(uploaded, ref.Hash+":") {
				t.Fatalf("outbound upload = %q, %q, %v", id, uploaded, err)
			}
		})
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
