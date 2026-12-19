package wechat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type kindUploadServer struct {
	mu       sync.Mutex
	uploads  []uploadInitRequest
	byID     map[string]uploadInitRequest
	replies  []map[string]any
	callback bool
	nextID   int
}

func newKindUploadServer(t *testing.T, callback bool) (*httptest.Server, *kindUploadServer) {
	t.Helper()
	s := &kindUploadServer{byID: make(map[string]uploadInitRequest), callback: callback}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(frame Frame) bool {
			raw, err := jsonx.Marshal(frame)
			if err != nil {
				return false
			}
			return conn.WriteMessage(websocket.TextMessage, raw) == nil
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame Frame
			if jsonx.Unmarshal(data, &frame) != nil {
				continue
			}
			switch frame.Cmd {
			case cmdSubscribe:
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
				if s.callback {
					payload := `{"msgid":"m1","create_time":1700000000,"chatid":"g1","chattype":"group","from":{"userid":"u1"},"msgtype":"text","text":{"content":"hi"}}`
					if !write(Frame{Cmd: cmdCallback, Headers: FrameHeaders{ReqID: "kind-req-1"}, Body: jsonx.RawMessage(payload)}) {
						return
					}
				}
			case cmdUploadInit:
				var req uploadInitRequest
				if jsonx.Unmarshal(frame.Body, &req) != nil {
					return
				}
				s.mu.Lock()
				s.nextID++
				uploadID := "up-" + strconv.Itoa(s.nextID)
				s.uploads = append(s.uploads, req)
				s.byID[uploadID] = req
				s.mu.Unlock()
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"upload_id":"` + uploadID + `"}`)}) {
					return
				}
			case cmdUploadChunk:
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
			case cmdUploadFinish:
				var req uploadFinishRequest
				if jsonx.Unmarshal(frame.Body, &req) != nil {
					return
				}
				s.mu.Lock()
				initReq := s.byID[req.UploadID]
				s.mu.Unlock()
				mediaID := initReq.Type + ":" + initReq.Filename + ":" + req.UploadID
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}, Body: jsonx.RawMessage(`{"media_id":"` + mediaID + `"}`)}) {
					return
				}
			case cmdRespondMsg:
				var body map[string]any
				_ = jsonx.Unmarshal(frame.Body, &body)
				s.mu.Lock()
				s.replies = append(s.replies, body)
				s.mu.Unlock()
				if !write(Frame{Headers: FrameHeaders{ReqID: frame.Headers.ReqID}}) {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, s
}

func (s *kindUploadServer) uploadInits() []uploadInitRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uploadInitRequest(nil), s.uploads...)
}

func (s *kindUploadServer) replyBodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.replies...)
}

func connectKindUploadAdapter(t *testing.T, serverURL string, cache *media.Cache) (*Adapter, context.Context) {
	t.Helper()
	adapter, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "1"},
		BotID:      "bot",
		Mode:       ModeWS,
		Secret:     "secret",
		Endpoint:   "ws" + serverURL[len("http"):] + "/ws",
		MediaCache: cache,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := adapter.Connect(ctx); err != nil {
		cancel()
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close(context.Background())
		cancel()
	})
	return adapter, ctx
}

func newWeChatKindCache(t *testing.T, dir string) *media.Cache {
	t.Helper()
	cache, err := media.NewCache(media.Config{Dir: dir})
	if err != nil {
		t.Fatalf("media.NewCache: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

// TestWeChatUploadMediaCacheSeparatesKindAndFilename594 回归 #594：
// 相同字节按不同 media kind 或 filename 上传不得复用同一 media_id；相同
// 维度继续命中缓存，上传请求携带正确 type/filename。
func TestWeChatUploadMediaCacheSeparatesKindAndFilename594(t *testing.T) {
	srv, server := newKindUploadServer(t, false)
	cache := newWeChatKindCache(t, t.TempDir())
	adapter, ctx := connectKindUploadAdapter(t, srv.URL, cache)
	data := []byte("same bytes as image and pdf")

	image := transport.Media{Data: data, MIME: "image/png", Name: "a.png"}
	first, err := adapter.UploadMedia(ctx, image)
	if err != nil {
		t.Fatalf("first image upload: %v", err)
	}
	repeat, err := adapter.UploadMedia(ctx, image)
	if err != nil || repeat != first {
		t.Fatalf("repeat image UploadMedia = %q %v, want cached %q", repeat, err, first)
	}
	if got := len(server.uploadInits()); got != 1 {
		t.Fatalf("upload inits after repeat image = %d, want 1", got)
	}

	pdf := transport.Media{Data: data, MIME: "application/pdf", Name: "document.pdf"}
	fileID, err := adapter.UploadMedia(ctx, pdf)
	if err != nil {
		t.Fatalf("pdf upload: %v", err)
	}
	if fileID == first || fileID != "file:document.pdf:up-2" {
		t.Fatalf("pdf media_id = %q, want new file upload id (image id %q)", fileID, first)
	}
	inits := server.uploadInits()
	if len(inits) != 2 || inits[1].Type != "file" || inits[1].Filename != "document.pdf" {
		t.Fatalf("upload init payloads = %+v", inits)
	}

	renamed := transport.Media{Data: data, MIME: "image/png", Name: "b.png"}
	renamedID, err := adapter.UploadMedia(ctx, renamed)
	if err != nil {
		t.Fatalf("renamed image upload: %v", err)
	}
	if renamedID == first || renamedID != "image:b.png:up-3" {
		t.Fatalf("renamed image media_id = %q, want distinct upload", renamedID)
	}
	inits = server.uploadInits()
	if len(inits) != 3 || inits[2].Type != "image" || inits[2].Filename != "b.png" {
		t.Fatalf("upload init payloads = %+v", inits)
	}
	if again, err := adapter.UploadMedia(ctx, image); err != nil || again != first {
		t.Fatalf("image cache after other uploads = %q %v, want %q", again, err, first)
	}
	if again, err := adapter.UploadMedia(ctx, pdf); err != nil || again != fileID {
		t.Fatalf("file cache = %q %v, want %q", again, err, fileID)
	}
	if got := len(server.uploadInits()); got != 3 {
		t.Fatalf("cache hits triggered extra uploads: %d, want 3", got)
	}

	hash := media.HashBytes(data)
	entry, ok := cache.Uploads.LookupScoped("wechat", "1", hash, "image\x00a.png")
	if !ok || entry.MediaID != first || entry.Kind != "image" || entry.Name != "a.png" {
		t.Fatalf("scoped image cache entry = %+v, %v", entry, ok)
	}
	entry, ok = cache.Uploads.LookupScoped("wechat", "1", hash, "file\x00document.pdf")
	if !ok || entry.MediaID != fileID || entry.Kind != "file" || entry.Name != "document.pdf" {
		t.Fatalf("scoped file cache entry = %+v, %v", entry, ok)
	}
	if _, ok := cache.Uploads.Lookup("wechat", "1", hash); ok {
		t.Fatal("legacy unscoped key unexpectedly populated")
	}
}

// TestWeChatUploadMediaCacheLegacyEntryAndRestart594 验证旧版仅有哈希/无
// 元数据的缓存条目按未命中重新上传，且重启重新打开缓存后 scoped 条目仍复用。
func TestWeChatUploadMediaCacheLegacyEntryAndRestart594(t *testing.T) {
	dir := t.TempDir()
	srv, server := newKindUploadServer(t, false)
	cache := newWeChatKindCache(t, dir)
	adapter, ctx := connectKindUploadAdapter(t, srv.URL, cache)
	data := []byte("legacy bytes 594")
	hash := media.HashBytes(data)
	if err := cache.Uploads.Remember("wechat", "1", hash, "legacy-image-media-id"); err != nil {
		t.Fatalf("seed legacy cache: %v", err)
	}

	pdf := transport.Media{Data: data, MIME: "application/pdf", Name: "document.pdf"}
	fileID, err := adapter.UploadMedia(ctx, pdf)
	if err != nil {
		t.Fatalf("pdf upload: %v", err)
	}
	if fileID == "legacy-image-media-id" {
		t.Fatal("legacy hash-only entry reused for different kind/name")
	}
	if inits := server.uploadInits(); len(inits) != 1 || inits[0].Type != "file" || inits[0].Filename != "document.pdf" {
		t.Fatalf("pdf upload inits = %+v", inits)
	}
	image := transport.Media{Data: data, MIME: "image/png", Name: "a.png"}
	imageID, err := adapter.UploadMedia(ctx, image)
	if err != nil || imageID == "legacy-image-media-id" {
		t.Fatalf("image upload with legacy hash entry = %q %v, want fresh upload", imageID, err)
	}
	if inits := server.uploadInits(); len(inits) != 2 || inits[1].Type != "image" || inits[1].Filename != "a.png" {
		t.Fatalf("image upload inits = %+v", inits)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("close first cache: %v", err)
	}

	reopened := newWeChatKindCache(t, dir)
	reopenedAdapter, reopenedCtx := connectKindUploadAdapter(t, srv.URL, reopened)
	if got, err := reopenedAdapter.UploadMedia(reopenedCtx, pdf); err != nil || got != fileID {
		t.Fatalf("reopened pdf upload = %q %v, want cached %q", got, err, fileID)
	}
	if got, err := reopenedAdapter.UploadMedia(reopenedCtx, image); err != nil || got != imageID {
		t.Fatalf("reopened image upload = %q %v, want cached %q", got, err, imageID)
	}
	if got := len(server.uploadInits()); got != 2 {
		t.Fatalf("reopened cache performed extra uploads: %d, want 2", got)
	}
}

// TestWeChatUploadMediaCachePassivePathKindAware594 验证被动回复媒体 Send
// 路径按 media_type/media_name 区分缓存，不把相同字节的 image_id 复用于 file。
func TestWeChatUploadMediaCachePassivePathKindAware594(t *testing.T) {
	srv, server := newKindUploadServer(t, true)
	cache := newWeChatKindCache(t, t.TempDir())
	adapter, ctx := connectKindUploadAdapter(t, srv.URL, cache)
	items, err := adapter.Recv(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Recv = %+v %v", items, err)
	}
	path := filepath.Join(t.TempDir(), "same.png")
	data := []byte("\x89PNG\r\n\x1a\npassive-same-bytes")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	ticket := string(items[0].Receipt)

	send := func(kind, name string) transport.RawCommand {
		t.Helper()
		cmd, err := adapter.Encode(effect.Effect{
			Action:  effect.ActionSend,
			ReplyTo: ticket,
			Chat:    event.Chat{ID: "g1", IsGroup: true},
			Message: effect.Message{Segments: []event.Segment{{
				Type:  event.SegmentImage,
				Name:  name,
				Extra: map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))},
			}}},
		})
		if err != nil {
			t.Fatalf("Encode %s: %v", kind, err)
		}
		cmd.Headers["media_type"] = kind
		cmd.Headers["media_name"] = name
		return cmd
	}
	if _, err := adapter.Send(ctx, send("image", "a.png")); err != nil {
		t.Fatalf("Send image: %v", err)
	}
	if _, err := adapter.Send(ctx, send("file", "document.pdf")); err != nil {
		t.Fatalf("Send file: %v", err)
	}
	if _, err := adapter.Send(ctx, send("image", "a.png")); err != nil {
		t.Fatalf("Send cached image: %v", err)
	}
	inits := server.uploadInits()
	if len(inits) != 2 || inits[0].Type != "image" || inits[0].Filename != "a.png" ||
		inits[1].Type != "file" || inits[1].Filename != "document.pdf" {
		t.Fatalf("passive upload inits = %+v, want image then file", inits)
	}
	replies := server.replyBodies()
	if len(replies) != 3 {
		t.Fatalf("passive replies = %d, want 3", len(replies))
	}
	if got := mediaIDFromReply(replies[0]); got == "" || got != mediaIDFromReply(replies[2]) {
		t.Fatalf("image reply media ids = %q / %q, want same cached id", got, mediaIDFromReply(replies[2]))
	}
	if got := mediaIDFromReply(replies[1]); got == "" || got == mediaIDFromReply(replies[0]) {
		t.Fatalf("file reply media id = %q, must differ from image id", got)
	}
}

func mediaIDFromReply(body map[string]any) string {
	switch body["msgtype"] {
	case "image":
		m, _ := body["image"].(map[string]any)
		id, _ := m["media_id"].(string)
		return id
	case "file":
		m, _ := body["file"].(map[string]any)
		id, _ := m["media_id"].(string)
		return id
	}
	return ""
}

// TestWeChatUploadMediaCacheConcurrentKinds594 验证并发同字节不同 kind 的
// 缓存查找/写入安全，不返回错误类型的 media_id。
func TestWeChatUploadMediaCacheConcurrentKinds594(t *testing.T) {
	srv, server := newKindUploadServer(t, false)
	cache := newWeChatKindCache(t, t.TempDir())
	adapter, ctx := connectKindUploadAdapter(t, srv.URL, cache)
	data := []byte("concurrent same bytes 594")
	image := transport.Media{Data: data, MIME: "image/png", Name: "a.png"}
	file := transport.Media{Data: data, MIME: "application/pdf", Name: "document.pdf"}
	start := make(chan struct{})
	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			m := image
			wantPrefix := "image:a.png:"
			if i%2 == 1 {
				m = file
				wantPrefix = "file:document.pdf:"
			}
			id, err := adapter.UploadMedia(ctx, m)
			if err != nil {
				errs <- err
				return
			}
			if len(id) < len(wantPrefix) || id[:len(wantPrefix)] != wantPrefix {
				errs <- errors.New("wrong media id " + id + " for " + wantPrefix)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent UploadMedia error: %v", err)
		}
	}
	hash := media.HashBytes(data)
	if entry, ok := cache.Uploads.LookupScoped("wechat", "1", hash, "image\x00a.png"); !ok || entry.Kind != "image" || entry.Name != "a.png" {
		t.Fatalf("concurrent image cache = %+v, %v", entry, ok)
	}
	if entry, ok := cache.Uploads.LookupScoped("wechat", "1", hash, "file\x00document.pdf"); !ok || entry.Kind != "file" || entry.Name != "document.pdf" {
		t.Fatalf("concurrent file cache = %+v, %v", entry, ok)
	}
	if len(server.uploadInits()) < 2 {
		t.Fatalf("concurrent uploads = %d, want at least 2", len(server.uploadInits()))
	}
}
