package qq

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func mediaTestFile826(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	return path
}

func mediaEncoderEffect826(t *testing.T, a *Adapter, path string, seg event.Segment, chat event.Chat) transport.RawCommand {
	t.Helper()
	a.putTicket("r-media", "msg-media", "", time.Minute)
	if path != "" {
		seg.Extra = map[string]jsonx.RawMessage{"file_path": jsonx.RawMessage(strconv.Quote(path))}
	}
	cmd, err := a.Encode(effect.Effect{
		Action:  effect.ActionSend,
		ReplyTo: "r-media",
		Chat:    chat,
		Message: effect.Message{Segments: []event.Segment{seg}},
	})
	if err != nil {
		t.Fatalf("Encode media: %v", err)
	}
	return cmd
}

// #826：upload_prepare 的 block_size 为字符串时必须正确解析；分片完成请求
// 带 block_size/md5，合并请求带 file_name 与 srv_send_msg=false。
func TestQQChunkedUploadStringBlockSize826(t *testing.T) {
	const (
		blockSize = 3 << 20
		fileSize  = 5<<20 + 1
	)
	data := bytes.Repeat([]byte("x"), fileSize)
	path := mediaTestFile826(t, data)

	var (
		mu        sync.Mutex
		prepBody  map[string]any
		finishes  []map[string]any
		mergeBody map[string]any
		msgBody   map[string]any
		putSizes  []int
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
		case strings.HasSuffix(r.URL.Path, "/upload_prepare"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &prepBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"upload_id":"up-826","block_size":"` + strconv.Itoa(blockSize) + `","parts":[` +
				`{"index":0,"presigned_url":"` + srv.URL + `/oss/0","block_size":"` + strconv.Itoa(blockSize) + `"},` +
				`{"index":1,"presigned_url":"` + srv.URL + `/oss/1","block_size":"` + strconv.Itoa(blockSize) + `"}]}`))
		case strings.HasPrefix(r.URL.Path, "/oss/"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			putSizes = append(putSizes, len(raw))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/upload_part_finish"):
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = jsonx.Unmarshal(raw, &body)
			mu.Lock()
			finishes = append(finishes, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &mergeBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"file_info":"fi-826"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonx.Unmarshal(raw, &msgBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"m-826"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a, err := New(Config{
		Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
		AppID:      "app",
		AppSecret:  "secret",
		BaseURL:    srv.URL,
		TokenURL:   srv.URL + "/app/getAppAccessToken",
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cmd := mediaEncoderEffect826(t, a, path, event.Segment{Type: event.SegmentFile, Name: "big.bin"}, event.Chat{ID: "g1", IsGroup: true})
	if _, err := a.Send(context.Background(), cmd); err != nil {
		t.Fatalf("Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if prepBody["file_name"] != "big.bin" || prepBody["file_size"] != strconv.Itoa(fileSize) {
		t.Fatalf("prepare = %+v", prepBody)
	}
	if len(putSizes) != 2 || putSizes[0] != blockSize || putSizes[1] != fileSize-blockSize {
		t.Fatalf("put sizes = %v, want [%d %d]", putSizes, blockSize, fileSize-blockSize)
	}
	if len(finishes) != 2 {
		t.Fatalf("finishes = %+v", finishes)
	}
	for i, finish := range finishes {
		if finish["upload_id"] != "up-826" || finish["part_index"] != float64(i) ||
			finish["block_size"] != strconv.Itoa(blockSize) ||
			finish["md5"] != md5Hex(data[i*blockSize:min((i+1)*blockSize, fileSize)]) {
			t.Fatalf("finish[%d] = %+v", i, finish)
		}
	}
	if mergeBody["upload_id"] != "up-826" || mergeBody["file_type"] != float64(4) ||
		mergeBody["file_name"] != "big.bin" || mergeBody["srv_send_msg"] != false {
		t.Fatalf("merge = %+v", mergeBody)
	}
	if msgBody["msg_type"] != float64(7) || msgBody["msg_id"] != "msg-media" {
		t.Fatalf("message = %+v", msgBody)
	}
}

// #826：兼容 block_size 数字形式与仅 parts[].block_size 提供；直接上传显式
// srv_send_msg=false。
func TestQQRichMediaUploadAndTypes826(t *testing.T) {
	t.Run("URLUploadSrvSendMsgFalse", func(t *testing.T) {
		var (
			mu         sync.Mutex
			uploadBody map[string]any
			msgBody    map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
				_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			case strings.HasSuffix(r.URL.Path, "/files"):
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				_ = jsonx.Unmarshal(raw, &uploadBody)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"file_info":"fi-url"}`))
			case strings.HasSuffix(r.URL.Path, "/messages"):
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				_ = jsonx.Unmarshal(raw, &msgBody)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":"m-url"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		a, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:      "app",
			AppSecret:  "secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		cmd := mediaEncoderEffect826(t, a, "", event.Segment{Type: event.SegmentImage, URL: "https://example.com/a.png", Name: "a.png"}, event.Chat{ID: "g1", IsGroup: true})
		if _, err := a.Send(context.Background(), cmd); err != nil {
			t.Fatalf("Send: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if uploadBody["file_type"] != float64(1) || uploadBody["url"] != "https://example.com/a.png" ||
			uploadBody["srv_send_msg"] != false {
			t.Fatalf("upload body = %+v", uploadBody)
		}
		if msgBody["msg_type"] != float64(7) {
			t.Fatalf("message body = %+v", msgBody)
		}
	})

	t.Run("MediaTypes", func(t *testing.T) {
		a, _ := newAdapter(t, &fakeQQ{})
		cases := []struct {
			name     string
			seg      event.Segment
			wantType float64
		}{
			{"image", event.Segment{Type: event.SegmentImage, URL: "https://example.com/a.png"}, 1},
			{"video", event.Segment{Type: event.SegmentVideo, URL: "https://example.com/a.mp4"}, 2},
			{"audio", event.Segment{Type: event.SegmentAudio, URL: "https://example.com/a.mp3"}, 3},
			{"file", event.Segment{Type: event.SegmentFile, URL: "https://example.com/a.bin"}, 4},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := mediaEncoderEffect826(t, a, "", tc.seg, event.Chat{ID: "g1", IsGroup: true})
				call := decodeQQCommand(t, cmd)
				if call.Method != "send_media" || call.Path != "/v2/groups/g1/messages" ||
					call.Params["media_type"] != tc.wantType {
					t.Fatalf("call = %s %s params=%+v, want media_type=%v", call.Method, call.Path, call.Params, tc.wantType)
				}
			})
		}
	})

	t.Run("PartsBlockSizeFallback", func(t *testing.T) {
		var (
			mu        sync.Mutex
			finishes  []map[string]any
			putCalled atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/getAppAccessToken"):
				_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			case strings.HasSuffix(r.URL.Path, "/upload_prepare"):
				_, _ = w.Write([]byte(`{"upload_id":"up-826b","block_size":"","parts":[` +
					`{"index":0,"presigned_url":"http://` + r.Host + `/oss/0","block_size":"3145728"},` +
					`{"index":1,"presigned_url":"http://` + r.Host + `/oss/1"}]}`))
			case strings.HasPrefix(r.URL.Path, "/oss/"):
				putCalled.Add(1)
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/upload_part_finish"):
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = jsonx.Unmarshal(raw, &body)
				mu.Lock()
				finishes = append(finishes, body)
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/files"):
				_, _ = w.Write([]byte(`{"file_info":"fi-fallback"}`))
			case strings.HasSuffix(r.URL.Path, "/messages"):
				_, _ = w.Write([]byte(`{"id":"m-fallback"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		a, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:      "app",
			AppSecret:  "secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		data := bytes.Repeat([]byte("y"), (5<<20)+1)
		path := mediaTestFile826(t, data)
		cmd := mediaEncoderEffect826(t, a, path, event.Segment{Type: event.SegmentFile, Name: "big.bin"}, event.Chat{ID: "g1", IsGroup: true})
		if _, err := a.Send(context.Background(), cmd); err != nil {
			t.Fatalf("Send: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(finishes) != 2 || putCalled.Load() != 2 {
			t.Fatalf("finishes=%+v puts=%d, want 2 parts", finishes, putCalled.Load())
		}
		if finishes[0]["block_size"] != "3145728" {
			t.Fatalf("fallback finish = %+v", finishes[0])
		}
	})

	t.Run("OversizeRejectedBeforeReadOrUpload", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getAppAccessToken") {
				_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
				return
			}
			calls.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()
		a, err := New(Config{
			Account:    identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"},
			AppID:      "app",
			AppSecret:  "secret",
			BaseURL:    srv.URL,
			TokenURL:   srv.URL + "/app/getAppAccessToken",
			ListenAddr: "127.0.0.1:0",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if got := a.Capabilities().MaxMediaBytes; got != 200<<20 {
			t.Fatalf("MaxMediaBytes = %d, want %d", got, int64(200<<20))
		}
		path := filepath.Join(t.TempDir(), "huge.bin")
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create huge: %v", err)
		}
		if err := f.Truncate(maxMediaBytes + 1); err != nil {
			f.Close()
			t.Fatalf("truncate huge: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close huge: %v", err)
		}
		cmd := mediaEncoderEffect826(t, a, path, event.Segment{Type: event.SegmentFile, Name: "huge.bin"}, event.Chat{ID: "g1", IsGroup: true})
		_, err = a.Send(context.Background(), cmd)
		if err == nil || !strings.Contains(err.Error(), "200MB") {
			t.Fatalf("oversize err = %v, want 200MB limit error", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("oversize sent %d upload requests, want 0", calls.Load())
		}
		if got := mediaContentType(3, "voice.wav", []byte("not-wav")); got != "audio/wav" {
			t.Fatalf("mediaContentType wav = %q", got)
		}
		if got := mediaContentType(2, "clip.unknown", []byte("not-video")); got != "video/mp4" {
			t.Fatalf("mediaContentType mp4 fallback = %q", got)
		}
	})
}
